# DBLab 5 Engineering Specification

- Status: post-facto specification for architecture and code review (Artyom, Denis)
- Date: 2026-11-26
- Source sync: `postgres-ai/internal#486` (2026-11-26) and `postgres-ai/platform-all#902`
- Domain language: [CONTEXT.md](../CONTEXT.md)
- ADRs: [ADR-0001](adr/ADR-0001-v5-agent-first-architecture.md), [ADR-0002](adr/ADR-0002-v5-security-and-isolation.md), [ADR-0003](adr/ADR-0003-joe-consolidation-and-auth.md)

This document summarizes what DBLab 5 builds, what we simplified on 2026-11-26, what stays backward-compatible for GitLab and 4.x users, and what Artyom and Denis should check during review.

## 1. System architecture and package map

DBLab 5 keeps a single Go binary (`dblab-server`) and organizes new capabilities into focused packages under `engine/internal/`. HTTP adaptation lives in `engine/internal/srv/`, and `engine/internal/srv/v5/` wraps every root route in the v5 JSON envelope while serving `GET /api/v5/capabilities`.

| Domain concept ([CONTEXT.md](../CONTEXT.md)) | Package | Responsibility |
|---|---|---|
| Storage and pools | `internal/provision` | ZFS pool management, datasets, snapshots, clone containers |
| Clones, checkpoints, rewind, subclones | `internal/cloning` | Clone lifecycle, crash-consistent checkpoints, same-DSN rewind, PG 18 `file_copy_method = clone` subclones |
| Retrieval and source probe | `internal/retrieval` | Physical restore (WAL-G, pgBackRest, custom), logical dump/restore, source probing |
| Masking policy | `internal/masking` | GitOps YAML config, deterministic transforms (including `drop_column`), FK-closed subsetting, PII discovery, offline dry-run |
| Continuous logical sync (CDC) | `internal/logicalcdc` | Unified initial-copy and CDC masking pipeline, pure-SQL DDL event triggers, catalog-diff fallback, `SlotGuard`, RDS/Supabase split-owner check |
| Observation and migration verdicts | `internal/observer`, `internal/srv/verdict.go` | Lock sampling during clone runs and structured `pass`/`warn`/`fail` migration verdicts |
| Schema and data diff | `internal/diff` | Schema and optional data diff between clones, branches, or checkpoints |
| Embedded Joe | `internal/joe` | Multi-session `explain`, `plan`, `exec`, `reset`, plan formatting, and fingerprint history inside `dblab-server` |
| Supabase stack and sinks | `internal/supabase` | Per-branch companion services (`db`, `api`, `full`), `auth-as` impersonation, mail catcher, `pg_net`/webhook sinks, storage overlay |
| Bidirectional send/receive | `internal/pull` | Remotes, manifest negotiation, compatibility checks, XDR resume-token validation, streaming `zfs send` and `zfs receive` |
| Governance and provenance | `internal/governance` | Immutable snapshot/clone provenance stamps, per-user/agent quotas, masked-only enforcement |
| Parity and sync health | `internal/srv/parity.go` | PG major/minor, glibc, and collation parity checks against the source |
| Agent-first API contract | `internal/srv/v5` | Envelope (`ok`, `requestId`, `exitCode`, `data`, `error`, `meta`), exit codes 0-4, route bridge, capability report |

## 2. GitLab workflow backward-compatibility contract

Existing GitLab pipelines, the Go CLI, the DBLab UI, and the PostgresAI Platform proxy must keep working with zero breaking changes on 4.x root paths.

Preserved 4.x root routes and response shapes:

- Engine and retrieval: `GET /status`, `GET /healthz`, `GET /metrics`, `GET /instance/retrieval`, `POST /full-refresh`, `GET /instance/logs` (WebSocket).
- Snapshots: `GET /snapshots`, `POST /snapshot`, `GET /snapshot/{id}`, `PATCH /snapshot/{id}`, `DELETE /snapshot/{id}`, `POST /snapshot/clone`.
- Clones: `GET /clones`, `POST /clone`, `GET /clone/{id}`, `PATCH /clone/{id}`, `DELETE /clone/{id}`, `POST /clone/{id}/reset`, `POST /clone/{id}/upgrade`.
- Branches and commits: `GET /branches`, `POST /branch`, `POST /branch/snapshot`, `GET /branch/snapshot/{id}`, `GET /branch/{branchName}/log`, `PATCH /branch/{branchName}`, `DELETE /branch/{branchName}`.
- Observation: `POST /observation/start`, `POST /observation/stop`, `GET /observation/summary/{clone_id}/{session_id}`, `GET /observation/download`.
- Admin: `GET/POST /admin/config`, `GET /admin/config.yaml`, `POST /admin/test-db-source`, `POST /admin/probe-source`, `GET /admin/billing-status`, `POST /admin/activate`, `GET /admin/ws-auth`.

Compatibility guarantees:

- Root routes keep their exact 4.x JSON bodies, HTTP status codes, and `Verification-Token` behavior.
- `/api/v5/*` serves the same handlers through the v5 bridge wrapped in the envelope, so new agents and `pgai` CLI calls get uniform error codes and exit codes without breaking legacy callers.
- `TestV5API_CapabilitiesCoverEveryRootRoute` and `TestCatalog_MatchesOpenAPISpec` fail if the router, capability catalog, and OpenAPI contract diverge.

## 3. Storage and infrastructure simplifications (2026-11-26)

During the 2026-11-26 product sync, we cut storage complexity that added maintenance load without helping v5 workflows:

- **LVM removed (ZFS-only)**: branching, checkpoints, same-DSN rewind, incremental send/receive, and PG 18 block cloning (`file_copy_method = clone`) all depend on ZFS. Keeping LVM thin-clone stubs meant carrying dozens of no-op methods in `pool.FSManager` and testing a degraded mode that cannot run v5 features. DBLab 5 targets ZFS exclusively.
- **L2ARC and SLOG are strictly optional and experimental**: we do not configure or tune L2ARC/SLOG by default. The standard topology is local NVMe with fast WAL-G or pgBackRest reseed for smaller databases, and 3-node clusters for production high availability. Local NVMe fits local coding-agent workflows and small-project prod/non-prod consolidation with simpler operations and predictable latency.

## 4. Preview environments with zero-egress PII isolation

DBLab 5 supports Vercel-style preview environments where each feature branch or pull request gets an isolated preview application paired with a thin clone (and optional Supabase stack):

- **Zero-egress Docker network (`internal: true`)**: the preview application container and its clone database attach to a per-branch internal-only Docker network with no external route, and all non-internal networks (such as `bridge`) are detached from the clone container while internal engine networks (`dle_network_*`) remain attached. While isolated, the clone's host TCP port is unbound and companions reach Postgres over the internal DNS alias; isolation is persisted across restarts and re-applied automatically on clone reset, checkpoint rewind, and upgrade. Neither the app nor database extensions can reach production APIs, external webhooks, or user mailboxes.
- **Service sinks**: when a Supabase stack runs for a branch, GoTrue delivers email to the local inbox sink, while `pg_net` requests and database webhooks are blocked or captured.
- **Production-boundary masking**: when `requireMaskedForAgents` or `requireMaskedForPull` is enabled in governance policy, the corresponding operations require stamped masked provenance (`masked = true` and an approved `masking_policy_sha`). This build has no production workflow for creating that stamp. The agent flag blocks all agent clones, and the pull flag blocks all pull and push transfers.

## 5. Bidirectional ZFS send/receive (`pull` and `push`)

From the 2026-11-26 sync, agents need to pull a large snapshot (for example, a 50 GB Supabase database) to a local workstation, run schema or data workflows locally, and push the resulting branch snapshot back to a cloud engine.

Endpoints under `/pull/*` (all protected by `AdminMW`, accepting the shared verification token only and rejecting personal tokens):

- **Cloud-to-local pull**: `GET /pull/manifest/{branch}`, `GET /pull/stream`, `POST/GET/DELETE /pull/remotes`, `POST /pull/sync`, `POST /pull/abort-receive`.
- **Local-to-cloud push**: `POST /pull/push` (initiates streaming push from local to a configured remote), `POST /pull/push-plan` (dry-run compatibility check), `POST /pull/receive` (streaming `zfs receive -s -u`, or `?dry_run=true`), and `POST /pull/abort-receive` (explicitly discards partial resumable receive state with `zfs receive -A`).

Safety controls on push and pull (updating [ADR-0002](adr/ADR-0002-v5-security-and-isolation.md) Rule 5 to allow authenticated admin push):

- **Strict pool containment and write guards**: `target_dataset` must be a valid child dataset (`<pool>/<child>`) under one of the engine's configured storage pools (defaulting to `<pool>/dataset_1` for bare pools or the configured child dataset, with `/received` appended when that destination is a dataset the engine snapshots); bare pool roots, `..` traversal, and foreign pools are rejected with HTTP 400. Remote URLs require `https` by default (`server.pull.allowPrivateRemotes: true` permits RFC 1918, IPv6 ULA, and CGNAT/Tailscale `100.64.0.0/10` remotes including plain `http` to private IP literals — warning: verification tokens travel in clear text over plain HTTP; `server.pull.allowLoopback: true` permits loopback remotes; both live-reload on config reload; all 7 cloud metadata endpoints `169.254.169.254`, `168.63.129.16`, `192.0.0.192`, `100.100.100.200`, `fd00:ec2::254`, `fd20:ce::254`, and `fd00:ec2::23`, link-local ranges `169.254.0.0/16` and `fe80::/10`, and cloud metadata hostnames remain blocked unconditionally). Receiving refuses a branch name already owned by an unreceived local snapshot in the pool, and advancing a branch head clears stale `dle:branch` pointers strictly on `dle:received=true` snapshots inside `target_dataset` read right before the update. Replication streams are refused, also when wrapped in the package of `zfs send -I`, whose snapshots are received by one `zfs receive` each. A pool dataset the engine takes its own snapshots of accepts no receive (name a child such as `<pool dataset>/received` there), a forced receive is accepted only into a dataset of a DBLab pool or one inside it, a forced receive (`force=true`) into the branch area of a pool (`<pool>/branch` and everything below it, where branch and clone datasets live) is always refused, and forced receives or `POST /pull/abort-receive` against any other engine pool dataset (equal, parent, or child) are refused while retrieval or the sync instance is writing to the pool.
- **Pre-transfer compatibility checks and incremental negotiation**: the receiving engine compares CPU architecture, PostgreSQL major version, glibc and collation versions (failing closed when local glibc cannot be detected; when `dblab-server` runs in the stock Alpine/musl image and `databaseContainer.dockerImage` has no `glibcNNN` tag, BOTH sender and receiver engines MUST configure `server.pull.glibcVersion` or `DBLAB_GLIBC_VERSION` to the Postgres container's glibc version, for example `2.36`), required ZFS features, and uncollapsed PG 18 BRT subclones before accepting stream bytes (HTTP 409 on mismatch). Incremental base negotiation accepts same-dataset snapshots and the target dataset's ZFS `origin` snapshot that are strictly older than the requested target (`creation < target.creation`), and non-head snapshot pulls/pushes use per-snapshot provenance rather than inheriting head metadata.
- **Masking governance**: inbound pushed snapshots are never trusted as masked based on request headers (`X-DLE-Masked-Only`). Both admission (`evaluatePushGovernance`) and provenance stamping (`stampReceivedSnapshot`) record `masked = false` for inbound pushes, so pushes are rejected whenever `requireMaskedForPull` is enabled until local masking or signed provenance verification is wired. Outgoing incremental streams leave the intermediate snapshots out whenever the policy requires masked data.
- **Zero-buffer streaming, property stripping, and `postgresql.auto.conf` cleanup**: `r.Body` pipes straight into `zfs receive -s -u` with `-x` stripping 14 untrusted ZFS properties (`mountpoint`, `canmount`, `exec`, `setuid`, `devices`, `keylocation`, `encryption`, and related properties). Only allowlisted `dle:*` and `dblab:*` properties are applied after receive, to the snapshot the manifest describes. Every snapshot the stream added to the target, including the intermediate snapshots of an incremental stream and those completed before an interruption, is marked `dle:received=true`; a snapshot that cannot be marked fails the receive. The snapshots to mark are the target's own snapshots created after the receive started, whatever their names: before `zfs receive` runs, the target dataset gets `dle:receive_pending=<highest createtxg of its snapshots>` (`0` when it has none), every snapshot above that value is marked afterwards, and the property is cleared only when all of them are marked. A property that is still there (a marking that failed, an engine that stopped before it) is completed at the start of the next pull, push receive or abort-receive on that target, and that request fails if it cannot be. A target dataset that the receive itself creates gets the property right after `zfs receive` returns, so an engine that stops between the two leaves its snapshots unmarked. A snapshot the engine takes on the target while `dle:receive_pending` is set counts as received. One target dataset takes one receive at a time within an engine: a pull, a push receive or an abort-receive for a target that another such request is working on is refused at once with HTTP 423 and the code `RECEIVE_IN_PROGRESS`, and changes nothing, so the `dle:receive_pending` value of the running receive is never cleared under it; the message names the operation that holds the target. The busy target is reported before a resume token is compared with the pending one, so a resumed push retried while its first attempt is still receiving gets 423, not 403. Dry runs are not refused, except a push plan with a resume token, whose token is compared under the same lock. A dataset below or above the target is a different target. The manifest fetch of a pull and the push-plan call of a push time out after two minutes without an answer; the streams have no deadline, so a stream that stalls without closing its connection holds the target until that connection is closed or the engine restarts. A resumed stream that ends before the branch head marks the snapshot it delivered, leaves the branch pointer unchanged, and fails with HTTP 502 and the code `RESUME_ENDED_BEFORE_HEAD`, which carries the delivered snapshot and no resume token: the pull or push is to be repeated. `POST /pull/push` passes both outcomes of the remote on with the same status and code. When a clone is created or reset from a snapshot with `dle:received=true`, or from a snapshot above a `dle:receive_pending` set on its own dataset, DBLab removes `postgresql.auto.conf` from the new clone data directory before PostgreSQL starts (leaving physical-mode snapshots and user `ALTER SYSTEM` changes on existing clones intact). A branch created from such a snapshot keeps the mark.
- **Resumable streams and abort**: incoming `resume_token` values are decoded as zlib-compressed native (little-endian and big-endian) or XDR OpenZFS nvlists and verified against the authorized target dataset before invoking `zfs`. With `force=true` on a non-dry-run pull or fresh receive, DBLab runs `zfs receive -A` after compatibility and fast-forward checks pass to clear stale mismatched partial receive state; operators can also invoke `POST /pull/abort-receive` directly.

## 6. Logical CDC, masking, and DDL research summary (`platform-all#902`)

Before finalizing `internal/masking` and `internal/logicalcdc`, we evaluated existing open-source tools in `postgres-ai/platform-all#902`:

- **`pgstream` (rejected)**: its snapshot phase operates per schema rather than establishing one database-wide consistent exported-slot snapshot contract across schemas and cross-schema foreign keys. That gap breaks referential consistency on multi-schema databases (including Supabase).
- **`PostgreSQL Anonymizer` (rejected)**: requires installing the `anon` C extension on the source database (`shared_preload_libraries`), which managed PostgreSQL providers (AWS RDS, Aurora, Supabase, Cloud SQL) block or restrict.
- **`pgcopydb` and `Greenmask` (selective references)**: useful references for exported-snapshot parallel copy (`pgcopydb`) and deterministic masking transformers (`Greenmask`), without adopting their full runtime constraints.

Chosen DBLab 5 foundation:

- **Consistent bootstrap and streaming**: exported replication slot snapshot for initial load, followed by `pgoutput` logical decoding via `pgx`/`pglogrepl`.
- **Single Go masking engine (`internal/masking`)**: both initial snapshot rows and ongoing CDC `insert`/`update`/`delete` events run through one deterministic engine using version-controlled GitOps YAML. Supported transforms include `deterministic_fk_hash`, format-preserving transforms (`email`, `phone`, `ssn`, `name`), `salted_hash`, `redact`, `nullify`, `unique_generator`, `check_preserving`, `exclude_table`, and `drop_column` (omitting sensitive non-PK/non-FK columns from both snapshot and CDC output while counting as covered under `fail_closed`). Integer values of `deterministic_fk_hash`, `unique_generator` and `auto_obfuscate` go through a keyed permutation (a Feistel network with AES rounds, keyed per `fk_group` or column from the salt) applied separately to the `smallint`, `integer` and `bigint` ranges on each side of zero: masked keys never collide, keep their sign and fit the narrowest of those types that held the value, so foreign keys of different integer widths in one `fk_group` still match. The target's masking state records the masking algorithm version, and CDC refuses to resume a target masked by another version unless the start is a `force_resync` with `run_initial_copy`.
- **Pure-SQL DDL capture with split-owner support**: `ddl_command_end` and `sql_drop` event triggers emit JSON markers via `pg_logical_emit_message` with zero C extensions. Following the October 2026 AWS RDS diagnostic (`b2ec9f4d`), `VerifyBootstrapOwnership` checks publication ownership (for example, `gate_admin`) and event-trigger ownership (for example, `rdsadmin`, `supabase_admin`, `cloudsqladmin`) independently instead of demanding strict equality, while still failing closed on empty or untrusted trigger owners.
- **Fallbacks, preflight, and slot protection**: `CatalogDiffFallback` detects column additions, drops, renames, type changes, dropped tables, and `replica identity` downgrades (`full` to `default` or `nothing`) and triggers table resync or full logical refresh when event triggers are unavailable. `POST /cdc/check` runs read-only graded prerequisite checks (PostgreSQL version, `wal_level`, replication slots, `max_slot_wal_keep_size`, role privileges, publication/slot state, replica identity of published tables, `IDENTIFY_SYSTEM`, and target writability) before creating or modifying anything. `SlotGuard` reports a warning at 60% of `max_slot_wal_keep_size` and a critical state at 80% without stopping consumption, and treats `null` `restart_lsn` as a critical lost slot that stops CDC until an explicit resync.
- **Snapshot promotion gating and declarative startup**: snapshot routes return HTTP 409, scheduled physical snapshots are skipped and full refreshes are not started during a masking hold or a pending or running initial copy under any `new_column_policy`, for the pool named by the required `pool` field in the CDC start request. `POST /cdc/start` and `POST /cdc/check` return HTTP 400 when `pool` is missing or names an unknown pool. The engine records the hold in `cdc_hold.json`, so it applies across an engine restart until CDC has read the target's state again; an explicit `POST /cdc/stop` releases it. The initial-copy gate reports `initial logical CDC copy is pending or in progress`, independently of the masking hold reported by `/cdc/status`. A pool snapshot starts with unmasked provenance because a CDC publication can cover only part of the data in the snapshot. Operators can also configure CDC declaratively via `logicalCDC` in `server.yml` (referencing `DBLAB_CDC_SOURCE_*` / `DBLAB_CDC_TARGET_*` password env vars and a GitOps `maskingConfigPath`).

## 7. Moving from 4.2 to DBLab 5

This section covers replacing a 4.2 engine with a DBLab 5 engine on the same host and state. In [CONTEXT.md](../CONTEXT.md), "upgrade" means the major upgrade of one clone, which is a different operation.

A DBLab 5 engine started over the state a 4.2.2 engine left behind keeps every clone, snapshot and branch, destroys nothing, and keeps working. There is no migration step: DBLab 5 reads the 4.2 `meta/` files, ZFS datasets and properties, and clone containers as they are. The files that only DBLab 5 writes (`cdc.json`, `cdc_hold.json`, `governance_policy.json` and the pull remotes) do not exist yet, and a missing file means that the feature is not configured.

Before you start:

- Make sure the pool is ZFS. DBLab 5 supports ZFS pools only: on an LVM pool the engine exits with code 1 and does not start. Move the instance to ZFS first, as described in [Upgrading an instance that used LVM](v5-agent-quickstart.md#8-upgrading-an-instance-that-used-lvm).
- Copy the `meta/` and `configs/` directories. Rollback from DBLab 5 to 4.2 on the same state is not supported. If you need a way back for the data, keep a copy of the pool outside it, for example with `zfs send`. A snapshot taken inside the pool is not a safe rollback point: the engine lists it with its own snapshots, and a refresh can destroy it.
- Plan to set `retrieval.refresh.skipStartRefresh: true` for the first DBLab 5 start (step 2 below), and check that `retrieval.refresh.timetable` does not fire before you have verified the instance. With `skipStartRefresh: false`, the first start runs retrieval and takes a new snapshot, as 4.2 does on every restart. In logical mode, a refresh also cleans up snapshots: it can destroy, with `zfs destroy -R`, any snapshot that is not a branch head, the origin of a branch head's dataset, or protected, together with everything that depends on it, including clones made from it, their snapshots, and branches created from those. Protecting a snapshot does not keep it when a snapshot it depends on is destroyed. 4.2 behaves the same way, but the first start should not change the state that you are about to verify.

Procedure:

1. Stop the 4.2 engine container with a stop timeout above the engine's built-in 30-second shutdown timeout (a constant, not a configuration option), for example `docker stop --time 60`, so that the engine saves its clone sessions. The container must exit with code 0 (`docker inspect --format '{{.State.ExitCode}}'`). Then remove the container.
2. While no engine is running, set `retrieval.refresh.skipStartRefresh: true` in `server.yml`, and adjust the refresh timetable if needed. Leave the rest of the file unchanged.
3. Start the DBLab 5 image (`postgresai/dblab-server:<DBLab 5 version>`) with the same `docker run` options as the 4.2 container: the same mounts (`configs`, `meta`, `logs`, the pool mount directory, and the Docker socket), port mapping, network settings and environment variables.
4. Check the start in the engine log (`docker logs`). With `skipStartRefresh: true`, retrieval has initialised when the log shows `Continue without performing initial data refresh`. If the log shows `failed to run data retrieval service:` followed by the error, retrieval did not start: the engine keeps serving the API and the clones, but sets no refresh schedule, so fix the cause and restart the engine. A `retrieval.refresh.timetable` that is set but cannot be parsed fails differently: the log shows `failed to parse schedule timetable` after the `Continue without` line, and no schedule is set. When the timetable is set and valid, `GET /status` reports `retrieving.nextRefresh`, which the engine sets as the last step of the start. Do not rely on `retrieving.status: inactive` and `GET /clones` alone: they show only that the engine restored its clones and serves the API, and look the same after a failed retrieval start.

Clone containers keep running through the switch. Each clone keeps its container, port, connection string and data.

What differs from 4.2 after the switch:

- `GET /status` reports the DBLab 5 `engine.version`.
- Personal tokens see only the resources they are authorized to access in `/clones`, `/status`, and `/snapshots`.
- The CE UI stores the verification token in session storage. Sign in again after upgrading.
- Logical restore and physical sync containers receive an allowlisted subset of the engine environment.
- Checkpoint snapshots (`@cp_`) and internal clones, which exist only in DBLab 5, are not listed by the 4.2 routes, and retention does not touch them. A 4.2 instance has none.
- `dle:branch`, `dle:child`, `dle:root` and `clones` lists drop blank and duplicate items. A single value keeps its edge dashes, whereas 4.2 read a branch named `x-` as `x`.
- A failed ZFS read now aborts the operation that needed it, whereas 4.2 counted it as "missing". A malformed line in a ZFS listing fails the whole listing instead of being skipped.
- Snapshots created with `POST /snapshot` and `POST /snapshot/clone` carry new ZFS properties: `dle:provenance_*`, `dle:pg_version`, `dle:parent_branch` and related ones. Snapshots that 4.2 created do not get them.

Verification: `engine/test/12.v42_upgrade.sh` (see [engine/test/README.md](../engine/test/README.md)) covers logical mode with the 4.2.2 example configuration (`config.example.logical_generic.yml`). It builds state on the real 4.2.2 image, switches to the DBLab 5 image on the same mounts, and compares the API responses, the ZFS datasets and properties, the identity of each clone container, and the data in each clone with the 4.2.2 state. It then runs everyday operations on DBLab 5 and restarts it.

Out of scope: rollback from DBLab 5 to 4.2, physical mode with a running sync instance, and 4.2.0 and 4.2.1. Only 4.2.2 is tested.

## 8. Review checklist for Artyom and Denis

- [ ] **Architecture and module seams**: verify `CONTEXT.md` alignment, `internal/srv` boundary rules from `ADR-0001`, and that LVM removal leaves no broken config or startup paths.
- [ ] **GitLab workflow regressions**: confirm every 4.x root endpoint used by GitLab CI, `dblab` CLI, and Platform UI keeps identical status codes and JSON payloads.
- [ ] **Test quality**: inspect `engine/internal/logicalcdc/acceptance_test.go`, `engine/internal/masking/drop_column_test.go`, `engine/internal/pull/receive_test.go`, and `engine/internal/srv/pull_test.go`; verify `go test -count=1 -race` passes with no flaky timing assumptions or silent skips.
- [ ] **Unhealthy Supabase database validation**: test logical sync, masking, and push/pull against a real messy Supabase database (tables without primary keys, TOAST columns under `replica identity default`, extension-owned objects, custom schemas, RLS policies).
- [ ] **DDL edge cases**: review handling of `alter table add/drop/rename column`, `alter column type`, `drop table`, `truncate table`, `alter type`, `replica identity` downgrades, `fail_closed` new-column holds, and RDS split ownership (`gate_admin` + `rdsadmin`).
- [ ] **Joe auth decision (`ADR-0003`)**: decide between shared token + `X-Forwarded-User-Email` vs a dedicated non-admin proxy token with signed `X-DBLab-User` for the thin Slack proxy, and confirm whether `POST /joe/exec` needs a separate read-only session gate. The identity rule and 403 for ownership denials are decided in `ADR-0003`.
