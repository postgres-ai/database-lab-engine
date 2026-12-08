/*
2026 © Postgres.ai
*/

// Package joe provides an embedded Joe SQL optimization service inside dblab-server.
package joe

import (
	"encoding/json"
	"time"
)

const (
	// CommandExplain marks an explain (analyze) history entry.
	CommandExplain = "explain"
	// CommandPlan marks an explain (no analyze) history entry.
	CommandPlan = "plan"
	// CommandExec marks a DDL/DML execution history entry.
	CommandExec = "exec"
	// CommandReset marks a clone reset history entry.
	CommandReset = "reset"
)

// Session represents a user's Joe experimentation session bound to a clone.
type Session struct {
	ID           string    `json:"id"`
	User         string    `json:"user"`
	Name         string    `json:"name"`
	CloneID      string    `json:"clone_id"`
	Branch       string    `json:"branch,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	HistoryCount int       `json:"history_count"`
	// CloneCreated reports that the engine created the session's clone; it destroys the clone once no
	// session uses it.
	CloneCreated bool `json:"clone_created"`
}

// CreateSessionRequest describes parameters for creating a Joe session. Without CloneID the engine
// creates a clone for the session, from SnapshotID or from the head of Branch (the default branch when
// both are empty).
type CreateSessionRequest struct {
	User       string `json:"user,omitempty"`
	Name       string `json:"name,omitempty"`
	CloneID    string `json:"clone_id,omitempty"`
	Branch     string `json:"branch,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
}

// UpdateSessionRequest describes parameters for updating a Joe session. The engine turns a Branch
// without CloneID into a new clone on the head of that branch.
type UpdateSessionRequest struct {
	Name    *string `json:"name,omitempty"`
	CloneID *string `json:"clone_id,omitempty"`
	Branch  *string `json:"branch,omitempty"`
}

// ExplainRequest describes parameters for POST /joe/explain.
type ExplainRequest struct {
	SessionID            string          `json:"session_id,omitempty"`
	CloneID              string          `json:"clone_id,omitempty"`
	Query                string          `json:"query"`
	Buffers              *bool           `json:"buffers,omitempty"`
	Costs                *bool           `json:"costs,omitempty"`
	Timing               *bool           `json:"timing,omitempty"`
	WAL                  *bool           `json:"wal,omitempty"`
	Settings             *bool           `json:"settings,omitempty"`
	Verbose              *bool           `json:"verbose,omitempty"`
	Passes               int             `json:"passes,omitempty"`
	Role                 string          `json:"role,omitempty"`
	Username             string          `json:"username,omitempty"`
	ImpersonateJWTClaims json.RawMessage `json:"impersonate_jwt_claims,omitempty"`
}

// ExplainPass holds the output of a single explain pass (e.g., cold or warm).
type ExplainPass struct {
	Pass       int             `json:"pass"`
	Label      string          `json:"label"`
	PlanJSON   json.RawMessage `json:"plan_json"`
	PlanText   string          `json:"plan_text"`
	Summary    PlanSummary     `json:"summary"`
	ExecutedAt time.Time       `json:"executed_at"`
}

// ExplainResponse describes the structured response of POST /joe/explain.
type ExplainResponse struct {
	SessionID   string          `json:"session_id,omitempty"`
	CloneID     string          `json:"clone_id"`
	Fingerprint string          `json:"fingerprint"`
	Query       string          `json:"query"`
	PlanJSON    json.RawMessage `json:"plan_json"`
	PlanText    string          `json:"plan_text"`
	StatsText   string          `json:"stats_text,omitempty"`
	Summary     PlanSummary     `json:"summary"`
	Tree        *PlanTreeNode   `json:"tree,omitempty"`
	Passes      []ExplainPass   `json:"passes"`
	ExecutedAt  time.Time       `json:"executed_at"`
}

// PlanRequest describes parameters for POST /joe/plan (explain without analyze).
type PlanRequest struct {
	SessionID            string          `json:"session_id,omitempty"`
	CloneID              string          `json:"clone_id,omitempty"`
	Query                string          `json:"query"`
	Costs                *bool           `json:"costs,omitempty"`
	Verbose              *bool           `json:"verbose,omitempty"`
	Settings             *bool           `json:"settings,omitempty"`
	Role                 string          `json:"role,omitempty"`
	Username             string          `json:"username,omitempty"`
	ImpersonateJWTClaims json.RawMessage `json:"impersonate_jwt_claims,omitempty"`
}

// PlanResponse describes the structured response of POST /joe/plan.
type PlanResponse struct {
	SessionID   string          `json:"session_id,omitempty"`
	CloneID     string          `json:"clone_id"`
	Fingerprint string          `json:"fingerprint"`
	Query       string          `json:"query"`
	PlanJSON    json.RawMessage `json:"plan_json"`
	PlanText    string          `json:"plan_text"`
	Summary     PlanSummary     `json:"summary"`
	Tree        *PlanTreeNode   `json:"tree,omitempty"`
	ExecutedAt  time.Time       `json:"executed_at"`
}

// ExecRequest describes parameters for POST /joe/exec.
type ExecRequest struct {
	SessionID string `json:"session_id,omitempty"`
	CloneID   string `json:"clone_id,omitempty"`
	Query     string `json:"query"`
	Role      string `json:"role,omitempty"`
	Username  string `json:"username,omitempty"`
}

// ExecResponse describes the structured response of POST /joe/exec.
type ExecResponse struct {
	SessionID    string    `json:"session_id,omitempty"`
	CloneID      string    `json:"clone_id"`
	Query        string    `json:"query"`
	Status       string    `json:"status"`
	CommandTag   string    `json:"command_tag,omitempty"`
	DurationMS   float64   `json:"duration_ms"`
	RowsAffected int64     `json:"rows_affected"`
	ExecutedAt   time.Time `json:"executed_at"`
}

// ResetRequest describes parameters for POST /joe/reset.
type ResetRequest struct {
	SessionID  string `json:"session_id,omitempty"`
	CloneID    string `json:"clone_id,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	Latest     bool   `json:"latest,omitempty"`
}

// ResetResponse describes the structured response of POST /joe/reset.
type ResetResponse struct {
	SessionID  string    `json:"session_id,omitempty"`
	CloneID    string    `json:"clone_id"`
	Status     string    `json:"status"`
	SnapshotID string    `json:"snapshot_id,omitempty"`
	Latest     bool      `json:"latest,omitempty"`
	ExecutedAt time.Time `json:"executed_at"`
}

// FormatResponse holds formatted text, summary metrics, and buffers-first plan tree.
type FormatResponse struct {
	PlanText  string        `json:"plan_text"`
	StatsText string        `json:"stats_text,omitempty"`
	Summary   PlanSummary   `json:"summary"`
	Tree      *PlanTreeNode `json:"tree"`
}

// PlanSummary summarizes timing and buffer usage for an explain plan.
type PlanSummary struct {
	ExecutionTimeMS     float64 `json:"execution_time_ms"`
	PlanningTimeMS      float64 `json:"planning_time_ms"`
	TotalTimeMS         float64 `json:"total_time_ms"`
	SharedHitBlocks     uint64  `json:"shared_hit_blocks"`
	SharedReadBlocks    uint64  `json:"shared_read_blocks"`
	SharedDirtiedBlocks uint64  `json:"shared_dirtied_blocks"`
	SharedWrittenBlocks uint64  `json:"shared_written_blocks"`
	TempReadBlocks      uint64  `json:"temp_read_blocks"`
	TempWrittenBlocks   uint64  `json:"temp_written_blocks"`
	LocalHitBlocks      uint64  `json:"local_hit_blocks,omitempty"`
	LocalReadBlocks     uint64  `json:"local_read_blocks,omitempty"`
	LocalDirtiedBlocks  uint64  `json:"local_dirtied_blocks,omitempty"`
	LocalWrittenBlocks  uint64  `json:"local_written_blocks,omitempty"`
	TotalBufferBlocks   uint64  `json:"total_buffer_blocks"`
	ActualRows          uint64  `json:"actual_rows,omitempty"`
	TotalCost           float64 `json:"total_cost,omitempty"`
	ContainsSeqScan     bool    `json:"contains_seq_scan,omitempty"`
}

// BufferMetrics captures inclusive and exclusive buffer block counts for a plan node.
type BufferMetrics struct {
	SharedHit       uint64 `json:"shared_hit"`
	SharedRead      uint64 `json:"shared_read"`
	SharedDirtied   uint64 `json:"shared_dirtied"`
	SharedWritten   uint64 `json:"shared_written"`
	LocalHit        uint64 `json:"local_hit,omitempty"`
	LocalRead       uint64 `json:"local_read,omitempty"`
	LocalDirtied    uint64 `json:"local_dirtied,omitempty"`
	LocalWritten    uint64 `json:"local_written,omitempty"`
	TempRead        uint64 `json:"temp_read"`
	TempWritten     uint64 `json:"temp_written"`
	TotalShared     uint64 `json:"total_shared"`
	ExclusiveShared uint64 `json:"exclusive_shared"`
	TotalTemp       uint64 `json:"total_temp"`
	ExclusiveTemp   uint64 `json:"exclusive_temp"`
}

// PlanTreeNode represents a single node in a buffers-first execution plan tree.
type PlanTreeNode struct {
	NodeType            string         `json:"node_type"`
	RelationName        string         `json:"relation_name,omitempty"`
	IndexName           string         `json:"index_name,omitempty"`
	Alias               string         `json:"alias,omitempty"`
	SubplanName         string         `json:"subplan_name,omitempty"`
	Buffers             BufferMetrics  `json:"buffers"`
	ActualTimeMS        float64        `json:"actual_time_ms"`
	ExclusiveTimeMS     float64        `json:"exclusive_time_ms"`
	ActualRows          uint64         `json:"actual_rows"`
	PlanRows            uint64         `json:"plan_rows"`
	ActualLoops         uint64         `json:"actual_loops"`
	StartupCost         float64        `json:"startup_cost"`
	TotalCost           float64        `json:"total_cost"`
	Filter              string         `json:"filter,omitempty"`
	IndexCond           string         `json:"index_cond,omitempty"`
	RowsRemovedByFilter uint64         `json:"rows_removed_by_filter,omitempty"`
	IOReadTimeMS        *float64       `json:"io_read_time_ms,omitempty"`
	IOWriteTimeMS       *float64       `json:"io_write_time_ms,omitempty"`
	Children            []PlanTreeNode `json:"children,omitempty"`
}

// HistoryEntry records an explain, plan, exec, or reset action in Joe history.
type HistoryEntry struct {
	ID           string       `json:"id"`
	User         string       `json:"user,omitempty"`
	SessionID    string       `json:"session_id,omitempty"`
	CloneID      string       `json:"clone_id"`
	Command      string       `json:"command"`
	Fingerprint  string       `json:"fingerprint,omitempty"`
	Query        string       `json:"query,omitempty"`
	Summary      *PlanSummary `json:"summary,omitempty"`
	PlanText     string       `json:"plan_text,omitempty"`
	Status       string       `json:"status,omitempty"`
	DurationMS   float64      `json:"duration_ms,omitempty"`
	RowsAffected int64        `json:"rows_affected,omitempty"`
	Passes       int          `json:"passes,omitempty"`
	ExecutedAt   time.Time    `json:"executed_at"`
}

// HistoryFilter filters Joe history queries.
type HistoryFilter struct {
	SessionID   string
	CloneID     string
	Fingerprint string
	Command     string
	Limit       int
}

// HistoryResponse returns filtered history entries ordered newest-first.
type HistoryResponse struct {
	Entries []HistoryEntry `json:"entries"`
	Total   int            `json:"total"`
}
