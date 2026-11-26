/*
2026 © Postgres.ai
*/

package diff

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	// DefaultExactCountThreshold is the estimated row count up to which a table is counted exactly.
	DefaultExactCountThreshold = 10000
	// DefaultMaxExactCounts caps how many tables per clone get an exact count.
	DefaultMaxExactCounts = 100
)

// TableStats is the size of one table in one clone.
type TableStats struct {
	Schema string
	Table  string
	Rows   int64
	Bytes  int64
	Exact  bool
}

func (t TableStats) key() ObjectKey {
	return ObjectKey{Schema: t.Schema, Name: t.Table}
}

// StatsOptions controls exact row counting; a zero value disables it.
type StatsOptions struct {
	// ExactCountThreshold is the largest row estimate that still gets an exact count(*).
	ExactCountThreshold int64
	// MaxExactCounts caps the number of count(*) queries.
	MaxExactCounts int
}

// DefaultStatsOptions counts small tables exactly.
func DefaultStatsOptions() StatsOptions {
	return StatsOptions{ExactCountThreshold: DefaultExactCountThreshold, MaxExactCounts: DefaultMaxExactCounts}
}

var tableStatsQuery = `select n.nspname, c.relname,
  case when c.reltuples > 0 then c.reltuples::bigint else coalesce(s.n_live_tup, 0) end,
  pg_total_relation_size(c.oid)
from pg_class c
join pg_namespace n on n.oid = c.relnamespace
left join pg_stat_user_tables s on s.relid = c.oid
where c.relkind in ('r', 'p') and n.nspname = any($1) and ` + notExtensionClass + `
order by 1, 2`

// CollectTableStats reads row estimates from pg_class and pg_stat_user_tables and total relation
// sizes for every table in schemas, then replaces the estimate of small tables with an exact count.
func CollectTableStats(ctx context.Context, q Querier, schemas []string, opts StatsOptions) ([]TableStats, error) {
	stats := []TableStats{}

	err := queryRows(ctx, q, tableStatsQuery, []any{nonNil(schemas)}, func(rows pgx.Rows) error {
		var t TableStats
		if err := rows.Scan(&t.Schema, &t.Table, &t.Rows, &t.Bytes); err != nil {
			return err
		}

		stats = append(stats, t)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read table statistics: %w", err)
	}

	counted := 0

	for i := range stats {
		if counted >= opts.MaxExactCounts || stats[i].Rows > opts.ExactCountThreshold {
			continue
		}

		if err := countRows(ctx, q, &stats[i]); err != nil {
			return nil, err
		}

		counted++
	}

	return stats, nil
}

func countRows(ctx context.Context, q Querier, t *TableStats) error {
	query := "select count(*) from " + quoteName(t.Schema, t.Table)

	err := queryRows(ctx, q, query, nil, func(rows pgx.Rows) error {
		return rows.Scan(&t.Rows)
	})
	if err != nil {
		return fmt.Errorf("failed to count rows of %s.%s: %w", t.Schema, t.Table, err)
	}

	t.Exact = true

	return nil
}

// ComputeDataDeltas pairs tables by schema and name; a table present on one side only counts as
// empty on the other. The result is sorted by schema and table.
func ComputeDataDeltas(src, dst []TableStats) []models.TableDataDelta {
	srcByKey := make(map[ObjectKey]TableStats, len(src))
	for _, t := range src {
		srcByKey[t.key()] = t
	}

	dstByKey := make(map[ObjectKey]TableStats, len(dst))
	for _, t := range dst {
		dstByKey[t.key()] = t
	}

	deltas := []models.TableDataDelta{}

	for _, key := range unionKeys(srcByKey, dstByKey) {
		s, inSrc := srcByKey[key]
		d, inDst := dstByKey[key]

		deltas = append(deltas, models.TableDataDelta{
			Schema: key.Schema, Table: key.Name,
			SourceRows: s.Rows, TargetRows: d.Rows, RowDelta: d.Rows - s.Rows,
			SourceBytes: s.Bytes, TargetBytes: d.Bytes, ByteDelta: d.Bytes - s.Bytes,
			Exact: (!inSrc || s.Exact) && (!inDst || d.Exact),
		})
	}

	return deltas
}

func schemaNames(snap *SchemaSnapshot) []string {
	names := make([]string, 0, len(snap.Schemas))
	for name := range snap.Schemas {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}
