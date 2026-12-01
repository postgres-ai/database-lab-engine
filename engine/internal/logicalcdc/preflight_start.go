/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// targetRecordTablesQuery tells which tables that record replication slots the target has.
const targetRecordTablesQuery = `
select pg_catalog.to_regclass('_dblab_cdc.checkpoint') is not null,
       pg_catalog.to_regclass('_dblab_cdc.copy_pending') is not null
`

// checkStartPreflight grades two refusals of a start with the checks the start runs: what to do with
// the replication slot, and masking rules the source table hierarchy cannot honour. A side that
// cannot be connected to is reported by its own connection check.
func checkStartPreflight(
	ctx context.Context, cfg ConsumerConfig, srcConnCfg, dstConnCfg *pgx.ConnConfig, report *PreflightReport,
) {
	source, err := pgx.ConnectConfig(ctx, srcConnCfg)
	if err != nil {
		return
	}

	defer func() { _ = source.Close(context.Background()) }()

	checkSourceHierarchy(ctx, source, cfg, report)

	target, err := pgx.ConnectConfig(ctx, dstConnCfg)
	if err != nil {
		return
	}

	defer func() { _ = target.Close(context.Background()) }()

	checkStartPosition(ctx, source, target, cfg, report)
}

// checkSourceHierarchy fails on masking rules a start refuses because of how the source partitions or
// inherits its tables.
func checkSourceHierarchy(ctx context.Context, source *pgx.Conn, cfg ConsumerConfig, report *PreflightReport) {
	const check = "source_masking_hierarchy"

	// a masking config that cannot be used is reported by masking_config.
	engine, err := buildMaskingEngine(cfg.MaskingConfig, cfg.MaskingSalt)
	if err != nil {
		return
	}

	schema, err := IntrospectSchema(ctx, source)
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	engine.SetSchema(schema)

	viaRoot, err := readPublishesViaRoot(ctx, source, cfg, queryServerVersionNum(ctx, source))
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	if err := checkTableHierarchy(engine, schema.Tables, viaRoot); err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	report.add(check, preflightPass, "the masking rules can be applied to every source table")
}

// checkStartPosition takes the decision a start takes about the replication slot from what the source
// and the target record.
func checkStartPosition(ctx context.Context, source, target *pgx.Conn, cfg ConsumerConfig, report *PreflightReport) {
	const check = "start_position"

	inputs := startInputs{
		createSlot:       cfg.CreateSlot,
		runInitialCopy:   cfg.RunInitialCopy,
		forceResync:      cfg.ForceResync,
		explicitStartLSN: strings.TrimSpace(cfg.StartLSN) != "",
	}

	if err := source.QueryRow(ctx, slotExistsQuery, cfg.SlotName).Scan(&inputs.slotExists); err != nil {
		report.add(check, preflightFail, fmt.Sprintf("check replication slot %q: %v", cfg.SlotName, err))

		return
	}

	otherSlot, err := readTargetRecords(ctx, target, cfg.SlotName, &inputs)
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	action, err := decideStartAction(inputs)
	if err != nil {
		report.add(check, preflightFail, startError(err, cfg.SlotName, otherSlot).Error())

		return
	}

	report.add(check, preflightPass, fmt.Sprintf("start action: %s", action))
}

// readTargetRecords fills in what the target records about slot and returns the other slot it follows,
// if any. It creates nothing: a start creates missing state tables empty.
func readTargetRecords(ctx context.Context, target *pgx.Conn, slot string, inputs *startInputs) (string, error) {
	var hasCheckpoints, hasPendingCopies bool

	if err := target.QueryRow(ctx, targetRecordTablesQuery).Scan(&hasCheckpoints, &hasPendingCopies); err != nil {
		return "", fmt.Errorf("look up the CDC state of the target: %w", err)
	}

	if !hasCheckpoints {
		return "", nil
	}

	_, hasCheckpoint, err := loadCheckpoint(ctx, target, slot)
	if err != nil {
		return "", err
	}

	inputs.hasCheckpoint = hasCheckpoint

	if !hasPendingCopies {
		return "", nil
	}

	if inputs.copyPending, _, err = loadCopyPending(ctx, target, slot); err != nil {
		return "", err
	}

	otherSlot, err := followedSlot(ctx, target, slot)
	inputs.followsOtherSlot = otherSlot != ""

	return otherSlot, err
}
