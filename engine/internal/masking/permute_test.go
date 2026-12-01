/*
2026 © Postgres.ai
*/

package masking

import (
	"crypto/cipher"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

func testPermutation(t testing.TB, salt, scope string) cipher.Block {
	t.Helper()

	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, salt)
	require.NoError(t, err)

	block, err := eng.permutation(scope)
	require.NoError(t, err)

	return block
}

// intClass names the narrowest integer type that holds v.
func intClass(v int64) string {
	switch {
	case v >= math.MinInt16 && v <= math.MaxInt16:
		return "smallint"
	case v >= math.MinInt32 && v <= math.MaxInt32:
		return "integer"
	default:
		return "bigint"
	}
}

func sign(v int64) int {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	default:
		return 0
	}
}

func TestPermuteIndexIsAPermutationOfItsDomain(t *testing.T) {
	block := testPermutation(t, "prp-salt", fkPermScope+"prp")

	for _, size := range []uint64{1, 2, 3, 255, 256, 257, 32767, 32769, 65536, 1<<20 + 7} {
		t.Run(strconv.FormatUint(size, 10), func(t *testing.T) {
			seen := make([]bool, size)
			moved := 0

			for x := range size {
				got := permuteIndex(block, 0, size, x)
				require.Less(t, got, size)
				require.False(t, seen[got], "%d is the image of two values", got)

				seen[got] = true

				if got != x {
					moved++
				}
			}

			if size > 3 {
				assert.Greater(t, moved, int(size/2), "a keyed permutation moves most values")
			}
		})
	}
}

func TestPermutationKeepsEverySmallintDistinctInRangeAndSign(t *testing.T) {
	block := testPermutation(t, "smallint-salt", fkPermScope+"g")
	seen := make(map[int64]bool, math.MaxUint16+1)

	for v := int64(math.MinInt16); v <= math.MaxInt16; v++ {
		got := permuteInt64(block, v)

		require.GreaterOrEqual(t, got, int64(math.MinInt16))
		require.LessOrEqual(t, got, int64(math.MaxInt16))
		require.Equal(t, sign(v), sign(got), "%d -> %d", v, got)
		require.False(t, seen[got], "%d is the image of two values", got)

		seen[got] = true
	}

	assert.Len(t, seen, math.MaxUint16+1)
	assert.Equal(t, int64(0), permuteInt64(block, 0))
}

func TestPermutationKeepsBoundariesInTheirTypeAndSign(t *testing.T) {
	block := testPermutation(t, "boundary-salt", fkPermScope+"g")
	boundaries := []int64{math.MinInt64, math.MinInt64 + 1, math.MinInt32 - 1, math.MinInt32, -32769, -32768, -1, 0, 1,
		32767, 32768, math.MaxInt32, math.MaxInt32 + 1, math.MaxInt64 - 1, math.MaxInt64}

	for _, v := range boundaries {
		t.Run(strconv.FormatInt(v, 10), func(t *testing.T) {
			got := permuteInt64(block, v)

			assert.Equal(t, intClass(v), intClass(got), "%d -> %d", v, got)
			assert.Equal(t, sign(v), sign(got), "%d -> %d", v, got)
			assert.Equal(t, got, permuteInt64(block, v))
		})
	}
}

func TestPermutationIsKeyedOnSaltAndScope(t *testing.T) {
	base := testPermutation(t, "key-salt", fkPermScope+"users")

	cases := []struct {
		name    string
		block   cipher.Block
		differs bool
	}{
		{"another engine with the same salt and group", testPermutation(t, "key-salt", fkPermScope+"users"), false},
		{"another salt", testPermutation(t, "other-salt", fkPermScope+"users"), true},
		{"another group", testPermutation(t, "key-salt", fkPermScope+"orders"), true},
		{"a unique_generator column of the group's name", testPermutation(t, "key-salt", uniquePermScope+"users"), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			same := 0

			for v := int64(1); v <= 1000; v++ {
				if permuteInt64(base, v) == permuteInt64(tc.block, v) {
					same++
				}
			}

			if tc.differs {
				assert.Less(t, same, 10)

				return
			}

			assert.Equal(t, 1000, same)
		})
	}
}

func TestPermutationIsCachedPerScope(t *testing.T) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "cache-salt")
	require.NoError(t, err)

	first, err := eng.permutation(fkPermScope + "g")
	require.NoError(t, err)
	again, err := eng.permutation(fkPermScope + "g")
	require.NoError(t, err)
	other, err := eng.permutation(fkPermScope + "h")
	require.NoError(t, err)

	assert.Same(t, first, again)
	assert.NotSame(t, first, other)
}

func BenchmarkFKPermutation(b *testing.B) {
	eng, err := NewEngine(&models.MaskingConfig{Version: "1", SaltEnv: "SALT"}, "bench-salt")
	require.NoError(b, err)

	eng.SetSchema(&models.DatabaseSchema{Tables: []models.TableSchema{{Schema: "public", Name: "t", Columns: []models.ColumnSchema{
		{Name: "small", DataType: "smallint"}, {Name: "id", DataType: "integer"}, {Name: "big", DataType: "bigint"},
	}}}})

	cases := []struct {
		column string
		value  string
	}{
		{"small", "12345"}, {"id", "1234567"}, {"big", "123456789012"},
	}

	for _, tc := range cases {
		rule := models.MaskingRule{Table: "public.t", Column: tc.column, Transform: models.TransformDeterministicFKHash, FKGroup: "g"}

		b.Run(tc.column, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				if _, err := eng.TransformValue(rule, tc.value); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
