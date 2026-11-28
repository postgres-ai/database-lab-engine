/*
2026 © Postgres.ai
*/

package joe

import (
	"encoding/json"
	"os/exec"
	"strings"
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

const richGatherSortJoinPlanJSON = `[{
  "Plan": {
    "Node Type": "Gather",
    "Parallel Aware": false,
    "Startup Cost": 1000.00,
    "Total Cost": 2500.00,
    "Plan Rows": 50,
    "Plan Width": 40,
    "Actual Startup Time": 10.500,
    "Actual Total Time": 120.500,
    "Actual Rows": 90,
    "Actual Loops": 1,
    "Workers Planned": 2,
    "Workers Launched": 2,
    "Shared Hit Blocks": 200,
    "Shared Read Blocks": 40,
    "Local Hit Blocks": 7,
    "Local Read Blocks": 3,
    "Temp Read Blocks": 8,
    "Temp Written Blocks": 9,
    "I/O Read Time": 12.345,
    "I/O Write Time": 1.250,
    "Plans": [
      {
        "Node Type": "Sort",
        "Parallel Aware": false,
        "Startup Cost": 900.00,
        "Total Cost": 950.00,
        "Plan Rows": 50,
        "Plan Width": 40,
        "Actual Startup Time": 100.100,
        "Actual Total Time": 101.200,
        "Actual Rows": 30,
        "Actual Loops": 3,
        "Sort Key": ["o.created_at DESC", "o.id"],
        "Sort Method": "quicksort",
        "Sort Space Used": 42,
        "Sort Space Type": "Memory",
        "Local Hit Blocks": 7,
        "Local Read Blocks": 3,
        "I/O Read Time": 12.345,
        "I/O Write Time": null,
        "Plans": [
          {
            "Node Type": "Hash Join",
            "Join Type": "Left",
            "Parallel Aware": true,
            "Startup Cost": 50.00,
            "Total Cost": 800.00,
            "Plan Rows": 50,
            "Plan Width": 40,
            "Actual Startup Time": 5.000,
            "Actual Total Time": 80.000,
            "Actual Rows": 30,
            "Actual Loops": 3,
            "Hash Cond": "(o.user_id = u.id)",
            "Join Filter": "(o.amount > u.min_amount)",
            "Rows Removed by Join Filter": 12,
            "Plans": [
              {
                "Node Type": "Index Only Scan",
                "Scan Direction": "Backward",
                "Index Name": "idx_orders_created",
                "Relation Name": "orders",
                "Alias": "o",
                "Startup Cost": 0.43,
                "Total Cost": 300.00,
                "Plan Rows": 100,
                "Plan Width": 24,
                "Actual Startup Time": 0.100,
                "Actual Total Time": 12.000,
                "Actual Rows": 42,
                "Actual Loops": 3,
                "Index Cond": "(o.tenant_id = 7)",
                "Heap Fetches": 5,
                "Shared Hit Blocks": 120
              },
              {
                "Node Type": "Hash",
                "Parallel Aware": true,
                "Startup Cost": 10.00,
                "Total Cost": 10.00,
                "Plan Rows": 20,
                "Plan Width": 16,
                "Actual Startup Time": 1.000,
                "Actual Total Time": 1.100,
                "Actual Rows": 20,
                "Actual Loops": 3,
                "Hash Buckets": 1024,
                "Hash Batches": 1,
                "Peak Memory Usage": 16,
                "Plans": [
                  {
                    "Node Type": "Bitmap Heap Scan",
                    "Relation Name": "users",
                    "Alias": "u",
                    "Startup Cost": 4.00,
                    "Total Cost": 10.00,
                    "Plan Rows": 20,
                    "Plan Width": 16,
                    "Actual Startup Time": 0.200,
                    "Actual Total Time": 0.800,
                    "Actual Rows": 20,
                    "Actual Loops": 3,
                    "Recheck Cond": "(u.active = true)",
                    "Exact Heap Blocks": 4,
                    "Shared Hit Blocks": 80,
                    "Shared Read Blocks": 40
                  }
                ]
              }
            ]
          }
        ]
      }
    ]
  },
  "Planning Time": 0.500,
  "Execution Time": 121.000
}]`

func TestJoeFormatPlanJSON_NativeRendererAndBuffersFirstTree(t *testing.T) {
	resp, err := FormatPlanJSON([]byte(sampleAnalyzeJSON))
	require.NoError(t, err)
	require.NotNil(t, resp)

	// Rendered text contains full PostgreSQL EXPLAIN detail, per-loop startup..total, and buffers.
	assert.Contains(t, resp.PlanText, "Limit  (cost=12.50..45.25 rows=10 width=48) (actual time=1.200..4.500 rows=10 loops=1)")
	assert.Contains(t, resp.PlanText, "Index Scan using idx_orders_user_id on orders  (cost=0.43..40.00 rows=100 width=48) (actual time=0.800..3.200 rows=10 loops=1)")
	assert.Contains(t, resp.PlanText, "Index Cond: (user_id = 42)")
	assert.Contains(t, resp.PlanText, "Buffers: shared hit=120 read=30 dirtied=2 written=1, temp read=4 written=5")
	assert.Contains(t, resp.PlanText, "I/O Timings: read=2.400")
	assert.Contains(t, resp.StatsText, "Shared buffers: hit=120 read=30 dirtied=2 written=1")
	assert.Contains(t, resp.StatsText, "Temp buffers: read=4 written=5")
	assert.Contains(t, resp.StatsText, "I/O Timings: read=2.400 ms, write=0.000 ms")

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

func TestJoeFormatPlanJSON_RichPlanDetailAndPG16IOTimings(t *testing.T) {
	resp, err := FormatPlanJSON([]byte(richGatherSortJoinPlanJSON))
	require.NoError(t, err)
	require.NotNil(t, resp)

	// Verify exact per-loop actual time (100.100..101.200, NOT 303.600) and all rich PG EXPLAIN fields.
	assert.Contains(t, resp.PlanText, "Gather  (cost=1000.00..2500.00 rows=50 width=40) (actual time=10.500..120.500 rows=90 loops=1)")
	assert.Contains(t, resp.PlanText, "Workers Planned: 2")
	assert.Contains(t, resp.PlanText, "Workers Launched: 2")
	assert.Contains(t, resp.PlanText, "->  Sort  (cost=900.00..950.00 rows=50 width=40) (actual time=100.100..101.200 rows=30 loops=3)")
	assert.NotContains(t, resp.PlanText, "303.600")
	assert.Contains(t, resp.PlanText, "Sort Key: o.created_at DESC, o.id")
	assert.Contains(t, resp.PlanText, "Sort Method: quicksort  Memory: 42kB")
	assert.Contains(t, resp.PlanText, "Parallel Hash Left Join")
	assert.Contains(t, resp.PlanText, "Hash Cond: (o.user_id = u.id)")
	assert.Contains(t, resp.PlanText, "Join Filter: (o.amount > u.min_amount)")
	assert.Contains(t, resp.PlanText, "Rows Removed by Join Filter: 12")
	assert.Contains(t, resp.PlanText, "Index Only Scan Backward using idx_orders_created on orders o")
	assert.Contains(t, resp.PlanText, "Heap Fetches: 5")
	assert.Contains(t, resp.PlanText, "Buckets: 1024  Batches: 1  Memory Usage: 16kB")
	assert.Contains(t, resp.PlanText, "Bitmap Heap Scan on users u")
	assert.Contains(t, resp.PlanText, "Recheck Cond: (u.active = true)")
	assert.Contains(t, resp.PlanText, "Heap Blocks: exact=4")
	assert.Contains(t, resp.PlanText, "local hit=7 read=3")
	assert.Contains(t, resp.PlanText, "I/O Timings: read=12.345 write=1.250")

	// PG16 I/O read/write times and JSON null handling on child Sort node.
	require.NotNil(t, resp.Tree.IOReadTimeMS)
	require.NotNil(t, resp.Tree.IOWriteTimeMS)
	assert.InDelta(t, 12.345, *resp.Tree.IOReadTimeMS, 0.001)
	assert.InDelta(t, 1.250, *resp.Tree.IOWriteTimeMS, 0.001)
	require.Len(t, resp.Tree.Children, 1)
	assert.NotNil(t, resp.Tree.Children[0].IOReadTimeMS)
	assert.Nil(t, resp.Tree.Children[0].IOWriteTimeMS)

	// StatsText includes local, temp, and I/O timings.
	assert.Contains(t, resp.StatsText, "Temp buffers: read=8 written=9")
	assert.Contains(t, resp.StatsText, "Local buffers: hit=7 read=3 dirtied=0 written=0")
	assert.Contains(t, resp.StatsText, "I/O Timings: read=12.345 ms, write=1.250 ms")
}

func TestJoeFormatPlanJSON_NegativeQueryIDAndInputShapes(t *testing.T) {
	// Negative signed Query Identifier and varying JSON wrapper shapes must parse cleanly.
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
	assert.Contains(t, resp.PlanText, "->  Seq Scan on events  (cost=0.00..120.00 rows=500)")
	assert.NotContains(t, resp.PlanText, "using idx_events")
	assert.Contains(t, resp.PlanText, "Rows Removed by Filter: 20")
	assert.Contains(t, resp.PlanText, "Buffers: shared hit=40 read=12, temp read=3 written=2")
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

func TestJoeFormatPlanJSON_GoldenNestedPlanText(t *testing.T) {
	const nestedPlanJSON = `[{
	  "Plan": {
	    "Node Type": "ModifyTable", "Operation": "Update", "Relation Name": "orders", "Alias": "o",
	    "Startup Cost": 45.10, "Total Cost": 98.75, "Plan Rows": 0, "Plan Width": 0,
	    "Actual Startup Time": 1.250, "Actual Total Time": 1.250, "Actual Rows": 0, "Actual Loops": 1,
	    "Shared Hit Blocks": 31, "Shared Dirtied Blocks": 2,
	    "Plans": [
	      {
	        "Node Type": "Aggregate", "Strategy": "Hashed", "Partial Mode": "Simple",
	        "Parent Relationship": "InitPlan", "Subplan Name": "CTE recent",
	        "Startup Cost": 30.00, "Total Cost": 32.00, "Plan Rows": 200, "Plan Width": 12,
	        "Group Key": ["e.user_id"],
	        "Plans": [
	          {
	            "Node Type": "Seq Scan", "Parent Relationship": "Outer", "Relation Name": "events", "Alias": "e",
	            "Startup Cost": 0.00, "Total Cost": 25.00, "Plan Rows": 1000, "Plan Width": 4,
	            "Filter": "(e.kind = 'purchase'::text)", "Rows Removed by Filter": 40
	          }
	        ]
	      },
	      {
	        "Node Type": "Hash Join", "Join Type": "Inner", "Parent Relationship": "Outer",
	        "Startup Cost": 13.10, "Total Cost": 66.75, "Plan Rows": 5, "Plan Width": 42,
	        "Hash Cond": "(o.user_id = r.user_id)",
	        "Plans": [
	          {
	            "Node Type": "Seq Scan", "Parent Relationship": "Outer", "Relation Name": "orders", "Alias": "o",
	            "Startup Cost": 0.00, "Total Cost": 22.00, "Plan Rows": 1200, "Plan Width": 10
	          },
	          {
	            "Node Type": "Hash", "Parent Relationship": "Inner",
	            "Startup Cost": 12.00, "Total Cost": 12.00, "Plan Rows": 200, "Plan Width": 36,
	            "Hash Buckets": 1024, "Hash Batches": 1, "Peak Memory Usage": 9,
	            "Plans": [
	              {
	                "Node Type": "CTE Scan", "Parent Relationship": "Outer", "CTE Name": "recent", "Alias": "r",
	                "Startup Cost": 0.00, "Total Cost": 4.00, "Plan Rows": 200, "Plan Width": 36
	              },
	              {
	                "Node Type": "Function Scan", "Parent Relationship": "Inner", "Function Name": "generate_series", "Alias": "g",
	                "Startup Cost": 0.00, "Total Cost": 0.10, "Plan Rows": 10, "Plan Width": 4
	              }
	            ]
	          }
	        ]
	      }
	    ]
	  },
	  "Planning Time": 0.310,
	  "Execution Time": 1.400
	}]`

	const want = `Update on orders o  (cost=45.10..98.75 rows=0 width=0) (actual time=1.250..1.250 rows=0 loops=1)
  Buffers: shared hit=31 dirtied=2
  CTE recent
    ->  HashAggregate  (cost=30.00..32.00 rows=200 width=12)
          Group Key: e.user_id
          ->  Seq Scan on events e  (cost=0.00..25.00 rows=1000 width=4)
                Filter: (e.kind = 'purchase'::text)
                Rows Removed by Filter: 40
  ->  Hash Join  (cost=13.10..66.75 rows=5 width=42)
        Hash Cond: (o.user_id = r.user_id)
        ->  Seq Scan on orders o  (cost=0.00..22.00 rows=1200 width=10)
        ->  Hash  (cost=12.00..12.00 rows=200 width=36)
              Buckets: 1024  Batches: 1  Memory Usage: 9kB
              ->  CTE Scan on recent r  (cost=0.00..4.00 rows=200 width=36)
              ->  Function Scan on generate_series g  (cost=0.00..0.10 rows=10 width=4)
Planning Time: 0.310 ms
Execution Time: 1.400 ms
`

	resp, err := FormatPlanJSON([]byte(nestedPlanJSON))
	require.NoError(t, err)
	assert.Equal(t, want, resp.PlanText)
}

func TestBuildNodeHeader(t *testing.T) {
	testCases := []struct {
		name string
		node map[string]any
		want string
	}{
		{name: "insert", node: map[string]any{"Node Type": "ModifyTable", "Operation": "Insert", "Relation Name": "orders"}, want: "Insert on orders"},
		{name: "delete with alias", node: map[string]any{"Node Type": "ModifyTable", "Operation": "Delete", "Relation Name": "orders", "Alias": "o"},
			want: "Delete on orders o"},
		{name: "merge with schema", node: map[string]any{"Node Type": "ModifyTable", "Operation": "Merge", "Schema": "sales", "Relation Name": "orders"},
			want: "Merge on sales.orders"},
		{name: "plain aggregate", node: map[string]any{"Node Type": "Aggregate", "Strategy": "Plain"}, want: "Aggregate"},
		{name: "sorted aggregate", node: map[string]any{"Node Type": "Aggregate", "Strategy": "Sorted"}, want: "GroupAggregate"},
		{name: "mixed aggregate", node: map[string]any{"Node Type": "Aggregate", "Strategy": "Mixed"}, want: "MixedAggregate"},
		{name: "partial hashed aggregate", node: map[string]any{"Node Type": "Aggregate", "Strategy": "Hashed", "Partial Mode": "Partial"},
			want: "Partial HashAggregate"},
		{name: "finalize sorted aggregate", node: map[string]any{"Node Type": "Aggregate", "Strategy": "Sorted", "Partial Mode": "Finalize"},
			want: "Finalize GroupAggregate"},
		{name: "hashed setop", node: map[string]any{"Node Type": "SetOp", "Strategy": "Hashed", "Command": "Except"}, want: "HashSetOp Except"},
		{name: "sorted setop", node: map[string]any{"Node Type": "SetOp", "Strategy": "Sorted", "Command": "Intersect All"}, want: "SetOp Intersect All"},
		{name: "cte scan", node: map[string]any{"Node Type": "CTE Scan", "CTE Name": "recent", "Alias": "r"}, want: "CTE Scan on recent r"},
		{name: "cte scan with the same alias", node: map[string]any{"Node Type": "CTE Scan", "CTE Name": "recent", "Alias": "recent"},
			want: "CTE Scan on recent"},
		{name: "worktable scan", node: map[string]any{"Node Type": "WorkTable Scan", "CTE Name": "tree", "Alias": "t"}, want: "WorkTable Scan on tree t"},
		{name: "function scan", node: map[string]any{"Node Type": "Function Scan", "Function Name": "generate_series", "Alias": "g"},
			want: "Function Scan on generate_series g"},
		{name: "table function scan", node: map[string]any{"Node Type": "Table Function Scan", "Table Function Name": "xmltable", "Alias": "x"},
			want: "Table Function Scan on xmltable x"},
		{name: "named tuplestore scan", node: map[string]any{"Node Type": "Named Tuplestore Scan", "Tuplestore Name": "new_rows", "Alias": "n"},
			want: "Named Tuplestore Scan on new_rows n"},
		{name: "subquery scan", node: map[string]any{"Node Type": "Subquery Scan", "Alias": "sub"}, want: "Subquery Scan on sub"},
		{name: "values scan", node: map[string]any{"Node Type": "Values Scan", "Alias": "*VALUES*"}, want: `Values Scan on "*VALUES*"`},
		{name: "mixed case relation", node: map[string]any{"Node Type": "Seq Scan", "Relation Name": "Orders", "Alias": "Orders"}, want: `Seq Scan on "Orders"`},
		{name: "backward index scan", node: map[string]any{"Node Type": "Index Scan", "Scan Direction": "Backward", "Index Name": "orders_pkey",
			"Relation Name": "orders"}, want: "Index Scan Backward using orders_pkey on orders"},
		{name: "bitmap index scan", node: map[string]any{"Node Type": "Bitmap Index Scan", "Index Name": "orders_user_idx"},
			want: "Bitmap Index Scan on orders_user_idx"},
		{name: "index name on a node that prints none", node: map[string]any{"Node Type": "Seq Scan", "Index Name": "idx", "Relation Name": "events"},
			want: "Seq Scan on events"},
		{name: "left hash join", node: map[string]any{"Node Type": "Hash Join", "Join Type": "Left"}, want: "Hash Left Join"},
		{name: "parallel seq scan", node: map[string]any{"Node Type": "Seq Scan", "Parallel Aware": true, "Relation Name": "orders"},
			want: "Parallel Seq Scan on orders"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, buildNodeHeader(tc.node))
		})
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

func TestDatabaseLabBinaryHasNoAGPLImport(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "../../cmd/database-lab")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go list -deps failed: %s", string(out))

	for _, pkg := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		assert.False(
			t,
			strings.HasPrefix(strings.TrimSpace(pkg), "gitlab.com/postgres-ai/database-lab/v3/joe/"),
			"Apache-2.0 cmd/database-lab must not transitively import AGPL package %q",
			pkg,
		)
	}
}
