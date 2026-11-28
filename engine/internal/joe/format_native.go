/*
2026 © Postgres.ai
*/

package joe

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	floatBitSize = 64
	uintBitSize  = 64
	decimalBase  = 10

	// arrowIndentSteps is the width of the "->  " child marker in two-space indent steps.
	arrowIndentSteps = 2

	modifyTableNodeType = "ModifyTable"
	aggregateNodeType   = "Aggregate"
	setOpNodeType       = "SetOp"
)

// targetNameKeys maps a scan node type to the plan key that holds the name of the object it
// scans, for the nodes where that is not a relation.
var targetNameKeys = map[string]string{
	"Function Scan":         "Function Name",
	"Table Function Scan":   "Table Function Name",
	"CTE Scan":              "CTE Name",
	"WorkTable Scan":        "CTE Name",
	"Named Tuplestore Scan": "Tuplestore Name",
}

var plainIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// buildNativeFormat parses Postgres explain (format json) arrays natively under Apache-2.0
// without external AGPL dependencies, handling negative signed Query Identifiers and rendering
// full PostgreSQL text plan detail.
func buildNativeFormat(arrayJSON []byte) (*FormatResponse, error) {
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

	renderNativePlanNode(&planBuf, planRaw, 0)

	if planningMS > 0 {
		fmt.Fprintf(&planBuf, "Planning Time: %.3f ms\n", planningMS)
	}

	if execMS > 0 {
		fmt.Fprintf(&planBuf, "Execution Time: %.3f ms\n", execMS)
	}

	return &FormatResponse{
		PlanText:  planBuf.String(),
		StatsText: formatBufferSummaryStats(summary, tree.IOReadTimeMS, tree.IOWriteTimeMS),
		Summary:   summary,
		Tree:      &tree,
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
		IOReadTimeMS:        asOptionalFloat(m, "Shared I/O Read Time", "I/O Read Time"),
		IOWriteTimeMS:       asOptionalFloat(m, "Shared I/O Write Time", "I/O Write Time"),
		Children:            children,
	}
}

// renderNativePlanNode writes a node and its subtree the way PostgreSQL lays out a text plan.
// indent counts two-space steps: the root title starts at column 0, a child's arrow starts at
// its parent's detail indent, and a node's detail lines sit six columns right of its arrow.
func renderNativePlanNode(sb *strings.Builder, m map[string]any, indent int) {
	if subplan := asString(m["Subplan Name"]); subplan != "" {
		fmt.Fprintf(sb, "%s%s\n", planIndent(indent), subplan)

		indent++
	}

	prefix := ""

	if indent > 0 {
		prefix = planIndent(indent) + "->  "
		indent += arrowIndentSteps
	}

	fmt.Fprintf(sb, "%s%s  %s\n", prefix, buildNodeHeader(m), buildNodeMetrics(m))

	indent++
	detailIndent := planIndent(indent)

	renderNodeConditions(sb, m, detailIndent)
	renderNodeExecutionDetails(sb, m, detailIndent)
	renderNodeBuffers(sb, m, detailIndent)
	renderNodeIOTimings(sb, m, detailIndent)

	rawPlans, _ := m["Plans"].([]any)

	for _, item := range rawPlans {
		if childMap, ok := item.(map[string]any); ok {
			renderNativePlanNode(sb, childMap, indent)
		}
	}
}

func planIndent(steps int) string {
	return strings.Repeat("  ", steps)
}

// buildNodeHeader builds the node title as PostgreSQL prints it in a text plan: the node name,
// the join type, the index and the scan target.
func buildNodeHeader(m map[string]any) string {
	nodeType := asString(m["Node Type"])
	if nodeType == "" {
		nodeType = "Unknown"
	}

	title := nodeName(m, nodeType)
	if joinType := asString(m["Join Type"]); joinType != "" &&
		!strings.EqualFold(joinType, "Inner") &&
		!strings.Contains(strings.ToLower(title), strings.ToLower(joinType)) {
		if strings.HasSuffix(title, " Join") {
			title = strings.TrimSuffix(title, " Join") + " " + joinType + " Join"
		} else {
			title = title + " " + joinType + " Join"
		}
	}

	if asBool(m["Parallel Aware"]) &&
		nodeType != "Gather" && nodeType != "Gather Merge" &&
		!strings.HasPrefix(title, "Parallel ") {
		title = "Parallel " + title
	}

	return title + nodeIndex(m, nodeType) + nodeTarget(m, nodeType)
}

// nodeName returns the name PostgreSQL gives a node in a text plan where it differs from the
// JSON node type: a ModifyTable is named after its operation, an Aggregate and a SetOp after
// their strategy.
func nodeName(m map[string]any, nodeType string) string {
	switch nodeType {
	case modifyTableNodeType:
		if operation := asString(m["Operation"]); operation != "" {
			return operation
		}

	case aggregateNodeType:
		return aggregateName(m)

	case setOpNodeType:
		name := nodeType
		if strings.EqualFold(asString(m["Strategy"]), "Hashed") {
			name = "HashSetOp"
		}

		if command := asString(m["Command"]); command != "" {
			name += " " + command
		}

		return name
	}

	return nodeType
}

func aggregateName(m map[string]any) string {
	name := aggregateNodeType

	switch asString(m["Strategy"]) {
	case "Sorted":
		name = "GroupAggregate"
	case "Hashed":
		name = "HashAggregate"
	case "Mixed":
		name = "MixedAggregate"
	}

	switch mode := asString(m["Partial Mode"]); mode {
	case "Partial", "Finalize":
		return mode + " " + name
	}

	return name
}

// nodeIndex returns the index part of a title. Only index scans carry one; a bitmap index scan
// names its index where other scans name their relation.
func nodeIndex(m map[string]any, nodeType string) string {
	idx := asString(m["Index Name"])
	if idx == "" {
		return ""
	}

	switch nodeType {
	case "Index Scan", "Index Only Scan":
		direction := ""
		if strings.EqualFold(asString(m["Scan Direction"]), "Backward") {
			direction = " Backward"
		}

		return direction + " using " + quoteIdent(idx)

	case "Bitmap Index Scan":
		return " on " + quoteIdent(idx)
	}

	return ""
}

// nodeTarget returns the "on <object> <alias>" part of a title. The object is a relation, a
// function, a table function, a CTE or a tuplestore depending on the node; a subquery or values
// scan has none and prints its alias alone.
func nodeTarget(m map[string]any, nodeType string) string {
	nameKey := "Relation Name"
	if key, ok := targetNameKeys[nodeType]; ok {
		nameKey = key
	}

	name := asString(m[nameKey])
	alias := asString(m["Alias"])

	if name == "" && alias == "" {
		return ""
	}

	target := " on"

	if name != "" {
		target += " " + qualifiedName(asString(m["Schema"]), name)
	}

	if alias != "" && alias != name {
		target += " " + quoteIdent(alias)
	}

	return target
}

func qualifiedName(schema, name string) string {
	if schema == "" || schema == "public" {
		return quoteIdent(name)
	}

	return quoteIdent(schema) + "." + quoteIdent(name)
}

// quoteIdent double-quotes an identifier unless it is made of lowercase ASCII letters, digits
// and underscores and does not start with a digit. Keywords are not recognized.
func quoteIdent(ident string) string {
	if plainIdentRe.MatchString(ident) {
		return ident
	}

	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func buildNodeMetrics(m map[string]any) string {
	var parts []string

	_, hasStartupCost := m["Startup Cost"]
	_, hasTotalCost := m["Total Cost"]

	if hasStartupCost || hasTotalCost {
		costPart := fmt.Sprintf("(cost=%.2f..%.2f rows=%d",
			asFloat(m["Startup Cost"]), asFloat(m["Total Cost"]), asUint64(m["Plan Rows"]))

		if _, hasWidth := m["Plan Width"]; hasWidth {
			costPart += fmt.Sprintf(" width=%d", asUint64(m["Plan Width"]))
		}

		costPart += ")"
		parts = append(parts, costPart)
	}

	_, hasActualStart := m["Actual Startup Time"]
	_, hasActualTotal := m["Actual Total Time"]
	loops := asUint64(m["Actual Loops"])

	if hasActualStart || hasActualTotal || loops > 0 {
		parts = append(parts, fmt.Sprintf("(actual time=%.3f..%.3f rows=%d loops=%d)",
			asFloat(m["Actual Startup Time"]), asFloat(m["Actual Total Time"]),
			asUint64(m["Actual Rows"]), loops))
	}

	return strings.Join(parts, " ")
}

func renderNodeConditions(sb *strings.Builder, m map[string]any, indent string) {
	if out := asStringSlice(m["Output"]); len(out) > 0 {
		fmt.Fprintf(sb, "%sOutput: %s\n", indent, strings.Join(out, ", "))
	}

	if sortKey := asStringSlice(m["Sort Key"]); len(sortKey) > 0 {
		fmt.Fprintf(sb, "%sSort Key: %s\n", indent, strings.Join(sortKey, ", "))
	}

	if sortMethod := asString(m["Sort Method"]); sortMethod != "" {
		spaceType := asString(m["Sort Space Type"])
		spaceUsed := asUint64(m["Sort Space Used"])

		if spaceType != "" && spaceUsed > 0 {
			fmt.Fprintf(sb, "%sSort Method: %s  %s: %dkB\n", indent, sortMethod, spaceType, spaceUsed)
		} else {
			fmt.Fprintf(sb, "%sSort Method: %s\n", indent, sortMethod)
		}
	}

	if groupKey := asStringSlice(m["Group Key"]); len(groupKey) > 0 {
		fmt.Fprintf(sb, "%sGroup Key: %s\n", indent, strings.Join(groupKey, ", "))
	}

	stringFields := []struct {
		key   string
		label string
	}{
		{"Hash Cond", "Hash Cond"},
		{"Merge Cond", "Merge Cond"},
		{"Join Filter", "Join Filter"},
		{"Index Cond", "Index Cond"},
		{"Recheck Cond", "Recheck Cond"},
		{"TID Cond", "TID Cond"},
		{"Filter", "Filter"},
		{"One-Time Filter", "One-Time Filter"},
	}

	for _, f := range stringFields {
		if val := asString(m[f.key]); val != "" {
			fmt.Fprintf(sb, "%s%s: %s\n", indent, f.label, val)
		}
	}

	removedFields := []struct {
		key   string
		label string
	}{
		{"Rows Removed by Join Filter", "Rows Removed by Join Filter"},
		{"Rows Removed by Index Recheck", "Rows Removed by Index Recheck"},
		{"Rows Removed by Filter", "Rows Removed by Filter"},
	}

	for _, f := range removedFields {
		if val := asUint64(m[f.key]); val > 0 {
			fmt.Fprintf(sb, "%s%s: %d\n", indent, f.label, val)
		}
	}
}

func renderNodeExecutionDetails(sb *strings.Builder, m map[string]any, indent string) {
	if _, ok := m["Heap Fetches"]; ok {
		fmt.Fprintf(sb, "%sHeap Fetches: %d\n", indent, asUint64(m["Heap Fetches"]))
	}

	exactBlocks := asUint64(m["Exact Heap Blocks"])
	lossyBlocks := asUint64(m["Lossy Heap Blocks"])

	if exactBlocks > 0 || lossyBlocks > 0 {
		var heapParts []string

		if exactBlocks > 0 {
			heapParts = append(heapParts, fmt.Sprintf("exact=%d", exactBlocks))
		}

		if lossyBlocks > 0 {
			heapParts = append(heapParts, fmt.Sprintf("lossy=%d", lossyBlocks))
		}

		fmt.Fprintf(sb, "%sHeap Blocks: %s\n", indent, strings.Join(heapParts, " "))
	}

	if _, hasBuckets := m["Hash Buckets"]; hasBuckets {
		fmt.Fprintf(sb, "%sBuckets: %d  Batches: %d  Memory Usage: %dkB\n",
			indent, asUint64(m["Hash Buckets"]), asUint64(m["Hash Batches"]), asUint64(m["Peak Memory Usage"]))
	}

	if _, ok := m["Workers Planned"]; ok {
		fmt.Fprintf(sb, "%sWorkers Planned: %d\n", indent, asUint64(m["Workers Planned"]))
	}

	if _, ok := m["Workers Launched"]; ok {
		fmt.Fprintf(sb, "%sWorkers Launched: %d\n", indent, asUint64(m["Workers Launched"]))
	}
}

func renderNodeBuffers(sb *strings.Builder, m map[string]any, indent string) {
	var groups []string

	if shared := formatBufferGroup("shared",
		asUint64(m["Shared Hit Blocks"]),
		asUint64(m["Shared Read Blocks"]),
		asUint64(m["Shared Dirtied Blocks"]),
		asUint64(m["Shared Written Blocks"]),
	); shared != "" {
		groups = append(groups, shared)
	}

	if local := formatBufferGroup("local",
		asUint64(m["Local Hit Blocks"]),
		asUint64(m["Local Read Blocks"]),
		asUint64(m["Local Dirtied Blocks"]),
		asUint64(m["Local Written Blocks"]),
	); local != "" {
		groups = append(groups, local)
	}

	if temp := formatTempBufferGroup(
		asUint64(m["Temp Read Blocks"]),
		asUint64(m["Temp Written Blocks"]),
	); temp != "" {
		groups = append(groups, temp)
	}

	if len(groups) > 0 {
		fmt.Fprintf(sb, "%sBuffers: %s\n", indent, strings.Join(groups, ", "))
	}
}

func formatBufferGroup(label string, hit, read, dirtied, written uint64) string {
	var parts []string

	if hit > 0 {
		parts = append(parts, fmt.Sprintf("hit=%d", hit))
	}

	if read > 0 {
		parts = append(parts, fmt.Sprintf("read=%d", read))
	}

	if dirtied > 0 {
		parts = append(parts, fmt.Sprintf("dirtied=%d", dirtied))
	}

	if written > 0 {
		parts = append(parts, fmt.Sprintf("written=%d", written))
	}

	if len(parts) == 0 {
		return ""
	}

	return label + " " + strings.Join(parts, " ")
}

func formatTempBufferGroup(read, written uint64) string {
	var parts []string

	if read > 0 {
		parts = append(parts, fmt.Sprintf("read=%d", read))
	}

	if written > 0 {
		parts = append(parts, fmt.Sprintf("written=%d", written))
	}

	if len(parts) == 0 {
		return ""
	}

	return "temp " + strings.Join(parts, " ")
}

func renderNodeIOTimings(sb *strings.Builder, m map[string]any, indent string) {
	readMS := asOptionalFloat(m, "Shared I/O Read Time", "I/O Read Time")
	writeMS := asOptionalFloat(m, "Shared I/O Write Time", "I/O Write Time")

	if !hasPositiveIOTiming(readMS, writeMS) {
		return
	}

	var parts []string

	if readMS != nil {
		parts = append(parts, fmt.Sprintf("read=%.3f", *readMS))
	}

	if writeMS != nil {
		parts = append(parts, fmt.Sprintf("write=%.3f", *writeMS))
	}

	fmt.Fprintf(sb, "%sI/O Timings: %s\n", indent, strings.Join(parts, " "))
}

func asOptionalFloat(m map[string]any, keys ...string) *float64 {
	for _, key := range keys {
		raw, ok := m[key]
		if !ok || raw == nil {
			continue
		}

		v := asFloat(raw)

		return &v
	}

	return nil
}

func asBool(v any) bool {
	b, _ := v.(bool)

	return b
}

func asStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok || len(raw) == 0 {
		return nil
	}

	out := make([]string, 0, len(raw))

	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}

	return out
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
		f, _ := strconv.ParseFloat(val, floatBitSize)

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
		u, _ := strconv.ParseUint(val.String(), decimalBase, uintBitSize)

		return u
	case string:
		u, _ := strconv.ParseUint(val, decimalBase, uintBitSize)

		return u
	default:
		return 0
	}
}
