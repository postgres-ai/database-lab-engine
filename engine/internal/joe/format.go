/*
2026 © Postgres.ai
*/

package joe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/pgexplain"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	seqScanNodeType       = "Seq Scan"
	jsonArrayWrapOverhead = 2
)

// FormatPlanJSON parses raw Postgres explain (format json) output, renders human-readable plan
// text using pgexplain (with a safe generic fallback when JSON structure varies), computes
// summary metrics, and builds a buffers-first plan tree.
func FormatPlanJSON(raw []byte) (*FormatResponse, error) {
	normalized, err := normalizeExplainJSONBytes(raw)
	if err != nil {
		return nil, err
	}

	ex, pgErr := pgexplain.NewExplain(string(normalized))
	if pgErr == nil && ex != nil && ex.Plan.NodeType != "" {
		return buildFromPGExplain(ex), nil
	}

	fallbackResp, fbErr := buildFallbackFormat(normalized)
	if fbErr != nil {
		return nil, models.New(models.ErrCodeBadRequest, fmt.Sprintf("failed to parse explain json: %v", fbErr))
	}

	return fallbackResp, nil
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

func buildFromPGExplain(ex *pgexplain.Explain) *FormatResponse {
	tree := buildTreeFromPGPlan(&ex.Plan)
	summary := summaryFromPGExplain(ex, &tree)

	return &FormatResponse{
		PlanText:  ex.RenderPlanText(),
		StatsText: strings.TrimSpace(ex.RenderStats()),
		Summary:   summary,
		Tree:      &tree,
	}
}

func summaryFromPGExplain(ex *pgexplain.Explain, root *PlanTreeNode) PlanSummary {
	summary := PlanSummary{
		ExecutionTimeMS:     ex.ExecutionTime,
		PlanningTimeMS:      ex.PlanningTime,
		TotalTimeMS:         ex.PlanningTime + ex.ExecutionTime,
		SharedHitBlocks:     ex.SharedHitBlocks,
		SharedReadBlocks:    ex.SharedReadBlocks,
		SharedDirtiedBlocks: ex.SharedDirtiedBlocks,
		SharedWrittenBlocks: ex.SharedWrittenBlocks,
		TempReadBlocks:      ex.TempReadBlocks,
		TempWrittenBlocks:   ex.TempWrittenBlocks,
		LocalHitBlocks:      ex.LocalHitBlocks,
		LocalReadBlocks:     ex.LocalReadBlocks,
		LocalDirtiedBlocks:  ex.LocalDirtiedBlocks,
		LocalWrittenBlocks:  ex.LocalWrittenBlocks,
		ActualRows:          ex.ActualRows,
		TotalCost:           ex.Plan.TotalCost,
		ContainsSeqScan:     ex.ContainsSeqScan,
	}

	// If root buffers are all zero (e.g., synthetic test plans that set buffers only on leaf nodes),
	// fall back to summing child subtree totals.
	if summary.totalBlocks() == 0 && root != nil {
		addChildLeafBuffers(&summary, root)
	}

	summary.TotalBufferBlocks = summary.totalBlocks()

	return summary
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

func buildTreeFromPGPlan(plan *pgexplain.Plan) PlanTreeNode {
	children := make([]PlanTreeNode, 0, len(plan.Plans))

	var (
		childSharedSum uint64
		childTempSum   uint64
		childTimeSum   float64
	)

	for i := range plan.Plans {
		child := buildTreeFromPGPlan(&plan.Plans[i])
		childSharedSum += child.Buffers.TotalShared
		childTempSum += child.Buffers.TotalTemp
		childTimeSum += child.ActualTimeMS
		children = append(children, child)
	}

	totalShared := plan.SharedHitBlocks + plan.SharedReadBlocks + plan.SharedDirtiedBlocks + plan.SharedWrittenBlocks
	totalTemp := plan.TempReadBlocks + plan.TempWrittenBlocks

	exclusiveShared := uint64(0)
	if totalShared > childSharedSum {
		exclusiveShared = totalShared - childSharedSum
	}

	exclusiveTemp := uint64(0)
	if totalTemp > childTempSum {
		exclusiveTemp = totalTemp - childTempSum
	}

	loops := plan.ActualLoops
	if loops == 0 {
		loops = 1
	}

	actualTime := plan.ActualTotalTime * float64(loops)
	exclusiveTime := actualTime - childTimeSum

	if exclusiveTime < 0 {
		exclusiveTime = 0
	}

	return PlanTreeNode{
		NodeType:     string(plan.NodeType),
		RelationName: plan.RelationName,
		IndexName:    plan.IndexName,
		Alias:        plan.Alias,
		SubplanName:  plan.SubplanName,
		Buffers: BufferMetrics{
			SharedHit:       plan.SharedHitBlocks,
			SharedRead:      plan.SharedReadBlocks,
			SharedDirtied:   plan.SharedDirtiedBlocks,
			SharedWritten:   plan.SharedWrittenBlocks,
			LocalHit:        plan.LocalHitBlocks,
			LocalRead:       plan.LocalReadBlocks,
			LocalDirtied:    plan.LocalDirtiedBlocks,
			LocalWritten:    plan.LocalWrittenBlocks,
			TempRead:        plan.TempReadBlocks,
			TempWritten:     plan.TempWrittenBlocks,
			TotalShared:     totalShared,
			ExclusiveShared: exclusiveShared,
			TotalTemp:       totalTemp,
			ExclusiveTemp:   exclusiveTemp,
		},
		ActualTimeMS:        actualTime,
		ExclusiveTimeMS:     exclusiveTime,
		ActualRows:          plan.ActualRows,
		PlanRows:            plan.PlanRows,
		ActualLoops:         plan.ActualLoops,
		StartupCost:         plan.StartupCost,
		TotalCost:           plan.TotalCost,
		Filter:              plan.Filter,
		IndexCond:           plan.IndexCondition,
		RowsRemovedByFilter: plan.RowsRemovedByFilter,
		IOReadTimeMS:        plan.IOReadTime,
		IOWriteTimeMS:       plan.IOWriteTime,
		Children:            children,
	}
}
