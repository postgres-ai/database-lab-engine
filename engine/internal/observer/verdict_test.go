/*
2026 © Postgres.ai
*/

package observer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/AlekSi/pointer"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type fakeMigrationDB struct {
	mu                sync.Mutex
	pid               int32
	pidErr            error
	beforeRelations   []RelationSnapshot
	afterRelations    []RelationSnapshot
	beforeRelErr      error
	afterRelErr       error
	beforeConstraints []ConstraintSnapshot
	afterConstraints  []ConstraintSnapshot
	beforeConErr      error
	afterConErr       error
	relSnapshotCount  int
	conSnapshotCount  int
	postRelHasDeadl   bool
	postConHasDeadl   bool

	activeLocks    []ActiveLockSample
	sampleLocksFn  func(ctx context.Context, pid int32) ([]ActiveLockSample, error)
	setTimeouts    map[string]string
	setTimeoutErrs map[string]error
	executedStmts  []string
	execFn         func(ctx context.Context, idx int, sql string) error
	rollbackCalled int
	rollbackActive bool
	rollbackErr    error
	closed         bool
}

func newFakeMigrationDB() *fakeMigrationDB {
	return &fakeMigrationDB{
		pid:            4242,
		setTimeouts:    make(map[string]string),
		setTimeoutErrs: make(map[string]error),
	}
}

func (f *fakeMigrationDB) BackendPID(_ context.Context) (int32, error) {
	if f.pidErr != nil {
		return 0, f.pidErr
	}

	return f.pid, nil
}

func (f *fakeMigrationDB) SnapshotRelations(ctx context.Context) ([]RelationSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.relSnapshotCount++
	if f.relSnapshotCount == 1 {
		if f.beforeRelErr != nil {
			return nil, f.beforeRelErr
		}

		return f.beforeRelations, nil
	}

	_, f.postRelHasDeadl = ctx.Deadline()
	if f.afterRelErr != nil {
		return nil, f.afterRelErr
	}

	return f.afterRelations, nil
}

func (f *fakeMigrationDB) SnapshotConstraints(ctx context.Context) ([]ConstraintSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.conSnapshotCount++
	if f.conSnapshotCount == 1 {
		if f.beforeConErr != nil {
			return nil, f.beforeConErr
		}

		return f.beforeConstraints, nil
	}

	_, f.postConHasDeadl = ctx.Deadline()
	if f.afterConErr != nil {
		return nil, f.afterConErr
	}

	return f.afterConstraints, nil
}

func (f *fakeMigrationDB) SampleLocks(ctx context.Context, pid int32) ([]ActiveLockSample, error) {
	f.mu.Lock()
	fn := f.sampleLocksFn
	out := make([]ActiveLockSample, len(f.activeLocks))
	copy(out, f.activeLocks)
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, pid)
	}

	return out, nil
}

func (f *fakeMigrationDB) SetTimeout(_ context.Context, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err, ok := f.setTimeoutErrs[name]; ok && err != nil {
		return err
	}

	f.setTimeouts[name] = value

	return nil
}

func (f *fakeMigrationDB) ExecStatement(ctx context.Context, sql string) error {
	f.mu.Lock()
	idx := len(f.executedStmts)
	f.executedStmts = append(f.executedStmts, sql)
	fn := f.execFn
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, idx, sql)
	}

	return nil
}

func (f *fakeMigrationDB) Rollback(_ context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rollbackCalled++

	return f.rollbackActive, f.rollbackErr
}

func (f *fakeMigrationDB) Close(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.closed = true

	return nil
}

func TestStaticHazard_NonConcurrentIndex(t *testing.T) {
	verifier := NewMigrationVerifier()

	t.Run("non-concurrent create index fails by default", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "CREATE INDEX idx_users_email ON public.users (email);",
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardNonConcurrentIndex, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
		assert.Equal(t, "public.users", verdict.Hazards[0].Relation)
		assert.Contains(t, verdict.Hazards[0].Suggestion, "CREATE INDEX CONCURRENTLY")
	})

	t.Run("non-concurrent create unique index fails with unique suggestion", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `CREATE UNIQUE INDEX IF NOT EXISTS "idx_u_email" ON "users" (email);`,
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardNonConcurrentIndex, verdict.Hazards[0].Code)
		assert.Equal(t, "users", verdict.Hazards[0].Relation)
		assert.Contains(t, verdict.Hazards[0].Suggestion, "CREATE UNIQUE INDEX CONCURRENTLY")
	})

	t.Run("create index concurrently passes", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE INDEX CONCURRENTLY idx_users_email ON public.users (email);
				CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_orders_code ON orders (code);
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("temp table index is excluded", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE TEMP TABLE tmp_stage (id int, email text);
				CREATE INDEX idx_tmp_stage_email ON tmp_stage (email);
				CREATE INDEX idx_pg_temp ON pg_temp.scratch (id);
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("index on brand-new table created in same migration is downgraded to info and passes", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE TABLE new_orders (id bigint primary key, account_id bigint);
				CREATE INDEX idx_new_orders_account ON public.new_orders (account_id);
				CREATE TABLE billing.invoices (id bigint primary key, code text);
				CREATE UNIQUE INDEX idx_invoices_code ON billing.invoices (code);
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 2)
		assert.Equal(t, HazardNonConcurrentIndex, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityInfo, verdict.Hazards[0].Severity)
		assert.Equal(t, "public.new_orders", verdict.Hazards[0].Relation)
		assert.Equal(t, models.HazardSeverityInfo, verdict.Hazards[1].Severity)
		assert.Equal(t, "billing.invoices", verdict.Hazards[1].Relation)
	})

	t.Run("index on different schema than created table still fails", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE TABLE app.invoices (id bigint primary key);
				CREATE INDEX idx_other_invoices ON public.invoices (id);
			`,
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
	})

	t.Run("fail_on_non_concurrent_index false downgrades to warning", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL:                      "CREATE INDEX idx_users_email ON users (email);",
			FailOnNonConcurrentIndex: pointer.ToBool(false),
		})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, models.HazardSeverityWarning, verdict.Hazards[0].Severity)
	})
}

func TestStaticHazard_DataLoss(t *testing.T) {
	verifier := NewMigrationVerifier()

	tests := []struct {
		name     string
		sql      string
		wantCode string
		wantRel  string
	}{
		{name: "drop table", sql: "DROP TABLE IF EXISTS public.legacy_sessions;", wantCode: HazardDropTable, wantRel: "public.legacy_sessions"},
		{name: "drop column explicit", sql: "ALTER TABLE users DROP COLUMN legacy_token;", wantCode: HazardDropColumn, wantRel: "users"},
		{name: "drop column shorthand", sql: "ALTER TABLE public.users DROP legacy_token;", wantCode: HazardDropColumn, wantRel: "public.users"},
		{name: "truncate table", sql: "TRUNCATE TABLE audit_events;", wantCode: HazardTruncateTable, wantRel: "audit_events"},
		{name: "truncate shorthand", sql: "TRUNCATE audit_events RESTART IDENTITY;", wantCode: HazardTruncateTable, wantRel: "audit_events"},
		{name: "alter column narrowing type", sql: "ALTER TABLE orders ALTER COLUMN notes TYPE varchar(100);", wantCode: HazardAlterColumnType, wantRel: "orders"},
		{name: "alter column set data type", sql: "ALTER TABLE orders ALTER total SET DATA TYPE integer USING total::integer;", wantCode: HazardAlterColumnType, wantRel: "orders"},
		{name: "delete without where", sql: "DELETE FROM public.users;", wantCode: HazardDeleteWithoutWhere, wantRel: "public.users"},
		{
			name:     "delete without where in a cte",
			sql:      "WITH gone AS (DELETE FROM events RETURNING *) SELECT count(*) FROM gone;",
			wantCode: HazardDeleteWithoutWhere,
			wantRel:  "events",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{SQL: tc.sql})

			assert.Equal(t, models.VerdictFail, verdict.Verdict)
			assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
			require.Len(t, verdict.Hazards, 1)
			assert.Equal(t, tc.wantCode, verdict.Hazards[0].Code)
			assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
			assert.Equal(t, tc.wantRel, verdict.Hazards[0].Relation)
		})
	}

	t.Run("drop constraint is not flagged as drop column", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_age;",
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("temp table does not suppress schema-qualified drop on public table", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE TEMP TABLE users (id int);
				DROP TABLE public.users;
			`,
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardDropTable, verdict.Hazards[0].Code)
		assert.Equal(t, "public.users", verdict.Hazards[0].Relation)
	})

	t.Run("keywords inside comments, standard strings, and E-escape strings do not trigger false positives", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				-- DROP TABLE users;
				/* TRUNCATE orders; */
				INSERT INTO audit_log (note) VALUES ('DROP TABLE users; ALTER TABLE orders DROP COLUMN id');
				INSERT INTO audit_log (note) VALUES (E'it\'s ok; DROP TABLE users; \\');
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("fail_on_data_loss false downgrades drop table to warning", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL:            "DROP TABLE old_cache;",
			FailOnDataLoss: pointer.ToBool(false),
		})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, models.HazardSeverityWarning, verdict.Hazards[0].Severity)
	})

	t.Run("fail_on_data_loss false downgrades delete without where to warning", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{SQL: "DELETE FROM users;", FailOnDataLoss: pointer.ToBool(false)})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardDeleteWithoutWhere, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityWarning, verdict.Hazards[0].Severity)
	})

	t.Run("update without where is a warning even under fail_on_data_loss", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{SQL: "UPDATE users SET email_lower = lower(email);"})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardUpdateWithoutWhere, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityWarning, verdict.Hazards[0].Severity)
		assert.Equal(t, "users", verdict.Hazards[0].Relation)
	})

	t.Run("bounded delete and update pass", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				DELETE FROM sessions WHERE expires_at < now();
				UPDATE users SET active = false WHERE last_seen < now() - interval '1 year';
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("delete and update on tables without existing data are not flagged", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				CREATE TEMP TABLE scratch (id int);
				DELETE FROM scratch;
				CREATE TABLE users_copy (id int, active bool);
				UPDATE users_copy SET active = true;
			`,
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})
}

func TestStaticHazard_ConstraintsAndLockingStatements(t *testing.T) {
	verifier := NewMigrationVerifier()

	t.Run("add column default not null warns", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "ALTER TABLE orders ADD COLUMN created_token uuid DEFAULT gen_random_uuid() NOT NULL;",
		})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardAddColumnDefaultNotNull, verdict.Hazards[0].Code)
	})

	t.Run("separate alter actions do not cross-contaminate default and not null", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "ALTER TABLE orders ADD COLUMN a int NOT NULL, ADD COLUMN b int DEFAULT 0;",
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("add constraint without not valid warns", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "ALTER TABLE orders ADD CONSTRAINT chk_amount CHECK (amount > 0);",
		})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardAddConstraintWithoutNotV, verdict.Hazards[0].Code)
	})

	t.Run("add constraint with not valid passes static check", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "ALTER TABLE orders ADD CONSTRAINT chk_amount CHECK (amount > 0) NOT VALID;",
		})

		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Empty(t, verdict.Hazards)
	})

	t.Run("lock table warns", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: "LOCK TABLE orders IN ACCESS EXCLUSIVE MODE;",
		})

		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardLockTable, verdict.Hazards[0].Code)
		assert.Equal(t, "orders", verdict.Hazards[0].Relation)
	})

	t.Run("vacuum full and cluster fail by default", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			Statements: []string{
				"VACUUM (FULL, ANALYZE) public.orders",
				"CLUSTER public.orders USING idx_orders_created_at",
			},
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 2)
		assert.Equal(t, HazardVacuumFull, verdict.Hazards[0].Code)
		assert.Equal(t, HazardClusterTable, verdict.Hazards[1].Code)
	})
}

func TestSplitSQLStatements_EdgeCases(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		wantCount int
		wantParts []string
	}{
		{
			name: "dollar quotes and nested block comments",
			script: `
				-- leading comment
				CREATE OR REPLACE FUNCTION f() RETURNS void AS $$
				BEGIN
					PERFORM 1;
					PERFORM 2;
				END;
				$$ LANGUAGE plpgsql;
				/* outer /* nested */ comment */
				INSERT INTO notes VALUES ('semi;colon');
			`,
			wantCount: 2,
			wantParts: []string{"CREATE OR REPLACE FUNCTION", "'semi;colon'"},
		},
		{
			name:      "tagged dollar quote and positional param",
			script:    `CREATE FUNCTION g(int) RETURNS text AS $body$SELECT $1::text || ';';$body$ LANGUAGE sql; SELECT 42;`,
			wantCount: 2,
			wantParts: []string{"$body$", "SELECT 42"},
		},
		{
			name:      "E-escape string with escaped quote and semicolon",
			script:    `INSERT INTO t VALUES (E'it\'s; here'); INSERT INTO t VALUES (e'escaped \\\' ; DROP;'); SELECT 1;`,
			wantCount: 3,
			wantParts: []string{`E'it\'s; here'`, `e'escaped \\\' ; DROP;'`, "SELECT 1"},
		},
		{
			name:      "E-escape string with double backslash before closing quote",
			script:    `INSERT INTO t VALUES (E'path\\'); SELECT 2;`,
			wantCount: 2,
			wantParts: []string{`E'path\\'`, "SELECT 2"},
		},
		{
			name: "BEGIN ATOMIC function body with inner semicolons",
			script: `
				CREATE FUNCTION add_one(a int) RETURNS int
				LANGUAGE SQL
				BEGIN ATOMIC
					SELECT a + 1;
					SELECT a + 2;
				END;
				SELECT 99;
			`,
			wantCount: 2,
			wantParts: []string{"BEGIN ATOMIC", "SELECT 99"},
		},
		{
			name: "BEGIN ATOMIC containing CASE END expression",
			script: `
				CREATE FUNCTION classify(a int) RETURNS int
				LANGUAGE SQL
				BEGIN ATOMIC
					SELECT CASE WHEN a > 0 THEN 1 ELSE 0 END;
				END;
				SELECT 100;
			`,
			wantCount: 2,
			wantParts: []string{"CASE WHEN a > 0", "SELECT 100"},
		},
		{
			name:      "standard BEGIN COMMIT transaction still splits per statement",
			script:    `BEGIN; ALTER TABLE t ADD COLUMN x int; COMMIT;`,
			wantCount: 3,
			wantParts: []string{"BEGIN", "ALTER TABLE t", "COMMIT"},
		},
		{
			name:      "double quoted identifier containing semicolon and doubled quotes",
			script:    `SELECT "col;""name" FROM t; SELECT 2;`,
			wantCount: 2,
			wantParts: []string{`"col;""name"`, "SELECT 2"},
		},
		{
			name:      "unterminated dollar quote and string literal do not panic",
			script:    `SELECT $unterm$hello; SELECT 1`,
			wantCount: 1,
			wantParts: []string{"$unterm$hello"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stmts := SplitSQLStatements(tc.script)
			require.Len(t, stmts, tc.wantCount)

			for idx, want := range tc.wantParts {
				assert.Contains(t, stmts[idx], want)
			}
		})
	}
}

func TestParsePGTimeout(t *testing.T) {
	validTimeouts := map[string]string{
		"2s":    "2000ms",
		"5m":    "300000ms",
		"5min":  "300000ms",
		"500ms": "500ms",
		"500us": "1ms",
		"250":   "250ms",
		"0s":    "0",
		"0":     "0",
		"1h":    "3600000ms",
		"1d":    "86400000ms",
	}
	for input, want := range validTimeouts {
		got, _, err := ParsePGTimeout(input)
		require.NoError(t, err, "input %q", input)
		assert.Equal(t, want, got, "input %q", input)
	}

	for _, bad := range []string{"", "-5s", "2s; drop table x", "abc", "5months"} {
		_, _, err := ParsePGTimeout(bad)
		assert.Error(t, err, "expected error for %q", bad)
	}
}

func TestPGXMigrationDB_Helpers(t *testing.T) {
	t.Run("buildVerdictConnString uses defaults and escapes values", func(t *testing.T) {
		clone := &models.Clone{
			ID: "clone-1",
			DB: models.Database{
				Port:     "6000",
				Username: "app'user",
				Password: `p@ss'w\ord`,
			},
		}

		connStr := buildVerdictConnString(clone, "", verdictExecAppName)
		assert.Contains(t, connStr, "host='localhost'")
		assert.Contains(t, connStr, "port=6000")
		assert.Contains(t, connStr, `user='app\'user'`)
		assert.Contains(t, connStr, "database='postgres'")
		assert.Contains(t, connStr, "application_name='dblab_migration_verifier'")
		assert.Contains(t, connStr, `password='p@ss\'w\\ord'`)
	})

	t.Run("buildVerdictConnString prefers unix socket dir when provided", func(t *testing.T) {
		clone := &models.Clone{
			ID: "clone-42",
			DB: models.Database{
				Host:     "127.0.0.1",
				Port:     "6042",
				Username: "postgres",
				DBName:   "mydb",
			},
		}

		connStr := buildVerdictConnString(clone, "/var/lib/dblab/sockets", verdictObserverAppName)
		assert.Contains(t, connStr, "host='/var/lib/dblab/sockets/clone-42'")
		assert.Contains(t, connStr, "database='mydb'")
		assert.Contains(t, connStr, "application_name='dblab_verdict_observer'")
		assert.NotContains(t, connStr, "password=")
	})

	t.Run("isSupportedTimeoutSetting and SetTimeout validate setting names", func(t *testing.T) {
		assert.True(t, isSupportedTimeoutSetting("lock_timeout"))
		assert.True(t, isSupportedTimeoutSetting("statement_timeout"))
		assert.False(t, isSupportedTimeoutSetting("work_mem"))

		pgxDB := &PGXMigrationDB{}
		err := pgxDB.SetTimeout(context.Background(), "work_mem", "64MB")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported timeout setting")

		err = pgxDB.SetTimeout(context.Background(), "lock_timeout", "2000ms")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not initialized")
	})

	t.Run("needsRollback detects open and failed transaction states", func(t *testing.T) {
		assert.True(t, needsRollback('T'))
		assert.True(t, needsRollback('E'))
		assert.False(t, needsRollback('I'))
		assert.False(t, needsRollback(0))
	})

	t.Run("Rollback and Close on empty PGXMigrationDB are safe no-ops", func(t *testing.T) {
		pgxDB := &PGXMigrationDB{}

		rolledBack, err := pgxDB.Rollback(context.Background())
		require.NoError(t, err)
		assert.False(t, rolledBack)

		require.NoError(t, pgxDB.Close(context.Background()))
	})
}

func TestMigrationVerdict_RelfilenodeRewriteDetection(t *testing.T) {
	t.Run("changed relfilenode fails when fail_on_rewrite is default true", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.beforeRelations = []RelationSnapshot{
			{OID: 16384, Schema: "public", Name: "orders", Relfilenode: 16384, Reltuples: 500000, SizeBytes: 104857600},
			{OID: 16385, Schema: "public", Name: "users", Relfilenode: 16385, Reltuples: 10000, SizeBytes: 1048576},
		}
		db.afterRelations = []RelationSnapshot{
			{OID: 16384, Schema: "public", Name: "orders", Relfilenode: 24576, Reltuples: 500000, SizeBytes: 115343360},
			{OID: 16385, Schema: "public", Name: "users", Relfilenode: 16385, Reltuples: 10000, SizeBytes: 1048576},
		}

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "ALTER TABLE public.orders ADD COLUMN tag text;",
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		assert.True(t, db.postRelHasDeadl, "post-migration pg_class snapshot must run with a bounded deadline")
		assert.True(t, db.postConHasDeadl, "post-migration pg_constraint snapshot must run with a bounded deadline")
		assert.Equal(t, 1, db.rollbackCalled, "rollback check must run after execution")
		require.Len(t, verdict.Rewrites, 1)
		assert.Equal(t, models.TableRewrite{
			Schema:         "public",
			Table:          "orders",
			OldRelfilenode: 16384,
			NewRelfilenode: 24576,
			SizeBytes:      115343360,
		}, verdict.Rewrites[0])

		assert.Equal(t, "2000ms", db.setTimeouts["lock_timeout"])
		assert.Equal(t, "300000ms", db.setTimeouts["statement_timeout"])
	})

	t.Run("changed relfilenode warns when fail_on_rewrite is false", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.beforeRelations = []RelationSnapshot{
			{OID: 16384, Schema: "public", Name: "orders", Relfilenode: 16384, SizeBytes: 4096},
		}
		db.afterRelations = []RelationSnapshot{
			{OID: 16384, Schema: "public", Name: "orders", Relfilenode: 24576, SizeBytes: 8192},
		}

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL:           "ALTER TABLE public.orders ADD COLUMN tag text;",
			FailOnRewrite: pointer.ToBool(false),
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.Rewrites, 1)
	})
}

func TestMigrationVerdict_PostCheckErrorsNeverProduceFalsePass(t *testing.T) {
	t.Run("post-migration pg_class snapshot failure forces fail verdict with exit_code 4", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.afterRelErr = errors.New("conn closed")

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "ALTER TABLE public.orders ADD COLUMN tag text;",
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardPostCheckFailed, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
		assert.Contains(t, verdict.Hazards[0].Message, "pg_class")
	})

	t.Run("post-migration pg_constraint snapshot failure forces fail verdict with exit_code 4", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.afterConErr = errors.New("lock timeout exceeded")

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "ALTER TABLE public.orders ADD COLUMN tag text;",
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardPostCheckFailed, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
		assert.Contains(t, verdict.Hazards[0].Message, "pg_constraint")
	})

	t.Run("uncommitted open transaction is rolled back and fails verdict", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.rollbackActive = true

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "BEGIN; ALTER TABLE public.orders ADD COLUMN tag text;",
		})

		assert.Equal(t, 1, db.rollbackCalled)
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardOpenTransaction, verdict.Hazards[0].Code)
		assert.Equal(t, models.HazardSeverityError, verdict.Hazards[0].Severity)
	})

	t.Run("rollback error fails verdict instead of passing", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.rollbackActive = true
		db.rollbackErr = errors.New("rollback failed")

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "BEGIN; SELECT 1;",
		})

		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.Hazards, 1)
		assert.Equal(t, HazardPostCheckFailed, verdict.Hazards[0].Code)
	})

	t.Run("stopping lock sampler does not cancel an in-flight SampleLocks context", func(t *testing.T) {
		db := newFakeMigrationDB()
		inFlightStarted := make(chan struct{})
		releasePoll := make(chan struct{})
		var pollCtxErr error
		var once sync.Once

		db.sampleLocksFn = func(ctx context.Context, _ int32) ([]ActiveLockSample, error) {
			once.Do(func() {
				close(inFlightStarted)
				<-releasePoll
				pollCtxErr = ctx.Err()
			})

			return []ActiveLockSample{{Relation: "public.orders", LockMode: "ShareLock"}}, nil
		}

		db.execFn = func(_ context.Context, _ int, _ string) error {
			<-inFlightStarted
			go func() {
				time.Sleep(25 * time.Millisecond)
				close(releasePoll)
			}()

			return nil
		}

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond, PostCheckTimeout: 2 * time.Second}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL: "SELECT 1;",
		})

		assert.NoError(t, pollCtxErr, "in-flight lock poll must finish without context cancellation")
		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
	})
}

func TestMigrationVerdict_AccessExclusiveLockThreshold(t *testing.T) {
	t.Run("AccessExclusiveLock exceeding threshold fails with exit_code 4", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.execFn = func(_ context.Context, _ int, _ string) error {
			db.mu.Lock()
			db.activeLocks = []ActiveLockSample{
				{Relation: "public.orders", LockMode: "AccessExclusiveLock"},
				{Relation: "public.events", LockMode: "ShareUpdateExclusiveLock"},
			}
			db.mu.Unlock()

			time.Sleep(110 * time.Millisecond)

			db.mu.Lock()
			db.activeLocks = nil
			db.mu.Unlock()

			return nil
		}

		verifier := &MigrationVerifier{PollInterval: 10 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL:                  "ALTER TABLE public.orders ADD COLUMN status text;",
			MaxAccessExclusiveMS: 40,
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		assert.GreaterOrEqual(t, verdict.ExecutionTimeMS, int64(100))

		var foundAE bool
		for _, l := range verdict.Locks {
			if l.Relation == "public.orders" && l.LockMode == "AccessExclusiveLock" {
				foundAE = true
				assert.Greater(t, l.MaxDurationMS, int64(40))
				assert.GreaterOrEqual(t, l.DurationMS, l.MaxDurationMS)
			}
		}
		assert.True(t, foundAE, "expected AccessExclusiveLock sample for public.orders")

		var foundHazard bool
		for _, h := range verdict.Hazards {
			if h.Code == HazardLockDurationExceeded {
				foundHazard = true
				assert.Equal(t, models.HazardSeverityError, h.Severity)
				assert.Equal(t, "public.orders", h.Relation)
			}
		}
		assert.True(t, foundHazard, "expected LOCK_DURATION_EXCEEDED hazard")
	})

	t.Run("AccessExclusiveLock within threshold passes", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.execFn = func(_ context.Context, _ int, _ string) error {
			db.mu.Lock()
			db.activeLocks = []ActiveLockSample{
				{Relation: "public.orders", LockMode: "AccessExclusiveLock"},
			}
			db.mu.Unlock()

			time.Sleep(35 * time.Millisecond)

			db.mu.Lock()
			db.activeLocks = nil
			db.mu.Unlock()

			return nil
		}

		verifier := &MigrationVerifier{PollInterval: 10 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL:                  "ALTER TABLE public.orders ADD COLUMN status text;",
			MaxAccessExclusiveMS: 1000,
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictPass, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		assert.NotEmpty(t, verdict.Locks)
	})
}

func TestMigrationVerdict_InvalidConstraintDetection(t *testing.T) {
	makeDB := func() *fakeMigrationDB {
		db := newFakeMigrationDB()
		db.beforeConstraints = []ConstraintSnapshot{
			{OID: 1001, Schema: "public", Table: "legacy", Name: "chk_preexisting", Validated: false},
			{OID: 1002, Schema: "public", Table: "orders", Name: "orders_pkey", Validated: true},
		}
		db.afterConstraints = []ConstraintSnapshot{
			{OID: 1001, Schema: "public", Table: "legacy", Name: "chk_preexisting", Validated: false},
			{OID: 1002, Schema: "public", Table: "orders", Name: "orders_pkey", Validated: true},
			{OID: 1003, Schema: "public", Table: "orders", Name: "chk_amount_positive", Validated: false},
		}

		return db
	}

	t.Run("default policy warns on new invalid constraint", func(t *testing.T) {
		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), makeDB(), models.VerifyMigrationRequest{
			SQL: "ALTER TABLE public.orders ADD CONSTRAINT chk_amount_positive CHECK (amount > 0) NOT VALID;",
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictWarn, verdict.Verdict)
		assert.Equal(t, models.ExitCodeOK, verdict.ExitCode)
		require.Len(t, verdict.InvalidConstraints, 1)
		assert.Equal(t, models.InvalidConstraint{
			Schema:         "public",
			Table:          "orders",
			ConstraintName: "chk_amount_positive",
		}, verdict.InvalidConstraints[0])
	})

	t.Run("fail_on_invalid_constraint true fails with exit_code 4", func(t *testing.T) {
		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), makeDB(), models.VerifyMigrationRequest{
			SQL:                     "ALTER TABLE public.orders ADD CONSTRAINT chk_amount_positive CHECK (amount > 0) NOT VALID;",
			FailOnInvalidConstraint: pointer.ToBool(true),
		})

		assert.True(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		require.Len(t, verdict.InvalidConstraints, 1)
	})
}

func TestMigrationVerdict_SQLExecutionAndSetupErrors(t *testing.T) {
	t.Run("statement error stops execution and rolls back transaction", func(t *testing.T) {
		db := newFakeMigrationDB()
		db.rollbackActive = true
		db.execFn = func(_ context.Context, idx int, _ string) error {
			if idx == 1 {
				return &pgconn.PgError{
					Code:    "42P01",
					Message: `relation "missing_table" does not exist`,
					Detail:  "table lookup failed",
					Hint:    "verify schema search_path",
				}
			}

			return nil
		}

		verifier := &MigrationVerifier{PollInterval: 5 * time.Millisecond}
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			Statements: []string{
				"CREATE TABLE temp_ok (id int)",
				"ALTER TABLE missing_table ADD COLUMN x int",
				"SELECT 1",
			},
		})

		assert.False(t, verdict.Succeeded)
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
		assert.Equal(t, 1, db.rollbackCalled, "must rollback failed transaction before post-checks")
		require.NotNil(t, verdict.Error)
		assert.Equal(t, 1, verdict.Error.StatementIndex)
		assert.Equal(t, "42P01", verdict.Error.SQLState)
		assert.Equal(t, `relation "missing_table" does not exist`, verdict.Error.Message)
		assert.Equal(t, "table lookup failed", verdict.Error.Detail)
		assert.Equal(t, "verify schema search_path", verdict.Error.Hint)
		assert.Len(t, db.executedStmts, 2, "must stop executing after first SQL error")
		assert.Contains(t, verdict.Summary, "42P01")
	})

	setupErrCases := []struct {
		name  string
		setup func(db *fakeMigrationDB)
	}{
		{name: "BackendPID error", setup: func(db *fakeMigrationDB) { db.pidErr = errors.New("pid failed") }},
		{name: "pre SnapshotRelations error", setup: func(db *fakeMigrationDB) { db.beforeRelErr = errors.New("rel failed") }},
		{name: "pre SnapshotConstraints error", setup: func(db *fakeMigrationDB) { db.beforeConErr = errors.New("con failed") }},
		{name: "SetTimeout lock_timeout error", setup: func(db *fakeMigrationDB) { db.setTimeoutErrs["lock_timeout"] = errors.New("lock err") }},
		{name: "SetTimeout statement_timeout error", setup: func(db *fakeMigrationDB) { db.setTimeoutErrs["statement_timeout"] = errors.New("stmt err") }},
	}

	for _, tc := range setupErrCases {
		t.Run(tc.name, func(t *testing.T) {
			db := newFakeMigrationDB()
			tc.setup(db)

			verifier := NewMigrationVerifier()
			verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{SQL: "SELECT 1;"})

			assert.False(t, verdict.Succeeded)
			assert.Equal(t, models.VerdictFail, verdict.Verdict)
			assert.Equal(t, models.ExitCodePolicyFailed, verdict.ExitCode)
			require.NotNil(t, verdict.Error)
			assert.Equal(t, -1, verdict.Error.StatementIndex)
		})
	}
}

func TestMigrationVerdict_InvalidRequest(t *testing.T) {
	verifier := NewMigrationVerifier()
	db := newFakeMigrationDB()

	t.Run("empty sql returns exit code 2", func(t *testing.T) {
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{})
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodeInvalidRequest, verdict.ExitCode)
		assert.False(t, verdict.Succeeded)
	})

	t.Run("invalid lock_timeout returns exit code 2", func(t *testing.T) {
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL:         "SELECT 1;",
			LockTimeout: "invalid_duration",
		})
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodeInvalidRequest, verdict.ExitCode)
		assert.False(t, verdict.Succeeded)
	})

	t.Run("invalid statement_timeout returns exit code 2", func(t *testing.T) {
		verdict := verifier.Verify(context.Background(), db, models.VerifyMigrationRequest{
			SQL:              "SELECT 1;",
			StatementTimeout: "not-valid",
		})
		assert.Equal(t, models.VerdictFail, verdict.Verdict)
		assert.Equal(t, models.ExitCodeInvalidRequest, verdict.ExitCode)
		assert.False(t, verdict.Succeeded)
	})
}
