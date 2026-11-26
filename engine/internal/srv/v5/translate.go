/*
2026 © Postgres.ai
*/

package v5

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

// maxLegacyMessageBytes bounds a plain-text error body that becomes an error message.
const maxLegacyMessageBytes = 512

// writerMode is the state of a translator.
type writerMode int

const (
	// modeUndecided: nothing has been written yet.
	modeUndecided writerMode = iota
	// modeBuffering: the response is held back to be wrapped into an envelope.
	modeBuffering
	// modeStreaming: the response goes to the client as the handler writes it.
	modeStreaming
	// modeDone: an envelope has been sent.
	modeDone
)

// translator is the response writer of every request under the API prefix. A handler written for
// the root routes does not know about the envelope: it writes a bare JSON model, a
// {code, message} error, or nothing at all. The translator holds such a response back and sends
// it as an envelope once the handler returns. A response that is not JSON and not an error (the
// YAML config, Prometheus metrics, a partial file) streams through unchanged.
type translator struct {
	http.ResponseWriter
	req    *http.Request
	prefix string
	mode   writerMode
	status int
	buf    bytes.Buffer
}

// withTranslation installs the translator and completes a held-back response.
func withTranslation(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := &translator{ResponseWriter: w, req: r, prefix: prefix}

		next.ServeHTTP(t, r)
		t.finish()
	})
}

// WriteHeader decides what happens to the response. Later calls are ignored.
func (t *translator) WriteHeader(status int) {
	if t.mode != modeUndecided {
		return
	}

	t.status = status

	if t.holdsBack(status) {
		t.mode = modeBuffering
		return
	}

	t.mode = modeStreaming
	t.keepRedirectInside(status)
	t.ResponseWriter.WriteHeader(status)
}

// Write buffers or streams the body according to the mode.
func (t *translator) Write(b []byte) (int, error) {
	if t.mode == modeUndecided {
		t.WriteHeader(http.StatusOK)
	}

	switch t.mode {
	case modeBuffering:
		return t.buf.Write(b)
	case modeStreaming:
		return t.ResponseWriter.Write(b)
	default:
		return len(b), nil
	}
}

// Flush forwards a flush of a streamed response.
func (t *translator) Flush() {
	if t.mode != modeStreaming {
		return
	}

	if flusher, ok := t.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (t *translator) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}

// holdsBack reports whether a response may have to become an envelope: every error does, and so
// does a successful response that is JSON or declares no content type yet.
func (t *translator) holdsBack(status int) bool {
	if status >= http.StatusBadRequest {
		return true
	}

	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return false
	}

	if status == http.StatusNoContent || status == http.StatusPartialContent {
		return false
	}

	contentType := t.Header().Get("Content-Type")

	return contentType == "" || isJSON(contentType)
}

// keepRedirectInside rewrites a redirect issued by the root router, which knows only root paths,
// so the client stays under the API prefix.
func (t *translator) keepRedirectInside(status int) {
	if status < http.StatusMultipleChoices || status >= http.StatusBadRequest {
		return
	}

	location := t.Header().Get("Location")
	if !strings.HasPrefix(location, "/") || strings.HasPrefix(location, t.prefix+"/") {
		return
	}

	t.Header().Set("Location", t.prefix+location)
}

// writeEnvelope sends a ready envelope and drops whatever was held back. It does nothing when the
// response has already left.
func (t *translator) writeEnvelope(status int, body []byte) {
	if t.mode == modeStreaming || t.mode == modeDone {
		return
	}

	t.mode = modeDone
	t.buf.Reset()

	h := t.Header()
	h.Set("Content-Type", jsonContentType)

	// these describe the body the handler wrote, which the envelope replaces.
	for _, name := range []string{"Content-Length", "Accept-Ranges", "Etag", "Last-Modified"} {
		h.Del(name)
	}

	t.ResponseWriter.WriteHeader(status)

	if _, err := t.ResponseWriter.Write(body); err != nil {
		log.Dbg(fmt.Sprintf("[%s] failed to write a response: %v", RequestIDFrom(t.req.Context()), err))
	}
}

// finish completes the response once the handler has returned. A handler that wrote nothing
// reported a success, the way net/http reads it.
func (t *translator) finish() {
	if t.mode == modeUndecided {
		t.WriteHeader(http.StatusOK)
	}

	if t.mode != modeBuffering {
		return
	}

	body := bytes.TrimSpace(t.buf.Bytes())

	if t.status >= http.StatusBadRequest {
		apiErr := translateError(t.status, body)
		send(t, t.req, t.status, Envelope{ExitCode: apiErr.ExitCode(), Error: apiErr})

		return
	}

	if len(body) == 0 {
		Write(t, t.req, t.status, nil)
		return
	}

	if !isJSON(t.Header().Get("Content-Type")) {
		t.release()
		return
	}

	if !json.Valid(body) {
		WriteError(t, t.req, fmt.Errorf("handler declared a JSON response of %d bytes that is not valid JSON", len(body)))
		return
	}

	if msg, failed := detectFailedCheck(body); failed {
		WriteError(t, t.req, CheckFailed(msg, json.RawMessage(body)))
		return
	}

	Write(t, t.req, t.status, json.RawMessage(body))
}

// detectFailedCheck inspects a 2xx JSON object written by a bridged root handler and detects
// check/verdict payloads that completed execution with a failing outcome (migration verdict fail,
// exit_code 4, masking/upgrade validation valid=false, governance allowed=false, or
// compatibility compatible=false). In /api/v5 those MUST NOT report ok:true, exitCode:0.
func detectFailedCheck(body []byte) (string, bool) {
	if len(body) == 0 || body[0] != '{' {
		return "", false
	}

	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return "", false
	}

	failed := false

	if v, ok := obj["verdict"].(string); ok && strings.EqualFold(strings.TrimSpace(v), "fail") {
		failed = true
	}

	if code, ok := jsonIntField(obj, "exit_code"); ok && code != 0 {
		failed = true
	} else if code, ok := jsonIntField(obj, "exitCode"); ok && code != 0 {
		failed = true
	}

	if valid, ok := obj["valid"].(bool); ok && !valid {
		failed = true
	}

	if allowed, ok := obj["allowed"].(bool); ok && !allowed {
		failed = true
	}

	if compat, ok := obj["compatible"].(bool); ok && !compat {
		failed = true
	}

	if ready, ok := obj["ready"].(bool); ok && !ready {
		failed = true
	}

	if !failed {
		return "", false
	}

	msg := firstNonEmptyString(obj, "summary", "reason", "message", "detail")
	if msg == "" {
		msg = "check failed"
	}

	return msg, true
}

func jsonIntField(obj map[string]any, key string) (int, bool) {
	raw, exists := obj[key]
	if !exists {
		return 0, false
	}

	f, ok := raw.(float64)
	if !ok {
		return 0, false
	}

	return int(f), true
}

func firstNonEmptyString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}

	return ""
}

// release sends a held-back response as the handler wrote it: a body with no declared content
// type is not JSON this package can vouch for.
func (t *translator) release() {
	t.mode = modeDone
	t.ResponseWriter.WriteHeader(t.status)

	if _, err := t.ResponseWriter.Write(t.buf.Bytes()); err != nil {
		log.Dbg(fmt.Sprintf("[%s] failed to write a response: %v", RequestIDFrom(t.req.Context()), err))
	}
}

// translateError builds an error from a response written outside this package. The HTTP status
// selects the code; structured JSON bodies (including {code, message, detail, hint} and
// GovernanceDecision {allowed, reason, policy, ...}) are preserved instead of discarded.
func translateError(status int, body []byte) *Error {
	apiErr := NewError(codeForStatus(status), http.StatusText(status))

	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		// Also accept a JSON-encoded string error body or a short plain-text body.
		var quoted string
		if qErr := json.Unmarshal(body, &quoted); qErr == nil && strings.TrimSpace(quoted) != "" {
			if len(quoted) > maxLegacyMessageBytes {
				quoted = quoted[:maxLegacyMessageBytes]
			}

			apiErr.Message = strings.TrimSpace(quoted)

			return apiErr
		}

		if text := plainText(body); text != "" {
			apiErr.Message = text
		}

		return apiErr
	}

	if msg := firstNonEmptyString(obj, "message", "reason", "detail", "details", "summary"); msg != "" {
		apiErr.Message = msg
	} else if nested, ok := obj["error"].(map[string]any); ok {
		if msg := firstNonEmptyString(nested, "message", "detail", "reason"); msg != "" {
			apiErr.Message = msg
		}
	} else if errStr, ok := obj["error"].(string); ok && strings.TrimSpace(errStr) != "" {
		apiErr.Message = strings.TrimSpace(errStr)
	}

	// Governance denials return 403 with {"allowed": false, ...}; map them to POLICY_DENIED (exit 4).
	if status == http.StatusForbidden {
		if allowed, ok := obj["allowed"].(bool); ok && !allowed {
			apiErr.Code = CodePolicyDenied
		}
	}

	if srcCode, ok := obj["code"].(string); ok && srcCode != "" && srcCode != string(apiErr.Code) {
		apiErr = apiErr.WithDetail("sourceCode", srcCode)
	}

	for k, v := range obj {
		if k == "code" || k == "message" || v == nil {
			continue
		}

		apiErr = apiErr.WithDetail(k, v)
	}

	return apiErr
}

// plainText returns a short single-line text body, or an empty string for HTML or oversized bodies.
func plainText(body []byte) string {
	if len(body) == 0 || len(body) > maxLegacyMessageBytes || bytes.ContainsAny(body, "<>") {
		return ""
	}

	return strings.Join(strings.Fields(string(body)), " ")
}
