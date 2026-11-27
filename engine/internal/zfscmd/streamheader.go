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
	streamHeaderLen = 24
	streamMagicPos  = 8
	streamInfoPos   = 16

	// streamMagic is DMU_BACKUP_MAGIC, which opens every send stream in the sender's byte order.
	streamMagic uint64 = 0x2F5bacbac

	// streamHeaderTypeMask selects the header type from the version info; streamCompound is
	// DMU_COMPOUNDSTREAM, the package that zfs send -R, -p and -h produce.
	streamHeaderTypeMask uint64 = 0x3
	streamCompound       uint64 = 0x2
)

// ErrReplicationStream reports a send stream that carries a package of datasets and properties.
// Received with force, such a stream destroys the snapshots and datasets its sender does not have.
var ErrReplicationStream = errors.New("replication streams (zfs send -R, -p or -h) are not accepted")

// rejectReplicationStream reads the begin record of a send stream and refuses a replication
// package. It returns a reader that yields the stream from its first byte. Input that is not a
// send stream is passed on unchanged, for zfs receive to reject.
func rejectReplicationStream(in io.Reader) (io.Reader, error) {
	header := make([]byte, streamHeaderLen)

	n, err := io.ReadFull(in, header)
	rest := io.MultiReader(bytes.NewReader(header[:n]), in)

	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return rest, nil
		}

		return nil, err
	}

	if isCompoundStreamHeader(header) {
		return nil, ErrReplicationStream
	}

	return rest, nil
}

func isCompoundStreamHeader(header []byte) bool {
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		if order.Uint64(header[streamMagicPos:]) != streamMagic {
			continue
		}

		return order.Uint64(header[streamInfoPos:])&streamHeaderTypeMask == streamCompound
	}

	return false
}
