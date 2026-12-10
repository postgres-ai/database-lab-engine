/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// SecondaryIndex represents a valid non-primary PostgreSQL index definition read from pg_catalog.
type SecondaryIndex struct {
	Name       string   `json:"name"`
	Definition string   `json:"definition"`
	Columns    []string `json:"columns,omitempty"`
	Unique     bool     `json:"unique,omitempty"`
}

// SchemaExtras carries pg_catalog metadata complementing models.DatabaseSchema without altering
// shared pkg/models types: column DEFAULT expressions, secondary index definitions, and foreign key
// constraint definitions.
type SchemaExtras struct {
	ColumnDefaults   map[string]map[string]string
	UnsafeDefaults   map[string]map[string]bool
	SecondaryIndexes map[string][]SecondaryIndex
	ForeignKeyDefs   map[string]map[string]string
}

func newSchemaExtras() *SchemaExtras {
	return &SchemaExtras{
		ColumnDefaults:   make(map[string]map[string]string),
		UnsafeDefaults:   make(map[string]map[string]bool),
		SecondaryIndexes: make(map[string][]SecondaryIndex),
		ForeignKeyDefs:   make(map[string]map[string]string),
	}
}

// ColumnDefault returns the introspected DEFAULT expression for tableQN.colName, or "".
func (e *SchemaExtras) ColumnDefault(tableQN, colName string) string {
	if e == nil || e.ColumnDefaults == nil {
		return ""
	}

	cols := e.ColumnDefaults[models.NormalizeTableName("", tableQN)]
	if cols == nil {
		return ""
	}

	return cols[strings.ToLower(strings.TrimSpace(colName))]
}

// TableSecondaryIndexes returns the introspected secondary indexes for tableQN.
func (e *SchemaExtras) TableSecondaryIndexes(tableQN string) []SecondaryIndex {
	if e == nil || e.SecondaryIndexes == nil {
		return nil
	}

	return e.SecondaryIndexes[models.NormalizeTableName("", tableQN)]
}

// ForeignKeyDef returns the pg_get_constraintdef SQL fragment for tableQN/conName, or "".
func (e *SchemaExtras) ForeignKeyDef(tableQN, conName string) string {
	if e == nil || e.ForeignKeyDefs == nil {
		return ""
	}

	defs := e.ForeignKeyDefs[models.NormalizeTableName("", tableQN)]
	if defs == nil {
		return ""
	}

	return defs[conName]
}

// txStatusIdle is the transaction status of a connection outside a transaction.
const txStatusIdle = 'I'

const introspectTablesQuery = `
with recursive inh_roots as (
    select
        i.inhrelid as child_oid,
        i.inhparent as root_oid
    from pg_catalog.pg_inherits i
    union all
    select
        r.child_oid,
        i.inhparent as root_oid
    from inh_roots r
    join pg_catalog.pg_inherits i on i.inhrelid = r.root_oid
),
top_roots as (
    select distinct on (r.child_oid)
        r.child_oid,
        rn.nspname as root_schema,
        rc.relname as root_table
    from inh_roots r
    join pg_catalog.pg_class rc on rc.oid = r.root_oid
    join pg_catalog.pg_namespace rn on rn.oid = rc.relnamespace
    where not exists (
        select 1 from pg_catalog.pg_inherits p where p.inhrelid = r.root_oid
    )
    order by r.child_oid, rn.nspname, rc.relname
),
immediate_parents as (
    select distinct on (i.inhrelid)
        i.inhrelid as child_oid,
        pn.nspname as parent_schema,
        pc.relname as parent_table
    from pg_catalog.pg_inherits i
    join pg_catalog.pg_class pc on pc.oid = i.inhparent
    join pg_catalog.pg_namespace pn on pn.oid = pc.relnamespace
    order by i.inhrelid, i.inhseqno
)
select
    n.nspname as table_schema,
    c.relname as table_name,
    c.relreplident::text as replica_identity,
    (c.relkind = 'p') as is_partitioned,
    coalesce((pg_catalog.to_jsonb(c) ->> 'relispartition')::boolean, false) as is_partition,
    coalesce(tr.root_schema, '') as parent_schema,
    coalesce(tr.root_table, '') as parent_table,
    coalesce(ip.parent_schema, '') as imm_parent_schema,
    coalesce(ip.parent_table, '') as imm_parent_table,
    coalesce(pg_catalog.pg_get_partkeydef(c.oid), '') as partition_key,
    coalesce(pg_catalog.pg_get_expr(c.relpartbound, c.oid), '') as partition_bound,
    c.oid as table_oid
from pg_catalog.pg_class c
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
left join top_roots tr on tr.child_oid = c.oid
left join immediate_parents ip on ip.child_oid = c.oid
where c.relkind in ('r', 'p')
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname;
`

// PostgreSQL omits dependencies on pinned objects from pg_depend, so the catalog's
// parsed expression must also be inspected for the functions implementing built-in
// calls and operators. Restrict replay to node kinds whose behavior is accounted for
// here. For example, SQL value functions and I/O casts are not immutable calls.
const portableExpressionSQL = `
    not exists (
        select 1
        from pg_catalog.pg_depend dep
        where dep.classid = '%[1]s'::pg_catalog.regclass and dep.objid = %[2]s
          and not (dep.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass and dep.refobjid = %[3]s)
    )
    and not exists (
        select 1
        from pg_catalog.regexp_matches(%[4]s::text, '[{]([A-Z][A-Z0-9_]*)', 'g') as node(parts)
        where node.parts[1] not in (
            'CONST', 'VAR', 'FUNCEXPR', 'OPEXPR', 'DISTINCTEXPR', 'NULLIFEXPR',
            'SCALARARRAYOPEXPR', 'BOOLEXPR', 'NULLTEST', 'BOOLEANTEST',
            'RELABELTYPE', 'ARRAYEXPR', 'COALESCEEXPR', 'CASEEXPR', 'CASEWHEN', 'CASETESTEXPR'
        )
    )
    and not exists (
        select 1
        from pg_catalog.regexp_matches(%[4]s::text, ':(funcid|opno) ([0-9]+)', 'g') as invoked(parts)
        left join pg_catalog.pg_operator op on invoked.parts[1] = 'opno' and op.oid = invoked.parts[2]::pg_catalog.oid
        left join pg_catalog.pg_proc proc on proc.oid = case
            when invoked.parts[1] = 'opno' then op.oprcode::pg_catalog.oid else invoked.parts[2]::pg_catalog.oid end
        where proc.oid is null
           or proc.pronamespace <> 'pg_catalog'::pg_catalog.regnamespace
           or proc.provolatile <> 'i'
    )
`

const introspectColumnsQueryTemplate = `
with recursive domain_types as (
    select t.oid as domain_oid, t.typbasetype as type_oid, t.typtypmod as type_mod
    from pg_catalog.pg_type t
    where t.typtype = 'd'
    union all
    select d.domain_oid, t.typbasetype, t.typtypmod
    from domain_types d
    join pg_catalog.pg_type t on t.oid = d.type_oid
    where t.typtype = 'd'
),
domain_bases as (
    select d.domain_oid, d.type_oid, d.type_mod
    from domain_types d
    join pg_catalog.pg_type t on t.oid = d.type_oid
    where t.typtype <> 'd'
)
select
    n.nspname as table_schema,
    c.relname as table_name,
    a.attname as column_name,
    pg_catalog.format_type(a.atttypid, a.atttypmod) as data_type,
    (not a.attnotnull) as is_nullable,
    a.atthasdef as has_default,
    (a.attstorage in ('x', 'e')) as is_toastable,
    (coalesce(pg_catalog.to_jsonb(a) ->> 'attgenerated', '') <> '') as is_generated,
    coalesce(pg_catalog.to_jsonb(a) ->> 'attidentity', '') as identity_kind,
    exists (
        select 1
        from pg_catalog.pg_opclass oc
        join pg_catalog.pg_am am on am.oid = oc.opcmethod
        where am.amname = 'btree'
          and oc.opcdefault
          and (oc.opcintype = a.atttypid or oc.opcintype = t.typbasetype)
    ) as supports_equality,
    a.attnum::int as attnum,
    coalesce(pg_catalog.format_type(b.type_oid, b.type_mod), '') as base_type,
    bt.typtype::text as type_kind,
    (
        select pg_catalog.array_agg(e.enumlabel::text order by e.enumsortorder)
        from pg_catalog.pg_enum e
        where e.enumtypid = bt.oid
    ) as enum_labels,
    coalesce(pg_catalog.pg_get_expr(ad.adbin, ad.adrelid), '') as default_expr,
    (PORTABLE_EXPRESSION) as portable_default
from pg_catalog.pg_attribute a
join pg_catalog.pg_class c on c.oid = a.attrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
join pg_catalog.pg_type t on t.oid = a.atttypid
left join domain_bases b on b.domain_oid = a.atttypid
join pg_catalog.pg_type bt on bt.oid = coalesce(b.type_oid, a.atttypid)
left join pg_catalog.pg_attrdef ad on ad.adrelid = a.attrelid and ad.adnum = a.attnum
where c.relkind in ('r', 'p')
  and a.attnum > 0
  and not a.attisdropped
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, a.attnum;
`

const introspectPKQuery = `
select
    n.nspname as table_schema,
    c.relname as table_name,
    a.attname as column_name
from pg_catalog.pg_constraint con
join pg_catalog.pg_class c on c.oid = con.conrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
join pg_catalog.unnest(con.conkey) with ordinality as k(attnum, ord) on true
join pg_catalog.pg_attribute a on a.attrelid = c.oid and a.attnum = k.attnum
where con.contype = 'p'
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, k.ord;
`

// introspectUniqueQuery lists the key columns of valid, unique, non-partial, non-expression indexes
// that do not back a deferrable constraint: ON CONFLICT rejects a deferrable arbiter, and an invalid
// index enforces nothing. INCLUDE columns follow the key columns in indkey and are cut off at
// indnkeyatts (read through to_jsonb because the column only exists from PostgreSQL 11; before that
// every column is a key).
const introspectUniqueQuery = `
select
    n.nspname as table_schema,
    c.relname as table_name,
    ic.relname as index_name,
    a.attname as column_name
from pg_catalog.pg_index idx
join pg_catalog.pg_class c on c.oid = idx.indrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
join pg_catalog.pg_class ic on ic.oid = idx.indexrelid
join pg_catalog.unnest(idx.indkey) with ordinality as k(attnum, ord)
    on k.ord <= coalesce((pg_catalog.to_jsonb(idx) ->> 'indnkeyatts')::int, idx.indnatts)
join pg_catalog.pg_attribute a on a.attrelid = c.oid and a.attnum = k.attnum
where idx.indisunique
  and idx.indisvalid
  and not idx.indisprimary
  and idx.indpred is null
  and idx.indexprs is null
  and not exists (
      select 1 from pg_catalog.pg_constraint dc
      where dc.conindid = idx.indexrelid and dc.condeferrable
  )
  and c.relkind in ('r', 'p')
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, ic.relname, k.ord;
`

// introspectFKQuery uses the multi-argument unnest, which PostgreSQL accepts only unqualified and
// always resolves to pg_catalog.unnest.
const introspectFKQuery = `
select
    n.nspname as table_schema,
    c.relname as table_name,
    con.conname as constraint_name,
    a.attname as column_name,
    fn.nspname as ref_schema,
    fc.relname as ref_table,
    fa.attname as ref_column,
    coalesce(pg_catalog.pg_get_constraintdef(con.oid), '') as constraint_def
from pg_catalog.pg_constraint con
join pg_catalog.pg_class c on c.oid = con.conrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
join pg_catalog.pg_class fc on fc.oid = con.confrelid
join pg_catalog.pg_namespace fn on fn.oid = fc.relnamespace
join unnest(con.conkey, con.confkey) with ordinality as k(attnum, fattnum, ord) on true
join pg_catalog.pg_attribute a on a.attrelid = c.oid and a.attnum = k.attnum
join pg_catalog.pg_attribute fa on fa.attrelid = fc.oid and fa.attnum = k.fattnum
where con.contype = 'f'
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, con.conname, k.ord;
`

var introspectColumnsQuery = strings.Replace(introspectColumnsQueryTemplate, "PORTABLE_EXPRESSION",
	fmt.Sprintf(portableExpressionSQL, "pg_catalog.pg_attrdef", "ad.oid", "ad.adrelid", "ad.adbin"), 1)

const introspectCheckQueryTemplate = `
select
    n.nspname as table_schema,
    c.relname as table_name,
    con.conname as constraint_name,
    coalesce(pg_catalog.pg_get_constraintdef(con.oid), '') as constraint_def,
    coalesce((
        select pg_catalog.array_agg(a.attname::text order by k.ord)
        from pg_catalog.unnest(con.conkey) with ordinality as k(attnum, ord)
        join pg_catalog.pg_attribute a on a.attrelid = c.oid and a.attnum = k.attnum
    ), '{}'::text[]) as column_names,
    con.convalidated,
    (PORTABLE_EXPRESSION) as portable_check
from pg_catalog.pg_constraint con
join pg_catalog.pg_class c on c.oid = con.conrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
where con.contype = 'c'
  and con.conislocal
  and c.relkind in ('r', 'p')
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, con.conname;
`

var introspectCheckQuery = strings.Replace(introspectCheckQueryTemplate, "PORTABLE_EXPRESSION",
	fmt.Sprintf(portableExpressionSQL, "pg_catalog.pg_constraint", "con.oid", "con.conrelid", "con.conbin"), 1)

const introspectSecondaryIndexesQuery = `
select
    n.nspname as table_schema,
    c.relname as table_name,
    ic.relname as index_name,
    coalesce(pg_catalog.pg_get_indexdef(idx.indexrelid), '') as index_def,
    idx.indisunique as is_unique,
    coalesce((
        select pg_catalog.array_agg(distinct col_name order by col_name)
        from (
            select a.attname::text as col_name
            from pg_catalog.unnest(idx.indkey) as k(attnum)
            join pg_catalog.pg_attribute a on a.attrelid = c.oid and a.attnum = k.attnum
            where k.attnum > 0
            union
            select a.attname::text as col_name
            from pg_catalog.pg_depend dep
            join pg_catalog.pg_attribute a on a.attrelid = dep.refobjid and a.attnum = dep.refobjsubid
            where dep.classid = 'pg_catalog.pg_class'::regclass
              and dep.objid = idx.indexrelid
              and dep.refclassid = 'pg_catalog.pg_class'::regclass
              and dep.refobjid = c.oid
              and dep.refobjsubid > 0
              and not a.attisdropped
        ) cols
    ), '{}'::text[]) as column_names
from pg_catalog.pg_index idx
join pg_catalog.pg_class c on c.oid = idx.indrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
join pg_catalog.pg_class ic on ic.oid = idx.indexrelid
where not idx.indisprimary
  and idx.indisvalid
  and c.relkind in ('r', 'p')
  and not coalesce((pg_catalog.to_jsonb(c) ->> 'relispartition')::boolean, false)
  and not exists (
      select 1 from pg_catalog.pg_constraint con
      where con.conindid = idx.indexrelid and con.contype = 'x'
  )
  and n.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and n.nspname not like 'pg_toast%'
  and n.nspname not like 'pg_temp_%'
order by n.nspname, c.relname, ic.relname;
`

// IntrospectSchema reads user tables, partition/inheritance roots and parents, columns, generated/identity
// flags, equality operator availability, primary keys, unique indexes, CHECK constraints, replica
// identity settings, and foreign keys from a live PostgreSQL connection. All of it is read in one
// snapshot: on an idle connection IntrospectSchema opens a repeatable read transaction for it, and
// a caller that has a transaction open provides the snapshot itself.
func IntrospectSchema(ctx context.Context, conn *pgx.Conn) (*models.DatabaseSchema, error) {
	schema, _, err := IntrospectSchemaWithExtras(ctx, conn)

	return schema, err
}

// IntrospectSchemaWithExtras reads both the models.DatabaseSchema and complementary SchemaExtras
// (column DEFAULT expressions, secondary index definitions, and FK definitions) in one snapshot.
func IntrospectSchemaWithExtras(ctx context.Context, conn *pgx.Conn) (*models.DatabaseSchema, *SchemaExtras, error) {
	if conn == nil {
		return nil, nil, fmt.Errorf("introspect schema: connection is nil")
	}

	if conn.PgConn().TxStatus() != txStatusIdle {
		return readSchema(ctx, conn)
	}

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, fmt.Errorf("begin schema introspection: %w", err)
	}

	// nothing is written, so the transaction is only ever rolled back.
	defer func() { _ = tx.Rollback(context.Background()) }()

	return readSchema(ctx, conn)
}

// readSchema runs the catalog reads of IntrospectSchemaWithExtras on conn.
func readSchema(ctx context.Context, conn *pgx.Conn) (*models.DatabaseSchema, *SchemaExtras, error) {
	extras := newSchemaExtras()

	tablesByQN, order, err := loadTableMetas(ctx, conn)
	if err != nil {
		return nil, nil, err
	}

	if err := loadTableColumns(ctx, conn, tablesByQN, extras); err != nil {
		return nil, nil, err
	}

	if err := loadTablePrimaryKeys(ctx, conn, tablesByQN); err != nil {
		return nil, nil, err
	}

	if err := loadTableUniqueIndexes(ctx, conn, tablesByQN); err != nil {
		return nil, nil, err
	}

	if err := loadTableCheckConstraints(ctx, conn, tablesByQN); err != nil {
		return nil, nil, err
	}

	if err := loadTableForeignKeys(ctx, conn, tablesByQN, extras); err != nil {
		return nil, nil, err
	}

	if err := loadTableSecondaryIndexes(ctx, conn, tablesByQN, extras); err != nil {
		return nil, nil, err
	}

	parents, err := loadInheritance(ctx, conn, inheritanceQuery, false)
	if err != nil {
		return nil, nil, err
	}

	for qn, from := range parents {
		if tbl, ok := tablesByQN[qn]; ok {
			tbl.InheritsFrom = from
		}
	}

	sort.Strings(order)

	out := &models.DatabaseSchema{
		Tables: make([]models.TableSchema, 0, len(order)),
	}

	for _, qn := range order {
		out.Tables = append(out.Tables, *tablesByQN[qn])
	}

	return out, extras, nil
}

func loadTableMetas(
	ctx context.Context,
	conn *pgx.Conn,
) (map[string]*models.TableSchema, []string, error) {
	rows, err := conn.Query(ctx, introspectTablesQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("query tables: %w", err)
	}
	defer rows.Close()

	tablesByQN := make(map[string]*models.TableSchema)

	var order []string

	for rows.Next() {
		var (
			schemaName, tableName, relReplIdent string
			isPartitioned, isPartition          bool
			parentSchema, parentTable           string
			immParentSchema, immParentTable     string
			partitionKey, partitionBound        string
			tableOID                            uint32
		)

		if err := rows.Scan(
			&schemaName,
			&tableName,
			&relReplIdent,
			&isPartitioned,
			&isPartition,
			&parentSchema,
			&parentTable,
			&immParentSchema,
			&immParentTable,
			&partitionKey,
			&partitionBound,
			&tableOID,
		); err != nil {
			return nil, nil, fmt.Errorf("scan table row: %w", err)
		}

		parentQN := ""
		if strings.TrimSpace(parentTable) != "" {
			parentQN = models.NormalizeTableName(parentSchema, parentTable)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		tablesByQN[qn] = &models.TableSchema{
			Schema:                schemaName,
			Name:                  tableName,
			ReplicaIdentity:       mapPgReplicaIdentity(relReplIdent),
			IsPartitioned:         isPartitioned,
			IsPartition:           isPartition,
			ParentTable:           parentQN,
			ImmediateParentSchema: immParentSchema,
			ImmediateParentTable:  immParentTable,
			PartitionKey:          partitionKey,
			PartitionBound:        partitionBound,
			OID:                   tableOID,
		}

		order = append(order, qn)
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate tables: %w", err)
	}

	return tablesByQN, order, nil
}

func loadTableColumns(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
	extras *SchemaExtras,
) error {
	rows, err := conn.Query(ctx, introspectColumnsQuery)
	if err != nil {
		return fmt.Errorf("query columns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			schemaName, tableName, colName, dataType string
			nullable, hasDefault, toastable          bool
			isGenerated, supportsEq                  bool
			identityKind, baseType, typeKind         string
			attNum                                   int
			enumLabels                               []string
			defaultExpr                              string
			portableDefault                          bool
		)

		if err := rows.Scan(
			&schemaName, &tableName, &colName, &dataType,
			&nullable, &hasDefault, &toastable,
			&isGenerated, &identityKind, &supportsEq, &attNum,
			&baseType, &typeKind, &enumLabels, &defaultExpr, &portableDefault,
		); err != nil {
			return fmt.Errorf("scan column row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		tbl, ok := tablesByQN[qn]

		if !ok {
			continue
		}

		eqCopy := supportsEq

		tbl.Columns = append(tbl.Columns, models.ColumnSchema{
			Name:             colName,
			DataType:         dataType,
			Nullable:         nullable,
			HasDefault:       hasDefault,
			IsTOASTable:      toastable,
			Generated:        isGenerated,
			Identity:         strings.TrimSpace(identityKind),
			SupportsEquality: &eqCopy,
			AttNum:           attNum,
			BaseType:         baseType,
			TypeKind:         typeKind,
			EnumLabels:       enumLabels,
		})

		if extras != nil && strings.TrimSpace(defaultExpr) != "" && !isGenerated {
			if extras.ColumnDefaults[qn] == nil {
				extras.ColumnDefaults[qn] = make(map[string]string)
			}

			columnKey := strings.ToLower(strings.TrimSpace(colName))
			extras.ColumnDefaults[qn][columnKey] = strings.TrimSpace(defaultExpr)

			if !portableDefault {
				if extras.UnsafeDefaults[qn] == nil {
					extras.UnsafeDefaults[qn] = make(map[string]bool)
				}

				extras.UnsafeDefaults[qn][columnKey] = true
			}
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate columns: %w", err)
	}

	return nil
}

func loadTablePrimaryKeys(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
) error {
	rows, err := conn.Query(ctx, introspectPKQuery)
	if err != nil {
		return fmt.Errorf("query primary keys: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var schemaName, tableName, colName string

		if err := rows.Scan(&schemaName, &tableName, &colName); err != nil {
			return fmt.Errorf("scan primary key row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		if tbl, ok := tablesByQN[qn]; ok {
			tbl.PrimaryKey = append(tbl.PrimaryKey, colName)
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate primary keys: %w", err)
	}

	return nil
}

func loadTableUniqueIndexes(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
) error {
	rows, err := conn.Query(ctx, introspectUniqueQuery)
	if err != nil {
		return fmt.Errorf("query unique indexes: %w", err)
	}
	defer rows.Close()

	type idxKey struct {
		qn   string
		name string
	}

	idxMap := make(map[idxKey]*models.UniqueConstraint)

	var idxOrder []idxKey

	for rows.Next() {
		var schemaName, tableName, indexName, colName string

		if err := rows.Scan(&schemaName, &tableName, &indexName, &colName); err != nil {
			return fmt.Errorf("scan unique index row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		if _, ok := tablesByQN[qn]; !ok {
			continue
		}

		key := idxKey{qn: qn, name: indexName}
		uc, exists := idxMap[key]

		if !exists {
			uc = &models.UniqueConstraint{Name: indexName}
			idxMap[key] = uc

			idxOrder = append(idxOrder, key)
		}

		uc.Columns = append(uc.Columns, colName)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unique indexes: %w", err)
	}

	for _, key := range idxOrder {
		tablesByQN[key.qn].UniqueConstraints = append(tablesByQN[key.qn].UniqueConstraints, *idxMap[key])
	}

	return nil
}

func loadTableCheckConstraints(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
) error {
	rows, err := conn.Query(ctx, introspectCheckQuery)
	if err != nil {
		return fmt.Errorf("query check constraints: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			schemaName, tableName, conName, conDef string
			colNames                               []string
			validated, portable                    bool
		)

		if err := rows.Scan(&schemaName, &tableName, &conName, &conDef, &colNames, &validated, &portable); err != nil {
			return fmt.Errorf("scan check constraint row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		if tbl, ok := tablesByQN[qn]; ok && strings.TrimSpace(conDef) != "" {
			tbl.CheckConstraints = append(tbl.CheckConstraints, models.CheckConstraint{
				Name:       conName,
				Expression: strings.TrimSpace(conDef),
				Columns:    colNames,
				NotValid:   !validated,
				Unsafe:     !portable,
			})
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate check constraints: %w", err)
	}

	return nil
}

func loadTableForeignKeys(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
	extras *SchemaExtras,
) error {
	rows, err := conn.Query(ctx, introspectFKQuery)
	if err != nil {
		return fmt.Errorf("query foreign keys: %w", err)
	}
	defer rows.Close()

	type fkKey struct {
		qn   string
		name string
	}

	fkMap := make(map[fkKey]*models.ForeignKey)

	var fkOrder []fkKey

	for rows.Next() {
		var schemaName, tableName, conName, colName, refSchema, refTable, refCol, conDef string

		if err := rows.Scan(
			&schemaName, &tableName, &conName, &colName, &refSchema, &refTable, &refCol, &conDef,
		); err != nil {
			return fmt.Errorf("scan foreign key row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		if _, ok := tablesByQN[qn]; !ok {
			continue
		}

		key := fkKey{qn: qn, name: conName}
		fk, exists := fkMap[key]

		if !exists {
			fk = &models.ForeignKey{
				Name:             conName,
				ReferencedSchema: refSchema,
				ReferencedTable:  refTable,
			}
			fkMap[key] = fk

			fkOrder = append(fkOrder, key)

			if extras != nil && strings.TrimSpace(conDef) != "" {
				if extras.ForeignKeyDefs[qn] == nil {
					extras.ForeignKeyDefs[qn] = make(map[string]string)
				}

				extras.ForeignKeyDefs[qn][conName] = strings.TrimSpace(conDef)
			}
		}

		fk.Columns = append(fk.Columns, colName)
		fk.ReferencedColumns = append(fk.ReferencedColumns, refCol)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate foreign keys: %w", err)
	}

	for _, key := range fkOrder {
		tablesByQN[key.qn].ForeignKeys = append(tablesByQN[key.qn].ForeignKeys, *fkMap[key])
	}

	return nil
}

func loadTableSecondaryIndexes(
	ctx context.Context,
	conn *pgx.Conn,
	tablesByQN map[string]*models.TableSchema,
	extras *SchemaExtras,
) error {
	if extras == nil {
		return nil
	}

	rows, err := conn.Query(ctx, introspectSecondaryIndexesQuery)
	if err != nil {
		return fmt.Errorf("query secondary indexes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			schemaName, tableName, indexName, indexDef string
			isUnique                                   bool
			colNames                                   []string
		)

		if err := rows.Scan(&schemaName, &tableName, &indexName, &indexDef, &isUnique, &colNames); err != nil {
			return fmt.Errorf("scan secondary index row: %w", err)
		}

		qn := models.NormalizeTableName(schemaName, tableName)
		if _, ok := tablesByQN[qn]; !ok || strings.TrimSpace(indexDef) == "" {
			continue
		}

		extras.SecondaryIndexes[qn] = append(extras.SecondaryIndexes[qn], SecondaryIndex{
			Name:       indexName,
			Definition: strings.TrimSpace(indexDef),
			Columns:    colNames,
			Unique:     isUnique,
		})
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate secondary indexes: %w", err)
	}

	return nil
}

func mapPgReplicaIdentity(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "f":
		return replicaIdentityFull
	case "n":
		return replicaIdentityNothing
	case "i":
		return "index"
	default:
		return replicaIdentityDefault
	}
}
