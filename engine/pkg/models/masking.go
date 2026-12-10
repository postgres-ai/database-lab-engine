/*
2026 © Postgres.ai
*/

package models

import (
	"strings"
	"time"
)

// New-column drift policies for C6 schema drift handling.
const (
	NewColumnPolicyAutoObfuscate = "auto_obfuscate"
	NewColumnPolicyFailClosed    = "fail_closed"
)

// Supported production-boundary masking transforms.
const (
	TransformDeterministicFKHash   = "deterministic_fk_hash"
	TransformFormatPreservingEmail = "format_preserving_email"
	TransformFormatPreservingPhone = "format_preserving_phone"
	TransformFormatPreservingSSN   = "format_preserving_ssn"
	TransformFormatPreservingName  = "format_preserving_name"
	TransformSaltedHash            = "salted_hash"
	TransformRedact                = "redact"
	TransformNullify               = "nullify"
	TransformDropColumn            = "drop_column"
	TransformExcludeTable          = "exclude_table"
	TransformUniqueGenerator       = "unique_generator"
	TransformCheckPreserving       = "check_preserving"
	TransformAutoObfuscate         = "auto_obfuscate"
)

// Supported referentially-intact subsetting modes.
const (
	SubsettingModeNone         = "none"
	SubsettingModeTimeWindow   = "time_window"
	SubsettingModeTenantSample = "tenant_sample"
)

const defaultSchemaName = "public"

// MaskingConfig defines the declarative GitOps YAML configuration for production-boundary
// masking and referentially-intact data subsetting.
type MaskingConfig struct {
	Version         string            `yaml:"version" json:"version"`
	SaltEnv         string            `yaml:"salt_env" json:"salt_env"`
	GitSHA          string            `yaml:"git_sha,omitempty" json:"git_sha,omitempty"`
	NewColumnPolicy string            `yaml:"new_column_policy,omitempty" json:"new_column_policy,omitempty"`
	Rules           []MaskingRule     `yaml:"rules" json:"rules"`
	Subsetting      *SubsettingConfig `yaml:"subsetting,omitempty" json:"subsetting,omitempty"`
}

// EffectiveNewColumnPolicy returns the configured policy or the default ("auto_obfuscate").
func (c *MaskingConfig) EffectiveNewColumnPolicy() string {
	if c == nil || strings.TrimSpace(c.NewColumnPolicy) == "" {
		return NewColumnPolicyAutoObfuscate
	}

	return strings.TrimSpace(c.NewColumnPolicy)
}

// MaskingRule defines a deterministic transformation applied to a table or column.
type MaskingRule struct {
	Table         string            `yaml:"table" json:"table"`
	Column        string            `yaml:"column,omitempty" json:"column,omitempty"`
	Transform     string            `yaml:"transform" json:"transform"`
	FKGroup       string            `yaml:"fk_group,omitempty" json:"fk_group,omitempty"`
	Domain        string            `yaml:"domain,omitempty" json:"domain,omitempty"`
	AllowedValues []string          `yaml:"allowed_values,omitempty" json:"allowed_values,omitempty"`
	MinLength     int               `yaml:"min_length,omitempty" json:"min_length,omitempty"`
	MaxLength     int               `yaml:"max_length,omitempty" json:"max_length,omitempty"`
	Prefix        string            `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Params        map[string]string `yaml:"params,omitempty" json:"params,omitempty"`
}

// SubsettingConfig defines production-boundary referentially-intact subsetting parameters.
type SubsettingConfig struct {
	Mode          string   `yaml:"mode" json:"mode"`
	Days          int      `yaml:"days,omitempty" json:"days,omitempty"`
	SamplePercent float64  `yaml:"sample_percent,omitempty" json:"sample_percent,omitempty"`
	RootTables    []string `yaml:"root_tables,omitempty" json:"root_tables,omitempty"`
	FKClosure     bool     `yaml:"fk_closure" json:"fk_closure"`
	TimeColumn    string   `yaml:"time_column,omitempty" json:"time_column,omitempty"`
	TenantColumn  string   `yaml:"tenant_column,omitempty" json:"tenant_column,omitempty"`
	TenantIDs     []string `yaml:"tenant_ids,omitempty" json:"tenant_ids,omitempty"`
}

// DatabaseSchema represents introspected PostgreSQL schema metadata used for offline
// masking validation, subsetting planning, PII classification, and catalog-diff DDL fallback.
type DatabaseSchema struct {
	Tables []TableSchema `yaml:"tables" json:"tables"`
}

// TableSchema describes a single PostgreSQL table and its constraints.
type TableSchema struct {
	Schema                string             `yaml:"schema,omitempty" json:"schema,omitempty"`
	Name                  string             `yaml:"name" json:"name"`
	Columns               []ColumnSchema     `yaml:"columns" json:"columns"`
	PrimaryKey            []string           `yaml:"primary_key,omitempty" json:"primary_key,omitempty"`
	UniqueConstraints     []UniqueConstraint `yaml:"unique_constraints,omitempty" json:"unique_constraints,omitempty"`
	CheckConstraints      []CheckConstraint  `yaml:"check_constraints,omitempty" json:"check_constraints,omitempty"`
	ForeignKeys           []ForeignKey       `yaml:"foreign_keys,omitempty" json:"foreign_keys,omitempty"`
	FunctionalIndexes     []FunctionalIndex  `yaml:"functional_indexes,omitempty" json:"functional_indexes,omitempty"`
	ReplicaIdentity       string             `yaml:"replica_identity,omitempty" json:"replica_identity,omitempty"`
	IsPartitioned         bool               `yaml:"is_partitioned,omitempty" json:"is_partitioned,omitempty"`
	IsPartition           bool               `yaml:"is_partition,omitempty" json:"is_partition,omitempty"`
	ParentTable           string             `yaml:"parent_table,omitempty" json:"parent_table,omitempty"`
	ImmediateParentSchema string             `yaml:"immediate_parent_schema,omitempty" json:"immediate_parent_schema,omitempty"`
	ImmediateParentTable  string             `yaml:"immediate_parent_table,omitempty" json:"immediate_parent_table,omitempty"`
	PartitionKey          string             `yaml:"partition_key,omitempty" json:"partition_key,omitempty"`
	PartitionBound        string             `yaml:"partition_bound,omitempty" json:"partition_bound,omitempty"`
	OID                   uint32             `yaml:"oid,omitempty" json:"oid,omitempty"`
	// InheritsFrom names every direct parent of a partition or classic inheritance child, in inheritance order.
	InheritsFrom []string `yaml:"inherits_from,omitempty" json:"inherits_from,omitempty"`
}

// QualifiedName returns the canonical "schema.table" name, defaulting schema to "public".
func (t TableSchema) QualifiedName() string {
	return NormalizeTableName(t.Schema, t.Name)
}

// NormalizeTableName returns a canonical "schema.table" identifier. If table is already
// schema-qualified (contains "."), its embedded schema is preserved without double-qualifying.
// Otherwise schema defaults to "public" when empty.
func NormalizeTableName(schema, table string) string {
	s := trimIdentPart(schema)
	n := strings.TrimSpace(table)

	if idx := strings.IndexByte(n, '.'); idx > 0 {
		embeddedSchema := trimIdentPart(n[:idx])
		embeddedTable := trimIdentPart(n[idx+1:])

		return strings.ToLower(embeddedSchema) + "." + strings.ToLower(embeddedTable)
	}

	n = trimIdentPart(n)

	if s == "" {
		s = defaultSchemaName
	}

	return strings.ToLower(s) + "." + strings.ToLower(n)
}

func trimIdentPart(part string) string {
	return strings.Trim(strings.TrimSpace(part), `"`)
}

// SplitTableName splits a possibly schema-qualified table name into (schema, table).
func SplitTableName(name string) (string, string) {
	norm := NormalizeTableName("", name)
	idx := strings.IndexByte(norm, '.')

	return norm[:idx], norm[idx+1:]
}

// ColumnSchema describes a PostgreSQL table column.
type ColumnSchema struct {
	Name             string   `yaml:"name" json:"name"`
	DataType         string   `yaml:"data_type" json:"data_type"`
	Nullable         bool     `yaml:"nullable" json:"nullable"`
	MaxLength        int      `yaml:"max_length,omitempty" json:"max_length,omitempty"`
	HasDefault       bool     `yaml:"has_default,omitempty" json:"has_default,omitempty"`
	IsTOASTable      bool     `yaml:"is_toastable,omitempty" json:"is_toastable,omitempty"`
	Generated        bool     `yaml:"generated,omitempty" json:"generated,omitempty"`
	Identity         string   `yaml:"identity,omitempty" json:"identity,omitempty"`
	SupportsEquality *bool    `yaml:"supports_equality,omitempty" json:"supports_equality,omitempty"`
	AttNum           int      `yaml:"attnum,omitempty" json:"attnum,omitempty"`
	SampleValues     []string `yaml:"sample_values,omitempty" json:"sample_values,omitempty"`
	// BaseType is the type under a domain, empty for any other type.
	BaseType string `yaml:"base_type,omitempty" json:"base_type,omitempty"`
	// TypeKind is pg_type.typtype of the type, of BaseType for a domain.
	TypeKind string `yaml:"type_kind,omitempty" json:"type_kind,omitempty"`
	// EnumLabels lists the labels of an enum type in their order.
	EnumLabels []string `yaml:"enum_labels,omitempty" json:"enum_labels,omitempty"`
}

// UniqueConstraint represents a PostgreSQL UNIQUE constraint or unique index over columns.
type UniqueConstraint struct {
	Name    string   `yaml:"name" json:"name"`
	Columns []string `yaml:"columns" json:"columns"`
}

// CheckConstraint represents a PostgreSQL CHECK constraint.
type CheckConstraint struct {
	Name       string   `yaml:"name" json:"name"`
	Expression string   `yaml:"expression" json:"expression"`
	Columns    []string `yaml:"columns,omitempty" json:"columns,omitempty"`
	NotValid   bool     `yaml:"-" json:"-"`
	Unsafe     bool     `yaml:"-" json:"-"`
}

// ForeignKey represents a PostgreSQL foreign key constraint from this table to a parent table.
type ForeignKey struct {
	Name              string   `yaml:"name" json:"name"`
	Columns           []string `yaml:"columns" json:"columns"`
	ReferencedSchema  string   `yaml:"referenced_schema,omitempty" json:"referenced_schema,omitempty"`
	ReferencedTable   string   `yaml:"referenced_table" json:"referenced_table"`
	ReferencedColumns []string `yaml:"referenced_columns" json:"referenced_columns"`
}

// ReferencedQualifiedName returns the canonical "schema.table" target of the foreign key.
func (fk ForeignKey) ReferencedQualifiedName() string {
	return NormalizeTableName(fk.ReferencedSchema, fk.ReferencedTable)
}

// FunctionalIndex represents a PostgreSQL expression/functional index.
type FunctionalIndex struct {
	Name       string   `yaml:"name" json:"name"`
	Expression string   `yaml:"expression" json:"expression"`
	Columns    []string `yaml:"columns,omitempty" json:"columns,omitempty"`
	Unique     bool     `yaml:"unique,omitempty" json:"unique,omitempty"`
}

// MaskingProvenance records immutable masking policy metadata stamped onto snapshots.
type MaskingProvenance struct {
	MaskingPolicySHA string    `json:"masking_policy_sha"`
	GitSHA           string    `json:"git_sha,omitempty"`
	ConfigVersion    string    `json:"config_version"`
	NewColumnPolicy  string    `json:"new_column_policy"`
	ValidatedAt      time.Time `json:"validated_at"`
}

// CDCStatus reports the current state of continuous logical replication, slot lag protection,
// DDL capture, applied LSN telemetry, and snapshot promotion holds.
//
// Paused is always false: slot lag never stops consumption, and the lag level is reported by
// State ("warning", "critical"), LagPercent and Alerts. PauseReason describes the current lag
// warning, critical lag, or lost slot. Both keep their names for API compatibility.
type CDCStatus struct {
	Running              bool               `json:"running"`
	SlotName             string             `json:"slot_name"`
	Publication          string             `json:"publication,omitempty"`
	State                string             `json:"state"`
	RestartLSN           string             `json:"restart_lsn,omitempty"`
	AppliedLSN           string             `json:"applied_lsn,omitempty"`
	SlotLost             bool               `json:"slot_lost"`
	LagBytes             int64              `json:"lag_bytes"`
	MaxSlotWALKeepBytes  int64              `json:"max_slot_wal_keep_bytes"`
	LagPercent           float64            `json:"lag_percent"`
	Paused               bool               `json:"paused"`
	PauseReason          string             `json:"pause_reason,omitempty"`
	Alerts               []string           `json:"alerts,omitempty"`
	SamplesRecorded      int                `json:"samples_recorded"`
	LastSampleAt         *time.Time         `json:"last_sample_at,omitempty"`
	InitialCopyCompleted bool               `json:"initial_copy_completed,omitempty"`
	InitialRowsApplied   int64              `json:"initial_rows_applied,omitempty"`
	EventsApplied        int64              `json:"events_applied,omitempty"`
	RowsNotFound         int64              `json:"rows_not_found,omitempty"`
	DDLEventsSeen        int64              `json:"ddl_events_seen,omitempty"`
	LastEventAt          *time.Time         `json:"last_event_at,omitempty"`
	LastError            string             `json:"last_error,omitempty"`
	DDLCaptureMode       string             `json:"ddl_capture_mode"`
	LastDDLAt            *time.Time         `json:"last_ddl_at,omitempty"`
	PendingResyncTables  []string           `json:"pending_resync_tables,omitempty"`
	HeldPromotion        bool               `json:"held_promotion"`
	HoldReasons          []string           `json:"hold_reasons,omitempty"`
	Provenance           *MaskingProvenance `json:"provenance,omitempty"`
}
