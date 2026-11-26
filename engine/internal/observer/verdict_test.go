/*
2026 © Postgres.ai
*/

package observer

import (
	"context"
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
	beforeRelations   []RelationSnapshot
	afterRelations    []RelationSnapshot
	beforeConstraints []ConstraintSnapshot
	afterConstraints  []ConstraintSnapshot
	relSnapshotCount  int
	conSnapshotCount  int

	activeLocks   []ActiveLockSample
	setTimeouts   map[string]string
	executedStmts []string
	execFn        func(ctx context.Context, idx int, sql string) error
	closed        bool
}

func newFakeMigrationDB() *fakeMigrationDB {
	return &fakeMigrationDB{
		pid:         4242,
		setTimeouts: make(map[string]string),
	}
}

func (f *fakeMigrationDB) BackendPID(_ context.Context) (int32, error) {
	return f.pid, nil
}

func (f *fakeMigrationDB) SnapshotRelations(_ context.Context) ([]RelationSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.relSnapshotCount++
	if f.relSnapshotCount == 1 {
		return f.beforeRelations, nil
	}

	return f.afterRelations, nil
}

func (f *fakeMigrationDB) SnapshotConstraints(_ context.Context) ([]ConstraintSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.conSnapshotCount++
	if f.conSnapshotCount == 1 {
		return f.beforeConstraints, nil
	}

	return f.afterConstraints, nil
}

func (f *fakeMigrationDB) SampleLocks(_ context.Context, _ int32) ([]ActiveLockSample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]ActiveLockSample, len(f.activeLocks))
	copy(out, f.activeLocks)

	return out, nil
}

func (f *fakeMigrationDB) SetTimeout(_ context.Context, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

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
		{
			name:     "drop table",
			sql:      "DROP TABLE IF EXISTS public.legacy_sessions;",
			wantCode: HazardDropTable,
			wantRel:  "public.legacy_sessions",
		},
		{
			name:     "drop column explicit",
			sql:      "ALTER TABLE users DROP COLUMN legacy_token;",
			wantCode: HazardDropColumn,
			wantRel:  "users",
		},
		{
			name:     "drop column shorthand",
			sql:      "ALTER TABLE public.users DROP legacy_token;",
			wantCode: HazardDropColumn,
			wantRel:  "public.users",
		},
		{
			name:     "truncate table",
			sql:      "TRUNCATE TABLE audit_events;",
			wantCode: HazardTruncateTable,
			wantRel:  "audit_events",
		},
		{
			name:     "truncate shorthand",
			sql:      "TRUNCATE audit_events RESTART IDENTITY;",
			wantCode: HazardTruncateTable,
			wantRel:  "audit_events",
		},
		{
			name:     "alter column narrowing type",
			sql:      "ALTER TABLE orders ALTER COLUMN notes TYPE varchar(100);",
			wantCode: HazardAlterColumnType,
			wantRel:  "orders",
		},
		{
			name:     "alter column set data type",
			sql:      "ALTER TABLE orders ALTER total SET DATA TYPE integer USING total::integer;",
			wantCode: HazardAlterColumnType,
			wantRel:  "orders",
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

	t.Run("keywords inside comments and string literals do not trigger false positives", func(t *testing.T) {
		verdict := verifier.AnalyzeOnly(models.VerifyMigrationRequest{
			SQL: `
				-- DROP TABLE users;
				/* TRUNCATE orders; */
				INSERT INTO audit_log (note) VALUES ('DROP TABLE users; ALTER TABLE orders DROP COLUMN id');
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

func TestStaticHazard_SQLSplitterAndTimeoutParser(t *testing.T) {
	script := `
		-- Leading comment
		CREATE OR REPLACE FUNCTION f() RETURNS void AS $$
		BEGIN
			PERFORM 1;
			PERFORM 2;
		END;
		$$ LANGUAGE plpgsql;
		/* outer /* nested */ comment */
		INSERT INTO notes VALUES ('semi;colon');
	`

	stmts := SplitSQLStatements(script)
	require.Len(t, stmts, 2)
	assert.Contains(t, stmts[0], "CREATE OR REPLACE FUNCTION")
	assert.Contains(t, stmts[1], "'semi;colon'")

	validTimeouts := map[string]string{
		"2s":    "2000ms",
		"5m":    "300000ms",
		"5min":  "300000ms",
		"500ms": "500ms",
		"250":   "250ms",
		"0s":    "0",
		"1h":    "3600000ms",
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
			// Pre-existing invalid constraint should not be attributed to this migration.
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

func TestMigrationVerdict_SQLExecutionError(t *testing.T) {
	db := newFakeMigrationDB()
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
	require.NotNil(t, verdict.Error)
	assert.Equal(t, 1, verdict.Error.StatementIndex)
	assert.Equal(t, "42P01", verdict.Error.SQLState)
	assert.Equal(t, `relation "missing_table" does not exist`, verdict.Error.Message)
	assert.Equal(t, "table lookup failed", verdict.Error.Detail)
	assert.Equal(t, "verify schema search_path", verdict.Error.Hint)
	assert.Len(t, db.executedStmts, 2, "must stop executing after first SQL error")
	assert.Contains(t, verdict.Summary, "42P01")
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
}
