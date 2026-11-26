/*
2026 © Postgres.ai
*/

package models

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJSONAliases_DiffVerdictAndGovernance(t *testing.T) {
	t.Run("DiffRequest accepts include_data alias", func(t *testing.T) {
		var req DiffRequest
		require.NoError(t, json.Unmarshal([]byte(`{"source_branch":"main","target_branch":"feat","include_data":true}`), &req))
		assert.Equal(t, "main", req.SourceBranch)
		assert.Equal(t, "feat", req.TargetBranch)
		assert.True(t, req.IncludeData)
	})

	t.Run("VerifyMigrationRequest accepts max_lock_ms alias", func(t *testing.T) {
		var req VerifyMigrationRequest
		require.NoError(t, json.Unmarshal([]byte(`{"sql":"SELECT 1","max_lock_ms":250}`), &req))
		assert.Equal(t, int64(250), req.MaxAccessExclusiveMS)
		assert.Equal(t, int64(250), req.EffectiveMaxAccessExclusiveMS())

		// Canonical max_access_exclusive_ms takes precedence over max_lock_ms.
		var both VerifyMigrationRequest
		require.NoError(t, json.Unmarshal([]byte(`{"sql":"SELECT 1","max_access_exclusive_ms":800,"max_lock_ms":250}`), &both))
		assert.Equal(t, int64(800), both.MaxAccessExclusiveMS)
	})

	t.Run("QuotaPolicy accepts both snake_case and camelCase requireNetworkIsolationForPII", func(t *testing.T) {
		var snake QuotaPolicy
		require.NoError(t, json.Unmarshal([]byte(`{"require_network_isolation_for_pii":true}`), &snake))
		assert.True(t, snake.RequireNetworkIsolationForPII)

		var camel QuotaPolicy
		require.NoError(t, json.Unmarshal([]byte(`{"requireNetworkIsolationForPII":true}`), &camel))
		assert.True(t, camel.RequireNetworkIsolationForPII)
	})

	t.Run("NormalizeMaskingPolicySHA strips sha256 prefix and lowercases", func(t *testing.T) {
		bare := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		assert.Equal(t, bare, NormalizeMaskingPolicySHA("  SHA256:"+bare+"  "))
		assert.True(t, IsValidMaskingPolicySHA("sha256:"+bare))
		assert.True(t, IsValidMaskingPolicySHA(bare))
		assert.False(t, IsValidMaskingPolicySHA("sha256:short"))
	})
}
