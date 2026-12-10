<div align="center">
  <img width="500" src="./assets/dle.svg" border="0" />
  <sub><br /><a href="./translations/README.german.md">Deutsch</a> | <a href="./translations/README.portuguese-br.md">Português (BR)</a> | <a href="./translations/README.russian.md">Русский</a> | <a href="./translations/README.spanish.md">Español</a> | <a href="./translations/README.ukrainian.md">Українська</a></sub>
</div>

# DBLab

Database branching for the Postgres you already run.

DBLab keeps one copy of your database on a copy-on-write filesystem and makes writable clones of it in seconds, whatever the size. A clone is a real Postgres with all the data, its own port and its own connection string, so you can give one to each coding agent, each developer and each CI job, let them break it, and delete it when the task is done.

Your primary stays where it is (RDS, Aurora, Supabase, Cloud SQL or self-managed) and DBLab only reads from it, so there is nothing to migrate.

<div>
  <a href="https://gitlab.com/postgres-ai/database-lab/-/pipelines"><img src="https://gitlab.com/postgres-ai/database-lab//badges/master/pipeline.svg" alt="CI pipeline status" /></a>
  <a href="https://github.com/postgres-ai/database-lab-engine/releases/latest"><img src="https://img.shields.io/github/v/release/postgres-ai/database-lab-engine?color=orange&label=release" alt="Latest release" /></a>
  <a href="https://goreportcard.com/report/gitlab.com/postgres-ai/database-lab"><img src="https://goreportcard.com/badge/gitlab.com/postgres-ai/database-lab" alt="Go report" /></a>
  <a href="https://slack.postgres.ai"><img src="https://img.shields.io/badge/Chat-Slack-blue.svg?logo=slack&style=flat" alt="Community Slack" /></a>
</div>

## Why

An agent that writes a migration needs to run it somewhere. On an empty database every migration is fast, every query is instant, and an RLS policy with a missing index looks fine, so the test is green and then production breaks.

So the test has to run on real data, at real size, and it has to be cheap enough to do on every attempt. That is what a thin clone gives:

- **Seconds, not hours.** A clone of a 1 TiB database is ready in about 10 seconds.
- **Dozens on one machine.** Clones share unchanged blocks, so 30 clones of 1 TiB do not need 30 TiB.
- **Isolated.** A clone cannot change the snapshot, another clone or the source.
- **Undo.** Take a checkpoint, try, rewind in a couple of seconds, try again with the same connection string.

## Status of DBLab 5

This branch is DBLab 5 in development: features land here one by one, while this README describes all of them. Two things tell you what you really have. The first is the capability report of your engine:

```bash
curl -s -H "Verification-Token: $TOKEN" http://localhost:2345/api/v5/capabilities | jq '.data.features[] | {id, status}'
```

The second is this list:

- **Released (4.x), also served under `/api/v5`:**
  - thin clones, snapshots, branches and commits, reset, deletion protection, auto-deletion
  - physical retrieval (WAL-G, pgBackRest, `pg_basebackup`) and logical retrieval (dump and restore)
  - source probe with provider detection and glibc-aware image selection
  - clone major upgrade, up to four majors ahead
  - PostgreSQL 10–18
- **Released in the `pgai` CLI:** `pgai dblab deploy`, `pgai dblab clone | branch | snapshot`, `pgai joe plan | explain | exec`
- **On this branch:** the `/api/v5` response envelope with exit codes, the capability report, the [OpenAPI v5](engine/api/openapi-v5.yaml) contract
- **In progress:**
  - checkpoint and rewind, migration verdicts, schema and data diff
  - Joe inside `dblab-server`
  - Supabase stack with Auth impersonation and a mail sink
  - masking policy and continuous logical sync ([runbook](docs/runbooks/continuous-logical-cdc.md))
  - PostgreSQL 19, exact minor version and glibc pinning
  - PostgreSQL 18 subclones
  - Cloud-to-local pull
  - `pgai dblab local up`, `pgai dblab probe`, DBLab tools in the `pgai` MCP server

## Quickstart

### Local: macOS (Apple Silicon) or Ubuntu

```bash
npx pgai@latest dblab local up
```

One command starts a ZFS-backed DBLab on your machine, in a pre-built VM with OpenZFS on macOS and on a local pool on Ubuntu. It can start from a dump, from a live database or from nothing:

```bash
npx pgai@latest dblab local up --from "postgresql://user@host:5432/app"
```

`local up` is in progress. Until it ships, use the [Colima guide](docs/colima-supabase-setup.md) on macOS or the [tutorial](https://postgres.ai/docs/tutorials/database-lab-tutorial) on Linux.

### Cloud: DBLab next to your database

```bash
# look first: version, glibc, extensions, size, recommended mode, price (in progress)
npx pgai@latest dblab probe "postgresql://user@host:5432/app" --json

# then deploy; works today
PGPASSWORD=... npx pgai@latest dblab deploy "postgresql://user@host:5432/app"
```

`deploy` detects the provider (`rds`, `supabase` or a direct Postgres URL), starts a DBLab server with Joe in PostgresAI Cloud and waits until it is ready. When stdout is not a terminal, it prints one JSON result. Exit code `3` means a human has to do something first, and the output says what.

### MCP: give your coding agent the tools

```bash
npx pgai@latest mcp install
```

Or add the server by hand:

```bash
# Claude Code
claude mcp add postgresai -- npx -y pgai@latest mcp start

# Codex
codex mcp add postgresai -- npx -y pgai@latest mcp start
```

```json
// Cursor: .cursor/mcp.json
{ "mcpServers": { "postgresai": { "command": "npx", "args": ["-y", "pgai@latest", "mcp", "start"] } } }
```

The DBLab tools of the MCP server are in progress, so today an agent drives DBLab through the CLI or through the HTTP API below, and both return JSON and exit codes.

## The agent loop

We use the same five steps for every schema change. Each call returns one JSON envelope, in which `exitCode` says what to do next.

```bash
export DBLAB=http://localhost:2345/api/v5
h=(-H "Verification-Token: $TOKEN" -H 'Content-Type: application/json')

# 0. a clone for this task
curl -s "${h[@]}" -X POST $DBLAB/clone -d '{"id":"task-42","db":{"username":"agent","password":"'"$PW"'"}}'

# 1. checkpoint
curl -s "${h[@]}" -X POST $DBLAB/clone/task-42/checkpoint -d '{"name":"before"}'

# 2 + 3. run the migration on real data and get a verdict
curl -s "${h[@]}" -H 'X-Request-Id: task-42-step-3' -X POST $DBLAB/clone/task-42/verify-migration \
  -d '{"sql":"alter table orders alter column total type numeric(12,2);"}'

# 4. compare the clone with the checkpoint
curl -s "${h[@]}" -X POST $DBLAB/diff -d '{"sourceCloneId":"task-42","checkpointName":"before"}'

# 5. rewind and try the next idea; the connection string does not change
curl -s "${h[@]}" -X POST $DBLAB/clone/task-42/checkpoint/before/rewind
```

A verdict that fails comes back as HTTP 422, `exitCode: 4`, with the evidence in `data` (abridged here; each entry of `data.hazards` carries a code and a suggestion):

```json
{
  "ok": false,
  "requestId": "task-42-step-3",
  "exitCode": 4,
  "error": {
    "code": "CHECK_FAILED",
    "message": "Migration failed policy checks: 1 table rewrite(s), 2 AccessExclusiveLock violation(s), 4 error hazard(s) (1 statement(s), 42310ms)."
  },
  "data": {
    "verdict": "fail",
    "exit_code": 4,
    "execution_time_ms": 42310,
    "locks": [
      { "relation": "public.orders", "lock_mode": "AccessExclusiveLock", "duration_ms": 41870, "max_duration_ms": 41870 },
      { "relation": "public.orders_pkey", "lock_mode": "AccessExclusiveLock", "duration_ms": 29540, "max_duration_ms": 29540 }
    ],
    "rewrites": [{ "schema": "public", "table": "orders", "size_bytes": 81604378624 }]
  },
  "meta": { "apiVersion": "v5", "durationMs": 42350 }
}
```

Step 0 works on any engine, while steps 1 to 5 are in progress (see [Status](#status-of-dblab-5)). The full guide, with Joe loops and Supabase RLS tests, is [docs/v5-agent-quickstart.md](docs/v5-agent-quickstart.md).

## What DBLab does

### Clones, branches and checkpoints

- **Clone**: a writable Postgres from a snapshot, in seconds. Reset it, protect it from deletion, or let it expire when idle.
- **Branch**: a named line of snapshots, as in Git. Apply a migration in a clone, commit, and the team creates clones from the result.
- **Checkpoint and rewind** (in progress): a crash-consistent point inside a clone and a way back to it in a couple of seconds. Host, port and DSN stay the same, so a dev server and an ORM reconnect and continue.
- **Subclones** (in progress; PostgreSQL 18+, ZFS): many databases inside one clone, copied with `file_copy_method = clone`. Parallel agents get separate schemas without paying for `shared_buffers` N times.

### Change verification

- **Migration verdict** (in progress): run a migration on a clone and get JSON back with the time under `AccessExclusiveLock` and the locked objects, the rewritten tables, the indexes built without `concurrently`, the statements that lose data and the constraints left invalid.
- **Diff** (in progress): schema and data difference between two clones, two branches, or a clone and its checkpoint, with SQL that applies it.
- **Clone major upgrade**: `pg_upgrade --link` on one clone, without touching the rest. Rehearse a jump of up to four majors on real data. [Details](docs/clone-major-upgrade.md).

### Joe: query optimization loops

Joe runs a query on a clone and returns the plan with timing and buffers, which an agent uses as a loop of four steps: baseline, candidate index, compare, rewind.

```bash
pgai joe explain --project app "select * from orders where customer_id = 42 order by created_at desc limit 20"
pgai joe exec    --project app "create index concurrently on orders (customer_id, created_at desc)"
pgai joe explain --project app "select * from orders where customer_id = 42 order by created_at desc limit 20"
```

These commands work today against a Cloud DBLab. In DBLab 5 Joe moves inside `dblab-server` and shares its auth, config and clones (in progress). One user can then run several sessions on separate clones, for example to compare plans across two PostgreSQL majors.

### Supabase branching with real data

Supabase's own branches are schema-only: an empty database plus migration replay. DBLab branches a Supabase database with its data. Cloning a Supabase source works today; the stack, impersonation and sinks below are in progress.

- A **stack per clone**: only Postgres (`db`), plus PostgREST, GoTrue Auth and a mail catcher (`api`), plus Realtime, Storage and Edge Functions (`full`).
- **Auth impersonation**: get a JWT for any row of `auth.users`, or for `anon` or `authenticated`, and test RLS through the real access path. Run `explain (analyze, buffers)` on an RLS-filtered query against full-size tables.
- **Safe sinks**: mail from GoTrue goes to the inbox of the stack, where an agent reads the OTP or the magic link. `pg_net` and database webhooks are blocked or captured. A clone never mails a real user.

### Masking at the production boundary

In progress. Today you mask with a preprocessing script or with dump options in the retrieval config, and the engine does not record it.

- One **masking policy**, a config file in Git, applied during the initial load and during continuous sync. Raw values of masked columns never reach a snapshot or a clone.
- **Continuous logical sync** for sources without physical access (RDS, Aurora, Supabase, Cloud SQL): logical replication with DDL support and no C extension on the source. DBLab watches the replication slot and warns before the slot can fill the disk of the source, while it keeps consuming.
- **Provenance** on snapshots records the source data state, masking policy SHA, and PostgreSQL and glibc versions. This build has no production workflow for stamping snapshots as masked. Enabling `requireMaskedForAgents` blocks all agent clones, and enabling `requireMaskedForPull` blocks all pull and push transfers.

### Production parity

- **PostgreSQL 10–18** today, 19 in progress.
- **Exact minor version** (in progress): a different minor version can break a logical restore and move plans. Today a failed logical refresh tells you when the minor versions differ.
- **glibc and collation**: a different glibc version sorts text in a different order, so an index built on the source is not valid on the copy and plans differ. The source probe reads the collation version, and DBLab selects an image built on the matching glibc. Full control of the glibc version is in progress.

### Cloud to local pull

```bash
pgai dblab remote add origin https://dblab.example.com
pgai dblab pull origin main
```

In progress. Pull a masked branch from a Cloud engine to a laptop, incrementally and resumably, over `zfs send` and `zfs receive`, and then work offline. There is no push, because a Cloud engine does not accept a ZFS stream from a laptop; changes go back as SQL migrations in Git.

## How it works

```mermaid
flowchart LR
  subgraph clients["Clients"]
    agent["AI agent (MCP)"]
    cli["pgai CLI"]
    ci["CI job"]
    ui["UI"]
  end

  subgraph engine["dblab-server"]
    api["/api/v5: envelope, exit codes, capabilities"]
    cloning["Cloning: clones, checkpoints, subclones"]
    verify["Observer: verdicts, diff"]
    joe["Joe"]
    supa["Supabase companion"]
    gov["Governance: provenance, quotas"]
    retrieval["Retrieval: physical, logical, masking, CDC"]
    pull["Pull"]
    storage["Storage: ZFS (default) or LVM"]
  end

  source[("Source Postgres: RDS, Aurora, Supabase, Cloud SQL, self-managed")]
  remote[("Remote engine")]

  agent --> api
  cli --> api
  ci --> api
  ui --> api
  api --> cloning
  api --> verify
  api --> joe
  api --> supa
  api --> gov
  verify --> cloning
  joe --> cloning
  supa --> cloning
  cloning --> storage
  retrieval --> storage
  pull --> storage
  source -- "WAL or logical, read only" --> retrieval
  remote -- "zfs send, pull only" --> pull
```

1. **Retrieval** brings the data of the source into a pool, as a physical copy that keeps replaying WAL or as a logical dump and restore, and it ends with a snapshot.
2. **Storage** is copy-on-write: [ZFS](https://en.wikipedia.org/wiki/ZFS) by default, [LVM](https://en.wikipedia.org/wiki/Logical_Volume_Manager_(Linux)) as an option. A snapshot costs nothing when it is made, and a clone stores only the blocks it changes.
3. **Cloning** starts a Postgres container on a clone of a snapshot and gives you a port; everything else (checkpoints, verdicts, Joe, the Supabase stack) works on that clone.

The words (pool, snapshot, branch, clone, checkpoint, verdict, …) are defined in [CONTEXT.md](CONTEXT.md), and the modules with the reasons for them are in [ADR-0001](docs/adr/ADR-0001-v5-agent-first-architecture.md).

## API

Everything is under `/api/v5`. Every JSON response has one shape:

```json
{ "ok": true, "requestId": "…", "exitCode": 0, "data": { }, "meta": { "apiVersion": "v5", "engineVersion": "…", "durationMs": 12 } }
```

| `exitCode` | meaning | what a client does |
|---|---|---|
| 0 | success | continue |
| 1 | the engine failed | retry later, report `requestId` |
| 2 | validation or compatibility error | change the request |
| 3 | a human has to act | stop, show `error.message` and `error.actionRequiredUrl` |
| 4 | a policy or a check said no | stop, do not retry the same request |

- Start with `GET /api/v5/capabilities`. It lists every feature, its endpoints and whether this engine serves them.
- The contract: [engine/api/openapi-v5.yaml](engine/api/openapi-v5.yaml). The engine serves it at `/api/openapi-v5.yaml`.
- The 4.x routes at the root path (`/status`, `/clone`, …) work as before, without the envelope. [4.x reference](https://api.dblab.dev).

## Docs

- [Agent quickstart](docs/v5-agent-quickstart.md): the loop, Joe, Supabase RLS tests, exit codes, MCP tools
- [CONTEXT.md](CONTEXT.md): the domain language
- [ADR-0001](docs/adr/ADR-0001-v5-agent-first-architecture.md): modules, seams and the agent-first API
- [ADR-0002](docs/adr/ADR-0002-v5-security-and-isolation.md): security and isolation rules
- [OpenAPI v5](engine/api/openapi-v5.yaml)
- Local setup: [macOS with Colima](docs/colima-supabase-setup.md), [any Postgres](https://postgres.ai/docs/tutorials/database-lab-tutorial), [Amazon RDS](https://postgres.ai/docs/tutorials/database-lab-tutorial-amazon-rds)
- CI: the [CI Checker config](engine/configs/config.example.ci_checker.yml) runs migrations on a clone under observation today; a drop-in template that creates a branch per merge request and posts the verdict is in progress
- [Clone major upgrade](docs/clone-major-upgrade.md)
- [Prometheus metrics](PROMETHEUS.md)
- [Configuration reference](https://postgres.ai/docs/database-lab/config-reference), [Go CLI reference](https://postgres.ai/docs/database-lab/cli-reference)
- [Roadmap](ROADMAP.md)

## Editions

- **Community Edition**: this repository, Apache 2.0. Install it anywhere: [tutorial](https://postgres.ai/docs/tutorials/database-lab-tutorial).
- **Standard Edition** and **PostgresAI Cloud**: managed deploy from the [Console](https://console.postgres.ai/) or with `pgai dblab deploy`, with support. [Pricing](https://postgres.ai/pricing).
- Demo: https://demo.dblab.dev, token `demo-token`.

GitLab uses DBLab to test database changes: [case study](https://postgres.ai/resources/case-studies/gitlab).

## Contributing

- Bugs and ideas: [CONTRIBUTING.md](./CONTRIBUTING.md).
- Security issues: [SECURITY.md](./SECURITY.md).
- Build and test:

```bash
cd engine
make build
make test
make run-lint
```

## Community and support

- [Community Slack](https://slack.postgres.ai)
- [Contact](https://postgres.ai/contact)
- [Code of Conduct](./CODE_OF_CONDUCT.md)

Thanks to all contributors:

<a href="https://github.com/postgres-ai/database-lab/graphs/contributors">
  <img src="https://contrib.rocks/image?repo=postgres-ai/database-lab" />
</a>

## License

Apache 2.0, see [LICENSE](./LICENSE). If you need a trial or a commercial license without the GPL clauses, [contact us](https://postgres.ai/contact).

## Translations

Older versions of this README: [German](translations/README.german.md), [Brazilian Portuguese](translations/README.portuguese-br.md), [Russian](translations/README.russian.md), [Spanish](translations/README.spanish.md), [Ukrainian](translations/README.ukrainian.md). How to help: [translation guide](./CONTRIBUTING.md#translation).
