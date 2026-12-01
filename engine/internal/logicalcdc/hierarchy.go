/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/internal/masking"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// ErrRuleNotEnforceable is returned when a masking rule or exclusion of a source partition or
// inheritance child cannot be applied the same way to its rows; retrying cannot fix it.
var ErrRuleNotEnforceable = errors.New("the masking policy cannot be applied to the source table hierarchy")

// inheritanceQuery lists the direct parents of every partition and inheritance child, or with $1
// of inheritance children only. relispartition is read through to_jsonb: it exists from PostgreSQL 10.
const inheritanceQuery = `
select cn.nspname, c.relname, pn.nspname, p.relname
from pg_catalog.pg_inherits i
join pg_catalog.pg_class c on c.oid = i.inhrelid
join pg_catalog.pg_namespace cn on cn.oid = c.relnamespace
join pg_catalog.pg_class p on p.oid = i.inhparent
join pg_catalog.pg_namespace pn on pn.oid = p.relnamespace
where c.relkind in ('r', 'p')
  and not ($1::boolean and coalesce((pg_catalog.to_jsonb(c) ->> 'relispartition')::boolean, false))
  and cn.nspname not in ('pg_catalog', 'information_schema', '_dblab_cdc')
  and cn.nspname not like 'pg_toast%'
  and cn.nspname not like 'pg_temp_%'
order by i.inhrelid, i.inhseqno
`

// relationInheritanceQuery lists the direct parents of the relation $1 and of every table above it.
const relationInheritanceQuery = `
with recursive chain as (
    select $1::pg_catalog.oid as relid
    union
    select i.inhparent
    from chain
    join pg_catalog.pg_inherits i on i.inhrelid = chain.relid
)
select cn.nspname, c.relname, pn.nspname, p.relname
from chain
join pg_catalog.pg_inherits i on i.inhrelid = chain.relid
join pg_catalog.pg_class c on c.oid = i.inhrelid
join pg_catalog.pg_namespace cn on cn.oid = c.relnamespace
join pg_catalog.pg_class p on p.oid = i.inhparent
join pg_catalog.pg_namespace pn on pn.oid = p.relnamespace
order by i.inhrelid, i.inhseqno
`

// publishesViaRootQuery reads pubviaroot through to_jsonb: the column exists from PostgreSQL 13.
const publishesViaRootQuery = `
select coalesce((pg_catalog.to_jsonb(p) ->> 'pubviaroot')::boolean, false)
from pg_catalog.pg_publication p
where p.pubname = $1
`

// loadInheritance returns, by table, the direct parents query lists for arg.
func loadInheritance(ctx context.Context, conn *pgx.Conn, query string, arg any) (map[string][]string, error) {
	rows, err := conn.Query(ctx, query, arg)
	if err != nil {
		return nil, fmt.Errorf("query table inheritance: %w", err)
	}

	out := make(map[string][]string)

	var schema, table, parentSchema, parentTable string

	if _, err := pgx.ForEachRow(rows, []any{&schema, &table, &parentSchema, &parentTable}, func() error {
		qn := models.NormalizeTableName(schema, table)
		out[qn] = append(out[qn], models.NormalizeTableName(parentSchema, parentTable))

		return nil
	}); err != nil {
		return nil, fmt.Errorf("read table inheritance: %w", err)
	}

	return out, nil
}

// checkTableHierarchy refuses a masking policy the copy and the stream would apply differently, or
// ambiguously, to one of tables. With viaRoot the stream names a row of a partition by its top
// partitioned table, so no partition may have rules or an exclusion of its own, unless the whole
// tree is excluded. An inheritance child that takes different rules for a column from two tables
// above it, neither above the other, needs a rule of its own.
func checkTableHierarchy(engine *masking.Engine, tables []models.TableSchema, viaRoot bool) error {
	var below, ambiguous []string

	for _, tbl := range tables {
		qn := tbl.QualifiedName()
		ambiguous = append(ambiguous, ambiguousColumns(engine, tbl)...)

		if viaRoot && tbl.IsPartition && engine.HasOwnRules(qn) && !engine.IsTableExcluded(engine.ResolveRootTable(qn)) {
			below = append(below, fmt.Sprintf("%s (partition of %s)", qn, engine.ResolveRootTable(qn)))
		}
	}

	if len(below) > 0 {
		return partitionRulesError(namedTables(below))
	}

	if len(ambiguous) > 0 {
		return fmt.Errorf("%w: columns take different rules from several parent tables: %s; add a rule for each "+
			"column on the child table, then start again", ErrRuleNotEnforceable, namedTables(ambiguous))
	}

	return nil
}

func partitionRulesError(partitions string) error {
	return fmt.Errorf("%w: the publication publishes rows of a partition under its top partitioned table "+
		"(publish_via_partition_root), so rules and exclude_table of a partition cannot be applied to streamed rows: "+
		"%s; move them to the top partitioned table or exclude it, then start again. Detaching the partition instead "+
		"is enough only if no row was written to it since the last applied position, otherwise resync with force_resync",
		ErrRuleNotEnforceable, partitions)
}

// ambiguousColumns lists the columns of tbl that ConflictingRuleTables finds several rules for.
func ambiguousColumns(engine *masking.Engine, tbl models.TableSchema) []string {
	qn := tbl.QualifiedName()
	if len(engine.Ancestors(qn)) <= 1 || engine.IsTableExcluded(qn) {
		return nil
	}

	var out []string

	for _, col := range tbl.Columns {
		if from := engine.ConflictingRuleTables(qn, col.Name); len(from) > 0 {
			out = append(out, fmt.Sprintf("%s.%s (rules on %s)", qn, col.Name, strings.Join(from, " and ")))
		}
	}

	return out
}

// checkHierarchy runs checkTableHierarchy on the cached source schema with what the publication
// names now.
func (c *Consumer) checkHierarchy(ctx context.Context) error {
	viaRoot, err := c.publishesViaRoot(ctx)
	if err != nil {
		return err
	}

	c.mu.RLock()
	tables := make([]models.TableSchema, 0, len(c.schemaByQN))

	for _, qn := range sortedTableNames(c.schemaByQN) {
		tables = append(tables, c.schemaByQN[qn])
	}

	c.mu.RUnlock()

	return checkTableHierarchy(c.engine, tables, viaRoot)
}

// publishesViaRoot reports whether the publication names partitions by their top partitioned
// table. A publication that does not exist counts as the one ensurePublication would create, and as
// publishing via the root when the consumer may not create it.
func (c *Consumer) publishesViaRoot(ctx context.Context) (bool, error) {
	if c.sourceCtrlConn == nil {
		return true, nil
	}

	c.sourceCtrlMu.Lock()
	defer c.sourceCtrlMu.Unlock()

	return readPublishesViaRoot(ctx, c.sourceCtrlConn, c.cfg, c.sourceVerNum)
}

// readPublishesViaRoot reads publish_via_partition_root of the publication, or tells what the one a
// start would create on a source of version verNum has.
func readPublishesViaRoot(ctx context.Context, conn *pgx.Conn, cfg ConsumerConfig, verNum int) (bool, error) {
	var viaRoot bool

	err := conn.QueryRow(ctx, publishesViaRootQuery, cfg.PublicationName).Scan(&viaRoot)
	if errors.Is(err, pgx.ErrNoRows) {
		return !cfg.CreatePublication || verNum >= pgVersionPartitionRoot, nil
	}

	if err != nil {
		return false, fmt.Errorf("read publish_via_partition_root of publication %q: %w", cfg.PublicationName, err)
	}

	return viaRoot, nil
}

// relationReparented reports whether relation relID, named qn, or a table above it has other
// parents than in the cached schema.
func (c *Consumer) relationReparented(ctx context.Context, qn string, relID uint32) (bool, error) {
	c.sourceCtrlMu.Lock()
	defer c.sourceCtrlMu.Unlock()

	live, err := loadInheritance(ctx, c.sourceCtrlConn, relationInheritanceQuery, relID)
	if err != nil {
		return false, err
	}

	names := append(slices.Collect(maps.Keys(live)), qn)
	names = append(names, c.engine.Ancestors(qn)...)

	return slices.ContainsFunc(names, func(name string) bool {
		tbl, _ := c.getTableSchema(name)

		return !slices.Equal(live[name], tbl.InheritsFrom)
	}), nil
}

// inheritanceChildrenChanged reports whether the live source has other inheritance children, or
// other parents of one, than the cached schema. Partitions are not compared.
func (c *Consumer) inheritanceChildrenChanged(ctx context.Context) (bool, error) {
	c.sourceCtrlMu.Lock()
	defer c.sourceCtrlMu.Unlock()

	live, err := loadInheritance(ctx, c.sourceCtrlConn, inheritanceQuery, true)
	if err != nil {
		return false, err
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	cached := make(map[string][]string)

	for qn, tbl := range c.schemaByQN {
		if !tbl.IsPartition && len(tbl.InheritsFrom) > 0 {
			cached[qn] = tbl.InheritsFrom
		}
	}

	return !maps.EqualFunc(live, cached, slices.Equal), nil
}

// tracksReparenting reports whether parent links have to be read at every transaction: in
// catalog_diff mode with classic inheritance, where re-parenting a table that has children
// invalidates none of them, so no RelationMessage of theirs announces the rules they now take.
func (c *Consumer) tracksReparenting() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.sourceCtrlConn != nil && c.ddlCaptureMode == DDLCaptureModeCatalogDiff && c.hasChildren
}

// syncReparented reads the source schema at the start of a transaction when tracksReparenting and
// the parent links changed.
func (c *Consumer) syncReparented(ctx context.Context, tx pgx.Tx) error {
	if !c.tracksReparenting() {
		return nil
	}

	changed, err := c.inheritanceChildrenChanged(ctx)
	if err != nil || !changed {
		return err
	}

	return c.syncSchemaDeltaToTarget(ctx, tx)
}

// checkAnnouncedPartition stops the stream at a row of a partition when the partition, or a
// partitioned table between it and the top partitioned table, has rules of its own. pgoutput
// announces a partition it publishes under the top partitioned table with a RelationMessage of the
// partition right before its first row change, which names the top table. That message tells where
// the row was written even when the partition has been detached since, which the live catalog no
// longer shows. It names no table in between: those are read from the live catalog
// (ruledBelowRoot). A partition the live source no longer has leaves nothing to read them from, so
// it is returned and its change is skipped (Consumer.skipStaleChange).
func (c *Consumer) checkAnnouncedPartition(msg pglogrepl.Message) (*relationInfo, error) {
	var changed uint32

	switch m := msg.(type) {
	case *pglogrepl.RelationMessage:
		c.announced = m.RelationID

		return nil, nil
	case *pglogrepl.TypeMessage:
		return nil, nil
	case *pglogrepl.InsertMessage:
		changed = m.RelationID
	case *pglogrepl.UpdateMessage:
		changed = m.RelationID
	case *pglogrepl.DeleteMessage:
		changed = m.RelationID
	}

	announced := c.announced
	c.announced = 0

	if changed == 0 || announced == 0 || announced == changed {
		return nil, nil
	}

	part, root := c.relations[announced], c.relations[changed]
	if part == nil || root == nil || c.engine.IsTableExcluded(root.QualifiedName) {
		return nil, nil
	}

	if part.Stale {
		return part, nil
	}

	ruled := c.ruledBelowRoot(part.QualifiedName, root.QualifiedName)
	if ruled == "" {
		return nil, nil
	}

	where := fmt.Sprintf("%s (published as %s)", ruled, root.QualifiedName)
	if ruled != part.QualifiedName {
		where = fmt.Sprintf("%s (above partition %s, published as %s)", ruled, part.QualifiedName, root.QualifiedName)
	}

	return nil, partitionRulesError(where)
}

// ruledBelowRoot returns the first table from part up to root, root left out, that has rules or
// exclude_table of its own. The tables above part are those of the live catalog: when root is not
// among them, part has left the tree of root since its row was written, and every table above it
// counts.
func (c *Consumer) ruledBelowRoot(part, root string) string {
	for _, table := range append([]string{part}, c.engine.Ancestors(part)...) {
		if table == root {
			return ""
		}

		if c.engine.HasOwnRules(table) {
			return table
		}
	}

	return ""
}

// splitInheritanceStateLocked gives every inheritance child of the live source its own entries of a
// state without PerTableInheritance, which keeps one entry for a whole tree under its top table.
// Dynamic rules and holds reach every child that has the column. The merged baseline does not say
// which table of the tree had a column, so a child keeps only those it inherits from a top table:
// its other columns are new and go through new_column_policy.
func (p *Pipeline) splitInheritanceStateLocked(snap PipelineStateSnapshot) PipelineStateSnapshot {
	if p.knownSchema == nil {
		return snap
	}

	columns := make(map[string]map[string]bool, len(p.knownSchema.Tables))

	for _, tbl := range p.knownSchema.Tables {
		cols := make(map[string]bool, len(tbl.Columns))
		for _, col := range tbl.Columns {
			cols[strings.ToLower(strings.TrimSpace(col.Name))] = true
		}

		columns[tbl.QualifiedName()] = cols
	}

	out := snap
	out.BaselineColumns = maps.Clone(snap.BaselineColumns)
	out.DynamicRules = maps.Clone(snap.DynamicRules)
	out.HeldColumns = maps.Clone(snap.HeldColumns)

	if out.BaselineColumns == nil {
		out.BaselineColumns = make(map[string]map[string]bool)
	}

	if out.DynamicRules == nil {
		out.DynamicRules = make(map[string]map[string]models.MaskingRule)
	}

	if out.HeldColumns == nil {
		out.HeldColumns = make(map[string]map[string]bool)
	}

	for _, tbl := range p.knownSchema.Tables {
		qn := tbl.QualifiedName()
		above := p.engine.Ancestors(qn)

		if tbl.IsPartition || len(above) == 0 || p.engine.IsTableExcluded(qn) {
			continue
		}

		// the legacy entry of the tree is the one of the top table introspection chose.
		tree := models.NormalizeTableName("", tbl.ParentTable)
		sources := append([]string{qn, tree}, above...)

		if dynamic := ownEntries(snap.DynamicRules, sources, columns[qn]); len(dynamic) > 0 {
			out.DynamicRules[qn] = dynamic
		}

		held := ownEntries(snap.HeldColumns, sources, columns[qn])
		if len(held) > 0 {
			out.HeldColumns[qn] = held
		}

		known, recorded := p.inheritedBaseline(snap, qn, tree, columns)
		if !recorded {
			continue
		}

		maps.DeleteFunc(known, func(col string, _ bool) bool { return held[col] })
		out.BaselineColumns[qn] = known
	}

	return out
}

// inheritedBaseline returns the columns of child that it inherits from a top table above it and that
// the baseline of that table or of the tree names, besides those of its own entry. It reports
// whether the state has a baseline for any of those entries.
func (p *Pipeline) inheritedBaseline(
	snap PipelineStateSnapshot,
	child, tree string,
	columns map[string]map[string]bool,
) (map[string]bool, bool) {
	own, recorded := snap.BaselineColumns[child]
	known := make(map[string]bool)

	for col := range own {
		known[col] = columns[child][col]
	}

	for _, top := range p.engine.Ancestors(child) {
		if len(p.engine.Ancestors(top)) > 0 {
			continue
		}

		_, hasTop := snap.BaselineColumns[top]
		_, hasTree := snap.BaselineColumns[tree]
		recorded = recorded || hasTop || hasTree

		for col := range columns[top] {
			if columns[child][col] && (snap.BaselineColumns[top][col] || snap.BaselineColumns[tree][col]) {
				known[col] = true
			}
		}
	}

	maps.DeleteFunc(known, func(_ string, ok bool) bool { return !ok })

	return known, recorded
}

// ownEntries collects, from the first source that has it, the entry of every column in columns.
func ownEntries[V any](state map[string]map[string]V, sources []string, columns map[string]bool) map[string]V {
	out := make(map[string]V)

	for _, source := range sources {
		for col, value := range state[source] {
			if _, taken := out[col]; !taken && columns[col] {
				out[col] = value
			}
		}
	}

	return out
}
