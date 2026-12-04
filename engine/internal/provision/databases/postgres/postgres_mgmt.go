/*
2019 © Postgres.ai
*/

package postgres

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lib/pq"
	"github.com/pkg/errors"

	"gitlab.com/postgres-ai/database-lab/v3/internal/provision/resources"
	"gitlab.com/postgres-ai/database-lab/v3/pkg/log"
)

// ResetPasswordsQuery provides a template for a reset password query.
const ResetPasswordsQuery = `do $$
declare
  rec record;
  sql text;
begin
  for rec in
    select * from pg_roles where rolcanlogin{{OPTIONAL_WHERE}}
  loop
    sql := format(
      'alter role %I password %L',
      rec.rolname,
      md5(random()::text || clock_timestamp())
    );

    raise debug 'SQL: %', sql;

    execute sql;
  end loop;
end
$$;
`

// ResetPasswordsQueryWhere provides a template for a reset password where clause.
const ResetPasswordsQueryWhere = ` and rolname not in (%s)`

// ResetAllPasswords defines a method for resetting password of all Postgres users.
func ResetAllPasswords(c *resources.AppConfig, whitelistUsers []string) error {
	optionalWhere := ""

	if len(whitelistUsers) > 0 {
		for i, user := range whitelistUsers {
			if i != 0 {
				optionalWhere += ", "
			}

			optionalWhere += fmt.Sprintf("'%s'", user)
		}

		optionalWhere = fmt.Sprintf(ResetPasswordsQueryWhere, optionalWhere)
	}

	query := strings.Replace(ResetPasswordsQuery,
		"{{OPTIONAL_WHERE}}", optionalWhere, 1)

	out, err := runSimpleSQL(query, getPgConnStr(c.Host, c.DB.DBName, c.DB.Username, c.Port))
	if err != nil {
		return errors.Wrap(err, "failed to run psql")
	}

	log.Dbg("ResetAllPasswords:", out)

	return nil
}

// selectAllDatabases provides a query to list available databases.
const selectAllDatabases = "select datname from pg_catalog.pg_database where not datistemplate"

// CreateUser defines a method for creation of Postgres user.
func CreateUser(c *resources.AppConfig, user resources.EphemeralUser) error {
	var query string

	dbName := c.DB.DBName
	if user.AvailableDB != "" {
		dbName = user.AvailableDB
	}

	// check user
	pgConnStr := getPgConnStr(c.Host, dbName, c.DB.Username, c.Port)

	userExists, err := runExistsSQL(userExistsQuery(user.Name), pgConnStr)
	if err != nil {
		return fmt.Errorf("failed to check if user exists: %w", err)
	}

	if user.Restricted {
		// create or alter restricted user.
		query = restrictedUserQuery(user.Name, user.Password, userExists)
		out, err := runSimpleSQL(query, pgConnStr)

		if err != nil {
			return fmt.Errorf("failed to create restricted user: %w", err)
		}

		log.Dbg("Restricted user has been created: ", out)

		// change user ownership.
		query = restrictedUserOwnershipQuery(user.Name, user.Password)
		out, err = runSimpleSQL(query, pgConnStr)

		if err != nil {
			return fmt.Errorf("failed to create restricted user: %w", err)
		}

		log.Dbg("Database ownership has been changed: ", out)

		// set restricted user as owner for database objects.
		databaseList, err := runSQLSelectQuery(selectAllDatabases, pgConnStr)

		if err != nil {
			return fmt.Errorf("failed list all databases: %w", err)
		}

		for _, database := range databaseList {
			query = restrictedObjectsQuery(user.Name)
			out, err = runSimpleSQL(query, getPgConnStr(c.Host, database, c.DB.Username, c.Port))

			if err != nil {
				return fmt.Errorf("failed to run objects restrict query: %w", err)
			}

			log.Dbg("Objects restriction applied", database, out)
		}
	} else {
		query = superuserQuery(user.Name, user.Password, userExists)

		out, err := runSimpleSQL(query, pgConnStr)
		if err != nil {
			return fmt.Errorf("failed to create superuser: %w", err)
		}

		log.Dbg("Superuser has been created: ", out)

		return nil
	}

	return nil
}

func superuserQuery(username, password string, exists bool) string {
	if exists {
		return fmt.Sprintf(`alter role %s with password %s login superuser;`,
			pq.QuoteIdentifier(username), pq.QuoteLiteral(password))
	}

	return fmt.Sprintf(`create user %s with password %s login superuser;`,
		pq.QuoteIdentifier(username), pq.QuoteLiteral(password))
}

func restrictedUserQuery(username, password string, exists bool) string {
	if exists {
		return fmt.Sprintf(`alter role %s with password %s login;`,
			pq.QuoteIdentifier(username), pq.QuoteLiteral(password))
	}

	return fmt.Sprintf(`create user %s with password %s login;`,
		pq.QuoteIdentifier(username), pq.QuoteLiteral(password))
}

func userExistsQuery(username string) string {
	return fmt.Sprintf(`select exists (select from pg_roles where rolname = %s)`, pq.QuoteLiteral(username))
}

const restrictionUserCreationTemplate = `
-- change owner
do $$
declare
  new_owner text;
  object_type record;
  r record;
begin
  new_owner := @usernameStr;

  -- Changing owner of all databases
  for r in select datname from pg_catalog.pg_database where not datistemplate loop
    raise debug 'Changing owner of %', r.datname;
    execute format(
      'alter database %I owner to %I;',
      r.datname,
      new_owner
    );
  end loop;
end
$$;
`

// ownershipCommitBatch defines the number of ownership changes applied to a database before the transaction is committed.
const ownershipCommitBatch = 100

const restrictionTemplate = `
do $$
declare
  new_owner text;
  object_type record;
  r record;
  changed int := 0;
  can_commit boolean := current_setting('server_version_num')::int >= 110000;
begin
  new_owner := @usernameStr;

  -- Schemas
  -- allow working with all schemas
  for r in select * from pg_namespace loop
    raise debug 'Changing ownership of schema % to %',
                r.nspname, new_owner;
    execute format(
      'alter schema %I owner to %I;',
      r.nspname,
      new_owner
    );
  end loop;

  -- Types and Domains
  -- d: domain (assuming that ALTER TYPE will be equivalent to ALTER DOMAIN)
  -- e: enum
  -- r: range
  -- m: multirange
  for r in
    select n.nspname, t.typname
    from pg_type t
    join pg_namespace n on
      n.oid = t.typnamespace
      and not n.nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
      and t.typtype in ('d', 'e', 'r', 'm')
    order by t.typname
  loop
      raise debug 'Changing ownership of type %.% to %',
                   r.nspname, r.typname, new_owner;
      execute format(
        'alter type %I.%I owner to %I;',
        r.nspname,
        r.typname,
        new_owner
      );

      changed := changed + 1;
      if can_commit and changed % @commitBatch = 0 then
        commit;
      end if;
  end loop;

  -- Partitions with an incomplete detach (PG14+)
  -- Postgres rejects any ALTER on such a partition, so the detach is completed
  -- before the ownership of relations is changed.
  if current_setting('server_version_num')::int >= 140000 then
    for r in
      select
        pn.nspname as parent_nspname,
        pc.relname as parent_relname,
        n.nspname,
        c.relname
      from pg_inherits i
      join pg_class c on c.oid = i.inhrelid and c.relkind in ('r', 'p')
      join pg_namespace n on
        n.oid = c.relnamespace
        and not n.nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
      join pg_class pc on pc.oid = i.inhparent
      join pg_namespace pn on pn.oid = pc.relnamespace
      where i.inhdetachpending
      order by c.relname
    loop
      raise debug 'Completing detach of partition %.% from %.%',
                   r.nspname, r.relname, r.parent_nspname, r.parent_relname;
      execute format(
        'alter table %I.%I detach partition %I.%I finalize;',
        r.parent_nspname,
        r.parent_relname,
        r.nspname,
        r.relname
      );
    end loop;
  end if;

  -- Relations
  -- Every ALTER ... OWNER holds an AccessExclusiveLock until the transaction ends, and for a table
  -- it also locks each index, the TOAST relation and the owned sequences. Committing in batches
  -- keeps the number of locks held bounded instead of growing with the size of the schema.
  -- c: composite type
  -- p: partitioned table
  -- r: table
  -- v: view
  -- m: materialized view
  -- S: sequence
  for object_type in
    select
      unnest('{type,table,table,view,materialized view,sequence}'::text[]) type_name,
      unnest('{c,p,r,v,m,S}'::text[]) code
  loop
    for r in 
      execute format(
        $sql$
          select n.nspname, c.relname
          from pg_class c
          join pg_namespace n on
            n.oid = c.relnamespace
            and not n.nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
            and c.relkind = %L
          order by c.relname
        $sql$,
        object_type.code
      )
    loop 
      raise debug 'Changing ownership of % %.% to %',
                   object_type.type_name, r.nspname, r.relname, new_owner;
      execute format(
        'alter %s %I.%I owner to %I;',
        object_type.type_name,
        r.nspname,
        r.relname,
        new_owner
      );

      changed := changed + 1;
      if can_commit and changed % @commitBatch = 0 then
        commit;
      end if;
    end loop;
  end loop;

  -- Functions and Procedures,
  -- legacy, PG10 only: prokind exists from PG11, while PG10 marks aggregates and window functions
  -- with proisagg and proiswindow. all three are read through to_jsonb, so the query parses on
  -- every version. when PG10 support is dropped, select p.prokind directly and remove both
  -- lateral joins. to_jsonb is schema-qualified because a to_jsonb(pg_proc) in a user schema is
  -- an exact match and would be called instead of the polymorphic built-in.
  for r in
    select
      k.prokind,
      p.proname,
      n.nspname,
      pg_catalog.pg_get_function_identity_arguments(p.oid) as args
    from pg_catalog.pg_namespace as n
    join pg_catalog.pg_proc as p on p.pronamespace = n.oid
    cross join lateral (select pg_catalog.to_jsonb(p) as proc) as j
    cross join lateral (
      select coalesce(
        j.proc ->> 'prokind',
        case
          when (j.proc ->> 'proisagg')::boolean then 'a'
          when (j.proc ->> 'proiswindow')::boolean then 'w'
          else 'f'
        end
      ) as prokind
    ) as k
    where not n.nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
    and p.proname not ilike 'dblink%' -- We do not want dblink to be involved (exclusion)
    and k.prokind in ('f', 'p', 'a', 'w')
  loop
    raise debug 'Changing ownership of function %.%(%) to %', 
                r.nspname, r.proname, r.args, new_owner;
    execute format(
      'alter %s %I.%I(%s) owner to %I', -- todo: check support CamelStyle r.args,
      case r.prokind
        when 'f' then 'function'
        when 'w' then 'function'
        when 'p' then 'procedure'
        when 'a' then 'aggregate'
        else 'unknown'
      end,
      r.nspname,
      r.proname,
      r.args,
      new_owner
    );

    changed := changed + 1;
    if can_commit and changed % @commitBatch = 0 then
      commit;
    end if;
  end loop;

  -- full text search dictionary
  -- TODO: text search configuration
  for r in 
    select * 
    from pg_catalog.pg_namespace n
    join pg_catalog.pg_ts_dict d on d.dictnamespace = n.oid
    where not n.nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
  loop
    raise debug 'Changing ownership of text search dictionary %.% to %', 
                 r.nspname, r.dictname, new_owner;
    execute format(
      'alter text search dictionary %I.%I owner to %I',
      r.nspname,
      r.dictname,
      new_owner
    );
  end loop;

  -- domain
  for r in 
     select typname, nspname
     from pg_catalog.pg_type
     join pg_catalog.pg_namespace on pg_namespace.oid = pg_type.typnamespace
     where typtype = 'd' and not nspname in ('pg_catalog', 'information_schema', '_timescaledb_internal')
  loop
    raise debug 'Changing ownership of domain %.% to %', 
                 r.nspname, r.typname, new_owner;
    execute format(
      'alter domain %I.%I owner to %I',
      r.nspname,
      r.typname,
      new_owner
    );
  end loop;

  grant select on pg_stat_activity to @username;
end
$$;
`

func restrictedUserOwnershipQuery(username, password string) string {
	repl := strings.NewReplacer(
		"@usernameStr", pq.QuoteLiteral(username),
		"@username", pq.QuoteIdentifier(username),
		"@password", pq.QuoteLiteral(password),
	)

	return repl.Replace(restrictionUserCreationTemplate)
}

func restrictedObjectsQuery(username string) string {
	repl := strings.NewReplacer(
		"@usernameStr", pq.QuoteLiteral(username),
		"@username", pq.QuoteIdentifier(username),
		"@commitBatch", strconv.Itoa(ownershipCommitBatch),
	)

	return repl.Replace(restrictionTemplate)
}
