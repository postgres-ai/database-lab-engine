/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testBegin builds a whole begin record.
func testBegin(order binary.ByteOrder, headerType uint64, name string, payloadLen uint32) []byte {
	record := make([]byte, streamRecordLen)
	copy(record, streamHeader(order, headerType, payloadLen))
	copy(record[beginNamePos:], name)

	return record
}

// testRecord builds a record with a payload of payloadSize bytes that look like nested packages, so
// that a payload read with a wrong length is taken for records and refused.
func testRecord(order binary.ByteOrder, recordType uint32, payloadSize int, set func(record []byte)) []byte {
	record := make([]byte, streamRecordLen)
	order.PutUint32(record, recordType)

	if set != nil {
		set(record)
	}

	return append(record, testDecoy(order, payloadSize)...)
}

func testDecoy(order binary.ByteOrder, size int) []byte {
	decoy := testBegin(order, streamCompound, "src/data@decoy", 16)

	return bytes.Repeat(decoy, size/len(decoy)+1)[:size]
}

func testEnd(order binary.ByteOrder) []byte {
	return testRecord(order, recordEnd, 0, nil)
}

// testPackageHeader builds the records that open the package of zfs send -I.
func testPackageHeader(order binary.ByteOrder) []byte {
	return slices.Concat(testBegin(order, streamCompound, "src/data@s3", 0), testEnd(order))
}

// testStream builds the stream of one snapshot that holds the given records.
func testStream(order binary.ByteOrder, name string, records ...[]byte) []byte {
	return slices.Concat(testBegin(order, streamSubstream, name, 0), slices.Concat(records...), testEnd(order))
}

// testRecords builds one record of every kind a stream can hold, each with the payload zfs reads for it.
func testRecords(order binary.ByteOrder) []byte {
	object := func(bonus, rawBonus uint32) func([]byte) {
		return func(r []byte) {
			order.PutUint32(r[objectBonusLenPos:], bonus)
			order.PutUint32(r[objectRawBonusLenPos:], rawBonus)
		}
	}
	write := func(logical, compressed uint64, compression byte) func([]byte) {
		return func(r []byte) {
			order.PutUint64(r[writeLogicalSizePos:], logical)
			order.PutUint64(r[writeCompressedSizePos:], compressed)
			r[writeCompressionPos] = compression
		}
	}
	spill := func(length, compressed uint64) func([]byte) {
		return func(r []byte) {
			order.PutUint64(r[spillLengthPos:], length)
			order.PutUint64(r[spillCompressedSizePos:], compressed)
		}
	}
	embedded := func(size uint32) func([]byte) {
		return func(r []byte) { order.PutUint32(r[embeddedSizePos:], size) }
	}

	return slices.Concat(
		testRecord(order, recordObject, 16, object(13, 0)),
		testRecord(order, recordObject, 24, object(13, 24)),
		testRecord(order, recordFreeObjects, 0, nil),
		testRecord(order, recordWrite, 1024, write(1024, 0, 0)),
		testRecord(order, recordWrite, 512, write(4096, 512, 15)),
		testRecord(order, recordFree, 0, nil),
		testRecord(order, recordSpill, 640, spill(640, 0)),
		testRecord(order, recordSpill, 320, spill(640, 320)),
		testRecord(order, recordWriteEmbedded, 104, embedded(100)),
		testRecord(order, recordObjectRange, 0, nil),
		testRecord(order, recordRedact, 0, nil),
	)
}

// readPackage reads every stream of a package and returns what each holds and what ended the reading.
func readPackage(t *testing.T, input io.Reader) ([][]byte, error) {
	t.Helper()

	incoming, err := rejectReplicationStream(input)
	require.NoError(t, err)
	require.NotNil(t, incoming.pkg)

	var streams [][]byte

	for {
		stream, err := incoming.pkg.nextStream()
		if err != nil {
			return streams, err
		}

		data, err := io.ReadAll(stream)
		streams = append(streams, data)

		if err != nil {
			return streams, err
		}

		if err := stream.finish(); err != nil {
			return streams, err
		}
	}
}

func TestStreamPackage_SplitsIncrementalPackage(t *testing.T) {
	for name, order := range map[string]binary.ByteOrder{"little-endian": binary.LittleEndian, "big-endian": binary.BigEndian} {
		t.Run(name, func(t *testing.T) {
			first := testStream(order, "src/data@s2", testRecords(order))
			second := testStream(order, "src/data@s3", testRecords(order))
			raw := slices.Concat(testPackageHeader(order), first, second, testEnd(order), []byte("data after the package"))

			for reader, input := range map[string]io.Reader{
				"whole": bytes.NewReader(raw), "one byte at a time": iotest.OneByteReader(bytes.NewReader(raw)),
				"end of input with the last bytes": iotest.DataErrReader(bytes.NewReader(raw)),
			} {
				streams, err := readPackage(t, input)
				require.Equal(t, io.EOF, err, reader)
				require.Len(t, streams, 2, reader)
				assert.True(t, bytes.Equal(first, streams[0]), reader)
				assert.True(t, bytes.Equal(second, streams[1]), reader)
			}
		})
	}

	t.Run("a stream with a begin payload keeps it", func(t *testing.T) {
		order := binary.ByteOrder(binary.LittleEndian)
		stream := slices.Concat(testBegin(order, streamSubstream, "src/data@s2", 96), testDecoy(order, 96), testEnd(order))

		streams, err := readPackage(t, bytes.NewReader(slices.Concat(testPackageHeader(order), stream, testEnd(order))))
		require.Equal(t, io.EOF, err)
		require.Len(t, streams, 1)
		assert.True(t, bytes.Equal(stream, streams[0]))
	})
}

func TestStreamPackage_ReportsAPackageCutShort(t *testing.T) {
	order := binary.ByteOrder(binary.LittleEndian)
	head := testPackageHeader(order)
	stream := testStream(order, "src/data@s2", testRecords(order))

	tests := []struct {
		name    string
		input   []byte
		streams []int // length of what each stream holds
	}{
		{name: "after the package header", input: head},
		{name: "inside the end record of the header", input: head[:400]},
		{name: "inside a begin record", input: slices.Concat(head, stream[:100])},
		{name: "inside a record", input: slices.Concat(head, stream[:400]), streams: []int{400}},
		{name: "inside a payload", input: slices.Concat(head, stream[:630]), streams: []int{630}},
		{name: "before the end of the package", input: slices.Concat(head, stream), streams: []int{len(stream)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			streams, err := readPackage(t, bytes.NewReader(tc.input))
			require.ErrorIs(t, err, errPackageCutShort)
			assert.NotErrorIs(t, err, io.EOF)
			require.Len(t, streams, len(tc.streams))

			for i, length := range tc.streams {
				assert.Len(t, streams[i], length)
			}
		})
	}

	t.Run("the error of the input is kept", func(t *testing.T) {
		broken := errors.New("connection reset")
		input := io.MultiReader(bytes.NewReader(slices.Concat(head, stream)), iotest.ErrReader(broken))

		_, err := readPackage(t, input)
		require.ErrorIs(t, err, broken)
	})
}

func TestStreamPackage_RefusesWhatAnIncrementalPackageCannotHold(t *testing.T) {
	order := binary.ByteOrder(binary.LittleEndian)
	head := testPackageHeader(order)
	stream := testStream(order, "src/data@s2", testRecords(order))
	begin := testBegin(order, streamSubstream, "src/data@s2", 0)

	replication := slices.Concat(testBegin(order, streamCompound, "src/data@s1", 96), testDecoy(order, 96),
		testEnd(order), testStream(order, "src/data@s1"), testEnd(order))

	tests := []struct {
		name   string
		passed []int  // length of what each stream holds
		input  []byte // what follows the accepted streams
		reason string
	}{
		{name: "a wrapped replication package", input: slices.Concat(head, replication), reason: "carries another package"},
		{name: "a package after a stream", passed: []int{len(stream)}, input: slices.Concat(head, stream, replication),
			reason: "carries another package"},
		{name: "a nested package without a payload", input: slices.Concat(head, head), reason: "carries another package"},
		{name: "a record between streams that is not a begin record", input: slices.Concat(head, testRecord(order, recordFree, 0, nil)),
			reason: "does not start with a begin record"},
		{name: "a begin record inside a stream", passed: []int{len(begin)}, input: slices.Concat(head, begin, replication),
			reason: "unexpected record type 0"},
		{name: "a dedup record", passed: []int{len(begin)}, input: slices.Concat(head, begin, testRecord(order, 6, 0, nil)),
			reason: "record type 6"},
		{name: "a payload above the largest block", passed: []int{len(begin)}, input: slices.Concat(head, begin,
			testRecord(order, recordWrite, 0, func(r []byte) { order.PutUint64(r[writeLogicalSizePos:], 1<<32) })), reason: "too large"},
		{name: "a begin payload above the largest block", input: slices.Concat(head,
			testBegin(order, streamSubstream, "src/data@s2", maxRecordPayload+1)), reason: "too large"},
		{name: "a package header that is not closed", input: slices.Concat(head[:streamRecordLen], stream),
			reason: "header is not closed"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			streams, err := readPackage(t, bytes.NewReader(tc.input))
			require.ErrorIs(t, err, ErrReplicationStream)
			assert.ErrorContains(t, err, tc.reason)
			require.Len(t, streams, len(tc.passed))

			for i, length := range tc.passed {
				assert.Len(t, streams[i], length, "the refused record is not part of the stream")
			}
		})
	}

	t.Run("a refused stream stays refused", func(t *testing.T) {
		incoming, err := rejectReplicationStream(bytes.NewReader(slices.Concat(head, begin, replication)))
		require.NoError(t, err)

		refused, err := incoming.pkg.nextStream()
		require.NoError(t, err)

		_, err = io.ReadAll(refused)
		require.ErrorIs(t, err, ErrReplicationStream)

		n, err := refused.Read(make([]byte, streamRecordLen))
		assert.Zero(t, n)
		require.ErrorIs(t, err, ErrReplicationStream)
		assert.ErrorIs(t, incoming.pkg.refused(), ErrReplicationStream)
	})
}
