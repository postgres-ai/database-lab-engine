/*
Provision wrapper

2019-2020 © Postgres.ai
*/

// Package provision provides an interface to provision Database Lab clones.
package provision

import (
	stderrors "errors"
)

// NoRoomError defines a specific error type.
type NoRoomError struct {
	msg string
}

// NewNoRoomError instances a new NoRoomError.
func NewNoRoomError(errorMessage string) error {
	return &NoRoomError{msg: errorMessage}
}

func (e *NoRoomError) Error() string {
	return e.msg
}

// CloneIntactError marks a failure returned before an operation could modify the clone it was
// asked to work on: the clone's container and dataset are left as they were, and its session may
// still be running. A caller reporting such a failure must not treat the clone as dead.
type CloneIntactError struct {
	cause error
}

// NewCloneIntactError wraps err to mark that the operation failed without touching the clone.
func NewCloneIntactError(err error) error {
	return &CloneIntactError{cause: err}
}

// Error returns the message of the wrapped error.
func (e *CloneIntactError) Error() string {
	return e.cause.Error()
}

// Cause exposes the wrapped error to github.com/pkg/errors, so errors.Cause keeps unwrapping to
// the original failure.
func (e *CloneIntactError) Cause() error {
	return e.cause
}

// Unwrap exposes the wrapped error to the standard errors package, so errors.Is and errors.As
// work through it.
func (e *CloneIntactError) Unwrap() error {
	return e.cause
}

// IsCloneIntact reports whether err means an operation failed without modifying the clone.
func IsCloneIntact(err error) bool {
	var intactErr *CloneIntactError

	return stderrors.As(err, &intactErr)
}
