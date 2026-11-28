/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
)

// CreateOptions tunes the creation of a filesystem or a clone.
type CreateOptions struct {
	// Parents creates the missing parent datasets.
	Parents bool
	// Properties are set on the new dataset in the same command.
	Properties map[string]string
}

func (o CreateOptions) args() ([]string, error) {
	properties, err := propertyOptions(o.Properties)
	if err != nil {
		return nil, err
	}

	if o.Parents {
		return append([]string{"-p"}, properties...), nil
	}

	return properties, nil
}

// Create creates the filesystem dataset.
func (c *Client) Create(ctx context.Context, dataset string, opts CreateOptions) error {
	if err := checkNames("dataset", dataset); err != nil {
		return err
	}

	options, err := opts.args()
	if err != nil {
		return err
	}

	return c.exec(ctx, append(append([]string{"create"}, options...), dataset))
}

// Clone creates the dataset target from snapshot.
func (c *Client) Clone(ctx context.Context, snapshot, target string, opts CreateOptions) error {
	if err := checkNames("dataset", snapshot, target); err != nil {
		return err
	}

	options, err := opts.args()
	if err != nil {
		return err
	}

	return c.exec(ctx, append(append([]string{"clone"}, options...), snapshot, target))
}

// Snapshot creates snapshot with properties in one command, so it never exists without them.
func (c *Client) Snapshot(ctx context.Context, snapshot string, properties map[string]string) error {
	if err := checkNames("snapshot", snapshot); err != nil {
		return err
	}

	options, err := propertyOptions(properties)
	if err != nil {
		return err
	}

	return c.exec(ctx, append(append([]string{"snapshot"}, options...), snapshot))
}

// Set assigns properties on target in one command.
func (c *Client) Set(ctx context.Context, target string, properties map[string]string) error {
	if err := checkNames("dataset", target); err != nil {
		return err
	}

	assignments, err := propertyAssignments(properties)
	if err != nil {
		return err
	}

	if len(assignments) == 0 {
		return nil
	}

	return c.exec(ctx, append(append([]string{"set"}, assignments...), target))
}

// Inherit clears the local value of property on target, so the value of the parent applies again.
func (c *Client) Inherit(ctx context.Context, target, property string) error {
	if err := checkNames("dataset", target); err != nil {
		return err
	}

	if err := checkPropertyNames(property); err != nil {
		return err
	}

	return c.exec(ctx, []string{"inherit", property, target})
}

// DestroyScope says what a destroy removes besides its target.
type DestroyScope int

const (
	// DestroyTarget removes only the target and fails when anything depends on it.
	DestroyTarget DestroyScope = iota
	// DestroyChildren also removes the children of the target (-r).
	DestroyChildren
	// DestroyDependents also removes the children and every clone that depends on the target (-R).
	DestroyDependents
)

// Destroy removes the dataset, snapshot or bookmark name.
func (c *Client) Destroy(ctx context.Context, name string, scope DestroyScope) error {
	if err := checkNames("dataset", name); err != nil {
		return err
	}

	args := []string{"destroy"}

	switch scope {
	case DestroyChildren:
		args = append(args, "-r")
	case DestroyDependents:
		args = append(args, "-R")
	case DestroyTarget:
	}

	return c.exec(ctx, append(args, name))
}

// Rollback reverts a dataset to snapshot. With destroyNewer, snapshots and bookmarks more recent than
// snapshot are destroyed (-r); without it their presence fails the rollback.
func (c *Client) Rollback(ctx context.Context, snapshot string, destroyNewer bool) error {
	if err := checkNames("snapshot", snapshot); err != nil {
		return err
	}

	args := []string{"rollback"}
	if destroyNewer {
		args = append(args, "-r")
	}

	return c.exec(ctx, append(args, snapshot))
}

// Hold places the hold tag on snapshot.
func (c *Client) Hold(ctx context.Context, tag, snapshot string) error {
	if err := checkNames("hold tag", tag); err != nil {
		return err
	}

	if err := checkNames("snapshot", snapshot); err != nil {
		return err
	}

	return c.exec(ctx, []string{"hold", tag, snapshot})
}

// Release removes the hold tag from snapshot.
func (c *Client) Release(ctx context.Context, tag, snapshot string) error {
	if err := checkNames("hold tag", tag); err != nil {
		return err
	}

	if err := checkNames("snapshot", snapshot); err != nil {
		return err
	}

	return c.exec(ctx, []string{"release", tag, snapshot})
}

// Bookmark creates bookmark from snapshot.
func (c *Client) Bookmark(ctx context.Context, snapshot, bookmark string) error {
	if err := checkNames("snapshot", snapshot); err != nil {
		return err
	}

	if err := checkNames("bookmark", bookmark); err != nil {
		return err
	}

	return c.exec(ctx, []string{"bookmark", snapshot, bookmark})
}
