/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// truncateTarget is one table a TRUNCATE names. A partitioned table is named without ONLY, as
// PostgreSQL requires, and empties every partition the target has; any other table is named with
// ONLY, so inheritance children it has on the target are left alone.
type truncateTarget struct {
	schema string
	name   string
	only   bool
}

// truncateSet is what a TRUNCATE on the target empties: members are every table emptied, partitions
// and the partitioned tables above them included, and targets are the names the statement lists.
type truncateSet struct {
	members [][2]string
	targets []truncateTarget
}

// targetChildrenQuery lists the direct partitions and inheritance children, on the target, of the
// tables in ($1, $2) that are not among them themselves.
const targetChildrenQuery = `
select pn.nspname, p.relname, n.nspname, c.relname
from pg_catalog.pg_inherits i
join pg_catalog.pg_class p on p.oid = i.inhparent
join pg_catalog.pg_namespace pn on pn.oid = p.relnamespace
join pg_catalog.pg_class c on c.oid = i.inhrelid
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
where (pn.nspname, p.relname) in (select s, t from unnest($1::text[], $2::text[]) as m(s, t))
  and (n.nspname, c.relname) not in (select s, t from unnest($1::text[], $2::text[]) as m(s, t))
order by 1, 2, 3, 4
`

// targetOnlyChild is a partition or inheritance child that only the target has, under a table
// that is emptied.
type targetOnlyChild struct {
	parent string
	child  [2]string
}

// planTruncate decides the names a TRUNCATE of members lists. tables are the source tables of
// members, by qualified name. A partitioned table is named itself only when the target has no
// partition under it that is not a member: naming it then empties exactly the members below it
// and keeps it in the statement, which PostgreSQL requires when it references a truncated table
// by foreign key. Otherwise its partitions that are members are named one by one, and the
// target-only partitions are left alone. A partitioned table is never named with ONLY, and every
// other table always is.
func planTruncate(members []models.TableSchema, targetOnly []targetOnlyChild) truncateSet {
	blocked := make(map[string]bool, len(targetOnly))

	byQN := make(map[string]models.TableSchema, len(members))
	for _, t := range members {
		byQN[t.QualifiedName()] = t
	}

	for _, ch := range targetOnly {
		blocked[topRootOf(byQN, ch.parent)] = true
	}

	var set truncateSet

	named := make(map[string]bool)

	for _, t := range members {
		qn := t.QualifiedName()
		set.members = append(set.members, [2]string{t.Schema, t.Name})

		if t.IsPartitioned && !t.IsPartition && !blocked[qn] {
			set.targets = append(set.targets, truncateTarget{schema: t.Schema, name: t.Name})
			named[qn] = true
		}
	}

	for _, t := range members {
		if t.IsPartitioned || (t.IsPartition && named[topRootOf(byQN, t.QualifiedName())]) {
			continue
		}

		set.targets = append(set.targets, truncateTarget{schema: t.Schema, name: t.Name, only: true})
	}

	return set
}

// topRootOf returns the top partitioned table above qn among tables, or qn itself.
func topRootOf(tables map[string]models.TableSchema, qn string) string {
	t, ok := tables[qn]
	if !ok || !t.IsPartition || t.ParentTable == "" {
		return qn
	}

	return t.ParentTable
}

// loadTargetOnlyChildren lists the partitions and inheritance children the target has under
// members that are not members themselves.
func loadTargetOnlyChildren(ctx context.Context, exec targetExecutor, members [][2]string) ([]targetOnlyChild, error) {
	schemas, names := splitRefs(members)

	rows, err := exec.Query(ctx, targetChildrenQuery, schemas, names)
	if err != nil {
		return nil, fmt.Errorf("look up target partitions and children of the truncated tables: %w", err)
	}

	var (
		out                []targetOnlyChild
		ps, pt, cs, ctName string
	)

	if _, err := pgx.ForEachRow(rows, []any{&ps, &pt, &cs, &ctName}, func() error {
		out = append(out, targetOnlyChild{parent: models.NormalizeTableName(ps, pt), child: [2]string{cs, ctName}})

		return nil
	}); err != nil {
		return nil, fmt.Errorf("read target partitions and children of the truncated tables: %w", err)
	}

	return out, nil
}

// targetTableHasRows reports whether the target table, with everything under it, has a row.
func targetTableHasRows(ctx context.Context, exec targetExecutor, table [2]string) (bool, error) {
	rows, err := exec.Query(ctx, "select exists (select 1 from "+quoteQualifiedTable(table[0], table[1])+")")
	if err != nil {
		return false, fmt.Errorf("check rows of target table %s.%s: %w", table[0], table[1], err)
	}

	var has bool

	if _, err := pgx.ForEachRow(rows, []any{&has}, func() error { return nil }); err != nil {
		return false, fmt.Errorf("check rows of target table %s.%s: %w", table[0], table[1], err)
	}

	return has, nil
}

func loadOutsideReferences(ctx context.Context, exec targetExecutor, members [][2]string) ([]foreignKeyRef, error) {
	schemas, names := splitRefs(members)

	rows, err := exec.Query(ctx, outsideReferencesQuery, schemas, names)
	if err != nil {
		return nil, fmt.Errorf("look up foreign keys into the truncated tables: %w", err)
	}

	var (
		refs           []foreignKeyRef
		rs, rt, fs, ft string
	)

	if _, err := pgx.ForEachRow(rows, []any{&rs, &rt, &fs, &ft}, func() error {
		refs = append(refs, foreignKeyRef{referencing: rs + "." + rt, referenced: fs + "." + ft})

		return nil
	}); err != nil {
		return nil, fmt.Errorf("read foreign keys into the truncated tables: %w", err)
	}

	return refs, nil
}

func splitRefs(refs [][2]string) ([]string, []string) {
	schemas := make([]string, len(refs))
	names := make([]string, len(refs))

	for i, r := range refs {
		schemas[i], names[i] = r[0], r[1]
	}

	return schemas, names
}

// truncateCopiedTables empties the tables a truncating copy fills, and only those, in one TRUNCATE
// without CASCADE (planTruncate), so foreign keys among them are satisfied and no other table is
// emptied. It stops the copy with a permanent error, before anything is emptied, when
//   - a target table outside the copy references a copied table by foreign key: TRUNCATE would
//     refuse, and CASCADE would empty a table the copy does not fill;
//   - a partition or inheritance child that only the target has, under a copied table, has rows:
//     left alone, its rows would stay in the copied table, which would then hold rows the source
//     does not have. An empty one is left alone.
func truncateCopiedTables(ctx context.Context, exec targetExecutor, members []models.TableSchema) error {
	set := planTruncate(members, nil)

	refs, err := loadOutsideReferences(ctx, exec, set.members)
	if err != nil {
		return err
	}

	if len(refs) > 0 {
		return truncateBlockedError(refs)
	}

	children, err := loadTargetOnlyChildren(ctx, exec, set.members)
	if err != nil {
		return err
	}

	var withRows []targetOnlyChild

	for _, ch := range children {
		has, err := targetTableHasRows(ctx, exec, ch.child)
		if err != nil {
			return err
		}

		if has {
			withRows = append(withRows, ch)
		}
	}

	if len(withRows) > 0 {
		return targetOnlyChildrenError(withRows)
	}

	set = planTruncate(members, children)

	if _, err := exec.Exec(ctx, buildTruncateSQL(set.targets, truncateOptRestart)); err != nil {
		return fmt.Errorf("truncate target tables before force_resync: %w", err)
	}

	return nil
}

func targetOnlyChildrenError(children []targetOnlyChild) error {
	parts := make([]string, len(children))
	for i, ch := range children {
		parts[i] = fmt.Sprintf("%s.%s under %s", ch.child[0], ch.child[1], ch.parent)
	}

	return fmt.Errorf(
		"%w: target tables that the source does not have are partitions or inheritance children of copied tables "+
			"and have rows (%s); the copy would leave those rows in the copied tables. Detach them (ALTER TABLE ... "+
			"DETACH PARTITION or NO INHERIT), drop them, or empty them, then start again",
		ErrTruncateBlocked, strings.Join(parts, "; "),
	)
}

func truncateBlockedError(refs []foreignKeyRef) error {
	parts := make([]string, len(refs))
	for i, r := range refs {
		parts[i] = r.referencing + " references " + r.referenced
	}

	return fmt.Errorf(
		"%w: target tables outside the copy reference them by foreign key (%s); drop or detach those foreign keys, "+
			"or empty those tables yourself, then start again",
		ErrTruncateBlocked, strings.Join(parts, "; "),
	)
}

// streamTruncateBlockedError reports a source TRUNCATE the target cannot apply: target tables the
// stream does not truncate reference the truncated ones by foreign key.
func streamTruncateBlockedError(refs []foreignKeyRef) error {
	parts := make([]string, len(refs))
	for i, r := range refs {
		parts[i] = r.referencing + " references " + r.referenced
	}

	return fmt.Errorf(
		"%w: the source truncated tables that target tables outside the truncate reference by foreign key (%s); "+
			"add the referencing tables to the publication so they are truncated with them, or drop or detach those "+
			"foreign keys on the target, then start again with POST /cdc/start",
		ErrStreamTruncateBlocked, strings.Join(parts, "; "),
	)
}
