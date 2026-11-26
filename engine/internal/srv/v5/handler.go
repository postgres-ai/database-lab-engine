/*
2026 © Postgres.ai
*/

package v5

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

// HandlerFunc serves one endpoint. It returns the data of a success envelope or an error; it never
// writes the response itself, so no endpoint can break the contract. Return a *Result to answer
// with a status other than 200.
type HandlerFunc func(r *http.Request) (any, error)

// Result is a success value with an explicit HTTP status.
type Result struct {
	Status int
	Data   any
}

// Created wraps the data of a newly created object into a 201 result.
func Created(data any) *Result {
	return &Result{Status: http.StatusCreated, Data: data}
}

// Accepted wraps the data of a started asynchronous operation into a 202 result.
func Accepted(data any) *Result {
	return &Result{Status: http.StatusAccepted, Data: data}
}

// Handle adapts a HandlerFunc to net/http.
func Handle(fn HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fn(r)
		if err != nil {
			WriteError(w, r, err)
			return
		}

		if res, ok := data.(*Result); ok && res != nil {
			Write(w, r, res.Status, res.Data)
			return
		}

		Write(w, r, http.StatusOK, data)
	}
}

// Decode reads the request body into v. It accepts exactly one JSON value and refuses unknown
// fields, so a misspelled option fails the request and is never ignored. A decode error names the
// field and the expected type only; the body may hold a credential and is never echoed.
func Decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		return decodeError(err)
	}

	_, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return nil
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return err
	}

	return NewError(CodeBadRequest, "request body must hold exactly one JSON value")
}

func decodeError(err error) error {
	var (
		maxBytesErr *http.MaxBytesError
		typeErr     *json.UnmarshalTypeError
		syntaxErr   *json.SyntaxError
	)

	switch {
	case errors.As(err, &maxBytesErr):
		return err
	case errors.Is(err, io.EOF):
		return NewError(CodeBadRequest, "request body is empty; send a JSON object")
	case errors.As(err, &typeErr):
		return Errorf(CodeBadRequest, "field %q must be of type %s", typeErr.Field, typeErr.Type).
			WithDetail("field", typeErr.Field)
	case errors.As(err, &syntaxErr):
		return Errorf(CodeBadRequest, "request body is not valid JSON at offset %d", syntaxErr.Offset)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return NewError(CodeBadRequest, "request body is truncated JSON")
	}

	// the decoder reports an unknown field as a plain error that names only the field.
	if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return Errorf(CodeBadRequest, "unknown field %s", field).WithDetail("field", strings.Trim(field, `"`))
	}

	return NewError(CodeBadRequest, "request body is not valid JSON")
}

// isJSON reports whether a Content-Type header names JSON.
func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}

	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}
