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
func BuildSubsetPlan(cfg *models.SubsettingConfig, schema *models.DatabaseSchema, excludedTables map[string]bool) (*SubsetPlan, error) {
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

	// Build parent <-> child adjacency lists across non-excluded tables.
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

	plan := &SubsetPlan{
		Mode:           mode,
		ClosureReasons: make(map[string][]string),
	}

	included := make(map[string]bool)
	roleOf := make(map[string]string)

	if mode == models.SubsettingModeNone {
		for _, tbl := range schema.Tables {
			qn := tbl.QualifiedName()
			if excluded[qn] {
				plan.ExcludedTables = append(plan.ExcludedTables, qn)
				continue
			}
			included[qn] = true
			roleOf[qn] = "full"
			plan.ClosureReasons[qn] = []string{"full_copy"}
		}
	} else {
		rootSet := make(map[string]bool, len(cfg.RootTables))
		for _, rt := range cfg.RootTables {
			qn := models.NormalizeTableName("", rt)
			if _, ok := tableMap[qn]; !ok {
				return nil, fmt.Errorf("subsetting root table %q does not exist in schema", qn)
			}
			if excluded[qn] {
				return nil, fmt.Errorf("subsetting root table %q is marked exclude_table", qn)
			}

			rootSet[qn] = true
			included[qn] = true
			roleOf[qn] = "root"
			plan.RootTables = appendUnique(plan.RootTables, qn)
			plan.ClosureReasons[qn] = appendUnique(plan.ClosureReasons[qn], "root")
		}

		// Fixed-point FK closure:
		// 1) Child rows owned by selected root/included tables.
		// 2) Parent ancestor rows required so every child FK remains referentially intact.
		if cfg.FKClosure {
			changed := true
			for changed {
				changed = false

				snapshot := sortedKeys(included)
				for _, t := range snapshot {
					// Add parent ancestors referenced by t's FKs.
					for _, fk := range parentsOf[t] {
						parentQN := fk.ReferencedQualifiedName()
						if excluded[parentQN] {
							return nil, fmt.Errorf("included table %q depends on excluded parent table %q via FK %q", t, parentQN, fk.Name)
						}

						if !included[parentQN] {
							included[parentQN] = true
							roleOf[parentQN] = "parent_ancestor"
							changed = true
						}
						if parentQN != t {
							plan.ClosureReasons[parentQN] = appendUnique(plan.ClosureReasons[parentQN], "parent_fk_of:"+t)
						}
					}

					// Add child tables that reference t via FK (unless already excluded).
					for _, childQN := range childrenOf[t] {
						if excluded[childQN] {
							continue
						}
						if !included[childQN] {
							included[childQN] = true
							roleOf[childQN] = "child"
							changed = true
						}
						plan.ClosureReasons[childQN] = appendUnique(plan.ClosureReasons[childQN], "child_fk_of:"+t)
					}
				}
			}
		}

		for _, tbl := range schema.Tables {
			qn := tbl.QualifiedName()
			if !included[qn] {
				plan.ExcludedTables = append(plan.ExcludedTables, qn)
			}
		}
	}

	sort.Strings(plan.RootTables)
	sort.Strings(plan.ExcludedTables)
	plan.IncludedTables = sortedKeys(included)

	// Compute topological load order (parents before children).
	loadOrder, cycleTables := topologicalOrder(plan.IncludedTables, parentsOf, included)
	plan.LoadOrder = loadOrder
	if len(cycleTables) > 0 {
		plan.HasCycle = true
		plan.CycleTables = cycleTables
	}

	// Build extraction order and SQL queries:
	// - In "none" mode, extract in load order.
	// - In subsetting modes, extract roots first, then children (BFS from roots), then parent_ancestors
	//   that were pulled in by children (so ancestor queries can filter by staged child FK values).
	extractOrder := computeExtractionOrder(plan, roleOf, parentsOf, childrenOf, included)
	for i, qn := range extractOrder {
		tbl := tableMap[qn]
		role := roleOf[qn]
		sqlText, deps, err := buildTableExtractSQL(cfg, tbl, role, parentsOf, childrenOf, tableMap, included)
		if err != nil {
			return nil, err
		}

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

func topologicalOrder(tables []string, parentsOf map[string][]models.ForeignKey, included map[string]bool) ([]string, []string) {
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

	var queue []string
	for _, t := range tables {
		if inDegree[t] == 0 {
			queue = append(queue, t)
		}
	}
	sort.Strings(queue)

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
				sort.Strings(queue)
			}
		}
	}

	if len(order) == len(tables) {
		return order, nil
	}

	// Handle cyclic FKs deterministically so caller still gets a usable plan with cycle warning.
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

func computeExtractionOrder(
	plan *SubsetPlan,
	roleOf map[string]string,
	parentsOf map[string][]models.ForeignKey,
	childrenOf map[string][]string,
	included map[string]bool,
) []string {
	if plan.Mode == models.SubsettingModeNone {
		return append([]string(nil), plan.LoadOrder...)
	}

	var order []string
	seen := make(map[string]bool, len(plan.IncludedTables))

	// 1. Roots first (sorted for determinism)
	queue := append([]string(nil), plan.RootTables...)
	sort.Strings(queue)
	for _, r := range queue {
		if !seen[r] {
			seen[r] = true
			order = append(order, r)
		}
	}

	// 2. Children reachable from roots via BFS
	for i := 0; i < len(queue); i++ {
		curr := queue[i]
		kids := append([]string(nil), childrenOf[curr]...)
		sort.Strings(kids)
		for _, k := range kids {
			if included[k] && !seen[k] && roleOf[k] == "child" {
				seen[k] = true
				order = append(order, k)
				queue = append(queue, k)
			}
		}
	}

	// 3. Parent ancestors required by roots or children (walk upward so transitive ancestors follow)
	changed := true
	for changed {
		changed = false
		snapshot := append([]string(nil), order...)
		for _, t := range snapshot {
			for _, fk := range parentsOf[t] {
				p := fk.ReferencedQualifiedName()
				if included[p] && !seen[p] {
					seen[p] = true
					order = append(order, p)
					changed = true
				}
			}
		}
	}

	// 4. Any remaining included tables (fallback)
	for _, t := range plan.LoadOrder {
		if !seen[t] {
			seen[t] = true
			order = append(order, t)
		}
	}

	return order
}

func buildTableExtractSQL(
	cfg *models.SubsettingConfig,
	tbl models.TableSchema,
	role string,
	parentsOf map[string][]models.ForeignKey,
	childrenOf map[string][]string,
	tableMap map[string]models.TableSchema,
	included map[string]bool,
) (string, []string, error) {
	qn := tbl.QualifiedName()
	quotedTbl := quoteQualifiedTable(qn)

	if role == "full" || cfg == nil || cfg.Mode == models.SubsettingModeNone {
		return fmt.Sprintf("select * from %s;", quotedTbl), nil, nil
	}

	if role == "root" {
		switch cfg.Mode {
		case models.SubsettingModeTimeWindow:
			timeCol, err := resolveTimeColumn(cfg, tbl)
			if err != nil {
				return "", nil, err
			}
			return fmt.Sprintf("select * from %s where %s >= now() - interval '%d days';",
				quotedTbl, quoteIdent(timeCol), cfg.Days), nil, nil

		case models.SubsettingModeTenantSample:
			tenantCol, err := resolveTenantColumn(cfg, tbl)
			if err != nil {
				return "", nil, err
			}

			if len(cfg.TenantIDs) > 0 {
				quotedIDs := make([]string, len(cfg.TenantIDs))
				for i, id := range cfg.TenantIDs {
					quotedIDs[i] = quoteLiteral(id)
				}
				return fmt.Sprintf("select * from %s where %s::text in (%s);",
					quotedTbl, quoteIdent(tenantCol), strings.Join(quotedIDs, ", ")), nil, nil
			}

			// Deterministic hash-bucket sampling across 10,000 buckets (0.01% precision).
			buckets := int(math.Round(cfg.SamplePercent * 100))
			if buckets < 1 {
				buckets = 1
			}
			if buckets > 10000 {
				buckets = 10000
			}

			return fmt.Sprintf("select * from %s where abs(hashtext(%s::text)) %% 10000 < %d;",
				quotedTbl, quoteIdent(tenantCol), buckets), nil, nil
		}
	}

	if role == "child" {
		var predicates []string
		var deps []string

		for _, fk := range parentsOf[qn] {
			parentQN := fk.ReferencedQualifiedName()
			if !included[parentQN] || parentQN == qn {
				continue
			}

			deps = appendUnique(deps, parentQN)
			joinConds := buildFKJoinConds("p", fk.ReferencedColumns, "c", fk.Columns)
			stageTbl := stagingTableIdent(parentQN)
			predicates = append(predicates,
				fmt.Sprintf("exists (select 1 from %s as p where %s)", stageTbl, strings.Join(joinConds, " and ")))
		}

		if len(predicates) == 0 {
			return fmt.Sprintf("select * from %s;", quotedTbl), deps, nil
		}

		sort.Strings(deps)
		return fmt.Sprintf("select c.* from %s as c where %s;",
			quotedTbl, strings.Join(predicates, " and ")), deps, nil
	}

	// role == "parent_ancestor": keep every parent row referenced by at least one included child.
	var predicates []string
	var deps []string

	kids := append([]string(nil), childrenOf[qn]...)
	sort.Strings(kids)

	for _, childQN := range kids {
		if !included[childQN] {
			continue
		}
		childTbl := tableMap[childQN]
		for _, fk := range childTbl.ForeignKeys {
			if fk.ReferencedQualifiedName() != qn {
				continue
			}
			deps = appendUnique(deps, childQN)
			joinConds := buildFKJoinConds("p", fk.ReferencedColumns, "c", fk.Columns)
			stageTbl := stagingTableIdent(childQN)
			predicates = append(predicates,
				fmt.Sprintf("exists (select 1 from %s as c where %s)", stageTbl, strings.Join(joinConds, " and ")))
		}
	}

	if len(predicates) == 0 {
		return fmt.Sprintf("select * from %s;", quotedTbl), deps, nil
	}

	sort.Strings(deps)
	return fmt.Sprintf("select p.* from %s as p where %s;",
		quotedTbl, strings.Join(predicates, " or ")), deps, nil
}

func resolveTimeColumn(cfg *models.SubsettingConfig, tbl models.TableSchema) (string, error) {
	if cfg.TimeColumn != "" {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, cfg.TimeColumn) {
				return c.Name, nil
			}
		}
		return "", fmt.Errorf("time_column %q not found on root table %q", cfg.TimeColumn, tbl.QualifiedName())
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
		if normalizeTypeFamily(c.DataType) == "temporal" {
			return c.Name, nil
		}
	}

	return "", fmt.Errorf("no timestamp/date column found on root table %q; specify subsetting.time_column", tbl.QualifiedName())
}

func resolveTenantColumn(cfg *models.SubsettingConfig, tbl models.TableSchema) (string, error) {
	if cfg.TenantColumn != "" {
		for _, c := range tbl.Columns {
			if strings.EqualFold(c.Name, cfg.TenantColumn) {
				return c.Name, nil
			}
		}
		return "", fmt.Errorf("tenant_column %q not found on root table %q", cfg.TenantColumn, tbl.QualifiedName())
	}

	preferred := []string{"tenant_id", "organization_id", "org_id", "account_id", "workspace_id", "customer_id"}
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
