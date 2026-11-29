/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

// Progress reports how much of a send or receive stream went through.
type Progress struct {
	// OnProgress is called with the cumulative number of transferred bytes.
	OnProgress runners.ProgressFunc
	// Interval is the number of bytes between two calls.
	Interval int64
}

// SendOptions describes a zfs send stream.
type SendOptions struct {
	// ResumeToken continues an interrupted stream. When set, every other field is ignored:
	// the token already encodes what is sent.
	ResumeToken string
	// Snapshot is the snapshot to send.
	Snapshot string
	// From makes the stream incremental, starting at this snapshot or bookmark.
	From string
	// SkipIntermediates leaves the snapshots between From and Snapshot out of an incremental stream.
	SkipIntermediates bool
	// Compressed keeps compressed blocks compressed in the stream.
	Compressed bool
}

// Args returns the argument vector of the send command.
func (o SendOptions) Args() ([]string, error) {
	if o.ResumeToken != "" {
		if err := checkNames("resume token", o.ResumeToken); err != nil {
			return nil, err
		}

		return []string{"send", "-t", o.ResumeToken}, nil
	}

	if err := checkNames("snapshot", o.Snapshot); err != nil {
		return nil, err
	}

	args := []string{"send"}

	if o.Compressed {
		args = append(args, "-c")
	}

	if o.From != "" {
		if err := checkNames("snapshot", o.From); err != nil {
			return nil, err
		}

		args = append(args, incrementalFlag(o.SkipIntermediates), o.From)
	}

	return append(args, o.Snapshot), nil
}

func incrementalFlag(skipIntermediates bool) string {
	if skipIntermediates {
		return "-i"
	}

	return "-I"
}

// ReceiveOptions describes a zfs receive.
type ReceiveOptions struct {
	// Target is the dataset that receives the stream.
	Target string
	// Resumable keeps the state of an interrupted receive, so it can continue from receive_resume_token.
	Resumable bool
	// NoMount leaves the received filesystem unmounted.
	NoMount bool
	// Force rolls the target back to its most recent snapshot before receiving.
	Force bool
	// ExcludeProperties are the properties of the stream that are not applied to the target.
	ExcludeProperties []string
}

// Args returns the argument vector of the receive command.
func (o ReceiveOptions) Args() ([]string, error) {
	if err := checkNames("dataset", o.Target); err != nil {
		return nil, err
	}

	if err := checkPropertyNames(o.ExcludeProperties...); err != nil {
		return nil, err
	}

	args := []string{"receive"}

	if o.Resumable {
		args = append(args, "-s")
	}

	if o.NoMount {
		args = append(args, "-u")
	}

	if o.Force {
		args = append(args, "-F")
	}

	for _, property := range o.ExcludeProperties {
		args = append(args, "-x", property)
	}

	return append(args, o.Target), nil
}

// Send writes a zfs send stream to out without buffering it. The result reports the bytes written, also on failure.
func (c *Client) Send(ctx context.Context, opts SendOptions, out io.Writer, progress Progress) (*runners.StreamResult, error) {
	args, err := opts.Args()
	if err != nil {
		return nil, err
	}

	if out == nil {
		return nil, fmt.Errorf("zfs send needs a stream to write to")
	}

	return c.stream(ctx, zfsBinary, args, runners.StreamOptions{
		Stdout:           out,
		OnProgress:       progress.OnProgress,
		ProgressInterval: progress.Interval,
	})
}

// Receive feeds in to zfs receive without buffering it. The result reports the bytes read, also on failure.
// A replication stream is refused before zfs receive starts. The package of zfs send -I runs zfs receive
// once for each of its streams, so a package found inside it is refused after the streams before it.
// A receive that zfs reports as done although the target lacks the snapshot of the stream fails.
func (c *Client) Receive(ctx context.Context, opts ReceiveOptions, in io.Reader, progress Progress) (*runners.StreamResult, error) {
	args, err := opts.Args()
	if err != nil {
		return nil, err
	}

	if in == nil {
		return nil, fmt.Errorf("zfs receive needs a stream to read from")
	}

	stream, err := rejectReplicationStream(in)
	if err != nil {
		return nil, err
	}

	if stream.pkg != nil {
		return c.receivePackage(ctx, opts, stream.pkg, progress)
	}

	res, err := c.stream(ctx, zfsBinary, args, runners.StreamOptions{
		Stdin:            stream.single,
		OnProgress:       progress.OnProgress,
		ProgressInterval: progress.Interval,
	})
	if err != nil || stream.begin == nil {
		return res, err
	}

	return res, c.confirmReceived(ctx, opts.Target, stream.begin)
}

// confirmReceived fails unless target holds the snapshot that the begin record names. zfs receive
// succeeds without applying a stream it skips because target has another snapshot with its guid.
// Input that is not a send stream, and a target that names the snapshot itself, are not checked.
func (c *Client) confirmReceived(ctx context.Context, target string, begin []byte) error {
	order, ok := streamByteOrder(begin)
	if !ok || strings.Contains(target, snapshotSeparator) {
		return nil
	}

	name, _, _ := bytes.Cut(begin[beginNamePos:], []byte{0})
	_, short, _ := bytes.Cut(name, []byte(snapshotSeparator))
	snapshot := target + snapshotSeparator + string(short)

	guid, err := c.GetValue(ctx, snapshot, guidProperty)
	if err != nil {
		return fmt.Errorf("zfs receive reported success, but %s cannot be read: %w", snapshot, err)
	}

	if guid != strconv.FormatUint(order.Uint64(begin[beginGUIDPos:]), 10) {
		return fmt.Errorf("zfs receive reported success, but %s is not the snapshot of the stream", snapshot)
	}

	return nil
}

// AbortReceive discards a partial resumable receive state on target via `zfs receive -A <target>`.
func (c *Client) AbortReceive(ctx context.Context, target string) error {
	if err := checkNames("dataset", target); err != nil {
		return err
	}

	return c.exec(ctx, []string{"receive", "-A", target})
}
