/*
2019 © Postgres.ai
*/

// Package api contains helpers to work with HTTP requests and responses.
package api

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// SendError sends a server error.
func SendError(w http.ResponseWriter, r *http.Request, err error) {
	log.Err(errDetailsMsg(r, err))

	responseErr, ok := asModelError(err)
	if !ok {
		responseErr = models.Error{
			Code:    models.ErrCodeInternal,
			Message: errors.Cause(err).Error(),
		}
	}

	_ = WriteJSON(w, toStatusCode(responseErr), responseErr)
}

// asModelError finds the *models.Error produced by models.New anywhere in the error chain.
func asModelError(err error) (models.Error, bool) {
	var modelErr *models.Error
	if !errors.As(err, &modelErr) {
		return models.Error{}, false
	}

	return *modelErr, true
}

// SendBadRequestError sends a bad request error.
func SendBadRequestError(w http.ResponseWriter, r *http.Request, message string) {
	SendError(w, r, models.New(models.ErrCodeBadRequest, message))
}

// SendDecodeError reports a request body ReadJSON could not decode: 413 when the body exceeded
// MaxRequestBodyBytes, 400 otherwise.
func SendDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrBodyTooLarge) {
		SendError(w, r, models.New(models.ErrCodePayloadTooLarge, err.Error()))
		return
	}

	SendBadRequestError(w, r, err.Error())
}

// SendUnauthorizedError sends an unauthorized request error.
func SendUnauthorizedError(w http.ResponseWriter, r *http.Request) {
	SendError(w, r, models.New(models.ErrCodeUnauthorized, "Check your verification token."))
}

// SendAdminUnauthorizedError sends an unauthorized error for the admin routes, which accept only
// the instance verification token.
func SendAdminUnauthorizedError(w http.ResponseWriter, r *http.Request) {
	SendError(w, r, models.New(models.ErrCodeUnauthorized,
		"Admin routes require the instance verification token; personal tokens are not accepted."))
}

// SendNotFoundError sends a not found error.
func SendNotFoundError(w http.ResponseWriter, r *http.Request) {
	SendError(w, r, models.New(models.ErrCodeNotFound, "Requested object does not exist. Specify your request."))
}

// errDetailsMsg formats details of an error message.
func errDetailsMsg(r *http.Request, err error) string {
	queryString := r.URL.String()
	if queryUnescape, e := url.QueryUnescape(queryString); e == nil {
		queryString = queryUnescape
	}

	return fmt.Sprintf("[ERROR] - %s %s - %v", r.Method, queryString, err)
}

// toStatusCode converts an error to an HTTP status code.
func toStatusCode(err models.Error) int {
	switch err.Code {
	case models.ErrCodeBadRequest:
		return http.StatusBadRequest

	case models.ErrCodeUnauthorized:
		return http.StatusUnauthorized

	case models.ErrCodeForbidden:
		return http.StatusForbidden

	case models.ErrCodeNotFound:
		return http.StatusNotFound

	case models.ErrCodeConflict:
		return http.StatusConflict

	case models.ErrCodePayloadTooLarge:
		return http.StatusRequestEntityTooLarge

	case models.ErrCodeInternal:
		return http.StatusInternalServerError

	default:
		return http.StatusInternalServerError
	}
}
