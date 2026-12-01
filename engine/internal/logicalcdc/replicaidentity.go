/*
2026 © Postgres.ai
*/

package logicalcdc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// maxUnidentifiedTablesNamed caps the table names an error or alert lists.
const maxUnidentifiedTablesNamed = 20

// ErrNoReplicaIdentity is returned when the publication the consumer would create covers tables
// without a replica identity, on which UPDATE and DELETE would then fail on the source.
var ErrNoReplicaIdentity = errors.New("tables have no replica identity")

// unidentifiedTablesQuery lists the published tables, leaf partitions included, whose replica
// identity identifies no row. $1 is the publication, $2 is true when it covers every table.
const unidentifiedTablesQuery = `
select n.nspname || '.' || c.relname
from pg_catalog.pg_class c
join pg_catalog.pg_namespace n on n.oid = c.relnamespace
where c.relkind = 'r'
  and c.relpersistence = 'p'
  and n.nspname not in ('pg_catalog', 'information_schema')
  and ($2::boolean or exists (
      select 1
      from pg_catalog.pg_publication_tables pt
      join pg_catalog.pg_namespace pn on pn.nspname = pt.schemaname
      join pg_catalog.pg_class pc on pc.relnamespace = pn.oid and pc.relname = pt.tablename
      where pt.pubname = $1
        and (pc.oid = c.oid or pc.oid in (select a.relid from pg_catalog.pg_partition_ancestors(c.oid) as a))
  ))
  and (
      c.relreplident = 'n'
      or (c.relreplident = 'd' and not exists (
          select 1 from pg_catalog.pg_index i
          where i.indrelid = c.oid and i.indisprimary and i.indisvalid and i.indimmediate))
      or (c.relreplident = 'i' and not exists (
          select 1 from pg_catalog.pg_index i where i.indrelid = c.oid and i.indisreplident and i.indisvalid))
  )
order by 1
`

const publicationChangesQuery = `select puballtables, pubupdate or pubdelete from pg_catalog.pg_publication where pubname = $1`

// listUnidentifiedTables runs unidentifiedTablesQuery for a publication; with allTables the
// publication need not exist yet.
func listUnidentifiedTables(ctx context.Context, conn *pgx.Conn, publication string, allTables bool) ([]string, error) {
	rows, err := conn.Query(ctx, unidentifiedTablesQuery, publication, allTables)
	if err != nil {
		return nil, fmt.Errorf("check the replica identity of the published tables: %w", err)
	}

	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("check the replica identity of the published tables: %w", err)
	}

	return tables, nil
}

// unidentifiedPublishedTables returns the tables on which an existing publication makes UPDATE and
// DELETE fail: none when there is no such publication or it publishes neither.
func unidentifiedPublishedTables(ctx context.Context, conn *pgx.Conn, publication string) ([]string, error) {
	var allTables, publishesChanges bool

	err := conn.QueryRow(ctx, publicationChangesQuery, publication).Scan(&allTables, &publishesChanges)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read publication %q: %w", publication, err)
	}

	if !publishesChanges {
		return nil, nil
	}

	return listUnidentifiedTables(ctx, conn, publication, allTables)
}

func namedTables(tables []string) string {
	if len(tables) <= maxUnidentifiedTablesNamed {
		return strings.Join(tables, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(tables[:maxUnidentifiedTablesNamed], ", "),
		len(tables)-maxUnidentifiedTablesNamed)
}

func noReplicaIdentityError(publication string, tables []string) error {
	return fmt.Errorf("publication %q is not created: %w, so update and delete on them would fail on the source "+
		"while it exists: %s; give each a primary key or set its replica identity (alter table ... replica identity "+
		"full), then start again", publication, ErrNoReplicaIdentity, namedTables(tables))
}

// checkReplicaIdentity remembers for Status the published tables whose UPDATE and DELETE fail on the
// source, such as tables created after the publication. A check that fails is reported and leaves
// the previous answer.
func (c *Consumer) checkReplicaIdentity(ctx context.Context) {
	tables, err := unidentifiedPublishedTables(ctx, c.sourceCtrlConn, c.cfg.PublicationName)
	if err != nil {
		c.recordWarning(err.Error())

		return
	}

	c.mu.Lock()
	c.unidentifiedTables = tables
	c.mu.Unlock()
}

func replicaIdentityAlert(publication string, tables []string) string {
	return fmt.Sprintf("update and delete fail on the source for tables without a replica identity published by %q: "+
		"%s; give each a primary key or set its replica identity", publication, namedTables(tables))
}
