/*
2026 © Postgres.ai
*/

// Package zfscmd runs zfs commands without a shell and turns their output and failures into typed values.
package zfscmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

const (
	zfsBinary   = "zfs"
	zpoolBinary = "zpool"

	// localeEnv pins the message language: failures are classified by the text zfs prints.
	localeEnv = "LC_ALL=C"

	optionPrefix = "-"

	// snapshotSeparator parts the dataset of a snapshot name from the snapshot itself.
	snapshotSeparator = "@"

	// guidProperty identifies a snapshot wherever a send stream takes it.
	guidProperty = "guid"

	// propertyNameBreakers are the characters that would end a property name inside the argument it is placed in.
	propertyNameBreakers = "=,\t\n "

	// propertyValueBreakers are the characters that would split a value across fields or lines when zfs prints it.
	propertyValueBreakers = "\t\n\r"
)

var errNoRunner = errors.New("zfs command runner is not configured")

// Client runs zfs commands through a StreamRunner. Arguments are passed as an argument vector, so
// dataset names and property values reach zfs as data and are never interpreted by a shell.
type Client struct {
	runner runners.StreamRunner
}

// New creates a Client. A nil runner is accepted and makes every command fail with a descriptive error.
func New(runner runners.StreamRunner) *Client {
	return &Client{runner: runner}
}

// query runs a read-only zfs command and returns its standard output unmodified.
func (c *Client) query(ctx context.Context, args []string) (string, error) {
	return c.run(ctx, zfsBinary, args, false)
}

// exec runs a zfs command that changes pool state and logs it.
func (c *Client) exec(ctx context.Context, args []string) error {
	_, err := c.run(ctx, zfsBinary, args, true)

	return err
}

func (c *Client) run(ctx context.Context, command string, args []string, logsEnabled bool) (string, error) {
	var stdout bytes.Buffer

	if _, err := c.stream(ctx, command, args, runners.StreamOptions{Stdout: &stdout, LogsEnabled: logsEnabled}); err != nil {
		return "", err
	}

	return stdout.String(), nil
}

// stream runs a command with the given pipes under the pinned locale. The result is returned
// with a failure as well, because it carries the number of bytes that went through before it.
func (c *Client) stream(ctx context.Context, command string, args []string, opts runners.StreamOptions) (*runners.StreamResult, error) {
	if c == nil || c.runner == nil {
		return nil, errNoRunner
	}

	opts.Env = []string{localeEnv}

	res, err := c.runner.RunStream(ctx, command, args, opts)
	if err != nil {
		stderr := ""
		if res != nil {
			stderr = res.Stderr
		}

		return res, newError(command, args, stderr, err)
	}

	return res, nil
}

// checkNames rejects names that zfs would read as something other than a name: an empty argument
// or one that starts with the option prefix.
func checkNames(kind string, names ...string) error {
	for _, name := range names {
		if name == "" {
			return fmt.Errorf("empty zfs %s name", kind)
		}

		if strings.HasPrefix(name, optionPrefix) {
			return fmt.Errorf("invalid zfs %s name %q: must not start with %q", kind, name, optionPrefix)
		}
	}

	return nil
}

// checkPropertyNames rejects property names that would change the meaning of the argument they are placed in.
func checkPropertyNames(names ...string) error {
	if err := checkNames("property", names...); err != nil {
		return err
	}

	for _, name := range names {
		if strings.ContainsAny(name, propertyNameBreakers) {
			return fmt.Errorf("invalid zfs property name %q", name)
		}
	}

	return nil
}

// propertyAssignments renders properties as "name=value" arguments in name order, so a command is reproducible.
func propertyAssignments(properties map[string]string) ([]string, error) {
	names := make([]string, 0, len(properties))

	for name := range properties {
		names = append(names, name)
	}

	if err := checkPropertyNames(names...); err != nil {
		return nil, err
	}

	sort.Strings(names)

	assignments := make([]string, 0, len(names))

	for _, name := range names {
		if strings.ContainsAny(properties[name], propertyValueBreakers) {
			return nil, fmt.Errorf("value of zfs property %s contains a tab or a line break", name)
		}

		assignments = append(assignments, name+"="+properties[name])
	}

	return assignments, nil
}

// propertyOptions renders properties as "-o name=value" option pairs in name order.
func propertyOptions(properties map[string]string) ([]string, error) {
	assignments, err := propertyAssignments(properties)
	if err != nil {
		return nil, err
	}

	var options []string

	for _, assignment := range assignments {
		options = append(options, "-o", assignment)
	}

	return options, nil
}
