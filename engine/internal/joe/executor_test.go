/*
2026 © Postgres.ai
*/

package joe

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type stubConnectorProvider struct {
	*fakeCloneProvider
	connectErr error
}

func (s *stubConnectorProvider) ConnectToClone(_ context.Context, _ string) (*pgx.Conn, error) {
	return nil, s.connectErr
}

func TestValidateRoleIdentifierAndBuilders(t *testing.T) {
	validCases := []string{
		"",
		"authenticated",
		"anon",
		"_internal_role_1",
		"AppUser_99",
		strings.Repeat("a", 63),
	}

	for _, role := range validCases {
		got, err := ValidateRoleIdentifier(role)
		require.NoError(t, err, "role %q should be valid", role)
		assert.Equal(t, strings.TrimSpace(role), got)
	}

	invalidCases := []string{
		"1starts_with_digit",
		"role-with-dash",
		"role with space",
		"authenticated; drop table users",
		"role' OR '1'='1",
		`"quoted"`,
		strings.Repeat("a", 64),
	}

	for _, role := range invalidCases {
		_, err := ValidateRoleIdentifier(role)
		require.Error(t, err, "role %q must be rejected", role)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
	}

	assert.True(t, IsSuperuserRole("postgres"))
	assert.True(t, IsSuperuserRole("POSTGRES"))
	assert.False(t, IsSuperuserRole("authenticated"))
	assert.False(t, IsSuperuserRole(""))

	stmt, err := BuildRoleStatement("authenticated")
	require.NoError(t, err)
	assert.Equal(t, "set local role authenticated", stmt)

	emptyStmt, err := BuildRoleStatement("")
	require.NoError(t, err)
	assert.Empty(t, emptyStmt)

	_, err = BuildRoleStatement("bad;role")
	require.Error(t, err)

	execStmt, err := BuildExecRoleStatement("app_writer")
	require.NoError(t, err)
	assert.Equal(t, "set role app_writer", execStmt)

	emptyExecStmt, err := BuildExecRoleStatement("")
	require.NoError(t, err)
	assert.Empty(t, emptyExecStmt)

	_, err = BuildExecRoleStatement("bad-role")
	require.Error(t, err)
}

func TestBuildSetupStatements_RLSAndRoleOrdering(t *testing.T) {
	t.Run("defaults to authenticated role BEFORE jwt claims", func(t *testing.T) {
		stmts, err := BuildSetupStatements("", json.RawMessage(`{"sub":"u1","org":"o'reilly"}`))
		require.NoError(t, err)
		require.Len(t, stmts, 2)
		assert.Equal(t, "set local role authenticated", stmts[0])
		assert.Equal(t, `set local request.jwt.claims = '{"sub":"u1","org":"o''reilly"}'`, stmts[1])
	})

	t.Run("uses explicit non-superuser role BEFORE jwt claims", func(t *testing.T) {
		stmts, err := BuildSetupStatements("anon", json.RawMessage(`"{\"sub\":\"u2\"}"`))
		require.NoError(t, err)
		require.Len(t, stmts, 2)
		assert.Equal(t, "set local role anon", stmts[0])
		assert.Equal(t, `set local request.jwt.claims = '{"sub":"u2"}'`, stmts[1])
	})

	t.Run("rejects superuser role with jwt impersonation", func(t *testing.T) {
		_, err := BuildSetupStatements("postgres", json.RawMessage(`{"sub":"u1"}`))
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
	})

	t.Run("emits role only when no jwt claims", func(t *testing.T) {
		stmts, err := BuildSetupStatements("readonly_role", nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"set local role readonly_role"}, stmts)
	})

	t.Run("returns nil when both empty or null", func(t *testing.T) {
		stmts, err := BuildSetupStatements("", json.RawMessage(`null`))
		require.NoError(t, err)
		assert.Nil(t, stmts)
	})

	t.Run("rejects malformed jwt claims and invalid roles", func(t *testing.T) {
		_, err := BuildSetupStatements("bad;role", nil)
		require.Error(t, err)

		_, err = BuildSetupStatements("", json.RawMessage(`{invalid`))
		require.Error(t, err)

		_, err = BuildSetupStatements("", json.RawMessage(`"not json"`))
		require.Error(t, err)

		_, err = BuildSetupStatements("", json.RawMessage(`[1,2]`))
		require.Error(t, err)
	})
}

func TestMergeFallbackRoleSetup(t *testing.T) {
	claims := `set local request.jwt.claims = '{}'`
	existing := []string{"set local role authenticated", claims}

	testCases := []struct {
		name    string
		plan    ConnectionPlan
		setup   []string
		want    []string
		wantErr bool
	}{
		{name: "requested role goes first", plan: ConnectionPlan{FallbackRole: "app_user"}, setup: []string{claims}, want: []string{"set local role app_user", claims}},
		{name: "a role already set by the caller is kept", plan: ConnectionPlan{FallbackRole: "app_user"}, setup: existing, want: existing},
		{name: "the default superuser needs no switch", plan: ConnectionPlan{FallbackRole: "postgres"}},
		{name: "no fallback role", plan: ConnectionPlan{}},
		{name: "clone user with a hyphen is quoted", plan: ConnectionPlan{FallbackRole: "app-user", fallbackIsCloneUser: true}, want: []string{`set local role "app-user"`}},
		{name: "clone user keeps its case", plan: ConnectionPlan{FallbackRole: "Alice", fallbackIsCloneUser: true}, want: []string{`set local role "Alice"`}},
		{name: "clone user with a quote is escaped", plan: ConnectionPlan{FallbackRole: `a"b`, fallbackIsCloneUser: true}, want: []string{`set local role "a""b"`}},
		{name: "requested role must be a plain identifier", plan: ConnectionPlan{FallbackRole: "app-user"}, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := mergeFallbackRoleSetup(tc.plan, tc.setup)
			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, stmts)
		})
	}
}

func TestExecRoleStatement(t *testing.T) {
	testCases := []struct {
		name      string
		plan      ConnectionPlan
		requested string
		want      string
	}{
		{name: "role from the request wins", plan: ConnectionPlan{FallbackRole: "app-user", fallbackIsCloneUser: true}, requested: "reader", want: "set role reader"},
		{name: "clone user is quoted", plan: ConnectionPlan{FallbackRole: "app-user", fallbackIsCloneUser: true}, want: `set role "app-user"`},
		{name: "requested user stays unquoted", plan: ConnectionPlan{FallbackRole: "app_user"}, want: "set role app_user"},
		{name: "the default superuser needs no switch", plan: ConnectionPlan{FallbackRole: "postgres", fallbackIsCloneUser: true}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := execRoleStatement(tc.plan, tc.requested)
			require.NoError(t, err)
			assert.Equal(t, tc.want, stmt)
		})
	}
}

func TestBuildCloneDSNForUser(t *testing.T) {
	t.Run("replaces existing user in ConnStr", func(t *testing.T) {
		dsn, err := BuildCloneDSNForUser(&models.Clone{
			ID: "c1",
			DB: models.Database{
				ConnStr:  "host=127.0.0.1 port=6000 user=olduser dbname=app",
				Password: "secret",
			},
		}, "restricted_user")
		require.NoError(t, err)
		assert.Contains(t, dsn, "user=restricted_user")
		assert.NotContains(t, dsn, "user=olduser")
		assert.Contains(t, dsn, "password=secret")
	})

	t.Run("appends user when missing from ConnStr", func(t *testing.T) {
		dsn, err := BuildCloneDSNForUser(&models.Clone{
			ID: "c2",
			DB: models.Database{
				ConnStr: "host=127.0.0.1 port=6000 dbname=app",
			},
		}, "reader")
		require.NoError(t, err)
		assert.Equal(t, "host=127.0.0.1 port=6000 dbname=app user=reader", dsn)
	})

	t.Run("overrides user in discrete fields", func(t *testing.T) {
		dsn, err := BuildCloneDSNForUser(&models.Clone{
			ID: "c3",
			DB: models.Database{
				Host:     "localhost",
				Port:     "6001",
				Username: "orig_user",
				Password: "pw",
				DBName:   "prod",
			},
		}, "custom_user")
		require.NoError(t, err)
		assert.Contains(t, dsn, "user=custom_user")
		assert.NotContains(t, dsn, "orig_user")
	})

	t.Run("rejects clone with only username and no endpoint", func(t *testing.T) {
		_, err := BuildCloneDSNForUser(&models.Clone{
			ID: "c-no-endpoint",
			DB: models.Database{Username: "app_user"},
		}, "")
		require.Error(t, err)
	})

	t.Run("rejects invalid username override", func(t *testing.T) {
		_, err := BuildCloneDSNForUser(&models.Clone{
			ID: "c4",
			DB: models.Database{Host: "localhost", Port: "5432"},
		}, "bad;user")
		require.Error(t, err)
	})
}

func TestPlanCloneConnection(t *testing.T) {
	endpoint := models.Database{Host: "127.0.0.1", Port: "6001", Username: "app_user", Password: "pw", DBName: "app"}

	testCases := []struct {
		name          string
		db            models.Database
		requestedUser string
		hasConnector  bool
		useConnector  bool
		effectiveUser string
		fallbackRole  string
		dsnContains   string
	}{
		{name: "connector serves a clone with a non-default user", db: models.Database{Username: "app_user"}, hasConnector: true,
			useConnector: true, effectiveUser: "app_user", fallbackRole: "app_user"},
		{name: "connector is preferred over clone credentials", db: endpoint, hasConnector: true,
			useConnector: true, effectiveUser: "app_user", fallbackRole: "app_user"},
		{name: "connector serves the default user", db: models.Database{Username: "postgres"}, hasConnector: true,
			useConnector: true, effectiveUser: "postgres", fallbackRole: "postgres"},
		{name: "requested user becomes the role", db: models.Database{Username: "app_user"}, requestedUser: "authenticated", hasConnector: true,
			useConnector: true, effectiveUser: "authenticated", fallbackRole: "authenticated"},
		{name: "without a connector the clone parameters are used", db: endpoint,
			effectiveUser: "app_user", dsnContains: "user=app_user"},
		{name: "without a connector the requested user overrides the dsn user", db: endpoint, requestedUser: "reporting",
			effectiveUser: "reporting", dsnContains: "user=reporting"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanCloneConnection(&models.Clone{ID: "c1", DB: tc.db}, tc.requestedUser, tc.hasConnector)
			require.NoError(t, err)

			assert.Equal(t, tc.useConnector, plan.UseConnector)
			assert.Equal(t, tc.effectiveUser, plan.EffectiveUser)
			assert.Equal(t, tc.fallbackRole, plan.FallbackRole)
			assert.Contains(t, plan.DSN, tc.dsnContains)
		})
	}

	t.Run("connector plan carries no dsn", func(t *testing.T) {
		plan, err := PlanCloneConnection(&models.Clone{ID: "c1", DB: endpoint}, "", true)
		require.NoError(t, err)
		assert.Empty(t, plan.DSN)
	})

	t.Run("nil clone returns not found", func(t *testing.T) {
		_, err := PlanCloneConnection(nil, "", true)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)
	})

	t.Run("invalid requested user is rejected", func(t *testing.T) {
		_, err := PlanCloneConnection(&models.Clone{ID: "c1", DB: endpoint}, "bad;user", true)
		require.Error(t, err)
	})

	t.Run("no connector and no endpoint is rejected", func(t *testing.T) {
		_, err := PlanCloneConnection(&models.Clone{ID: "c1", DB: models.Database{Username: "app_user"}}, "", false)
		require.Error(t, err)
	})
}

func TestPGXExecutor_ConnectorFailureIsReported(t *testing.T) {
	provider := &stubConnectorProvider{fakeCloneProvider: newFakeCloneProvider(), connectErr: errors.New("connector unavailable")}
	exec := NewPGXExecutor(provider)
	clone := &models.Clone{ID: "c1", DB: models.Database{Host: "127.0.0.1", Port: "6001", Username: "app_user", DBName: "app"}}

	_, err := exec.QueryExplain(context.Background(), clone, ExplainQueryInput{SQL: "explain select 1"})
	require.ErrorContains(t, err, "connector unavailable")

	_, err = exec.ExecQuery(context.Background(), clone, ExecQueryInput{SQL: "analyze"})
	require.ErrorContains(t, err, "connector unavailable")
}

func TestStatementTimeoutSQL(t *testing.T) {
	assert.Equal(t, "set statement_timeout = 300000", statementTimeoutSQL(defaultStatementTimeout))
	assert.Equal(t, "set statement_timeout = 1500", statementTimeoutSQL(1500*time.Millisecond))
}

func TestPGXExecutor_CurrentStatementTimeout(t *testing.T) {
	limit := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }

	tests := []struct {
		name  string
		limit func() time.Duration
		want  time.Duration
	}{
		{name: "unset keeps the default", limit: nil, want: defaultStatementTimeout},
		{name: "zero keeps the default", limit: limit(0), want: defaultStatementTimeout},
		{name: "negative keeps the default", limit: limit(-time.Second), want: defaultStatementTimeout},
		{name: "configured value is used", limit: limit(5 * time.Second), want: 5 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec := NewPGXExecutor(newFakeCloneProvider()).WithStatementTimeout(tt.limit)
			assert.Equal(t, tt.want, exec.currentStatementTimeout())
		})
	}

	t.Run("a changed value applies to the next call", func(t *testing.T) {
		current := time.Minute
		exec := NewPGXExecutor(newFakeCloneProvider()).WithStatementTimeout(func() time.Duration { return current })
		require.Equal(t, time.Minute, exec.currentStatementTimeout())

		current = 5 * time.Second
		assert.Equal(t, 5*time.Second, exec.currentStatementTimeout())
	})
}

func TestNewPGXExecutor_TypedNilProviderHasNoConnector(t *testing.T) {
	assert.Nil(t, NewPGXExecutor((*stubConnectorProvider)(nil)).connector)
}

func TestClassifyPGError(t *testing.T) {
	assert.NoError(t, ClassifyPGError(nil))

	plain := errors.New("network timeout")
	assert.Equal(t, plain, ClassifyPGError(plain))

	userErrors := []*pgconn.PgError{
		{Code: "42601", Message: `syntax error at or near "FROM"`},
		{Code: "42P01", Message: `relation "missing_tbl" does not exist`},
		{Code: "42501", Message: "permission denied for table secrets"},
		{Code: "22012", Message: "division by zero"},
		{Code: "23505", Message: "duplicate key value", Detail: "Key (id)=(1) already exists."},
		{Code: "57014", Message: "canceling statement due to statement timeout"},
		{Code: "P0001", Message: "custom plpgsql exception"},
	}

	for _, pgErr := range userErrors {
		classified := ClassifyPGError(pgErr)

		var modelErr *models.Error
		require.ErrorAs(t, classified, &modelErr, "SQLSTATE %s must map to BAD_REQUEST", pgErr.Code)
		assert.Equal(t, models.ErrCodeBadRequest, modelErr.Code)
		assert.Contains(t, modelErr.Message, pgErr.Message)
		assert.Contains(t, modelErr.Message, pgErr.Code)
	}

	infraErrors := []*pgconn.PgError{
		{Code: "08006", Message: "connection failure"},
		{Code: "53300", Message: "too many connections"},
		{Code: "XX000", Message: "internal error"},
		{Code: "X", Message: "malformed code"},
	}

	for _, pgErr := range infraErrors {
		classified := ClassifyPGError(pgErr)

		var modelErr *models.Error
		assert.False(t, errors.As(classified, &modelErr), "SQLSTATE %s must remain internal error", pgErr.Code)
	}
}
