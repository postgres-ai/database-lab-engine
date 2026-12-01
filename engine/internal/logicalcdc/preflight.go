/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	preflightPass = "pass"
	preflightWarn = "warn"
	preflightFail = "fail"

	minLogicalCDCPGMajor  = 13
	pgVersionMajorDivisor = 10000
	preflightTimeout      = 15 * time.Second
	preflightMaxTables    = 10
)

// sourceRoleQuery reads the attributes that allow replication. RDS and Aurora grant it through
// membership in rds_replication and leave rolreplication unset.
const sourceRoleQuery = `
select r.rolsuper, r.rolreplication, exists(
    select 1 from pg_catalog.pg_roles g
    where g.rolname = 'rds_replication' and pg_catalog.pg_has_role(r.oid, g.oid, 'member')
)
from pg_catalog.pg_roles r
where r.rolname = current_user
`

// PreflightCheck represents one graded prerequisite check for logical CDC.
type PreflightCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// PreflightReport summarizes all read-only prerequisite checks before starting logical CDC.
type PreflightReport struct {
	OK           bool             `json:"ok"`
	SystemID     string           `json:"system_id,omitempty"`
	Timeline     int32            `json:"timeline,omitempty"`
	Checks       []PreflightCheck `json:"checks"`
	CheckedAtUTC time.Time        `json:"checked_at_utc"`
}

func (r *PreflightReport) add(name, status, detail string) {
	r.Checks = append(r.Checks, PreflightCheck{
		Name:   name,
		Status: status,
		Detail: detail,
	})

	if status == preflightFail {
		r.OK = false
	}
}

// CheckPreflight validates source, target, replication protocol, and masking prerequisites without
// creating or modifying any slot, publication, trigger, or table.
func CheckPreflight(ctx context.Context, cfg ConsumerConfig) (*PreflightReport, error) {
	report := &PreflightReport{
		OK:           true,
		CheckedAtUTC: time.Now().UTC().Truncate(time.Second),
	}

	if err := cfg.Validate(); err != nil {
		report.add("config", preflightFail, err.Error())

		return report, nil
	}

	c := cfg.withDefaults()

	if _, err := buildMaskingEngine(c.MaskingConfig, c.MaskingSalt); err != nil {
		report.add("masking_config", preflightFail, err.Error())
	} else {
		report.add("masking_config", preflightPass, "masking policy and salt validated")
	}

	srcConnCfg, err := resolveConnConfig(connSideSource, c.SourceDSN, connRefs{
		passwordEnv: c.SourcePasswordEnv, sslPasswordEnv: c.SourceSSLPasswordEnv,
	})
	if err != nil {
		report.add("source_dsn", preflightFail, err.Error())

		return report, nil
	}

	dstConnCfg, err := resolveConnConfig(connSideTarget, c.TargetDSN, connRefs{
		passwordEnv: c.TargetPasswordEnv, sslPasswordEnv: c.TargetSSLPasswordEnv,
	})
	if err != nil {
		report.add("target_dsn", preflightFail, err.Error())

		return report, nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	checkSourcePreflight(checkCtx, c, srcConnCfg, report)
	checkReplicationPreflight(checkCtx, srcConnCfg, report)
	checkTargetPreflight(checkCtx, dstConnCfg, report)
	checkStartPreflight(checkCtx, c, srcConnCfg, dstConnCfg, report)

	return report, nil
}

func checkSourcePreflight(ctx context.Context, cfg ConsumerConfig, srcConnCfg *pgx.ConnConfig, report *PreflightReport) {
	conn, err := pgx.ConnectConfig(ctx, srcConnCfg)
	if err != nil {
		report.add("source_connect", preflightFail, redactConnErr(err))

		return
	}

	defer func() { _ = conn.Close(context.Background()) }()

	report.add("source_connect", preflightPass, "connected to source PostgreSQL")

	checkSourceVersionAndWAL(ctx, conn, report)
	checkSourceSlotsAndRole(ctx, conn, cfg, report)
	checkSourcePublication(ctx, conn, cfg, report)
	checkSourceReplicaIdentity(ctx, conn, cfg, report)
}

func checkSourceVersionAndWAL(ctx context.Context, conn *pgx.Conn, report *PreflightReport) {
	var verNum int

	if err := conn.QueryRow(ctx, "select current_setting('server_version_num')::int").Scan(&verNum); err != nil {
		report.add("source_version", preflightFail, err.Error())
	} else {
		major := verNum / pgVersionMajorDivisor
		if major < minLogicalCDCPGMajor {
			report.add(
				"source_version",
				preflightFail,
				fmt.Sprintf("PostgreSQL %d is below minimum supported major %d", major, minLogicalCDCPGMajor),
			)
		} else {
			report.add("source_version", preflightPass, fmt.Sprintf("PostgreSQL %d", major))
		}
	}

	var walLevel string
	if err := conn.QueryRow(ctx, "select current_setting('wal_level')").Scan(&walLevel); err != nil {
		report.add("source_wal_level", preflightFail, err.Error())

		return
	}

	if walLevel != "logical" {
		report.add("source_wal_level", preflightFail, fmt.Sprintf("wal_level is %q, must be logical", walLevel))

		return
	}

	report.add("source_wal_level", preflightPass, "logical")
}

func checkSourceSlotsAndRole(ctx context.Context, conn *pgx.Conn, cfg ConsumerConfig, report *PreflightReport) {
	var maxSlots, usedSlots int

	err := conn.QueryRow(
		ctx,
		"select current_setting('max_replication_slots')::int, (select count(*) from pg_replication_slots)::int",
	).Scan(&maxSlots, &usedSlots)

	slotsFull := err == nil && usedSlots >= maxSlots

	switch {
	case err != nil:
		report.add("source_replication_slots", preflightWarn, err.Error())
	case usedSlots >= maxSlots:
		report.add("source_replication_slots", preflightWarn, fmt.Sprintf("%d/%d replication slots in use", usedSlots, maxSlots))
	default:
		report.add("source_replication_slots", preflightPass, fmt.Sprintf("%d/%d replication slots in use", usedSlots, maxSlots))
	}

	var keepSize string

	err = conn.QueryRow(ctx, "select current_setting('max_slot_wal_keep_size')").Scan(&keepSize)

	switch {
	case err != nil:
		report.add("source_max_slot_wal_keep_size", preflightWarn, err.Error())
	case keepSize == "-1":
		report.add("source_max_slot_wal_keep_size", preflightWarn, "unlimited (-1); set a bound to protect source disk")
	default:
		report.add("source_max_slot_wal_keep_size", preflightPass, keepSize)
	}

	var isSuper, hasRepl, hasRDSRepl bool

	err = conn.QueryRow(ctx, sourceRoleQuery).Scan(&isSuper, &hasRepl, &hasRDSRepl)

	switch {
	case err != nil:
		report.add("source_role", preflightWarn, err.Error())
	case !isSuper && !hasRepl && !hasRDSRepl:
		report.add("source_role", preflightFail, "current_user lacks REPLICATION privilege")
	default:
		report.add("source_role", preflightPass, "replication privilege granted")
	}

	var (
		slotActive bool
		walStatus  string
	)

	err = conn.QueryRow(
		ctx,
		"select active, coalesce(wal_status, '') from pg_replication_slots where slot_name = $1",
		cfg.SlotName,
	).Scan(&slotActive, &walStatus)

	// only an empty result says the slot is absent; any other error says nothing about it.
	absent := errors.Is(err, pgx.ErrNoRows)

	switch {
	case err != nil && !absent:
		report.add("source_slot", preflightFail, fmt.Sprintf("slot %q could not be checked: %v", cfg.SlotName, err))
	case absent && !cfg.CreateSlot:
		report.add("source_slot", preflightFail, fmt.Sprintf("slot %q does not exist and create_slot is false", cfg.SlotName))
	case absent && slotsFull:
		report.add("source_slot", preflightFail, fmt.Sprintf(
			"slot %q does not exist and all %d replication slots are in use", cfg.SlotName, maxSlots))
	case absent:
		report.add("source_slot", preflightPass, fmt.Sprintf("slot %q does not exist yet; start will create it", cfg.SlotName))
	case walStatus == "lost":
		report.add("source_slot", preflightFail, fmt.Sprintf("slot %q wal_status=lost; force_resync required", cfg.SlotName))
	default:
		report.add("source_slot", preflightPass, fmt.Sprintf("slot %q exists (active=%v, wal_status=%s)", cfg.SlotName, slotActive, walStatus))
	}
}

func checkSourcePublication(ctx context.Context, conn *pgx.Conn, cfg ConsumerConfig, report *PreflightReport) {
	var pubExists bool

	err := conn.QueryRow(ctx, "select exists(select 1 from pg_publication where pubname = $1)", cfg.PublicationName).Scan(&pubExists)

	switch {
	case err != nil:
		report.add("source_publication", preflightWarn, err.Error())
	case pubExists:
		report.add("source_publication", preflightPass, fmt.Sprintf("publication %q exists", cfg.PublicationName))
	case cfg.CreatePublication:
		report.add("source_publication", preflightPass, fmt.Sprintf("publication %q will be created on start", cfg.PublicationName))
	default:
		report.add(
			"source_publication",
			preflightFail,
			fmt.Sprintf("publication %q does not exist and create_publication is false", cfg.PublicationName),
		)
	}
}

// checkSourceReplicaIdentity fails when publishing would break writes on the source: PostgreSQL
// rejects UPDATE and DELETE on a published table without a replica identity.
func checkSourceReplicaIdentity(ctx context.Context, conn *pgx.Conn, cfg ConsumerConfig, report *PreflightReport) {
	const check = "source_replica_identity"

	var allTables, publishesChanges bool

	err := conn.QueryRow(
		ctx,
		"select puballtables, pubupdate or pubdelete from pg_catalog.pg_publication where pubname = $1",
		cfg.PublicationName,
	).Scan(&allTables, &publishesChanges)

	switch {
	case errors.Is(err, pgx.ErrNoRows) && !cfg.CreatePublication:
		// nothing will be published, and source_publication already fails.
		return
	case errors.Is(err, pgx.ErrNoRows):
		// start creates the publication for all tables with update and delete.
		allTables, publishesChanges = true, true
	case err != nil:
		report.add(check, preflightFail, err.Error())

		return
	}

	if !publishesChanges {
		report.add(check, preflightPass, "the publication does not publish update or delete")

		return
	}

	rows, err := conn.Query(ctx, unidentifiedTablesQuery, cfg.PublicationName, allTables)
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		report.add(check, preflightFail, err.Error())

		return
	}

	if len(tables) == 0 {
		report.add(check, preflightPass, "every published table has a replica identity")

		return
	}

	report.add(check, preflightFail, fmt.Sprintf(
		"%d published table(s) have no replica identity, so update and delete on them would fail on the source: %s",
		len(tables), strings.Join(tables[:min(len(tables), preflightMaxTables)], ", "),
	))
}

func checkReplicationPreflight(ctx context.Context, srcConnCfg *pgx.ConnConfig, report *PreflightReport) {
	replCfg := srcConnCfg.Config.Copy()
	if replCfg.RuntimeParams == nil {
		replCfg.RuntimeParams = make(map[string]string)
	}

	replCfg.RuntimeParams["replication"] = "database"

	replConn, err := pgconn.ConnectConfig(ctx, replCfg)
	if err != nil {
		report.add("source_replication_connection", preflightFail, redactConnErr(err))

		return
	}

	defer func() { _ = replConn.Close(context.Background()) }()

	sys, err := pglogrepl.IdentifySystem(ctx, replConn)
	if err != nil {
		report.add("source_replication_connection", preflightFail, err.Error())

		return
	}

	report.SystemID = sys.SystemID
	report.Timeline = sys.Timeline
	report.add(
		"source_replication_connection",
		preflightPass,
		fmt.Sprintf("IDENTIFY_SYSTEM ok (system_id=%s, timeline=%d)", sys.SystemID, sys.Timeline),
	)
}

func checkTargetPreflight(ctx context.Context, dstConnCfg *pgx.ConnConfig, report *PreflightReport) {
	conn, err := pgx.ConnectConfig(ctx, dstConnCfg)
	if err != nil {
		report.add("target_connect", preflightFail, redactConnErr(err))

		return
	}

	defer func() { _ = conn.Close(context.Background()) }()

	var inRecovery bool
	if err := conn.QueryRow(ctx, "select pg_is_in_recovery()").Scan(&inRecovery); err != nil {
		report.add("target_connect", preflightFail, err.Error())

		return
	}

	if inRecovery {
		report.add("target_writable", preflightFail, "target database is in recovery (read-only)")

		return
	}

	report.add("target_connect", preflightPass, "connected to writable target PostgreSQL")
}

func redactConnErr(err error) string {
	if err == nil {
		return ""
	}

	msg := err.Error()
	if idx := strings.Index(strings.ToLower(msg), "password="); idx >= 0 {
		return msg[:idx] + "password=***"
	}

	return msg
}
