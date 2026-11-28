/*
2026 © Postgres.ai
*/

package joe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	seqScanNodeType       = "Seq Scan"
	jsonArrayWrapOverhead = 2
)

// FormatPlanJSON parses raw Postgres explain (format json) output using a pure Apache-2.0
// parser/renderer (with zero AGPL dependencies), computes summary metrics, and builds a
// buffers-first plan tree.
func FormatPlanJSON(raw []byte) (*FormatResponse, error) {
	normalized, err := normalizeExplainJSONBytes(raw)
	if err != nil {
		return nil, err
	}

	resp, parseErr := buildNativeFormat(normalized)
	if parseErr != nil {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("failed to parse explain json: %v", parseErr))
	}

	return resp, nil
}

// normalizeExplainJSONBytes accepts a JSON array, single explain object, or JSON-encoded string
// wrapping either, and returns canonical JSON array bytes for downstream parsing.
func normalizeExplainJSONBytes(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, models.New(models.ErrCodeBadRequest, "explain json cannot be empty")
	}

	if !json.Valid(trimmed) {
		return nil, models.New(models.ErrCodeBadRequest, "invalid json payload")
	}

	// Unwrap if the client passed a JSON-encoded string containing the plan JSON.
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("invalid explain json string: %v", err))
		}

		trimmed = bytes.TrimSpace([]byte(inner))
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return nil, models.New(models.ErrCodeBadRequest, "explain json string does not contain valid json")
		}
	}

	if trimmed[0] == '{' {
		wrapped := make([]byte, 0, len(trimmed)+jsonArrayWrapOverhead)
		wrapped = append(wrapped, '[')
		wrapped = append(wrapped, trimmed...)
		wrapped = append(wrapped, ']')

		return wrapped, nil
	}

	if trimmed[0] != '[' {
		return nil, models.New(models.ErrCodeBadRequest, "explain json must be a JSON array or object")
	}

	return trimmed, nil
}

func (s *PlanSummary) totalBlocks() uint64 {
	return s.SharedHitBlocks + s.SharedReadBlocks + s.SharedDirtiedBlocks + s.SharedWrittenBlocks +
		s.LocalHitBlocks + s.LocalReadBlocks + s.LocalDirtiedBlocks + s.LocalWrittenBlocks +
		s.TempReadBlocks + s.TempWrittenBlocks
}

func addChildLeafBuffers(summary *PlanSummary, node *PlanTreeNode) {
	if node.Buffers.TotalShared > 0 || node.Buffers.TotalTemp > 0 ||
		node.Buffers.LocalHit > 0 || node.Buffers.LocalRead > 0 ||
		node.Buffers.LocalDirtied > 0 || node.Buffers.LocalWritten > 0 {
		summary.SharedHitBlocks += node.Buffers.SharedHit
		summary.SharedReadBlocks += node.Buffers.SharedRead
		summary.SharedDirtiedBlocks += node.Buffers.SharedDirtied
		summary.SharedWrittenBlocks += node.Buffers.SharedWritten
		summary.LocalHitBlocks += node.Buffers.LocalHit
		summary.LocalReadBlocks += node.Buffers.LocalRead
		summary.LocalDirtiedBlocks += node.Buffers.LocalDirtied
		summary.LocalWrittenBlocks += node.Buffers.LocalWritten
		summary.TempReadBlocks += node.Buffers.TempRead
		summary.TempWrittenBlocks += node.Buffers.TempWritten

		return
	}

	for i := range node.Children {
		addChildLeafBuffers(summary, &node.Children[i])
	}
}

func formatBufferSummaryStats(summary PlanSummary, ioReadMS, ioWriteMS *float64) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Time: %.3f ms (planning: %.3f ms, execution: %.3f ms)\n",
		summary.TotalTimeMS, summary.PlanningTimeMS, summary.ExecutionTimeMS)
	fmt.Fprintf(&b, "Shared buffers: hit=%d read=%d dirtied=%d written=%d",
		summary.SharedHitBlocks, summary.SharedReadBlocks,
		summary.SharedDirtiedBlocks, summary.SharedWrittenBlocks)

	if summary.TempReadBlocks > 0 || summary.TempWrittenBlocks > 0 {
		fmt.Fprintf(&b, "\nTemp buffers: read=%d written=%d", summary.TempReadBlocks, summary.TempWrittenBlocks)
	}

	if summary.LocalHitBlocks > 0 || summary.LocalReadBlocks > 0 ||
		summary.LocalDirtiedBlocks > 0 || summary.LocalWrittenBlocks > 0 {
		fmt.Fprintf(&b, "\nLocal buffers: hit=%d read=%d dirtied=%d written=%d",
			summary.LocalHitBlocks, summary.LocalReadBlocks,
			summary.LocalDirtiedBlocks, summary.LocalWrittenBlocks)
	}

	if hasPositiveIOTiming(ioReadMS, ioWriteMS) {
		readVal := 0.0
		if ioReadMS != nil {
			readVal = *ioReadMS
		}

		writeVal := 0.0
		if ioWriteMS != nil {
			writeVal = *ioWriteMS
		}

		fmt.Fprintf(&b, "\nI/O Timings: read=%.3f ms, write=%.3f ms", readVal, writeVal)
	}

	return b.String()
}

func hasPositiveIOTiming(readMS, writeMS *float64) bool {
	if readMS != nil && *readMS > 0 {
		return true
	}

	return writeMS != nil && *writeMS > 0
}
