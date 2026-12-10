/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"errors"
	"fmt"
	"maps"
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

// ErrApprovalRuleRequired is returned when approving a held column without specifying a masking
// rule or explicitly setting allow_unmasked=true.
var ErrApprovalRuleRequired = errors.New(
	"explicit masking rule or allow_unmasked=true is required to approve a held column",
)

// ErrColumnNotHeld is returned when POST /cdc/approve-column targets a column that is not
// currently held under fail_closed.
var ErrColumnNotHeld = errors.New("column is not currently held")

// ApproveColumnOptions controls how a held column is approved: either by assigning a masking
// transform rule (including short aliases like "email", "phone", "ssn") or by explicitly opting
// into unmasked pass-through with AllowUnmasked.
type ApproveColumnOptions struct {
	Rule          string
	AllowUnmasked bool
}

// NormalizeApproveTransform resolves a transform name or short alias accepted by
// POST /cdc/approve-column into its canonical models.Transform* constant.
func NormalizeApproveTransform(rule string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(rule)) {
	case "email", models.TransformFormatPreservingEmail:
		return models.TransformFormatPreservingEmail, nil
	case "phone", models.TransformFormatPreservingPhone:
		return models.TransformFormatPreservingPhone, nil
	case "ssn", models.TransformFormatPreservingSSN:
		return models.TransformFormatPreservingSSN, nil
	case "name", models.TransformFormatPreservingName:
		return models.TransformFormatPreservingName, nil
	case models.TransformSaltedHash:
		return models.TransformSaltedHash, nil
	case models.TransformAutoObfuscate:
		return models.TransformAutoObfuscate, nil
	case models.TransformDropColumn:
		return models.TransformDropColumn, nil
	case models.TransformRedact:
		return models.TransformRedact, nil
	case models.TransformNullify:
		return models.TransformNullify, nil
	case models.TransformUniqueGenerator:
		return models.TransformUniqueGenerator, nil
	default:
		return "", fmt.Errorf(
			"unsupported approval rule %q (supported: email, phone, ssn, name, salted_hash, "+
				"auto_obfuscate, drop_column, redact, nullify, unique_generator)",
			rule,
		)
	}
}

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

// PipelineStateSnapshot is the persistent drift, dynamic-rule, and fail_closed hold state of a
// target, stored in _dblab_cdc.masking_state so restarts never lose masking rules or release holds.
type PipelineStateSnapshot struct {
	BaselineColumns map[string]map[string]bool               `json:"baseline_columns"`
	DynamicRules    map[string]map[string]models.MaskingRule `json:"dynamic_rules"`
	HeldPromotion   bool                                     `json:"held_promotion"`
	HeldColumns     map[string]map[string]bool               `json:"held_columns,omitempty"`
	HoldReasons     []string                                 `json:"hold_reasons,omitempty"`
	HoldYAMLDiffs   map[string]string                        `json:"hold_yaml_diffs,omitempty"`
	PolicySHA       string                                   `json:"policy_sha"`
	Identities      map[string]TableIdentity                 `json:"identities,omitempty"`
	RecreatedTables []string                                 `json:"recreated_tables,omitempty"`
	// PerTableInheritance marks a state that keys every classic inheritance child by itself. A state
	// without it keeps one entry for a whole tree (Pipeline.splitInheritanceStateLocked).
	PerTableInheritance bool `json:"per_table_inheritance,omitempty"`
	// SourceTables are the source tables the target follows, by oid.
	SourceTables map[uint32]SourceTable `json:"source_tables,omitempty"`
	// SourceID names the source database the oids of SourceTables belong to.
	SourceID string `json:"source_id,omitempty"`
	// HashScopes keys the deterministic values of renamed columns on their former names.
	HashScopes map[string]map[string]masking.ColumnScope `json:"hash_scopes,omitempty"`
	// MaskingAlgorithm is the masking.AlgorithmVersion the rows of the target were masked with. A
	// state written before the version was recorded has none.
	MaskingAlgorithm int `json:"masking_algorithm,omitempty"`
}

// Pipeline is the single production-boundary masking pipeline shared by BOTH initial copy
// and continuous logical CDC (C3), integrated with C1 DDL capture, C2 slot lag reporting,
// C5 provenance stamping, and C6 new-column drift policy.
type Pipeline struct {
	mu             sync.RWMutex
	cfg            *models.MaskingConfig
	engine         *masking.Engine
	guard          *SlotGuard
	ddlCaptureMode string
	lastDDLAt      *time.Time
	knownSchema    *models.DatabaseSchema
	knownExtras    *SchemaExtras
	knownColumns   map[string]map[string]bool
	dynamicRules   map[string]map[string]models.MaskingRule
	heldColumns    map[string]map[string]bool
	identities     map[string]TableIdentity
	sourceTables   map[uint32]SourceTable
	sourceID       string
	hashScopes     map[string]map[string]masking.ColumnScope
	recreated      map[string]bool
	pendingResync  map[string]bool
	heldPromotion  bool
	holdReasons    []string
	holdYAMLDiffs  map[string]string
	provenance     *models.MaskingProvenance
	// algorithm is the masking.AlgorithmVersion the rows of the target were masked with.
	algorithm int
	// policySHAMismatched is set when a restored target state was populated under a different
	// masking policy SHA (not merely releasing a fail_closed hold) and has not been re-copied yet.
	policySHAMismatched bool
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

	p := &Pipeline{
		cfg:            cfg,
		engine:         engine,
		guard:          guard,
		ddlCaptureMode: ddlCaptureMode,
		knownSchema:    schema,
		knownColumns:   seedBaseline(engine, schema),
		dynamicRules:   make(map[string]map[string]models.MaskingRule),
		heldColumns:    make(map[string]map[string]bool),
		holdYAMLDiffs:  make(map[string]string),
		identities:     make(map[string]TableIdentity),
		hashScopes:     make(map[string]map[string]masking.ColumnScope),
		recreated:      make(map[string]bool),
		pendingResync:  make(map[string]bool),
		algorithm:      masking.AlgorithmVersion,
		provenance: &models.MaskingProvenance{
			MaskingPolicySHA: sha,
			GitSHA:           cfg.GitSHA,
			ConfigVersion:    cfg.Version,
			NewColumnPolicy:  cfg.EffectiveNewColumnPolicy(),
			ValidatedAt:      time.Now().UTC().Truncate(time.Second),
		},
	}

	p.recordIdentitiesLocked(schema)
	p.recordSourceTablesLocked(schema)
	engine.SetHashScopes(p.hashScopes)

	return p, nil
}

// seedBaseline returns the baseline of a target without stored masking state: the columns of schema.
// The baseline is what may stream raw, so it leaves out what the masking config covers. A column a
// configured rule covers is left out, its table stays known, and once the rule is removed the column
// is new. A table exclude_table covers, itself or through a table above it, has no entry, and once it
// is no longer excluded it is a new table. Both then go through new_column_policy.
func seedBaseline(engine *masking.Engine, schema *models.DatabaseSchema) map[string]map[string]bool {
	known := make(map[string]map[string]bool)

	if schema == nil {
		return known
	}

	for _, tbl := range schema.Tables {
		qn := engine.ResolveRootTable(tbl.QualifiedName())
		if engine.IsTableExcluded(qn) {
			continue
		}

		if known[qn] == nil {
			known[qn] = make(map[string]bool, len(tbl.Columns))
		}

		for _, c := range tbl.Columns {
			col := strings.ToLower(strings.TrimSpace(c.Name))
			if _, ruled := engine.RuleFor(qn, col); ruled {
				continue
			}

			known[qn][col] = true
		}
	}

	return known
}

// ExportState returns a deep copy of the pipeline's baseline columns, dynamic auto-obfuscation
// rules, and fail_closed hold state for durable persistence across restarts.
func (p *Pipeline) ExportState() PipelineStateSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()

	snap := PipelineStateSnapshot{
		PerTableInheritance: true,

		BaselineColumns: make(map[string]map[string]bool, len(p.knownColumns)),
		DynamicRules:    make(map[string]map[string]models.MaskingRule, len(p.dynamicRules)),
		HeldPromotion:   p.heldPromotion,
		HeldColumns:     make(map[string]map[string]bool, len(p.heldColumns)),
		HoldReasons:     append([]string(nil), p.holdReasons...),
		HoldYAMLDiffs:   maps.Clone(p.holdYAMLDiffs),
		Identities:      copyIdentities(p.identities, func(t string) string { return t }),
		RecreatedTables: sortedSet(p.recreated),
		SourceTables:    cloneSourceTables(p.sourceTables),
		SourceID:        p.sourceID,
		HashScopes:      cloneScopes(p.hashScopes),

		MaskingAlgorithm: p.algorithm,
	}

	if p.provenance != nil {
		snap.PolicySHA = p.provenance.MaskingPolicySHA
	}

	for tbl, cols := range p.knownColumns {
		cp := make(map[string]bool, len(cols))
		for c, ok := range cols {
			cp[c] = ok
		}

		snap.BaselineColumns[tbl] = cp
	}

	for tbl, rules := range p.dynamicRules {
		cp := make(map[string]models.MaskingRule, len(rules))
		for c, r := range rules {
			cp[c] = r
		}

		snap.DynamicRules[tbl] = cp
	}

	for tbl, cols := range p.heldColumns {
		cp := make(map[string]bool, len(cols))
		for c, ok := range cols {
			cp[c] = ok
		}

		snap.HeldColumns[tbl] = cp
	}

	return snap
}

// RestoreState restores persisted baseline columns, dynamic rules, and fail_closed holds
// loaded from _dblab_cdc.masking_state so restarts never drop masking rules or release holds.
func (p *Pipeline) RestoreState(snap PipelineStateSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !snap.PerTableInheritance {
		snap = p.splitInheritanceStateLocked(snap)
	}

	restoredKnown := make(map[string]map[string]bool, len(snap.BaselineColumns))

	for tbl, cols := range snap.BaselineColumns {
		qn := p.engine.ResolveRootTable(tbl)
		if restoredKnown[qn] == nil {
			restoredKnown[qn] = make(map[string]bool, len(cols))
		}

		for c, ok := range cols {
			if ok {
				restoredKnown[qn][strings.ToLower(strings.TrimSpace(c))] = true
			}
		}
	}

	p.knownColumns = restoredKnown

	restoredDyn := make(map[string]map[string]models.MaskingRule, len(snap.DynamicRules))

	for tbl, rules := range snap.DynamicRules {
		qn := p.engine.ResolveRootTable(tbl)

		for c, r := range rules {
			colLower := strings.ToLower(strings.TrimSpace(c))
			// Never keep an auto-obfuscated column in baseline knownColumns without a rule.
			if p.knownColumns[qn] != nil {
				delete(p.knownColumns[qn], colLower)
			}

			// a configured rule replaces the dynamic one, which is not kept in the state.
			if _, configured := p.engine.RuleFor(qn, colLower); configured {
				p.keepTableKnownLocked(qn)
				continue
			}

			if restoredDyn[qn] == nil {
				restoredDyn[qn] = make(map[string]models.MaskingRule, len(rules))
			}

			restoredDyn[qn][colLower] = r
		}
	}

	p.dynamicRules = restoredDyn

	restoredHeld := make(map[string]map[string]bool, len(snap.HeldColumns))

	for tbl, cols := range snap.HeldColumns {
		qn := p.engine.ResolveRootTable(tbl)
		if p.engine.IsTableExcluded(qn) {
			continue
		}

		for c, ok := range cols {
			if !ok {
				continue
			}

			colLower := strings.ToLower(strings.TrimSpace(c))

			// a configured rule releases the hold without putting the column into the baseline: once the
			// rule is removed the column goes through new_column_policy again.
			if _, hasRule := p.engine.RuleFor(qn, colLower); hasRule {
				p.keepTableKnownLocked(qn)
				continue
			}

			if restoredHeld[qn] == nil {
				restoredHeld[qn] = make(map[string]bool)
			}

			restoredHeld[qn][colLower] = true
		}
	}

	p.heldColumns = restoredHeld

	if snap.HeldPromotion && len(snap.HeldColumns) > 0 && len(restoredHeld) == 0 {
		p.heldPromotion = false
		p.holdReasons = nil
		p.holdYAMLDiffs = make(map[string]string)
	} else {
		p.heldPromotion = snap.HeldPromotion
		p.holdReasons = append([]string(nil), snap.HoldReasons...)
		p.holdYAMLDiffs = make(map[string]string, len(snap.HoldYAMLDiffs))

		for key, diff := range snap.HoldYAMLDiffs {
			if strings.TrimSpace(diff) == "" {
				continue
			}

			if dot := strings.LastIndexByte(key, '.'); dot > 0 {
				tbl := p.engine.ResolveRootTable(key[:dot])
				col := strings.ToLower(strings.TrimSpace(key[dot+1:]))

				if restoredHeld[tbl] != nil && restoredHeld[tbl][col] {
					p.holdYAMLDiffs[holdDiffKey(tbl, col)] = diff
				}
			}
		}
	}

	p.identities = copyIdentities(snap.Identities, p.engine.ResolveRootTable)

	switch {
	// the oids of another database say nothing about these tables, so the live ones stand.
	case snap.SourceID != "" && p.sourceID != "" && snap.SourceID != p.sourceID:
	case len(snap.SourceTables) > 0:
		p.sourceTables = cloneSourceTables(snap.SourceTables)
	case len(snap.Identities) > 0:
		p.sourceTables = sourceTablesFromIdentities(snap.Identities)
	}

	p.hashScopes = cloneScopes(snap.HashScopes)
	p.engine.SetHashScopes(p.hashScopes)

	p.recreated = make(map[string]bool, len(snap.RecreatedTables))
	for _, tbl := range snap.RecreatedTables {
		p.recreated[p.engine.ResolveRootTable(tbl)] = true
	}

	p.algorithm = snap.MaskingAlgorithm

	// Compare the current policy with the saved SHA. Rules added directly to held
	// columns may release those columns without changing the policy for copied data.
	if p.provenance != nil && snap.PolicySHA != "" && snap.PolicySHA != p.provenance.MaskingPolicySHA &&
		!p.matchesPolicyWithoutHeldRules(snap) {
		p.policySHAMismatched = true
	}
}

func (p *Pipeline) matchesPolicyWithoutHeldRules(snap PipelineStateSnapshot) bool {
	if !snap.HeldPromotion || len(snap.HeldColumns) == 0 {
		return false
	}

	current := p.engine.Config()
	cfg := *current
	cfg.Rules = make([]models.MaskingRule, 0, len(current.Rules))

	for _, rule := range current.Rules {
		table := models.NormalizeTableName("", rule.Table)
		column := strings.ToLower(strings.TrimSpace(rule.Column))

		if column != "" && snap.HeldColumns[table][column] {
			continue
		}

		cfg.Rules = append(cfg.Rules, rule)
	}

	sha, err := masking.ComputePolicySHA(&cfg)

	return err == nil && sha == snap.PolicySHA
}

// ClearRecreated forgets that tables were dropped and created again on the source: a copy of
// them has just committed.
func (p *Pipeline) ClearRecreated(tables []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, tbl := range tables {
		delete(p.recreated, tbl)
	}
}

// checkAlgorithm refuses to add rows masked by this build to a target masked by another version of
// the masking algorithm, unless the start empties every copied table and copies it again (recopies).
// A consumer without a pipeline has restored no state to refuse.
func (p *Pipeline) checkAlgorithm(recopies bool) error {
	if p == nil {
		return nil
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	return checkMaskingAlgorithm(p.algorithm, recopies)
}

// recordCopiedAlgorithm records that the target holds rows masked by this build: a copy that rewrote
// it is committing.
func (p *Pipeline) recordCopiedAlgorithm() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.algorithm = masking.AlgorithmVersion
	p.policySHAMismatched = false
}

// PolicySHAMismatched reports whether the target was populated under a different masking policy
// SHA and has not been re-copied yet.
func (p *Pipeline) PolicySHAMismatched() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return p.policySHAMismatched
}

// ApplyNewColumnPolicy runs the C6 new-column policy on columns about to be created on the
// target, exactly as HandleSchemaSnapshot does for columns added mid-stream: a column covered by
// a rule, the baseline or a dynamic rule passes, auto_obfuscate records a dynamic rule, and
// fail_closed records a hold. The known schema is left unchanged.
func (p *Pipeline) ApplyNewColumnPolicy(newCols []NewColumnChange) []*masking.NewColumnDriftResult {
	p.mu.Lock()
	defer p.mu.Unlock()

	drifts := p.applyNewColumnPolicyLocked(newCols)
	p.recordIdentitiesLocked(p.knownSchema)

	return drifts
}

// MarkPendingResync lists table in pending_resync_tables, unless the table is excluded.
func (p *Pipeline) MarkPendingResync(table string) {
	qn := models.NormalizeTableName("", table)
	if p.engine.IsTableExcluded(qn) {
		return
	}

	p.mu.Lock()
	p.pendingResync[qn] = true
	p.mu.Unlock()
}

// IsHeld reports whether the pipeline currently has an active fail_closed hold.
func (p *Pipeline) IsHeld() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return p.heldPromotion
}

// HoldYAMLDiffs returns the sorted GitOps YAML snippets for all currently held columns.
func (p *Pipeline) HoldYAMLDiffs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if len(p.holdYAMLDiffs) == 0 {
		return nil
	}

	keys := make([]string, 0, len(p.holdYAMLDiffs))
	for k := range p.holdYAMLDiffs {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	out := make([]string, 0, len(keys))

	for _, k := range keys {
		if d := strings.TrimSpace(p.holdYAMLDiffs[k]); d != "" {
			out = append(out, d)
		}
	}

	return out
}

// ApproveColumn explicitly approves a previously held column for pass-through after GitOps PR
// review, adding it to knownColumns and releasing the hold once all held columns are approved.
func (p *Pipeline) ApproveColumn(table, column string) {
	_ = p.ApproveColumnWithOptions(table, column, ApproveColumnOptions{AllowUnmasked: true})
}

// ApproveColumnWithOptions approves a previously held column either by applying an explicit
// dynamic masking rule (opts.Rule) or by allowing unmasked pass-through (opts.AllowUnmasked).
// Calling without either returns ErrApprovalRuleRequired to prevent accidental unmasked leaks.
func (p *Pipeline) ApproveColumnWithOptions(table, column string, opts ApproveColumnOptions) error {
	qn := p.engine.ResolveRootTable(table)
	col := strings.ToLower(strings.TrimSpace(column))
	ruleStr := strings.TrimSpace(opts.Rule)

	var (
		hasRule   bool
		transform string
	)

	if ruleStr != "" {
		normalized, err := NormalizeApproveTransform(ruleStr)
		if err != nil {
			return err
		}

		hasRule = true
		transform = normalized
	}

	if !hasRule && !opts.AllowUnmasked {
		return ErrApprovalRuleRequired
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.heldColumns[qn] == nil || !p.heldColumns[qn][col] {
		return fmt.Errorf("%w: %s.%s", ErrColumnNotHeld, qn, col)
	}

	if hasRule {
		p.keepTableKnownLocked(qn)
		delete(p.knownColumns[qn], col)

		if p.dynamicRules[qn] == nil {
			p.dynamicRules[qn] = make(map[string]models.MaskingRule)
		}

		p.dynamicRules[qn][col] = models.MaskingRule{
			Table:     qn,
			Column:    col,
			Transform: transform,
		}
	}

	if !hasRule {
		if p.knownColumns[qn] == nil {
			p.knownColumns[qn] = make(map[string]bool)
		}

		p.knownColumns[qn][col] = true
		delete(p.dynamicRules[qn], col)
	}

	if p.heldColumns[qn] != nil {
		delete(p.heldColumns[qn], col)

		if len(p.heldColumns[qn]) == 0 {
			delete(p.heldColumns, qn)
		}
	}

	delete(p.holdYAMLDiffs, holdDiffKey(qn, col))

	if len(p.heldColumns) == 0 && p.heldPromotion {
		p.heldPromotion = false
		p.holdReasons = nil
		clear(p.holdYAMLDiffs)
	}

	p.recordIdentitiesLocked(p.knownSchema)

	return nil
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
// deterministic engine as initial copy and C6 drift policy. Slot lag never blocks an event.
func (p *Pipeline) ProcessCDCEvent(ev CDCEvent) (*ApplyResult, error) {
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

// SetKnownExtras stores introspected pg_catalog extras for the pipeline's current known schema.
func (p *Pipeline) SetKnownExtras(extras *SchemaExtras) {
	p.mu.Lock()
	p.knownExtras = extras
	p.mu.Unlock()
}

// HandleSchemaSnapshot runs CatalogDiffFallback against the previous schema, queues automatic
// table resyncs for breaking DDL, and enforces C6 drift policy on newly added columns.
// Under fail_closed, held columns are NEVER added to knownColumns so subsequent rows continue
// to be held until explicitly approved.
func (p *Pipeline) HandleSchemaSnapshot(
	currSchema *models.DatabaseSchema,
) (*CatalogDiffResult, []*masking.NewColumnDriftResult, error) {
	return p.HandleSchemaSnapshotWithExtras(currSchema, nil)
}

// HandleSchemaSnapshotWithExtras runs CatalogDiffFallbackWithExtras against the previous schema
// and extras, updating knownExtras alongside knownSchema.
func (p *Pipeline) HandleSchemaSnapshotWithExtras(
	currSchema *models.DatabaseSchema,
	currExtras *SchemaExtras,
) (*CatalogDiffResult, []*masking.NewColumnDriftResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	diff := CatalogDiffFallbackWithExtras(p.knownSchema, currSchema, p.knownExtras, currExtras)
	now := time.Now().UTC().Truncate(time.Second)

	if len(diff.Changes) > 0 {
		p.lastDDLAt = &now
	}

	for _, tbl := range diff.ResyncTables {
		if !p.engine.IsTableExcluded(tbl) {
			p.pendingResync[tbl] = true
		}
	}

	if currSchema != nil {
		p.engine.SetSchema(currSchema)
	}

	hadHeld := len(p.heldColumns) > 0

	p.forgetDroppedLocked(diff.Changes)

	// a column dropped and added again under the same name, or a table dropped and created again,
	// shows no change of names: its catalog identity is what tells it is new.
	renewed := p.renewChangedIdentitiesLocked(currSchema)
	p.releaseEmptyHoldLocked(hadHeld)
	p.reinferChangedTypesLocked(diff.Changes, currSchema)

	drifts := p.applyNewColumnPolicyLocked(append(append([]NewColumnChange(nil), diff.NewColumns...), renewed...))

	p.knownSchema = currSchema
	p.knownExtras = currExtras
	p.recordIdentitiesLocked(currSchema)
	p.recordSourceTablesLocked(currSchema)
	p.engine.SetHashScopes(p.hashScopes)

	return diff, drifts, nil
}

// forgetDroppedLocked forgets the baseline entry, the dynamic rule and any hold of every column and
// table the source dropped, so one added again later is a new column and goes through
// new_column_policy. A dropped partition is not a key of that state, its root keeps its entries.
func (p *Pipeline) forgetDroppedLocked(changes []DDLChange) {
	hadHeld := len(p.heldColumns) > 0

	for _, ch := range changes {
		if p.engine.IsTableExcluded(ch.Table) {
			continue
		}

		switch ch.Kind {
		case ddlKindDropTable:
			p.forgetTableLocked(ch.Table)
		case ddlKindDropColumn:
			p.forgetColumnLocked(p.engine.ResolveRootTable(ch.Table), strings.ToLower(strings.TrimSpace(ch.Column)))
		}
	}

	p.releaseEmptyHoldLocked(hadHeld)
}

// ReconcileWithSource brings restored masking state up to the live source schema on a start. A
// table or column whose catalog identity changed was dropped and created again while CDC was down:
// its state is forgotten and it goes through new_column_policy now, so under fail_closed the start
// is held before any row. Entries for tables and columns the live schema does not have were dropped
// while CDC was down and are forgotten; backlog rows of those objects are never evaluated or
// written (Consumer.liveRow). Only the state changes; the target is never touched. It reports
// whether the state changed and has to be saved.
func (p *Pipeline) ReconcileWithSource(live *models.DatabaseSchema) bool {
	if live == nil {
		return false
	}

	liveCols := make(map[string]map[string]bool, len(live.Tables))

	for _, tbl := range live.Tables {
		cols := make(map[string]bool, len(tbl.Columns))
		for _, col := range tbl.Columns {
			cols[strings.ToLower(strings.TrimSpace(col.Name))] = true
		}

		liveCols[tbl.QualifiedName()] = cols
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	hadHeld := len(p.heldColumns) > 0
	renewed := p.renewChangedIdentitiesLocked(live)
	changed := len(renewed) > 0

	for table, cols := range p.stateColumnsLocked() {
		present, ok := liveCols[table]
		if !ok {
			p.forgetTableLocked(table)

			changed = true

			continue
		}

		for col := range cols {
			if !present[col] {
				p.forgetColumnLocked(table, col)

				changed = true
			}
		}
	}

	p.releaseEmptyHoldLocked(hadHeld)
	p.applyNewColumnPolicyLocked(renewed)
	p.recordIdentitiesLocked(live)
	p.recordSourceTablesLocked(live)
	p.engine.SetHashScopes(p.hashScopes)

	return changed
}

// stateColumnsLocked lists every table and column the baseline, the dynamic rules or the holds name. A
// table the baseline knows without any column (every column of it ruled, for example) is listed too.
func (p *Pipeline) stateColumnsLocked() map[string]map[string]bool {
	out := make(map[string]map[string]bool)

	add := func(table, col string) {
		if out[table] == nil {
			out[table] = make(map[string]bool)
		}

		out[table][col] = true
	}

	for table, cols := range p.knownColumns {
		if out[table] == nil {
			out[table] = make(map[string]bool)
		}

		for col := range cols {
			add(table, col)
		}
	}

	for table, rules := range p.dynamicRules {
		for col := range rules {
			add(table, col)
		}
	}

	for table, cols := range p.heldColumns {
		for col := range cols {
			add(table, col)
		}
	}

	return out
}

func (p *Pipeline) forgetTableLocked(table string) {
	delete(p.knownColumns, table)
	delete(p.dynamicRules, table)
	delete(p.heldColumns, table)
	delete(p.hashScopes, table)

	prefix := table + "."
	for k := range p.holdYAMLDiffs {
		if strings.HasPrefix(k, prefix) {
			delete(p.holdYAMLDiffs, k)
		}
	}
}

func (p *Pipeline) forgetColumnLocked(table, col string) {
	delete(p.knownColumns[table], col)
	delete(p.dynamicRules[table], col)
	delete(p.heldColumns[table], col)
	delete(p.hashScopes[table], col)
	delete(p.holdYAMLDiffs, holdDiffKey(table, col))

	if len(p.heldColumns[table]) == 0 {
		delete(p.heldColumns, table)
	}
}

// releaseEmptyHoldLocked releases a hold whose held columns were all forgotten: nothing is left to review.
func (p *Pipeline) releaseEmptyHoldLocked(hadHeld bool) {
	if hadHeld && len(p.heldColumns) == 0 && p.heldPromotion {
		p.heldPromotion = false
		p.holdReasons = nil
		clear(p.holdYAMLDiffs)
	}
}

func (p *Pipeline) applyNewColumnPolicyLocked(newCols []NewColumnChange) []*masking.NewColumnDriftResult {
	var drifts []*masking.NewColumnDriftResult

	for _, nc := range newCols {
		if p.engine.IsTableExcluded(nc.Table) {
			continue
		}

		tableKey := p.engine.ResolveRootTable(nc.Table)
		colLower := strings.ToLower(strings.TrimSpace(nc.Column.Name))

		// a configured rule does not put a column into the baseline: without the rule it is new again.
		if _, hasRule := p.engine.RuleFor(tableKey, colLower); hasRule {
			p.keepTableKnownLocked(tableKey)
			continue
		}

		if p.knownColumns[tableKey] != nil && p.knownColumns[tableKey][colLower] {
			continue
		}

		if p.dynamicRules[tableKey] != nil {
			if _, hasDyn := p.dynamicRules[tableKey][colLower]; hasDyn {
				continue
			}
		}

		drift := masking.HandleNewColumn(p.cfg, tableKey, nc.Column)
		drifts = append(drifts, drift)

		switch {
		case drift.HoldSnapshotPromotion:
			p.heldPromotion = true
			p.recordHeldColumnLocked(tableKey, colLower)
			p.recordHoldReasonLocked(drift.Warning)
			p.recordHoldYAMLDiffLocked(tableKey, colLower, drift.YAMLDiff)
			// do not add held columns to knownColumns; subsequent rows must also be held.
			continue

		case drift.Action == masking.DriftActionAutoObfuscated && drift.AppliedRule != nil:
			if p.dynamicRules[tableKey] == nil {
				p.dynamicRules[tableKey] = make(map[string]models.MaskingRule)
			}

			p.dynamicRules[tableKey][colLower] = *drift.AppliedRule
			// do not add auto-obfuscated columns to baseline knownColumns so dynamicRules
			// always remain authoritative across restarts.
			continue
		}

		if p.knownColumns[tableKey] == nil {
			p.knownColumns[tableKey] = make(map[string]bool)
		}

		p.knownColumns[tableKey][colLower] = true
	}

	return drifts
}

// Status returns the consolidated CDC status including slot lag, DDL capture state,
// pending automatic resync tables, snapshot promotion holds, and masking provenance.
func (p *Pipeline) Status() models.CDCStatus {
	var st models.CDCStatus
	if p.guard != nil {
		st = p.guard.Status()
	} else {
		st = models.CDCStatus{State: cdcStateStreaming}
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	st.DDLCaptureMode = p.ddlCaptureMode
	st.LastDDLAt = p.lastDDLAt
	st.HeldPromotion = p.heldPromotion

	if len(p.holdReasons) > 0 {
		st.HoldReasons = append([]string(nil), p.holdReasons...)
	}

	pending := make(map[string]bool, len(p.pendingResync)+len(p.recreated))
	maps.Copy(pending, p.pendingResync)
	maps.Copy(pending, p.recreated)

	if len(pending) > 0 {
		st.PendingResyncTables = sortedSet(pending)
	}

	for _, tbl := range sortedSet(p.recreated) {
		st.Alerts = append(st.Alerts, fmt.Sprintf("source table %s, or a column of it, was dropped and created again "+
			"under the same name; the target still holds rows of the dropped object, resync the table", tbl))
	}

	if p.policySHAMismatched {
		st.Alerts = append(st.Alerts, "masking policy SHA changed since the target was populated; "+
			"run force_resync with run_initial_copy before stamping new snapshots with the new policy SHA")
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

		// a configured rule wins over a dynamic one, and TransformRow has applied it.
		if _, configured := p.engine.RuleFor(qn, colLower); configured {
			continue
		}

		if rule.Transform == models.TransformDropColumn {
			delete(masked, col)
			continue
		}

		mv, trErr := p.engine.TransformValue(rule, val)
		if trErr != nil {
			masked[col] = p.engine.AutoObfuscateValue(p.engine.ResolveRootTable(qn), colLower, val)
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
	tableKey := p.engine.ResolveRootTable(qn)

	p.mu.Lock()
	defer p.mu.Unlock()

	knownCols, tableKnown := p.knownColumns[tableKey]

	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	if !tableKnown && policy == models.NewColumnPolicyFailClosed {
		p.heldPromotion = true

		for _, col := range keys {
			colLower := strings.ToLower(col)
			if _, ok := p.engine.RuleFor(qn, colLower); ok {
				continue
			}

			colSchema := p.resolveColumnSchemaLocked(qn, tableKey, colLower, row[col])
			drift := masking.HandleNewColumn(p.cfg, tableKey, colSchema)
			drifts = append(drifts, drift)

			p.recordHeldColumnLocked(tableKey, colLower)
			p.recordHoldReasonLocked(drift.Warning)
			p.recordHoldYAMLDiffLocked(tableKey, colLower, drift.YAMLDiff)
		}

		if len(drifts) == 0 {
			p.recordHoldReasonLocked(fmt.Sprintf(
				"unknown table %s detected under fail_closed policy; "+
					"snapshot promotion held until GitOps PR approval",
				tableKey,
			))
		}

		return drifts, nil, true
	}

	for _, col := range keys {
		colLower := strings.ToLower(col)

		if _, ok := p.engine.RuleFor(qn, colLower); ok {
			continue
		}

		if p.dynamicRules[tableKey] != nil {
			if _, ok := p.dynamicRules[tableKey][colLower]; ok {
				continue
			}
		}

		if tableKnown && knownCols[colLower] {
			continue
		}

		colSchema := p.resolveColumnSchemaLocked(qn, tableKey, colLower, row[col])
		drift := masking.HandleNewColumn(p.cfg, tableKey, colSchema)
		drifts = append(drifts, drift)

		switch {
		case drift.HoldSnapshotPromotion:
			held = true
			p.heldPromotion = true
			p.recordHeldColumnLocked(tableKey, colLower)
			p.recordHoldReasonLocked(drift.Warning)
			p.recordHoldYAMLDiffLocked(tableKey, colLower, drift.YAMLDiff)
			// never add held columns to knownCols so subsequent rows are also held.

		case drift.Action == masking.DriftActionAutoObfuscated && drift.AppliedRule != nil:
			if p.dynamicRules[tableKey] == nil {
				p.dynamicRules[tableKey] = make(map[string]models.MaskingRule)
			}

			p.dynamicRules[tableKey][colLower] = *drift.AppliedRule
		}
	}

	var dynRules map[string]models.MaskingRule
	if len(p.dynamicRules[tableKey]) > 0 {
		dynRules = make(map[string]models.MaskingRule, len(p.dynamicRules[tableKey]))
		for k, v := range p.dynamicRules[tableKey] {
			dynRules[k] = v
		}
	}

	return drifts, dynRules, held
}

// keepTableKnownLocked gives table a baseline entry without columns when it has none, so it does
// not count as an unknown table.
func (p *Pipeline) keepTableKnownLocked(table string) {
	if p.knownColumns[table] == nil {
		p.knownColumns[table] = make(map[string]bool)
	}
}

func (p *Pipeline) recordHeldColumnLocked(tableKey, colLower string) {
	if p.heldColumns[tableKey] == nil {
		p.heldColumns[tableKey] = make(map[string]bool)
	}

	p.heldColumns[tableKey][colLower] = true
}

func holdDiffKey(tableKey, colLower string) string {
	return tableKey + "." + colLower
}

func (p *Pipeline) recordHoldYAMLDiffLocked(tableKey, colLower, yamlDiff string) {
	trimmed := strings.TrimSpace(yamlDiff)
	if trimmed == "" {
		return
	}

	if p.holdYAMLDiffs == nil {
		p.holdYAMLDiffs = make(map[string]string)
	}

	p.holdYAMLDiffs[holdDiffKey(tableKey, colLower)] = trimmed
}

func (p *Pipeline) resolveColumnSchemaLocked(
	qn, tableKey, colLower string,
	val any,
) models.ColumnSchema {
	if p.knownSchema != nil {
		for _, target := range []string{qn, tableKey} {
			for _, tbl := range p.knownSchema.Tables {
				if tbl.QualifiedName() != target {
					continue
				}

				for _, col := range tbl.Columns {
					if strings.EqualFold(strings.TrimSpace(col.Name), colLower) {
						return col
					}
				}
			}
		}
	}

	return inferColumnSchema(colLower, val)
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

func cloneScopes(scopes map[string]map[string]masking.ColumnScope) map[string]map[string]masking.ColumnScope {
	out := make(map[string]map[string]masking.ColumnScope, len(scopes))
	for table, columns := range scopes {
		out[table] = maps.Clone(columns)
	}

	return out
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
