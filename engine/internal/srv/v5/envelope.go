/*
2026 © Postgres.ai
*/

// Package v5 implements the DBLab 5 HTTP contract for non-interactive clients: AI agents, CI jobs
// and the pgai CLI. Every response under the versioned prefix is one JSON envelope that carries a
// request id and an exit code, so a client decides what to do next without parsing prose.
//
// The package has a small interface: Mount attaches the API to a router, API.Handle registers an
// endpoint, and a HandlerFunc returns data or an error. The middleware chain, the bridge to the
// routes served at the root path and the capability report stay behind that interface.
package v5

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// APIVersion is the version of the contract served by this package.
	APIVersion = "v5"

	// DefaultPrefix is the path prefix the API is mounted under.
	DefaultPrefix = "/api/v5"

	// RequestIDHeader carries the request id in both directions.
	RequestIDHeader = "X-Request-Id"

	// DefaultMaxBodyBytes is the largest request body the API accepts.
	DefaultMaxBodyBytes int64 = 1 << 20

	jsonContentType = "application/json; charset=utf-8"
)

// ExitCode is the process exit code a command-line client returns for a response. It lets an agent
// branch on the outcome without reading the message.
type ExitCode int

// Exit codes of the non-interactive contract.
const (
	// ExitOK reports success.
	ExitOK ExitCode = 0
	// ExitFailure reports a failure on the engine side; the same request may succeed later.
	ExitFailure ExitCode = 1
	// ExitValidation reports a request the client has to change: bad input, an unknown object or
	// an incompatible target.
	ExitValidation ExitCode = 2
	// ExitActionRequired reports that a human has to act before the request can succeed.
	ExitActionRequired ExitCode = 3
	// ExitPolicy reports that a policy check refused the request.
	ExitPolicy ExitCode = 4
)

// Code is a stable, machine-readable error code.
type Code string

// Error codes. Each code has exactly one HTTP status and one exit code.
const (
	CodeBadRequest           Code = "BAD_REQUEST"
	CodeUnauthorized         Code = "UNAUTHORIZED"
	CodeActionRequired       Code = "ACTION_REQUIRED"
	CodePolicyDenied         Code = "POLICY_DENIED"
	CodeNotFound             Code = "NOT_FOUND"
	CodeMethodNotAllowed     Code = "METHOD_NOT_ALLOWED"
	CodeConflict             Code = "CONFLICT"
	CodePayloadTooLarge      Code = "PAYLOAD_TOO_LARGE"
	CodeUnsupportedMediaType Code = "UNSUPPORTED_MEDIA_TYPE"
	CodeIncompatible         Code = "INCOMPATIBLE"
	CodeCheckFailed          Code = "CHECK_FAILED"
	CodeUnavailable          Code = "UNAVAILABLE"
	CodeInternal             Code = "INTERNAL_ERROR"
)

// outcome is the HTTP status and the exit code of an error code.
type outcome struct {
	status int
	exit   ExitCode
}

var outcomes = map[Code]outcome{
	CodeBadRequest:           {status: http.StatusBadRequest, exit: ExitValidation},
	CodeUnauthorized:         {status: http.StatusUnauthorized, exit: ExitActionRequired},
	CodeActionRequired:       {status: http.StatusForbidden, exit: ExitActionRequired},
	CodePolicyDenied:         {status: http.StatusForbidden, exit: ExitPolicy},
	CodeNotFound:             {status: http.StatusNotFound, exit: ExitValidation},
	CodeMethodNotAllowed:     {status: http.StatusMethodNotAllowed, exit: ExitValidation},
	CodeConflict:             {status: http.StatusConflict, exit: ExitValidation},
	CodePayloadTooLarge:      {status: http.StatusRequestEntityTooLarge, exit: ExitValidation},
	CodeUnsupportedMediaType: {status: http.StatusUnsupportedMediaType, exit: ExitValidation},
	CodeIncompatible:         {status: http.StatusUnprocessableEntity, exit: ExitValidation},
	CodeCheckFailed:          {status: http.StatusUnprocessableEntity, exit: ExitPolicy},
	CodeUnavailable:          {status: http.StatusServiceUnavailable, exit: ExitFailure},
	CodeInternal:             {status: http.StatusInternalServerError, exit: ExitFailure},
}

// internalMessage is the only message a client sees for an unclassified failure. The cause goes to
// the engine log next to the request id.
const internalMessage = "internal server error; find the cause in the engine log by the request id"

// Envelope is the body of every response. A success carries Data and no Error. A failure carries
// Error, and Data only when the error comes with evidence, such as the verdict of a failed check.
type Envelope struct {
	OK        bool     `json:"ok"`
	RequestID string   `json:"requestId"`
	ExitCode  ExitCode `json:"exitCode"`
	Data      any      `json:"data,omitempty"`
	Error     *Error   `json:"error,omitempty"`
	Meta      Meta     `json:"meta"`
}

// Meta describes the response itself.
type Meta struct {
	APIVersion    string `json:"apiVersion"`
	EngineVersion string `json:"engineVersion,omitempty"`
	DurationMs    int64  `json:"durationMs"`
}

// Error is the failure part of an envelope. It also implements the error interface, so a handler
// returns it like any other error.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
	// ActionRequiredURL is the page where a human completes the missing step.
	ActionRequiredURL string         `json:"actionRequiredUrl,omitempty"`
	Details           map[string]any `json:"details,omitempty"`

	evidence any
}

var _ error = (*Error)(nil)

// NewError creates an error with the given code and message.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Errorf creates an error with the given code and a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ActionRequired creates an error that asks a human to complete a step at the given URL.
func ActionRequired(message, actionURL string) *Error {
	return &Error{Code: CodeActionRequired, Message: message, ActionRequiredURL: actionURL}
}

// CheckFailed creates an error for a check that ran to the end and did not pass: a migration
// verdict, an upgrade verification, a masking policy validation. The evidence is the full result
// of the check; it reaches the client as the data of the envelope.
func CheckFailed(message string, evidence any) *Error {
	return &Error{Code: CodeCheckFailed, Message: message, evidence: evidence}
}

// Error returns the message.
func (e *Error) Error() string {
	return e.Message
}

// WithDetail adds one machine-readable detail and returns the same error.
func (e *Error) WithDetail(key string, value any) *Error {
	if e.Details == nil {
		e.Details = make(map[string]any)
	}

	e.Details[key] = value

	return e
}

// WithEvidence attaches the result that explains the error and returns the same error. The
// evidence reaches the client as the data of the envelope.
func (e *Error) WithEvidence(evidence any) *Error {
	e.evidence = evidence

	return e
}

// Status returns the HTTP status of the error.
func (e *Error) Status() int {
	return e.outcome().status
}

// ExitCode returns the exit code of the error.
func (e *Error) ExitCode() ExitCode {
	return e.outcome().exit
}

func (e *Error) outcome() outcome {
	if o, ok := outcomes[e.Code]; ok {
		return o
	}

	return outcomes[CodeInternal]
}

// Write sends a success envelope with the given HTTP status.
func Write(w http.ResponseWriter, r *http.Request, status int, data any) {
	send(w, r, status, Envelope{OK: true, ExitCode: ExitOK, Data: data})
}

// WriteError sends an error envelope. An *Error keeps its code; an engine models.Error is mapped
// by its code; an oversized body becomes PAYLOAD_TOO_LARGE. Any other error is logged with the
// request id and reaches the client as INTERNAL_ERROR without its text.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := classify(r, err)

	send(w, r, apiErr.Status(), Envelope{ExitCode: apiErr.ExitCode(), Data: apiErr.evidence, Error: apiErr})
}

func classify(r *http.Request, err error) *Error {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr
	}

	var modelErr *models.Error
	if errors.As(err, &modelErr) {
		return NewError(codeForModel(modelErr.Code), modelErr.Message)
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return Errorf(CodePayloadTooLarge, "request body is larger than %d bytes", maxBytesErr.Limit)
	}

	log.Err(fmt.Sprintf("[%s] %s %s: %v", RequestIDFrom(r.Context()), r.Method, r.URL.Path, err))

	return NewError(CodeInternal, internalMessage)
}

func codeForModel(code models.ErrorCode) Code {
	switch code {
	case models.ErrCodeBadRequest:
		return CodeBadRequest
	case models.ErrCodeUnauthorized:
		return CodeUnauthorized
	case models.ErrCodeNotFound:
		return CodeNotFound
	case models.ErrCodeConflict:
		return CodeConflict
	case models.ErrCodePayloadTooLarge:
		return CodePayloadTooLarge
	default:
		return CodeInternal
	}
}

// codeForStatus maps the HTTP status of a response written outside this package to an error code.
func codeForStatus(status int) Code {
	switch status {
	case http.StatusBadRequest:
		return CodeBadRequest
	case http.StatusUnauthorized:
		return CodeUnauthorized
	case http.StatusForbidden:
		return CodePolicyDenied
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusMethodNotAllowed:
		return CodeMethodNotAllowed
	case http.StatusConflict, http.StatusLocked:
		return CodeConflict
	case http.StatusRequestEntityTooLarge:
		return CodePayloadTooLarge
	case http.StatusUnsupportedMediaType:
		return CodeUnsupportedMediaType
	case http.StatusUnprocessableEntity:
		return CodeIncompatible
	case http.StatusServiceUnavailable:
		return CodeUnavailable
	}

	if status >= http.StatusInternalServerError {
		return CodeInternal
	}

	return CodeBadRequest
}

// send completes the envelope from the request state and writes it. A response the handler has
// already started cannot become an envelope, so it is left as it is.
func send(w http.ResponseWriter, r *http.Request, status int, env Envelope) {
	state := stateFrom(r.Context())
	env.RequestID = state.id
	env.Meta = Meta{APIVersion: APIVersion, EngineVersion: state.engineVersion, DurationMs: state.elapsedMs()}

	body, err := json.Marshal(env)
	if err != nil {
		log.Err(fmt.Sprintf("[%s] failed to encode a response: %v", state.id, err))

		status = http.StatusInternalServerError
		env = Envelope{RequestID: env.RequestID, ExitCode: ExitFailure, Error: NewError(CodeInternal, internalMessage), Meta: env.Meta}
		body, _ = json.Marshal(env)
	}

	if t, ok := w.(*translator); ok {
		t.writeEnvelope(status, body)
		return
	}

	w.Header().Set("Content-Type", jsonContentType)
	w.WriteHeader(status)

	if _, err := w.Write(body); err != nil {
		log.Dbg(fmt.Sprintf("[%s] failed to write a response: %v", state.id, err))
	}
}
