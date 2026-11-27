# ADR-0003: Consolidate Joe into dblab-server and define its auth model

- Status: proposed for review (direction agreed in 2026-11-26 sync, `postgres-ai/internal#486`)
- Date: 2026-11-26
- Language: [CONTEXT.md](../../CONTEXT.md)
- Related: [ADR-0001](ADR-0001-v5-agent-first-architecture.md) (modules and seams), [ADR-0002](ADR-0002-v5-security-and-isolation.md) (security and isolation), [v5 Specification](../v5-specification.md)

## Context

In DBLab 4, Joe ran as a separate binary (`engine/joe`) with its own config file, its own credentials, and an HTTP hop to `dblab-server` whenever a user started a session or reset a clone. That split made sense when Slack was the only caller, because Slack needed bot tokens, WebSocket or Socket Mode connections, and message formatting that did not belong in the storage engine.

In DBLab 5, Slack is one client among several. Coding agents, the `pgai` CLI, the MCP server, the PostgresAI Console, and Slack all need the same database-facing primitives: `explain`, `plan`, `exec`, `reset`, plan formatting, and normalized plan history. Running a second server just to proxy SQL onto clones duplicates auth, session tracking, and error handling across every client.

## Decision

### 1. Move Joe's SQL and plan API into `dblab-server`

We move all database-facing Joe logic into `engine/internal/joe/` and mount it inside `dblab-server` under `/joe/*` (and `/api/v5/joe/*` through the v5 bridge):

- Session lifecycle: `POST /joe/sessions`, `GET /joe/sessions`, `GET /joe/sessions/{id}`, `PATCH /joe/sessions/{id}`, `DELETE /joe/sessions/{id}`.
- Execution and formatting: `POST /joe/explain`, `POST /joe/plan`, `POST /joe/exec`, `POST /joe/reset`, `POST /joe/format`.
- Plan history: `GET /joe/history` and `/plans/history`.

Embedded Joe connects directly to clones through `cloning.Base` and `pgx/v5`, using the engine's clone credentials and lifecycle checks without an extra HTTP hop.

### 2. Keep Slack and messaging UX in a thin Joe proxy

Slack-specific concerns stay outside `dblab-server`. A thin Joe proxy keeps:

- Slack Socket Mode / Events API handling and thread-to-session mapping.
- Block Kit formatting, interactive buttons, and snippet uploads.
- Channel access control and workspace routing.

The thin proxy holds no direct database credentials and calls `dblab-server`'s `/joe/*` endpoints over HTTPS, just like the CLI, MCP server, and Console do.

### 3. Authorization model tradeoffs

Moving Joe into `dblab-server` puts Slack, Console, CLI, MCP, and agent callers behind the same auth middleware (`engine/internal/srv/mw/auth.go`). Three authorization options exist, and the team needs to pick the production default for multi-user engines.

#### Option A: Shared DBLab verification token

Every caller sends `Verification-Token: <shared-secret>`.

- Pros: zero external dependency, works offline on a laptop and in CI, already supported on every route.
- Cons: carries no user identity, grants full `/admin/*` access to every holder, and cannot isolate Joe sessions or clones between teammates on a shared engine.

#### Option B: Personal DBLab tokens (`mw.UserIdentityFromContext`)

Each user or agent authenticates with a personal Platform token validated by `platform.PersonalTokenVerifier`. The middleware attaches `platform.UserIdentity` to the request context, and `srv/joe.go` binds `joe.WithCaller(ctx, identity.Email)`.

- Pros: clean end-to-end user attribution; `authorizeCloneAccess` (`engine/internal/srv/clone_auth.go`), which embedded Joe also calls for every clone, and `checkSessionOwnership` (`engine/internal/joe/sessions.go`) isolate sessions, history, and clones per user without trusting client-supplied headers; `/admin/*` stays closed to personal tokens (`AdminMW`).
- Cons: requires Platform token verification on every uncached call and per-user token setup; a Slack bot acting on behalf of a workspace user does not hold that user's personal token.

#### Option C: Thin-proxy identity forwarding (`X-DBLab-User` / `X-Forwarded-User-Email`)

A trusted proxy (Console backend or thin Slack Joe proxy) authenticates to `dblab-server` and asserts the acting user in a request header.

Today, `mw/auth.go` accepts `X-Forwarded-User-Email` only when the caller authenticates with the shared verification token (it ignores the header on personal-token requests and when auth is off). That works for the Console proxy today, because the Console already holds the engine's verification token.

For a thin Slack Joe proxy, giving the proxy the engine's shared verification token gives it full `/admin/*` and `/pull/*` authority, which is wider than a messaging bot needs. A narrower variant gives the proxy a dedicated scoped token (or HMAC signing key) that authorizes `/joe/*` and `/clone/*` with a signed, short-lived `X-DBLab-User` header, while `AdminMW` still rejects it.

- Pros: lets Slack and Console attribute every Joe session, `explain`, `exec`, and clone to the real Slack/Console user without distributing personal tokens to Slack; preserves per-user isolation inside `dblab-server`.
- Cons: adds a second credential class (proxy token or HMAC key) and replay-window handling if signed headers are introduced.

## Session and clone isolation guarantees

Whether the caller identity arrives from a personal token or a trusted forwarded header, the engine enforces isolation in two places:

- **Clone routes (`authorizeCloneAccess` in `engine/internal/srv/clone_auth.go`)**: when `clone.DB.OwnerUser` is set and the request carries a `mw.UserIdentityFromContext` identity, any non-owner receives HTTP 403 (`ErrCodeForbidden`).
- **Embedded Joe (`checkSessionOwnership` in `engine/internal/joe/sessions.go`, and the engine's `authorizeCloneForContext` installed through `Service.SetCloneAuthorizer`)**: every `GET`/`PATCH`/`DELETE /joe/sessions/{id}`, `explain`, `plan`, `exec`, `reset`, and `history` call scopes results to `CallerFromContext(ctx)` and rejects access to another user's session or owned clone. Clones are checked by the same function as every other clone route.

Current boundary to note: a caller using the raw shared verification token with no forwarded user identity acts as an engine admin on clone routes (`authorizeCloneAccess` allows it). The same holds for clones accessed through Joe: a shared-token caller is an admin there too. Sessions are different: a session created under a forwarded identity is visible only to that identity.

## Consequences

Good:

- One SQL/plan engine serves Slack, Console, CLI, MCP, and coding agents with identical `explain` parsing, `pgx/v5` execution, and plan history.
- Joe needs no separate clone-management client or duplicate database config.
- `dblab-server` tests cover Joe sessions, SQL building, formatting, and ownership checks in one repository build.

Costs:

- `dblab-server` now owns in-memory Joe session and history state (bounded by `maxSessions` and `maxHistoryBytes`), so restarts clear active Joe sessions until persistent storage is added if needed.
- The thin Slack proxy still needs a small HTTP client update to talk to `/api/v5/joe/*`.

## Open decisions for Artyom and team review

1. **Proxy credential scope**: should the thin Slack Joe proxy reuse the shared verification token + `X-Forwarded-User-Email` (matching Console today), or should we add a dedicated non-admin proxy token with HMAC-signed `X-DBLab-User` headers?
2. **Error code alignment**: a clone denial is `ErrCodeForbidden` (403) on every route, Joe included. `checkSessionOwnership` still returns `ErrCodeUnauthorized` (401) for another user's session. Should session denials move to 403 as well?
3. **`exec` gating**: should `POST /joe/exec` obey a separate per-role or governance flag (for example, read-only Joe sessions that allow `explain`/`plan` but block `exec`)?
4. **Standalone `engine/joe` retirement**: confirm the release window for removing the legacy `engine/joe` binary once the thin Slack proxy switches to `/api/v5/joe/*`.
