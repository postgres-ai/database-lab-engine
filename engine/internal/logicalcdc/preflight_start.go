/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	renamesCheck          = "source_renames"
	maskingStateCheck     = "target_masking_state"
	emptyProbeTimeout     = 5 * time.Second
	emptyProbeLockTimeout = "1s"
	emptyProbeStmtTimeout = "3s"
	emptyProbeSavepoint   = "sp_empty_probe"
	// emptyProbeBatch is how many tables one probe statement reads: the union all of a statement nests one
	// level per table in the parser, and thousands of them exceed the default max_stack_depth.
	emptyProbeBatch = 100
)

// targetRecordTablesQuery tells which tables that record replication slots the target has.
const targetRecordTablesQuery = `
select pg_catalog.to_regclass('_dblab_cdc.checkpoint') is not null,
       pg_catalog.to_regclass('_dblab_cdc.copy_pending') is not null
`

// checkStartPreflight grades the refusals and holds of a start with the checks the start runs: what to
// do with the replication slot and with a target masked by another version of the masking algorithm,
// masking rules the source table hierarchy cannot honour, and what the start, with the action it
// takes, makes of the masking state stored on the target, which is read once for all of them. A side
// that cannot be connected to is reported by its own connection check.
func checkStartPreflight(
	ctx context.Context, cfg ConsumerConfig, srcConnCfg, dstConnCfg *pgx.ConnConfig, report *PreflightReport,
) {
	source, err := pgx.ConnectConfig(ctx, srcConnCfg)
	if err != nil {
		return
	}

	defer func() { _ = source.Close(context.Background()) }()

	schema := checkSourceHierarchy(ctx, source, cfg, report)

	target, err := pgx.ConnectConfig(ctx, dstConnCfg)
	if err != nil {
		return
	}

	defer func() { _ = target.Close(context.Background()) }()

	stored := readStoredState(ctx, target)
	stored.action = checkStartPosition(ctx, source, target, cfg, stored, report)

	if schema != nil {
		stored.source = schema
		checkStoredState(ctx, source, target, cfg, stored, report)
	}
}

// checkSourceHierarchy fails on masking rules a start refuses because of how the source partitions or
// inherits its tables. It returns the source schema it read, nil when it read none.
func checkSourceHierarchy(
	ctx context.Context, source *pgx.Conn, cfg ConsumerConfig, report *PreflightReport,
) *models.DatabaseSchema {
	const check = "source_masking_hierarchy"

	// a masking config that cannot be used is reported by masking_config.
	engine, err := buildMaskingEngine(cfg.MaskingConfig, cfg.MaskingSalt)
	if err != nil {
		return nil
	}

	schema, err := IntrospectSchema(ctx, source)
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return nil
	}

	engine.SetSchema(schema)

	viaRoot, err := readPublishesViaRoot(ctx, source, cfg, queryServerVersionNum(ctx, source))
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return schema
	}

	if err := checkTableHierarchy(engine, schema.Tables, viaRoot); err != nil {
		report.add(check, preflightFail, err.Error())

		return schema
	}

	report.add(check, preflightPass, "the masking rules can be applied to every source table")

	return schema
}

// checkStartPosition takes the decisions a start takes about the replication slot and the masking
// algorithm version of the target from what the source and the target record. It returns the action
// of a start it does not refuse, and none when it refuses the start or cannot decide.
func checkStartPosition(
	ctx context.Context, source, target *pgx.Conn, cfg ConsumerConfig, stored storedState, report *PreflightReport,
) startAction {
	const check = "start_position"

	rec := slotRecord{inputs: startInputs{
		createSlot:       cfg.CreateSlot,
		runInitialCopy:   cfg.RunInitialCopy,
		forceResync:      cfg.ForceResync,
		explicitStartLSN: strings.TrimSpace(cfg.StartLSN) != "",
	}}

	if err := source.QueryRow(ctx, slotExistsQuery, cfg.SlotName).Scan(&rec.inputs.slotExists); err != nil {
		report.add(check, preflightFail, fmt.Sprintf("check replication slot %q: %v", cfg.SlotName, err))

		return ""
	}

	if err := readTargetRecords(ctx, target, cfg.SlotName, &rec); err != nil {
		report.add(check, preflightFail, err.Error())

		return ""
	}

	action, err := decideStartAction(rec.inputs)
	if err != nil {
		report.add(check, preflightFail, startError(err, cfg.SlotName, rec.otherSlot).Error())

		return ""
	}

	algorithm, err := stored.algorithm()
	if err == nil {
		err = checkMaskingAlgorithm(algorithm, rec.recopies(action))
	}

	if err != nil {
		report.add(check, preflightFail, err.Error())

		return ""
	}

	report.add(check, preflightPass, fmt.Sprintf("start action: %s", action))

	return action
}

// readTargetRecords fills rec in with what the target records about slot: its checkpoint, a pending
// copy and the other slot the target follows, if any. It creates nothing: a start creates missing state
// tables empty.
func readTargetRecords(ctx context.Context, target *pgx.Conn, slot string, rec *slotRecord) error {
	var hasCheckpoints, hasPendingCopies bool

	if err := target.QueryRow(ctx, targetRecordTablesQuery).Scan(&hasCheckpoints, &hasPendingCopies); err != nil {
		return fmt.Errorf("look up the CDC state of the target: %w", err)
	}

	if !hasCheckpoints {
		return nil
	}

	_, hasCheckpoint, err := loadCheckpoint(ctx, target, slot)
	if err != nil {
		return err
	}

	rec.inputs.hasCheckpoint = hasCheckpoint

	if !hasPendingCopies {
		return nil
	}

	if rec.inputs.copyPending, rec.pendingTruncate, err = loadCopyPending(ctx, target, slot); err != nil {
		return err
	}

	rec.otherSlot, err = followedSlot(ctx, target, slot)
	rec.inputs.followsOtherSlot = rec.otherSlot != ""

	return err
}

// storedState is the masking state stored on the target, read once for every check of it (err when it
// could not be read), with what the checks compare it with: the source database a start reads (empty
// when the source could not be identified), the schemas of both sides, and the action of the start
// (empty when the start is refused or what it does with the slot could not be decided).
type storedState struct {
	saved    PipelineStateSnapshot
	hasSaved bool
	err      error
	sourceID string
	source   *models.DatabaseSchema
	target   *models.DatabaseSchema
	action   startAction
}

// readStoredState reads the masking state stored on the target, including the per-slot rows of a
// target written before masking_state existed. It creates nothing.
func readStoredState(ctx context.Context, target *pgx.Conn) storedState {
	saved, hasSaved, err := loadMaskingState(ctx, target)

	return storedState{saved: saved, hasSaved: hasSaved, err: err}
}

// algorithm returns the masking algorithm version the stored state records: this build's when the
// target has no state, and none (0) for a state written before versions were.
func (s storedState) algorithm() (int, error) {
	if s.err != nil || !s.hasSaved {
		return masking.AlgorithmVersion, s.err
	}

	return s.saved.MaskingAlgorithm, nil
}

// readSides adds to a stored state what its checks compare it with: the schema of the target, and the
// name of the source database when the source cluster was identified (systemID). A failed read is the
// error of the state.
func (s storedState) readSides(ctx context.Context, source, target *pgx.Conn, systemID string) storedState {
	if s.err != nil || !s.hasSaved {
		return s
	}

	if s.target, s.err = IntrospectSchema(ctx, target); s.err != nil {
		s.err = fmt.Errorf("introspect target schema: %w", s.err)

		return s
	}

	if systemID != "" {
		s.sourceID, s.err = sourceDatabaseID(ctx, source, systemID)
	}

	return s
}

// unreviewedItem pairs a normalized state-key table name with the human-readable entry reported
// when fail_closed detects a table or column without a masking rule, baseline entry, or dynamic rule.
type unreviewedItem struct {
	table string
	label string
}

// storedStateGrade is what a start makes of the masking state stored on the target. A check without a
// name is not reported.
type storedStateGrade struct {
	renames PreflightCheck
	holds   PreflightCheck
	// pending are the renames the target follows; only the target can tell whether it can take them.
	pending []tableRename
	// unreviewed lists tables/columns that hold under fail_closed so checkStoredState can check
	// whether their source tables are currently empty when action.copies() is true.
	unreviewed []unreviewedItem
	engine     *masking.Engine
}

// checkStoredState fails where a start would refuse to follow what the source renamed (source_renames)
// or come up held (target_masking_state). It creates nothing.
func checkStoredState(
	ctx context.Context, source, target *pgx.Conn, cfg ConsumerConfig, stored storedState, report *PreflightReport,
) {
	in := stored.readSides(ctx, source, target, report.SystemID)
	grade := gradeStoredState(cfg, in)

	if grade.renames.Status != preflightFail && len(grade.pending) > 0 {
		if err := checkTargetRenames(ctx, target, grade.pending); err != nil {
			grade.renames = PreflightCheck{Name: renamesCheck, Status: preflightFail, Detail: err.Error()}
		}
	}

	if in.action.copies() && len(grade.unreviewed) > 0 && in.source != nil && grade.engine != nil {
		emptyTables, probeErrs := detectEmptySourceTables(ctx, source, grade.engine, in.source, grade.unreviewed)
		grade.holds = gradeUnreviewed(grade.unreviewed, in.action, emptyTables, probeErrs)
	}

	for _, chk := range []PreflightCheck{grade.renames, grade.holds} {
		if chk.Name != "" {
			report.add(chk.Name, chk.Status, chk.Detail)
		}
	}
}

// gradeStoredState restores the stored masking state into a pipeline built as a start builds it
// (restoreTargetState) and grades what the start makes of it. It reads nothing.
func gradeStoredState(cfg ConsumerConfig, in storedState) storedStateGrade {
	if in.err != nil {
		return storedStateGrade{holds: PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: in.err.Error()}}
	}

	if !in.hasSaved {
		return storedStateGrade{holds: PreflightCheck{
			Name: maskingStateCheck, Status: preflightPass, Detail: "the target has no stored masking state",
		}}
	}

	// the renames a start follows depend on the source database, and the holds on the renames.
	if in.sourceID == "" && in.saved.SourceID != "" {
		return storedStateGrade{holds: PreflightCheck{Name: maskingStateCheck, Status: preflightWarn, Detail: fmt.Sprintf(
			"not checked: the masking state was stored for source database %s, and the source could not be identified "+
				"(see source_replication_connection)", in.saved.SourceID)}}
	}

	// a masking config that cannot be used is reported by masking_config.
	engine, err := buildMaskingEngine(cfg.MaskingConfig, cfg.MaskingSalt)
	if err != nil {
		return storedStateGrade{}
	}

	pipe, err := NewPipeline(cfg.MaskingConfig, engine, in.source, nil, cfg.DDLCaptureMode)
	if err != nil {
		return storedStateGrade{holds: PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: err.Error()}}
	}

	pipe.sourceID = in.sourceID

	restored, err := restoreTargetState(pipe, in.saved, true, in.source)
	if errors.Is(err, ErrRenameNotApplicable) {
		return storedStateGrade{renames: PreflightCheck{Name: renamesCheck, Status: preflightFail, Detail: err.Error()}}
	}

	if err != nil {
		return storedStateGrade{holds: PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: err.Error()}}
	}

	renames := restored.renames.renames
	failClosed := cfg.MaskingConfig.EffectiveNewColumnPolicy() == models.NewColumnPolicyFailClosed

	holds, unreviewed := gradeHolds(pipe, renameTargetSchema(in.target, renames), in.source, failClosed, in.action)

	return storedStateGrade{
		renames:    gradeRenames(restored.renames),
		holds:      holds,
		pending:    renames,
		unreviewed: unreviewed,
		engine:     engine,
	}
}

// gradeRenames grades renames the masking rules cover. A renamed table that takes rules it did not
// have keeps the values written before on the target, which a start reports.
func gradeRenames(applied appliedRenames) PreflightCheck {
	if len(applied.warnings) > 0 {
		warnings := applied.warnings[:min(len(applied.warnings), preflightMaxTables)]

		return PreflightCheck{Name: renamesCheck, Status: preflightWarn, Detail: strings.Join(warnings, "; ")}
	}

	if len(applied.renames) == 0 {
		return PreflightCheck{Name: renamesCheck, Status: preflightPass,
			Detail: "the source renamed no table or column the target follows"}
	}

	names := make([]string, 0, len(applied.renames))
	for _, r := range applied.renames {
		names = append(names, r.to())
	}

	return PreflightCheck{Name: renamesCheck, Status: preflightPass, Detail: fmt.Sprintf(
		"a start follows %d source table(s) renamed while CDC was down, and the masking rules cover them: %s",
		len(names), firstOf(names))}
}

// gradeHolds runs new_column_policy on the columns the target lacks once it follows the renames, as a
// start does before it creates them (reconcileTargetSchema), and fails when the start comes up held.
// Under fail_closed it grades what holds CDC at its first row (gradeUnreviewed).
func gradeHolds(
	pipe *Pipeline, target, source *models.DatabaseSchema, failClosed bool, action startAction,
) (PreflightCheck, []unreviewedItem) {
	pipe.ApplyNewColumnPolicy(CatalogDiffFallback(target, source).NewColumns)

	if pipe.IsHeld() {
		return PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: heldDetail(pipe.ExportState())}, nil
	}

	var unreviewed []unreviewedItem
	if failClosed {
		unreviewed = pipe.unreviewedColumns(source)
	}

	if len(unreviewed) == 0 {
		return PreflightCheck{Name: maskingStateCheck, Status: preflightPass,
			Detail: "a start restores the stored masking state without a hold"}, nil
	}

	return gradeUnreviewed(unreviewed, action, nil, nil), unreviewed
}

// gradeUnreviewed grades what holds CDC at its first row under fail_closed. A start that copies comes
// up held when any unreviewed table has rows: the first row is a copied one, and the copy stops before
// it commits anything. Tables confirmed to have no rows to copy on the source are skipped by the copy,
// so like a start that streams they warn that the first replicated row holds CDC. Probe errors fail
// closed with the query error rather than misdirecting the operator to masking rules.
func gradeUnreviewed(
	unreviewed []unreviewedItem,
	action startAction,
	emptyTables map[string]bool,
	probeErrs map[string]error,
) PreflightCheck {
	if !action.copies() {
		labels := unreviewedLabels(unreviewed)

		return PreflightCheck{Name: maskingStateCheck, Status: preflightWarn, Detail: fmt.Sprintf(
			"%d table(s) or column(s) have no masking rule, baseline entry or dynamic rule, so under fail_closed their "+
				"first row holds CDC: %s", len(labels), firstOf(labels))}
	}

	var blocking, deferred, unchecked []string

	seenErrTable := make(map[string]bool)

	for _, item := range unreviewed {
		if err, hasErr := probeErrs[item.table]; hasErr && err != nil {
			if !seenErrTable[item.table] {
				seenErrTable[item.table] = true

				unchecked = append(unchecked, fmt.Sprintf("%s: %v", item.table, err))
			}

			continue
		}

		if emptyTables[item.table] {
			deferred = append(deferred, item.label)
			continue
		}

		blocking = append(blocking, item.label)
	}

	if len(blocking) > 0 {
		return PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: fmt.Sprintf(
			"a start comes up held: under fail_closed the initial copy it runs (%s) holds at its first row of %d table(s) "+
				"or column(s) without a masking rule, baseline entry or dynamic rule, and commits nothing; add masking "+
				"rules for them: %s", action, len(blocking), firstOf(blocking))}
	}

	if len(unchecked) > 0 {
		sort.Strings(unchecked)

		return PreflightCheck{Name: maskingStateCheck, Status: preflightFail, Detail: fmt.Sprintf(
			"could not check whether %d unreviewed table(s) are empty before the initial copy (%s): %s",
			len(unchecked), action, strings.Join(unchecked[:min(len(unchecked), preflightMaxTables)], "; "))}
	}

	return PreflightCheck{Name: maskingStateCheck, Status: preflightWarn, Detail: fmt.Sprintf(
		"%d table(s) or column(s) have no masking rule, baseline entry or dynamic rule; their source tables currently "+
			"have no rows to copy so the initial copy (%s) skips them, and under fail_closed the first replicated row "+
			"holds CDC: %s",
		len(deferred), action, firstOf(deferred))}
}

func unreviewedLabels(items []unreviewedItem) []string {
	labels := make([]string, len(items))
	for i, item := range items {
		labels[i] = item.label
	}

	return labels
}

// detectEmptySourceTables tells which state-key tables of unreviewed have no row on source in the concrete
// tables the initial copy reads for them. A key the copy reads no table for is empty without a query. The
// others are probed in one read-only transaction bounded by emptyProbeTimeout, lock_timeout and
// statement_timeout, with one statement per emptyProbeBatch tables, so a partition tree costs a few round
// trips rather than several per partition. Errors are returned per key, so the caller fails closed with the
// query error.
func detectEmptySourceTables(
	ctx context.Context,
	source *pgx.Conn,
	engine *masking.Engine,
	schema *models.DatabaseSchema,
	unreviewed []unreviewedItem,
) (map[string]bool, map[string]error) {
	concrete := concreteTablesByKey(engine, schema, unreviewed)
	empty := make(map[string]bool, len(concrete))
	probeErrs := make(map[string]error)

	var probed []string

	for _, key := range slices.Sorted(maps.Keys(concrete)) {
		if len(concrete[key]) == 0 {
			empty[key] = true
			continue
		}

		probed = append(probed, key)
	}

	if len(probed) == 0 {
		return empty, probeErrs
	}

	probeCtx, cancel := context.WithTimeout(ctx, emptyProbeTimeout)
	defer cancel()

	tx, err := beginEmptyProbe(probeCtx, source)
	if err != nil {
		for _, key := range probed {
			probeErrs[key] = err
		}

		return empty, probeErrs
	}

	defer func() { _ = tx.Rollback(context.Background()) }()

	for _, key := range probed {
		hasRows, err := probeHasRows(probeCtx, tx, concrete[key])
		if err != nil {
			probeErrs[key] = err
			continue
		}

		if !hasRows {
			empty[key] = true
		}
	}

	return empty, probeErrs
}

// concreteTablesByKey maps every state-key table of unreviewed to the tables the initial copy reads for it:
// not partitioned, not excluded, and with a writable column. A key the copy reads no table for maps to nil.
func concreteTablesByKey(
	engine *masking.Engine, schema *models.DatabaseSchema, unreviewed []unreviewedItem,
) map[string][]models.TableSchema {
	concrete := make(map[string][]models.TableSchema, len(unreviewed))
	for _, item := range unreviewed {
		concrete[item.table] = nil
	}

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		if tbl.IsPartitioned || engine.IsTableExcluded(qn) ||
			len(filterWritableColumns(engine.FilterActiveColumns(qn, tbl.Columns))) == 0 {
			continue
		}

		key := engine.ResolveRootTable(qn)
		if tables, needed := concrete[key]; needed {
			concrete[key] = append(tables, tbl)
		}
	}

	return concrete
}

// beginEmptyProbe begins the read-only transaction of the probe and sets its lock and statement timeouts.
func beginEmptyProbe(ctx context.Context, source *pgx.Conn) (pgx.Tx, error) {
	tx, err := source.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}

	timeouts := fmt.Sprintf("set local lock_timeout = '%s'; set local statement_timeout = '%s'",
		emptyProbeLockTimeout, emptyProbeStmtTimeout)

	if _, err := tx.Exec(ctx, timeouts); err != nil {
		_ = tx.Rollback(context.Background())

		return nil, err
	}

	return tx, nil
}

// probeHasRows reports whether any of tables has a row. Each statement reads up to emptyProbeBatch tables
// in order and stops at the first row. The statements run under one savepoint, so an error leaves the
// transaction usable for the next key, and its release keeps the probe of every key at one subtransaction.
func probeHasRows(ctx context.Context, tx pgx.Tx, tables []models.TableSchema) (bool, error) {
	if _, err := tx.Exec(ctx, "savepoint "+emptyProbeSavepoint); err != nil {
		return false, err
	}

	for batch := range slices.Chunk(tables, emptyProbeBatch) {
		var hasRows bool

		if err := tx.QueryRow(ctx, anyRowQuery(batch)).Scan(&hasRows); err != nil {
			_, _ = tx.Exec(ctx, "rollback to savepoint "+emptyProbeSavepoint)

			return false, err
		}

		if hasRows {
			_, _ = tx.Exec(ctx, "release savepoint "+emptyProbeSavepoint)

			return true, nil
		}
	}

	_, _ = tx.Exec(ctx, "release savepoint "+emptyProbeSavepoint)

	return false, nil
}

// anyRowQuery returns a statement that tells whether any of tables, each read without its children, has a row.
func anyRowQuery(tables []models.TableSchema) string {
	reads := make([]string, len(tables))
	for i, tbl := range tables {
		reads[i] = "select 1 from only " + quoteQualifiedTable(tbl.Schema, tbl.Name)
	}

	return "select exists (" + strings.Join(reads, " union all ") + ")"
}

func heldDetail(state PipelineStateSnapshot) string {
	var held []string

	for table, cols := range state.HeldColumns {
		for col := range cols {
			held = append(held, table+"."+col)
		}
	}

	sort.Strings(held)

	parts := []string{"a start comes up held; add masking rules for the held columns or approve them with " +
		"POST /cdc/approve-column"}

	if len(held) > 0 {
		parts = append(parts, fmt.Sprintf("%d held column(s): %s", len(held), firstOf(held)))
	}

	if len(state.HoldReasons) > 0 {
		reasons := make([]string, 0, len(state.HoldReasons))
		for _, reason := range state.HoldReasons {
			reasons = append(reasons, fmt.Sprintf("%q", reason))
		}

		parts = append(parts, "hold reasons: "+firstOf(reasons))
	}

	return strings.Join(parts, "; ")
}

// firstOf joins the first preflightMaxTables items.
func firstOf(items []string) string {
	return strings.Join(items[:min(len(items), preflightMaxTables)], ", ")
}

// renameTargetSchema returns a copy of target, the schema of the target database, with the names a
// start gives its tables and columns when it follows renames (Consumer.renameTarget). Target tables are
// found by name: their oids are the target's own.
func renameTargetSchema(target *models.DatabaseSchema, renames []tableRename) *models.DatabaseSchema {
	if target == nil || len(renames) == 0 {
		return target
	}

	byName := make(map[string]tableRename, len(renames))
	for _, r := range renames {
		byName[r.from()] = r
	}

	out := &models.DatabaseSchema{Tables: make([]models.TableSchema, len(target.Tables))}

	for i, tbl := range target.Tables {
		if r, ok := byName[tbl.QualifiedName()]; ok {
			tbl = renameColumns(tbl, r)
			tbl.Schema, tbl.Name = r.toSchema, r.toName
		}

		out.Tables[i] = tbl
	}

	return out
}

// checkTargetRenames fails where the target cannot follow renames (renameTargetTables,
// renameTargetColumns): another relation or column has a new name. It changes nothing.
func checkTargetRenames(ctx context.Context, target *pgx.Conn, renames []tableRename) error {
	moved, err := targetTableRenames(ctx, target, renames)
	if err != nil {
		return err
	}

	for _, r := range renames {
		if r.partition || len(r.columns) == 0 {
			continue
		}

		// a start renames the table before its columns, so they are read where the table is now.
		table := quoteQualifiedTable(r.toSchema, r.toName)
		if slices.ContainsFunc(moved, func(m tableRename) bool { return m.oid == r.oid }) {
			table = quoteQualifiedTable(r.fromSchema, r.fromName)
		}

		if _, err := targetColumnRenames(ctx, target, table, r); err != nil {
			return err
		}
	}

	return nil
}

// unreviewedColumns lists what holds at its first row under fail_closed (evaluateRowDrift): every table
// of schema the masking state has no baseline entry for, and every column of the others without a
// configured rule, baseline entry or dynamic rule. Excluded tables, partitions, which take the state of
// their root, and generated columns, which no copied or streamed row carries, are left out.
func (p *Pipeline) unreviewedColumns(schema *models.DatabaseSchema) []unreviewedItem {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var out []unreviewedItem

	for _, tbl := range schema.Tables {
		key, isKey := p.stateKeyOf(tbl)
		if !isKey {
			continue
		}

		known, tableKnown := p.knownColumns[key]
		if !tableKnown {
			out = append(out, unreviewedItem{
				table: key,
				label: key + " (a table the masking state does not know)",
			})

			continue
		}

		for _, col := range tbl.Columns {
			if col.Generated {
				continue
			}

			name := strings.ToLower(strings.TrimSpace(col.Name))
			_, ruled := p.engine.RuleFor(key, name)
			_, dynamic := p.dynamicRules[key][name]

			if !ruled && !dynamic && !known[name] {
				out = append(out, unreviewedItem{
					table: key,
					label: key + "." + name,
				})
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].label < out[j].label
	})

	return out
}
