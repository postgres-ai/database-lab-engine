/*
2026 © Postgres.ai
*/

package pull

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/runners"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	maxResumeTokenLength            = 8192
	maxResumeTokenDecompressedBytes = 64 * 1024
	resumeTokenParts                = 4
	resumeTokenVersion              = "1"

	nvEncodeNative        = 0
	nvEncodeXDR           = 1
	nvBigEndian           = 0
	nvLittleEndian        = 1
	nvHeaderLen           = 4
	nvListHeaderLen       = 8
	nvPairHeaderLen       = 8
	nvPairFieldLen        = 4
	nvNativePairHeaderLen = 16
	nvNativeNameSzOffset  = 4
	nvNativeNameSzEnd     = 6
	nvNativeTypeOffset    = 12
	nvNativeAlignBytes    = 8
	nvAlignBytes          = 4
	nvDataTypeUint64      = 8
	nvDataTypeString      = 9
	nvUint64ByteWidth     = 8
	hexBase               = 16
	uint64BitSize         = 64
	decimalBase           = 10
	hexPairModulus        = 2
)

var (
	// ErrResumeTokenUnauthorized is returned when a resume token targets a dataset outside the authorized branch.
	ErrResumeTokenUnauthorized = errors.New("resume token targets an unauthorized dataset or snapshot")

	resumeTokenRegexp = regexp.MustCompile(`^1-[0-9a-fA-F]{1,16}-[0-9a-fA-F]{1,8}-[0-9a-fA-F]{8,}$`)
)

// ResumeTokenInfo holds the target snapshot identity decoded from an OpenZFS receive_resume_token.
type ResumeTokenInfo struct {
	ToName   string
	ToGUID   string
	FromGUID string
}

// IsValidResumeToken reports whether token matches the strict OpenZFS receive_resume_token syntax.
func IsValidResumeToken(token string) bool {
	if len(token) == 0 || len(token) > maxResumeTokenLength {
		return false
	}

	if !resumeTokenRegexp.MatchString(token) {
		return false
	}

	parts := strings.Split(token, "-")
	if len(parts) != resumeTokenParts {
		return false
	}

	// Hex payload must have an even number of digits.
	return len(parts[3])%hexPairModulus == 0
}

// DecodeResumeToken decodes an OpenZFS version-1 receive_resume_token (zlib-compressed native
// or XDR nvlist) and extracts its target snapshot name and GUIDs without invoking zfs.
func DecodeResumeToken(token string) (ResumeTokenInfo, error) {
	if !IsValidResumeToken(token) {
		return ResumeTokenInfo{}, fmt.Errorf("invalid receive_resume_token format")
	}

	parts := strings.Split(token, "-")
	if parts[0] != resumeTokenVersion {
		return ResumeTokenInfo{}, fmt.Errorf("unsupported resume token version %q", parts[0])
	}

	uncompressedLen, err := strconv.ParseUint(parts[2], hexBase, uint64BitSize)
	if err != nil || uncompressedLen == 0 || uncompressedLen > maxResumeTokenDecompressedBytes {
		return ResumeTokenInfo{}, fmt.Errorf("invalid resume token uncompressed length %q", parts[2])
	}

	compressed, err := hex.DecodeString(parts[3])
	if err != nil {
		return ResumeTokenInfo{}, fmt.Errorf("invalid resume token hex payload: %w", err)
	}

	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return ResumeTokenInfo{}, fmt.Errorf("failed to open resume token zlib stream: %w", err)
	}

	defer func() { _ = zr.Close() }()

	raw, err := io.ReadAll(io.LimitReader(zr, maxResumeTokenDecompressedBytes+1))
	if err != nil {
		return ResumeTokenInfo{}, fmt.Errorf("failed to decompress resume token payload: %w", err)
	}

	if len(raw) > maxResumeTokenDecompressedBytes {
		return ResumeTokenInfo{}, fmt.Errorf("resume token payload exceeds maximum allowed size")
	}

	info, err := parseNVList(raw)
	if err != nil {
		return ResumeTokenInfo{}, err
	}

	if !IsValidSnapshotName(info.ToName) {
		return ResumeTokenInfo{}, fmt.Errorf("resume token missing valid toname snapshot %q", info.ToName)
	}

	return info, nil
}

// ValidateResumeTokenForBranch decodes token and verifies that its target snapshot belongs to
// authorizedDataset and is the head or a listed snapshot of the manifest by both name and GUID.
// zfs send -t takes its source by toguid, from anywhere up to the pool root, so a token that names a
// snapshot of the branch and carries the GUID of another one would send that other snapshot.
func ValidateResumeTokenForBranch(token, authorizedDataset string, manifest models.SnapshotManifest) (ResumeTokenInfo, error) {
	info, err := DecodeResumeToken(token)
	if err != nil {
		return ResumeTokenInfo{}, err
	}

	tokenDataset, _, ok := strings.Cut(info.ToName, "@")
	if !ok || tokenDataset == "" || tokenDataset != authorizedDataset {
		return info, fmt.Errorf(
			"%w: token targets %q, authorized dataset is %q",
			ErrResumeTokenUnauthorized,
			tokenDataset,
			authorizedDataset,
		)
	}

	if manifest.SnapshotName == "" && len(manifest.AvailableSnapshots) == 0 {
		return info, nil
	}

	// the head is named by the manifest itself: the list can hold the snapshots of another pool.
	head := models.SnapshotEntry{SnapshotName: manifest.SnapshotName, GUID: manifest.GUID}

	for _, entry := range slices.Concat(manifest.AvailableSnapshots, []models.SnapshotEntry{head}) {
		if entry.SnapshotName != info.ToName {
			continue
		}

		if info.ToGUID == "" || info.ToGUID != entry.GUID {
			return info, fmt.Errorf(
				"%w: token guid %q does not match snapshot %s guid %q",
				ErrResumeTokenUnauthorized,
				info.ToGUID,
				entry.SnapshotName,
				entry.GUID,
			)
		}

		return info, nil
	}

	return info, fmt.Errorf(
		"%w: snapshot %q is not in authorized branch snapshots",
		ErrResumeTokenUnauthorized,
		info.ToName,
	)
}

// ValidateReceiveResumeToken verifies that resumeToken is structurally valid (decodable XDR nvlist)
// and exactly matches the receiver's pending `zfs get -H -o value receive_resume_token <targetDataset>`.
// Because OpenZFS encodes the sender's source dataset in `toname`, cross-pool resumes have a different
// pool/dataset prefix in `toname` than targetDataset; matching the receiver's stored token authorizes
// the resume safely across pools.
func ValidateReceiveResumeToken(
	ctx context.Context,
	runner runners.StreamRunner,
	targetDataset string,
	resumeToken string,
) (ResumeTokenInfo, error) {
	info, err := DecodeResumeToken(resumeToken)
	if err != nil {
		return ResumeTokenInfo{}, err
	}

	if runner == nil {
		return info, fmt.Errorf(
			"%w: cannot verify pending receive_resume_token on %q without stream runner",
			ErrResumeTokenUnauthorized,
			targetDataset,
		)
	}

	pendingToken, err := GetReceiveResumeToken(ctx, runner, targetDataset)
	if err != nil {
		return info, fmt.Errorf("failed to inspect pending receive_resume_token on %q: %w", targetDataset, err)
	}

	if pendingToken == "" || subtle.ConstantTimeCompare([]byte(pendingToken), []byte(resumeToken)) != 1 {
		return info, fmt.Errorf(
			"%w: resume token does not match pending receive_resume_token on %q",
			ErrResumeTokenUnauthorized,
			targetDataset,
		)
	}

	return info, nil
}

// EncodeResumeToken builds an OpenZFS-compatible version-1 receive_resume_token containing
// toname (and optional toguid/fromguid) encoded as a zlib-compressed XDR nvlist.
func EncodeResumeToken(info ResumeTokenInfo) (string, error) {
	if !IsValidSnapshotName(info.ToName) {
		return "", fmt.Errorf("invalid toname snapshot %q", info.ToName)
	}

	var nvl bytes.Buffer

	// nvs_header_t: encoding=NV_ENCODE_XDR(1), endian=1(LE), reserved=0,0.
	nvl.Write([]byte{nvEncodeXDR, 1, 0, 0})

	// nvlist header: version=0, nvflag=1 (NV_UNIQUE_NAME).
	_ = binary.Write(&nvl, binary.BigEndian, uint32(0))
	_ = binary.Write(&nvl, binary.BigEndian, uint32(1))

	writeXDRStringPair(&nvl, "toname", info.ToName)

	if info.ToGUID != "" {
		v, err := strconv.ParseUint(info.ToGUID, decimalBase, uint64BitSize)
		if err != nil {
			return "", fmt.Errorf("invalid toguid %q: %w", info.ToGUID, err)
		}

		writeXDRUint64Pair(&nvl, "toguid", v)
	}

	if info.FromGUID != "" {
		v, err := strconv.ParseUint(info.FromGUID, decimalBase, uint64BitSize)
		if err != nil {
			return "", fmt.Errorf("invalid fromguid %q: %w", info.FromGUID, err)
		}

		writeXDRUint64Pair(&nvl, "fromguid", v)
	}

	// End-of-nvlist sentinel: encoded_size=0, decoded_size=0.
	_ = binary.Write(&nvl, binary.BigEndian, uint32(0))
	_ = binary.Write(&nvl, binary.BigEndian, uint32(0))

	raw := nvl.Bytes()

	var compressed bytes.Buffer

	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write(raw); err != nil {
		return "", err
	}

	if err := zw.Close(); err != nil {
		return "", err
	}

	cksum := crc64.Checksum(compressed.Bytes(), crc64.MakeTable(crc64.ISO))

	return fmt.Sprintf(
		"%s-%x-%x-%s",
		resumeTokenVersion,
		cksum,
		len(raw),
		hex.EncodeToString(compressed.Bytes()),
	), nil
}

func parseNVList(raw []byte) (ResumeTokenInfo, error) {
	if len(raw) < nvHeaderLen+nvListHeaderLen {
		return ResumeTokenInfo{}, fmt.Errorf("resume token nvlist is truncated")
	}

	switch raw[0] {
	case nvEncodeXDR:
		return parseXDRNVList(raw)

	case nvEncodeNative:
		return parseNativeNVList(raw)

	default:
		return ResumeTokenInfo{}, fmt.Errorf("unsupported resume token nvlist encoding %d", raw[0])
	}
}

// parseNativeNVList parses an OpenZFS NV_ENCODE_NATIVE (encoding=0) nvlist payload in either
// big-endian (endian=0) or little-endian (endian=1) byte order.
// Layout per nvpair_t: int32 nvp_size, int16 nvp_name_sz, int16 nvp_reserve,
// int32 nvp_value_elem, int32 nvp_type, followed by NUL-terminated name padded to 8-byte alignment
// and the typed value.
func parseNativeNVList(raw []byte) (ResumeTokenInfo, error) {
	var bo binary.ByteOrder

	switch raw[1] {
	case nvBigEndian:
		bo = binary.BigEndian

	case nvLittleEndian:
		bo = binary.LittleEndian

	default:
		return ResumeTokenInfo{}, fmt.Errorf("unsupported resume token native endian %d", raw[1])
	}

	offset := nvHeaderLen + nvListHeaderLen

	var info ResumeTokenInfo

	for offset+nvPairFieldLen <= len(raw) {
		nvpSize := int(bo.Uint32(raw[offset : offset+nvPairFieldLen]))
		if nvpSize == 0 {
			break
		}

		if nvpSize < nvNativePairHeaderLen || offset+nvpSize > len(raw) {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt native resume token nvpair size %d", nvpSize)
		}

		pairEnd := offset + nvpSize
		nameSz := int(bo.Uint16(raw[offset+nvNativeNameSzOffset : offset+nvNativeNameSzEnd]))
		dataType := bo.Uint32(raw[offset+nvNativeTypeOffset : offset+nvNativePairHeaderLen])

		nameStart := offset + nvNativePairHeaderLen
		nameEnd := nameStart + nameSz

		if nameSz <= 0 || nameEnd > pairEnd {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt native resume token nvpair name size %d", nameSz)
		}

		name := strings.TrimRight(string(raw[nameStart:nameEnd]), "\x00")
		valStart := offset + alignNative(nvNativePairHeaderLen+nameSz)

		if valStart > pairEnd {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt native resume token nvpair value offset")
		}

		switch {
		case name == "toname" && dataType == nvDataTypeString:
			valBytes := raw[valStart:pairEnd]
			if nul := bytes.IndexByte(valBytes, 0); nul >= 0 {
				valBytes = valBytes[:nul]
			}

			info.ToName = string(valBytes)

		case name == "toguid" && dataType == nvDataTypeUint64:
			if valStart+nvUint64ByteWidth > pairEnd {
				return ResumeTokenInfo{}, fmt.Errorf("corrupt native resume token toguid")
			}

			info.ToGUID = strconv.FormatUint(bo.Uint64(raw[valStart:valStart+nvUint64ByteWidth]), decimalBase)

		case name == "fromguid" && dataType == nvDataTypeUint64:
			if valStart+nvUint64ByteWidth > pairEnd {
				return ResumeTokenInfo{}, fmt.Errorf("corrupt native resume token fromguid")
			}

			info.FromGUID = strconv.FormatUint(bo.Uint64(raw[valStart:valStart+nvUint64ByteWidth]), decimalBase)
		}

		offset = pairEnd
	}

	return info, nil
}

func alignNative(n int) int {
	rem := n % nvNativeAlignBytes
	if rem == 0 {
		return n
	}

	return n + (nvNativeAlignBytes - rem)
}

func parseXDRNVList(raw []byte) (ResumeTokenInfo, error) {
	if len(raw) < nvHeaderLen+nvListHeaderLen {
		return ResumeTokenInfo{}, fmt.Errorf("resume token nvlist is truncated")
	}

	if raw[0] != nvEncodeXDR {
		return ResumeTokenInfo{}, fmt.Errorf("unsupported resume token nvlist encoding %d", raw[0])
	}

	offset := nvHeaderLen + nvListHeaderLen

	var info ResumeTokenInfo

	for offset+nvPairHeaderLen <= len(raw) {
		encodedSize := int(binary.BigEndian.Uint32(raw[offset : offset+nvPairFieldLen]))
		decodedSize := int(binary.BigEndian.Uint32(raw[offset+nvPairFieldLen : offset+nvPairHeaderLen]))

		if encodedSize == 0 && decodedSize == 0 {
			break
		}

		if encodedSize < nvPairHeaderLen || offset+encodedSize > len(raw) {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token nvpair size %d", encodedSize)
		}

		pairEnd := offset + encodedSize
		pos := offset + nvPairHeaderLen

		name, nextPos, err := readXDRString(raw, pos, pairEnd)
		if err != nil {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token nvpair name: %w", err)
		}

		pos = nextPos
		if pos+nvPairHeaderLen > pairEnd {
			return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token nvpair metadata")
		}

		dataType := binary.BigEndian.Uint32(raw[pos : pos+nvPairFieldLen])
		pos += nvPairHeaderLen

		switch {
		case name == "toname" && dataType == nvDataTypeString:
			val, _, strErr := readXDRString(raw, pos, pairEnd)
			if strErr != nil {
				return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token toname: %w", strErr)
			}

			info.ToName = val

		case name == "toguid" && dataType == nvDataTypeUint64:
			if pos+nvUint64ByteWidth > pairEnd {
				return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token toguid")
			}

			info.ToGUID = strconv.FormatUint(binary.BigEndian.Uint64(raw[pos:pos+nvUint64ByteWidth]), decimalBase)

		case name == "fromguid" && dataType == nvDataTypeUint64:
			if pos+nvUint64ByteWidth > pairEnd {
				return ResumeTokenInfo{}, fmt.Errorf("corrupt resume token fromguid")
			}

			info.FromGUID = strconv.FormatUint(binary.BigEndian.Uint64(raw[pos:pos+nvUint64ByteWidth]), decimalBase)
		}

		offset = pairEnd
	}

	return info, nil
}

func readXDRString(raw []byte, pos, limit int) (string, int, error) {
	if pos+nvPairFieldLen > limit {
		return "", pos, fmt.Errorf("truncated XDR string length")
	}

	strLen := int(binary.BigEndian.Uint32(raw[pos : pos+nvPairFieldLen]))
	pos += nvPairFieldLen

	padded := alignXDR(strLen)
	if strLen < 0 || pos+padded > limit {
		return "", pos, fmt.Errorf("truncated XDR string payload")
	}

	val := strings.TrimRight(string(raw[pos:pos+strLen]), "\x00")

	return val, pos + padded, nil
}

func writeXDRStringPair(dst *bytes.Buffer, name, val string) {
	var body bytes.Buffer

	writeXDRString(&body, name)
	_ = binary.Write(&body, binary.BigEndian, uint32(nvDataTypeString))
	_ = binary.Write(&body, binary.BigEndian, uint32(1))
	writeXDRString(&body, val)

	encodedSize := uint32(nvPairHeaderLen + body.Len())
	_ = binary.Write(dst, binary.BigEndian, encodedSize)
	_ = binary.Write(dst, binary.BigEndian, encodedSize)
	_, _ = dst.Write(body.Bytes())
}

func writeXDRUint64Pair(dst *bytes.Buffer, name string, val uint64) {
	var body bytes.Buffer

	writeXDRString(&body, name)
	_ = binary.Write(&body, binary.BigEndian, uint32(nvDataTypeUint64))
	_ = binary.Write(&body, binary.BigEndian, uint32(1))
	_ = binary.Write(&body, binary.BigEndian, val)

	encodedSize := uint32(nvPairHeaderLen + body.Len())
	_ = binary.Write(dst, binary.BigEndian, encodedSize)
	_ = binary.Write(dst, binary.BigEndian, encodedSize)
	_, _ = dst.Write(body.Bytes())
}

func writeXDRString(dst *bytes.Buffer, s string) {
	_ = binary.Write(dst, binary.BigEndian, uint32(len(s)))
	_, _ = dst.WriteString(s)

	if pad := alignXDR(len(s)) - len(s); pad > 0 {
		_, _ = dst.Write(make([]byte, pad))
	}
}

func alignXDR(n int) int {
	rem := n % nvAlignBytes
	if rem == 0 {
		return n
	}

	return n + (nvAlignBytes - rem)
}
