/*
2026 © Postgres.ai
*/

package masking

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
)

const (
	// fkPermScope, uniquePermScope and obfuscatePermScope prefix the scopes permutation keys are
	// derived for: an fk_group, or the table and column of a unique_generator or auto_obfuscate rule.
	fkPermScope        = "fk_perm:v1:"
	uniquePermScope    = "uniq_perm:v1:"
	obfuscatePermScope = "obf_perm:v1:"

	permKeyBytes  = 16
	feistelRounds = 10
	// feistelHalves splits a value into the two halves a balanced Feistel network swaps; the scratch
	// buffer of a round holds as many cipher blocks, the input and the output.
	feistelHalves = 2

	// the round function encrypts the band, the round, the right half and the domain size.
	roundRoundIdx = 1
	roundRightIdx = 2
	roundSizeIdx  = 6
)

// ErrValueOutOfRange is returned when an integer cannot be masked into the type its rule outputs: the
// type of the column, or params.output_type, cannot hold the value. Retrying cannot fix it.
var ErrValueOutOfRange = errors.New("value is out of the range of the masked type")

// integerType is the range of a PostgreSQL integer type a masked value has to fit. declared is false
// for the bigint assumed for an integer value whose column type is unknown.
type integerType struct {
	name     string
	min, max int64
	declared bool
}

var (
	smallintType   = integerType{name: "smallint", min: math.MinInt16, max: math.MaxInt16, declared: true}
	integerType32  = integerType{name: "integer", min: math.MinInt32, max: math.MaxInt32, declared: true}
	bigintType     = integerType{name: "bigint", min: math.MinInt64, max: math.MaxInt64, declared: true}
	implicitBigint = integerType{name: "bigint", min: math.MinInt64, max: math.MaxInt64}
)

// integerTypeOf returns the integer type outType names, or the implicit bigint for an integer value
// of no type.
func integerTypeOf(outType string, isInt bool) (integerType, bool) {
	switch outType {
	case "smallint", "int2", "int16", "smallserial":
		return smallintType, true
	case typeFamilyInteger, "int", "int4", "int32", "serial":
		return integerType32, true
	case "bigint", "int8", "int64", "bigserial":
		return bigintType, true
	case "":
		return implicitBigint, isInt
	default:
		return integerType{}, false
	}
}

// permBand is a range of int64 values the permutation maps onto itself.
type permBand struct{ lo, hi int64 }

// permBands nest in the ranges of smallint, integer and bigint on each side of zero, so a value is
// masked inside the narrowest of those types that holds it and keeps its sign. Zero, in none of
// them, maps to itself.
var permBands = [...]permBand{
	{1, math.MaxInt16}, {math.MaxInt16 + 1, math.MaxInt32}, {math.MaxInt32 + 1, math.MaxInt64},
	{math.MinInt16, -1}, {math.MinInt32, math.MinInt16 - 1}, {math.MinInt64, math.MinInt32 - 1},
}

// maskIntegerKey masks the decimal text canonical into typ with the permutation of scope, so distinct
// keys stay distinct. Text that is not an integer, and an integer beyond int64 of no declared type,
// are hashed with mac into the positive range of typ instead, and may collide.
func (e *Engine) maskIntegerKey(scope, canonical string, typ integerType, mac func() []byte) (any, error) {
	v, err := strconv.ParseInt(canonical, decimalBase, int64BitSize)
	beyondInt64 := errors.Is(err, strconv.ErrRange) && typ.declared
	outsideType := err == nil && (v < typ.min || v > typ.max)

	if beyondInt64 || outsideType {
		return nil, fmt.Errorf("%w: %s does not fit %s", ErrValueOutOfRange, canonical, typ.name)
	}

	if err != nil {
		return boundedPositiveInt(mac(), uint64(typ.max)), nil
	}

	block, err := e.permutation(scope)
	if err != nil {
		return nil, err
	}

	return permuteInt64(block, v), nil
}

// permutation returns the cipher keyed for scope with the first bytes of HMAC-SHA256(salt, scope).
func (e *Engine) permutation(scope string) (cipher.Block, error) {
	if block, ok := e.permutations.Load(scope); ok {
		return block.(cipher.Block), nil
	}

	mac := hmac.New(sha256.New, e.salt)
	_, _ = mac.Write([]byte(scope))

	block, err := aes.NewCipher(mac.Sum(nil)[:permKeyBytes])
	if err != nil {
		return nil, fmt.Errorf("derive the masking permutation key: %w", err)
	}

	stored, _ := e.permutations.LoadOrStore(scope, block)

	return stored.(cipher.Block), nil
}

// permuteInt64 maps v to another value of its band: a bijection of int64 that is also one of the
// ranges of smallint and integer, keeps the sign and maps zero to itself.
func permuteInt64(block cipher.Block, v int64) int64 {
	for i, band := range permBands {
		if v < band.lo || v > band.hi {
			continue
		}

		lo := uint64(band.lo)
		size := uint64(band.hi) - lo + 1

		return int64(lo + permuteIndex(block, byte(i), size, uint64(v)-lo))
	}

	return v
}

// permuteIndex is a keyed pseudorandom permutation of [0, size): a balanced Feistel network over the
// smallest even number of bits that holds size-1, cycle-walked until the result falls in the range.
// Every value walked is in the cycle of x, so the walk ends, after fewer than four steps on average.
func permuteIndex(block cipher.Block, tweak byte, size, x uint64) uint64 {
	if size <= 1 {
		return 0
	}

	width := bits.Len64(size - 1)
	width += width % feistelHalves
	half := uint(width / feistelHalves)
	mask := uint64(1)<<half - 1
	scratch := make([]byte, feistelHalves*aes.BlockSize)

	for {
		left, right := x>>half, x&mask

		for round := range feistelRounds {
			left, right = right, left^roundValue(block, scratch, tweak, byte(round), size, right)&mask
		}

		x = left<<half | right
		if x < size {
			return x
		}
	}
}

// roundValue is the Feistel round function: AES of the tweak, the round, the right half and the
// domain size, so every band, round and domain gets values of its own.
func roundValue(block cipher.Block, scratch []byte, tweak, round byte, size, right uint64) uint64 {
	src, dst := scratch[:aes.BlockSize], scratch[aes.BlockSize:]
	clear(src)

	src[0] = tweak
	src[roundRoundIdx] = round
	binary.BigEndian.PutUint32(src[roundRightIdx:roundSizeIdx], uint32(right))
	binary.BigEndian.PutUint64(src[roundSizeIdx:roundSizeIdx+uint64Bytes], size)
	block.Encrypt(dst, src)

	return binary.BigEndian.Uint64(dst[:uint64Bytes])
}
