/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrNotFound reports a dataset, snapshot, bookmark or pool that does not exist.
	ErrNotFound = errors.New("zfs dataset does not exist")

	// ErrHoldExists reports a hold tag that is already present on the snapshot.
	ErrHoldExists = errors.New("zfs hold tag already exists")

	// ErrHoldNotFound reports a release of a hold tag that is not present on the snapshot.
	ErrHoldNotFound = errors.New("zfs hold tag does not exist")

	// ErrBookmarkExists reports an attempt to create a bookmark whose name is taken.
	ErrBookmarkExists = errors.New("zfs bookmark already exists")

	// ErrNoResumableReceive reports a receive -A on a dataset with no partial resumable receive state.
	ErrNoResumableReceive = errors.New("zfs dataset has no resumable receive state")
)

// failureKinds maps fragments of zfs diagnostics to the failure they describe. The first match wins,
// so a specific fragment must precede a more general one; a nil kind stops the search without a match.
var failureKinds = []struct {
	fragment string
	kind     error
}{
	{fragment: "tag already exists", kind: ErrHoldExists},
	{fragment: "no such tag", kind: ErrHoldNotFound},
	{fragment: "redaction bookmark", kind: nil},
	{fragment: "bookmark exists", kind: ErrBookmarkExists},
	{fragment: "does not have any resumable receive state", kind: ErrNoResumableReceive},
	{fragment: "does not have resumable receive state", kind: ErrNoResumableReceive},
	{fragment: "dataset does not exist", kind: ErrNotFound},
	{fragment: "no such pool", kind: ErrNotFound},
	{fragment: "could not find any snapshots to destroy", kind: ErrNotFound},
}

// Error describes a failed zfs or zpool command. errors.Is matches it against the Err* values of this package
// when the diagnostics identify the failure, and errors.As gives access to the diagnostics.
type Error struct {
	// Command is the binary that failed: zfs or zpool.
	Command string
	// Args is the argument vector the command ran with.
	Args []string
	// Stderr is what zfs printed to standard error.
	Stderr string

	kind  error
	cause error
}

func newError(command string, args []string, stderr string, cause error) *Error {
	return &Error{Command: command, Args: args, Stderr: strings.TrimSpace(stderr), kind: classify(stderr), cause: cause}
}

// Error returns the failed subcommand with the diagnostics zfs printed.
func (e *Error) Error() string {
	subcommand := ""
	if len(e.Args) > 0 {
		subcommand = " " + e.Args[0]
	}

	if e.Stderr != "" {
		return fmt.Sprintf("%s%s failed: %s", e.Command, subcommand, e.Stderr)
	}

	return fmt.Sprintf("%s%s failed: %v", e.Command, subcommand, e.cause)
}

// Unwrap returns the classified failure, if any, and the runner error.
func (e *Error) Unwrap() []error {
	var wrapped []error

	if e.kind != nil {
		wrapped = append(wrapped, e.kind)
	}

	if e.cause != nil {
		wrapped = append(wrapped, e.cause)
	}

	return wrapped
}

// classify returns the failure the diagnostics describe, or nil when they are not recognized.
func classify(stderr string) error {
	text := strings.ToLower(stderr)

	for _, failure := range failureKinds {
		if strings.Contains(text, failure.fragment) {
			return failure.kind
		}
	}

	return nil
}
