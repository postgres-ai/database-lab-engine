/*
2026 © Postgres.ai
*/

package v5

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"gitlab.com/postgres-ai/database-lab/v3/internal/srv/api"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	testToken   = "secret-token"
	testVersion = "v5.0.0-test"
	specFile    = "../../../api/openapi-v5.yaml"
)

type reply struct {
	status int
	header http.Header
	raw    string
	env    Envelope
}

type cloneRequest struct {
	ID        string `json:"id"`
	Protected bool   `json:"protected"`
}

// unsizedBody hides the length of a body, so the request goes out without a Content-Length.
type unsizedBody struct{ io.Reader }

func authorized(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(authHeader) != testToken {
			api.SendUnauthorizedError(w, r)
			return
		}

		h(w, r)
	}
}

func writeJSON(status int, v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _ = api.WriteJSON(w, status, v) }
}

// newTestRoot builds a router the way the engine does: root routes written without any knowledge
// of the envelope, then the API mount, then a catch-all static file route.
func newTestRoot(t *testing.T, cfg Config, extra ...func(root *mux.Router)) (*mux.Router, *API) {
	t.Helper()

	root := mux.NewRouter().StrictSlash(true)

	root.HandleFunc("/status", authorized(writeJSON(http.StatusOK, map[string]string{"status": "OK"}))).Methods(http.MethodGet)
	root.HandleFunc("/healthz", writeJSON(http.StatusOK, map[string]string{"version": testVersion})).Methods(http.MethodGet)
	root.HandleFunc("/clone", authorized(func(w http.ResponseWriter, r *http.Request) {
		var req cloneRequest
		if err := api.ReadJSON(r, &req); err != nil {
			api.SendDecodeError(w, r, err)
			return
		}

		_ = api.WriteJSON(w, http.StatusCreated, map[string]string{"id": req.ID, "requestId": RequestIDFrom(r.Context())})
	})).Methods(http.MethodPost)
	root.HandleFunc("/clone/{id}", authorized(func(w http.ResponseWriter, r *http.Request) {
		if mux.Vars(r)["id"] == "missing" {
			api.SendNotFoundError(w, r)
			return
		}

		_ = api.WriteJSON(w, http.StatusOK, map[string]string{"id": mux.Vars(r)["id"]})
	})).Methods(http.MethodGet)
	root.HandleFunc("/snapshot/{id:.*}", func(w http.ResponseWriter, r *http.Request) {
		_ = api.WriteJSON(w, http.StatusOK, map[string]string{"id": mux.Vars(r)["id"]})
	}).Methods(http.MethodGet)
	root.HandleFunc("/admin/config.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_ = api.WriteDataTyped(w, http.StatusOK, api.YamlContentType, []byte("server:\n  port: 2345\n"))
	}).Methods(http.MethodGet)
	root.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "metrics collector not initialized", http.StatusServiceUnavailable)
	}).Methods(http.MethodGet)
	root.HandleFunc("/fails", func(w http.ResponseWriter, r *http.Request) {
		api.SendError(w, r, errors.New("pool tank/dblab is busy"))
	}).Methods(http.MethodGet)
	root.HandleFunc("/panics", func(http.ResponseWriter, *http.Request) { panic("pgpass=hunter2") }).Methods(http.MethodGet)
	root.HandleFunc("/panics-late", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", api.JSONContentType)
		_, _ = w.Write([]byte(`{"partial":`))

		panic("pgpass=hunter2")
	}).Methods(http.MethodGet)
	root.HandleFunc("/aborts", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }).Methods(http.MethodGet)
	root.HandleFunc("/no-content", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }).Methods(http.MethodDelete)
	root.HandleFunc("/empty", func(w http.ResponseWriter, _ *http.Request) {
		_ = api.WriteData(w, http.StatusOK, nil)
	}).Methods(http.MethodGet)
	root.HandleFunc("/silent", func(http.ResponseWriter, *http.Request) {}).Methods(http.MethodDelete)
	root.HandleFunc("/undeclared", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("plain words")) }).Methods(http.MethodGet)
	root.HandleFunc("/artifact", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "pg_stat_statements.json", time.Unix(0, 0), strings.NewReader(`[{"calls":7}]`))
	}).Methods(http.MethodGet)
	root.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		ctl := http.NewResponseController(w)
		_ = ctl.Flush()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: one\n\n"))
		_ = ctl.Flush()
		_ = ctl.SetWriteDeadline(time.Now().Add(time.Minute))

		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("data: two\n\n"))
	}).Methods(http.MethodGet)
	root.HandleFunc("/writes-twice", func(w http.ResponseWriter, r *http.Request) {
		api.SendNotFoundError(w, r)
		Write(w, r, http.StatusOK, "second")
		_, _ = w.Write([]byte("third"))
	}).Methods(http.MethodGet)
	root.HandleFunc("/broken-json", func(w http.ResponseWriter, _ *http.Request) {
		_ = api.WriteData(w, http.StatusOK, []byte(`{"broken":`))
	}).Methods(http.MethodGet)

	for _, register := range extra {
		register(root)
	}

	if cfg.Authorize == nil {
		cfg.Authorize = authorized
	}

	if cfg.Engine == nil {
		cfg.Engine = func() EngineInfo { return EngineInfo{Version: testVersion, Edition: "community"} }
	}

	a := Mount(root, cfg)

	root.PathPrefix("/").HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>swagger</html>"))
	}).Methods(http.MethodGet)

	return root, a
}

func call(t *testing.T, h http.Handler, method, target string, body io.Reader, headers ...string) reply {
	t.Helper()

	req := httptest.NewRequest(method, target, body)
	req.Header.Set(authHeader, testToken)

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := reply{status: rec.Code, header: rec.Header(), raw: rec.Body.String()}

	if isJSON(rec.Header().Get("Content-Type")) && rec.Code != http.StatusPartialContent {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res.env), "response is not an envelope: %s", res.raw)
	}

	return res
}

func dataOf[T any](t *testing.T, res reply) T {
	t.Helper()

	var out T

	raw, err := json.Marshal(res.env.Data)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))

	return out
}

func requireError(t *testing.T, res reply, status int, code Code, exit ExitCode) {
	t.Helper()

	require.Equal(t, status, res.status, res.raw)
	require.NotNil(t, res.env.Error, res.raw)
	assert.False(t, res.env.OK)
	assert.Nil(t, res.env.Data)
	assert.Equal(t, code, res.env.Error.Code)
	assert.Equal(t, exit, res.env.ExitCode)
	assert.NotEmpty(t, res.env.RequestID)
	assert.Equal(t, res.env.RequestID, res.header.Get(RequestIDHeader))
	assert.Equal(t, APIVersion, res.env.Meta.APIVersion)
}

func TestEnvelope_Success(t *testing.T) {
	_, a := newTestRoot(t, Config{})
	a.Handle(http.MethodGet, "/ping", func(*http.Request) (any, error) { return map[string]string{"pong": "yes"}, nil })
	a.Handle(http.MethodPost, "/things", func(*http.Request) (any, error) { return Created(map[string]int{"id": 7}), nil })
	a.Handle(http.MethodPost, "/jobs", func(*http.Request) (any, error) { return Accepted(nil), nil })

	testCases := []struct {
		name   string
		method string
		path   string
		status int
		data   string
	}{
		{name: "200 with data", method: http.MethodGet, path: "/api/v5/ping", status: http.StatusOK, data: `{"pong":"yes"}`},
		{name: "201 for a created object", method: http.MethodPost, path: "/api/v5/things", status: http.StatusCreated, data: `{"id":7}`},
		{name: "202 without data", method: http.MethodPost, path: "/api/v5/jobs", status: http.StatusAccepted, data: `null`},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, a, tc.method, tc.path, nil)

			require.Equal(t, tc.status, res.status, res.raw)
			assert.True(t, res.env.OK)
			assert.Equal(t, ExitOK, res.env.ExitCode)
			assert.Nil(t, res.env.Error)
			assert.Equal(t, Meta{APIVersion: APIVersion, EngineVersion: testVersion, DurationMs: res.env.Meta.DurationMs}, res.env.Meta)
			assert.GreaterOrEqual(t, res.env.Meta.DurationMs, int64(0))
			assert.Equal(t, "application/json; charset=utf-8", res.header.Get("Content-Type"))

			data, err := json.Marshal(res.env.Data)
			require.NoError(t, err)
			assert.JSONEq(t, tc.data, string(data))
		})
	}
}

func TestEnvelope_FieldNames(t *testing.T) {
	_, a := newTestRoot(t, Config{})
	a.Handle(http.MethodGet, "/blocked", func(*http.Request) (any, error) {
		return nil, ActionRequired("approve billing", "https://console.postgres.ai/org/billing").WithDetail("plan", "se")
	})

	var body map[string]json.RawMessage

	require.NoError(t, json.Unmarshal([]byte(call(t, a, http.MethodGet, "/api/v5/blocked", nil).raw), &body))
	assert.ElementsMatch(t, []string{"ok", "requestId", "exitCode", "error", "meta"}, keysOf(body))

	var apiErr map[string]json.RawMessage

	require.NoError(t, json.Unmarshal(body["error"], &apiErr))
	assert.ElementsMatch(t, []string{"code", "message", "actionRequiredUrl", "details"}, keysOf(apiErr))
}

func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}

func TestExitCodes_EveryErrorCode(t *testing.T) {
	testCases := []struct {
		code   Code
		status int
		exit   ExitCode
	}{
		{code: CodeBadRequest, status: http.StatusBadRequest, exit: ExitValidation},
		{code: CodeNotFound, status: http.StatusNotFound, exit: ExitValidation},
		{code: CodeMethodNotAllowed, status: http.StatusMethodNotAllowed, exit: ExitValidation},
		{code: CodeConflict, status: http.StatusConflict, exit: ExitValidation},
		{code: CodePayloadTooLarge, status: http.StatusRequestEntityTooLarge, exit: ExitValidation},
		{code: CodeUnsupportedMediaType, status: http.StatusUnsupportedMediaType, exit: ExitValidation},
		{code: CodeIncompatible, status: http.StatusUnprocessableEntity, exit: ExitValidation},
		{code: CodeUnauthorized, status: http.StatusUnauthorized, exit: ExitActionRequired},
		{code: CodeActionRequired, status: http.StatusForbidden, exit: ExitActionRequired},
		{code: CodePolicyDenied, status: http.StatusForbidden, exit: ExitPolicy},
		{code: CodeCheckFailed, status: http.StatusUnprocessableEntity, exit: ExitPolicy},
		{code: CodeUnavailable, status: http.StatusServiceUnavailable, exit: ExitFailure},
		{code: CodeInternal, status: http.StatusInternalServerError, exit: ExitFailure},
		{code: Code("NOT_A_CODE"), status: http.StatusInternalServerError, exit: ExitFailure},
	}

	require.Len(t, outcomes, len(testCases)-1, "every error code needs a case here")

	for _, tc := range testCases {
		t.Run(string(tc.code), func(t *testing.T) {
			_, a := newTestRoot(t, Config{})
			a.Handle(http.MethodGet, "/fail", func(*http.Request) (any, error) { return nil, NewError(tc.code, "refused") })

			res := call(t, a, http.MethodGet, "/api/v5/fail", nil)

			requireError(t, res, tc.status, tc.code, tc.exit)
			assert.Equal(t, "refused", res.env.Error.Message)
		})
	}
}

func TestExitCodes_Values(t *testing.T) {
	assert.Equal(t, []ExitCode{0, 1, 2, 3, 4}, []ExitCode{ExitOK, ExitFailure, ExitValidation, ExitActionRequired, ExitPolicy})
}

func TestWriteError_Classification(t *testing.T) {
	secret := errors.New("dial tcp 10.0.0.5:5432: password authentication failed for user admin")

	testCases := []struct {
		name    string
		err     error
		status  int
		code    Code
		exit    ExitCode
		message string
	}{
		{name: "wrapped api error keeps its code", err: fmt.Errorf("checkpoint: %w", NewError(CodeConflict, "clone is resetting")),
			status: http.StatusConflict, code: CodeConflict, exit: ExitValidation, message: "clone is resetting"},
		{name: "engine bad request", err: models.New(models.ErrCodeBadRequest, "clone id is invalid"),
			status: http.StatusBadRequest, code: CodeBadRequest, exit: ExitValidation, message: "clone id is invalid"},
		{name: "engine not found", err: fmt.Errorf("lookup: %w", models.New(models.ErrCodeNotFound, "no such clone")),
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation, message: "no such clone"},
		{name: "engine unauthorized", err: models.New(models.ErrCodeUnauthorized, "check your token"),
			status: http.StatusUnauthorized, code: CodeUnauthorized, exit: ExitActionRequired, message: "check your token"},
		{name: "engine payload too large", err: models.New(models.ErrCodePayloadTooLarge, "too large"),
			status: http.StatusRequestEntityTooLarge, code: CodePayloadTooLarge, exit: ExitValidation, message: "too large"},
		{name: "engine internal", err: models.New(models.ErrCodeInternal, "pool is busy"),
			status: http.StatusInternalServerError, code: CodeInternal, exit: ExitFailure, message: "pool is busy"},
		{name: "body over the limit", err: &http.MaxBytesError{Limit: 10},
			status: http.StatusRequestEntityTooLarge, code: CodePayloadTooLarge, exit: ExitValidation, message: "request body is larger than 10 bytes"},
		{name: "unclassified error hides its text", err: secret,
			status: http.StatusInternalServerError, code: CodeInternal, exit: ExitFailure, message: internalMessage},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, a := newTestRoot(t, Config{})
			a.Handle(http.MethodGet, "/fail", func(*http.Request) (any, error) { return nil, tc.err })

			res := call(t, a, http.MethodGet, "/api/v5/fail", nil)

			requireError(t, res, tc.status, tc.code, tc.exit)
			assert.Equal(t, tc.message, res.env.Error.Message)
			assert.NotContains(t, res.raw, "password authentication")
		})
	}
}

func TestActionRequired_CarriesURLAndDetails(t *testing.T) {
	_, a := newTestRoot(t, Config{})
	a.Handle(http.MethodPost, "/deploy", func(*http.Request) (any, error) {
		return nil, ActionRequired("approve billing in the console", "https://console.postgres.ai/org/billing").WithDetail("plan", "se")
	})

	res := call(t, a, http.MethodPost, "/api/v5/deploy", nil)

	requireError(t, res, http.StatusForbidden, CodeActionRequired, ExitActionRequired)
	assert.Equal(t, "https://console.postgres.ai/org/billing", res.env.Error.ActionRequiredURL)
	assert.Equal(t, map[string]any{"plan": "se"}, res.env.Error.Details)
}

func TestCheckFailed_CarriesEvidenceAsData(t *testing.T) {
	type verdict struct {
		Verdict string `json:"verdict"`
		LockMs  int    `json:"maxAccessExclusiveLockMs"`
	}

	_, a := newTestRoot(t, Config{})
	a.Handle(http.MethodPost, "/verify", func(*http.Request) (any, error) {
		return nil, CheckFailed("migration holds AccessExclusiveLock for 42 s", verdict{Verdict: "fail", LockMs: 42000})
	})
	a.Handle(http.MethodPost, "/preflight", func(*http.Request) (any, error) {
		return nil, NewError(CodeIncompatible, "extension pg_repack has no build for PostgreSQL 19").WithEvidence(verdict{Verdict: "fail"})
	})

	failed := call(t, a, http.MethodPost, "/api/v5/verify", nil)
	require.Equal(t, http.StatusUnprocessableEntity, failed.status, failed.raw)
	assert.False(t, failed.env.OK)
	assert.Equal(t, ExitPolicy, failed.env.ExitCode)
	assert.Equal(t, CodeCheckFailed, failed.env.Error.Code)
	assert.Equal(t, verdict{Verdict: "fail", LockMs: 42000}, dataOf[verdict](t, failed))

	incompatible := call(t, a, http.MethodPost, "/api/v5/preflight", nil)
	require.Equal(t, http.StatusUnprocessableEntity, incompatible.status, incompatible.raw)
	assert.Equal(t, ExitValidation, incompatible.env.ExitCode)
	assert.Equal(t, verdict{Verdict: "fail"}, dataOf[verdict](t, incompatible))
}

func TestRequestID(t *testing.T) {
	generated := regexp.MustCompile(`^[0-9a-f]{32}$`)

	testCases := []struct {
		name     string
		supplied string
		kept     bool
	}{
		{name: "generated when absent", supplied: "", kept: false},
		{name: "client id is kept", supplied: "agent-run_42.step-7", kept: true},
		{name: "longest allowed id is kept", supplied: strings.Repeat("a", maxRequestIDLength), kept: true},
		{name: "too long id is replaced", supplied: strings.Repeat("a", maxRequestIDLength+1), kept: false},
		{name: "id with a space is replaced", supplied: "abc def", kept: false},
		{name: "id with a log injection is replaced", supplied: "abc\tlevel=error", kept: false},
		{name: "id with markup is replaced", supplied: "<script>", kept: false},
		{name: "non-ascii id is replaced", supplied: "идентификатор", kept: false},
	}

	_, a := newTestRoot(t, Config{})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, a, http.MethodGet, "/api/v5/capabilities", nil, RequestIDHeader, tc.supplied)

			require.Equal(t, http.StatusOK, res.status, res.raw)
			assert.Equal(t, res.env.RequestID, res.header.Get(RequestIDHeader))

			if tc.kept {
				assert.Equal(t, tc.supplied, res.env.RequestID)
				return
			}

			assert.Regexp(t, generated, res.env.RequestID)
			assert.NotEqual(t, tc.supplied, res.env.RequestID)
		})
	}
}

func TestRequestID_UniquePerRequestAndVisibleToHandlers(t *testing.T) {
	root, a := newTestRoot(t, Config{})

	first := call(t, a, http.MethodGet, "/api/v5/capabilities", nil)
	second := call(t, a, http.MethodGet, "/api/v5/capabilities", nil)
	assert.NotEqual(t, first.env.RequestID, second.env.RequestID)

	res := call(t, root, http.MethodPost, "/api/v5/clone", strings.NewReader(`{"id":"c1"}`), RequestIDHeader, "trace-1")
	require.Equal(t, http.StatusCreated, res.status, res.raw)
	assert.Equal(t, "trace-1", dataOf[map[string]string](t, res)["requestId"], "a bridged handler reads the id from its context")

	assert.Empty(t, RequestIDFrom(httptest.NewRequest(http.MethodGet, "/", nil).Context()))
}

func TestSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
	}

	root, _ := newTestRoot(t, Config{})

	testCases := []struct {
		name   string
		method string
		path   string
		status int
	}{
		{name: "success", method: http.MethodGet, path: "/api/v5/capabilities", status: http.StatusOK},
		{name: "bridged route", method: http.MethodGet, path: "/api/v5/status", status: http.StatusOK},
		{name: "unknown path", method: http.MethodGet, path: "/api/v5/nope", status: http.StatusNotFound},
		{name: "panic", method: http.MethodGet, path: "/api/v5/panics", status: http.StatusInternalServerError},
		{name: "streamed file", method: http.MethodGet, path: "/api/v5/admin/config.yaml", status: http.StatusOK},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, root, tc.method, tc.path, nil)

			require.Equal(t, tc.status, res.status, res.raw)

			for name, value := range want {
				assert.Equal(t, value, res.header.Get(name), name)
			}
		})
	}
}

func TestPanicRecovery(t *testing.T) {
	root, a := newTestRoot(t, Config{})
	a.Handle(http.MethodGet, "/native-panic", func(*http.Request) (any, error) { panic(errors.New("pgpass=hunter2")) })

	for _, path := range []string{"/api/v5/native-panic", "/api/v5/panics", "/api/v5/panics-late"} {
		t.Run(path, func(t *testing.T) {
			res := call(t, root, http.MethodGet, path, nil)

			requireError(t, res, http.StatusInternalServerError, CodeInternal, ExitFailure)
			assert.Equal(t, internalMessage, res.env.Error.Message)

			for _, leak := range []string{"hunter2", "goroutine", "runtime/", ".go:", "partial"} {
				assert.NotContains(t, res.raw, leak)
			}
		})
	}

	t.Run("abort is not swallowed", func(t *testing.T) {
		assert.PanicsWithValue(t, http.ErrAbortHandler, func() { call(t, root, http.MethodGet, "/api/v5/aborts", nil) })
	})

	t.Run("server keeps serving after a panic", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, call(t, root, http.MethodGet, "/api/v5/status", nil).status)
	})
}

func TestBodyLimit(t *testing.T) {
	const limit = 64

	handlerRan := false
	root, a := newTestRoot(t, Config{MaxBodyBytes: limit})
	a.Handle(http.MethodPost, "/echo", func(r *http.Request) (any, error) {
		handlerRan = true

		var req cloneRequest
		if err := Decode(r, &req); err != nil {
			return nil, err
		}

		return req, nil
	})

	big := `{"id":"` + strings.Repeat("x", limit) + `"}`
	atLimit := `{"id":"` + strings.Repeat("x", limit-len(`{"id":""}`)) + `"}`

	t.Run("body at the limit passes", func(t *testing.T) {
		require.Len(t, atLimit, limit)

		res := call(t, root, http.MethodPost, "/api/v5/echo", strings.NewReader(atLimit))
		require.Equal(t, http.StatusOK, res.status, res.raw)
	})

	t.Run("declared size over the limit is refused before the handler", func(t *testing.T) {
		handlerRan = false
		res := call(t, root, http.MethodPost, "/api/v5/echo", strings.NewReader(big))

		requireError(t, res, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, ExitValidation)
		assert.False(t, handlerRan)
	})

	t.Run("undeclared size over the limit fails while decoding", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/echo", unsizedBody{strings.NewReader(big)})

		requireError(t, res, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, ExitValidation)
		assert.Equal(t, "request body is larger than 64 bytes", res.env.Error.Message)
	})

	t.Run("oversized body after a valid value", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/echo", unsizedBody{strings.NewReader(`{"id":"a"}` + strings.Repeat(" ", limit))})

		requireError(t, res, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, ExitValidation)
	})

	t.Run("bridged route is bounded too", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/clone", unsizedBody{strings.NewReader(big)})

		requireError(t, res, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, ExitValidation)
	})

	t.Run("default limit applies when unset", func(t *testing.T) {
		_, def := newTestRoot(t, Config{})
		assert.Equal(t, DefaultMaxBodyBytes, def.cfg.MaxBodyBytes)
	})
}

func TestBodyGuard_ContentType(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	testCases := []struct {
		name        string
		contentType string
		status      int
	}{
		{name: "json", contentType: "application/json", status: http.StatusCreated},
		{name: "json with charset", contentType: "application/json; charset=utf-8", status: http.StatusCreated},
		{name: "json suffix", contentType: "application/merge-patch+json", status: http.StatusCreated},
		{name: "form is refused", contentType: "application/x-www-form-urlencoded", status: http.StatusUnsupportedMediaType},
		{name: "text is refused", contentType: "text/plain", status: http.StatusUnsupportedMediaType},
		{name: "missing type is refused", contentType: "", status: http.StatusUnsupportedMediaType},
		{name: "malformed type is refused", contentType: "application/json; charset", status: http.StatusUnsupportedMediaType},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, root, http.MethodPost, "/api/v5/clone", strings.NewReader(`{"id":"c1"}`), "Content-Type", tc.contentType)

			require.Equal(t, tc.status, res.status, res.raw)

			if tc.status == http.StatusUnsupportedMediaType {
				requireError(t, res, tc.status, CodeUnsupportedMediaType, ExitValidation)
			}
		})
	}

	t.Run("request without a body needs no content type", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, call(t, root, http.MethodGet, "/api/v5/status", nil).status)
	})
}

func TestBodyGuard_PullReceiveBinaryStreamExempt(t *testing.T) {
	const limit = 64

	var receivedBody string

	root, _ := newTestRoot(t, Config{MaxBodyBytes: limit}, func(r *mux.Router) {
		r.HandleFunc("/pull/receive", authorized(func(w http.ResponseWriter, req *http.Request) {
			data, err := io.ReadAll(req.Body)
			if err != nil {
				api.SendError(w, req, err)
				return
			}

			receivedBody = string(data)
			_ = api.WriteJSON(w, http.StatusOK, map[string]any{"bytes_received": len(data)})
		})).Methods(http.MethodPost)
	})

	largeBinary := strings.Repeat("ZFS-STREAM-BLOCK-", 16)
	require.Greater(t, len(largeBinary), limit)

	t.Run("POST /api/v5/pull/receive with application/octet-stream bypasses 415 and body cap", func(t *testing.T) {
		receivedBody = ""
		res := call(t, root, http.MethodPost, "/api/v5/pull/receive?branch=main",
			strings.NewReader(largeBinary), "Content-Type", "application/octet-stream")

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.True(t, res.env.OK)
		assert.Equal(t, largeBinary, receivedBody)
	})

	t.Run("POST /api/v5/pull/receive with empty Content-Type passes streaming body", func(t *testing.T) {
		receivedBody = ""
		res := call(t, root, http.MethodPost, "/api/v5/pull/receive?branch=main",
			strings.NewReader(largeBinary), "Content-Type", "")

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.Equal(t, largeBinary, receivedBody)
	})

	t.Run("POST /api/v5/pull/receive still rejects form posts with 415", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/pull/receive?branch=main",
			strings.NewReader("a=1"), "Content-Type", "application/x-www-form-urlencoded")

		requireError(t, res, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, ExitValidation)
	})

	t.Run("other /api/v5 routes still reject application/octet-stream with 415", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/clone",
			strings.NewReader(`{"id":"c1"}`), "Content-Type", "application/octet-stream")

		requireError(t, res, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, ExitValidation)
	})
}

func TestDecode_Strict(t *testing.T) {
	_, a := newTestRoot(t, Config{})
	a.Handle(http.MethodPost, "/echo", func(r *http.Request) (any, error) {
		var req cloneRequest
		if err := Decode(r, &req); err != nil {
			return nil, err
		}

		return req, nil
	})

	testCases := []struct {
		name    string
		body    string
		message string
		field   string
	}{
		{name: "unknown field", body: `{"id":"a","protectd":true}`, message: `unknown field "protectd"`, field: "protectd"},
		{name: "wrong type", body: `{"id":42}`, message: `field "id" must be of type string`, field: "id"},
		{name: "two values", body: `{"id":"a"}{"id":"b"}`, message: "request body must hold exactly one JSON value"},
		{name: "trailing garbage", body: `{"id":"a"} hunter2`, message: "request body must hold exactly one JSON value"},
		{name: "syntax error", body: `{"id": hunter2}`, message: "request body is not valid JSON at offset 8"},
		{name: "truncated", body: `{"id":"hunter2`, message: "request body is truncated JSON"},
		{name: "blank body", body: ` `, message: "request body is empty; send a JSON object"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, a, http.MethodPost, "/api/v5/echo", strings.NewReader(tc.body))

			requireError(t, res, http.StatusBadRequest, CodeBadRequest, ExitValidation)
			assert.Equal(t, tc.message, res.env.Error.Message)
			assert.NotContains(t, res.raw, "hunter2", "a decode error never echoes the body")

			if tc.field != "" {
				assert.Equal(t, tc.field, res.env.Error.Details["field"])
			}
		})
	}

	t.Run("valid body", func(t *testing.T) {
		res := call(t, a, http.MethodPost, "/api/v5/echo", strings.NewReader(`{"id":"a","protected":true}`))

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.Equal(t, cloneRequest{ID: "a", Protected: true}, dataOf[cloneRequest](t, res))
	})
}

func TestBridge_RootRoutesInEnvelope(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	t.Run("json model becomes data", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/status", nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.True(t, res.env.OK)
		assert.Equal(t, map[string]string{"status": "OK"}, dataOf[map[string]string](t, res))
		assert.NotContains(t, res.raw, "\n", "the envelope is compact")
	})

	t.Run("status and path variable are kept", func(t *testing.T) {
		created := call(t, root, http.MethodPost, "/api/v5/clone", strings.NewReader(`{"id":"c1"}`))
		require.Equal(t, http.StatusCreated, created.status, created.raw)
		assert.Equal(t, "c1", dataOf[map[string]string](t, created)["id"])

		got := call(t, root, http.MethodGet, "/api/v5/clone/c1", nil)
		assert.Equal(t, map[string]string{"id": "c1"}, dataOf[map[string]string](t, got))
	})

	t.Run("encoded slash in a greedy path variable", func(t *testing.T) {
		for _, path := range []string{"/api/v5/snapshot/pool%2Fmain%40s1", "/api/v5/snapshot/pool/main@s1"} {
			res := call(t, root, http.MethodGet, path, nil)

			require.Equal(t, http.StatusOK, res.status, res.raw)
			assert.Equal(t, "pool/main@s1", dataOf[map[string]string](t, res)["id"])
		}
	})

	t.Run("empty json body is a success without data", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/empty", nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.True(t, res.env.OK)
		assert.Nil(t, res.env.Data)
	})

	t.Run("handler that writes nothing is a success without data", func(t *testing.T) {
		res := call(t, root, http.MethodDelete, "/api/v5/silent", nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.True(t, res.env.OK)
		assert.Nil(t, res.env.Data)
		assert.NotEmpty(t, res.env.RequestID)
	})

	t.Run("served json file becomes data", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/artifact", nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.Equal(t, []map[string]int{{"calls": 7}}, dataOf[[]map[string]int](t, res))
		assert.Empty(t, res.header.Get("Accept-Ranges"))
		assert.Empty(t, res.header.Get("Content-Length"))
	})

	t.Run("only the first response of a handler counts", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/writes-twice", nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.Equal(t, "second", res.env.Data)
		assert.NotContains(t, res.raw, "third")
	})

	t.Run("invalid json from a handler is an internal error", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/broken-json", nil)

		requireError(t, res, http.StatusInternalServerError, CodeInternal, ExitFailure)
		assert.NotContains(t, res.raw, "broken")
	})
}

func TestBridge_ErrorsInEnvelope(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	testCases := []struct {
		name    string
		method  string
		path    string
		token   string
		status  int
		code    Code
		exit    ExitCode
		message string
	}{
		{name: "engine not found", method: http.MethodGet, path: "/api/v5/clone/missing", token: testToken,
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation, message: "Requested object does not exist. Specify your request."},
		{name: "wrong token asks for a human", method: http.MethodGet, path: "/api/v5/status", token: "wrong",
			status: http.StatusUnauthorized, code: CodeUnauthorized, exit: ExitActionRequired, message: "Check your verification token."},
		{name: "engine internal error keeps its message", method: http.MethodGet, path: "/api/v5/fails", token: testToken,
			status: http.StatusInternalServerError, code: CodeInternal, exit: ExitFailure, message: "pool tank/dblab is busy"},
		{name: "plain text error becomes the message", method: http.MethodGet, path: "/api/v5/metrics", token: testToken,
			status: http.StatusServiceUnavailable, code: CodeUnavailable, exit: ExitFailure, message: "metrics collector not initialized"},
		{name: "unknown path", method: http.MethodGet, path: "/api/v5/nope", token: testToken,
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation,
			message: "no endpoint at GET /api/v5/nope; list the endpoints with GET /api/v5/capabilities"},
		{name: "unknown path with another method", method: http.MethodDelete, path: "/api/v5/nope", token: testToken,
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation,
			message: "no endpoint at DELETE /api/v5/nope; list the endpoints with GET /api/v5/capabilities"},
		{name: "route registered after the mount is not bridged", method: http.MethodGet, path: "/api/v5/index.html", token: testToken,
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation,
			message: "no endpoint at GET /api/v5/index.html; list the endpoints with GET /api/v5/capabilities"},
		{name: "prefix is not bridged onto itself", method: http.MethodGet, path: "/api/v5/api/v5/status", token: testToken,
			status: http.StatusNotFound, code: CodeNotFound, exit: ExitValidation,
			message: "no endpoint at GET /api/v5/api/v5/status; list the endpoints with GET /api/v5/capabilities"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, root, tc.method, tc.path, nil, authHeader, tc.token)

			requireError(t, res, tc.status, tc.code, tc.exit)
			assert.Equal(t, tc.message, res.env.Error.Message)
		})
	}

	t.Run("wrong method lists the allowed ones", func(t *testing.T) {
		res := call(t, root, http.MethodDelete, "/api/v5/clone", nil)

		requireError(t, res, http.StatusMethodNotAllowed, CodeMethodNotAllowed, ExitValidation)
		assert.Equal(t, "POST", res.header.Get("Allow"))
		assert.Equal(t, []any{"POST"}, res.env.Error.Details["allowed"])
	})

	t.Run("wrong method on an endpoint of this package", func(t *testing.T) {
		res := call(t, root, http.MethodPost, "/api/v5/capabilities", nil)

		requireError(t, res, http.StatusMethodNotAllowed, CodeMethodNotAllowed, ExitValidation)
		assert.Equal(t, "GET", res.header.Get("Allow"))
	})

	t.Run("connection upgrade is refused", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/status", nil, "Upgrade", "websocket")

		requireError(t, res, http.StatusBadRequest, CodeBadRequest, ExitValidation)
	})
}

func TestTranslateError(t *testing.T) {
	testCases := []struct {
		name    string
		status  int
		body    string
		code    Code
		message string
		details map[string]any
	}{
		{name: "engine error body", status: http.StatusBadRequest, body: `{"code":"BAD_REQUEST","message":"bad id"}`,
			code: CodeBadRequest, message: "bad id"},
		{name: "source code differs from the status", status: http.StatusConflict, body: `{"code":"BAD_REQUEST","message":"busy"}`,
			code: CodeConflict, message: "busy", details: map[string]any{"sourceCode": "BAD_REQUEST"}},
		{name: "locked is a conflict", status: http.StatusLocked, body: `{"code":"RECEIVE_IN_PROGRESS","message":"busy"}`,
			code: CodeConflict, message: "busy", details: map[string]any{"sourceCode": "RECEIVE_IN_PROGRESS"}},
		{name: "empty body uses the status text", status: http.StatusForbidden, body: ``, code: CodePolicyDenied, message: "Forbidden"},
		{name: "html body is dropped", status: http.StatusBadGateway, body: `<html>nginx</html>`, code: CodeInternal, message: "Bad Gateway"},
		{name: "long text body is dropped", status: http.StatusInternalServerError, body: strings.Repeat("a", maxLegacyMessageBytes+1),
			code: CodeInternal, message: "Internal Server Error"},
		{name: "text body is flattened", status: http.StatusServiceUnavailable, body: "not\n ready", code: CodeUnavailable, message: "not ready"},
		{name: "json without a message", status: http.StatusNotFound, body: `{}`, code: CodeNotFound, message: "Not Found"},
		{name: "unmapped client status", status: http.StatusTeapot, body: ``, code: CodeBadRequest, message: "I'm a teapot"},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, body: ``, code: CodeMethodNotAllowed, message: "Method Not Allowed"},
		{name: "unsupported media type", status: http.StatusUnsupportedMediaType, body: ``, code: CodeUnsupportedMediaType,
			message: "Unsupported Media Type"},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, body: ``, code: CodeIncompatible, message: "Unprocessable Entity"},
		{name: "payload too large", status: http.StatusRequestEntityTooLarge, body: ``, code: CodePayloadTooLarge,
			message: "Request Entity Too Large"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := translateError(tc.status, []byte(tc.body))

			assert.Equal(t, tc.code, got.Code)
			assert.Equal(t, tc.message, got.Message)
			assert.Equal(t, tc.details, got.Details)
		})
	}
}

func TestBridge_NonJSONPassesThrough(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	t.Run("yaml file", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/admin/config.yaml", nil)

		assert.Equal(t, http.StatusOK, res.status)
		assert.Equal(t, api.YamlContentType, res.header.Get("Content-Type"))
		assert.Equal(t, "server:\n  port: 2345\n", res.raw)
		assert.NotEmpty(t, res.header.Get(RequestIDHeader))
	})

	t.Run("no content", func(t *testing.T) {
		res := call(t, root, http.MethodDelete, "/api/v5/no-content", nil)

		assert.Equal(t, http.StatusNoContent, res.status)
		assert.Empty(t, res.raw)
	})

	t.Run("body without a content type", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/undeclared", nil)

		assert.Equal(t, http.StatusOK, res.status)
		assert.Equal(t, "plain words", res.raw)
	})

	t.Run("partial content", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/artifact", nil, "Range", "bytes=0-3")

		assert.Equal(t, http.StatusPartialContent, res.status)
		assert.Equal(t, `[{"c`, res.raw)
	})

	t.Run("stream is flushed as it is written", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v5/stream", nil)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.Flushed)
		assert.Equal(t, "data: one\n\ndata: two\n\n", rec.Body.String())
	})

	t.Run("redirect stays under the prefix", func(t *testing.T) {
		res := call(t, root, http.MethodGet, "/api/v5/status/", nil)

		assert.Equal(t, http.StatusMovedPermanently, res.status)
		assert.Equal(t, "/api/v5/status", res.header.Get("Location"))
	})
}

func TestRootRoutes_Unchanged(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	req.Header.Set(authHeader, testToken)

	rec := httptest.NewRecorder()
	root.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"OK"}`, rec.Body.String())
	assert.Empty(t, rec.Header().Get(RequestIDHeader))
	assert.Empty(t, rec.Header().Get("Content-Security-Policy"))

	rec = httptest.NewRecorder()
	root.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	assert.Equal(t, "<html>swagger</html>", rec.Body.String())
}

func TestMount_PrefixRootAndCustomPrefix(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	for _, path := range []string{"/api/v5", "/api/v5/"} {
		res := call(t, root, http.MethodGet, path, nil)

		require.Equal(t, http.StatusOK, res.status, res.raw)
		assert.Equal(t, DefaultPrefix, dataOf[Capabilities](t, res).BasePath)
	}

	custom, _ := newTestRoot(t, Config{Prefix: "/v5"})
	res := call(t, custom, http.MethodGet, "/v5/status", nil)

	require.Equal(t, http.StatusOK, res.status, res.raw)
	assert.Equal(t, "/v5", dataOf[Capabilities](t, call(t, custom, http.MethodGet, "/v5/capabilities", nil)).BasePath)
}

func TestMount_Defaults(t *testing.T) {
	root := mux.NewRouter()
	a := Mount(root, Config{})

	res := call(t, a, http.MethodGet, "/api/v5/capabilities", nil, authHeader, "")

	require.Equal(t, http.StatusOK, res.status, res.raw)
	assert.Empty(t, res.env.Meta.EngineVersion)

	caps := dataOf[Capabilities](t, res)
	assert.Equal(t, DefaultMaxBodyBytes, caps.Contract.MaxBodyBytes)
	assert.Empty(t, caps.Runtime.Pools)
}

func TestWrite_OutsideTheAPI(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/standalone", nil)

	Handle(func(*http.Request) (any, error) { return nil, NewError(CodeConflict, "busy") })(rec, req)

	var env Envelope

	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, ExitValidation, env.ExitCode)
	assert.Empty(t, env.RequestID)
	assert.Zero(t, env.Meta.DurationMs)

	rec = httptest.NewRecorder()
	Write(rec, req, http.StatusOK, map[string]any{"bad": func() {}})

	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, CodeInternal, env.Error.Code)
}

func TestCapabilities_RequiresAuthorization(t *testing.T) {
	root, _ := newTestRoot(t, Config{})

	res := call(t, root, http.MethodGet, "/api/v5/capabilities", nil, authHeader, "wrong")

	requireError(t, res, http.StatusUnauthorized, CodeUnauthorized, ExitActionRequired)
	assert.NotContains(t, res.raw, "features")
}

func TestCapabilities_Report(t *testing.T) {
	runtime := Runtime{
		Postgres: PostgresRuntime{DockerImage: "postgresai/extended-postgres:17-0.6.2", Major: 17, SupportedMajors: []int{16, 17, 18},
			CloneUpgradeTarget: 18},
		Pools: []PoolRuntime{{Name: "dblab_pool", Mode: "zfs", Status: "active"}},
	}

	root, _ := newTestRoot(t, Config{Runtime: func() Runtime { return runtime }})
	caps := dataOf[Capabilities](t, call(t, root, http.MethodGet, "/api/v5/capabilities", nil))

	assert.Equal(t, APIVersion, caps.APIVersion)
	assert.Equal(t, DefaultPrefix, caps.BasePath)
	assert.Equal(t, "/api/openapi-v5.yaml", caps.OpenAPI)
	assert.Equal(t, EngineInfo{Version: testVersion, Edition: "community"}, caps.Engine)
	assert.Equal(t, runtime, caps.Runtime)

	assert.Equal(t, []string{"ok", "requestId", "exitCode", "data", "error", "meta"}, caps.Contract.Envelope)
	assert.Equal(t, map[string]ExitCode{"ok": 0, "failure": 1, "validation": 2, "actionRequired": 3, "policy": 4}, caps.Contract.ExitCodes)
	assert.Equal(t, "Verification-Token", caps.Contract.AuthHeader)
	assert.Equal(t, "X-Request-Id", caps.Contract.RequestIDHeader)
	assert.Equal(t, "application/json", caps.Contract.ContentType)
	assert.Equal(t, DefaultMaxBodyBytes, caps.Contract.MaxBodyBytes)
	assert.Len(t, caps.Contract.ErrorCodes, len(outcomes))
	assert.Contains(t, caps.Contract.ErrorCodes, ErrorCodeInfo{Code: CodePolicyDenied, HTTPStatus: http.StatusForbidden, ExitCode: ExitPolicy})

	ids := make([]string, 0, len(caps.Features))
	for _, f := range caps.Features {
		ids = append(ids, f.ID)
	}

	assert.Equal(t, []string{"capabilities", "instance", "snapshots", "clones", "branches", "observation", "admin", "clone-upgrade",
		"checkpoints", "migration-verdicts", "diff", "joe", "parity", "supabase", "masking", "cdc", "subclones", "governance",
		"pull", "cloud", "plan-history"}, ids)
}

func TestCapabilities_StatusFollowsTheRouter(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) {
		_ = api.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
	zfs := Runtime{Pools: []PoolRuntime{{Name: "p", Mode: "zfs", Status: "active"}}}
	lvm := Runtime{Pools: []PoolRuntime{{Name: "p", Mode: "lvm", Status: "active"}}}

	checkpoints := func(root *mux.Router) {
		root.HandleFunc("/clone/{id}/checkpoint", ok).Methods(http.MethodGet, http.MethodPost)
		root.HandleFunc("/clone/{id}/checkpoints", ok).Methods(http.MethodGet)
		root.HandleFunc("/clone/{id}/checkpoint/{name}", ok).Methods(http.MethodDelete)
		root.HandleFunc("/clone/{id}/checkpoint/{name}/rewind", ok).Methods(http.MethodPost)
	}
	subclones := func(root *mux.Router) {
		root.HandleFunc("/clone/{id}/subclones", ok).Methods(http.MethodGet, http.MethodPost)
		root.HandleFunc("/clone/{id}/subclones/{db}", ok).Methods(http.MethodDelete)
		root.HandleFunc("/clone/{id}/subclones/{db}/reset", ok).Methods(http.MethodPost)
	}
	onlyList := func(root *mux.Router) { root.HandleFunc("/clone/{id}/checkpoint", ok).Methods(http.MethodGet) }

	withMajor := func(rt Runtime, major int) Runtime {
		rt.Postgres.Major = major
		return rt
	}

	testCases := []struct {
		name      string
		feature   string
		runtime   Runtime
		routes    func(root *mux.Router)
		status    FeatureStatus
		unmet     []Requirement
		available int
	}{
		{name: "no routes", feature: "checkpoints", runtime: zfs, status: StatusUnavailable},
		{name: "all routes on zfs", feature: "checkpoints", runtime: zfs, routes: checkpoints, status: StatusAvailable, available: 5},
		{name: "all routes on lvm", feature: "checkpoints", runtime: lvm, routes: checkpoints, status: StatusUnavailable,
			unmet: []Requirement{RequireZFS}, available: 5},
		{name: "all routes without a pool", feature: "checkpoints", runtime: Runtime{}, routes: checkpoints, status: StatusUnavailable,
			unmet: []Requirement{RequireZFS}, available: 5},
		{name: "some routes", feature: "checkpoints", runtime: zfs, routes: onlyList, status: StatusPartial, available: 1},
		{name: "subclones on postgres 17", feature: "subclones", runtime: withMajor(zfs, 17), routes: subclones, status: StatusUnavailable,
			unmet: []Requirement{RequirePG18}, available: 4},
		{name: "subclones on postgres 18", feature: "subclones", runtime: withMajor(zfs, 18), routes: subclones, status: StatusAvailable,
			available: 4},
		{name: "subclones with an unknown major", feature: "subclones", runtime: zfs, routes: subclones, status: StatusAvailable,
			available: 4},
		{name: "native endpoint", feature: "capabilities", runtime: Runtime{}, status: StatusAvailable, available: 1},
		{name: "root routes of the fixture", feature: "clones", runtime: Runtime{}, status: StatusPartial, available: 2},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var extra []func(root *mux.Router)
			if tc.routes != nil {
				extra = append(extra, tc.routes)
			}

			root, _ := newTestRoot(t, Config{Runtime: func() Runtime { return tc.runtime }}, extra...)
			caps := dataOf[Capabilities](t, call(t, root, http.MethodGet, "/api/v5/capabilities", nil))

			feature := featureByID(t, caps, tc.feature)
			available := 0

			for _, e := range feature.Routes {
				if e.Available {
					available++
				}
			}

			assert.Equal(t, tc.status, feature.Status)
			assert.Equal(t, tc.unmet, feature.Unmet)
			assert.Equal(t, tc.available, available)
			assert.Equal(t, tc.status == StatusAvailable, feature.Reason == "", "a feature that is not available says why")
		})
	}
}

func TestCapabilities_AvailableEndpointIsCallable(t *testing.T) {
	root, _ := newTestRoot(t, Config{}, func(root *mux.Router) {
		root.HandleFunc("/diff", func(w http.ResponseWriter, _ *http.Request) {
			_ = api.WriteJSON(w, http.StatusOK, map[string]string{"ddl": "alter table t add column c int8;"})
		}).Methods(http.MethodPost)
	})

	caps := dataOf[Capabilities](t, call(t, root, http.MethodGet, "/api/v5/capabilities", nil))
	require.Equal(t, StatusAvailable, featureByID(t, caps, "diff").Status)

	res := call(t, root, http.MethodPost, "/api/v5/diff", strings.NewReader(`{}`))
	require.Equal(t, http.StatusOK, res.status, res.raw)
	assert.Equal(t, "alter table t add column c int8;", dataOf[map[string]string](t, res)["ddl"])
}

func featureByID(t *testing.T, caps Capabilities, id string) Feature {
	t.Helper()

	for _, f := range caps.Features {
		if f.ID == id {
			return f
		}
	}

	require.FailNow(t, "feature is not in the report", id)

	return Feature{}
}

func TestRuntime_UnknownRequirementDoesNotBlock(t *testing.T) {
	assert.True(t, Runtime{}.meets(Requirement("something-new")))
}

func TestCatalog_IsConsistent(t *testing.T) {
	ids := map[string]bool{}
	endpoints := map[string]string{}

	for _, spec := range catalog {
		assert.Regexp(t, `^[a-z][a-z0-9-]*$`, spec.id)
		assert.False(t, ids[spec.id], "duplicate feature id %s", spec.id)
		assert.NotEmpty(t, spec.summary, spec.id)
		assert.NotEmpty(t, spec.endpoints, spec.id)

		ids[spec.id] = true

		for _, e := range spec.endpoints {
			key := e.method + " " + samplePath(e.path)

			assert.Empty(t, endpoints[key], "%s is claimed by two features", key)
			assert.True(t, strings.HasPrefix(e.path, "/"), e.path)

			endpoints[key] = spec.id
		}
	}
}

func TestCatalog_MatchesOpenAPISpec(t *testing.T) {
	raw, err := os.ReadFile(specFile)
	require.NoError(t, err)

	var spec struct {
		OpenAPI string                               `yaml:"openapi"`
		Servers []struct{ URL string }               `yaml:"servers"`
		Paths   map[string]map[string]map[string]any `yaml:"paths"`
	}

	require.NoError(t, yaml.Unmarshal(raw, &spec))
	assert.True(t, strings.HasPrefix(spec.OpenAPI, "3.1."), "the description is OpenAPI 3.1")
	require.NotEmpty(t, spec.Servers)
	assert.True(t, strings.HasSuffix(spec.Servers[0].URL, DefaultPrefix))

	methods := map[string]bool{"get": true, "head": true, "post": true, "put": true, "patch": true, "delete": true}
	inSpec := map[string]string{}

	for path, item := range spec.Paths {
		for method, operation := range item {
			if !methods[method] {
				continue
			}

			feature, _ := operation["x-dblab-feature"].(string)
			key := strings.ToUpper(method) + " " + samplePath(path)

			assert.NotEmpty(t, feature, "%s has no x-dblab-feature", key)
			assert.NotEmpty(t, operation["operationId"], "%s has no operationId", key)

			inSpec[key] = feature
		}
	}

	inCatalog := map[string]string{}

	for _, feature := range catalog {
		for _, e := range feature.endpoints {
			inCatalog[e.method+" "+samplePath(e.path)] = feature.id
		}
	}

	assert.Equal(t, inCatalog, inSpec, "the catalog in capabilities.go and %s describe the same endpoints", specFile)

	// OpenAPI 3.1 strictness: no OpenAPI 3.0 `nullable` keyword and no external refs to the 3.0 spec.
	var doc any
	require.NoError(t, yaml.Unmarshal(raw, &doc))

	var check31 func(node any, path string)
	check31 = func(node any, path string) {
		switch v := node.(type) {
		case map[string]any:
			for k, child := range v {
				assert.NotEqual(t, "nullable", k, "OpenAPI 3.1 forbids nullable keyword at %s", path)

				if k == "$ref" {
					ref, _ := child.(string)
					assert.False(t, strings.Contains(ref, "dblab_openapi.yaml"),
						"openapi-v5.yaml must not $ref OpenAPI 3.0 spec at %s (%s)", path, ref)
				}

				check31(child, path+"."+k)
			}
		case []any:
			for i, child := range v {
				check31(child, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
	check31(doc, "$")

	// Verify REV contract fixes: createSnapshot returns Snapshot and downloadObservationArtifact returns an array.
	rootMap, ok := doc.(map[string]any)
	require.True(t, ok)

	pathsMap, ok := rootMap["paths"].(map[string]any)
	require.True(t, ok)

	snapPost := pathsMap["/snapshot"].(map[string]any)["post"].(map[string]any)
	snap200 := snapPost["responses"].(map[string]any)["200"].(map[string]any)
	assert.Equal(t, "#/components/responses/Snapshot", snap200["$ref"])

	dlGet := pathsMap["/observation/download"].(map[string]any)["get"].(map[string]any)
	dl200 := dlGet["responses"].(map[string]any)["200"].(map[string]any)
	dlAllOf := dl200["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["allOf"].([]any)
	dlData := dlAllOf[1].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
	assert.Equal(t, "array", dlData["type"])
}

func TestBridge_FailedChecksAndStructuredErrors(t *testing.T) {
	t.Run("C1: bridged HTTP 200 MigrationVerdict with verdict=fail returns 422 ok:false exitCode:4 preserving data", func(t *testing.T) {
		root := mux.NewRouter()
		root.HandleFunc("/verify-migration/analyze", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"verdict":"fail","exit_code":4,"succeeded":false,"summary":"DROP TABLE detected"}`))
		}).Methods(http.MethodPost)

		Mount(root, Config{})

		req := httptest.NewRequest(http.MethodPost, "/api/v5/verify-migration/analyze", strings.NewReader(`{"sql":"drop table users;"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)

		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

		var env Envelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.False(t, env.OK)
		assert.Equal(t, ExitPolicy, env.ExitCode)
		require.NotNil(t, env.Error)
		assert.Equal(t, CodeCheckFailed, env.Error.Code)
		assert.Contains(t, env.Error.Message, "DROP TABLE detected")
		require.NotNil(t, env.Data)
	})

	t.Run("C1: bridged HTTP 200 upgrade preflight with ready=false returns 422 ok:false exitCode:4", func(t *testing.T) {
		root := mux.NewRouter()
		root.HandleFunc("/clone/{id}/upgrade/preflight", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ready":false,"summary":"unsupported extension blocker"}`))
		}).Methods(http.MethodPost)

		Mount(root, Config{})

		req := httptest.NewRequest(http.MethodPost, "/api/v5/clone/c1/upgrade/preflight", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)

		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

		var env Envelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.False(t, env.OK)
		assert.Equal(t, ExitPolicy, env.ExitCode)
		require.NotNil(t, env.Error)
		assert.Equal(t, CodeCheckFailed, env.Error.Code)
		assert.Contains(t, env.Error.Message, "unsupported extension blocker")
		require.NotNil(t, env.Data)
	})

	t.Run("H8: bridged 400 plain/JSON error and 403 GovernanceDecision preserve structured details and exitCode", func(t *testing.T) {
		root := mux.NewRouter()
		root.HandleFunc("/bad", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"BAD_REQUEST","message":"Invalid lock_timeout: invalid timeout \"abc\""}`))
		}).Methods(http.MethodPost)
		root.HandleFunc("/gov", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"pii preview requires --pii-isolated","policy":"require_network_isolation_for_pii"}`))
		}).Methods(http.MethodPost)

		Mount(root, Config{})

		recBad := httptest.NewRecorder()
		root.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/v5/bad", nil))
		require.Equal(t, http.StatusBadRequest, recBad.Code)
		var envBad Envelope
		require.NoError(t, json.Unmarshal(recBad.Body.Bytes(), &envBad))
		assert.False(t, envBad.OK)
		assert.Equal(t, ExitValidation, envBad.ExitCode)
		require.NotNil(t, envBad.Error)
		assert.Contains(t, envBad.Error.Message, "Invalid lock_timeout")

		recGov := httptest.NewRecorder()
		root.ServeHTTP(recGov, httptest.NewRequest(http.MethodPost, "/api/v5/gov", nil))
		require.Equal(t, http.StatusForbidden, recGov.Code)
		var envGov Envelope
		require.NoError(t, json.Unmarshal(recGov.Body.Bytes(), &envGov))
		assert.False(t, envGov.OK)
		assert.Equal(t, ExitPolicy, envGov.ExitCode)
		require.NotNil(t, envGov.Error)
		assert.Equal(t, CodePolicyDenied, envGov.Error.Code)
		assert.Contains(t, envGov.Error.Message, "pii preview requires --pii-isolated")
		assert.Equal(t, "require_network_isolation_for_pii", envGov.Error.Details["policy"])
	})
}
