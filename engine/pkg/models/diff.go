/*
2026 © Postgres.ai
*/

package models

import (
	"encoding/json"
	"time"
)

// DiffChange describes how an object differs between the source and the target clone.
type DiffChange string

const (
	// DiffAdded marks an object that exists only in the target clone.
	DiffAdded DiffChange = "added"
	// DiffDropped marks an object that exists only in the source clone.
	DiffDropped DiffChange = "dropped"
	// DiffModified marks an object that exists in both clones with a different definition.
	DiffModified DiffChange = "modified"
)

// PostgRESTSeverity ranks a PostgREST warning.
type PostgRESTSeverity string

const (
	// PostgRESTBreaking marks a change that breaks existing PostgREST clients.
	PostgRESTBreaking PostgRESTSeverity = "breaking"
	// PostgRESTWarn marks a change that deserves review but does not break existing requests by itself.
	PostgRESTWarn PostgRESTSeverity = "warning"
)

// DiffRequest asks for the schema (and optionally data) difference between two clones, branches,
// or a checkpoint. The source side is the baseline, the target side holds the changes: the
// migration SQL turns the source schema into the target schema.
type DiffRequest struct {
	SourceCloneID string `json:"sourceCloneId,omitempty"`
	TargetCloneID string `json:"targetCloneId,omitempty"`
	// SourceBranch selects a running clone on this branch as the baseline when SourceCloneID is empty.
	SourceBranch string `json:"sourceBranch,omitempty"`
	// TargetBranch selects a running clone on this branch as the target when TargetCloneID is empty.
	TargetBranch string `json:"targetBranch,omitempty"`
	// CheckpointName selects a running clone backed by a snapshot/checkpoint with this ID, suffix, or
	// message as the target (optionally narrowed by TargetBranch).
	CheckpointName string `json:"checkpointName,omitempty"`
	// Schemas restricts the comparison; empty means every non-system schema.
	Schemas     []string `json:"schemas,omitempty"`
	IncludeData bool     `json:"includeData"`
	// IncludePostgREST enables the PostgREST breaking-change detector.
	IncludePostgREST bool `json:"includePostgREST"`
	// PostgRESTSchemas lists the schemas PostgREST exposes; empty means ["public"].
	PostgRESTSchemas []string `json:"postgrestSchemas,omitempty"`
}

// UnmarshalJSON accepts both the canonical camelCase field names and snake_case aliases for
// clone, branch, and checkpoint selectors.
func (r *DiffRequest) UnmarshalJSON(data []byte) error {
	type alias DiffRequest

	if err := json.Unmarshal(data, (*alias)(r)); err != nil {
		return err
	}

	var snake struct {
		SourceCloneID  string `json:"source_clone_id"`
		TargetCloneID  string `json:"target_clone_id"`
		SourceBranch   string `json:"source_branch"`
		TargetBranch   string `json:"target_branch"`
		CheckpointName string `json:"checkpoint_name"`
		IncludeData    bool   `json:"include_data"`
	}

	if err := json.Unmarshal(data, &snake); err != nil {
		return err
	}

	if r.SourceCloneID == "" {
		r.SourceCloneID = snake.SourceCloneID
	}

	if r.TargetCloneID == "" {
		r.TargetCloneID = snake.TargetCloneID
	}

	if r.SourceBranch == "" {
		r.SourceBranch = snake.SourceBranch
	}

	if r.TargetBranch == "" {
		r.TargetBranch = snake.TargetBranch
	}

	if r.CheckpointName == "" {
		r.CheckpointName = snake.CheckpointName
	}

	if !r.IncludeData && snake.IncludeData {
		r.IncludeData = true
	}

	return nil
}

// SchemaDiff holds every structural difference between two clones, sorted by schema and name.
type SchemaDiff struct {
	Schemas   []SchemaObjectDiff `json:"schemas"`
	Tables    []TableDiff        `json:"tables"`
	Views     []ViewDiff         `json:"views"`
	Functions []FunctionDiff     `json:"functions"`
	Enums     []EnumDiff         `json:"enums"`
}

// IsEmpty reports whether the diff holds no change at all.
func (d SchemaDiff) IsEmpty() bool {
	return len(d.Schemas) == 0 && len(d.Tables) == 0 && len(d.Views) == 0 && len(d.Functions) == 0 && len(d.Enums) == 0
}

// SchemaObjectDiff describes an added or dropped schema (namespace).
type SchemaObjectDiff struct {
	Name   string     `json:"name"`
	Change DiffChange `json:"change"`
}

// TableDiff describes the difference of one table. An added table lists all its columns,
// indexes, constraints and policies as added; a dropped table lists none of them.
type TableDiff struct {
	Schema      string           `json:"schema"`
	Name        string           `json:"name"`
	Change      DiffChange       `json:"change"`
	Columns     []ColumnDiff     `json:"columns,omitempty"`
	Indexes     []IndexDiff      `json:"indexes,omitempty"`
	Constraints []ConstraintDiff `json:"constraints,omitempty"`
	Policies    []PolicyDiff     `json:"policies,omitempty"`
	// RLS is set when row level security settings differ, or for an added table that uses them.
	RLS *RLSChange `json:"rls,omitempty"`
	// Partition is set for partitioned tables or child partitions when added, dropped, or changed.
	Partition *PartitionChange `json:"partition,omitempty"`
}

// PartitionSpec describes partitioning metadata for a partitioned parent table or a child partition.
type PartitionSpec struct {
	PartitionBy       string `json:"partitionBy,omitempty"`
	PartitionOfSchema string `json:"partitionOfSchema,omitempty"`
	PartitionOfName   string `json:"partitionOfName,omitempty"`
	PartitionBound    string `json:"partitionBound,omitempty"`
}

// PartitionChange describes partitioning metadata on both sides of a table diff.
type PartitionChange struct {
	Source *PartitionSpec `json:"source,omitempty"`
	Target *PartitionSpec `json:"target,omitempty"`
}

// RLSChange describes row level security settings on both sides.
type RLSChange struct {
	SourceEnabled bool `json:"sourceEnabled"`
	TargetEnabled bool `json:"targetEnabled"`
	SourceForced  bool `json:"sourceForced"`
	TargetForced  bool `json:"targetForced"`
}

// ColumnSpec is the definition of a column.
type ColumnSpec struct {
	Type    string `json:"type"`
	NotNull bool   `json:"notNull"`
	Default string `json:"default,omitempty"`
	// Identity is "always" or "by default" for an identity column.
	Identity string `json:"identity,omitempty"`
	// Generated is the expression of a stored generated column.
	Generated string `json:"generated,omitempty"`
}

// Column change attributes reported in ColumnDiff.Changed.
const (
	ColumnTypeChanged      = "type"
	ColumnNullableChanged  = "nullability"
	ColumnDefaultChanged   = "default"
	ColumnIdentityChanged  = "identity"
	ColumnGeneratedChanged = "generated"
)

// ColumnDiff describes the difference of one column. Source is nil for an added column,
// Target is nil for a dropped one.
type ColumnDiff struct {
	Name    string      `json:"name"`
	Change  DiffChange  `json:"change"`
	Source  *ColumnSpec `json:"source,omitempty"`
	Target  *ColumnSpec `json:"target,omitempty"`
	Changed []string    `json:"changed,omitempty"`
}

// IndexDiff describes the difference of one index that does not back a constraint.
type IndexDiff struct {
	Name      string     `json:"name"`
	Change    DiffChange `json:"change"`
	SourceDef string     `json:"sourceDef,omitempty"`
	TargetDef string     `json:"targetDef,omitempty"`
}

// ConstraintDiff describes the difference of one table constraint.
type ConstraintDiff struct {
	Name      string     `json:"name"`
	Change    DiffChange `json:"change"`
	Type      string     `json:"type"`
	SourceDef string     `json:"sourceDef,omitempty"`
	TargetDef string     `json:"targetDef,omitempty"`
}

// PolicySpec is the definition of a row level security policy.
type PolicySpec struct {
	Command    string   `json:"command"`
	Permissive bool     `json:"permissive"`
	Roles      []string `json:"roles"`
	Using      string   `json:"using,omitempty"`
	WithCheck  string   `json:"withCheck,omitempty"`
}

// PolicyDiff describes the difference of one row level security policy.
type PolicyDiff struct {
	Name   string      `json:"name"`
	Change DiffChange  `json:"change"`
	Source *PolicySpec `json:"source,omitempty"`
	Target *PolicySpec `json:"target,omitempty"`
}

// FunctionDiff describes the difference of one function or procedure, identified by its
// name and argument types: a changed argument type list shows up as a dropped and an added entry,
// while a parameter rename shows up as a modified entry.
type FunctionDiff struct {
	Schema            string     `json:"schema"`
	Name              string     `json:"name"`
	Arguments         string     `json:"arguments"`
	SourceArguments   string     `json:"sourceArguments,omitempty"`
	IdentityArguments string     `json:"identityArguments,omitempty"`
	Kind              string     `json:"kind"`
	Change            DiffChange `json:"change"`
	SourceResult      string     `json:"sourceResult,omitempty"`
	TargetResult      string     `json:"targetResult,omitempty"`
	SourceDef         string     `json:"sourceDef,omitempty"`
	TargetDef         string     `json:"targetDef,omitempty"`
}

// ViewDiff describes the difference of one view or materialized view.
type ViewDiff struct {
	Schema        string       `json:"schema"`
	Name          string       `json:"name"`
	Change        DiffChange   `json:"change"`
	Materialized  bool         `json:"materialized"`
	SourceDef     string       `json:"sourceDef,omitempty"`
	TargetDef     string       `json:"targetDef,omitempty"`
	SourceOptions []string     `json:"sourceOptions,omitempty"`
	TargetOptions []string     `json:"targetOptions,omitempty"`
	Columns       []ColumnDiff `json:"columns,omitempty"`
}

// EnumDiff describes the difference of one enum type.
type EnumDiff struct {
	Schema        string     `json:"schema"`
	Name          string     `json:"name"`
	Change        DiffChange `json:"change"`
	SourceLabels  []string   `json:"sourceLabels,omitempty"`
	TargetLabels  []string   `json:"targetLabels,omitempty"`
	AddedLabels   []string   `json:"addedLabels,omitempty"`
	RemovedLabels []string   `json:"removedLabels,omitempty"`
}

// PostgRESTWarning describes a change that affects clients of a PostgREST API.
type PostgRESTWarning struct {
	Severity PostgRESTSeverity `json:"severity"`
	Code     string            `json:"code"`
	Object   string            `json:"object"`
	Message  string            `json:"message"`
}

// TableDataDelta compares the size of one table in both clones. Rows are exact counts when
// Exact is set and planner estimates otherwise.
type TableDataDelta struct {
	Schema      string `json:"schema"`
	Table       string `json:"table"`
	SourceRows  int64  `json:"sourceRows"`
	TargetRows  int64  `json:"targetRows"`
	RowDelta    int64  `json:"rowDelta"`
	SourceBytes int64  `json:"sourceBytes"`
	TargetBytes int64  `json:"targetBytes"`
	ByteDelta   int64  `json:"byteDelta"`
	Exact       bool   `json:"exact"`
}

// DiffSummary counts the differences reported in a DiffResponse.
type DiffSummary struct {
	SchemasChanged     int   `json:"schemasChanged"`
	TablesAdded        int   `json:"tablesAdded"`
	TablesDropped      int   `json:"tablesDropped"`
	TablesModified     int   `json:"tablesModified"`
	ViewsChanged       int   `json:"viewsChanged"`
	FunctionsChanged   int   `json:"functionsChanged"`
	EnumsChanged       int   `json:"enumsChanged"`
	PostgRESTBreaking  int   `json:"postgrestBreaking"`
	PostgRESTWarnings  int   `json:"postgrestWarnings"`
	TablesWithDataDiff int   `json:"tablesWithDataDiff"`
	TotalRowDelta      int64 `json:"totalRowDelta"`
	TotalByteDelta     int64 `json:"totalByteDelta"`
}

// DiffResponse is the result of comparing two clones.
type DiffResponse struct {
	SourceCloneID        string             `json:"sourceCloneId"`
	TargetCloneID        string             `json:"targetCloneId"`
	SourceBranch         string             `json:"sourceBranch,omitempty"`
	TargetBranch         string             `json:"targetBranch,omitempty"`
	CheckpointName       string             `json:"checkpointName,omitempty"`
	GeneratedAt          time.Time          `json:"generatedAt"`
	HasSchemaChanges     bool               `json:"hasSchemaChanges"`
	HasBreakingPostgREST bool               `json:"hasBreakingPostgREST"`
	SchemaDiff           SchemaDiff         `json:"schemaDiff"`
	MigrationSQL         string             `json:"migrationSQL"`
	PostgRESTWarnings    []PostgRESTWarning `json:"postgrestWarnings,omitempty"`
	DataDeltas           []TableDataDelta   `json:"dataDeltas,omitempty"`
	Summary              DiffSummary        `json:"summary"`
}
