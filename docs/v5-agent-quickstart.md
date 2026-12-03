# DBLab 5 agent quickstart

This guide is for a coding agent, or for a person who writes the instructions for one. It shows how to test a database change on real data with the DBLab HTTP API, with one clone, one loop and one rule to read every response.

Words such as clone, checkpoint and verdict are defined in [CONTEXT.md](../CONTEXT.md). The full contract is [openapi-v5.yaml](../engine/api/openapi-v5.yaml).

DBLab 5 is in development and features land one by one, so do not skip step 1 below, which tells you what your engine serves.

## 0. Setup

```bash
export DBLAB=http://localhost:2345/api/v5     # the engine
export TOKEN=...                              # verification token or personal token
h=(-H "Verification-Token: $TOKEN" -H 'Content-Type: application/json')
```

Rules of the API:

- Every JSON response is one envelope: `ok`, `requestId`, `exitCode`, `data`, `error`, `meta`.
- Branch on `exitCode`, then on `error.code`. Never parse `error.message`.
- Send a body as `Content-Type: application/json`, at most 1 MiB.
- Send `X-Request-Id` (up to 64 characters of `A-Z a-z 0-9 . _ -`) to find your request in the engine log.

| `exitCode` | meaning | what you do |
|---|---|---|
| 0 | success | continue |
| 1 | the engine failed | wait and retry; after a few failures report `requestId` to a human |
| 2 | validation or compatibility error | fix the request; the same request fails again |
| 3 | a human has to act | stop; show `error.message` and `error.actionRequiredUrl` to the human |
| 4 | a policy or a check said no | stop; do not retry and do not look for a way around it |

A wrapper that turns a response into a shell exit code:

```bash
dblab() {  # usage: dblab METHOD PATH [JSON]
  local out
  out=$(curl -s "${h[@]}" -X "$1" "$DBLAB$2" ${3:+-d "$3"})
  echo "$out"
  return "$(echo "$out" | jq -r '.exitCode // 1')"
}
```

## 1. Ask the engine what it can do

```bash
dblab GET /capabilities | jq '.data.features[] | {id, status, reason, unmet}'
```

```json
{ "id": "clones", "status": "available" }
{ "id": "checkpoints", "status": "unavailable", "reason": "this engine build does not serve the endpoints" }
{ "id": "subclones", "status": "unavailable", "unmet": ["postgres>=18"], "reason": "this engine does not meet the requirements listed in unmet" }
```

- `available`: use it.
- `partial`: look at `endpoints[].available` and call only those.
- `unavailable`: do not call it. Use the fallback given in each section below.

`data.runtime` holds the facts behind the statuses: the PostgreSQL major of the clones, the majors the engine supports, and the mode of each pool (`zfs`; LVM thin cloning was removed in DBLab 5, so pools must use ZFS).

## 2. The change loop: checkpoint, migrate, verify, diff, rewind

### Create a clone

```bash
dblab POST /clone '{"id":"task-42","db":{"username":"agent","password":"'"$PW"'"}}'
```

The request returns while the clone is in `CREATING`. Wait for `OK`:

```bash
until [ "$(dblab GET /clone/task-42 | jq -r '.data.status.code')" = "OK" ]; do sleep 1; done
dblab GET /clone/task-42 | jq '.data.db'    # host, port, username, dbName
```

Use one clone per task: clones are cheap, and a shared clone is where two agents overwrite the work of each other.

### Checkpoint

```bash
dblab POST /clone/task-42/checkpoint '{"name":"before"}'
```

Postgres keeps running and no connection drops.

### Migrate and verify

```bash
dblab POST /clone/task-42/verify-migration '{
  "sql": "alter table orders alter column total type numeric(12,2);",
  "max_access_exclusive_ms": 10000
}'
```

The engine runs the SQL on the clone under the observer. A `pass` or a `warn` returns `exitCode` 0. A `fail` returns HTTP 422 with `exitCode` 4, the verdict in `data` and its `summary` in `error.message`:

```json
{
  "ok": false,
  "exitCode": 4,
  "error": {
    "code": "CHECK_FAILED",
    "message": "Migration failed policy checks: 1 table rewrite(s), 2 AccessExclusiveLock violation(s), 4 error hazard(s) (1 statement(s), 42310ms)."
  },
  "data": {
    "verdict": "fail",
    "exit_code": 4,
    "execution_time_ms": 42310,
    "succeeded": true,
    "locks": [
      { "relation": "public.orders", "lock_mode": "AccessExclusiveLock", "duration_ms": 41870, "max_duration_ms": 41870 },
      { "relation": "public.orders", "lock_mode": "ShareLock", "duration_ms": 29540, "max_duration_ms": 29540 },
      { "relation": "public.orders_pkey", "lock_mode": "AccessExclusiveLock", "duration_ms": 29540, "max_duration_ms": 29540 }
    ],
    "rewrites": [
      { "schema": "public", "table": "orders", "old_relfilenode": 16385, "new_relfilenode": 16393, "size_bytes": 81604378624 }
    ],
    "hazards": [
      {
        "code": "ALTER_COLUMN_TYPE", "severity": "error", "statement_index": 0, "relation": "orders",
        "message": "Altering column total type on orders may rewrite the table under AccessExclusiveLock or narrow existing values.",
        "suggestion": "Consider adding a new column, backfilling in batches, and swapping columns."
      },
      {
        "code": "LOCK_DURATION_EXCEEDED", "severity": "error", "statement_index": -1, "relation": "public.orders",
        "message": "AccessExclusiveLock on public.orders held for 41870ms (max contiguous 41870ms), exceeding threshold of 10000ms.",
        "suggestion": "Break the migration into smaller online steps or avoid operations that hold AccessExclusiveLock."
      },
      {
        "code": "LOCK_DURATION_EXCEEDED", "severity": "error", "statement_index": -1, "relation": "public.orders_pkey",
        "message": "AccessExclusiveLock on public.orders_pkey held for 29540ms (max contiguous 29540ms), exceeding threshold of 10000ms.",
        "suggestion": "Break the migration into smaller online steps or avoid operations that hold AccessExclusiveLock."
      },
      {
        "code": "TABLE_REWRITE", "severity": "error", "statement_index": -1, "relation": "public.orders",
        "message": "Table public.orders was rewritten (relfilenode 16385 -> 16393, size 81604378624 bytes).",
        "suggestion": "Avoid full table rewrites on production tables; use an expand-and-contract migration."
      }
    ],
    "invalid_constraints": [],
    "summary": "Migration failed policy checks: 1 table rewrite(s), 2 AccessExclusiveLock violation(s), 4 error hazard(s) (1 statement(s), 42310ms)."
  }
}
```

How to read it:

- Act on `hazards`, by `code`. A hazard with `severity` `error` fails the verdict, a `warning` makes it `warn`, and an `info` changes nothing. `statement_index` is the position of the statement, or -1 for a finding from the run as a whole.
- `TABLE_REWRITE` (and `rewrites` is not empty): the statement rewrote the table, and the lock time grows with the table size. Look for a form that does not rewrite, or split the change (add a column, backfill in batches, switch).
- `LOCK_DURATION_EXCEEDED`: an `AccessExclusiveLock` was held longer than `max_access_exclusive_ms`. `locks` lists every strong lock the migration held, with its total and its longest contiguous time.
- `NON_CONCURRENT_INDEX`: use `create index concurrently` and run it outside a transaction.
- `DROP_TABLE`, `DROP_COLUMN`, `TRUNCATE_TABLE`, `DELETE_WITHOUT_WHERE`: the migration loses data; ask a human before you go on. `UPDATE_WITHOUT_WHERE` is only a warning, because a backfill updates every row on purpose.
- `INVALID_CONSTRAINT` (and `invalid_constraints` is not empty): the migration left a `not valid` constraint; add the `validate constraint` step.
- `succeeded` is false: a statement failed, and `error` holds its `statement_index`, `sqlstate` and message.

The limits have defaults: `max_access_exclusive_ms` 500, `lock_timeout` `2s`, `statement_timeout` `5m`. A rewrite, a data-loss statement and a non-concurrent index fail the verdict unless you set `fail_on_rewrite`, `fail_on_data_loss` or `fail_on_non_concurrent_index` to `false`; an invalid constraint fails it only with `fail_on_invalid_constraint`. The engine ignores request fields it does not know, so check the spelling of every field you send.

The clone keeps the migration, which is what you want when you go on to diff it, as here. With `"reset_after": true` the engine takes its own checkpoint, runs the SQL and rewinds the clone to it, which is what you want when you only need the verdict.

One verification runs on a clone at a time. A second request for the same clone gets HTTP 409 with `error.code` `CONFLICT` and runs nothing. Unlike other answers with `exitCode` 2, the same request succeeds once the first verification ends.

Fallback when `migration-verdicts` is unavailable: run the SQL yourself with `psql` on the clone with `set lock_timeout`, and time it. That gives you the duration and the errors, but no lock and rewrite evidence.

### Diff

```bash
dblab POST /diff '{"sourceCloneId":"task-42","checkpointName":"before"}' \
  | jq '.data.schemaDiff.tables[] | {schema, name, change}'
```

The engine starts a short-lived clone from the checkpoint and compares `task-42` with it. The clone is the source and the checkpoint is the target, so the diff reads from now back to `before`: a table you created after the checkpoint is listed as `dropped`, and `data.migrationSQL` is idempotent SQL that turns the clone back into the checkpoint.

To compare two clones, send `sourceCloneId` and `targetCloneId`; to compare running clones of two branches, send `sourceBranch` and `targetBranch`. `"includeData": true` adds per-table row and size deltas in `data.dataDeltas`. With `"includePostgREST": true`, `data.postgrestWarnings` lists the changes that matter to the generated REST API of a Supabase project, and `data.hasBreakingPostgREST` says whether one of them breaks it.

### Rewind

```bash
dblab POST /clone/task-42/checkpoint/before/rewind
```

Postgres restarts on the same host and port, so your connection string stays valid: reconnect and continue. The checkpoints taken after `before` are gone.

Fallback when `checkpoints` is unavailable: `dblab POST /clone/task-42/reset`. A reset goes back to the snapshot the clone started from, so it takes longer and you lose everything you did in the clone.

### Clean up

```bash
dblab DELETE /clone/task-42
```

The engine deletes an idle clone after its idle time, but do not rely on that inside a task.

## 3. Query optimization loop with Joe

The goal is evidence: the same query, before and after, on the same data.

```bash
sid=$(dblab POST /joe/sessions '{"clone_id":"task-42"}' | jq -r '.data.id')
q='select * from orders where customer_id = 42 order by created_at desc limit 20'
measure='.data.summary | {total_time_ms, total_buffer_blocks, shared_hit_blocks, shared_read_blocks}'

# 1. baseline: the query really runs
dblab POST /joe/explain "$(jq -n --arg s "$sid" --arg q "$q" '{session_id:$s, query:$q}')" | jq "$measure"

# 2. candidate
dblab POST /joe/exec "$(jq -n --arg s "$sid" '{session_id:$s, query:"create index on orders (customer_id, created_at desc)"}')"

# 3. measure again, twice: the first run after a change reads from disk
dblab POST /joe/explain "$(jq -n --arg s "$sid" --arg q "$q" '{session_id:$s, query:$q}')" | jq "$measure"
dblab POST /joe/explain "$(jq -n --arg s "$sid" --arg q "$q" '{session_id:$s, query:$q}')" | jq "$measure"

# 4. next idea: back to the same starting point
dblab POST /clone/task-42/checkpoint/before/rewind
```

Rules that keep the numbers honest:

- Compare buffers (`total_buffer_blocks`, split into `shared_hit_blocks` and `shared_read_blocks`) first and timing second. Buffer numbers do not depend on the load of the machine.
- Report cold and warm runs separately.
- One experiment per clone. Two indexes tested on one clone change the buffer pool for each other. For a second idea in parallel, start a second session on a second clone.
- On the clone, a plain `create index` is fine and faster. In the SQL you propose for production, write `create index concurrently`.
- Each Joe statement is cancelled after `server.joe.statementTimeout` in the engine config, 5 minutes by default, and the error carries SQLSTATE 57014. An index build on a large table can pass that limit; build it over a direct connection to the clone instead.
- Joe and `verify-migration` refuse a clone created with a restricted user (`--restricted`). Connect to such a clone as its own user.
- Use `POST /joe/plan` when you only need the plan shape. It does not run the query.

What to hand back to the human: the snapshot ID and the PostgreSQL version of the clone (`GET /clone/task-42`), the query, both plans with buffers, the size of the new index, and the exact SQL for production.

Fallback when `joe` is unavailable on the engine: the `pgai` CLI talks to Joe through PostgresAI Cloud today.

```bash
npx pgai@latest joe explain --project app "$q"
npx pgai@latest joe exec    --project app "create index on orders (customer_id, created_at desc)"
```

## 4. Supabase: test RLS with real users

```bash
# a stack with PostgREST, Auth and a mail catcher next to the clone
dblab POST /clone/task-42/supabase/stack '{"profile":"api"}'
until [ "$(dblab GET /clone/task-42/supabase/stack | jq -r '.data.status')" = "running" ]; do sleep 1; done
api=$(dblab GET /clone/task-42/supabase/stack | jq -r '.data.apiUrl')
anon=$(dblab GET /clone/task-42/supabase/stack | jq -r '.data.anonKey')

# act as a real (masked) user
jwt=$(dblab POST /clone/task-42/supabase/auth-as '{"email":"user1042@example.com"}' | jq -r '.data.jwt')

# what does this user see through the API?
curl -s "$api/rest/v1/orders?select=id&limit=5" -H "apikey: $anon" -H "Authorization: Bearer $jwt"
```

Then check that the policy is fast and not only correct. `auth-as` also returns `data.sql`, the `set local` statements that put the same claims into a database session:

```sql
begin;
set local role authenticated;
set local request.jwt.claims = '{"sub":"…","role":"authenticated"}';
explain (analyze, buffers) select id from orders limit 5;
rollback;
```

On an empty branch this plan is always fast. On a clone with full-size tables you see the sequential scan that a policy without an index causes.

Sign-up and login flows send mail. The stack keeps it:

```bash
dblab GET '/clone/task-42/supabase/inbox?latest=true' | jq '.data.messages[0] | {subject, otp, links}'
```

No mail leaves the stack, and `pg_net` and database webhooks do not reach the outside, so you can run a full sign-up flow against real user rows.

## 5. Other calls an agent needs

| Need | Call |
|---|---|
| Is the data fresh? | `GET /status` → `data.retrieving`, `data.pools[].dataStateAt` |
| Where does this data come from, is it masked? | `GET /provenance/clone/{id}` |
| Does the engine match production (minor version, glibc)? | `GET /parity` |
| Keep a prepared state for the team | `POST /branch/snapshot` with `{"cloneID": "...", "message": "..."}` |
| Start from a branch | `POST /clone` with `{"branch": "..."}` |
| Many databases in one clone (PostgreSQL 18+) | `POST /clone/{id}/subclone` with `{"count": 8}` |
| Rehearse a major upgrade | `POST /clone/{id}/upgrade/preflight`, then `POST /clone/{id}/upgrade`, then `POST /clone/{id}/upgrade/verify` |

## 6. What an agent must not do

- Do not call `/admin/*`. Those routes change the engine and take the shared token only.
- Do not retry on `exitCode` 4, and do not try another route to the same result. A policy refused it.
- Do not use a snapshot whose provenance says `masked: false` unless a human told you to.
- Do not put a password into a connection string that you log or send somewhere. Pass it in its own field or in `PGPASSWORD`.
- Do not delete clones, branches or snapshots that you did not create.

## 7. MCP tool reference

The `pgai` MCP server starts with `npx -y pgai@latest mcp start`; `npx pgai@latest mcp install` writes the config for your coding tool. In `pgai` 0.18 the server has tools for issues, checkup reports and monitoring, and no DBLab tools yet.

The DBLab tool set below is the plan: a small number of tools, each a thin call to one endpoint of this API and each returning the envelope. The names can change before release.

| Tool | Endpoint | Use |
|---|---|---|
| `dblab_capabilities` | `GET /capabilities` | first call of a session |
| `dblab_clone_create` | `POST /clone` | one clone per task |
| `dblab_clone_status` | `GET /clone/{id}` | wait for `OK`, get the connection |
| `dblab_clone_destroy` | `DELETE /clone/{id}` | clean up |
| `dblab_checkpoint` | `POST /clone/{id}/checkpoint` | before a change |
| `dblab_rewind` | `POST /clone/{id}/checkpoint/{checkpoint}/rewind` | undo |
| `dblab_verify_migration` | `POST /clone/{id}/verify-migration` | verdict for a migration |
| `dblab_diff` | `POST /diff` | what changed |
| `joe_explain` | `POST /joe/explain`, `POST /joe/plan` | plan, with or without running the query |
| `joe_exec` | `POST /joe/exec` | DDL in an experiment |
| `supabase_auth_as` | `POST /clone/{id}/supabase/auth-as` | act as a user |
| `supabase_inbox` | `GET /clone/{id}/supabase/inbox` | read OTP codes and magic links |

Until these tools ship, give the agent this document and the `dblab` shell function from section 0.

## 8. Upgrading an instance that used LVM

DBLab 5 supports ZFS pools only. When the pool selected in the configuration is an LVM volume, or
when the engine finds an LVM volume and no ZFS pool at all, it exits with code 1 and prints the
message `LVM thin cloning was removed in DBLab 5`. It does not convert anything and does not touch
the volume. Under a container restart policy the engine keeps restarting until the pool is replaced,
so stop the DBLab 5 container before you begin.

To move the instance to ZFS:

1. Keep both the 4.x and the 5 engine stopped. Stop and remove the clone containers that 4.x left
   running, unmount every clone volume under the pool directory (by default
   `/var/lib/dblab/<pool>`), and remove the clone logical volumes. Each 4.x clone was its own
   volume, and the pool directory cannot be unmounted while one of them is still mounted.
2. Unmount the LVM volume from the pool directory.
3. Create a ZFS pool on separate disks and mount it under the same pool directory. The
   [installation guide](https://postgres.ai/docs/how-to-guides/administration/install-dle-manually)
   has the `zpool create` options the engine expects.
4. Start the DBLab 5 engine. The pool is empty, so retrieval runs again and builds the first
   snapshot from the source.
5. Recreate clones. They were thin volumes of the LVM pool and cannot be carried over. LVM pools
   had no branches, so there are none to recreate.
6. Remove the LVM volume group once the new pool has served its first snapshot.
