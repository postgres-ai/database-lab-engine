# ADR-0001: DBLab 5 is a set of deep modules behind an agent-first API

- Status: accepted for `v5/integration` (amended 2026-11-26: LVM removed — ZFS-only; Pull extended to bidirectional admin-only push/pull)
- Date: 2026-11-25
- Language: [CONTEXT.md](../../CONTEXT.md)
- Related: [ADR-0002](ADR-0002-v5-security-and-isolation.md) (security and isolation), [OpenAPI v5](../../engine/api/openapi-v5.yaml)

> **2026-11-26 Amendment:** LVM thin cloning was removed in DBLab 5 (`pool.ErrLVMRemoved`; `pool.FSManager` is ZFS-only). The Pull module was extended to authenticated admin-only bidirectional ZFS send/receive (`POST /pull/push`, `POST /pull/push-plan`, `POST /pull/receive`, `POST /pull/abort-receive`) enforcing compatibility, pool containment, property stripping, and masking governance on both ends; see [docs/v5-specification.md](../v5-specification.md).

## Context

DBLab 4 was built for a person with a UI and a CLI, while the main caller of DBLab 5 is a program: a coding agent, a CI job, or the `pgai` CLI that runs without a terminal. Such a caller needs three things that 4.x does not give it.

First, one response shape. In 4.x a success is a bare model and an error is `{code, message}`, so a caller tells them apart by the HTTP status; there is no request id, and an internal error returns the text of the Go error.

Second, a way to learn what an engine can do. DBLab 5 adds about ten features (checkpoints, verdicts, diff, embedded Joe, Supabase stacks, masking, continuous logical sync, subclones, governance, pull). They land one by one and some depend on the storage (ZFS) or on the PostgreSQL major, so an agent that guesses calls endpoints that are not there.

Third, room for these features in the code. Today `internal/srv` holds routes, handlers and a good part of the branching logic in files of 900 to 1300 lines, and `pool.FSManager` has more than 40 methods. Ten more features written the same way would make every one of them depend on all the others.

## Decision

### 1. One module per domain concept, each with a small interface

We split DBLab 5 into the modules below. A module owns its concept from [CONTEXT.md](../../CONTEXT.md) end to end (state, rules and side effects), and other modules call its interface and nothing else.

For each seam we apply the deletion test: delete the module and see whether the complexity disappears or comes back in every caller. We also say how real the seam is, because two adapters make a real seam, while one adapter is a seam we keep for tests or for an expected second adapter.

| Module | Owns | Interface (the seam) | Adapters | Why the seam earns its keep |
|---|---|---|---|---|
| **Storage** | Pools, datasets, snapshots, clones of datasets, user properties | `pool.FSManager` (`internal/provision/pool`) | ZFS, LVM | Without it every feature builds `zfs` commands by itself. This is the only place that turns a name into a command, so it is also the only place that has to get quoting right ([ADR-0002](ADR-0002-v5-security-and-isolation.md)). |
| **Cloning** | Clone lifecycle, checkpoints and rewind, subclones | `cloning.Base` methods; new: `Checkpoint`, `Rewind`, `Subclones` | one (the engine); storage fakes in tests | Without it the "stable DSN" rule of a rewind and the "running clone is never `FATAL`" rule are repeated in each handler. It hides the order of operations: stop Postgres, roll back the dataset, start on the same port. |
| **Retrieval** | Bringing source data into a pool: physical, logical, full refresh, source probe | `components.JobRunner`; `probe.Propose` | five jobs; three restore tools; two dump sources | It already has several adapters at each seam. A new source type or backup tool is one new adapter. |
| **Masking and continuous logical sync** | The masking policy and its application in the initial load and in CDC; the replication slot on the source | new: one transform used by both paths; `Status`, `Pause`, `Resume` | initial load, CDC | One transform with two callers is the point. Two implementations of masking would mean a column masked in the initial load and raw in CDC. |
| **Observer and verdicts** | Watching a clone during a change; turning what it saw into a verdict | `Observer` sessions; new: `VerifyMigration(clone, sql) → Verdict` | one | Without it each client (CI, MCP, UI) re-implements lock sampling and the `relfilenode` comparison and gets different answers. The interface is one call; the sampling, the checkpoint before the run and the rewind after it stay inside. |
| **Embedded Joe** | Joe sessions, `explain`, `plan`, `exec`, history | new: HTTP routes under `/joe` inside `dblab-server` | Slack and Web UI front ends stay as `connection.Assistant` adapters | Joe as a second process needs its own auth, its own config and an HTTP hop to create a clone. Inside the engine it shares all three. |
| **Supabase companion** | The stack of a clone, its profiles, Auth impersonation, sinks | new: `Start`, `Stop`, `AuthAs`, `Inbox` per clone | profiles `db`, `api`, `full` | The stack has its own lifecycle, tied to a clone. Without the module the clone code learns about Kong and GoTrue. |
| **Pull** | Remotes, base negotiation, resumable receive, compatibility checks | new: `Pull(remote, branch) → job` | one transport (`zfs send` over HTTPS) | It is the only module that accepts a ZFS stream. Keeping that in one place makes the rule "pull only, from a trusted remote" checkable. |
| **Governance** | Provenance, quotas, the masked-only policy | new: `Provenance(snapshot)`, `Allow(subject, action)` | one | Every module that creates a clone or sends data has to ask the same question. One `Allow` call is cheaper to audit than a check in each handler. |
| **API contract** | The envelope, exit codes, request ids, body rules, the capability report | `v5.Mount`, `API.Handle`, `v5.HandlerFunc` (`internal/srv/v5`) | the engine; a test router | See the next section. |

Rules for all modules:

- A module does not import `internal/srv`. The HTTP layer adapts modules to routes, never the other way round.
- A module returns domain errors. The API contract module maps them to codes and exit codes in one place.
- The interface is the test surface. A test crosses the same seam a caller does. If a test has to reach behind the interface, the interface is wrong.
- We do not add an interface type for a seam with one adapter and no fake. A concrete type with a small method set is enough until something varies.

### 2. The API contract is its own module

`engine/internal/srv/v5` implements the contract and knows nothing about clones or ZFS. Its whole interface is:

```go
api := v5.Mount(router, v5.Config{Authorize: authMW.Authorized, Engine: ..., Runtime: ...})

api.Handle(http.MethodPost, "/clone/{id}/verify-migration", func(r *http.Request) (any, error) {
    var req verifyRequest
    if err := v5.Decode(r, &req); err != nil {
        return nil, err
    }

    verdict, err := verify(r.Context(), mux.Vars(r)["id"], req)
    if err != nil {
        return nil, err
    }

    if verdict.Failed() {
        return nil, v5.CheckFailed(verdict.Summary(), verdict)
    }

    return verdict, nil
})
```

A handler returns data or an error and never writes a response, so no endpoint can break the contract, forget the request id or leak a stack trace. Behind this interface:

- **Envelope and exit codes.** Every response is `{ok, requestId, exitCode, data, error, meta}`. Each error code has one HTTP status and one exit code: `0` success, `1` engine failure, `2` validation or compatibility, `3` a human has to act, `4` a policy or a check said no. A failed check returns its evidence in `data` next to `error`.
- **Middleware in a fixed order.** Request id, security headers, translation, panic recovery, body guard. The order is part of the implementation and not of the interface.
- **The bridge.** Every route registered at the root path before the mount is also served under `/api/v5`, wrapped in the envelope. `GET /status` and `GET /api/v5/status` run the same handler. A translator holds back what the 4.x handler wrote (a bare model, a `{code, message}` error, or nothing) and sends it as an envelope.
- **The capability report.** `GET /api/v5/capabilities` lists every feature of the contract with its endpoints. Whether an endpoint is `available` is decided by asking the router, never by a flag. A feature that needs ZFS or PostgreSQL 18 is `unavailable` on an engine that has neither, with the reason.

`internal/srv/server.go` gains one line, `s.registerV5API(r, authMW)`.

### 3. Root paths stay as they are

We do not change or remove any 4.x route, so the UI, the Go CLI, the Platform proxy and Joe keep working against the root paths with the 4.x response shapes. New clients use `/api/v5`.

### 4. The contract is checked by tests

Three places name the endpoints (the catalog in `v5/capabilities.go`, `engine/api/openapi-v5.yaml`, and the router), and two tests keep them equal.

- `TestCatalog_MatchesOpenAPISpec` fails when the catalog and the OpenAPI description differ.
- `TestV5API_CapabilitiesCoverEveryRootRoute` fails when the engine serves a route that the catalog does not name.

So a feature branch that adds a route also adds it to the contract, in the same merge request.

## Why we did it this way

**Why a bridge and not new handlers for every 4.x route.** The 40 or so existing routes work and have tests, and rewriting them to return envelopes would touch every handler only to give the same data in a new wrapper. The bridge gives an agent one contract for the whole API on day one, and the feature branches that land at the root path are covered without any change. The cost is the translator, about 250 lines with its own tests.

**Why availability comes from the router.** A flag per feature goes stale, because the code lands and the flag stays off, or the reverse, while the router cannot be wrong about what it serves.

**Why exit codes are in the HTTP API.** The CLI is a thin client, and if the engine decides the exit code, then the CLI, the MCP server and a `curl` in a CI script all agree. The codes match what `pgai dblab deploy` already returns.

**Why one envelope for success and failure.** An agent parses one shape and branches on `exitCode`, without having to know that a 409 from one endpoint and a 409 from another mean different things.

## Consequences

Good:

- An agent needs one call to learn what an engine can do, and one rule to read any response.
- A feature lands as one module plus a few `api.Handle` lines. It gets request ids, body limits, panic recovery and the envelope without writing them.
- The API description cannot drift from the code without a red test.

Costs and limits:

- A bridged 4.x route keeps its 4.x behaviour inside the envelope: `data` is the 4.x body, an internal error keeps the 4.x message, and unknown body fields are ignored as before. Only endpoints registered with `api.Handle` get strict decoding and hidden internal errors.
- A response held back by the translator is buffered in memory. All such responses are JSON documents the handler already built in memory, so this adds one copy, while a response that is not JSON streams through.
- Two responses have no envelope by design: `/metrics` (Prometheus text) and `/admin/config.yaml`. WebSocket routes are served at the root path only.
- The route order in `server.go` matters: the mount goes after the API routes and before the static file routes. The comment on `registerV5API` says so, and the router test fails when a route ends up outside the contract.

## What exists today

On `v5/integration` at the time of this ADR: the Storage, Cloning (clones, reset, clone upgrade), Retrieval, Observer and API contract modules, and Joe as a separate binary under `engine/joe`. Checkpoints, verdicts, diff, embedded Joe, Supabase companion, masking, continuous logical sync, subclones, governance and pull are in the contract and arrive in their own merge requests. The capability report of a build is the source of truth.

## Open questions, not decided here

These are places where the current code is shallow, and we list them so that a later review starts from them; none of them blocks the features above.

1. `pool.FSManager` has more than 40 methods, and 32 of them are the branching set that only ZFS implements; LVM answers with no-ops. A smaller storage interface plus a separate ZFS-only branching module would make both honest.
2. `internal/srv/branch.go` holds the commit and branch rules next to HTTP parsing. They belong in a branching module that the handlers call.
3. `runners.Runner` takes a command as one string. An interface that takes arguments would remove a class of quoting bugs ([ADR-0002](ADR-0002-v5-security-and-isolation.md), rule 2).
4. `cloning.Base` depends on the concrete `*provision.Provisioner`, so cloning tests need a provisioner with fakes inside it.
