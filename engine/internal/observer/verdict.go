/*
2026 © Postgres.ai
*/

package observer

import (
	"context"
	stderrors "errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/db"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/engine/postgres/tools/defaults"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultLockPollInterval = 20 * time.Millisecond

	verdictExecAppName     = "dblab_migration_verifier"
	verdictObserverAppName = "dblab_verdict_observer"

	lockModeAccessExclusive = "AccessExclusiveLock"

	querySnapshotRelations = `select
  c.oid,
  c.relnamespace::regnamespace::text,
  c.relname::text,
  c.relfilenode,
  c.reltuples::float8,
  coalesce(pg_relation_size(c.oid), 0)::bigint
from pg_class c
join pg_namespace n on n.oid = c.relnamespace
where c.relkind in ('r', 'p', 'm')
  and n.nspname not in ('pg_catalog', 'information_schema', 'pg_toast')
  and n.nspname not like 'pg_temp_%'
  and n.nspname not like 'pg_toast_temp_%'`

	querySnapshotConstraints = `select
  con.oid,
  n.nspname::text,
  c.relname::text,
  con.conname::text,
  con.convalidated
from pg_constraint con
join pg_class c on c.oid = con.conrelid
join pg_namespace n on n.oid = c.relnamespace
where con.conrelid <> 0
  and n.nspname not in ('pg_catalog', 'information_schema', 'pg_toast')
  and n.nspname not like 'pg_temp_%'`

	querySampleBackendLocks = `select
  coalesce(n.nspname || '.' || c.relname, l.relation::regclass::text) as relation,
  l.mode
from pg_locks l
join pg_stat_activity a on a.pid = l.pid
left join pg_class c on c.oid = l.relation
left join pg_namespace n on n.oid = c.relnamespace
where l.pid = $1
  and l.granted = true
  and l.locktype = 'relation'
  and l.relation is not null
  and l.mode in ('AccessExclusiveLock', 'ShareLock', 'ShareUpdateExclusiveLock')
  and (n.nspname is null or (n.nspname not in ('pg_catalog', 'information_schema', 'pg_toast') and n.nspname not like 'pg_temp_%'))`
)

// RelationSnapshot captures pg_class metadata for a single table/materialized view.
type RelationSnapshot struct {
	OID         uint32
	Schema      string
	Name        string
	Relfilenode uint32
	Reltuples   float64
	SizeBytes   int64
}

// ConstraintSnapshot captures pg_constraint metadata for a single table constraint.
type ConstraintSnapshot struct {
	OID       uint32
	Schema    string
	Table     string
	Name      string
	Validated bool
}

// ActiveLockSample represents one lock held by the migration backend at a sample tick.
type ActiveLockSample struct {
	Relation string
	LockMode string
}

// MigrationDB abstracts database operations needed to observe and verify a migration.
type MigrationDB interface {
	BackendPID(ctx context.Context) (int32, error)
	SnapshotRelations(ctx context.Context) ([]RelationSnapshot, error)
	SnapshotConstraints(ctx context.Context) ([]ConstraintSnapshot, error)
	SampleLocks(ctx context.Context, backendPID int32) ([]ActiveLockSample, error)
	SetTimeout(ctx context.Context, name, value string) error
	ExecStatement(ctx context.Context, sql string) error
	Close(ctx context.Context) error
}

// PGXMigrationDB implements MigrationDB using two dedicated pgx/v5 connections to the target clone:
// one executes migration statements while the second concurrently snapshots catalogs and pg_locks.
type PGXMigrationDB struct {
	execConn *pgx.Conn
	obsConn  *pgx.Conn
}

// OpenPGXMigrationDB opens execution and observer connections to the target clone database.
func OpenPGXMigrationDB(ctx context.Context, clone *models.Clone, socketDir string) (*PGXMigrationDB, error) {
	execConnStr := buildVerdictConnString(clone, socketDir, verdictExecAppName)
	obsConnStr := buildVerdictConnString(clone, socketDir, verdictObserverAppName)

	execConn, err := pgx.Connect(ctx, execConnStr)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open migration execution connection")
	}

	obsConn, err := pgx.Connect(ctx, obsConnStr)
	if err != nil {
		_ = execConn.Close(ctx)
		return nil, errors.Wrap(err, "failed to open migration observer connection")
	}

	return &PGXMigrationDB{
		execConn: execConn,
		obsConn:  obsConn,
	}, nil
}

func buildVerdictConnString(clone *models.Clone, socketDir, appName string) string {
	cloneDB := clone.DB
	if cloneDB.DBName == "" {
		cloneDB.DBName = defaults.DBName
	}

	host := cloneDB.Host
	if socketDir != "" {
		host = unixSocketDir(socketDir, clone.ID)
	}

	if host == "" {
		host = "localhost"
	}

	var b strings.Builder
	fmt.Fprintf(&b, `host='%s' port=%s user='%s' database='%s' application_name='%s'`,
		db.EscapeLibpqValue(host),
		cloneDB.Port,
		db.EscapeLibpqValue(cloneDB.Username),
		db.EscapeLibpqValue(cloneDB.DBName),
		db.EscapeLibpqValue(appName),
	)

	if cloneDB.Password != "" {
		fmt.Fprintf(&b, ` password='%s'`, db.EscapeLibpqValue(cloneDB.Password))
	}

	return b.String()
}

// BackendPID returns pg_backend_pid() of the migration execution connection.
func (p *PGXMigrationDB) BackendPID(ctx context.Context) (int32, error) {
	var pid int32
	if err := p.execConn.QueryRow(ctx, `select pg_backend_pid()`).Scan(&pid); err != nil {
		return 0, errors.Wrap(err, "failed to query backend PID")
	}

	return pid, nil
}

// SnapshotRelations captures pg_class metadata for user relations.
func (p *PGXMigrationDB) SnapshotRelations(ctx context.Context) ([]RelationSnapshot, error) {
	rows, err := p.obsConn.Query(ctx, querySnapshotRelations)
	if err != nil {
		return nil, errors.Wrap(err, "failed to snapshot pg_class")
	}
	defer rows.Close()

	var result []RelationSnapshot

	for rows.Next() {
		var r RelationSnapshot
		if err := rows.Scan(&r.OID, &r.Schema, &r.Name, &r.Relfilenode, &r.Reltuples, &r.SizeBytes); err != nil {
			return nil, errors.Wrap(err, "failed to scan pg_class row")
		}

		result = append(result, r)
	}

	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "failed iterating pg_class rows")
	}

	return result, nil
}

// SnapshotConstraints captures pg_constraint metadata for user table constraints.
func (p *PGXMigrationDB) SnapshotConstraints(ctx context.Context) ([]ConstraintSnapshot, error) {
	rows, err := p.obsConn.Query(ctx, querySnapshotConstraints)
	if err != nil {
		return nil, errors.Wrap(err, "failed to snapshot pg_constraint")
	}
	defer rows.Close()

	var result []ConstraintSnapshot

	for rows.Next() {
		var c ConstraintSnapshot
		if err := rows.Scan(&c.OID, &c.Schema, &c.Table, &c.Name, &c.Validated); err != nil {
			return nil, errors.Wrap(err, "failed to scan pg_constraint row")
		}

		result = append(result, c)
	}

	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "failed iterating pg_constraint rows")
	}

	return result, nil
}

// SampleLocks returns currently granted heavy locks held by backendPID.
func (p *PGXMigrationDB) SampleLocks(ctx context.Context, backendPID int32) ([]ActiveLockSample, error) {
	rows, err := p.obsConn.Query(ctx, querySampleBackendLocks, backendPID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var samples []ActiveLockSample

	for rows.Next() {
		var s ActiveLockSample
		if err := rows.Scan(&s.Relation, &s.LockMode); err != nil {
			return nil, err
		}

		samples = append(samples, s)
	}

	return samples, rows.Err()
}

// SetTimeout sets lock_timeout or statement_timeout on the migration execution session.
func (p *PGXMigrationDB) SetTimeout(ctx context.Context, name, value string) error {
	if name != "lock_timeout" && name != "statement_timeout" {
		return fmt.Errorf("unsupported timeout setting %q", name)
	}

	if _, err := p.execConn.Exec(ctx, `select set_config($1, $2, false)`, name, value); err != nil {
		return errors.Wrapf(err, "failed to set %s=%s", name, value)
	}

	return nil
}

// ExecStatement executes a single SQL statement on the migration execution connection.
func (p *PGXMigrationDB) ExecStatement(ctx context.Context, sql string) error {
	_, err := p.execConn.Exec(ctx, sql)
	return err
}

// Close closes both database connections.
func (p *PGXMigrationDB) Close(ctx context.Context) error {
	var errs []error

	if p.execConn != nil && !p.execConn.IsClosed() {
		if err := p.execConn.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	if p.obsConn != nil && !p.obsConn.IsClosed() {
		if err := p.obsConn.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	return stderrors.Join(errs...)
}

// MigrationVerifier executes migrations under lock/catalog observation and computes a MigrationVerdict.
type MigrationVerifier struct {
	PollInterval time.Duration
}

// NewMigrationVerifier returns a MigrationVerifier with default settings (20ms lock sampling).
func NewMigrationVerifier() *MigrationVerifier {
	return &MigrationVerifier{
		PollInterval: defaultLockPollInterval,
	}
}

// AnalyzeOnly runs offline static SQL analysis without connecting to a database.
func (v *MigrationVerifier) AnalyzeOnly(req models.VerifyMigrationRequest) models.MigrationVerdict {
	verdict := newEmptyVerdict()

	statements := ExtractStatements(req)
	if len(statements) == 0 {
		verdict.Verdict = models.VerdictFail
		verdict.ExitCode = models.ExitCodeInvalidRequest
		verdict.Succeeded = false
		verdict.Summary = "Invalid request: sql or statements must contain at least one SQL statement."

		return verdict
	}

	verdict.Succeeded = true
	verdict.Hazards = AnalyzeMigrationSQL(statements, req)

	finalizeVerdict(&verdict, req, len(statements), true)

	return verdict
}

// Verify executes a migration against db, sampling locks and diffing pg_class and pg_constraint snapshots.
func (v *MigrationVerifier) Verify(ctx context.Context, db MigrationDB, req models.VerifyMigrationRequest) models.MigrationVerdict {
	verdict := newEmptyVerdict()

	statements := ExtractStatements(req)
	if len(statements) == 0 {
		verdict.Verdict = models.VerdictFail
		verdict.ExitCode = models.ExitCodeInvalidRequest
		verdict.Succeeded = false
		verdict.Summary = "Invalid request: sql or statements must contain at least one SQL statement."

		return verdict
	}

	lockTimeoutPG, _, err := ParsePGTimeout(req.EffectiveLockTimeout())
	if err != nil {
		verdict.Verdict = models.VerdictFail
		verdict.ExitCode = models.ExitCodeInvalidRequest
		verdict.Succeeded = false
		verdict.Summary = fmt.Sprintf("Invalid lock_timeout: %s", err.Error())

		return verdict
	}

	stmtTimeoutPG, _, err := ParsePGTimeout(req.EffectiveStatementTimeout())
	if err != nil {
		verdict.Verdict = models.VerdictFail
		verdict.ExitCode = models.ExitCodeInvalidRequest
		verdict.Succeeded = false
		verdict.Summary = fmt.Sprintf("Invalid statement_timeout: %s", err.Error())

		return verdict
	}

	// Run static hazard analysis before touching the database.
	verdict.Hazards = AnalyzeMigrationSQL(statements, req)

	// Capture pre-migration metadata.
	backendPID, err := db.BackendPID(ctx)
	if err != nil {
		verdict.Succeeded = false
		verdict.Error = extractMigrationError(-1, err)
		finalizeVerdict(&verdict, req, len(statements), false)

		return verdict
	}

	beforeRelations, err := db.SnapshotRelations(ctx)
	if err != nil {
		verdict.Succeeded = false
		verdict.Error = extractMigrationError(-1, err)
		finalizeVerdict(&verdict, req, len(statements), false)

		return verdict
	}

	beforeConstraints, err := db.SnapshotConstraints(ctx)
	if err != nil {
		verdict.Succeeded = false
		verdict.Error = extractMigrationError(-1, err)
		finalizeVerdict(&verdict, req, len(statements), false)

		return verdict
	}

	// Configure session timeouts before execution.
	if err := db.SetTimeout(ctx, "lock_timeout", lockTimeoutPG); err != nil {
		verdict.Succeeded = false
		verdict.Error = extractMigrationError(-1, err)
		finalizeVerdict(&verdict, req, len(statements), false)

		return verdict
	}

	if err := db.SetTimeout(ctx, "statement_timeout", stmtTimeoutPG); err != nil {
		verdict.Succeeded = false
		verdict.Error = extractMigrationError(-1, err)
		finalizeVerdict(&verdict, req, len(statements), false)

		return verdict
	}

	// Start concurrent lock sampler goroutine.
	pollInterval := v.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultLockPollInterval
	}

	sampler := newLockSampler(db, backendPID, pollInterval)
	samplerCtx, stopSampler := context.WithCancel(ctx)
	sampler.start(samplerCtx)

	startTime := time.Now()
	verdict.Succeeded = true

	for idx, stmt := range statements {
		if err := db.ExecStatement(ctx, stmt); err != nil {
			verdict.Succeeded = false
			verdict.Error = extractMigrationError(idx, err)
			break
		}
	}

	verdict.ExecutionTimeMS = time.Since(startTime).Milliseconds()

	// Stop lock sampler cleanly before reading recorded lock durations or reusing obsConn.
	stopSampler()
	verdict.Locks = sampler.stopAndCollect()

	// Re-snapshot pg_class and pg_constraint after execution.
	afterRelations, err := db.SnapshotRelations(ctx)
	if err != nil {
		log.Warn(fmt.Sprintf("failed to snapshot pg_class after migration: %v", err))
	} else {
		verdict.Rewrites = detectTableRewrites(beforeRelations, afterRelations)
	}

	afterConstraints, err := db.SnapshotConstraints(ctx)
	if err != nil {
		log.Warn(fmt.Sprintf("failed to snapshot pg_constraint after migration: %v", err))
	} else {
		verdict.InvalidConstraints = detectInvalidConstraints(beforeConstraints, afterConstraints)
	}

	// Append runtime hazards derived from snapshots and lock sampling.
	appendRuntimeHazards(&verdict, req)

	finalizeVerdict(&verdict, req, len(statements), false)

	return verdict
}

func newEmptyVerdict() models.MigrationVerdict {
	return models.MigrationVerdict{
		Verdict:            models.VerdictPass,
		ExitCode:           models.ExitCodeOK,
		Locks:              []models.MigrationLock{},
		Rewrites:           []models.TableRewrite{},
		Hazards:            []models.MigrationHazard{},
		InvalidConstraints: []models.InvalidConstraint{},
	}
}

type lockKey struct {
	relation string
	mode     string
}

type lockAccum struct {
	total   time.Duration
	current time.Duration
	max     time.Duration
}

type lockSampler struct {
	db       MigrationDB
	pid      int32
	interval time.Duration
	wg       sync.WaitGroup
	stats    map[lockKey]*lockAccum
}

func newLockSampler(db MigrationDB, pid int32, interval time.Duration) *lockSampler {
	return &lockSampler{
		db:       db,
		pid:      pid,
		interval: interval,
		stats:    make(map[lockKey]*lockAccum),
	}
}

func (s *lockSampler) start(ctx context.Context) {
	s.wg.Add(1)

	go func() {
		defer s.wg.Done()

		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()

		lastSample := time.Now()

		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				delta := now.Sub(lastSample)
				lastSample = now

				samples, err := s.db.SampleLocks(ctx, s.pid)
				if err != nil {
					if ctx.Err() != nil {
						return
					}

					continue
				}

				seen := make(map[lockKey]struct{}, len(samples))
				for _, sample := range samples {
					k := lockKey{relation: sample.Relation, mode: sample.LockMode}
					if _, dup := seen[k]; dup {
						continue
					}

					seen[k] = struct{}{}

					st, ok := s.stats[k]
					if !ok {
						st = &lockAccum{}
						s.stats[k] = st
					}

					st.total += delta
					st.current += delta
					if st.current > st.max {
						st.max = st.current
					}
				}

				for k, st := range s.stats {
					if _, active := seen[k]; !active {
						st.current = 0
					}
				}
			}
		}
	}()
}

func (s *lockSampler) stopAndCollect() []models.MigrationLock {
	s.wg.Wait()

	locks := make([]models.MigrationLock, 0, len(s.stats))
	for k, st := range s.stats {
		locks = append(locks, models.MigrationLock{
			Relation:      k.relation,
			LockMode:      k.mode,
			DurationMS:    st.total.Milliseconds(),
			MaxDurationMS: st.max.Milliseconds(),
		})
	}

	sort.Slice(locks, func(i, j int) bool {
		if locks[i].MaxDurationMS != locks[j].MaxDurationMS {
			return locks[i].MaxDurationMS > locks[j].MaxDurationMS
		}

		if locks[i].DurationMS != locks[j].DurationMS {
			return locks[i].DurationMS > locks[j].DurationMS
		}

		if locks[i].Relation != locks[j].Relation {
			return locks[i].Relation < locks[j].Relation
		}

		return locks[i].LockMode < locks[j].LockMode
	})

	return locks
}

func detectTableRewrites(before, after []RelationSnapshot) []models.TableRewrite {
	beforeByOID := make(map[uint32]RelationSnapshot, len(before))
	for _, r := range before {
		beforeByOID[r.OID] = r
	}

	rewrites := make([]models.TableRewrite, 0)

	for _, cur := range after {
		prev, ok := beforeByOID[cur.OID]
		if !ok {
			continue
		}

		if prev.Relfilenode != 0 && cur.Relfilenode != 0 && prev.Relfilenode != cur.Relfilenode {
			rewrites = append(rewrites, models.TableRewrite{
				Schema:         cur.Schema,
				Table:          cur.Name,
				OldRelfilenode: prev.Relfilenode,
				NewRelfilenode: cur.Relfilenode,
				SizeBytes:      cur.SizeBytes,
			})
		}
	}

	sort.Slice(rewrites, func(i, j int) bool {
		if rewrites[i].Schema != rewrites[j].Schema {
			return rewrites[i].Schema < rewrites[j].Schema
		}

		return rewrites[i].Table < rewrites[j].Table
	})

	return rewrites
}

func detectInvalidConstraints(before, after []ConstraintSnapshot) []models.InvalidConstraint {
	beforeByOID := make(map[uint32]ConstraintSnapshot, len(before))
	for _, c := range before {
		beforeByOID[c.OID] = c
	}

	invalid := make([]models.InvalidConstraint, 0)

	for _, cur := range after {
		if cur.Validated {
			continue
		}

		prev, existed := beforeByOID[cur.OID]
		if !existed || prev.Validated {
			invalid = append(invalid, models.InvalidConstraint{
				Schema:         cur.Schema,
				Table:          cur.Table,
				ConstraintName: cur.Name,
			})
		}
	}

	sort.Slice(invalid, func(i, j int) bool {
		if invalid[i].Schema != invalid[j].Schema {
			return invalid[i].Schema < invalid[j].Schema
		}

		if invalid[i].Table != invalid[j].Table {
			return invalid[i].Table < invalid[j].Table
		}

		return invalid[i].ConstraintName < invalid[j].ConstraintName
	})

	return invalid
}

func appendRuntimeHazards(verdict *models.MigrationVerdict, req models.VerifyMigrationRequest) {
	maxAELockMS := req.EffectiveMaxAccessExclusiveMS()

	for _, lock := range verdict.Locks {
		if lock.LockMode != lockModeAccessExclusive {
			continue
		}

		if lock.MaxDurationMS > maxAELockMS || lock.DurationMS > maxAELockMS {
			verdict.Hazards = append(verdict.Hazards, models.MigrationHazard{
				Code:           HazardLockDurationExceeded,
				Severity:       models.HazardSeverityError,
				StatementIndex: -1,
				Relation:       lock.Relation,
				Message: fmt.Sprintf("AccessExclusiveLock on %s held for %dms (max contiguous %dms), exceeding threshold of %dms.",
					lock.Relation, lock.DurationMS, lock.MaxDurationMS, maxAELockMS),
				Suggestion: "Break the migration into smaller online steps or avoid operations that hold AccessExclusiveLock.",
			})
		}
	}

	rewriteSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnRewrite() {
		rewriteSeverity = models.HazardSeverityError
	}

	for _, rw := range verdict.Rewrites {
		rel := rw.Table
		if rw.Schema != "" {
			rel = rw.Schema + "." + rw.Table
		}

		verdict.Hazards = append(verdict.Hazards, models.MigrationHazard{
			Code:           HazardTableRewrite,
			Severity:       rewriteSeverity,
			StatementIndex: -1,
			Relation:       rel,
			Message: fmt.Sprintf("Table %s was rewritten (relfilenode %d -> %d, size %d bytes).",
				rel, rw.OldRelfilenode, rw.NewRelfilenode, rw.SizeBytes),
			Suggestion: "Avoid full table rewrites on production tables; use an expand-and-contract migration.",
		})
	}

	invalidConstraintSeverity := models.HazardSeverityWarning
	if req.ShouldFailOnInvalidConstraint() {
		invalidConstraintSeverity = models.HazardSeverityError
	}

	for _, ic := range verdict.InvalidConstraints {
		rel := ic.Table
		if ic.Schema != "" {
			rel = ic.Schema + "." + ic.Table
		}

		verdict.Hazards = append(verdict.Hazards, models.MigrationHazard{
			Code:           HazardInvalidConstraintDetected,
			Severity:       invalidConstraintSeverity,
			StatementIndex: -1,
			Relation:       rel,
			Message:        fmt.Sprintf("Constraint %s on %s is left unvalidated (convalidated = false).", ic.ConstraintName, rel),
			Suggestion:     fmt.Sprintf("Run ALTER TABLE %s VALIDATE CONSTRAINT %s to validate existing rows.", rel, ic.ConstraintName),
		})
	}
}

func finalizeVerdict(verdict *models.MigrationVerdict, req models.VerifyMigrationRequest, stmtCount int, staticOnly bool) {
	var (
		hasFailure bool
		hasWarning bool
		reasons    []string
	)

	if !verdict.Succeeded {
		hasFailure = true
	}

	errorHazards := 0
	warningHazards := 0

	for _, h := range verdict.Hazards {
		switch h.Severity {
		case models.HazardSeverityError:
			errorHazards++
			hasFailure = true
		case models.HazardSeverityWarning:
			warningHazards++
			hasWarning = true
		}
	}

	if len(verdict.Rewrites) > 0 {
		if req.ShouldFailOnRewrite() {
			hasFailure = true
		} else {
			hasWarning = true
		}

		reasons = append(reasons, fmt.Sprintf("%d table rewrite(s)", len(verdict.Rewrites)))
	}

	if len(verdict.InvalidConstraints) > 0 {
		if req.ShouldFailOnInvalidConstraint() {
			hasFailure = true
		} else {
			hasWarning = true
		}

		reasons = append(reasons, fmt.Sprintf("%d invalid constraint(s)", len(verdict.InvalidConstraints)))
	}

	maxAELockMS := req.EffectiveMaxAccessExclusiveMS()
	lockViolations := 0

	for _, lock := range verdict.Locks {
		if lock.LockMode == lockModeAccessExclusive && (lock.MaxDurationMS > maxAELockMS || lock.DurationMS > maxAELockMS) {
			lockViolations++
			hasFailure = true
		}
	}

	if lockViolations > 0 {
		reasons = append(reasons, fmt.Sprintf("%d AccessExclusiveLock violation(s)", lockViolations))
	}

	if errorHazards > 0 {
		reasons = append(reasons, fmt.Sprintf("%d error hazard(s)", errorHazards))
	}

	if warningHazards > 0 {
		reasons = append(reasons, fmt.Sprintf("%d warning(s)", warningHazards))
	}

	switch {
	case hasFailure:
		verdict.Verdict = models.VerdictFail
		verdict.ExitCode = models.ExitCodePolicyFailed
	case hasWarning:
		verdict.Verdict = models.VerdictWarn
		verdict.ExitCode = models.ExitCodeOK
	default:
		verdict.Verdict = models.VerdictPass
		verdict.ExitCode = models.ExitCodeOK
	}

	verdict.Summary = buildVerdictSummary(verdict, reasons, stmtCount, staticOnly)
}

func buildVerdictSummary(verdict *models.MigrationVerdict, reasons []string, stmtCount int, staticOnly bool) string {
	if !verdict.Succeeded && verdict.Error != nil {
		if verdict.Error.SQLState != "" {
			return fmt.Sprintf("Migration execution failed at statement %d (SQLSTATE %s): %s",
				verdict.Error.StatementIndex, verdict.Error.SQLState, verdict.Error.Message)
		}

		return fmt.Sprintf("Migration execution failed at statement %d: %s",
			verdict.Error.StatementIndex, verdict.Error.Message)
	}

	mode := fmt.Sprintf("%d statement(s), %dms", stmtCount, verdict.ExecutionTimeMS)
	if staticOnly {
		mode = fmt.Sprintf("%d statement(s), static analysis", stmtCount)
	}

	switch verdict.Verdict {
	case models.VerdictFail:
		return fmt.Sprintf("Migration failed policy checks: %s (%s).", strings.Join(reasons, ", "), mode)
	case models.VerdictWarn:
		return fmt.Sprintf("Migration passed with warnings: %s (%s).", strings.Join(reasons, ", "), mode)
	default:
		return fmt.Sprintf("Migration passed all checks (%s).", mode)
	}
}

func extractMigrationError(stmtIdx int, err error) *models.MigrationError {
	migErr := &models.MigrationError{
		StatementIndex: stmtIdx,
		Message:        err.Error(),
	}

	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) {
		migErr.SQLState = pgErr.Code
		migErr.Message = pgErr.Message
		migErr.Detail = pgErr.Detail
		migErr.Hint = pgErr.Hint
	}

	return migErr
}
