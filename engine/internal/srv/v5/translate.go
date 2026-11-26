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

	Write(t, t.req, t.status, json.RawMessage(body))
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
// selects the code; the message comes from a {code, message} body, or from a short plain-text one.
func translateError(status int, body []byte) *Error {
	apiErr := NewError(codeForStatus(status), http.StatusText(status))

	var legacy struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	if err := json.Unmarshal(body, &legacy); err != nil {
		if text := plainText(body); text != "" {
			apiErr.Message = text
		}

		return apiErr
	}

	if legacy.Message != "" {
		apiErr.Message = legacy.Message
	}

	if legacy.Code != "" && legacy.Code != string(apiErr.Code) {
		return apiErr.WithDetail("sourceCode", legacy.Code)
	}

	return apiErr
}

// plainText returns a short single-line text body, or an empty string for anything else.
func plainText(body []byte) string {
	if len(body) == 0 || len(body) > maxLegacyMessageBytes || bytes.ContainsAny(body, "<>{}") {
		return ""
	}

	return strings.Join(strings.Fields(string(body)), " ")
}
