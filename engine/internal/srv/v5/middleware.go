/*
2026 © Postgres.ai
*/

package v5

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

const (
	// maxRequestIDLength bounds a request id supplied by the client.
	maxRequestIDLength = 64

	// requestIDBytes is the amount of random data in a generated request id.
	requestIDBytes = 16
)

type ctxKey struct{}

// requestState is what the envelope needs to know about the request in flight.
type requestState struct {
	id            string
	engineVersion string
	startedAt     time.Time
}

func (s requestState) elapsedMs() int64 {
	if s.startedAt.IsZero() {
		return 0
	}

	return time.Since(s.startedAt).Milliseconds()
}

func stateFrom(ctx context.Context) requestState {
	state, _ := ctx.Value(ctxKey{}).(requestState)

	return state
}

// RequestIDFrom returns the id of the request the context belongs to, or an empty string when the
// request did not pass through this API.
func RequestIDFrom(ctx context.Context) string {
	return stateFrom(ctx).id
}

// withRequestState assigns a request id, returns it in the response header and stores what the
// envelope needs in the request context. A client-supplied id is kept only when it is a short
// token of safe characters; anything else is replaced, so an id can be written to logs and
// headers as it is.
func withRequestState(engineVersion func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validRequestID(id) {
			id = newRequestID()
		}

		w.Header().Set(RequestIDHeader, id)

		state := requestState{id: id, engineVersion: engineVersion(), startedAt: time.Now()}

		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, state)))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLength {
		return false
	}

	for _, c := range []byte(id) {
		if !isRequestIDChar(c) {
			return false
		}
	}

	return true
}

func isRequestIDChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '-', c == '_', c == '.':
		return true
	}

	return false
}

func newRequestID() string {
	buf := make([]byte, requestIDBytes)

	// crypto/rand.Read never returns an error; it aborts the process when the system source fails.
	_, _ = rand.Read(buf)

	return hex.EncodeToString(buf)
}

// withSecurityHeaders sets the headers of a JSON API that no browser should render, cache or
// embed.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")

		next.ServeHTTP(w, r)
	})
}

// withRecover turns a panic in a handler into an INTERNAL_ERROR envelope. The stack trace goes to
// the engine log with the request id and never to the client. http.ErrAbortHandler is re-raised
// to keep its net/http meaning.
func withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}

			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec)
			}

			log.Err(fmt.Sprintf("[%s] panic while handling %s %s: %v\n%s",
				RequestIDFrom(r.Context()), r.Method, r.URL.Path, rec, debug.Stack()))

			send(w, r, http.StatusInternalServerError,
				Envelope{ExitCode: ExitFailure, Error: NewError(CodeInternal, internalMessage)})
		}()

		next.ServeHTTP(w, r)
	})
}

// withBodyGuard bounds the request body and requires a JSON content type when there is one. A body
// that declares a larger size is refused before any of it is read; one that lies about its size
// fails at the limit while it is read. The content-type rule also keeps a browser from posting a
// cross-site form to the API. Streaming ZFS receive uploads on POST /pull/receive with an
// application/octet-stream (or empty) Content-Type are exempted so multi-GB streams pass through.
func withBodyGuard(prefix string, maxBytes int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBinaryPullReceive(prefix, r) {
			next.ServeHTTP(w, r)
			return
		}

		if r.ContentLength > maxBytes {
			WriteError(w, r, Errorf(CodePayloadTooLarge, "request body is larger than %d bytes", maxBytes))
			return
		}

		if hasBody(r) && !isJSON(r.Header.Get("Content-Type")) {
			WriteError(w, r, NewError(CodeUnsupportedMediaType, "send the request body as Content-Type: application/json"))
			return
		}

		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}

		next.ServeHTTP(w, r)
	})
}

func isBinaryPullReceive(prefix string, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}

	if relativePath(r.URL.Path, prefix) != "/pull/receive" {
		return false
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return true
	}

	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}

	return strings.EqualFold(mediaType, "application/octet-stream")
}

// hasBody reports whether the request carries a body of known or unknown non-zero length.
func hasBody(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return false
	}

	return r.ContentLength != 0
}
