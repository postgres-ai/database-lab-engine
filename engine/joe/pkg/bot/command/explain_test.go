package command

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnalyzePrefix(t *testing.T) {
	testCases := []struct {
		input          int
		expectedOutput string
	}{
		{
			input:          0,
			expectedOutput: "EXPLAIN (ANALYZE, COSTS, VERBOSE, BUFFERS, FORMAT JSON ) ",
		},
		{
			input:          90600,
			expectedOutput: "EXPLAIN (ANALYZE, COSTS, VERBOSE, BUFFERS, FORMAT JSON ) ",
		},
		{
			input:          120000,
			expectedOutput: "EXPLAIN (ANALYZE, COSTS, VERBOSE, BUFFERS, FORMAT JSON , SETTINGS TRUE) ",
		},
		{
			input:          130000,
			expectedOutput: "EXPLAIN (ANALYZE, COSTS, VERBOSE, BUFFERS, FORMAT JSON , SETTINGS TRUE, WAL) ",
		},
		{
			input:          160000,
			expectedOutput: "EXPLAIN (ANALYZE, COSTS, VERBOSE, BUFFERS, FORMAT JSON , SETTINGS TRUE, WAL) ",
		},
	}

	for _, tc := range testCases {
		output := analyzePrefix(tc.input)
		assert.Equal(t, tc.expectedOutput, output)
	}
}

func TestConnAcquireTimeoutDefault(t *testing.T) {
	require.Equal(t, time.Minute, connAcquireTimeout)
	require.Error(t, errNoFreeConn)
	assert.Contains(t, errNoFreeConn.Error(), "all database connections of the session are busy")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}
