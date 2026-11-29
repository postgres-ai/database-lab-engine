# Continuous Logical CDC and Unified Masking Runbook

This runbook covers how to run, monitor, approve drift on, and tear down continuous logical replication (`pgoutput`) with unified production-boundary masking in `dblab-server`.

## How it works

One masking policy governs both the initial snapshot copy and the continuous `pgoutput` WAL stream. One target database is served by one CDC pipeline: the masking state, the divergence counts and the pending-copy marks in its `_dblab_cdc` schema belong to that pipeline, and two engines writing into the same target would overwrite each other's state.

- **Initial copy** always reads the snapshot a newly created slot exports (`EXPORT_SNAPSHOT` + `repeatable read` transaction); it never copies from an existing slot. It reads the table and column list inside that snapshot, so the list matches the rows copied, and before it truncates or inserts anything it brings the target up to that list inside the copy transaction: a missing table is created and a missing column added, each new column going through `new_column_policy` first (a `fail_closed` hold stops the copy before any DDL). It copies physical tables (`select ... from only`) in FK-topological order, skips partitioned parent shells (`relkind = 'p'`) and generated columns, inherits root masking rules and `exclude_table` rules on every partition and inheritance child, and commits the rows, the consistent LSN and the masking state atomically into `_dblab_cdc`.
- **Pending copy**: before a slot is created or recreated for a copy, DBLab commits a row for the slot in `_dblab_cdc.copy_pending`; the transaction that commits the copy and its checkpoint deletes it. A start that finds the row (an automatic retry, a new `POST /cdc/start`, a start after an engine restart) never resumes from the old checkpoint: it drops the slot if it exists, creates it again and copies from the new snapshot, truncating first if the interrupted copy was a `force_resync`. With `create_slot: false` that start fails with a permanent error, and `start_lsn` is refused while a copy is pending.
- **Continuous CDC** decodes `pgoutput` messages (`insert`, `update`, `delete`, `truncate`, and `pg_logical_emit_message('dblab_ddl', ...)`), passes every row through the same masking `Pipeline`, preserves unchanged TOAST values (`'u'`) on `update`, respects `drop_column` and `exclude_table` (including partitions), and persists `_dblab_cdc.checkpoint` and `_dblab_cdc.masking_state` inside every committed target transaction. A replicated `truncate` empties exactly the tables the source truncated, see "TRUNCATE on the target".
- **Restart safety**: dynamic `auto_obfuscate` rules, approved baseline columns, and `fail_closed` holds are the masking state of the target database, stored once per target in `_dblab_cdc.masking_state` whatever slot writes into it. Stopping and restarting CDC, restarting `dblab-server`, `force_resync`, or starting with a different `slot_name` never drops a dynamic masking rule or clears a `fail_closed` hold. Only the replication position (`_dblab_cdc.checkpoint`) is kept per slot.
- **Dropped columns and tables**: when a column or table drop arrives in the stream, its baseline entry, its dynamic rule and any hold on it are removed with the same state update, so a column or table that is added again later is new and goes through `new_column_policy`. A start does the same for columns and tables the stored state names but the live source no longer has (dropped while CDC was down), without touching the target.
- **Recreated columns and tables**: the masking state records, next to every baseline entry, dynamic rule and hold, the catalog identity of its table (`pg_class.oid`) and column (`pg_attribute.attnum`). A rename or a type change in place keeps both; a drop and re-add under the same name does not. A column whose `attnum` changed is new: its old baseline entry, rule and hold are forgotten and it goes through `new_column_policy`, so under `fail_closed` it is held and under `auto_obfuscate` it gets a rule inferred from its new type, never raw. A table whose `oid` changed is a new table, all its columns new. This is checked on every schema read: a DDL message, a catalog poll, the copy's snapshot, every start against the live source, and a `RelationMessage` the stream repeats for a relation (pgoutput resends one after any DDL on the relation, before its next change, even inside the transaction that did it), so the first row of a recreated column is never masked with the old column's state. The table is listed in `pending_resync_tables` until a copy of it commits, because the target still holds rows of the dropped object. Identities are kept for the table that keys the masking state, a plain table or the root of a partition or inheritance tree; partitions have none of their own. A masking state written before identities existed adopts the live identities of its baseline, rule and hold columns on the first start: masking does not change, and from then on a drop and re-add is detected. A type change in place keeps the column's state and infers its dynamic rule again for the new type.
- **Backlog of dropped objects**: a change replayed after its table or column was dropped is never passed to the masking policy, so it cannot record a hold or infer a rule for something that no longer exists. A value of a column the live source no longer has is left out of the row. A change of a table the live source no longer has is skipped and reported once in `alerts`; the target table is left as it is. A change of a table that was dropped and created again (its relation id is not the live `oid`) is skipped and counted in `_dblab_cdc.divergence` with the change's transaction, and the table is listed in `pending_resync_tables`. A same-named column re-added while CDC was down receives the backlog values of the dropped column under its new state (held or masked), never raw.
- **Resume**: every start into a target that already has a masking state, without `force_resync` and without an initial copy (including the automatic restarts after an error), compares the target schema with the source first. Tables and columns the target lacks are created; each new column goes through `new_column_policy` before it is created, as a column added mid-stream does. A table the engine creates gets its primary key, or, without one, the unique indexes the apply relies on (the one `on conflict` names and the one that finds the row of an `update` or `delete`), with key columns only, in the same transaction; an index keeps its source name unless another relation of the schema has it. A column type the target does not have (for example an extension type) stops CDC with a permanent error naming the type and the table; create the type or install the extension on the target and start again. A start never drops a table or column and never changes a column type: a column type that differs, or a column that exists only on the target, is left as is, reported in `alerts`, and its table listed in `pending_resync_tables`. A table that exists only on the target is reported once in `alerts` and never listed as pending: no resync would change it. Drops and type changes are applied only when their DDL arrives in the stream, and only to objects the source had.

## Source PostgreSQL prerequisites

1. Set WAL and replication parameters on the source:
   ```sql
   -- postgresql.conf / parameter group
   wal_level = logical
   max_replication_slots >= 4
   max_wal_senders >= 4
   max_slot_wal_keep_size = '4GB' -- recommended ceiling to protect source disk
   ```
2. Grant the replication role `replication` and read access on published schemas.
3. Optional auto-setup privileges:
   - `create_publication: true`: requires privilege to run `create publication ... for all tables with (publish = 'insert, update, delete, truncate', publish_via_partition_root = true)` (PG 13+).
   - `install_ddl_trigger: true`: requires event-trigger privilege (`superuser` or RDS/Aurora `rds_superuser`). If the role lacks event-trigger privilege, or if the source is PostgreSQL < 14, DBLab automatically falls back to `catalog_diff` mode.
4. For tables with TOASTable masked columns and `replica identity default`, consider `alter table ... replica identity full` so unchanged TOAST values are available when needed. DBLab uses introspected primary keys or valid, non-deferrable unique indexes (key columns only, never `include` columns) for `on conflict` and skips non-equality-comparable types (`json`, `xml`, `point`) in `where` clauses.

## Connection strings and passwords

`source_dsn` and `target_dsn` are libpq connection strings. Instead of embedding a password, name the environment variable of the engine that holds it, the way the masking config's `salt_env` names the salt's variable: `source_password_env`, `target_password_env`, and for an encrypted client key `source_sslpassword_env`, `target_sslpassword_env`. Source references must match `^DBLAB_CDC_SOURCE_[A-Z0-9_]+$` and target references `^DBLAB_CDC_TARGET_[A-Z0-9_]+$`, as pull remote tokens must match `DBLAB_REMOTE_*`: the value is sent to the host the connection string names, so a request may not pick any other variable of the engine (such as `PGPASSWORD` or a cloud secret), and a variable meant for one side can never be sent to the host of the other. `POST /cdc/start` rejects another name with `400` before anything is stored or connected, and a stored name that no longer matches stops the start after an engine restart with the reason in `last_error`. `salt_env` is not restricted: the salt is used locally and never sent anywhere. DBLab reads the variable at every start and sets the password on the parsed connection; it is never written into the connection string, to disk, or into a log or status message. A start that sets a reference and also embeds the same secret in the connection string is rejected; a variable that is not set or is empty fails the start. The variable is read from the engine's own environment, which changes only when the engine container is restarted: after a password rotation, update the variable and restart the container. An authentication failure (SQLSTATE `28P01`) on a side that uses a reference says so in `last_error`.

Pass the variables to the engine container like its other environment, for example:

```bash
docker run ... \
  --env DBLAB_CDC_SOURCE_PASSWORD=... \
  --env DBLAB_CDC_TARGET_PASSWORD=... \
  --env DBLAB_MASKING_SALT_CDC=... \
  postgresai/dblab-server:...
```

and start CDC with `"source_password_env": "DBLAB_CDC_SOURCE_PASSWORD"`, `"target_password_env": "DBLAB_CDC_TARGET_PASSWORD"`, and `salt_env: DBLAB_MASKING_SALT_CDC` in the masking config. Keep the salt's variable outside both `DBLAB_CDC_SOURCE_` and `DBLAB_CDC_TARGET_`, so no request can name it as a password and have it sent to a database host. An error about a connection string names `source_dsn` or `target_dsn` and the kind of problem, never the string.

References are the recommended way to pass credentials. The PostgreSQL client library also takes them from the engine's environment and files for any connection string, whatever host it names: `PGPASSWORD`, `PGPASSFILE` (or `~/.pgpass`), and in the string `passfile=`, `service=` and `servicefile=`. Credentials set that way reach whatever host a start request names, so leave them unset in the engine container unless every host an admin may name is meant to get them.

## How updates and deletes find the target row

An `update` or `delete` is matched on the target by the key the source sends, the columns its replica identity marks:

- `replica identity default` (the primary key) and `using index` (the index columns): the old key when the change moves the key, otherwise the key in the new row. The primary key is never used in place of the index key.
- `replica identity full`: the primary key, otherwise the first unique index (by index name) whose key columns are all `not null`; a unique index on a nullable column, a partial, expression, invalid or deferrable index never identify a row. Without such a key every comparable column of the old row is matched and the statement changes at most one row.
- `replica identity nothing`, or `default` on a table without a primary key: the change cannot be matched and CDC stops with a permanent error. So does a key column dropped or nullified by the masking policy.

A change that matches no row on the target is skipped, as the PostgreSQL apply worker does for `update_missing` and `delete_missing`. The skip is counted per table in `_dblab_cdc.divergence`, in the same transaction as the change, so it survives reconnects, engine restarts and new slots and is never counted twice. Status reports the total in `rows_not_found`, lists every such table in `pending_resync_tables`, and adds an alert per table, all derived from that table on every read. A table's count is cleared only when a copy of that table commits (`force_resync` with `run_initial_copy`).

## Database objects created in `_dblab_cdc`

Both source and target check that `_dblab_cdc` is either absent or owned by `current_user` before executing DDL.

- **On the source** (only when `install_ddl_trigger: true`):
  - schema `_dblab_cdc`
  - functions `_dblab_cdc.emit_ddl_message()` and `_dblab_cdc.emit_sql_drop_message()`
  - event triggers `dblab_ddl_capture` (`on ddl_command_end`) and `dblab_ddl_drop_capture` (`on sql_drop`)
- **On the target**:
  - schema `_dblab_cdc`
  - table `_dblab_cdc.checkpoint(slot_name, applied_lsn, updated_at)`: the replication position of each slot
  - table `_dblab_cdc.copy_pending(slot_name, truncate_target, requested_at)`: slots whose initial copy started and has not committed
  - table `_dblab_cdc.masking_state(id, state_json, updated_at)`: a single row with the masking state of the target
  - table `_dblab_cdc.divergence(table_name, rows_not_found, updated_at)`: tables where changes found no row, since their last copy
  - targets written by earlier builds also have `_dblab_cdc.pipeline_state(slot_name, state_json, updated_at)` with one masking state per slot. While `masking_state` is empty, DBLab merges all of those rows and the next save writes the result to `masking_state`; from then on the old table is not read and can be dropped. The merge keeps every dynamic rule and hold, so a hold approved under one slot but still recorded under another needs approving again. A column stays baseline only if every slot recorded it as baseline: earlier builds reset a slot's baseline to the live schema on `force_resync` or a new slot, so a column only some slots know may never have been reviewed. The first start after the upgrade therefore treats such a column as new: under `auto_obfuscate` it is obfuscated from then on, under `fail_closed` it is held until approved.

## HTTP endpoints

| Method and path | Auth | Purpose |
| --- | --- | --- |
| `POST /cdc/start` | Admin token (`Verification-Token`) | Validate config and start prepare/initial-copy + WAL streaming asynchronously (`202 Accepted`; `409` if already running). An accepted start is remembered for engine restarts. |
| `GET /cdc/status` | Authorized (error/alert details restricted to admin token) | Inspect live state (`starting`, `initial_copy`, `streaming`, `warning`, `critical`, `held`, `failed`, `error`, `stopped`), `applied_lsn`, slot lag, row/DDL counts, `rows_not_found`, hold reasons, and `pending_resync_tables`. |
| `POST /cdc/approve-column` | Admin token | Approve a held column (`{"table":"public.users","column":"ssn_unmapped"}`) after GitOps PR review and persist the updated state. |
| `POST /cdc/stop` | Admin token | Stop the consumer (cancelling any in-flight copy), forget it for engine restarts, and optionally drop source objects (`{"drop_slot":true,"drop_publication":true,"uninstall_ddl_trigger":true}`). The state reads `stopped` afterwards, also after a `failed` run. |

All four endpoints are also mounted under `/api/v5/cdc/*` with the standard v5 envelope and listed in `GET /api/v5/capabilities`.

## Handling `fail_closed` holds

When `new_column_policy: fail_closed` is active and a new unmapped column or table arrives:

1. DBLab rolls back the target transaction, writes `held_promotion: true` into `_dblab_cdc.masking_state`, does not advance `applied_lsn`, and moves to `state: "held"`.
2. Restarting CDC keeps `state: "held"` and blocks all rows until the column is approved or covered by an updated masking policy. The same holds for a start with `force_resync` or another `slot_name`: while held, a start does not touch the replication slot (a missing slot is not reported as lost while held), and an initial copy that meets an unreviewed column stops before committing anything, as the stream does.
3. Review the change, update the GitOps masking config (or approve the column via `POST /cdc/approve-column`), and start CDC again to replay from the saved checkpoint LSN.

## Full resync with `force_resync`

`"force_resync": true` with `"run_initial_copy": true` resets the replication position only: it drops and recreates the slot, truncates the copied target tables, copies them again and stores the new consistent LSN in `_dblab_cdc.checkpoint`. It keeps the masking state of the target: every dynamic rule applies to every copied row, a column counts as baseline only if the stored state records it as one, and a `fail_closed` hold is not released. A resync that starts while CDC is held does nothing until the hold is released. A resync whose copy does not commit stays pending: whatever start comes next recreates the slot, truncates and copies again.

The truncate empties exactly the tables the copy fills, in one statement without `cascade`, so foreign keys among them are fine and no other table is ever emptied: every table is named with `only`, so an inheritance child the copy does not fill keeps its rows, and a partitioned table is named itself only when the target has no partition under it that the copy does not fill; otherwise its copied partitions are named one by one. Before anything is emptied, the resync stops with a permanent error that names the tables when
- a target table outside the copy has a foreign key to a copied table: drop or detach those foreign keys, or empty those tables yourself, and start again;
- a partition or inheritance child that only the target has, under a copied table, has rows: left in place, its rows would show in the copied table. Detach it (`alter table ... detach partition` or `no inherit`), drop it or empty it, and start again. An empty one is left as it is.

## TRUNCATE on the target

A `truncate` in the stream empties exactly the tables the source truncated, never with `cascade` (`pgoutput` already lists every table the source truncated, cascaded ones included): each table with `only`, and a partitioned table (sent under its root with `publish_via_partition_root`) as its partitions the source has, so a partition or child only the target has keeps its rows. Before that, DBLab looks up target foreign keys into the truncated tables from tables outside the truncate. If one exists, CDC stops with a permanent error that names the referencing tables instead of a `truncate` PostgreSQL would refuse on every retry. Add the referencing tables to the publication, so the source truncate covers them, or drop or detach those foreign keys on the target, then start again with `POST /cdc/start`.

An `update` or `delete` matched by an exact key that changes more than one target row stops CDC with a permanent error naming the table and rolls its transaction back. Masking cannot tell reliably whether a rule on a key column maps different values to one, so the applied statement is checked instead: either the target table lacks a unique index on the key, or a masking rule on a key column collides. Fix it and resync the table.

## Slot protection and manual cleanup

- `SlotGuard` polls `pg_replication_slots` every `slot_poll_seconds` (default 5s) and compares the WAL the slot retains with `max_slot_wal_keep_size` (or `max_lag_bytes`). Above `warn_lag_percent` (default 60%) a running consumer reports `state: "warning"`, above `pause_lag_percent` (default 80%) `state: "critical"`, each with an entry in `alerts` and the reason in `pause_reason`. The consumer never stops consuming because of lag: consuming is what lets the slot release WAL. `pause_lag_percent` keeps its name so existing start requests stay valid, and the `paused` status field is always `false`.
- If the replication slot is dropped or invalidated, DBLab stops with `state: "critical"` and `slot_lost: true` instead of silently skipping WAL. Pass `"force_resync": true` with `"run_initial_copy": true` to perform an explicit full resync.
- To clean up source objects manually if `POST /cdc/stop` cannot reach the source:
  ```sql
  select pg_drop_replication_slot('dblab_cdc_slot');
  drop publication if exists dblab_cdc_pub;
  drop event trigger if exists dblab_ddl_capture;
  drop event trigger if exists dblab_ddl_drop_capture;
  drop function if exists _dblab_cdc.emit_ddl_message();
  drop function if exists _dblab_cdc.emit_sql_drop_message();
  ```

## Retries and the `failed` state

- Errors that can heal (network loss, source or target restart, lock and serialization conflicts, a full disk) are retried with exponential backoff from 1s up to 30s. The backoff starts again at 1s after an attempt that made progress.
- Errors that cannot heal stop CDC at once: a PostgreSQL error of class `0A`, `22` (data exception), `23` (constraint violation), `28` (authentication), `3D`, `3F` or `42` (syntax, undefined object, permission), the error `55000` (for example `wal_level` below `logical`), a slot that does not exist with `create_slot: false`, a copy that needs a new slot with `create_slot: false`, a replica identity that cannot find the target row, a resync or stream truncate that cannot empty exactly its tables, a column type the target lacks, an exact key that matched several target rows, a missing password or salt variable, or a DSN or `start_lsn` that cannot be parsed. A copy that finds the snapshot of its new slot gone (`22023`, "invalid snapshot identifier") is retried: the retry recreates the slot.
- Any other error stops CDC after 15 consecutive attempts that made no progress (about five minutes of backoff). An attempt makes progress when it commits a transaction past its checkpoint, completes the initial copy, or streams without error for at least 10 times the backoff ceiling (5 minutes): a quiet source that drops its connection now and then never ends `failed`, while an attempt that crash-loops fails within seconds.
- A stopped run reports `state: "failed"`, `running: false` and the error in `last_error` until CDC is started again or stopped. The replication slot is left in place and keeps retaining WAL on the source until CDC is started again with `POST /cdc/start` or stopped with `POST /cdc/stop` and `"drop_slot": true`. A copy that fails right after creating its slot drops that slot.

## Engine restarts

- An accepted `POST /cdc/start` is stored in `cdc.json` in the engine's meta directory (owner-only file, the same directory as `sessions.json`); an explicit `POST /cdc/stop` deletes it. An engine shutdown is not a stop: it keeps the file and the replication slot.
- When the engine starts and the file says CDC was running, it starts CDC again with the stored request and the usual supervision, without anyone calling `POST /cdc/start`. A pipeline that had ended `failed` gets one more start; a held pipeline comes back `held` from its stored masking state. `start_lsn` is not repeated. `force_resync` is kept in the file, and on automatic retries, until the start acting on it has recorded the resync on the target (the pending-copy mark is committed, or the slot was recreated for a resync without a copy); from then on the target carries it, so a restart in between still resyncs and a later one resumes (see "Pending copy"). A manual `POST /cdc/start` that is already running when the stored state is resumed is left running.
- The file never holds a secret: it stores the names of the password variables, never their values. A `source_dsn` or `target_dsn` that embeds a password (`password` or `sslpassword`, in any letter case, in the URI or as a keyword) and an explicit `masking_salt` are left out. Such a pipeline still starts with `POST /cdc/start`, but after an engine restart it comes back with `state: "stopped"` and a `last_error` naming the reference field to use (`source_password_env`, `target_password_env`, `salt_env`). A start after a restart that fails, for example because a variable is no longer set, also reports `stopped` with the reason.
- A `temporary_slot` does not survive the engine; after a restart such a pipeline reports the slot as lost.

## Current limits

- Row-filtering subsetting modes (`time_window`, `tenant_sample`) are rejected on `POST /cdc/start`; use `mode: none` or omit `subsetting` for continuous CDC.
- Initial copy holds a `repeatable read` source snapshot for the duration of the copy, which delays vacuum on heavily updated source tables until the copy completes.
- A deferrable primary key cannot be an `on conflict` target; a table whose only key is one fails its inserts with a permanent error.
