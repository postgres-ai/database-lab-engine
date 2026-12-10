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
	ddlKindAddTable               = "add_table"
	ddlKindDropTable              = "drop_table"
	ddlKindDropColumn             = "drop_column"
	ddlKindAlterColumnType        = "alter_column_type"
	ddlKindAlterColumnNull        = "alter_column_nullability"
	ddlKindAlterColumnDefault     = "alter_column_default"
	ddlKindAlterPrimaryKey        = "alter_primary_key"
	ddlKindAttachPartition        = "attach_partition"
	ddlKindCheckConstraintChanged = "check_constraint_changed"
	ddlKindDetachPartition        = "detach_partition"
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
	// DefaultExpr and PreviousDefault carry column DEFAULT expressions for ADD COLUMN and ALTER COLUMN DEFAULT.
	DefaultExpr     string `json:"default_expr,omitempty"`
	PreviousDefault string `json:"previous_default,omitempty"`
	// Nullable carries the target nullability for alter_column_nullability changes.
	Nullable *bool `json:"nullable,omitempty"`
	// ParentSchema, ParentTable, and PartitionBound describe attach_partition / detach_partition changes.
	ParentSchema   string `json:"parent_schema,omitempty"`
	ParentTable    string `json:"parent_table,omitempty"`
	PartitionBound string `json:"partition_bound,omitempty"`
}

// NewColumnChange identifies a newly added column detected via catalog diff so the pipeline
// can enforce C6 new-column drift policy.
type NewColumnChange struct {
	Table          string              `json:"table"`
	OriginalSchema string              `json:"original_schema,omitempty"`
	OriginalTable  string              `json:"original_table,omitempty"`
	Column         models.ColumnSchema `json:"column"`
	DefaultExpr    string              `json:"default_expr,omitempty"`
}

// CatalogDiffResult summarizes schema differences found by CatalogDiffFallback.
type CatalogDiffResult struct {
	Changes      []DDLChange       `json:"changes,omitempty"`
	ResyncTables []string          `json:"resync_tables,omitempty"`
	NewColumns   []NewColumnChange `json:"new_columns,omitempty"`
}

// emitDDLMessageBody is the body of _dblab_cdc.emit_ddl_message(), as pg_proc.prosrc stores it. Besides
// emitting every DDL command, it warns the session whose CREATE TABLE or ALTER TABLE leaves a
// permanent table without a usable replica identity while a publication publishes its updates or
// deletes, which PostgreSQL then rejects on that table. The check runs in a block of its own, so it
// never fails the DDL; it needs no privilege beyond reading the catalogs.
const emitDDLMessageBody = `
declare
    cmd record;
    rel record;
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

    -- a partitioned table is not checked: update and delete check the identity of each partition.
    begin
        for rel in
            select
                c.oid::pg_catalog.regclass::text as name,
                (
                    select pg_catalog.string_agg(p.pubname::text, ', ' order by p.pubname)
                    from pg_catalog.pg_publication p
                    where (p.pubupdate or p.pubdelete)
                      and case when p.puballtables then true else exists (
                          select 1
                          from pg_catalog.pg_get_publication_tables(p.pubname::text) pt
                          where pt.relid = c.oid
                             or pt.relid in (select a.relid from pg_catalog.pg_partition_ancestors(c.oid) a)
                      ) end
                ) as publications
            from pg_catalog.pg_class c
            where c.oid in (
                select d.objid
                from pg_catalog.pg_event_trigger_ddl_commands() d
                where d.object_type = 'table'
                  and d.command_tag in ('CREATE TABLE', 'CREATE TABLE AS', 'SELECT INTO', 'ALTER TABLE')
            )
              and c.relkind = 'r'
              and c.relpersistence = 'p'
              and (
                  c.relreplident = 'n'
                  or (c.relreplident = 'd' and not exists (
                      select 1 from pg_catalog.pg_index i
                      where i.indrelid = c.oid and i.indisprimary and i.indisvalid and i.indimmediate))
                  or (c.relreplident = 'i' and not exists (
                      select 1 from pg_catalog.pg_index i
                      where i.indrelid = c.oid and i.indisreplident and i.indisvalid))
              )
        loop
            continue when rel.publications is null;

            raise warning 'update and delete on table % fail: it has no replica identity and is published by %',
                rel.name, rel.publications
                using hint = pg_catalog.format(
                    'Add a primary key, or set the replica identity: alter table %s replica identity full.', rel.name);
        end loop;
    exception when others then
        null;
    end;
end;
`

// BuildDDLEventTriggerSQL returns a pure-SQL DDL capture installer requiring zero C extensions
// and zero shared_preload_libraries changes (compatible with RDS, Aurora, Supabase, Cloud SQL,
// and self-managed PostgreSQL).
//
// Installs BOTH:
//   - ddl_command_end (via pg_event_trigger_ddl_commands()) for CREATE/ALTER DDL;
//   - sql_drop (via pg_event_trigger_dropped_objects()) for DROP TABLE / DROP COLUMN.
//
// Functions are created with create or replace, so every install brings an earlier one up to date.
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
as $$`+emitDDLMessageBody+`$$;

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
	return CatalogDiffFallbackWithExtras(prevSchema, currSchema, nil, nil)
}

// CatalogDiffFallbackWithExtras compares prevSchema and currSchema along with optional pg_catalog
// extras (column DEFAULT expressions), emitting ADD COLUMN defaults, ALTER COLUMN SET/DROP DEFAULT,
// SET/DROP NOT NULL, and partition ATTACH/DETACH changes.
func CatalogDiffFallbackWithExtras(
	prevSchema, currSchema *models.DatabaseSchema,
	prevExtras, currExtras *SchemaExtras,
) *CatalogDiffResult {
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
					DefaultExpr:    currExtras.ColumnDefault(qn, col.Name),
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

		diffExistingTable(qn, prevTbl, currTbl, prevExtras, currExtras, res, resyncSet)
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

func diffCheckConstraints(qn string, prev, curr models.TableSchema, res *CatalogDiffResult) {
	previous := make(map[string]models.CheckConstraint, len(prev.CheckConstraints))
	for _, chk := range prev.CheckConstraints {
		previous[chk.Name] = chk
	}

	for _, chk := range curr.CheckConstraints {
		before, existed := previous[chk.Name]
		delete(previous, chk.Name)

		if !existed || before.Expression != chk.Expression || before.NotValid != chk.NotValid || before.Unsafe != chk.Unsafe {
			appendCheckConstraintChange(qn, curr, chk.Name, res)
		}
	}

	for _, chk := range prev.CheckConstraints {
		if _, removed := previous[chk.Name]; removed {
			appendCheckConstraintChange(qn, curr, chk.Name, res)
		}
	}
}

func appendCheckConstraintChange(qn string, table models.TableSchema, name string, res *CatalogDiffResult) {
	res.Changes = append(res.Changes, DDLChange{
		Table:          qn,
		OriginalSchema: table.Schema,
		OriginalTable:  table.Name,
		Column:         name,
		Kind:           ddlKindCheckConstraintChanged,
		Classification: DDLClassSafe,
		Detail:         fmt.Sprintf("CHECK %s changed on %s", name, qn),
	})
}

func diffExistingTable(
	qn string,
	prevTbl, currTbl models.TableSchema,
	prevExtras, currExtras *SchemaExtras,
	res *CatalogDiffResult,
	resyncSet map[string]bool,
) {
	diffPartitionAttachment(qn, prevTbl, currTbl, res)
	diffCheckConstraints(qn, prevTbl, currTbl, res)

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

	diffTableColumns(qn, currTbl.Schema, currTbl.Name, prevTbl.Columns, currTbl.Columns, prevExtras, currExtras, res, resyncSet)
}

func diffPartitionAttachment(qn string, prevTbl, currTbl models.TableSchema, res *CatalogDiffResult) {
	prevParent := immediateParentQN(prevTbl)
	currParent := immediateParentQN(currTbl)

	if prevTbl.IsPartition && prevParent != "" && (!currTbl.IsPartition || prevParent != currParent) {
		res.Changes = append(res.Changes, DDLChange{
			Table:          qn,
			OriginalSchema: currTbl.Schema,
			OriginalTable:  currTbl.Name,
			Kind:           ddlKindDetachPartition,
			Classification: DDLClassSafe,
			ParentSchema:   prevTbl.ImmediateParentSchema,
			ParentTable:    prevTbl.ImmediateParentTable,
			Detail:         fmt.Sprintf("partition %s detached from %s", qn, prevParent),
		})
	}

	if currTbl.IsPartition && currParent != "" && strings.TrimSpace(currTbl.PartitionBound) != "" &&
		(!prevTbl.IsPartition || prevParent != currParent) {
		res.Changes = append(res.Changes, DDLChange{
			Table:          qn,
			OriginalSchema: currTbl.Schema,
			OriginalTable:  currTbl.Name,
			Kind:           ddlKindAttachPartition,
			Classification: DDLClassSafe,
			ParentSchema:   currTbl.ImmediateParentSchema,
			ParentTable:    currTbl.ImmediateParentTable,
			PartitionBound: strings.TrimSpace(currTbl.PartitionBound),
			Detail:         fmt.Sprintf("partition %s attached to %s (%s)", qn, currParent, strings.TrimSpace(currTbl.PartitionBound)),
		})
	}
}

func immediateParentQN(tbl models.TableSchema) string {
	if strings.TrimSpace(tbl.ImmediateParentTable) == "" {
		return ""
	}

	return models.NormalizeTableName(tbl.ImmediateParentSchema, tbl.ImmediateParentTable)
}

func diffTableColumns(
	qn string,
	origSchema, origTable string,
	prevColList, currColList []models.ColumnSchema,
	prevExtras, currExtras *SchemaExtras,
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
			defaultExpr := currExtras.ColumnDefault(qn, currCol.Name)

			res.NewColumns = append(res.NewColumns, NewColumnChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         currCol,
				DefaultExpr:    defaultExpr,
			})

			if !currCol.Nullable && !currCol.HasDefault && defaultExpr == "" {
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

			nullableCopy := currCol.Nullable

			res.Changes = append(res.Changes, DDLChange{
				Table:          qn,
				OriginalSchema: origSchema,
				OriginalTable:  origTable,
				Column:         currCol.Name,
				ColumnDataType: currCol.DataType,
				Kind:           "add_column",
				Classification: DDLClassSafe,
				RequiresResync: false,
				DefaultExpr:    defaultExpr,
				Nullable:       &nullableCopy,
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

		diffExistingColumn(qn, origSchema, origTable, colName, prevCol, currCol, prevExtras, currExtras, res, resyncSet)
	}
}

func diffExistingColumn(
	qn, origSchema, origTable, colName string,
	prevCol, currCol models.ColumnSchema,
	prevExtras, currExtras *SchemaExtras,
	res *CatalogDiffResult,
	resyncSet map[string]bool,
) {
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

	if prevCol.Nullable != currCol.Nullable {
		nullableCopy := currCol.Nullable
		action := "set not null"

		if currCol.Nullable {
			action = "drop not null"
		}

		res.Changes = append(res.Changes, DDLChange{
			Table:          qn,
			OriginalSchema: origSchema,
			OriginalTable:  origTable,
			Column:         currCol.Name,
			Kind:           ddlKindAlterColumnNull,
			Classification: DDLClassSafe,
			Nullable:       &nullableCopy,
			Detail:         fmt.Sprintf("column %s.%s altered (%s)", qn, colName, action),
		})
	}

	prevDef := strings.TrimSpace(prevExtras.ColumnDefault(qn, prevCol.Name))
	currDef := strings.TrimSpace(currExtras.ColumnDefault(qn, currCol.Name))

	defaultChanged := prevDef != currDef
	if prevExtras == nil && currExtras == nil {
		defaultChanged = prevCol.HasDefault && !currCol.HasDefault
	}

	if defaultChanged {
		detail := fmt.Sprintf("column %s.%s default dropped", qn, colName)
		if currDef != "" {
			detail = fmt.Sprintf("column %s.%s default set to %s", qn, colName, currDef)
		}

		res.Changes = append(res.Changes, DDLChange{
			Table:           qn,
			OriginalSchema:  origSchema,
			OriginalTable:   origTable,
			Column:          currCol.Name,
			Kind:            ddlKindAlterColumnDefault,
			Classification:  DDLClassSafe,
			DefaultExpr:     currDef,
			PreviousDefault: prevDef,
			Detail:          detail,
		})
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
