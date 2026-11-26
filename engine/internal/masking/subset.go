/*
2026 © Postgres.ai
*/

package masking

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// MaxSubsetVisitSteps caps FK graph traversal steps across a single subset plan build.
	MaxSubsetVisitSteps = 10000
	// MaxSubsetSQLBytes caps total generated SQL size (2 MiB) across a single subset plan build.
	MaxSubsetSQLBytes = 2 << 20

	roleFull           = "full"
	roleRoot           = "root"
	roleChild          = "child"
	roleParentAncestor = "parent_ancestor"

	prioRoot              = 0
	prioParentOfRoot      = 1
	prioChild             = 2
	prioParentAncestor    = 3
	bucketPrecisionFactor = 100
	totalHashBuckets      = 10000

	sqlExistsFmt = "exists (select 1 from %s as %s where %s)"
	sqlAndSep    = " and "
)

// TableExtractQuery describes a single referentially-intact SQL extract step.
type TableExtractQuery struct {
	Order        int      `json:"order"`
	Table        string   `json:"table"`
	Role         string   `json:"role"` // "root" | "child" | "parent_ancestor" | "full"
	SQL          string   `json:"sql"`
	Dependencies []string `json:"dependencies,omitempty"`
}

// SubsetPlan is the compiled referentially-intact subsetting execution plan (C4).
type SubsetPlan struct {
	Mode           string              `json:"mode"`
	RootTables     []string            `json:"root_tables,omitempty"`
	IncludedTables []string            `json:"included_tables"`
	LoadOrder      []string            `json:"load_order"`
	ExcludedTables []string            `json:"excluded_tables,omitempty"`
	ClosureReasons map[string][]string `json:"closure_reasons"`
	ExtractQueries []TableExtractQuery `json:"extract_queries"`
	HasCycle       bool                `json:"has_cycle"`
	CycleTables    []string            `json:"cycle_tables,omitempty"`
}

// BuildSubsetPlan computes an FK-closed, topologically ordered subsetting plan and
// generates safe PostgreSQL extract queries for time_window, tenant_sample, or none modes.
// ExtractQueries are always ordered topologically (parents before children) so every
// referenced staging table is populated before any downstream query reads it.
func BuildSubsetPlan(
	cfg *models.SubsettingConfig,
	schema *models.DatabaseSchema,
	excludedTables map[string]bool,
) (*SubsetPlan, error) {
	if schema == nil || len(schema.Tables) == 0 {
		return nil, fmt.Errorf("cannot build subset plan: schema has no tables")
	}

	mode := models.SubsettingModeNone
	if cfg != nil && strings.TrimSpace(cfg.Mode) != "" {
		mode = strings.TrimSpace(cfg.Mode)
	}

	if cfg != nil {
		if err := validateSubsettingStructure(cfg); err != nil {
			return nil, err
		}
	}

	tableMap := make(map[string]models.TableSchema, len(schema.Tables))
	for _, tbl := range schema.Tables {
		tableMap[tbl.QualifiedName()] = tbl
	}

	excluded := make(map[string]bool, len(excludedTables))

	for t, v := range excludedTables {
		if v {
			excluded[models.NormalizeTableName("", t)] = true
		}
	}

	parentsOf, childrenOf := buildFKAdjacency(schema, tableMap)

	plan := &SubsetPlan{
		Mode:           mode,
		ClosureReasons: make(map[string][]string),
	}

	included, roleOf, err := computeIncludedTables(
		plan, cfg, schema, tableMap, excluded, parentsOf, childrenOf,
	)
	if err != nil {
		return nil, err
	}

	sort.Strings(plan.RootTables)
	sort.Strings(plan.ExcludedTables)
	plan.IncludedTables = sortedKeys(included)

	// Compute topological order (parents before children) with root-aware tie breaking so
	// both LoadOrder and ExtractQueries populate parent tables before child tables.
	loadOrder, cycleTables := topologicalOrder(
		plan.IncludedTables, parentsOf, childrenOf, included, roleOf,
	)
	plan.LoadOrder = loadOrder

	if len(cycleTables) > 0 {
		plan.HasCycle = true
		plan.CycleTables = cycleTables
	}

	populated := make(map[string]bool, len(loadOrder))
	visitSteps := 0
	totalSQLBytes := 0

	for i, qn := range loadOrder {
		tbl := tableMap[qn]
		role := roleOf[qn]

		builder := &subsetQueryBuilder{
			cfg:        cfg,
			roleOf:     roleOf,
			parentsOf:  parentsOf,
			childrenOf: childrenOf,
			tableMap:   tableMap,
			included:   included,
			populated:  populated,
			visitSteps: &visitSteps,
			sqlBytes:   &totalSQLBytes,
		}

		sqlText, deps, buildErr := builder.buildTableSQL(tbl, role)
		if buildErr != nil {
			return nil, buildErr
		}

		totalSQLBytes += len(sqlText)
		if totalSQLBytes > MaxSubsetSQLBytes {
			return nil, fmt.Errorf("subset plan exceeded maximum SQL size (%d bytes)", MaxSubsetSQLBytes)
		}

		populated[qn] = true

		plan.ExtractQueries = append(plan.ExtractQueries, TableExtractQuery{
			Order:        i + 1,
			Table:        qn,
			Role:         role,
			SQL:          sqlText,
			Dependencies: deps,
		})
	}

	return plan, nil
}

func buildFKAdjacency(
	schema *models.DatabaseSchema,
	tableMap map[string]models.TableSchema,
) (map[string][]models.ForeignKey, map[string][]string) {
	parentsOf := make(map[string][]models.ForeignKey)
	childrenOf := make(map[string][]string)

	for _, tbl := range schema.Tables {
		childQN := tbl.QualifiedName()

		for _, fk := range tbl.ForeignKeys {
			parentQN := fk.ReferencedQualifiedName()
			if _, ok := tableMap[parentQN]; !ok {
				continue
			}

			parentsOf[childQN] = append(parentsOf[childQN], fk)

			if parentQN != childQN {
				childrenOf[parentQN] = appendUnique(childrenOf[parentQN], childQN)
			}
		}
	}

	for parent := range childrenOf {
		sort.Strings(childrenOf[parent])
	}

	return parentsOf, childrenOf
}

func computeIncludedTables(
	plan *SubsetPlan,
	cfg *models.SubsettingConfig,
	schema *models.DatabaseSchema,
	tableMap map[string]models.TableSchema,
	excluded map[string]bool,
	parentsOf map[string][]models.ForeignKey,
	childrenOf map[string][]string,
) (map[string]bool, map[string]string, error) {
	included := make(map[string]bool)
	roleOf := make(map[string]string)

	if plan.Mode == models.SubsettingModeNone {
		for _, tbl := range schema.Tables {
			qn := tbl.QualifiedName()
			if excluded[qn] {
				plan.ExcludedTables = append(plan.ExcludedTables, qn)
				continue
			}

			included[qn] = true
			roleOf[qn] = roleFull
			plan.ClosureReasons[qn] = []string{"full_copy"}
		}

		return included, roleOf, nil
	}

	for _, rt := range cfg.RootTables {
		qn := models.NormalizeTableName("", rt)
		if _, ok := tableMap[qn]; !ok {
			return nil, nil, fmt.Errorf("subsetting root table %q does not exist in schema", qn)
		}

		if excluded[qn] {
			return nil, nil, fmt.Errorf("subsetting root table %q is marked exclude_table", qn)
		}

		included[qn] = true
		roleOf[qn] = roleRoot
		plan.RootTables = appendUnique(plan.RootTables, qn)
		plan.ClosureReasons[qn] = appendUnique(plan.ClosureReasons[qn], roleRoot)
	}

	if cfg.FKClosure {
		if err := expandFKClosure(plan, included, roleOf, excluded, parentsOf, childrenOf); err != nil {
			return nil, nil, err
		}
	}

	for _, tbl := range schema.Tables {
		qn := tbl.QualifiedName()
		if !included[qn] {
			plan.ExcludedTables = append(plan.ExcludedTables, qn)
		}
	}

	return included, roleOf, nil
}

func expandFKClosure(
	plan *SubsetPlan,
	included map[string]bool,
	roleOf map[string]string,
	excluded map[string]bool,
	parentsOf map[string][]models.ForeignKey,
	childrenOf map[string][]string,
) error {
	changed := true
	for changed {
		changed = false

		snapshot := sortedKeys(included)
		for _, t := range snapshot {
			for _, fk := range parentsOf[t] {
				parentQN := fk.ReferencedQualifiedName()
				if excluded[parentQN] {
					return fmt.Errorf(
						"included table %q depends on excluded parent table %q via FK %q",
						t, parentQN, fk.Name,
					)
				}

				if !included[parentQN] {
					included[parentQN] = true
					roleOf[parentQN] = roleParentAncestor
					changed = true
				}

				if parentQN != t {
					plan.ClosureReasons[parentQN] = appendUnique(
						plan.ClosureReasons[parentQN], "parent_fk_of:"+t,
					)
				}
			}

			for _, childQN := range childrenOf[t] {
				if excluded[childQN] {
					continue
				}

				if !included[childQN] {
					included[childQN] = true
					roleOf[childQN] = roleChild
					changed = true
				}

				plan.ClosureReasons[childQN] = appendUnique(
					plan.ClosureReasons[childQN], "child_fk_of:"+t,
				)
			}
		}
	}

	return nil
}

func topologicalOrder(
	tables []string,
	parentsOf map[string][]models.ForeignKey,
	childrenOf map[string][]string,
	included map[string]bool,
	roleOf map[string]string,
) ([]string, []string) {
	inDegree := make(map[string]int, len(tables))
	dependents := make(map[string][]string, len(tables))

	for _, t := range tables {
		inDegree[t] = 0
	}

	for _, child := range tables {
		seenParent := make(map[string]bool)

		for _, fk := range parentsOf[child] {
			parent := fk.ReferencedQualifiedName()
			if parent == child || !included[parent] || seenParent[parent] {
				continue
			}

			seenParent[parent] = true
			inDegree[child]++
			dependents[parent] = append(dependents[parent], child)
		}
	}

	prioOf := func(t string) int {
		switch roleOf[t] {
		case roleRoot:
			return prioRoot
		case roleChild:
			return prioChild
		case roleParentAncestor:
			for _, ch := range childrenOf[t] {
				if roleOf[ch] == roleRoot {
					return prioParentOfRoot
				}
			}

			return prioParentAncestor
		default:
			return prioChild
		}
	}

	sortReady := func(q []string) {
		sort.Slice(q, func(i, j int) bool {
			pi, pj := prioOf(q[i]), prioOf(q[j])
			if pi != pj {
				return pi < pj
			}

			return q[i] < q[j]
		})
	}

	var queue []string

	for _, t := range tables {
		if inDegree[t] == 0 {
			queue = append(queue, t)
		}
	}

	sortReady(queue)

	var order []string

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		order = append(order, curr)

		nextChildren := append([]string(nil), dependents[curr]...)
		sort.Strings(nextChildren)

		for _, ch := range nextChildren {
			inDegree[ch]--
			if inDegree[ch] == 0 {
				queue = append(queue, ch)
				sortReady(queue)
			}
		}
	}

	if len(order) == len(tables) {
		return order, nil
	}

	// Handle cyclic FKs deterministically so callers still receive a usable plan with cycle warning.
	inOrder := make(map[string]bool, len(order))
	for _, t := range order {
		inOrder[t] = true
	}

	var cycleTables []string

	for _, t := range tables {
		if !inOrder[t] {
			cycleTables = append(cycleTables, t)
			order = append(order, t)
		}
	}

	sort.Strings(cycleTables)

	return order, cycleTables
}

type subsetQueryBuilder struct {
	cfg        *models.SubsettingConfig
	roleOf     map[string]string
	parentsOf  map[string][]models.ForeignKey
	childrenOf map[string][]string
	tableMap   map[string]models.TableSchema
	included   map[string]bool
	populated  map[string]bool
	visitSteps *int
	sqlBytes   *int
	deps       []string
	aliasSeq   int
}

func (b *subsetQueryBuilder) consumeVisitStep() error {
	if b.visitSteps == nil {
		return nil
	}

	*b.visitSteps++
	if *b.visitSteps > MaxSubsetVisitSteps {
		return fmt.Errorf("subset plan exceeded maximum FK traversal steps (%d)", MaxSubsetVisitSteps)
	}

	return nil
}

func (b *subsetQueryBuilder) checkSQLBudget(pendingBytes int) error {
	base := 0
	if b.sqlBytes != nil {
		base = *b.sqlBytes
	}

	if base+pendingBytes > MaxSubsetSQLBytes {
		return fmt.Errorf("subset plan exceeded maximum SQL size (%d bytes)", MaxSubsetSQLBytes)
	}

	return nil
}

func (b *subsetQueryBuilder) nextAlias(prefix string) string {
	b.aliasSeq++

	return fmt.Sprintf("%s%d", prefix, b.aliasSeq)
}

func (b *subsetQueryBuilder) buildTableSQL(tbl models.TableSchema, role string) (string, []string, error) {
	qn := tbl.QualifiedName()
	quotedTbl := quoteQualifiedTable(qn)

	if role == roleFull || b.cfg == nil || b.cfg.Mode == models.SubsettingModeNone {
		return fmt.Sprintf("select * from %s;", quotedTbl), nil, nil
	}

	switch role {
	case roleRoot:
		return b.buildRootSQL(tbl, qn, quotedTbl)
	case roleChild:
		return b.buildChildSQL(qn, quotedTbl)
	default:
		return b.buildParentAncestorSQL(qn, quotedTbl)
	}
}

func (b *subsetQueryBuilder) buildRootSQL(
	tbl models.TableSchema,
	qn, quotedTbl string,
) (string, []string, error) {
	rootPred, err := buildRootPredicate(b.cfg, tbl, "")
	if err != nil {
		return "", nil, err
	}

	// If another root table is a parent of this root table and already populated,
	// intersect with the parent staging table to keep multi-root plans referentially intact.
	var parentPreds []string

	for _, fk := range b.parentsOf[qn] {
		parentQN := fk.ReferencedQualifiedName()
		if parentQN == qn || !b.populated[parentQN] || b.roleOf[parentQN] != roleRoot {
			continue
		}

		b.deps = appendUnique(b.deps, parentQN)
		pAlias := b.nextAlias("p")
		joinConds := buildFKJoinConds(pAlias, fk.ReferencedColumns, "r", fk.Columns)
		stageTbl := stagingTableIdent(parentQN)
		parentPreds = append(parentPreds,
			fmt.Sprintf(sqlExistsFmt, stageTbl, pAlias, strings.Join(joinConds, sqlAndSep)),
		)
	}

	if len(parentPreds) == 0 {
		return fmt.Sprintf("select * from %s where %s;", quotedTbl, rootPred), nil, nil
	}

	aliasedRootPred, err := buildRootPredicate(b.cfg, tbl, "r")
	if err != nil {
		return "", nil, err
	}

	sort.Strings(b.deps)

	allPreds := append([]string{aliasedRootPred}, parentPreds...)

	return fmt.Sprintf("select r.* from %s as r where %s;",
		quotedTbl, strings.Join(allPreds, sqlAndSep)), b.deps, nil
}

func (b *subsetQueryBuilder) buildChildSQL(qn, quotedTbl string) (string, []string, error) {
	var predicates []string

	pendingBytes := 0

	visited := map[string]bool{qn: true}

	for _, fk := range b.parentsOf[qn] {
		parentQN := fk.ReferencedQualifiedName()
		if !b.included[parentQN] || parentQN == qn {
			continue
		}

		if b.populated[parentQN] {
			b.deps = appendUnique(b.deps, parentQN)
			pAlias := b.nextAlias("p")
			joinConds := buildFKJoinConds(pAlias, fk.ReferencedColumns, "c", fk.Columns)
			stageTbl := stagingTableIdent(parentQN)
			pred := fmt.Sprintf(sqlExistsFmt, stageTbl, pAlias, strings.Join(joinConds, sqlAndSep))
			pendingBytes += len(pred) + len(sqlAndSep)

			if err := b.checkSQLBudget(pendingBytes); err != nil {
				return "", nil, err
			}

			predicates = append(predicates, pred)

			continue
		}

		// Cyclic FK fallback: parent is not populated yet; constrain via source table if anchored.
		// Share visited across the table traversal (no exponential per-branch cloning).
		if b.roleOf[parentQN] != roleRoot {
			if visited[parentQN] {
				continue
			}

			visited[parentQN] = true
		}

		pAlias := b.nextAlias("p")

		parentPred, anchored, err := b.buildInclusionPredicate(parentQN, pAlias, visited)
		if err != nil {
			return "", nil, err
		}

		if !anchored {
			continue
		}

		joinConds := buildFKJoinConds(pAlias, fk.ReferencedColumns, "c", fk.Columns)
		whereClause := strings.Join(joinConds, sqlAndSep)

		if parentPred != "" {
			whereClause += sqlAndSep + parentPred
		}

		pred := fmt.Sprintf(sqlExistsFmt, quoteQualifiedTable(parentQN), pAlias, whereClause)
		pendingBytes += len(pred) + len(sqlAndSep)

		if err := b.checkSQLBudget(pendingBytes); err != nil {
			return "", nil, err
		}

		predicates = append(predicates, pred)
	}

	if len(predicates) == 0 {
		return fmt.Sprintf("select * from %s;", quotedTbl), b.deps, nil
	}

	sort.Strings(b.deps)

	return fmt.Sprintf("select c.* from %s as c where %s;",
		quotedTbl, strings.Join(predicates, sqlAndSep)), b.deps, nil
}

func (b *subsetQueryBuilder) buildParentAncestorSQL(qn, quotedTbl string) (string, []string, error) {
	visited := map[string]bool{qn: true}

	pred, anchored, err := b.buildInclusionPredicate(qn, "p", visited)
	if err != nil {
		return "", nil, err
	}

	if !anchored || pred == "" {
		return fmt.Sprintf("select * from %s;", quotedTbl), b.deps, nil
	}

	sort.Strings(b.deps)

	return fmt.Sprintf("select p.* from %s as p where %s;", quotedTbl, pred), b.deps, nil
}

// buildInclusionPredicate returns a SQL predicate restricting rows of table qn (aliased as alias)
// to the referentially-intact subset, referencing ONLY already-populated staging tables or
// anchored source tables so execution never reads an empty/unpopulated staging table.
func (b *subsetQueryBuilder) buildInclusionPredicate(
	qn, alias string,
	visited map[string]bool,
) (string, bool, error) {
	if err := b.consumeVisitStep(); err != nil {
		return "", false, err
	}

	switch b.roleOf[qn] {
	case roleRoot:
		pred, err := buildRootPredicate(b.cfg, b.tableMap[qn], alias)
		if err != nil {
			return "", false, err
		}

		return pred, true, nil

	case roleChild:
		return b.buildChildInclusionPredicate(qn, alias, visited)

	case roleParentAncestor:
		return b.buildParentInclusionPredicate(qn, alias, visited)

	default:
		return "", false, nil
	}
}

func (b *subsetQueryBuilder) buildChildInclusionPredicate(
	qn, alias string,
	visited map[string]bool,
) (string, bool, error) {
	var preds []string

	pendingBytes := 0

	for _, fk := range b.parentsOf[qn] {
		parentQN := fk.ReferencedQualifiedName()
		if !b.included[parentQN] || parentQN == qn {
			continue
		}

		pAlias := b.nextAlias("p")
		joinConds := buildFKJoinConds(pAlias, fk.ReferencedColumns, alias, fk.Columns)

		if b.populated[parentQN] {
			b.deps = appendUnique(b.deps, parentQN)
			stageTbl := stagingTableIdent(parentQN)
			pred := fmt.Sprintf(sqlExistsFmt, stageTbl, pAlias, strings.Join(joinConds, sqlAndSep))
			pendingBytes += len(pred) + len(sqlAndSep)

			if err := b.checkSQLBudget(pendingBytes); err != nil {
				return "", false, err
			}

			preds = append(preds, pred)

			continue
		}

		if b.roleOf[parentQN] != roleRoot {
			if visited[parentQN] {
				continue
			}

			visited[parentQN] = true
		}

		subPred, anchored, err := b.buildInclusionPredicate(parentQN, pAlias, visited)
		if err != nil {
			return "", false, err
		}

		if !anchored {
			continue
		}

		whereClause := strings.Join(joinConds, sqlAndSep)
		if subPred != "" {
			whereClause += sqlAndSep + subPred
		}

		pred := fmt.Sprintf(sqlExistsFmt, quoteQualifiedTable(parentQN), pAlias, whereClause)
		pendingBytes += len(pred) + len(sqlAndSep)

		if err := b.checkSQLBudget(pendingBytes); err != nil {
			return "", false, err
		}

		preds = append(preds, pred)
	}

	if len(preds) == 0 {
		return "", false, nil
	}

	return strings.Join(preds, sqlAndSep), true, nil
}

func (b *subsetQueryBuilder) buildParentInclusionPredicate(
	qn, alias string,
	visited map[string]bool,
) (string, bool, error) {
	var preds []string

	pendingBytes := 0

	for _, childQN := range b.childrenOf[qn] {
		if !b.included[childQN] {
			continue
		}

		childTbl := b.tableMap[childQN]
		for _, fk := range childTbl.ForeignKeys {
			if fk.ReferencedQualifiedName() != qn {
				continue
			}

			cAlias := b.nextAlias("c")
			joinConds := buildFKJoinConds(alias, fk.ReferencedColumns, cAlias, fk.Columns)

			if b.populated[childQN] {
				b.deps = appendUnique(b.deps, childQN)
				stageTbl := stagingTableIdent(childQN)
				pred := fmt.Sprintf(sqlExistsFmt, stageTbl, cAlias, strings.Join(joinConds, sqlAndSep))
				pendingBytes += len(pred) + len(" or ")

				if err := b.checkSQLBudget(pendingBytes); err != nil {
					return "", false, err
				}

				preds = append(preds, pred)

				continue
			}

			if b.roleOf[childQN] != roleRoot {
				if visited[childQN] {
					continue
				}

				visited[childQN] = true
			}

			subPred, anchored, err := b.buildInclusionPredicate(childQN, cAlias, visited)
			if err != nil {
				return "", false, err
			}

			if !anchored {
				continue
			}

			whereClause := strings.Join(joinConds, sqlAndSep)
			if subPred != "" {
				whereClause += sqlAndSep + subPred
			}

			pred := fmt.Sprintf(sqlExistsFmt, quoteQualifiedTable(childQN), cAlias, whereClause)
			pendingBytes += len(pred) + len(" or ")

			if err := b.checkSQLBudget(pendingBytes); err != nil {
				return "", false, err
			}

			preds = append(preds, pred)
		}
	}

	if len(preds) == 0 {
		return "", false, nil
	}

	if len(preds) == 1 {
		return preds[0], true, nil
	}

	return "(" + strings.Join(preds, " or ") + ")", true, nil
}

func buildRootPredicate(cfg *models.SubsettingConfig, tbl models.TableSchema, alias string) (string, error) {
	colRef := func(col string) string {
		if alias == "" {
			return quoteIdent(col)
		}

		return alias + "." + quoteIdent(col)
	}

	switch cfg.Mode {
	case models.SubsettingModeTimeWindow:
		timeCol, err := resolveTimeColumn(cfg, tbl)
		if err != nil {
			return "", err
		}

		return fmt.Sprintf("%s >= now() - interval '%d days'", colRef(timeCol), cfg.Days), nil

	case models.SubsettingModeTenantSample:
		tenantCol, err := resolveTenantColumn(cfg, tbl)
		if err != nil {
			return "", err
		}

		if len(cfg.TenantIDs) > 0 {
			quotedIDs := make([]string, len(cfg.TenantIDs))
			for i, id := range cfg.TenantIDs {
				quotedIDs[i] = quoteLiteral(id)
			}

			return fmt.Sprintf("%s::text in (%s)", colRef(tenantCol), strings.Join(quotedIDs, ", ")), nil
		}

		buckets := int(math.Round(cfg.SamplePercent * bucketPrecisionFactor))
		if buckets < 1 {
			buckets = 1
		}

		if buckets > totalHashBuckets {
			buckets = totalHashBuckets
		}

		return fmt.Sprintf("abs(hashtext(%s::text)) %% %d < %d",
			colRef(tenantCol), totalHashBuckets, buckets), nil

	default:
		return "", fmt.Errorf("unsupported subsetting root mode %q", cfg.Mode)
	}
}

func resolveTimeColumn(cfg *models.SubsettingConfig, tbl models.TableSchema) (string, error) {
	if cfg.TimeColumn != "" {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, cfg.TimeColumn) {
				return c.Name, nil
			}
		}

		return "", fmt.Errorf("time_column %q not found on root table %q",
			cfg.TimeColumn, tbl.QualifiedName())
	}

	preferred := []string{"created_at", "updated_at", "inserted_at", "timestamp", "event_time"}
	for _, want := range preferred {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, want) {
				return c.Name, nil
			}
		}
	}

	for _, c := range tbl.Columns {
		if normalizeTypeFamily(c.DataType) == typeFamilyTemporal {
			return c.Name, nil
		}
	}

	return "", fmt.Errorf(
		"no timestamp/date column found on root table %q; specify subsetting.time_column",
		tbl.QualifiedName(),
	)
}

func resolveTenantColumn(cfg *models.SubsettingConfig, tbl models.TableSchema) (string, error) {
	if cfg.TenantColumn != "" {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, cfg.TenantColumn) {
				return c.Name, nil
			}
		}

		return "", fmt.Errorf("tenant_column %q not found on root table %q",
			cfg.TenantColumn, tbl.QualifiedName())
	}

	preferred := []string{
		"tenant_id", "organization_id", "org_id", "account_id", "workspace_id", "customer_id",
	}

	for _, want := range preferred {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, want) {
				return c.Name, nil
			}
		}
	}

	if len(tbl.PrimaryKey) > 0 {
		return tbl.PrimaryKey[0], nil
	}

	if len(tbl.Columns) > 0 {
		return tbl.Columns[0].Name, nil
	}

	return "", fmt.Errorf("root table %q has no columns for tenant sampling", tbl.QualifiedName())
}

func buildFKJoinConds(parentAlias string, parentCols []string, childAlias string, childCols []string) []string {
	conds := make([]string, 0, len(parentCols))
	for i := 0; i < len(parentCols) && i < len(childCols); i++ {
		conds = append(conds, fmt.Sprintf("%s.%s = %s.%s",
			parentAlias, quoteIdent(parentCols[i]), childAlias, quoteIdent(childCols[i])))
	}

	return conds
}

func stagingTableIdent(qualifiedName string) string {
	s, t := models.SplitTableName(qualifiedName)

	return quoteIdent("_dblab_subset") + "." + quoteIdent(s+"__"+t)
}

func quoteQualifiedTable(qualifiedName string) string {
	s, t := models.SplitTableName(qualifiedName)

	return quoteIdent(s) + "." + quoteIdent(t)
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteLiteral(val string) string {
	return `'` + strings.ReplaceAll(val, `'`, `''`) + `'`
}

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}

	return append(slice, item)
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))

	for k, v := range m {
		if v {
			keys = append(keys, k)
		}
	}

	sort.Strings(keys)

	return keys
}
