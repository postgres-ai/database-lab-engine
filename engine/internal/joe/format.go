/*
2026 © Postgres.ai
*/

package joe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/joe/pkg/pgexplain"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	seqScanNodeType = "Seq Scan"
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
		wrapped := make([]byte, 0, len(trimmed)+2)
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

// buildFallbackFormat handles explain JSON payloads whose structure varies from pgexplain's strict
// struct tags (for example negative signed Query Identifiers or future PostgreSQL fields).
func buildFallbackFormat(arrayJSON []byte) (*FormatResponse, error) {
	var docs []map[string]any
	if err := json.Unmarshal(arrayJSON, &docs); err != nil {
		return nil, err
	}

	if len(docs) == 0 {
		return nil, fmt.Errorf("empty explain array")
	}

	doc := docs[0]

	planRaw, ok := doc["Plan"].(map[string]any)
	if !ok || planRaw == nil {
		return nil, fmt.Errorf("missing Plan object")
	}

	var containsSeqScan bool

	tree := buildTreeFromGenericMap(planRaw, &containsSeqScan)

	planningMS := asFloat(doc["Planning Time"])
	execMS := asFloat(doc["Execution Time"])

	summary := PlanSummary{
		ExecutionTimeMS:     execMS,
		PlanningTimeMS:      planningMS,
		TotalTimeMS:         planningMS + execMS,
		SharedHitBlocks:     tree.Buffers.SharedHit,
		SharedReadBlocks:    tree.Buffers.SharedRead,
		SharedDirtiedBlocks: tree.Buffers.SharedDirtied,
		SharedWrittenBlocks: tree.Buffers.SharedWritten,
		LocalHitBlocks:      tree.Buffers.LocalHit,
		LocalReadBlocks:     tree.Buffers.LocalRead,
		LocalDirtiedBlocks:  tree.Buffers.LocalDirtied,
		LocalWrittenBlocks:  tree.Buffers.LocalWritten,
		TempReadBlocks:      tree.Buffers.TempRead,
		TempWrittenBlocks:   tree.Buffers.TempWritten,
		ActualRows:          tree.ActualRows,
		TotalCost:           tree.TotalCost,
		ContainsSeqScan:     containsSeqScan,
	}

	if summary.totalBlocks() == 0 {
		addChildLeafBuffers(&summary, &tree)
	}

	summary.TotalBufferBlocks = summary.totalBlocks()

	var planBuf strings.Builder
	renderFallbackTree(&planBuf, &tree, 0)

	if planningMS > 0 {
		fmt.Fprintf(&planBuf, "Planning Time: %.3f ms\n", planningMS)
	}

	if execMS > 0 {
		fmt.Fprintf(&planBuf, "Execution Time: %.3f ms\n", execMS)
	}

	statsText := fmt.Sprintf("Time: %.3f ms (planning: %.3f ms, execution: %.3f ms)\nShared buffers: hit=%d read=%d dirtied=%d written=%d",
		summary.TotalTimeMS, summary.PlanningTimeMS, summary.ExecutionTimeMS,
		summary.SharedHitBlocks, summary.SharedReadBlocks, summary.SharedDirtiedBlocks, summary.SharedWrittenBlocks)

	return &FormatResponse{
		PlanText:     planBuf.String(),
		StatsText:    statsText,
		Summary:      summary,
		Tree:         &tree,
		FallbackUsed: true,
	}, nil
}

func buildTreeFromGenericMap(m map[string]any, containsSeqScan *bool) PlanTreeNode {
	nodeType := asString(m["Node Type"])
	if nodeType == "" {
		nodeType = "Unknown"
	}

	if nodeType == seqScanNodeType {
		*containsSeqScan = true
	}

	var (
		children       []PlanTreeNode
		childSharedSum uint64
		childTempSum   uint64
		childTimeSum   float64
	)

	if rawPlans, ok := m["Plans"].([]any); ok {
		children = make([]PlanTreeNode, 0, len(rawPlans))
		for _, item := range rawPlans {
			childMap, ok := item.(map[string]any)
			if !ok {
				continue
			}

			child := buildTreeFromGenericMap(childMap, containsSeqScan)
			childSharedSum += child.Buffers.TotalShared
			childTempSum += child.Buffers.TotalTemp
			childTimeSum += child.ActualTimeMS
			children = append(children, child)
		}
	}

	sharedHit := asUint64(m["Shared Hit Blocks"])
	sharedRead := asUint64(m["Shared Read Blocks"])
	sharedDirtied := asUint64(m["Shared Dirtied Blocks"])
	sharedWritten := asUint64(m["Shared Written Blocks"])
	localHit := asUint64(m["Local Hit Blocks"])
	localRead := asUint64(m["Local Read Blocks"])
	localDirtied := asUint64(m["Local Dirtied Blocks"])
	localWritten := asUint64(m["Local Written Blocks"])
	tempRead := asUint64(m["Temp Read Blocks"])
	tempWritten := asUint64(m["Temp Written Blocks"])

	totalShared := sharedHit + sharedRead + sharedDirtied + sharedWritten
	totalTemp := tempRead + tempWritten

	exclusiveShared := uint64(0)
	if totalShared > childSharedSum {
		exclusiveShared = totalShared - childSharedSum
	}

	exclusiveTemp := uint64(0)
	if totalTemp > childTempSum {
		exclusiveTemp = totalTemp - childTempSum
	}

	actualLoops := asUint64(m["Actual Loops"])
	effectiveLoops := actualLoops

	if effectiveLoops == 0 {
		effectiveLoops = 1
	}

	actualTime := asFloat(m["Actual Total Time"]) * float64(effectiveLoops)
	exclusiveTime := actualTime - childTimeSum

	if exclusiveTime < 0 {
		exclusiveTime = 0
	}

	return PlanTreeNode{
		NodeType:     nodeType,
		RelationName: asString(m["Relation Name"]),
		IndexName:    asString(m["Index Name"]),
		Alias:        asString(m["Alias"]),
		SubplanName:  asString(m["Subplan Name"]),
		Buffers: BufferMetrics{
			SharedHit:       sharedHit,
			SharedRead:      sharedRead,
			SharedDirtied:   sharedDirtied,
			SharedWritten:   sharedWritten,
			LocalHit:        localHit,
			LocalRead:       localRead,
			LocalDirtied:    localDirtied,
			LocalWritten:    localWritten,
			TempRead:        tempRead,
			TempWritten:     tempWritten,
			TotalShared:     totalShared,
			ExclusiveShared: exclusiveShared,
			TotalTemp:       totalTemp,
			ExclusiveTemp:   exclusiveTemp,
		},
		ActualTimeMS:        actualTime,
		ExclusiveTimeMS:     exclusiveTime,
		ActualRows:          asUint64(m["Actual Rows"]),
		PlanRows:            asUint64(m["Plan Rows"]),
		ActualLoops:         actualLoops,
		StartupCost:         asFloat(m["Startup Cost"]),
		TotalCost:           asFloat(m["Total Cost"]),
		Filter:              asString(m["Filter"]),
		IndexCond:           asString(m["Index Cond"]),
		RowsRemovedByFilter: asUint64(m["Rows Removed by Filter"]),
		Children:            children,
	}
}

func renderFallbackTree(sb *strings.Builder, node *PlanTreeNode, depth int) {
	indent := strings.Repeat("  ", depth)
	prefix := indent

	if depth > 0 {
		prefix = indent + "->  "
	}

	target := ""
	if node.IndexName != "" {
		target += " using " + node.IndexName
	}

	if node.RelationName != "" {
		target += " on " + node.RelationName
	}

	fmt.Fprintf(sb, "%s%s%s (cost=%.2f..%.2f rows=%d) (actual time=%.3f rows=%d loops=%d)\n",
		prefix, node.NodeType, target,
		node.StartupCost, node.TotalCost, node.PlanRows,
		node.ActualTimeMS, node.ActualRows, node.ActualLoops)

	detailIndent := indent + "  "
	if depth > 0 {
		detailIndent = indent + "      "
	}

	if node.Filter != "" {
		fmt.Fprintf(sb, "%sFilter: %s\n", detailIndent, node.Filter)
	}

	if node.IndexCond != "" {
		fmt.Fprintf(sb, "%sIndex Cond: %s\n", detailIndent, node.IndexCond)
	}

	if node.Buffers.TotalShared > 0 {
		fmt.Fprintf(sb, "%sBuffers: shared hit=%d read=%d dirtied=%d written=%d\n",
			detailIndent, node.Buffers.SharedHit, node.Buffers.SharedRead,
			node.Buffers.SharedDirtied, node.Buffers.SharedWritten)
	}

	if node.Buffers.TotalTemp > 0 {
		fmt.Fprintf(sb, "%sBuffers: temp read=%d written=%d\n",
			detailIndent, node.Buffers.TempRead, node.Buffers.TempWritten)
	}

	for i := range node.Children {
		renderFallbackTree(sb, &node.Children[i], depth+1)
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asFloat(v any) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case int64:
		return float64(val)
	case json.Number:
		f, _ := val.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(val, 64)
		return f
	default:
		return 0
	}
}

func asUint64(v any) uint64 {
	switch val := v.(type) {
	case float64:
		if val < 0 {
			return 0
		}

		return uint64(val)
	case int64:
		if val < 0 {
			return 0
		}

		return uint64(val)
	case uint64:
		return val
	case json.Number:
		u, _ := strconv.ParseUint(val.String(), 10, 64)
		return u
	case string:
		u, _ := strconv.ParseUint(val, 10, 64)
		return u
	default:
		return 0
	}
}
