package srv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/governance"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval"
	retrievalCfg "gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/retrieval/dbmarker"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	dblabCfg "gitlab.com/postgres-ai/database-lab/v3/pkg/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestOwnerFromEmail(t *testing.T) {
	longLocal := strings.Repeat("a", maxOwnerLabelLength+1)

	testCases := []struct {
		name    string
		email   string
		want    string
		wantErr bool
	}{
		{name: "full email", email: "jsmith@acme.io", want: "jsmith@acme.io"},
		{name: "case preserved", email: "JSmith@Acme.io", want: "JSmith@Acme.io"},
		{name: "dotted local part", email: "a.b@acme.io", want: "a.b@acme.io"},
		{name: "underscore and hyphen", email: "j_t-x@acme.io", want: "j_t-x@acme.io"},
		{name: "display name stripped", email: `"John Smith" <jsmith@acme.io>`, want: "jsmith@acme.io"},
		{name: "same local part distinct domains", email: "jsmith@other.io", want: "jsmith@other.io"},
		{name: "plus tag accepted", email: "j+t@acme.io", want: "j+t@acme.io"},
		{name: "no domain rejected", email: "jsmith", wantErr: true},
		{name: "space rejected", email: "bad name@acme.io", wantErr: true},
		{name: "empty local rejected", email: "@acme.io", wantErr: true},
		{name: "too long rejected", email: longLocal + "@acme.io", wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ownerFromEmail(tc.email)
			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestOwnerFromContext_NoIdentity(t *testing.T) {
	assert.Empty(t, ownerFromContext(context.Background()))
}

func TestOwnerFromContext_Identity(t *testing.T) {
	testCases := []struct {
		name  string
		email string
		want  string
	}{
		{name: "valid email yields owner label", email: "jsmith@acme.io", want: "jsmith@acme.io"},
		{name: "plus-tagged email yields owner label", email: "j+t@acme.io", want: "j+t@acme.io"},
		{name: "invalid email yields empty", email: "bad name@acme.io", want: ""},
		{name: "empty email yields empty", email: "", want: ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: tc.email})
			assert.Equal(t, tc.want, ownerFromContext(ctx))
		})
	}
}

func TestResolveOwnerForProvision_FailsClosedOnInvalidIdentity(t *testing.T) {
	t.Run("no identity permits unlabeled shared-token clone", func(t *testing.T) {
		owner, err := resolveOwnerForProvision(context.Background())
		require.NoError(t, err)
		assert.Empty(t, owner)
	})

	t.Run("plus-tagged email resolves deterministic owner", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "alice+dev@acme.io"})
		owner, err := resolveOwnerForProvision(ctx)
		require.NoError(t, err)
		assert.Equal(t, "alice+dev@acme.io", owner)
	})

	t.Run("authenticated identity with empty email fails closed 403", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: ""})
		owner, err := resolveOwnerForProvision(ctx)
		require.Error(t, err)
		assert.Empty(t, owner)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
	})

	t.Run("authenticated identity with unlabelable email fails closed 403", func(t *testing.T) {
		ctx := mw.WithUserIdentity(context.Background(), platform.UserIdentity{Email: "bad/user@acme.io"})
		owner, err := resolveOwnerForProvision(ctx)
		require.Error(t, err)
		assert.Empty(t, owner)

		var modelErr *models.Error
		require.ErrorAs(t, err, &modelErr)
		assert.Equal(t, models.ErrCodeForbidden, modelErr.Code)
	})
}

func TestObservation_NullBodyIsBadRequest(t *testing.T) {
	pl, err := platform.New(context.Background(), platform.Config{}, "instanceID")
	require.NoError(t, err)

	s := &Server{Platform: pl}

	testCases := []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{name: "start observation", path: "/observation/start", handler: s.startObservation},
		{name: "stop observation", path: "/observation/stop", handler: s.stopObservation},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("null"))
			rec := httptest.NewRecorder()

			require.NotPanics(t, func() { tc.handler(rec, req) })
			assert.Equal(t, http.StatusBadRequest, rec.Code)

			var apiErr models.Error
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			assert.Equal(t, models.ErrCodeBadRequest, apiErr.Code)
			assert.Equal(t, errEmptyRequestBody, apiErr.Message)
		})
	}
}

func TestRefresh_PrecheckDoesNotConsumeTheSlot(t *testing.T) {
	s := &Server{Retrieval: &retrieval.Retrieval{}}

	// A refresh already holds the slot, so the handler must reject the request.
	require.NoError(t, s.Retrieval.State.TryStartRefresh())

	rec := httptest.NewRecorder()
	s.refresh(rec, httptest.NewRequest(http.MethodPost, "/full-refresh", nil))

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var apiErr models.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
	assert.Equal(t, retrieval.ErrRefreshInProgress.Error(), apiErr.Message)

	// The rejected request left the slot alone: releasing it lets the running refresh finish
	// and the next one claim it.
	s.Retrieval.State.FinishRefresh()
	assert.NoError(t, s.Retrieval.State.TryStartRefresh())
}

func TestRefresh_ConcurrentRequestsLeaveTheSlotIntact(t *testing.T) {
	s := &Server{Retrieval: &retrieval.Retrieval{}}

	// A refresh already holds the slot, so none of the concurrent requests may start one.
	require.NoError(t, s.Retrieval.State.TryStartRefresh())

	const requests = 16

	codes := make([]int, requests)

	var wg sync.WaitGroup

	wg.Add(requests)

	for i := range codes {
		go func() {
			defer wg.Done()

			rec := httptest.NewRecorder()
			s.refresh(rec, httptest.NewRequest(http.MethodPost, "/full-refresh", nil))
			codes[i] = rec.Code
		}()
	}

	wg.Wait()

	for i, code := range codes {
		assert.Equal(t, http.StatusBadRequest, code, "request %d must be rejected", i)
	}

	// The rejected requests neither claimed nor released the slot: one release frees it.
	s.Retrieval.State.FinishRefresh()
	assert.NoError(t, s.Retrieval.State.CanStartRefresh())
}

func TestCreateSnapshotStampsOnlyTheSnapshotItsJobCreated(t *testing.T) {
	env := newGitLabCompatEnv(t)
	before := env.zfsRunner.liveSnapshots()
	require.NoError(t, os.WriteFile(filepath.Join(env.mountDir, compatPoolName, "data", "PG_VERSION"), []byte("16\n"), 0o600))

	// the snapshot job reads the default PostgreSQL configs from standard/ in the working directory.
	standardDir, err := filepath.Abs("../../configs/standard")
	require.NoError(t, err)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Symlink(standardDir, "standard"))

	r, err := retrieval.New(&dblabCfg.Config{
		Global: env.server.globalCfg,
		Retrieval: retrievalCfg.Config{
			Jobs:     []string{"logicalSnapshot"},
			JobsSpec: map[string]retrievalCfg.JobSpec{"logicalSnapshot": {Name: "logicalSnapshot"}},
		},
	}, env.server.engProps, nil, env.server.pm, env.server.tm, nil)
	require.NoError(t, err)

	env.server.Retrieval = r
	stamper := governance.NewStamper(nil)
	env.server.getGovernance().stamper = stamper

	code, _, body := env.rawRequest(t, http.MethodPost, "/snapshot", compatSharedToken, nil)
	require.Equal(t, http.StatusOK, code, string(body))

	var created models.Snapshot
	require.NoError(t, json.Unmarshal(body, &created))
	require.NotContains(t, before, created.ID)
	assert.Contains(t, env.zfsRunner.liveSnapshots(), created.ID)

	prov, ok := stamper.Get(governance.KindSnapshot, created.ID)
	require.True(t, ok)
	assert.False(t, prov.Masked)

	for _, id := range before {
		_, stamped := stamper.Get(governance.KindSnapshot, id)
		assert.False(t, stamped, "pre-existing snapshot %s must not be stamped", id)
	}
}

func TestCreateSnapshotRepeatedCallsDoNotCollide(t *testing.T) {
	env := newGitLabCompatEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.mountDir, compatPoolName, "data", "PG_VERSION"), []byte("16\n"), 0o600))

	standardDir, err := filepath.Abs("../../configs/standard")
	require.NoError(t, err)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Symlink(standardDir, "standard"))

	r, err := retrieval.New(&dblabCfg.Config{
		Global: env.server.globalCfg,
		Retrieval: retrievalCfg.Config{
			Jobs:     []string{"logicalSnapshot"},
			JobsSpec: map[string]retrievalCfg.JobSpec{"logicalSnapshot": {Name: "logicalSnapshot"}},
		},
	}, env.server.engProps, nil, env.server.pm, env.server.tm, nil)
	require.NoError(t, err)
	env.server.Retrieval = r

	code1, _, body1 := env.rawRequest(t, http.MethodPost, "/snapshot", compatSharedToken, nil)
	require.Equal(t, http.StatusOK, code1, string(body1))

	var snap1 models.Snapshot
	require.NoError(t, json.Unmarshal(body1, &snap1))
	require.NotEmpty(t, snap1.ID)

	code2, _, body2 := env.rawRequest(t, http.MethodPost, "/snapshot", compatSharedToken, nil)
	require.Equal(t, http.StatusOK, code2, string(body2))

	var snap2 models.Snapshot
	require.NoError(t, json.Unmarshal(body2, &snap2))
	require.NotEmpty(t, snap2.ID)
	assert.NotEqual(t, snap1.ID, snap2.ID)

	// The second POST collided on the marker's dataStateAt and fell back to a fresh
	// timestamp, so the pool DBMarker must now hold the fallback dataStateAt of the
	// snapshot this job created.
	marker := dbmarker.NewMarker(filepath.Join(env.mountDir, compatPoolName, "data"))
	cfg, err := marker.GetConfig()
	require.NoError(t, err)

	dsa2, ok := strings.CutPrefix(snap2.ID, compatPoolName+"@snapshot_")
	require.True(t, ok, "unexpected snapshot ID %q", snap2.ID)
	assert.Equal(t, dsa2, cfg.DataStateAt)
	assert.Greater(t, cfg.DataStateAt, "20261125010000")

	// A third POST derives from the updated marker and stays monotonic.
	code3, _, body3 := env.rawRequest(t, http.MethodPost, "/snapshot", compatSharedToken, nil)
	require.Equal(t, http.StatusOK, code3, string(body3))

	var snap3 models.Snapshot
	require.NoError(t, json.Unmarshal(body3, &snap3))
	require.NotEmpty(t, snap3.ID)
	assert.NotEqual(t, snap2.ID, snap3.ID)

	cfg, err = marker.GetConfig()
	require.NoError(t, err)

	dsa3, ok := strings.CutPrefix(snap3.ID, compatPoolName+"@snapshot_")
	require.True(t, ok, "unexpected snapshot ID %q", snap3.ID)
	assert.Equal(t, dsa3, cfg.DataStateAt)
	assert.Greater(t, dsa3, dsa2)
}
