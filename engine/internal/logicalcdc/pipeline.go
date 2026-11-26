/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// MaxHoldReasons caps the number of hold reasons retained by Pipeline so memory stays bounded.
const MaxHoldReasons = 100

// ErrSnapshotPromotionHeld is returned when C6 fail_closed policy detects an unmapped new column
// or unseen table and blocks unreviewed data from landing in promoted snapshots.
var ErrSnapshotPromotionHeld = errors.New(
	"snapshot promotion held pending GitOps masking PR approval (fail_closed)",
)

// CDCOperation identifies a logical replication row change operation.
type CDCOperation string

// Supported CDC row change operations.
const (
	OpInsert CDCOperation = "INSERT"
	OpUpdate CDCOperation = "UPDATE"
	OpDelete CDCOperation = "DELETE"
)

// CDCEvent represents a single logical replication row event from PostgreSQL.
type CDCEvent struct {
	Operation CDCOperation   `json:"operation"`
	Table     string         `json:"table"`
	OldRow    map[string]any `json:"old_row,omitempty"`
	NewRow    map[string]any `json:"new_row,omitempty"`
	LSN       string         `json:"lsn,omitempty"`
}

// ApplyResult holds the deterministically masked output for an initial-copy row or CDC event.
type ApplyResult struct {
	Operation     CDCOperation                    `json:"operation"`
	Table         string                          `json:"table"`
	Excluded      bool                            `json:"excluded"`
	MaskedOldRow  map[string]any                  `json:"masked_old_row,omitempty"`
	MaskedNewRow  map[string]any                  `json:"masked_new_row,omitempty"`
	DriftResults  []*masking.NewColumnDriftResult `json:"drift_results,omitempty"`
	HeldPromotion bool                            `json:"held_promotion"`
}

// Pipeline is the single production-boundary masking pipeline shared by BOTH initial copy
// and continuous logical CDC (C3), integrated with C1 DDL capture, C2 slot lag protection,
// C5 provenance stamping, and C6 new-column drift policy.
type Pipeline struct {
	mu             sync.RWMutex
	cfg            *models.MaskingConfig
	engine         *masking.Engine
	guard          *SlotGuard
	ddlCaptureMode string
	lastDDLAt      *time.Time
	knownSchema    *models.DatabaseSchema
	knownColumns   map[string]map[string]bool
	dynamicRules   map[string]map[string]models.MaskingRule
	pendingResync  map[string]bool
	heldPromotion  bool
	holdReasons    []string
	provenance     *models.MaskingProvenance
}

// NewPipeline creates a unified initial-copy + CDC masking pipeline.
func NewPipeline(
	cfg *models.MaskingConfig,
	engine *masking.Engine,
	schema *models.DatabaseSchema,
	guard *SlotGuard,
	ddlCaptureMode string,
) (*Pipeline, error) {
	if cfg == nil {
		return nil, fmt.Errorf("masking config is nil")
	}

	if engine == nil {
		return nil, fmt.Errorf("masking engine is nil")
	}

	if ddlCaptureMode == "" {
		ddlCaptureMode = DDLCaptureModeEventTrigger
	}

	sha, err := masking.ComputePolicySHA(cfg)
	if err != nil {
		return nil, err
	}

	if schema != nil {
		engine.SetSchema(schema)
	}

	knownCols := make(map[string]map[string]bool)
	if schema != nil {
		for _, tbl := range schema.Tables {
			qn := tbl.QualifiedName()
			cols := make(map[string]bool, len(tbl.Columns))

			for _, c := range tbl.Columns {
				cols[strings.ToLower(strings.TrimSpace(c.Name))] = true
			}

			knownCols[qn] = cols
		}
	}

	return &Pipeline{
		cfg:            cfg,
		engine:         engine,
		guard:          guard,
		ddlCaptureMode: ddlCaptureMode,
		knownSchema:    schema,
		knownColumns:   knownCols,
		dynamicRules:   make(map[string]map[string]models.MaskingRule),
		pendingResync:  make(map[string]bool),
		provenance: &models.MaskingProvenance{
			MaskingPolicySHA: sha,
			GitSHA:           cfg.GitSHA,
			ConfigVersion:    cfg.Version,
			NewColumnPolicy:  cfg.EffectiveNewColumnPolicy(),
			ValidatedAt:      time.Now().UTC().Truncate(time.Second),
		},
	}, nil
}

// ApproveColumn explicitly approves a previously held column after GitOps PR review,
// adding it to knownColumns so subsequent rows can proceed.
func (p *Pipeline) ApproveColumn(table, column string) {
	qn := models.NormalizeTableName("", table)
	col := strings.ToLower(strings.TrimSpace(column))

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.knownColumns[qn] == nil {
		p.knownColumns[qn] = make(map[string]bool)
	}

	p.knownColumns[qn][col] = true
}

// ProcessInitialRow masks a row during initial copy through the exact same deterministic
// engine and C6 drift policy used by continuous CDC.
func (p *Pipeline) ProcessInitialRow(table string, row map[string]any) (*ApplyResult, error) {
	qn := models.NormalizeTableName("", table)
	if p.engine.IsTableExcluded(qn) {
		return &ApplyResult{Operation: OpInsert, Table: qn, Excluded: true}, nil
	}

	masked, drifts, held, err := p.maskRowWithDriftPolicy(qn, row)
	res := &ApplyResult{
		Operation:     OpInsert,
		Table:         qn,
		MaskedNewRow:  masked,
		DriftResults:  drifts,
		HeldPromotion: held,
	}

	if err != nil {
		return res, err
	}

	return res, nil
}

// ProcessCDCEvent masks an INSERT, UPDATE, or DELETE logical replication event using the same
// deterministic engine as initial copy, honoring SlotGuard pause state and C6 drift policy.
func (p *Pipeline) ProcessCDCEvent(ev CDCEvent) (*ApplyResult, error) {
	if p.guard != nil {
		if paused, reason := p.guard.IsPaused(); paused {
			return nil, fmt.Errorf("%w: %s", ErrReplicationPaused, reason)
		}
	}

	qn := models.NormalizeTableName("", ev.Table)
	if p.engine.IsTableExcluded(qn) {
		return &ApplyResult{Operation: ev.Operation, Table: qn, Excluded: true}, nil
	}

	res := &ApplyResult{
		Operation: ev.Operation,
		Table:     qn,
	}

	if ev.OldRow != nil {
		maskedOld, drifts, held, err := p.maskRowWithDriftPolicy(qn, ev.OldRow)
		res.MaskedOldRow = maskedOld
		res.DriftResults = append(res.DriftResults, drifts...)

		if held {
			res.HeldPromotion = true
		}

		if err != nil {
			return res, err
		}
	}

	if ev.NewRow != nil {
		maskedNew, drifts, held, err := p.maskRowWithDriftPolicy(qn, ev.NewRow)
		res.MaskedNewRow = maskedNew
		res.DriftResults = append(res.DriftResults, drifts...)

		if held {
			res.HeldPromotion = true
		}

		if err != nil {
			return res, err
		}
	}

	return res, nil
}

// HandleDDLMessage processes an in-stream pg_logical_emit_message DDL marker (C1).
func (p *Pipeline) HandleDDLMessage(prefix, content string) (*DDLEvent, error) {
	ev, err := ParseDDLMessage(prefix, content)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Truncate(time.Second)

	p.mu.Lock()
	defer p.mu.Unlock()

	p.lastDDLAt = &now
	if ev.RequiresResync && strings.TrimSpace(ev.ObjectIdentity) != "" {
		qn := models.NormalizeTableName(ev.SchemaName, ev.ObjectIdentity)
		if !p.engine.IsTableExcluded(qn) {
			p.pendingResync[qn] = true
		}
	}

	return ev, nil
}

// HandleSchemaSnapshot runs CatalogDiffFallback against the previous schema, queues automatic
// table resyncs for breaking DDL, and enforces C6 drift policy on newly added columns.
// Under fail_closed, held columns are NEVER added to knownColumns so subsequent rows continue
// to be held until explicitly approved.
func (p *Pipeline) HandleSchemaSnapshot(
	currSchema *models.DatabaseSchema,
) (*CatalogDiffResult, []*masking.NewColumnDriftResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	diff := CatalogDiffFallback(p.knownSchema, currSchema)
	now := time.Now().UTC().Truncate(time.Second)

	if len(diff.Changes) > 0 {
		p.lastDDLAt = &now
	}

	for _, tbl := range diff.ResyncTables {
		if !p.engine.IsTableExcluded(tbl) {
			p.pendingResync[tbl] = true
		}
	}

	var drifts []*masking.NewColumnDriftResult

	for _, nc := range diff.NewColumns {
		if p.engine.IsTableExcluded(nc.Table) {
			continue
		}

		drift := masking.HandleNewColumn(p.cfg, nc.Table, nc.Column)
		drifts = append(drifts, drift)
		colLower := strings.ToLower(strings.TrimSpace(nc.Column.Name))

		switch {
		case drift.HoldSnapshotPromotion:
			p.heldPromotion = true
			p.recordHoldReasonLocked(drift.Warning)
			// Do NOT add held columns to p.knownColumns; subsequent rows MUST also be held.
			continue

		case drift.Action == masking.DriftActionAutoObfuscated && drift.AppliedRule != nil:
			if p.dynamicRules[nc.Table] == nil {
				p.dynamicRules[nc.Table] = make(map[string]models.MaskingRule)
			}

			p.dynamicRules[nc.Table][colLower] = *drift.AppliedRule
		}

		if p.knownColumns[nc.Table] == nil {
			p.knownColumns[nc.Table] = make(map[string]bool)
		}

		p.knownColumns[nc.Table][colLower] = true
	}

	p.knownSchema = currSchema
	if currSchema != nil {
		p.engine.SetSchema(currSchema)
	}

	return diff, drifts, nil
}

// Status returns the consolidated CDC status including slot lag, DDL capture state,
// pending automatic resync tables, snapshot promotion holds, and masking provenance.
func (p *Pipeline) Status() models.CDCStatus {
	var st models.CDCStatus
	if p.guard != nil {
		st = p.guard.Status()
	} else {
		st = models.CDCStatus{State: "streaming"}
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	st.DDLCaptureMode = p.ddlCaptureMode
	st.LastDDLAt = p.lastDDLAt
	st.HeldPromotion = p.heldPromotion

	if len(p.holdReasons) > 0 {
		st.HoldReasons = append([]string(nil), p.holdReasons...)
	}

	if len(p.pendingResync) > 0 {
		st.PendingResyncTables = make([]string, 0, len(p.pendingResync))
		for t := range p.pendingResync {
			st.PendingResyncTables = append(st.PendingResyncTables, t)
		}

		sort.Strings(st.PendingResyncTables)
	}

	if p.provenance != nil {
		cp := *p.provenance
		st.Provenance = &cp
	}

	return st
}

func (p *Pipeline) maskRowWithDriftPolicy(
	qn string,
	row map[string]any,
) (map[string]any, []*masking.NewColumnDriftResult, bool, error) {
	drifts, dynRules, held := p.evaluateRowDrift(qn, row)
	if held {
		return nil, drifts, true, fmt.Errorf("%w: table %s", ErrSnapshotPromotionHeld, qn)
	}

	masked, _, err := p.engine.TransformRow(qn, row)
	if err != nil {
		return nil, drifts, false, err
	}

	for col, val := range row {
		colLower := strings.ToLower(col)
		rule, ok := dynRules[colLower]

		if !ok {
			continue
		}

		if rule.Transform == models.TransformDropColumn {
			delete(masked, col)
			continue
		}

		mv, trErr := p.engine.TransformValue(rule, val)
		if trErr != nil {
			masked[col] = p.engine.AutoObfuscateValue(qn, colLower, val)
			continue
		}

		masked[col] = mv
	}

	return masked, drifts, false, nil
}

func (p *Pipeline) evaluateRowDrift(
	qn string,
	row map[string]any,
) ([]*masking.NewColumnDriftResult, map[string]models.MaskingRule, bool) {
	var drifts []*masking.NewColumnDriftResult

	held := false
	policy := p.cfg.EffectiveNewColumnPolicy()

	p.mu.Lock()
	defer p.mu.Unlock()

	knownCols, tableKnown := p.knownColumns[qn]

	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	if !tableKnown && policy == models.NewColumnPolicyFailClosed {
		held = true
		p.heldPromotion = true

		for _, col := range keys {
			colLower := strings.ToLower(col)
			if _, ok := p.engine.RuleFor(qn, colLower); ok {
				continue
			}

			colSchema := inferColumnSchema(colLower, row[col])
			drift := masking.HandleNewColumn(p.cfg, qn, colSchema)
			drifts = append(drifts, drift)
			p.recordHoldReasonLocked(drift.Warning)
		}

		if len(drifts) == 0 {
			p.recordHoldReasonLocked(fmt.Sprintf(
				"unknown table %s detected under fail_closed policy; "+
					"snapshot promotion held until GitOps PR approval",
				qn,
			))
		}

		return drifts, nil, true
	}

	for _, col := range keys {
		colLower := strings.ToLower(col)
		if tableKnown && knownCols[colLower] {
			continue
		}

		if _, ok := p.engine.RuleFor(qn, colLower); ok {
			if tableKnown {
				knownCols[colLower] = true
			}

			continue
		}

		if p.dynamicRules[qn] != nil {
			if _, ok := p.dynamicRules[qn][colLower]; ok {
				continue
			}
		}

		colSchema := inferColumnSchema(colLower, row[col])
		drift := masking.HandleNewColumn(p.cfg, qn, colSchema)
		drifts = append(drifts, drift)

		switch {
		case drift.HoldSnapshotPromotion:
			held = true
			p.heldPromotion = true
			p.recordHoldReasonLocked(drift.Warning)
			// Never add held columns to knownCols so subsequent rows are also held.

		case drift.Action == masking.DriftActionAutoObfuscated && drift.AppliedRule != nil:
			if p.dynamicRules[qn] == nil {
				p.dynamicRules[qn] = make(map[string]models.MaskingRule)
			}

			p.dynamicRules[qn][colLower] = *drift.AppliedRule
		}
	}

	var dynRules map[string]models.MaskingRule
	if len(p.dynamicRules[qn]) > 0 {
		dynRules = make(map[string]models.MaskingRule, len(p.dynamicRules[qn]))
		for k, v := range p.dynamicRules[qn] {
			dynRules[k] = v
		}
	}

	return drifts, dynRules, held
}

func (p *Pipeline) recordHoldReasonLocked(reason string) {
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		return
	}

	for _, existing := range p.holdReasons {
		if existing == trimmed {
			return
		}
	}

	if len(p.holdReasons) >= MaxHoldReasons {
		copy(p.holdReasons, p.holdReasons[1:])
		p.holdReasons[len(p.holdReasons)-1] = trimmed

		return
	}

	p.holdReasons = append(p.holdReasons, trimmed)
}

func inferColumnSchema(name string, val any) models.ColumnSchema {
	dt := "text"

	switch val.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		dt = "bigint"
	case float32, float64:
		dt = "numeric"
	case bool:
		dt = "boolean"
	}

	return models.ColumnSchema{
		Name:     name,
		DataType: dt,
		Nullable: true,
	}
}
