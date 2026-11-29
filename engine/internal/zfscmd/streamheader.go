/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
)

const (
	// streamHeaderLen covers the start of the begin record of a send stream: the record type and
	// payload length (two 32-bit words), then the magic and the version info (two 64-bit words).
	streamHeaderLen     = 24
	streamPayloadLenPos = 4
	streamMagicPos      = 8
	streamInfoPos       = 16

	// streamMagic is DMU_BACKUP_MAGIC, which opens every send stream in the sender's byte order.
	streamMagic uint64 = 0x2F5bacbac

	// streamHeaderTypeMask selects the header type from the version info: streamSubstream is
	// DMU_SUBSTREAM, the stream of one snapshot, and streamCompound is DMU_COMPOUNDSTREAM.
	// OpenZFS emits a compound header both for single-dataset incremental streams with
	// intermediaries (zfs send -I, drr_payloadlen == 0, no nvlist package) and for
	// replication/properties/holds packages (zfs send -R, -p, -h, drr_payloadlen > 0).
	streamHeaderTypeMask uint64 = 0x3
	streamSubstream      uint64 = 0x1
	streamCompound       uint64 = 0x2
)

// ErrReplicationStream reports a send stream that carries a package of datasets and properties.
// Received with force, such a stream destroys the snapshots and datasets its sender does not have.
var ErrReplicationStream = errors.New("replication streams (zfs send -R, -p or -h) are not accepted")

// incomingStream is a stream accepted for zfs receive: either a single one, or a package to be
// received one stream at a time.
type incomingStream struct {
	single io.Reader
	begin  []byte // the begin record of a single stream, when it is whole
	pkg    *streamPackage
}

// rejectReplicationStream reads the begin record of a send stream and refuses a replication
// package (DMU_COMPOUNDSTREAM with a non-empty nvlist payload). A single-snapshot stream passes
// through unchanged from its first byte: zfs receive reads one such stream and stops. The package
// of zfs send -I is returned as a streamPackage, because zfs receive takes another package inside
// it. Input that is not a send stream is passed on unchanged, for zfs receive to reject.
func rejectReplicationStream(in io.Reader) (incomingStream, error) {
	record := make([]byte, streamRecordLen)

	n, err := readFull(in, record)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return incomingStream{}, err
	}

	if n >= streamHeaderLen && isReplicationStreamHeader(record) {
		return incomingStream{}, ErrReplicationStream
	}

	// zfs receive rejects a record that is cut short. nothing more is read from an input that ended,
	// so that the rest of a package cannot follow unchecked.
	if n < streamRecordLen {
		return incomingStream{single: bytes.NewReader(record[:n])}, nil
	}

	order, ok := streamByteOrder(record)
	if ok && streamHeaderType(record, order) == streamCompound {
		return incomingStream{pkg: newStreamPackage(in, order)}, nil
	}

	return incomingStream{single: io.MultiReader(bytes.NewReader(record), in), begin: record}, nil
}

func isReplicationStreamHeader(header []byte) bool {
	order, ok := streamByteOrder(header)
	if !ok || streamHeaderType(header, order) != streamCompound {
		return false
	}

	return order.Uint32(header[streamPayloadLenPos:]) != 0
}

// streamByteOrder returns the byte order of a begin record, and false for anything else.
func streamByteOrder(header []byte) (binary.ByteOrder, bool) {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		if order.Uint64(header[streamMagicPos:]) == streamMagic {
			return order, true
		}
	}

	return nil, false
}

func streamHeaderType(header []byte, order binary.ByteOrder) uint64 {
	return order.Uint64(header[streamInfoPos:]) & streamHeaderTypeMask
}
