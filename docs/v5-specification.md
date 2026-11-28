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
- **Production-boundary masking**: when `requireMaskedForAgents` or `requireMaskedForPull` is enabled in governance policy, clones and pulls require stamped masked provenance (`masked = true` and an approved `masking_policy_sha`).

## 5. Bidirectional ZFS send/receive (`pull` and `push`)

From the 2026-11-26 sync, agents need to pull a large snapshot (for example, a 50 GB Supabase database) to a local workstation, run schema or data workflows locally, and push the resulting branch snapshot back to a cloud engine.

Endpoints under `/pull/*` (all protected by `AdminMW`, accepting the shared verification token only and rejecting personal tokens):

- **Cloud-to-local pull**: `GET /pull/manifest/{branch}`, `GET /pull/stream`, `POST/GET/DELETE /pull/remotes`, `POST /pull/sync`.
- **Local-to-cloud push**: `POST /pull/push` (initiates streaming push from local to a configured remote), `POST /pull/push-plan` (dry-run compatibility check), and `POST /pull/receive` (streaming `zfs receive -s -u`, or `?dry_run=true`).

Safety controls on push (updating [ADR-0002](adr/ADR-0002-v5-security-and-isolation.md) Rule 5 to allow authenticated admin push):

- **Strict pool containment**: `target_dataset` must be a valid child dataset (`<pool>/<child>`) under one of the engine's configured storage pools; bare pool roots, `..` traversal, and foreign pools are rejected with HTTP 400.
- **Pre-transfer compatibility checks**: the receiving engine compares CPU architecture, PostgreSQL major version, glibc and collation versions, required ZFS features, and uncollapsed PG 18 BRT subclones before accepting stream bytes (HTTP 409 on mismatch).
- **Masking governance**: live `RequireMaskedForPull` policy and server-side `RequireMasked` / `AllowedMaskingPolicySHAs` reject unmasked or unapproved snapshots with HTTP 403 or 409 before `zfs receive` starts.
- **Zero-buffer streaming and property stripping**: `r.Body` pipes straight into `zfs receive -s -u` with `-x` stripping 14 untrusted ZFS properties (`mountpoint`, `canmount`, `exec`, `setuid`, `devices`, `keylocation`, `encryption`, and related properties). Only allowlisted `dle:*` and `dblab:*` properties are applied after receive.
- **Resumable streams**: incoming `resume_token` values are decoded as zlib-compressed XDR nvlists and verified against the authorized target dataset before invoking `zfs`.

## 6. Logical CDC, masking, and DDL research summary (`platform-all#902`)

Before finalizing `internal/masking` and `internal/logicalcdc`, we evaluated existing open-source tools in `postgres-ai/platform-all#902`:

- **`pgstream` (rejected)**: its snapshot phase operates per schema rather than establishing one database-wide consistent exported-slot snapshot contract across schemas and cross-schema foreign keys. That gap breaks referential consistency on multi-schema databases (including Supabase).
- **`PostgreSQL Anonymizer` (rejected)**: requires installing the `anon` C extension on the source database (`shared_preload_libraries`), which managed PostgreSQL providers (AWS RDS, Aurora, Supabase, Cloud SQL) block or restrict.
- **`pgcopydb` and `Greenmask` (selective references)**: useful references for exported-snapshot parallel copy (`pgcopydb`) and deterministic masking transformers (`Greenmask`), without adopting their full runtime constraints.

Chosen DBLab 5 foundation:

- **Consistent bootstrap and streaming**: exported replication slot snapshot for initial load, followed by `pgoutput` logical decoding via `pgx`/`pglogrepl`.
- **Single Go masking engine (`internal/masking`)**: both initial snapshot rows and ongoing CDC `insert`/`update`/`delete` events run through one deterministic engine using version-controlled GitOps YAML. Supported transforms include `deterministic_fk_hash`, format-preserving transforms (`email`, `phone`, `ssn`, `name`), `salted_hash`, `redact`, `nullify`, `unique_generator`, `check_preserving`, `exclude_table`, and `drop_column` (omitting sensitive non-PK/non-FK columns from both snapshot and CDC output while counting as covered under `fail_closed`).
- **Pure-SQL DDL capture with split-owner support**: `ddl_command_end` and `sql_drop` event triggers emit JSON markers via `pg_logical_emit_message` with zero C extensions. Following the October 2026 AWS RDS diagnostic (`b2ec9f4d`), `VerifyBootstrapOwnership` checks publication ownership (for example, `gate_admin`) and event-trigger ownership (for example, `rdsadmin`, `supabase_admin`, `cloudsqladmin`) independently instead of demanding strict equality, while still failing closed on empty or untrusted trigger owners.
- **Fallbacks and slot protection**: `CatalogDiffFallback` detects column additions, drops, renames, type changes, dropped tables, and `replica identity` downgrades (`full` to `default` or `nothing`) and triggers table resync or full logical refresh when event triggers are unavailable. `SlotGuard` warns at 60% of `max_slot_wal_keep_size`, pauses at 80% with hysteresis, and treats `null` `restart_lsn` as a critical lost slot that pauses immediately.

## 7. Review checklist for Artyom and Denis

- [ ] **Architecture and module seams**: verify `CONTEXT.md` alignment, `internal/srv` boundary rules from `ADR-0001`, and that LVM removal leaves no broken config or startup paths.
- [ ] **GitLab workflow regressions**: confirm every 4.x root endpoint used by GitLab CI, `dblab` CLI, and Platform UI keeps identical status codes and JSON payloads.
- [ ] **Test quality**: inspect `engine/internal/logicalcdc/acceptance_test.go`, `engine/internal/masking/drop_column_test.go`, `engine/internal/pull/receive_test.go`, and `engine/internal/srv/pull_test.go`; verify `go test -count=1 -race` passes with no flaky timing assumptions or silent skips.
- [ ] **Unhealthy Supabase database validation**: test logical sync, masking, and push/pull against a real messy Supabase database (tables without primary keys, TOAST columns under `replica identity default`, extension-owned objects, custom schemas, RLS policies).
- [ ] **DDL edge cases**: review handling of `alter table add/drop/rename column`, `alter column type`, `drop table`, `truncate table`, `alter type`, `replica identity` downgrades, `fail_closed` new-column holds, and RDS split ownership (`gate_admin` + `rdsadmin`).
- [ ] **Joe auth decision (`ADR-0003`)**: decide between shared token + `X-Forwarded-User-Email` vs a dedicated non-admin proxy token with signed `X-DBLab-User`, align 401 vs 403 ownership errors, and confirm whether `POST /joe/exec` needs a separate read-only session gate.
