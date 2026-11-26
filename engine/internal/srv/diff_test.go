/*
2026 © Postgres.ai
*/

package srv

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/internal/diff"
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
		{name: "null body", body: "null", want: "sourceCloneId and targetCloneId are required"},
		{name: "missing target", body: `{"sourceCloneId":"a"}`, want: "sourceCloneId and targetCloneId are required"},
		{name: "same clone", body: `{"sourceCloneId":"a","targetCloneId":"a"}`, want: "must differ"},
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
