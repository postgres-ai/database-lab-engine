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
	stmts, err := mergeFallbackRoleSetup("app_user", []string{`set local request.jwt.claims = '{}'`})
	require.NoError(t, err)
	assert.Equal(t, []string{"set local role app_user", `set local request.jwt.claims = '{}'`}, stmts)

	// Already has set local role -> keep existing.
	existing := []string{"set local role authenticated", `set local request.jwt.claims = '{}'`}
	stmts, err = mergeFallbackRoleSetup("app_user", existing)
	require.NoError(t, err)
	assert.Equal(t, existing, stmts)

	// Superuser or empty fallback -> untouched.
	stmts, err = mergeFallbackRoleSetup("postgres", nil)
	require.NoError(t, err)
	assert.Nil(t, stmts)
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

func TestPlanCloneConnection_SecurityPolicies(t *testing.T) {
	t.Run("restricted clone with credentials uses direct DSN instead of superuser connector", func(t *testing.T) {
		clone := &models.Clone{
			ID: "c-restricted",
			DB: models.Database{
				Host:     "127.0.0.1",
				Port:     "6001",
				Username: "restricted_app",
				Password: "pw",
				DBName:   "app",
			},
		}

		plan, err := PlanCloneConnection(clone, "", true, false)
		require.NoError(t, err)
		assert.False(t, plan.UseConnector)
		assert.Equal(t, "restricted_app", plan.EffectiveUser)
		assert.Contains(t, plan.DSN, "user=restricted_app")
	})

	t.Run("restricted clone without direct DSN rejects superuser connector by default", func(t *testing.T) {
		clone := &models.Clone{
			ID: "c-restricted-nodsn",
			DB: models.Database{
				Username: "restricted_app",
			},
		}

		_, err := PlanCloneConnection(clone, "", true, false)
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeUnauthorized, modelErr.Code)
	})

	t.Run("restricted clone without direct DSN allowed when superuser explicitly permitted with fallback role", func(t *testing.T) {
		clone := &models.Clone{
			ID: "c-restricted-nodsn",
			DB: models.Database{
				Username: "restricted_app",
			},
		}

		plan, err := PlanCloneConnection(clone, "", true, true)
		require.NoError(t, err)
		assert.True(t, plan.UseConnector)
		assert.Equal(t, "restricted_app", plan.EffectiveUser)
		assert.Equal(t, "restricted_app", plan.FallbackRole)
	})

	t.Run("rejects explicit superuser username when not permitted", func(t *testing.T) {
		clone := &models.Clone{
			ID: "c1",
			DB: models.Database{Host: "localhost", Port: "5432", DBName: "app"},
		}

		_, err := PlanCloneConnection(clone, "postgres", true, false)
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeUnauthorized, modelErr.Code)
	})

	t.Run("unrestricted clone with connector uses connector", func(t *testing.T) {
		clone := &models.Clone{
			ID: "c-unrestricted",
			DB: models.Database{Username: "postgres"},
		}

		plan, err := PlanCloneConnection(clone, "", true, false)
		require.NoError(t, err)
		assert.True(t, plan.UseConnector)
	})

	t.Run("nil clone returns not found", func(t *testing.T) {
		_, err := PlanCloneConnection(nil, "", true, false)
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeNotFound, modelErr.Code)
	})

	t.Run("PGXExecutor enforces policy before dialing", func(t *testing.T) {
		provider := &stubConnectorProvider{
			fakeCloneProvider: newFakeCloneProvider(),
			connectErr:        errors.New("connector unavailable"),
		}
		exec := NewPGXExecutor(provider)

		restrictedClone := &models.Clone{
			ID: "c-restricted",
			DB: models.Database{Username: "restricted_user"},
		}

		_, err := exec.QueryExplain(context.Background(), restrictedClone, ExplainQueryInput{SQL: "explain select 1"})
		require.Error(t, err)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeUnauthorized, modelErr.Code)

		_, err = exec.ExecQuery(context.Background(), restrictedClone, ExecQueryInput{SQL: "analyze"})
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeUnauthorized, modelErr.Code)

		// WithAllowSuperuser enables connector path (which returns connectorErr here).
		exec.WithAllowSuperuser(true)
		_, err = exec.ExecQuery(context.Background(), restrictedClone, ExecQueryInput{SQL: "analyze"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "connector unavailable")
	})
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
