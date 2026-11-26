/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/internal/supabase"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestMythosH2_PersonalTokenCannotBypassMaskedForAgentsByOmittingHeader(t *testing.T) {
	f := newGovFixture(t)
	_, err := f.api.policy.Set(models.QuotaPolicy{
		RequireMaskedForAgents: true,
		MaxClonesPerAgent:      1,
	})
	require.NoError(t, err)

	// Personal-token caller omits X-DBLab-Agent completely: must still be denied on unmasked snapshot.
	aliceCtx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "alice@example.com"})
	aliceReq := httptest.NewRequest(http.MethodPost, "/clone", nil).WithContext(aliceCtx)
	d := f.api.evaluateCloneCreate(aliceReq, "pool@unmasked", "")
	assert.False(t, d.Allowed)
	assert.Equal(t, governance.RuleMaskedForAgents, d.Rule)

	// Stamp a masked snapshot and record first clone; rotating X-DBLab-Agent cannot bypass maxClonesPerAgent.
	_, err = f.api.stamper.Stamp(
		governance.KindSnapshot, "pool@masked", "",
		models.Provenance{SnapshotID: "pool@masked", Masked: true},
	)
	require.NoError(t, err)

	aliceReq1 := httptest.NewRequest(http.MethodPost, "/clone", nil).WithContext(aliceCtx)
	aliceReq1.Header.Set(AgentHeader, "agent-a")
	f.api.recordCloneCreated(aliceReq1, f.source.clones["c1"])

	aliceReq2 := httptest.NewRequest(http.MethodPost, "/clone", nil).WithContext(aliceCtx)
	aliceReq2.Header.Set(AgentHeader, "agent-rotated-b")
	d2 := f.api.evaluateCloneCreate(aliceReq2, "pool@masked", "")
	assert.False(t, d2.Allowed)
	assert.Equal(t, governance.RuleClonesPerAgent, d2.Rule)
}

func TestMythosL7_ProvenanceStampDeletedOnCloneDestroy(t *testing.T) {
	f := newGovFixture(t)
	_, err := f.api.stamper.Stamp(
		governance.KindClone, "reused-id", "",
		models.Provenance{SnapshotID: "pool@masked", Masked: true},
	)
	require.NoError(t, err)

	_, ok := f.api.stamper.Get(governance.KindClone, "reused-id")
	require.True(t, ok)

	f.api.onCloneDestroyed("reused-id")

	_, ok = f.api.stamper.Get(governance.KindClone, "reused-id")
	assert.False(t, ok, "destroying clone must clear its in-memory provenance stamp")
}

func TestMythosL2_SharedBranchSlugIsReserved(t *testing.T) {
	slug := supabase.SanitizeBranchName("shared")
	assert.NotEqual(t, "shared", slug)
	assert.True(t, strings.HasPrefix(slug, "shared-"))
}

func TestMythosLatent_DDLEventTriggerFunctionsPinSearchPath(t *testing.T) {
	sql := logicalcdc.BuildDDLEventTriggerSQL()
	assert.Contains(t, sql, "set search_path = pg_catalog, pg_temp")
	assert.Contains(t, sql, "pg_catalog.pg_logical_emit_message")
	assert.Contains(t, sql, "pg_catalog.jsonb_build_object")
	assert.Contains(t, sql, "pg_catalog.clock_timestamp()")
}
