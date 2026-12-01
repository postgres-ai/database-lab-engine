/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// targetColumn is what a WHERE clause needs to know about a target column.
type targetColumn struct {
	// DataType is the type with its modifier, schema-qualified when search_path does not find it.
	DataType string
	// OperatorSchema is the schema of the = operator of the type when search_path does not find it.
	OperatorSchema string
}

// targetColumnsQuery lists the columns of the target table $1.$2 with their type and, where it lives
// outside pg_catalog, the schema of their = operator: the one of the default btree operator class of
// the column type, or of the base type of a domain. Extension types such as citext or ltree have such
// operators.
const targetColumnsQuery = `
with recursive column_types as (
    select a.attname, a.atttypid as type_oid, pg_catalog.format_type(a.atttypid, a.atttypmod) as data_type
    from pg_catalog.pg_attribute a
    join pg_catalog.pg_class r on r.oid = a.attrelid
    join pg_catalog.pg_namespace s on s.oid = r.relnamespace
    where s.nspname = $1 and r.relname = $2 and a.attnum > 0 and not a.attisdropped
    union all
    select c.attname, t.typbasetype, c.data_type
    from column_types c
    join pg_catalog.pg_type t on t.oid = c.type_oid
    where t.typtype = 'd'
),
outside_operators as (
    select c.attname, n.nspname
    from column_types c
    join pg_catalog.pg_opclass oc on oc.opcintype = c.type_oid and oc.opcdefault
    join pg_catalog.pg_am am on am.oid = oc.opcmethod and am.amname = 'btree'
    join pg_catalog.pg_amop ao on ao.amopfamily = oc.opcfamily and ao.amopstrategy = 3
        and ao.amoplefttype = oc.opcintype and ao.amoprighttype = oc.opcintype
    join pg_catalog.pg_operator o on o.oid = ao.amopopr
    join pg_catalog.pg_namespace n on n.oid = o.oprnamespace
    where n.nspname <> 'pg_catalog'
)
select c.attname::text, c.data_type, coalesce(min(o.nspname::text), '')
from column_types c
left join outside_operators o on o.attname = c.attname
group by c.attname, c.data_type
`

// targetColumns describes, by name, the columns of the target table of rel. A plain = on a column
// whose operator search_path does not find fails, or silently compares it as another type. The
// result is cached on rel until target DDL is applied.
func (c *Consumer) targetColumns(ctx context.Context, tx pgx.Tx, rel *relationInfo) (map[string]targetColumn, error) {
	if rel.TargetColumns != nil {
		return rel.TargetColumns, nil
	}

	rows, err := c.targetExec(tx).Query(ctx, targetColumnsQuery, rel.Schema, rel.Table)
	if err != nil {
		return nil, fmt.Errorf("look up target columns of %s: %w", rel.QualifiedName, err)
	}

	found := make(map[string]targetColumn)

	var name, dataType, operatorSchema string

	if _, err := pgx.ForEachRow(rows, []any{&name, &dataType, &operatorSchema}, func() error {
		found[name] = targetColumn{DataType: dataType, OperatorSchema: operatorSchema}

		return nil
	}); err != nil {
		return nil, fmt.Errorf("read target columns of %s: %w", rel.QualifiedName, err)
	}

	rel.TargetColumns = found

	return found, nil
}

// equalsOperator spells the = operator whose schema is given; empty means one search_path finds.
func equalsOperator(schema string) string {
	if schema == "" {
		return "="
	}

	return "operator(" + quoteIdent(schema) + ".=)"
}
