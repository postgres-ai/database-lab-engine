/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/cloning"
	"gitlab.com/postgres-ai/database-lab/v3/internal/diff"
	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type inspectCall struct {
	cloneID string
	opts    diff.InspectOptions
}

func fakeInspector(inspections map[string]*diff.Inspection, calls *[]inspectCall) cloneInspector {
	return func(_ context.Context, cloneID string, opts diff.InspectOptions) (*diff.Inspection, error) {
		*calls = append(*calls, inspectCall{cloneID: cloneID, opts: opts})

		inspection, ok := inspections[cloneID]
		if !ok {
			return nil, models.New(models.ErrCodeNotFound, "clone \""+cloneID+"\" not found")
		}

		if inspection == nil {
			return nil, errors.New("connection refused")
		}

		return inspection, nil
	}
}

func diffInspection(tables ...string) *diff.Inspection {
	snap := diff.NewSchemaSnapshot()
	snap.Schemas["public"] = struct{}{}

	stats := []diff.TableStats{}

	for _, name := range tables {
		snap.Tables[diff.ObjectKey{Schema: "public", Name: name}] = diff.NewTable("public", name)
		stats = append(stats, diff.TableStats{Schema: "public", Table: name, Rows: 10, Bytes: 100, Exact: true})
	}

	return &diff.Inspection{Schema: snap, Tables: stats}
}

func postDiff(h *diffHandler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.diffClones(rec, httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(body)))

	return rec
}

func errorMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()

	var apiErr models.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))

	return apiErr.Message
}

func TestDiffHandler_RejectsInvalidRequests(t *testing.T) {
	testCases := []struct {
		name string
		body string
		want string
	}{
		{name: "malformed json", body: "{", want: "failed to unmarshal json"},
		{name: "null body", body: "null", want: "are required"},
		{name: "missing target", body: `{"sourceCloneId":"a"}`, want: "are required"},
		{name: "same clone", body: `{"sourceCloneId":"a","targetCloneId":"a"}`, want: "must differ"},
		{name: "same branch", body: `{"sourceBranch":"main","targetBranch":"main"}`, want: "must differ"},
		{name: "both source clone and branch", body: `{"sourceCloneId":"a","sourceBranch":"main","targetCloneId":"b"}`, want: "not both"},
		{name: "both target clone and branch", body: `{"sourceCloneId":"a","targetCloneId":"b","targetBranch":"feat"}`, want: "not both"},
		{name: "both target clone and checkpoint", body: `{"sourceCloneId":"a","targetCloneId":"b","checkpointName":"cp1"}`, want: "not both"},
		{name: "empty schema", body: `{"sourceCloneId":"a","targetCloneId":"b","schemas":[""]}`, want: `invalid schema name ""`},
		{name: "long exposed schema", body: `{"sourceCloneId":"a","targetCloneId":"b","postgrestSchemas":["` + strings.Repeat("s", 64) + `"]}`,
			want: "invalid schema name"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []inspectCall

			rec := postDiff(&diffHandler{inspect: fakeInspector(nil, &calls), now: time.Now}, tc.body)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, errorMessage(t, rec), tc.want)
			assert.Empty(t, calls)
		})
	}
}

func TestDiffHandler_BranchAndCheckpointResolution(t *testing.T) {
	clones := []*models.Clone{
		{ID: "c-creating", Branch: "main", Status: models.Status{Code: models.StatusCreating}},
		{ID: "c-main", Branch: "main", Status: models.Status{Code: models.StatusOK},
			Snapshot: &models.Snapshot{ID: "pool/branch/main@snap_base", Branch: "main", Message: "base"}},
		{ID: "c-feat", Branch: "feat", Status: models.Status{Code: models.StatusOK},
			Snapshot: &models.Snapshot{ID: "pool/branch/feat@cp_after", Branch: "feat", Message: "after-mig"}},
		{ID: "c-main-cp", Branch: "main", Status: models.Status{Code: models.StatusOK},
			Snapshot: &models.Snapshot{ID: "pool/branch/main@cp_before", Branch: "main", Message: "before-mig"}},
	}

	inspections := map[string]*diff.Inspection{
		"c-main":    diffInspection("users"),
		"c-feat":    diffInspection("users", "orders"),
		"c-main-cp": diffInspection("users", "audit"),
	}

	successCases := []struct {
		name           string
		body           string
		wantSourceID   string
		wantTargetID   string
		wantSrcBranch  string
		wantTgtBranch  string
		wantCheckpoint string
	}{
		{
			name: "camelCase branches", body: `{"sourceBranch":"main","targetBranch":"feat"}`,
			wantSourceID: "c-main", wantTargetID: "c-feat", wantSrcBranch: "main", wantTgtBranch: "feat",
		},
		{
			name: "snake_case branches", body: `{"source_branch":"main","target_branch":"feat"}`,
			wantSourceID: "c-main", wantTargetID: "c-feat", wantSrcBranch: "main", wantTgtBranch: "feat",
		},
		{
			name: "checkpoint by snapshot suffix", body: `{"source_branch":"main","checkpoint_name":"cp_after"}`,
			wantSourceID: "c-main", wantTargetID: "c-feat", wantSrcBranch: "main", wantCheckpoint: "cp_after",
		},
		{
			name: "checkpoint by message on same branch", body: `{"sourceBranch":"main","targetBranch":"main","checkpointName":"before-mig"}`,
			wantSourceID: "c-main", wantTargetID: "c-main-cp", wantSrcBranch: "main", wantTgtBranch: "main", wantCheckpoint: "before-mig",
		},
		{
			name: "clone id to checkpoint by full snapshot id", body: `{"sourceCloneId":"c-main","checkpointName":"pool/branch/feat@cp_after"}`,
			wantSourceID: "c-main", wantTargetID: "c-feat", wantCheckpoint: "pool/branch/feat@cp_after",
		},
	}

	for _, tc := range successCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []inspectCall

			h := &diffHandler{
				inspect:    fakeInspector(inspections, &calls),
				listClones: func() []*models.Clone { return clones },
				now:        time.Now,
			}

			rec := postDiff(h, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp models.DiffResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, tc.wantSourceID, resp.SourceCloneID)
			assert.Equal(t, tc.wantTargetID, resp.TargetCloneID)
			assert.Equal(t, tc.wantSrcBranch, resp.SourceBranch)
			assert.Equal(t, tc.wantTgtBranch, resp.TargetBranch)
			assert.Equal(t, tc.wantCheckpoint, resp.CheckpointName)
			require.Len(t, calls, 2)
			assert.Equal(t, tc.wantSourceID, calls[0].cloneID)
			assert.Equal(t, tc.wantTargetID, calls[1].cloneID)
		})
	}

	errorCases := []struct {
		name string
		body string
		want string
	}{
		{name: "no running clone for source branch", body: `{"source_branch":"missing","target_branch":"feat"}`,
			want: `no running clone found for source branch "missing"`},
		{name: "no running clone for target branch", body: `{"source_branch":"main","target_branch":"missing"}`,
			want: `no running clone found for target branch "missing"`},
		{name: "no running clone for checkpoint", body: `{"source_branch":"main","checkpoint_name":"no-such-cp"}`,
			want: `no running clone found for checkpoint "no-such-cp"`},
		{name: "checkpoint missing on target branch", body: `{"source_branch":"main","target_branch":"feat","checkpoint_name":"cp_before"}`,
			want: `no running clone found for checkpoint "cp_before" on branch "feat"`},
		{name: "resolved to same clone", body: `{"sourceCloneId":"c-main","targetBranch":"main"}`,
			want: `resolved to the same clone "c-main"`},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []inspectCall

			h := &diffHandler{
				inspect:    fakeInspector(inspections, &calls),
				listClones: func() []*models.Clone { return clones },
				now:        time.Now,
			}

			rec := postDiff(h, tc.body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, errorMessage(t, rec), tc.want)
			assert.Empty(t, calls)
		})
	}
}

func TestDiffHandler_InspectionErrors(t *testing.T) {
	testCases := []struct {
		name        string
		inspections map[string]*diff.Inspection
		wantCode    int
		wantMessage string
	}{
		{name: "source not found", inspections: map[string]*diff.Inspection{"b": diffInspection()}, wantCode: http.StatusNotFound,
			wantMessage: `clone "a" not found`},
		{name: "target not found", inspections: map[string]*diff.Inspection{"a": diffInspection()}, wantCode: http.StatusNotFound,
			wantMessage: `clone "b" not found`},
		{name: "connection failure", inspections: map[string]*diff.Inspection{"a": nil}, wantCode: http.StatusInternalServerError,
			wantMessage: "connection refused"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []inspectCall

			rec := postDiff(&diffHandler{inspect: fakeInspector(tc.inspections, &calls), now: time.Now},
				`{"sourceCloneId":"a","targetCloneId":"b"}`)

			assert.Equal(t, tc.wantCode, rec.Code)
			assert.Contains(t, errorMessage(t, rec), tc.wantMessage)
		})
	}
}

func TestDiffHandler_ReturnsDiff(t *testing.T) {
	var calls []inspectCall

	stamp := time.Date(2026, 11, 25, 10, 0, 0, 0, time.FixedZone("x", 3600))
	h := &diffHandler{
		inspect: fakeInspector(map[string]*diff.Inspection{"a": diffInspection("users", "old"), "b": diffInspection("users")}, &calls),
		now:     func() time.Time { return stamp },
	}

	rec := postDiff(h, `{"sourceCloneId":"a","targetCloneId":"b","schemas":["app"],"includeData":true,"includePostgREST":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp models.DiffResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	assert.Equal(t, "a", resp.SourceCloneID)
	assert.Equal(t, "b", resp.TargetCloneID)
	assert.True(t, resp.GeneratedAt.Equal(stamp))
	assert.Equal(t, "UTC", resp.GeneratedAt.Location().String())
	assert.True(t, resp.HasSchemaChanges)
	assert.True(t, resp.HasBreakingPostgREST)
	assert.Contains(t, resp.MigrationSQL, `drop table if exists "public"."old";`)
	assert.Equal(t, 1, resp.Summary.TablesDropped)
	require.Len(t, resp.DataDeltas, 2)
	assert.Equal(t, int64(-10), resp.DataDeltas[0].RowDelta)

	require.Len(t, calls, 2)
	assert.Equal(t, "a", calls[0].cloneID)
	assert.Equal(t, "b", calls[1].cloneID)
	assert.Equal(t, diff.InspectOptions{Schemas: []string{"app", "public"}, IncludeData: true, Stats: diff.DefaultStatsOptions()}, calls[0].opts)
}

func TestDiffHandler_RouteRequiresToken(t *testing.T) {
	r := mux.NewRouter()
	s := &Server{}
	s.registerDiffRoutes(r, mw.NewAuth(mw.StaticToken("secret"), nil))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{}`)))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	req := httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{}`))
	req.Header.Set(mw.VerificationTokenHeader, "secret")

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diff", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestDiffHandler_RefusesRestrictedClones(t *testing.T) {
	restricted := map[string]bool{"restricted-clone": true}
	checkRestricted := func(_ context.Context, cloneID string) error {
		if restricted[cloneID] {
			return models.New(models.ErrCodeForbidden, "restricted clone "+cloneID)
		}

		return nil
	}

	t.Run("rejects restricted source clone", func(t *testing.T) {
		var calls []inspectCall
		h := &diffHandler{
			inspect:         fakeInspector(map[string]*diff.Inspection{"restricted-clone": diffInspection("users"), "ok-clone": diffInspection("users")}, &calls),
			checkRestricted: checkRestricted,
			now:             time.Now,
		}

		rec := postDiff(h, `{"sourceCloneId":"restricted-clone","targetCloneId":"ok-clone"}`)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, calls)
	})

	t.Run("rejects restricted target clone", func(t *testing.T) {
		var calls []inspectCall
		h := &diffHandler{
			inspect:         fakeInspector(map[string]*diff.Inspection{"ok-clone": diffInspection("users"), "restricted-clone": diffInspection("users")}, &calls),
			checkRestricted: checkRestricted,
			now:             time.Now,
		}

		rec := postDiff(h, `{"sourceCloneId":"ok-clone","targetCloneId":"restricted-clone"}`)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, calls)
	})

	t.Run("rejects restricted parent clone before creating temporary checkpoint clone", func(t *testing.T) {
		var calls []inspectCall
		checkpointStarted := false
		h := &diffHandler{
			inspect:         fakeInspector(map[string]*diff.Inspection{"restricted-clone": diffInspection("users"), "temp-cp": diffInspection("users")}, &calls),
			checkRestricted: checkRestricted,
			resolveCheckpoint: func(_ context.Context, _, _ string) (string, func(), error) {
				checkpointStarted = true
				return "temp-cp", func() {}, nil
			},
			now: time.Now,
		}

		rec := postDiff(h, `{"sourceCloneId":"restricted-clone","checkpointName":"cp1"}`)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.False(t, checkpointStarted)
		assert.Empty(t, calls)
	})
}

func startFakeRolePGServer(t *testing.T, superusers map[string]bool) uint {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}

			go serveFakeRolePGConn(conn, superusers)
		}
	}()

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok)

	return uint(tcpAddr.Port)
}

func serveFakeRolePGConn(conn net.Conn, superusers map[string]bool) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	backend := pgproto3.NewBackend(conn, conn)

	msg, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}

	if _, isSSL := msg.(*pgproto3.SSLRequest); isSSL {
		if _, err := conn.Write([]byte{'N'}); err != nil {
			return
		}

		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
	}

	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

	if err := backend.Flush(); err != nil {
		return
	}

	boundRole := ""
	resultFormat := int16(0)

	for {
		clientMsg, recvErr := backend.Receive()
		if recvErr != nil {
			return
		}

		switch m := clientMsg.(type) {
		case *pgproto3.Parse:
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			boundRole = ""
			if len(m.Parameters) > 0 {
				boundRole = string(m.Parameters[0])
			}

			resultFormat = 0
			if len(m.ResultFormatCodes) > 0 {
				resultFormat = m.ResultFormatCodes[0]
			}

			backend.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				backend.Send(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{25}})
			}

			backend.Send(&pgproto3.RowDescription{
				Fields: []pgproto3.FieldDescription{{
					Name: []byte("rolsuper"), DataTypeOID: 16, DataTypeSize: 1, TypeModifier: -1, Format: resultFormat,
				}},
			})
		case *pgproto3.Execute:
			val := []byte("f")
			if superusers[boundRole] {
				val = []byte("t")
			}

			if resultFormat == 1 {
				val = []byte{0}
				if superusers[boundRole] {
					val = []byte{1}
				}
			}

			backend.Send(&pgproto3.DataRow{Values: [][]byte{val}})
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

func TestDiffRouter_RefusesRestrictedClones(t *testing.T) {
	port := startFakeRolePGServer(t, map[string]bool{
		"super_user":      true,
		"restricted_user": false,
	})

	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	metaDir := filepath.Join(tmpDir, "meta")
	require.NoError(t, os.MkdirAll(metaDir, 0o750))

	now := models.NewLocalTime(time.Now().UTC())
	wrappers := map[string]*cloning.CloneWrapper{
		"restricted-clone": {
			Clone: &models.Clone{
				ID:        "restricted-clone",
				Branch:    "main",
				CreatedAt: now,
				Status:    models.Status{Code: models.StatusOK},
				DB:        models.Database{Username: "restricted_user", DBName: "postgres"},
			},
			Session: &resources.Session{Pool: compatPoolName, SocketHost: "127.0.0.1", Port: port, User: "postgres"},
		},
		"ok-clone": {
			Clone: &models.Clone{
				ID:        "ok-clone",
				Branch:    "feat",
				CreatedAt: now,
				Status:    models.Status{Code: models.StatusOK},
				DB:        models.Database{Username: "super_user", DBName: "postgres"},
			},
			Session: &resources.Session{Pool: compatPoolName, SocketHost: "127.0.0.1", Port: port, User: "postgres"},
		},
	}

	raw, err := json.Marshal(wrappers)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(metaDir, "sessions.json"), raw, 0o600))

	env := newGitLabCompatEnv(t)
	require.NoError(t, env.server.Cloning.RestoreClonesState())

	router := env.server.newRouter()

	cases := []struct {
		name string
		body string
	}{
		{name: "restricted clone as sourceCloneId", body: `{"sourceCloneId":"restricted-clone","targetCloneId":"ok-clone"}`},
		{name: "restricted clone as targetCloneId", body: `{"sourceCloneId":"ok-clone","targetCloneId":"restricted-clone"}`},
		{name: "restricted clone with checkpointName", body: `{"sourceCloneId":"restricted-clone","checkpointName":"cp1"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(tc.body))
			req.Header.Set(mw.VerificationTokenHeader, compatSharedToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, errorMessage(t, rec), "restricted user")
		})
	}
}
