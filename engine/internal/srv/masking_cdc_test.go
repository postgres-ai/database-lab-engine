/*
2026 © Postgres.ai
*/

package srv

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/internal/logicalcdc"
	"gitlab.com/postgres-ai/database-lab/v3/internal/platform"
	srvCfg "gitlab.com/postgres-ai/database-lab/v3/internal/srv/config"
	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/mw"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

type stubPersonalTokenVerifier struct {
	validToken string
	email      string
}

func (v stubPersonalTokenVerifier) IsAllowedToken(_ context.Context, token string) bool {
	return token == v.validToken
}

func (v stubPersonalTokenVerifier) IsPersonalTokenEnabled() bool { return true }

func (v stubPersonalTokenVerifier) AuthenticatePersonalToken(_ context.Context, token string) (platform.UserIdentity, bool) {
	if token == v.validToken {
		return platform.UserIdentity{Email: v.email}, true
	}

	return platform.UserIdentity{}, false
}

func TestCDCRoutesEnforceAdminOnlyAndSanitizePersonalStatus(t *testing.T) {
	const (
		adminToken    = "cdc-admin-token"
		personalToken = "cdc-personal-token"
	)

	s := &Server{Config: &srvCfg.Config{VerificationToken: adminToken}}
	router := mux.NewRouter()
	authMW := mw.NewAuth(
		func() string { return adminToken },
		stubPersonalTokenVerifier{validToken: personalToken, email: "dev@example.com"},
	)
	s.registerMaskingRoutes(router, authMW)

	adminOnlyRoutes := []struct {
		path string
		body string
	}{
		{"/cdc/start", `{}`},
		{"/cdc/stop", `{}`},
		{"/cdc/approve-column", `{"table":"public.users","column":"ssn"}`},
	}

	authCases := []struct {
		name  string
		token string
	}{
		{"missing token", ""},
		{"wrong token", "bad-token"},
		{"personal token rejected on admin route", personalToken},
	}

	for _, route := range adminOnlyRoutes {
		for _, tc := range authCases {
			t.Run(route.path+"_"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, route.path, bytes.NewBufferString(route.body))
				if tc.token != "" {
					req.Header.Set(mw.VerificationTokenHeader, tc.token)
				}
				rr := httptest.NewRecorder()
				router.ServeHTTP(rr, req)
				assert.Equal(t, http.StatusUnauthorized, rr.Code)
			})
		}
	}

	// Admin token with invalid masking/subsetting config returns 400.
	badSubBody := `{"source_dsn":"postgres://src","target_dsn":"postgres://dst","masking_salt":"s","masking_config":{"version":"1","salt_env":"S","subsetting":{"mode":"time_window","days":7,"root_tables":["public.orders"]}}}`
	req := httptest.NewRequest(http.MethodPost, "/cdc/start", bytes.NewBufferString(badSubBody))
	req.Header.Set(mw.VerificationTokenHeader, adminToken)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "subsetting")

	// Admin POST /cdc/stop succeeds cleanly when idle (with empty or JSON body).
	req = httptest.NewRequest(http.MethodPost, "/cdc/stop", nil)
	req.Header.Set(mw.VerificationTokenHeader, adminToken)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"awaiting_samples"`)

	// Personal token can call GET /cdc/status, and alerts are hidden from non-admin callers.
	s.RecordCDCSlotSample(logicalcdc.SlotLagSnapshot{
		SlotName:   "s1",
		RestartLSN: "",
		SlotLost:   true,
	})

	req = httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
	req.Header.Set(mw.VerificationTokenHeader, personalToken)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.NotContains(t, rr.Body.String(), `"alerts"`)

	req = httptest.NewRequest(http.MethodGet, "/cdc/status", nil)
	req.Header.Set(mw.VerificationTokenHeader, adminToken)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"alerts"`)
}

func TestApproveCDCColumnAsksToRetryWhileCDCIsStarting(t *testing.T) {
	const approveSSN = `{"table":"public.users","column":"ssn_unmapped"}`

	s, router, token := newCDCStateTestServer(t)
	approve := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/cdc/approve-column", strings.NewReader(body))
		req.Header.Set(mw.VerificationTokenHeader, token)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)

		return rr.Code
	}

	// the source refuses connections, so the start keeps retrying and never loads the masking state.
	cfg, err := cdcConsumerConfig(cdcStartRequest{
		SourceDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable", TargetDSN: "postgres://app@127.0.0.1:1/app?sslmode=disable",
		MaskingSalt: "salt", MaskingConfig: &models.MaskingConfig{Version: "1", SaltEnv: "UNUSED"},
	})
	require.NoError(t, err)
	_, err = s.CDCRunner().Start(cfg)
	require.NoError(t, err)

	cases := []struct {
		name, body string
		want       int
	}{
		{name: "the start has not loaded the masking state", body: approveSSN, want: http.StatusServiceUnavailable},
		{name: "no column", body: `{"table":"public.users"}`, want: http.StatusBadRequest},
		{name: "no table", body: `{"column":"ssn_unmapped"}`, want: http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, approve(tc.body))
		})
	}

	_, err = s.CDCRunner().Stop(context.Background(), logicalcdc.TeardownOptions{})
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, approve(approveSSN), "a stopped start never loads the masking state")
}

func TestOpenAPIRequestSchemasMatchGoStructs(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi-v5.yaml")
	require.NoError(t, err)

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))

	checkStructMatchesSchema := func(schemaName string, v any, exact bool) {
		schema, ok := doc.Components.Schemas[schemaName]
		require.True(t, ok, "schema %s missing from openapi-v5.yaml", schemaName)

		rt := reflect.TypeOf(v)
		fields := make([]string, 0, rt.NumField())
		for i := 0; i < rt.NumField(); i++ {
			tag := rt.Field(i).Tag.Get("json")
			if tag == "" || tag == "-" {
				continue
			}
			key := strings.Split(tag, ",")[0]
			fields = append(fields, key)
			assert.Contains(t, schema.Properties, key, "schema %s missing field %q from Go struct %s", schemaName, key, rt.Name())
		}

		if exact {
			for key := range schema.Properties {
				assert.Contains(t, fields, key, "schema %s has field %q absent from Go struct %s", schemaName, key, rt.Name())
			}
		}
	}

	checkStructMatchesSchema("CdcStatus", models.CDCStatus{}, false)
	checkStructMatchesSchema("CdcStartRequest", cdcStartRequest{}, true)
	checkStructMatchesSchema("CdcStopRequest", cdcStopRequest{}, true)
	checkStructMatchesSchema("CdcApproveColumnRequest", cdcApproveColumnRequest{}, true)
	checkStructMatchesSchema("PullSyncRequest", models.PullRequest{}, true)
	checkStructMatchesSchema("PullPushRequest", models.PushRequest{}, true)
	checkStructMatchesSchema("PushPlanRequest", models.PushPlanRequest{}, true)
	checkStructMatchesSchema("AbortReceiveRequest", abortPullReceiveRequest{}, true)
}
