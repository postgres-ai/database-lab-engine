/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/joe"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/config/global"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func TestRouter_BranchAndSnapshotRoutes(t *testing.T) {
	const (
		logRoute      = "/branch/{branchName}/log"
		commitRoute   = "/branch/snapshot/{id:.*}"
		branchRoute   = "/branch/{branchName}"
		snapshotRoute = "/snapshot/{id:.*}"
	)

	router := (&Server{Config: &srvCfg.Config{}}).newRouter()
	branch := func(name string) map[string]string { return map[string]string{"branchName": name} }
	id := func(id string) map[string]string { return map[string]string{"id": id} }

	testCases := []struct {
		name   string
		method string
		path   string
		tmpl   string
		vars   map[string]string
	}{
		{name: "log of a branch named snapshot", method: "GET", path: "/branch/snapshot/log", tmpl: logRoute, vars: branch("snapshot")},
		{name: "log of a regular branch", method: "GET", path: "/branch/dev/log", tmpl: logRoute, vars: branch("dev")},
		{name: "commit by raw id", method: "GET", path: "/branch/snapshot/p/main@s", tmpl: commitRoute, vars: id("p/main@s")},
		{name: "commit by encoded id", method: "GET", path: "/branch/snapshot/p%2Fmain%40s", tmpl: commitRoute, vars: id("p/main@s")},
		{name: "snapshot by encoded id", method: "GET", path: "/snapshot/p%2Fmain%40s", tmpl: snapshotRoute, vars: id("p/main@s")},
		{name: "delete branch named snapshot", method: "DELETE", path: "/branch/snapshot", tmpl: branchRoute, vars: branch("snapshot")},
		{name: "create a commit", method: "POST", path: "/branch/snapshot", tmpl: "/branch/snapshot", vars: map[string]string{}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var match mux.RouteMatch

			require.True(t, router.Match(httptest.NewRequest(tc.method, tc.path, nil), &match))
			require.NoError(t, match.MatchErr)

			template, err := match.Route.GetPathTemplate()
			require.NoError(t, err)
			assert.Equal(t, tc.tmpl, template)
			assert.Equal(t, tc.vars, match.Vars)
		})
	}
}

func TestSetGlobalReplacesTheGlobalConfig(t *testing.T) {
	s := &Server{globalCfg: global.Config{Database: global.Database{DBName: "before"}}}
	require.Equal(t, "before", s.GlobalConfig().Database.DBName)

	s.SetGlobal(global.Config{Database: global.Database{DBName: "after"}})
	assert.Equal(t, "after", s.GlobalConfig().Database.DBName)
}

func TestJoeStatementTimeoutFollowsReload(t *testing.T) {
	s := &Server{Config: &srvCfg.Config{}}
	require.Zero(t, s.joeStatementTimeout())

	s.Reload(srvCfg.Config{Joe: srvCfg.Joe{StatementTimeout: 5 * time.Second}})
	assert.Equal(t, 5*time.Second, s.joeStatementTimeout())
}

func TestJoeSessionLimitsFollowReload(t *testing.T) {
	s := &Server{Config: &srvCfg.Config{}, joeService: joe.NewService(nil, &stubJoeExecutor{})}
	alice := joe.WithCaller(context.Background(), "alice@example.com")

	s.Reload(srvCfg.Config{Joe: srvCfg.Joe{MaxSessions: 1}})

	_, err := s.joeService.CreateSession(alice, joe.CreateSessionRequest{CloneID: "clone-a"})
	require.NoError(t, err)

	bob := joe.WithCaller(context.Background(), "bob@example.com")
	err = s.joeService.CheckRoom(bob, "")

	var modelErr *models.Error
	require.ErrorAs(t, err, &modelErr)
	assert.Equal(t, models.ErrCodeConflict, modelErr.Code)
}
