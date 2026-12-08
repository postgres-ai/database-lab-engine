# DBLab domain language

DBLab gives a team fast, isolated, writable copies of a Postgres database that they already run somewhere else. This file fixes the words we use for it, so use them in code, API fields, docs and reviews, and do not replace them with synonyms.

Each term says where it lives in the code today. A term marked "new in DBLab 5" is part of the design and of the [v5 API contract](engine/api/openapi-v5.yaml), while its code lands on `v5/integration` feature by feature, so to see what a running engine really serves, ask it with `GET /api/v5/capabilities`.

Architecture decisions that use this language: [ADR-0001](docs/adr/ADR-0001-v5-agent-first-architecture.md) (modules and seams), [ADR-0002](docs/adr/ADR-0002-v5-security-and-isolation.md) (security), [ADR-0003](docs/adr/ADR-0003-joe-consolidation-and-auth.md) (Joe consolidation and auth), and the [v5 specification](docs/v5-specification.md).

## Language

### Storage and copies

**Engine**
One running `dblab-server` process with its pools, clones and API. One engine serves one source database.
_Avoid_: instance (in prose), server, DLE. The API keeps `instance` in old route names such as `/instance/retrieval`.

**Pool**
A copy-on-write ZFS storage area that holds one full copy of the source data plus everything derived from it. DBLab 5 is ZFS-only (LVM thin cloning was removed). The engine can have several pools, which lets it refresh one while another one serves clones. Code: `resources.Pool`, status `active`, `refreshing` or `empty`.
_Avoid_: dataset (a ZFS word for one node inside a pool), volume, disk.

**Snapshot**
A read-only, point-in-time state of the data in a pool, from which every clone starts. Its ID is the ZFS snapshot name, for example `dblab_pool/branch/main@snapshot_20261125100000`, so it contains `/` and `@`. Code: `models.Snapshot`.
_Avoid_: backup, image.

**dataStateAt**
The moment of the source that the data of a snapshot corresponds to. It is older than the creation time of the snapshot when the data arrived with a delay. Code: `dataStateAt`, ZFS property `dblab:datastateat`.
_Avoid_: snapshot time, freshness.

**Branch**
A named pointer to a head snapshot, with the line of commits that led to it; the default branch is `main`. A branch lets a team keep a prepared state (a migration applied, test data loaded) and create clones from it. Code: `models.Branch`, ZFS property `dle:branch`.
_Avoid_: fork, environment.

**Commit**
A snapshot taken from a clone that becomes the new head of the branch of the clone. The API calls it a branch snapshot (`POST /branch/snapshot`).
_Avoid_: save, checkpoint (a checkpoint is a different thing, see below).

**Clone**
A writable Postgres made from a snapshot in seconds, with its own container, its own port and its own data directory that shares unchanged blocks with the snapshot. Changes in a clone never reach the snapshot, other clones or the source. Code: `models.Clone`, runtime state in `cloning.CloneWrapper`.
_Avoid_: thin clone in API fields (fine in prose), copy, replica, sandbox.

**Reset**
Throw away every change of a clone and start it again from a snapshot, which recreates the container. Code: `POST /clone/{id}/reset`.
_Avoid_: rewind, rollback, restore.

**Checkpoint** (new in DBLab 5)
A crash-consistent, named point inside one clone that the clone can go back to. A checkpoint belongs to its clone, which means that it is not a branch head and no other clone starts from it. The WAL lives on the same dataset as the data directory, so a checkpoint is a state Postgres can recover from.
_Avoid_: snapshot, commit, savepoint, and the Postgres `checkpoint` command (always say "Postgres checkpoint" for that one).

**Rewind** (new in DBLab 5)
Put a clone back to one of its checkpoints. The clone keeps its host, port and DSN, so a dev server or an agent reconnects with the same connection string, and the checkpoints taken after the target are removed.
_Avoid_: reset, rollback, restore.

**Subclone** (new in DBLab 5)
A database inside one clone, copied from the template database of the clone with `create database ... strategy = file_copy` and `file_copy_method = clone` (PostgreSQL 18 and newer on ZFS with block cloning). All subclones of a clone share one Postgres and one `shared_buffers`. Use subclones when many agents need separate schemas and memory is the limit; use separate clones when each needs its own buffer pool, for example for cold and warm timing.
_Avoid_: child clone, database clone, tenant.

### Where the data comes from

**Source**
The Postgres database that DBLab copies (RDS, Aurora, Supabase, Cloud SQL or self-managed). DBLab reads from it and never writes to it.
_Avoid_: production, primary, origin, upstream.

**Retrieval**
The pipeline that brings source data into a pool and ends with a snapshot. It has two modes: **physical** restores a base backup and replays WAL (WAL-G, pgBackRest, `pg_basebackup`), while **logical** runs dump and restore. Code: `internal/retrieval`, jobs `logicalDump`, `logicalRestore`, `physicalRestore`, `logicalSnapshot`, `physicalSnapshot`.
_Avoid_: sync, import, ingestion.

**Full refresh**
One complete run of the retrieval pipeline on a pool that has no clones, after which that pool becomes the active one.
_Avoid_: resync, reload.

**Sync instance**
The standing replica that keeps replaying WAL in physical mode; new data reaches clones only through new snapshots taken from it. Code: `physicalRestore.options.sync`.
_Avoid_: replica (alone), standby.

**Continuous logical sync (CDC)** (new in DBLab 5)
Logical replication from the source that keeps a logical-mode engine fresh between full refreshes, with DDL support and no C extension on the source. It owns a replication slot there, so it must protect the source from WAL growth.
_Avoid_: replication (alone), streaming, sync (alone).

**Masking Policy** (new in DBLab 5)
The declarative, Git-versioned config that says how sensitive columns are transformed. The engine applies the same policy during the initial load and during continuous logical sync, at the production boundary, so raw values never land in a snapshot or a clone. A policy is identified by its Git SHA.
_Avoid_: anonymization rules, obfuscation config, and "masking" for the two other things the code calls masking today (log `replacementRules`, YAML secret masking).

**Provenance** (new in DBLab 5)
The facts that say where the data of a snapshot or a clone comes from: `sourceDataStateAt`, lag, `masked`, `maskingPolicySha`, `pgVersion`, `glibcVersion`, `parentBranch`. The engine writes the provenance when it makes a snapshot and never changes it afterwards.
_Avoid_: metadata, lineage, labels.

**Parity**
How closely the engine matches the source in what changes query behaviour: PostgreSQL major and minor version, glibc version and collation version. A different glibc version changes the sort order of text, so indexes and plans stop matching production.
_Avoid_: compatibility, drift (drift is the absence of parity).

**Remote** (new in DBLab 5)
Another engine that this engine pulls snapshots from, addressed by name, as in Git. Example: a Cloud engine is the remote `origin` of an engine on a laptop.
_Avoid_: upstream, peer, origin (as a type).

**Pull & Push** (new in DBLab 5)
Transfer branch snapshots incrementally and resumably between Cloud and local engines over `zfs send` and `zfs receive` (`POST /pull/sync`, `POST /pull/push`, `POST /pull/push-plan`, `POST /pull/receive`, `POST /pull/abort-receive`), enforcing compatibility and masking governance policy on both ends.
_Avoid_: sync, replicate, fetch.

### Testing a change

**Observation**
A session in which the engine watches one clone while something else runs against it, and records lock waits, duration and statistics. Code: `internal/observer`, `POST /observation/start`.
_Avoid_: monitoring, tracing.

**Verdict** (new in DBLab 5)
The structured result of running a proposed change on a clone: `pass`, `warn` or `fail`, with the evidence. For a migration the evidence is the time under `AccessExclusiveLock` and the locked objects, the rewritten tables, the indexes built without `concurrently`, the statements that lose data, and the constraints left invalid.
_Avoid_: report, result, check status.

**Diff** (new in DBLab 5)
The schema difference, and on request the data difference, between two database states: two clones, two branches, or a clone and one of its checkpoints. It includes SQL that turns the first schema into the second.
_Avoid_: comparison, delta.

**Joe Session**
One user or one agent working on one clone through Joe (`explain`, `plan`, `exec`, `reset`). Joe is the query optimization assistant, which in DBLab 5 runs embedded inside `dblab-server` (`engine/internal/joe` and `engine/internal/srv/joe.go`), while `engine/joe` remains for legacy Slack and Web front-end adapters.
_Avoid_: session (alone), chat, conversation.

### Supabase

**Supabase Stack** (new in DBLab 5)
The companion services that turn a clone of a Supabase database into a working Supabase project: PostgREST, GoTrue Auth and a mail catcher in the `api` profile; Realtime, Storage and Edge Functions in the `full` profile. One stack belongs to one clone.
_Avoid_: Supabase branch (Supabase uses that name for its own schema-only branches), runner, sidecar.

**Sink**
The safe place where a side effect of a clone goes: mail from GoTrue goes to the inbox of the stack, while `pg_net` calls and database webhooks are blocked or captured. A clone holds real (masked) users, so nothing it does may reach a real mailbox or a live API.
_Avoid_: mock, stub.

### The API contract

**Envelope**
The one JSON shape of every `/api/v5` response: `ok`, `requestId`, `exitCode`, `data`, `error`, `meta`. Code: `engine/internal/srv/v5`.
_Avoid_: wrapper, response format.

**Exit code**
The process exit code a command-line client returns for a response: `0` success, `1` engine failure, `2` validation or compatibility error, `3` a human has to act, `4` a policy or a check said no.
_Avoid_: status, return code.

**Feature**
One capability of DBLab with the endpoints that implement it, as listed by `GET /api/v5/capabilities`. A feature is `available`, `partial` or `unavailable` on a given engine.
_Avoid_: capability (that is the report as a whole), module, plugin.

## Relationships

- An **Engine** copies one **Source** and has one or more **Pools**.
- **Retrieval** fills a **Pool** and produces **Snapshots**. With a **Masking Policy**, every snapshot it produces is masked.
- A **Snapshot** has exactly one **Provenance**.
- A **Branch** points to one head **Snapshot**. A **Commit** moves that pointer.
- A **Clone** starts from one **Snapshot** and belongs to one **Branch**.
- A **Clone** has zero or more **Checkpoints**, zero or more **Subclones** and at most one **Supabase Stack**.
- A **Rewind** moves a **Clone** to one of its own **Checkpoints**. A **Reset** moves it to a **Snapshot**.
- A **Verdict** and a **Diff** are computed on **Clones**; they never touch the **Source**.
- A **Joe Session** works on one **Clone** at a time and can switch to another, or to a new **Clone** on a **Branch**; a **Clone** the engine created for **Joe Sessions** is destroyed once none uses it.
- A **Pull** copies the **Snapshots** of a **Branch** from a **Remote**, together with their **Provenance**.

## Example dialogue

> **Dev:** The agent broke the schema in its clone. Should it reset?
>
> **Engine maintainer:** No, a reset recreates the container, which takes longer and loses the session. It took a checkpoint before the migration, so it rewinds to it. Same DSN, in a couple of seconds.
>
> **Dev:** And if it wants to keep the result for the team?
>
> **Engine maintainer:** Then it commits. The commit becomes the head of the branch, and new clones of that branch start from it. A checkpoint never leaves its clone.
>
> **Dev:** Can it pull that branch to a laptop?
>
> **Engine maintainer:** Only if the provenance says the snapshot is masked with an approved policy. Both pull and push require admin authentication, compatibility checks, property stripping, and masking governance.

## Seams and adapters

A seam is a place where behaviour changes without an edit in that place, and an adapter is a concrete thing that fills it. Two adapters make a seam real, while one adapter plus test fakes makes it a test seam.

| Seam | Where | Adapters |
|---|---|---|
| Thin-clone manager `pool.FSManager` | `internal/provision/pool` | ZFS (`thinclones/zfs`) only; LVM thin cloning was removed in DBLab 5 (`ErrLVMRemoved`). |
| Command runner `runners.Runner` | `internal/provision/runners` | `LocalRunner` (`bash -c`); fakes in tests. |
| Retrieval job `components.JobRunner` | `internal/retrieval/components` | `logicalDump`, `logicalRestore`, `physicalRestore`, `logicalSnapshot`, `physicalSnapshot`. |
| Physical restore tool `restorer` | `internal/retrieval/engine/postgres/physical` | WAL-G, pgBackRest, custom command. |
| Logical dump source `dumper` | `internal/retrieval/engine/postgres/logical` | generic `pg_dump`, RDS with IAM. |
| Personal token check `platform.PersonalTokenVerifier` | `internal/platform` | PostgresAI Platform; a mock in tests. |
| Joe front end `connection.Assistant` | `engine/joe/pkg/connection` | Slack (three transports), Web UI. |
| API contract `v5.Config` | `internal/srv/v5` | The engine (`srv/v5_routes.go`); a test router. |
| Root routes under `/api/v5` | `internal/srv/v5` (bridge) | Any handler registered at the root path before the mount. |

## Flagged ambiguities

- **"snapshot"** was used for three things. Resolved: a **Snapshot** is any point-in-time state that clones can start from; a **Commit** is a snapshot that is made from a clone and becomes a branch head; a **Checkpoint** is local to one clone and nothing else starts from it.
- **"session"** means four things in the code: a provisioning session (`resources.Session`, the record of a running clone container), an observation session, a **Joe Session** and a Platform session. Always say which one.
- **"reset"** and **"rewind"** are different operations with different cost: reset goes to a snapshot and recreates the container, while rewind goes to a checkpoint and keeps the DSN.
- **"sync"** is not a term on its own. Say **sync instance** (physical WAL replay), **continuous logical sync** (CDC) or **pull** (engine to engine).
- **"masking"** means the **Masking Policy** for data. The log `replacementRules` and the YAML secret masking in `pkg/util/yaml` are other things; name them in full.
- **"upgrade"** means the major upgrade of one clone (`POST /clone/{id}/upgrade`). Upgrading the engine itself is a new release, not an upgrade in this language.
- **"instance"** survives in old route names and in `instanceID`. In new text and new API fields, say **engine**.
