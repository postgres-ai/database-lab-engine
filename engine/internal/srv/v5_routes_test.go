/*
2026 © Postgres.ai
*/

package srv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	v5 "gitlab.com/postgres-ai/database-lab/v3/internal/srv/v5"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type v5Reply struct {
	OK        bool            `json:"ok"`
	RequestID string          `json:"requestId"`
	ExitCode  int             `json:"exitCode"`
	Data      json.RawMessage `json:"data"`
	Error     *v5.Error       `json:"error"`
}

func newV5TestRouter(token string) *mux.Router {
	server := &Server{Config: &srvCfg.Config{VerificationToken: token}, engProps: &global.EngineProps{}, Platform: &platform.Service{}}

	return server.newRouter()
}

func v5Get(t *testing.T, router http.Handler, target, token string) (int, v5Reply) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Verification-Token", token)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	var reply v5Reply

	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply), rec.Body.String())
	assert.Equal(t, reply.RequestID, rec.Header().Get(v5.RequestIDHeader))

	return rec.Code, reply
}

func TestV5API_ServesRootRoutesInEnvelope(t *testing.T) {
	router := newV5TestRouter("secret")

	t.Run("health check needs no token", func(t *testing.T) {
		status, reply := v5Get(t, router, "/api/v5/healthz", "")

		require.Equal(t, http.StatusOK, status)
		assert.True(t, reply.OK)

		var engine models.Engine

		require.NoError(t, json.Unmarshal(reply.Data, &engine))
		assert.NotEmpty(t, engine.Version)
		assert.Equal(t, global.StandardEdition, engine.Edition)
	})

	t.Run("authorized route refuses a wrong token", func(t *testing.T) {
		status, reply := v5Get(t, router, "/api/v5/clones", "wrong")

		require.Equal(t, http.StatusUnauthorized, status)
		assert.Equal(t, v5.CodeUnauthorized, reply.Error.Code)
		assert.Equal(t, int(v5.ExitActionRequired), reply.ExitCode)
	})

	t.Run("admin route refuses a wrong token", func(t *testing.T) {
		status, reply := v5Get(t, router, "/api/v5/admin/config", "wrong")

		require.Equal(t, http.StatusUnauthorized, status)
		assert.Equal(t, v5.CodeUnauthorized, reply.Error.Code)
	})

	t.Run("capabilities refuse a wrong token", func(t *testing.T) {
		status, _ := v5Get(t, router, "/api/v5/capabilities", "wrong")
		assert.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("static api files stay reachable next to the prefix", func(t *testing.T) {
		var match mux.RouteMatch

		require.True(t, router.Match(httptest.NewRequest(http.MethodGet, "/api/openapi-v5.yaml", nil), &match))

		template, err := match.Route.GetPathTemplate()
		require.NoError(t, err)
		assert.Equal(t, "/api/", template)
	})
}

func TestV5API_CapabilitiesCoverEveryRootRoute(t *testing.T) {
	// routes that are not part of the v5 contract: the websocket log stream is served at the root
	// path only, and the health check answers POST only for old monitoring setups.
	outsideContract := map[string]bool{"GET /instance/logs": true, "POST /healthz": true}
	templateVar := regexp.MustCompile(`\{[^}]+\}`)
	router := newV5TestRouter("secret")

	status, reply := v5Get(t, router, "/api/v5/capabilities", "secret")
	require.Equal(t, http.StatusOK, status)

	var caps v5.Capabilities

	require.NoError(t, json.Unmarshal(reply.Data, &caps))
	assert.Equal(t, []int{}, caps.Runtime.Postgres.SupportedMajors, "no standard config directory next to the test binary")

	available := map[string]bool{}
	statuses := map[string]v5.FeatureStatus{}

	for _, feature := range caps.Features {
		statuses[feature.ID] = feature.Status

		for _, e := range feature.Routes {
			available[e.Method+" "+templateVar.ReplaceAllString(e.Path, "{}")] = e.Available
		}
	}

	for _, id := range []string{"capabilities", "instance", "snapshots", "clones", "branches", "observation", "admin"} {
		assert.Equal(t, v5.StatusAvailable, statuses[id], id)
	}

	require.NoError(t, router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		template, err := route.GetPathTemplate()
		if err != nil || route.GetHandler() == nil || template == "/" || template == "/api/" || template == v5.DefaultPrefix ||
			template == v5.DefaultPrefix+"/" {
			return nil
		}

		methods, err := route.GetMethods()
		if err != nil {
			methods = []string{http.MethodGet}
		}

		for _, method := range methods {
			key := method + " " + templateVar.ReplaceAllString(template, "{}")
			if outsideContract[key] {
				continue
			}

			served, known := available[key]
			assert.True(t, known, "%s is served by the engine and missing in the v5 catalog and in openapi-v5.yaml", key)
			assert.True(t, served || !known, "%s is in the catalog and reported as not available", key)
		}

		return nil
	}))
}
