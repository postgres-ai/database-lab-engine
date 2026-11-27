/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	healthProperty = "health"

	// holdColumns is the number of columns zfs holds prints: snapshot, tag and creation time.
	holdColumns = 3
)

// Hold is a user hold on a snapshot.
type Hold struct {
	Snapshot  string
	Tag       string
	CreatedAt time.Time
}

// Holds lists the holds on the given snapshots. Snapshots without holds contribute nothing.
func (c *Client) Holds(ctx context.Context, snapshots ...string) ([]Hold, error) {
	if len(snapshots) == 0 {
		return nil, nil
	}

	if err := checkNames("snapshot", snapshots...); err != nil {
		return nil, err
	}

	out, err := c.query(ctx, append([]string{"holds", "-H", "-p"}, snapshots...))
	if err != nil {
		return nil, err
	}

	rows, err := splitLines(out, holdColumns)
	if err != nil {
		return nil, err
	}

	holds := make([]Hold, 0, len(rows))

	for _, fields := range rows {
		seconds, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected zfs output: hold time %q of %s", fields[2], fields[0])
		}

		holds = append(holds, Hold{Snapshot: fields[0], Tag: fields[1], CreatedAt: time.Unix(seconds, 0).UTC()})
	}

	return holds, nil
}

// Version returns the output of zfs version: the userland and the kernel module versions, one per line.
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.query(ctx, []string{"version"})
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(out), nil
}

// PoolGet runs zpool get and returns the requested properties of the pool. Numeric values are exact (-p).
func (c *Client) PoolGet(ctx context.Context, pool string, properties ...string) ([]Property, error) {
	if len(properties) == 0 {
		return nil, fmt.Errorf("zpool get needs at least one property")
	}

	if err := checkNames("pool", pool); err != nil {
		return nil, err
	}

	if err := checkPropertyNames(properties...); err != nil {
		return nil, err
	}

	args := []string{"get", "-H", "-p", "-o", strings.Join(getColumns, listSeparator), strings.Join(properties, listSeparator), pool}

	out, err := c.run(ctx, zpoolBinary, args, false)
	if err != nil {
		return nil, err
	}

	return parseProperties(out)
}

// PoolHealth returns the health of the pool, such as ONLINE or DEGRADED.
func (c *Client) PoolHealth(ctx context.Context, pool string) (string, error) {
	properties, err := c.PoolGet(ctx, pool, healthProperty)
	if err != nil {
		return "", err
	}

	if len(properties) != 1 {
		return "", fmt.Errorf("zpool get returned %d values for the health of %s, expected one", len(properties), pool)
	}

	return properties[0].Raw, nil
}

// PoolImport imports the pool without mounting its filesystems, also when it looks in use by another system.
func (c *Client) PoolImport(ctx context.Context, pool string) error {
	if err := checkNames("pool", pool); err != nil {
		return err
	}

	_, err := c.run(ctx, zpoolBinary, []string{"import", "-f", "-N", pool}, true)

	return err
}

// MountAll mounts every filesystem of the imported pools that is not mounted yet.
func (c *Client) MountAll(ctx context.Context) error {
	return c.exec(ctx, []string{"mount", "-a"})
}
