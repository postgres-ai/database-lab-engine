/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"slices"
	"strings"
	"sync/atomic"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
)

// the layout of dmu_replay_record_t in include/sys/zfs_ioctl.h of OpenZFS. every record has the
// same size, and some are followed by a payload.
const (
	streamRecordLen = 312

	// beginGUIDPos and beginNamePos are drr_toguid and drr_toname of a begin record.
	beginGUIDPos = 40
	beginNamePos = 56

	objectBonusLenPos      = 28
	objectRawBonusLenPos   = 36
	writeLogicalSizePos    = 32
	writeCompressionPos    = 50
	writeCompressedSizePos = 96
	spillLengthPos         = 16
	spillCompressedSizePos = 40
	embeddedSizePos        = 52

	// maxRecordPayload is SPA_MAXBLOCKSIZE, the largest payload of a record. zfs receive keeps some
	// sizes in 32 bits, so a larger one would be read differently here and there.
	maxRecordPayload = 1 << 24

	// payloadAlignment is what zfs pads a bonus buffer and an embedded block to.
	payloadAlignment = 8
)

// record types of a send stream. DRR_WRITE_BYREF belongs to dedup streams, which zfs refuses.
const (
	recordBegin         uint32 = 0
	recordObject        uint32 = 1
	recordFreeObjects   uint32 = 2
	recordWrite         uint32 = 3
	recordFree          uint32 = 4
	recordEnd           uint32 = 5
	recordSpill         uint32 = 7
	recordWriteEmbedded uint32 = 8
	recordObjectRange   uint32 = 9
	recordRedact        uint32 = 10
)

var errPackageCutShort = errors.New("the stream package is cut short")

// partialStateMessage is part of what zfs receive says when an earlier receive left state to resume.
const partialStateMessage = "partially-complete state"

// streamPackage reads the package of zfs send -I one stream at a time. zfs receive runs once for
// each stream and never reads the package: after a stream it fails or skips, it can go on from the
// middle of a record, and inside a package it would take payload bytes for further streams, another
// package among them.
type streamPackage struct {
	in      io.Reader
	order   binary.ByteOrder // of the package header
	record  []byte           // the record being read
	started bool             // the end record of the package header has been read
	refusal atomic.Pointer[error]
}

// newStreamPackage reads a package whose begin record is already taken from in.
func newStreamPackage(in io.Reader, order binary.ByteOrder) *streamPackage {
	return &streamPackage{in: in, order: order, record: make([]byte, streamRecordLen)}
}

// nextStream returns the stream of the next snapshot, and io.EOF at the end of the package. The
// stream returned before must have been read to its end.
func (p *streamPackage) nextStream() (*packageStream, error) {
	if !p.started {
		if err := p.readRecord(); err != nil {
			return nil, err
		}

		if p.order.Uint32(p.record) != recordEnd {
			return nil, p.refuse(errors.New("the package header is not closed"))
		}

		p.started = true
	}

	if err := p.readRecord(); err != nil {
		return nil, err
	}

	// zfs receive takes an end record of either byte order as the end of the package.
	if recordType := p.order.Uint32(p.record); recordType == recordEnd || bits.ReverseBytes32(recordType) == recordEnd {
		return nil, io.EOF
	}

	return p.openStream()
}

// readRecord reads a record between the streams, where the input must not end.
func (p *streamPackage) readRecord() error {
	_, err := readFull(p.in, p.record)

	// io.EOF stands for the end of the package only.
	if errors.Is(err, io.EOF) {
		return errPackageCutShort
	}

	if err != nil {
		return fmt.Errorf("%w: %w", errPackageCutShort, err)
	}

	return nil
}

// openStream checks the begin record of a stream and returns a reader of that stream.
func (p *streamPackage) openStream() (*packageStream, error) {
	order, ok := streamByteOrder(p.record)
	if !ok || order.Uint32(p.record) != recordBegin {
		return nil, p.refuse(errors.New("a stream of the package does not start with a begin record"))
	}

	if streamHeaderType(p.record, order) != streamSubstream {
		return nil, p.refuse(errors.New("the package carries another package"))
	}

	payload := order.Uint32(p.record[streamPayloadLenPos:])
	if payload > maxRecordPayload {
		return nil, p.refuse(fmt.Errorf("a begin payload of %d bytes is too large", payload))
	}

	return &packageStream{pkg: p, order: order, begin: slices.Clone(p.record), pending: p.record, payload: int64(payload)}, nil
}

func (p *streamPackage) refuse(reason error) error {
	refusal := fmt.Errorf("%w: %w", ErrReplicationStream, reason)
	p.refusal.Store(&refusal)

	return refusal
}

// refused returns why the package was refused, or nil. It is safe to call while a stream is read.
func (p *streamPackage) refused() error {
	if err := p.refusal.Load(); err != nil {
		return *err
	}

	return nil
}

// packageStream is one stream of a package, read from its begin record to its end record. It stops
// before a record of an unknown type or size, which would leave the end of the stream unknown.
type packageStream struct {
	pkg     *streamPackage
	order   binary.ByteOrder
	begin   []byte // the begin record of the stream
	pending []byte // bytes of the current record not yet returned
	payload int64  // payload bytes of the current record not yet returned
	ended   bool   // the end record has been read
	err     error  // ends every later Read
}

// Read implements io.Reader.
func (s *packageStream) Read(buf []byte) (int, error) {
	if len(s.pending) == 0 && s.payload == 0 && s.err == nil {
		s.nextRecord()
	}

	if len(s.pending) > 0 {
		n := copy(buf, s.pending)
		s.pending = s.pending[n:]

		return n, nil
	}

	if s.err != nil {
		return 0, s.err
	}

	n, err := s.pkg.in.Read(buf[:min(int64(len(buf)), s.payload)])
	s.payload -= int64(n)
	s.err = err

	return n, err
}

func (s *packageStream) nextRecord() {
	if s.ended {
		s.err = io.EOF
		return
	}

	n, err := readFull(s.pkg.in, s.pkg.record)
	if err != nil {
		// a record that is cut short is passed on for zfs receive to report.
		s.pending, s.err = s.pkg.record[:n], err
		return
	}

	recordType := s.order.Uint32(s.pkg.record)
	if recordType == recordEnd {
		s.pending, s.ended = s.pkg.record, true
		return
	}

	payload, err := payloadLen(s.order, recordType, s.pkg.record)
	if err != nil {
		s.err = s.pkg.refuse(err)
		return
	}

	s.pending, s.payload = s.pkg.record, payload
}

// finish reads what zfs receive left of the stream: it exits early when it skips a snapshot it has.
func (s *packageStream) finish() error {
	if _, err := io.Copy(io.Discard, s); err != nil {
		return err
	}

	if !s.ended {
		return errPackageCutShort
	}

	return nil
}

// receivePackage runs zfs receive once for every stream of a package and stops at the first failure.
// The result counts the bytes of all streams.
func (c *Client) receivePackage(ctx context.Context, opts ReceiveOptions, pkg *streamPackage, progress Progress) (
	*runners.StreamResult, error) {
	total := &runners.StreamResult{}

	args, err := opts.Args()
	if err != nil {
		return total, err
	}

	for received := 0; ; received++ {
		stream, err := pkg.nextStream()
		if errors.Is(err, io.EOF) && received > 0 {
			return total, nil
		}

		if errors.Is(err, io.EOF) {
			return total, errors.New("the stream package holds no stream")
		}

		if err != nil {
			return total, err
		}

		done := total.BytesIn
		options := runners.StreamOptions{Stdin: stream, ProgressInterval: progress.Interval}

		if progress.OnProgress != nil {
			options.OnProgress = func(n int64) { progress.OnProgress(done + n) }
		}

		res, err := c.stream(ctx, zfsBinary, args, options)
		if res != nil {
			total.BytesIn, total.Stderr = done+res.BytesIn, res.Stderr
		}

		// zfs receive only sees a stream that ends early, so the refusal is the reason to report.
		if refusal := pkg.refused(); refusal != nil {
			// a state that zfs would not receive over was there before, and is not ours to discard.
			if res != nil && strings.Contains(res.Stderr, partialStateMessage) {
				return total, refusal
			}

			return total, c.dropRefusedState(ctx, opts, refusal)
		}

		if err != nil {
			return total, err
		}

		if err := stream.finish(); err != nil {
			return total, err
		}

		if err := c.confirmReceived(ctx, opts.Target, stream.begin); err != nil {
			return total, err
		}
	}
}

// dropRefusedState discards what zfs receive -s kept of a stream that was cut off as it was refused,
// so that nothing of it can be resumed and the next receive is not blocked by it.
func (c *Client) dropRefusedState(ctx context.Context, opts ReceiveOptions, refusal error) error {
	if !opts.Resumable {
		return refusal
	}

	err := c.AbortReceive(context.WithoutCancel(ctx), opts.Target)
	if err == nil || errors.Is(err, ErrNoResumableReceive) || errors.Is(err, ErrNotFound) {
		return refusal
	}

	return fmt.Errorf("%w; failed to discard the partial receive: %w", refusal, err)
}

// payloadLen returns the length of the payload of a record inside a stream, by the rules of zfs receive.
func payloadLen(order binary.ByteOrder, recordType uint32, record []byte) (int64, error) {
	var size uint64

	switch recordType {
	case recordFreeObjects, recordFree, recordObjectRange, recordRedact:
		return 0, nil

	case recordObject:
		size = uint64(order.Uint32(record[objectRawBonusLenPos:]))
		if size == 0 {
			size = alignPayload(uint64(order.Uint32(record[objectBonusLenPos:])))
		}

	case recordWrite:
		size = order.Uint64(record[writeLogicalSizePos:])
		if record[writeCompressionPos] != 0 {
			size = order.Uint64(record[writeCompressedSizePos:])
		}

	case recordSpill:
		size = order.Uint64(record[spillCompressedSizePos:])
		if size == 0 {
			size = order.Uint64(record[spillLengthPos:])
		}

	case recordWriteEmbedded:
		size = alignPayload(uint64(order.Uint32(record[embeddedSizePos:])))

	default:
		return 0, fmt.Errorf("unexpected record type %d", recordType)
	}

	if size > maxRecordPayload {
		return 0, fmt.Errorf("a record payload of %d bytes is too large", size)
	}

	return int64(size), nil
}

func alignPayload(n uint64) uint64 {
	return (n + payloadAlignment - 1) &^ (payloadAlignment - 1)
}

// readFull fills buf and returns the error of in as it is, so a cut connection is not taken for the
// end of the input.
func readFull(in io.Reader, buf []byte) (int, error) {
	n := 0

	for n < len(buf) {
		read, err := in.Read(buf[n:])
		n += read

		if err != nil && n < len(buf) {
			return n, err
		}
	}

	return n, nil
}
