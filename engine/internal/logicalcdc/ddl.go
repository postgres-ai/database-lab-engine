/*
2026 © Postgres.ai
*/

// Package logicalcdc implements continuous logical replication DDL capture (C1),
// safe source impact and replication slot protection (C2), and the unified
// production-boundary initial-copy + CDC masking pipeline.
package logicalcdc

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// DDLMessagePrefix is the pg_logical_emit_message prefix used by the pure-SQL DDL event triggers.
const DDLMessagePrefix = "dblab_ddl"

// Kinds of DDLChange that DDL application and the masking state act on.
const (
	ddlKindAddTable        = "add_table"
	ddlKindDropTable       = "drop_table"
	ddlKindDropColumn      = "drop_column"
	ddlKindAlterColumnType = "alter_column_type"
	ddlKindAlterPrimaryKey = "alter_primary_key"
)

// DDL capture modes reported in CDCStatus.
const (
	DDLCaptureModeEventTrigger = "event_trigger"
	DDLCaptureModeCatalogDiff  = "catalog_diff"
)

const (
	replicaIdentityDefault = "default"
	replicaIdentityFull    = "full"
	replicaIdentityNothing = "nothing"
)

// DDLClassification determines whether a DDL change can be applied inline or requires table resync.
type DDLClassification string

// Supported DDL classifications.
const (
	DDLClassSafe     DDLClassification = "safe"
	DDLClassBreaking DDLClassification = "breaking"
	DDLClassIgnored  DDLClassification = "ignored"
)

// DDLEvent represents a decoded logical WAL DDL marker emitted by pg_logical_emit_message.
type DDLEvent struct {
	CommandTag     string            `json:"command_tag"`
	ObjectType     string            `json:"object_type"`
	SchemaName     string            `json:"schema_name"`
	ObjectIdentity string            `json:"object_identity"`
	InExtension    bool              `json:"in_extension"`
	EmittedAt      string            `json:"emitted_at,omitempty"`
	Classification DDLClassification `json:"classification"`
	RequiresResync bool              `json:"requires_resync"`
}

// DDLChange describes a single schema delta detected by CatalogDiffFallback.
type DDLChange struct {
	Table          string            `json:"table"`
	OriginalSchema string            `json:"original_schema,omitempty"`
	OriginalTable  string            `json:"original_table,omitempty"`
	Column         string            `json:"column,omitempty"`
	ColumnDataType string            `json:"column_data_type,omitempty"`
	Kind           string            `json:"kind"`
	Classification DDLClassification `json:"classification"`
	RequiresResync bool              `json:"requires_resync"`
	Detail         string            `json:"detail"`
	// KeyColumns and PreviousKeyColumns are the primary key of an alter_primary_key change.
	KeyColumns         []string `json:"key_columns,omitempty"`
	PreviousKeyColumns []string `json:"previous_key_columns,omitempty"`
}

// NewColumnChange identifies a newly added column detected via catalog diff so the pipeline
// can enforce C6 new-column drift policy.
type NewColumnChange struct {
	Table          string              `json:"table"`
	OriginalSchema string              `json:"original_schema,omitempty"`
	OriginalTable  string              `json:"original_table,omitempty"`
	Column         models.ColumnSchema `json:"column"`
}

// CatalogDiffResult summarizes schema differences found by CatalogDiffFallback.
type CatalogDiffResult struct {
	Changes      []DDLChange       `json:"changes,omitempty"`
	ResyncTables []string          `json:"resync_tables,omitempty"`
	NewColumns   []NewColumnChange `json:"new_columns,omitempty"`
}

// BuildDDLEventTriggerSQL returns a pure-SQL DDL capture installer requiring zero C extensions
// and zero shared_preload_libraries changes (compatible with RDS, Aurora, Supabase, Cloud SQL,
// and self-managed PostgreSQL).
//
// Installs BOTH:
//   - ddl_command_end (via pg_event_trigger_ddl_commands()) for CREATE/ALTER DDL;
//   - sql_drop (via pg_event_trigger_dropped_objects()) for DROP TABLE / DROP COLUMN.
//
// Note: PostgreSQL event triggers do not fire for TRUNCATE; TRUNCATE events are handled via
// logical replication publication settings (publish = 'insert, update, delete, truncate') and
// catalog-diff resync fallback.
func BuildDDLEventTriggerSQL() string {
	return strings.TrimSpace(`
-- Pure-SQL DDL capture (ddl_command_end + sql_drop).
-- TRUNCATE is not emitted by PostgreSQL event triggers and is handled via
-- logical replication publication (publish = 'insert, update, delete, truncate')
-- and catalog-diff fallback.
create schema if not exists _dblab_cdc;

create or replace function _dblab_cdc.emit_ddl_message()
returns event_trigger
language plpgsql
set search_path = pg_catalog, pg_temp
as $$
declare
    cmd record;
begin
    for cmd in
        select
            command_tag,
            object_type,
            schema_name,
            object_identity,
            in_extension
        from pg_catalog.pg_event_trigger_ddl_commands()
    loop
        perform pg_catalog.pg_logical_emit_message(
            true,
            'dblab_ddl',
            pg_catalog.jsonb_build_object(
                'command_tag', cmd.command_tag,
                'object_type', cmd.object_type,
                'schema_name', cmd.schema_name,
                'object_identity', cmd.object_identity,
                'in_extension', cmd.in_extension,
                'emitted_at', pg_catalog.clock_timestamp()
            )::text
        );
    end loop;
end;
$$;

create or replace function _dblab_cdc.emit_sql_drop_message()
returns event_trigger
language plpgsql
set search_path = pg_catalog, pg_temp
as $$
declare
    obj record;
begin
    for obj in
        select
            object_type,
            schema_name,
            object_identity
        from pg_catalog.pg_event_trigger_dropped_objects()
        where original
    loop
        perform pg_catalog.pg_logical_emit_message(
            true,
            'dblab_ddl',
            pg_catalog.jsonb_build_object(
                'command_tag', tg_tag,
                'object_type', obj.object_type,
                'schema_name', obj.schema_name,
                'object_identity', obj.object_identity,
                'in_extension', false,
                'emitted_at', pg_catalog.clock_timestamp()
            )::text
        );
    end loop;
end;
$$;

drop event trigger if exists dblab_ddl_capture;

create event trigger dblab_ddl_capture
    on ddl_command_end
    execute function _dblab_cdc.emit_ddl_message();

drop event trigger if exists dblab_ddl_drop_capture;

create event trigger dblab_ddl_drop_capture
    on sql_drop
    execute function _dblab_cdc.emit_sql_drop_message();
`) + "\n"
}

// BuildDDLEventTriggerUninstallSQL removes both pure-SQL DDL event triggers and functions cleanly.
func BuildDDLEventTriggerUninstallSQL() string {
	return strings.TrimSpace(`
drop event trigger if exists dblab_ddl_capture;
drop event trigger if exists dblab_ddl_drop_capture;
drop function if exists _dblab_cdc.emit_ddl_message();
drop function if exists _dblab_cdc.emit_sql_drop_message();
`) + "\n"
}

// ParseDDLMessage parses a logical replication message emitted by pg_logical_emit_message
// and classifies whether it is safe or requires an automatic table resync.
func ParseDDLMessage(prefix, content string) (*DDLEvent, error) {
	if prefix != DDLMessagePrefix {
		return nil, fmt.Errorf("unexpected logical message prefix %q (want %q)", prefix, DDLMessagePrefix)
	}

	if strings.TrimSpace(content) == "" {
		return nil, fmt.Errorf("empty DDL logical message payload")
	}

	var ev DDLEvent
	if err := json.Unmarshal([]byte(content), &ev); err != nil {
		return nil, fmt.Errorf("decode DDL logical message JSON: %w", err)
	}

	if strings.TrimSpace(ev.CommandTag) == "" {
		return nil, fmt.Errorf("DDL logical message missing command_tag")
	}

	ev.Classification, ev.RequiresResync = classifyDDLCommand(
		ev.CommandTag, ev.ObjectType, ev.InExtension,
	)

	return &ev, nil
}

func classifyDDLCommand(commandTag, objectType string, inExtension bool) (DDLClassification, bool) {
	if inExtension {
		return DDLClassIgnored, false
	}

	tag := strings.ToUpper(strings.TrimSpace(commandTag))
	obj := strings.ToLower(strings.TrimSpace(objectType))

	switch tag {
	case "COMMENT", "CREATE INDEX", "DROP INDEX", "GRANT", "REVOKE", "CREATE SEQUENCE", "ALTER SEQUENCE":
		return DDLClassSafe, false

	case "CREATE TABLE":
		return DDLClassSafe, false

	case "ALTER TABLE":
		// Both ddl_command_end (object_type="table") and sql_drop on DROP COLUMN
		// (object_type="table column") require catalog verification or table resync.
		if obj == "table" || obj == "table column" || obj == "" {
			return DDLClassBreaking, true
		}

		return DDLClassSafe, false

	case "DROP TABLE", "TRUNCATE TABLE", "ALTER TYPE":
		return DDLClassBreaking, true

	default:
		return DDLClassSafe, false
	}
}

// CatalogDiffFallback compares prevSchema and currSchema when event triggers cannot be
// installed on the source database. It classifies safe vs breaking DDL, schedules automatic
// table resync for breaking DDL, and surfaces newly added columns for C6 drift handling.
func CatalogDiffFallback(prevSchema, currSchema *models.DatabaseSchema) *CatalogDiffResult {
	res := &CatalogDiffResult{}
	resyncSet := make(map[string]bool)

	prevTables := indexSchemaTables(prevSchema)
	currTables := indexSchemaTables(currSchema)

	sortedNames := unionSortedTableNames(prevTables, currTables)

	for _, qn := range sortedNames {
		prevTbl, hadPrev := prevTables[qn]
		currTbl, hasCurr := currTables[qn]

		if !hadPrev && hasCurr {
			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: currTbl.Schema,
				OriginalTable:  currTbl.Name,
				Kind:           ddlKindAddTable,
				Classification: DDLClassSafe,
				RequiresResync: false,
				Detail:         fmt.Sprintf("new table %s added", qn),
			})

			for _, col := range currTbl.Columns {
				res.NewColumns = append(res.NewColumns, NewColumnChange{
					Table:          qn,
					OriginalSchema: currTbl.Schema,
					OriginalTable:  currTbl.Name,
					Column:         col,
				})
			}

			continue
		}

		if hadPrev && !hasCurr {
			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: prevTbl.Schema,
				OriginalTable:  prevTbl.Name,
				Kind:           ddlKindDropTable,
				Classification: DDLClassBreaking,
				RequiresResync: true,
				Detail:         fmt.Sprintf("table %s dropped", qn),
			})
			resyncSet[qn] = true

			continue
		}

		diffExistingTable(qn, prevTbl, currTbl, res, resyncSet)
	}

	for tbl := range resyncSet {
		res.ResyncTables = append(res.ResyncTables, tbl)
	}

	sort.Strings(res.ResyncTables)

	return res
}

func unionSortedTableNames(
	prevTables, currTables map[string]models.TableSchema,
) []string {
	allNames := make(map[string]bool, len(prevTables)+len(currTables))
	for k := range prevTables {
		allNames[k] = true
	}

	for k := range currTables {
		allNames[k] = true
	}

	sortedNames := make([]string, 0, len(allNames))
	for k := range allNames {
		sortedNames = append(sortedNames, k)
	}

	sort.Strings(sortedNames)

	return sortedNames
}

func diffExistingTable(
	qn string,
	prevTbl, currTbl models.TableSchema,
	res *CatalogDiffResult,
	resyncSet map[string]bool,
) {
	if !sameStringSliceCI(prevTbl.PrimaryKey, currTbl.PrimaryKey) {
		res.Changes = append(res.Changes, DDLChange{
			Table:          qn,
			OriginalSchema: currTbl.Schema,
			OriginalTable:  currTbl.Name,
			Kind:           ddlKindAlterPrimaryKey,
			Classification: DDLClassBreaking,
			RequiresResync: true,
			Detail: fmt.Sprintf("primary key changed from (%s) to (%s)",
				strings.Join(prevTbl.PrimaryKey, ","), strings.Join(currTbl.PrimaryKey, ",")),
			KeyColumns:         currTbl.PrimaryKey,
			PreviousKeyColumns: prevTbl.PrimaryKey,
		})
		resyncSet[qn] = true
	}

	prevRI := normalizeReplicaIdentity(prevTbl.ReplicaIdentity)
	currRI := normalizeReplicaIdentity(currTbl.ReplicaIdentity)

	if prevRI != currRI {
		breaking := currRI == replicaIdentityNothing ||
			(prevRI == replicaIdentityFull && currRI == replicaIdentityDefault)
		cls := DDLClassSafe

		if breaking {
			cls = DDLClassBreaking
			resyncSet[qn] = true
		}

		res.Changes = append(res.Changes, DDLChange{
			Table:          qn,
			Kind:           "alter_replica_identity",
			Classification: cls,
			RequiresResync: breaking,
			Detail:         fmt.Sprintf("replica identity changed from %s to %s", prevRI, currRI),
		})
	}

	diffTableColumns(qn, currTbl.Schema, currTbl.Name, prevTbl.Columns, currTbl.Columns, res, resyncSet)
}

func diffTableColumns(
	qn string,
	origSchema, origTable string,
	prevColList, currColList []models.ColumnSchema,
	res *CatalogDiffResult,
	resyncSet map[string]bool,
) {
	prevCols := indexColumns(prevColList)
	currCols := indexColumns(currColList)

	colNames := make(map[string]bool, len(prevCols)+len(currCols))
	for c := range prevCols {
		colNames[c] = true
	}

	for c := range currCols {
		colNames[c] = true
	}

	sortedCols := make([]string, 0, len(colNames))
	for c := range colNames {
		sortedCols = append(sortedCols, c)
	}

	sort.Strings(sortedCols)

	for _, colName := range sortedCols {
		prevCol, hadCol := prevCols[colName]
		currCol, hasCol := currCols[colName]

		if !hadCol && hasCol {
			res.NewColumns = append(res.NewColumns, NewColumnChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         currCol,
			})

			if !currCol.Nullable && !currCol.HasDefault {
				res.Changes = append(res.Changes, DDLChange{
					Table:          qn,
					OriginalSchema: origSchema,
					OriginalTable:  origTable,
					Column:         currCol.Name,
					ColumnDataType: currCol.DataType,
					Kind:           "add_column_not_null_no_default",
					Classification: DDLClassBreaking,
					RequiresResync: true,
					Detail: fmt.Sprintf(
						"NOT NULL column %s.%s added without default; table resync required", qn, colName,
					),
				})
				resyncSet[qn] = true

				continue
			}

			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         currCol.Name,
				ColumnDataType: currCol.DataType,
				Kind:           "add_column",
				Classification: DDLClassSafe,
				RequiresResync: false,
				Detail:         fmt.Sprintf("column %s.%s (%s) added", qn, colName, currCol.DataType),
			})

			continue
		}

		if hadCol && !hasCol {
			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         prevCol.Name,
				Kind:           ddlKindDropColumn,
				Classification: DDLClassBreaking,
				RequiresResync: true,
				Detail:         fmt.Sprintf("column %s.%s dropped; table resync required", qn, colName),
			})
			resyncSet[qn] = true

			continue
		}

		if !strings.EqualFold(strings.TrimSpace(prevCol.DataType), strings.TrimSpace(currCol.DataType)) {
			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         currCol.Name,
				ColumnDataType: currCol.DataType,
				Kind:           ddlKindAlterColumnType,
				Classification: DDLClassBreaking,
				RequiresResync: true,
				Detail: fmt.Sprintf(
					"column %s.%s type changed from %s to %s; table resync required",
					qn, colName, prevCol.DataType, currCol.DataType,
				),
			})
			resyncSet[qn] = true
		}
	}
}

func indexSchemaTables(schema *models.DatabaseSchema) map[string]models.TableSchema {
	out := make(map[string]models.TableSchema)
	if schema == nil {
		return out
	}

	for _, t := range schema.Tables {
		out[t.QualifiedName()] = t
	}

	return out
}

func indexColumns(cols []models.ColumnSchema) map[string]models.ColumnSchema {
	out := make(map[string]models.ColumnSchema, len(cols))
	for _, c := range cols {
		out[strings.ToLower(strings.TrimSpace(c.Name))] = c
	}

	return out
}

func sameStringSliceCI(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}

	return true
}

func normalizeReplicaIdentity(ri string) string {
	s := strings.ToLower(strings.TrimSpace(ri))
	if s == "" {
		return replicaIdentityDefault
	}

	return s
}
