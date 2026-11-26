/*
2026 © Postgres.ai
*/

package joe

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleAnalyzeJSON = `[{
  "Plan": {
    "Node Type": "Limit",
    "Parallel Aware": false,
    "Startup Cost": 12.50,
    "Total Cost": 45.25,
    "Plan Rows": 10,
    "Plan Width": 48,
    "Actual Startup Time": 1.200,
    "Actual Total Time": 4.500,
    "Actual Rows": 10,
    "Actual Loops": 1,
    "Shared Hit Blocks": 120,
    "Shared Read Blocks": 30,
    "Shared Dirtied Blocks": 2,
    "Shared Written Blocks": 1,
    "Temp Read Blocks": 4,
    "Temp Written Blocks": 5,
    "Shared I/O Read Time": 2.400,
    "Plans": [
      {
        "Node Type": "Index Scan",
        "Parent Relationship": "Outer",
        "Scan Direction": "Forward",
        "Index Name": "idx_orders_user_id",
        "Relation Name": "orders",
        "Alias": "orders",
        "Startup Cost": 0.43,
        "Total Cost": 40.00,
        "Plan Rows": 100,
        "Plan Width": 48,
        "Actual Startup Time": 0.800,
        "Actual Total Time": 3.200,
        "Actual Rows": 10,
        "Actual Loops": 1,
        "Index Cond": "(user_id = 42)",
        "Shared Hit Blocks": 100,
        "Shared Read Blocks": 25,
        "Shared Dirtied Blocks": 2,
        "Shared Written Blocks": 1,
        "Temp Read Blocks": 0,
        "Temp Written Blocks": 0,
        "Shared I/O Read Time": 2.400
      }
    ]
  },
  "Planning Time": 0.350,
  "Execution Time": 4.820
}]`

func TestJoeFormatPlanJSON_PGExplainAndBuffersFirstTree(t *testing.T) {
	resp, err := FormatPlanJSON([]byte(sampleAnalyzeJSON))
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.FallbackUsed)

	// Rendered text via pgexplain contains node names, index, and buffers.
	assert.Contains(t, resp.PlanText, "Limit")
	assert.Contains(t, resp.PlanText, "Index Scan using idx_orders_user_id on orders")
	assert.Contains(t, resp.PlanText, "Buffers: shared hit=120 read=30 dirtied=2 written=1")
	assert.Contains(t, resp.StatsText, "Shared buffers:")

	// Summary metrics match root plan + timings.
	assert.InDelta(t, 4.820, resp.Summary.ExecutionTimeMS, 0.0001)
	assert.InDelta(t, 0.350, resp.Summary.PlanningTimeMS, 0.0001)
	assert.InDelta(t, 5.170, resp.Summary.TotalTimeMS, 0.0001)
	assert.Equal(t, uint64(120), resp.Summary.SharedHitBlocks)
	assert.Equal(t, uint64(30), resp.Summary.SharedReadBlocks)
	assert.Equal(t, uint64(2), resp.Summary.SharedDirtiedBlocks)
	assert.Equal(t, uint64(1), resp.Summary.SharedWrittenBlocks)
	assert.Equal(t, uint64(4), resp.Summary.TempReadBlocks)
	assert.Equal(t, uint64(5), resp.Summary.TempWrittenBlocks)
	assert.Equal(t, uint64(162), resp.Summary.TotalBufferBlocks)

	// Buffers-first tree has both inclusive and exclusive counts.
	require.NotNil(t, resp.Tree)
	assert.Equal(t, "Limit", resp.Tree.NodeType)
	assert.Equal(t, uint64(153), resp.Tree.Buffers.TotalShared)
	assert.Equal(t, uint64(25), resp.Tree.Buffers.ExclusiveShared)
	assert.Equal(t, uint64(9), resp.Tree.Buffers.TotalTemp)
	assert.Equal(t, uint64(9), resp.Tree.Buffers.ExclusiveTemp)
	assert.InDelta(t, 1.300, resp.Tree.ExclusiveTimeMS, 0.001)
	require.NotNil(t, resp.Tree.IOReadTimeMS)
	assert.InDelta(t, 2.400, *resp.Tree.IOReadTimeMS, 0.001)

	require.Len(t, resp.Tree.Children, 1)
	child := resp.Tree.Children[0]
	assert.Equal(t, "Index Scan", child.NodeType)
	assert.Equal(t, "idx_orders_user_id", child.IndexName)
	assert.Equal(t, uint64(128), child.Buffers.TotalShared)
	assert.Equal(t, uint64(128), child.Buffers.ExclusiveShared)
}

func TestJoeFormatPlanJSON_FallbackOnVaryingStructure(t *testing.T) {
	// Negative signed Query Identifier causes pgexplain (uint64) to fail; fallback must succeed cleanly.
	negativeQueryIDJSON := `[{
	  "Plan": {
	    "Node Type": "Limit",
	    "Startup Cost": 0.00,
	    "Total Cost": 120.00,
	    "Plan Rows": 10,
	    "Actual Total Time": 8.250,
	    "Actual Rows": 10,
	    "Actual Loops": 1,
	    "Plans": [
	      {
	        "Node Type": "Seq Scan",
	        "Relation Name": "events",
	        "Index Name": "idx_events",
	        "Index Cond": "(id = 1)",
	        "Startup Cost": 0.00,
	        "Total Cost": 120.00,
	        "Plan Rows": 500,
	        "Actual Total Time": 8.250,
	        "Actual Rows": 480,
	        "Actual Loops": 1,
	        "Filter": "(tenant_id = 7)",
	        "Rows Removed by Filter": 20,
	        "Shared Hit Blocks": 40,
	        "Shared Read Blocks": 12,
	        "Temp Read Blocks": 3,
	        "Temp Written Blocks": 2
	      }
	    ]
	  },
	  "Query Identifier": -4521890123456,
	  "Planning Time": 0.120,
	  "Execution Time": 8.400
	}]`

	resp, err := FormatPlanJSON([]byte(negativeQueryIDJSON))
	require.NoError(t, err)
	assert.True(t, resp.FallbackUsed)
	assert.Contains(t, resp.PlanText, "Seq Scan using idx_events on events")
	assert.Contains(t, resp.PlanText, "Buffers: shared hit=40 read=12")
	assert.Contains(t, resp.PlanText, "Buffers: temp read=3 written=2")
	assert.True(t, resp.Summary.ContainsSeqScan)
	assert.Equal(t, uint64(40), resp.Summary.SharedHitBlocks)
	assert.Equal(t, uint64(12), resp.Summary.SharedReadBlocks)
	assert.InDelta(t, 8.400, resp.Summary.ExecutionTimeMS, 0.001)

	// Single JSON object (not wrapped in an array) and JSON-encoded string are both accepted.
	singleObj := `{"Plan":{"Node Type":"Result","Actual Total Time":0.01,"Actual Rows":1,"Actual Loops":1},"Execution Time":0.02}`
	singleResp, err := FormatPlanJSON([]byte(singleObj))
	require.NoError(t, err)
	assert.Equal(t, "Result", singleResp.Tree.NodeType)

	encodedStr, err := json.Marshal(singleObj)
	require.NoError(t, err)
	strResp, err := FormatPlanJSON(encodedStr)
	require.NoError(t, err)
	assert.Equal(t, "Result", strResp.Tree.NodeType)

	// Invalid inputs fail with 400.
	for _, bad := range []string{"", `{not json`, `"not json"`, `123`, `[]`, `[{"foo": "bar"}]`} {
		_, err = FormatPlanJSON([]byte(bad))
		require.Error(t, err, "payload %q should fail", bad)
	}
}

func TestJoeFormatConversionHelpers(t *testing.T) {
	assert.Equal(t, "abc", asString("abc"))
	assert.Equal(t, "", asString(123))

	assert.InDelta(t, 1.5, asFloat(1.5), 0.001)
	assert.InDelta(t, 7.0, asFloat(int64(7)), 0.001)
	assert.InDelta(t, 2.25, asFloat(json.Number("2.25")), 0.001)
	assert.InDelta(t, 3.5, asFloat("3.5"), 0.001)
	assert.InDelta(t, 0.0, asFloat(true), 0.001)

	assert.Equal(t, uint64(5), asUint64(5.0))
	assert.Equal(t, uint64(0), asUint64(-1.0))
	assert.Equal(t, uint64(6), asUint64(int64(6)))
	assert.Equal(t, uint64(0), asUint64(int64(-2)))
	assert.Equal(t, uint64(7), asUint64(uint64(7)))
	assert.Equal(t, uint64(8), asUint64(json.Number("8")))
	assert.Equal(t, uint64(9), asUint64("9"))
	assert.Equal(t, uint64(0), asUint64(false))
}
