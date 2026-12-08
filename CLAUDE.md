# CLAUDE.md

@AGENTS.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Architecture Overview
### Core Components
1. **Backend code** (`engine/`)
   1.1. **Entry Points** (`cmd/`)
2. **Frontend code** (`ui/`)

### Notable patterns
- **Source-detection logic** lives in `engine/internal/retrieval/probe/`. The `Propose` orchestrator returns a structured `ProposedConfig` consumed by both the `/admin/probe-source` HTTP handler and the `dblab local-install` CLI (`engine/cmd/cli/commands/localinstall/`). Extend probe rules there, not in `tools/db/pg.go`.
- **Config projection** (`engine/pkg/models/configuration.go` + `engine/pkg/util/projection/`) walks only top-level struct fields with single flat `proj:"..."` paths — no recursion into nested structs. The `RetrievalMode` field on `ConfigProjection` carries no `proj:` tag because it's a synthetic field injected by `projectedAdminConfig` after `StoreJSON`; the request-side dispatcher reads it directly from the incoming JSON map. A projection field for a key that is **not pre-seeded** in the config scaffold (e.g. `connectionString`) needs the `,createKey` tag — `projection.Set` silently skips a missing leaf without it.
- **Mode-aware config writes**: `applyProjectedAdminConfig` dispatches on the synthetic `retrievalMode`, and `guardModeFields` enforces a per-mode allow-list of populated fields so logical-only fields cannot leak into a physical config (and vice-versa).
- **Source connection-string passthrough**: when `logicalDump.options.source.connectionString` is set it wins over the discrete `connection.*` fields. `logical/connstring.go` (`withDatabase`, `sourcePgxConfig`) preserves every libpq option (sslmode, connect_timeout, …) end-to-end into `pg_dump` (`-d <conninfo>`) and the engine's own pgx connections to the **source** (`connectSource`, used by `getDBList` and `sourceVersionHint`, and `dbSourceActivity`). The password is always injected separately — never embedded in the string. Restore paths target the local container and must never receive it. `connection.sslmode`/`sslrootcert` apply only without `connectionString` (`connectionString` together with `connection.sslmode` or `connection.sslrootcert` is a config error); then `discreteConnInfo` builds the one password-free conninfo for `pg_dump -d` and pgx, and RDS IAM uses `verify-full` with the RDS bundle, read from the engine container or else from the dump container. RDS IAM with `connectionString` generates the token only when the string sets `sslmode=verify-full` and every pgx TLS config checks the host name (`connectionStringVerifiesHost`). The gate must hold for the exact string that each `pg_dump` gets, for every database name, so it accepts only plain strings and does not copy more of libpq: `connStringSSLMode` reads sslmode as libpq does; a URI must match `isPlainURI` (no password, one TCP host name, each query key once, no `host`, `hostaddr` or `dbname` key); a keyword string must match `isPlainKeywordString` (no empty unquoted value, no backslash, one plain `host` name). The gate does not check `sslrootcert`. The error text (`unverifiedConnStrError`) gives the full rules for each form. `warnIfSourceUnverified` does not use these rules except `takesAppendedDatabase`: a keyword string outside `plainKeywordString` that ends in `=` or `\` counts as unverified, besides the sslmode and pgx TLS checks. `ReportActivity` skips the source until `setupConnectionOptions` publishes the connection.
- **Clone major upgrade** (`engine/internal/{provision,cloning,srv}/upgrade.go` + `scripts/pg_upgrade_clone.sh` + `Dockerfile.pg-upgrade`): `pg_upgrade --link` converts a clone's data directory in place. Four invariants hold the design together:
  - **`FATAL` is a data-destroying status.** `filterRunningClones` (`cloning/storage.go`) drops any wrapper whose status is `FATAL` *or* whose container is not running, and `cleanupInvalidClones` then destroys its dataset. So a running clone must never be marked `FATAL`; failures that leave the clone up use `StatusWarning`. Anything that has to survive a restart must also be persisted with `SaveClonesState()` — `UpdateCloneStatus` only mutates memory.
  - **Recovery is decided from the data directory, not from a breadcrumb — and only a positive marker proves completion.** Every passive marker in the directory is already in place *before* the transfer begins: a target-major `PG_VERSION` in `data_new` is written by the script's `initdb`, and `pg_upgrade` renames `global/pg_control` away when linking **starts**, not when it finishes (see "Reverting to old cluster" in the `pg_upgrade` docs). So a run killed part-way through the transfer is indistinguishable from a finished one by those facts alone. The script therefore writes `data_new/.dblab_upgrade_done` once `pg_upgrade` has returned 0, and `classifyOutcome` promotes only on a completed swap or on that marker (`ConversionDone`); everything else with a disabled old cluster is a `recoveryReprovision`. Treating the `pg_control` rename as proof of completion would promote a partially linked cluster, report success, and then delete the old directory holding the only copy of whatever had not been linked yet. The marker is removed once the swap is promoted, so it can never vouch for a later upgrade. Exit codes are carried into the status message by `describeExitCode` and never classify anything. `Base.RecoverInterruptedUpgrades` runs from `Run` *before* `filterRunningClones` for the same reason as the first invariant, and a missing `upgrade/state.json` means there is nothing in flight (`UpgradeUnchanged`), never a failure.
  - **The target major is the instance's, not the caller's.** `Dockerfile.pg-upgrade` takes `PG_MAJOR` from its base image, so one configured `provision.pgUpgradeImage` means exactly one reachable target; there is nothing for an API field to choose. `Provisioner.UpgradeTargetVersion` derives it — `probe.MajorFromImage` off the tag, falling back to `PG_MAJOR` in the image config (`docker.ImagePGMajor`) for a tag outside the release grammar, cached under the image it came from so a `Reload` that repoints `pgUpgradeImage` cannot be answered from the old entry. Only released images carry a bare-major tag (CI publishes `pg-upgrade:17-<branch>`), so `ResolveUpgradeTarget` fetches the image in the background from `main.go` and on `Reload`; without it the feature would sit unavailable on every non-released instance. `Server.cloneUpgradeStatus` advertises the result as `cloneUpgrade` on `/status` so clients display the version instead of asking for one, and `verifyUpgradeImageMajor` re-reads the image before the clone goes down — a tag only claims a major while the image states one — which also refreshes the cache. An inspect **error** there fails the upgrade rather than passing the guard: `docker.ImagePGMajor` returns `(0, nil)` only for an image that genuinely declares no `PG_MAJOR`.
  - **The engine owns every directory operation inside the clone directory.** It belongs to the engine OS user while the upgrade container runs as the data-directory owner (resolved by stat'ing it, not assumed — the image entrypoint gosu-chowns PGDATA to uid 999 while `zfs.go` chowns the dataset to `user.Current()`). The container therefore cannot create `data_new` or rename anything; the engine pre-creates the empty target, chowns it plus the `upgrade/` working area, and performs the swap itself.
- **ZFS commands** (`engine/internal/zfscmd/`, #828): new `zfs` calls go through `zfscmd.Client`, never through `Runner.Run` with a command string. It passes an argument vector (no shell, so no quoting and no `grep`/`head` pipelines), always reads with `-H -p`, fails the whole result on a line of unexpected shape instead of skipping it, and maps stderr to `zfscmd.Err*` values under `LC_ALL=C`. Read values with `Record.Value`/`Property.Value` (empty when zfs prints `-`), never with `strings.Trim(v, "-")`. Reading a column the listing did not request is an error, not an empty value; to fill a structure from several columns use `record.Reader()` and check `Err()` once after the last read. `zfs.NewFSManager`, `pool.NewManager` and `pool.NewPoolManager` take a `runners.CommandRunner` (shell lines and argument vectors); the shell side is used only for the `chown` commands. Retention cleanup lists snapshots and picks victims in Go (`selectExpiredSnapshots`, pure and table-tested): the newest N candidates are kept first and busy snapshots are removed from the rest, so a busy snapshot never shifts the window. `internal/pull`, `srv/pull.go`, `cloning.ProbeBlockCloning`, `governance.ZFSProperties` and `local.Watchdog` use the client too: `Send`/`Receive` stream without buffering, `Holds` lists holds, `PoolGet` runs `zpool get`. The watchdog reaches zfs on the host or in the Colima VM through `hostCommands`, which passes `LC_ALL=C` with `env` placed outside `sudo`; `local.ExecRunner` returns stdout alone on success so warnings never reach a parser. Shared pieces: `zfscmd.IsDatasetName`/`IsSnapshotName`/`IsBookmarkName` are the only validators of full dataset, snapshot and bookmark names (narrower checks such as `checkpointDatasetRe` and `validPoolNameRe` sit next to their callers), and the comma-separated set properties (`dle:branch`, `dle:child`, `dle:root`) are split and joined only with the `branching.*PropertySet` helpers. A test fake that answers `zfs get` must print the four columns `name,property,value,source`. For one property of one dataset (`GetValue`) zfs prints a row with `-` even when it is unset, so "no output" is an error there, not "unset"; a `Get` filtered by source (`-s local`) legitimately returns no rows. The `chown` lines go through `shellCommand` (`bash -c '...'`): with `provision.useSudo` the runner puts `sudo` in front of the line, and `sudo` cannot run a bare `if`. A negative retention limit destroys nothing.
- **Clone checkpoints** (`engine/internal/{provision/thinclones/zfs,provision,cloning,srv}/checkpoint.go`): a checkpoint is a ZFS snapshot `<clone dataset>@cp_<name>` of the revision dataset the clone runs on, created in one `zfs snapshot -o dle:checkpoint=true ...` command so it never exists without its metadata; the message is base64-encoded so it stays a one-line value, and names must match `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`, a subset of what ZFS accepts in a snapshot name. `IsCheckpointSnapshot` keeps them out of `getSnapshots`, `getRepo` and `CleanupSnapshots`, so they are never clone sources or retention victims. Rewind runs `CheckRewind` before the clone goes down (it refuses when a newer non-checkpoint snapshot, e.g. a commit, would be lost to `zfs rollback -r`), keeps the port reserved and restarts on the same port, image and extra config, so the DSN is unchanged. A failure after the stop ends in `StatusWarning`, never `FATAL` (first upgrade invariant). Checkpoint operations of one clone are serialized by `Base.lockCheckpoints`.
- **Clone diff** (`engine/internal/diff/` + `engine/internal/srv/diff.go`, `POST /diff`): `Introspect` reads one clone's catalog into a `SchemaSnapshot`; `DiffSchemas`, `GenerateMigrationSQL`, `DetectPostgRESTBreaking` and `ComputeDataDeltas` are pure and unit-tested. `Introspect` empties `search_path` first so every `pg_get_*def` comes back schema-qualified. The migration only works if those definitions are qualified. Catalog columns that only exist on some majors (`attidentity`, `attgenerated`, `prokind`, `proisagg`) are read through `to_jsonb(row) ->> 'col'` to keep older servers working. `schema_integration_test.go` (`-tags integration`; a PostgreSQL 17 container, or the server in `DIFF_TEST_DSN`) applies the generated migration twice and checks that the schemas then match.
- **v5 API contract** (`engine/internal/srv/v5/` + `engine/internal/srv/v5_routes.go` + `engine/api/openapi-v5.yaml`): everything under `/api/v5` answers with one envelope (`ok`, `requestId`, `exitCode`, `data`, `error`, `meta`); exit codes are `0` ok, `1` engine failure, `2` validation or compatibility, `3` human action required, `4` policy or failed check. Three things hold it together:
  - **A v5 handler returns data or an error and never writes the response** (`v5.HandlerFunc`, registered with `API.Handle` inside `registerV5API`). Use `v5.Decode` for bodies (strict: unknown fields fail) and `v5.CheckFailed(message, evidence)` for a check that ran and did not pass — the evidence travels as `data` next to `error`.
  - **Root routes are bridged, not rewritten.** `v5.Mount` snapshots the routes registered on the root router before it and serves each of them under `/api/v5` through a translator that wraps the 4.x response. So `registerV5API` must stay after the API routes and before `attachAPI`/`attachSwaggerUI` in `newRouter`; a route registered later is not bridged.
  - **The contract is checked, not declared.** The feature catalog in `v5/capabilities.go`, the OpenAPI file and the router must name the same endpoints: `TestCatalog_MatchesOpenAPISpec` and `TestV5API_CapabilitiesCoverEveryRootRoute` fail otherwise. A new route therefore needs a catalog entry and an OpenAPI operation with `x-dblab-feature`. `GET /api/v5/capabilities` reports availability by asking the router, never from a flag. Domain terms: `CONTEXT.md`; decisions: `docs/adr/`.
- **Joe sessions and session clones** (`engine/internal/joe/{store,session_clones}.go`, `engine/internal/srv/joe_clones.go`): sessions live in `meta/joe_sessions.json`, written on every create, update and delete under `s.mu` (a failed write rolls the change back and answers 500); command activity is flushed only by the next change and `Server.Shutdown`. Load runs after `cloningSvc.Run` and drops sessions whose clone is gone. `POST /joe/sessions` without `clone_id` and `PATCH {branch}` without `clone_id` make the server create a clone through `provisionClone` (the one path of `POST /clone`: billing, validation, owner binding, governance) and wait for it. Two invariants: the clone ID is recorded in the file's `session_clones` **before** the clone is created, and a session clone that no session uses is destroyed (`CloneDiscarder`, called outside `s.mu` because destroying a clone calls back into `ForgetClone` through `Server.onCloneDestroyed`). So a crash at any point leaves the next start a recorded, unused clone to destroy (`RestoreReport.Unused` → `destroySessionClone`), never an orphan. A clone in `CREATING` is never destroyed at runtime: `DestroyClone` would drop it from the map while creation goes on and leaves its dataset and container behind. The decision that a session clone is unused and its `discarding` mark are taken in one critical section (`releaseLocked`), and attaching re-reads the clone's status under `s.mu` (`refuseUnattachableLocked`, through `cloning.Base.CloneStatus`, which makes no pool call) and refuses a marked clone and one that is `CREATING`, `DELETING` or `FATAL`, so no session is bound to a clone that is about to go away. A mark turns into "started" once the discarder returns, and the discarder returns nil only when the clone is gone or `DELETING`, so a started mark on a clone that left `DELETING` belongs to a failed destruction and is dropped; server-side cleanup of a clone it created goes through `DiscardUnusedSessionClone`, never straight to the discarder. `destroyPreChecks` refuses a clone whose destruction runs, so a second destroy never frees its port or decrements its snapshot's clone count twice. It reads the in-memory `CloneWrapper.destroying`, not the `DELETING` status: the saved state keeps that status across a restart, and a clone restored with it must stay destroyable. `ResetClone` refuses on the same flag, and a destruction that ends without removing the clone clears it (`abandonDestroy`). A sessions file that cannot be read is never moved or written (the run keeps sessions in memory); only one that cannot be decoded is set aside. `util.WriteFileAtomic` wraps a failure after the rename in `util.ErrNotDurable`; `saveLocked` keeps the change then, because the file already holds it. `AddSessionClone` refuses in that case, and always in a service whose file `RestoreSessions` could not take over (`storeErr`): a session clone is never created on a record a restart or crash can lose.
- **Engine-side image resolution**: `probe/registry.go` resolves a glibc-aware docker image by querying the live registries (Docker Hub for the generic image, GitLab for managed-provider SE images) with a per-repo TTL cache and a `go:embed` offline snapshot (`images_fallback.json`). Resolution never hard-fails or hangs: fresh cache → live fetch (bounded) → last good cache → embedded snapshot → provider default `<repo>:<major>`. Tag selection (`imageselect.go`) is pure and unit-tested; the `Registry` is built once on `Server`.

## Testing Before Pushing

**Always run tests before pushing.** If tests fail, do not push. Fix the failing tests first. Only skip this if the user explicitly says to ignore test failures.

## Build/Test/Lint Commands
- Build all components: `cd engine && make build`
- Lint code: `cd engine && make run-lint`
- Run unit tests: `cd engine && make test`
- Run integration tests: `cd engine && make test-ci-integration`
- Run a specific test: `cd engine && GO111MODULE=on go test -v ./path/to/package -run TestName`
- Run UI: `cd ui && pnpm start:ce` (Community Edition) or `pnpm start:platform`

## Code Style Guidelines
- Go code follows "Effective Go" and "Go Code Review Comments" guidelines
- Use present tense and imperative mood in commit messages
- Limit first commit line to 72 characters
- All Git commits must be signed
- Format Go code with `cd engine && make fmt`
- Use error handling with pkg/errors
- Follow standard Go import ordering
- Group similar functions together
- Error messages should be descriptive and actionable
- UI uses pnpm for package management

## Important Backend Workflow Notes

- Always run tests, linter and normalize comments BEFORE committing anything
- Run formatting, code generation, linting and testing on completion
- Never commit without running completion sequence
- Run tests and linter after making significant changes to verify functionality
- IMPORTANT: Never put into commit message any mention of Claude or Claude Code
- IMPORTANT: Never include "Test plan" sections in PR descriptions
- Do not add comments that describe changes, progress, or historical modifications
- Comments should only describe the current state and purpose of the code, not its history or evolution
- After important functionality added, update README.md accordingly
- When merging master changes to an active branch, make sure both branches are pulled and up to date first
- Don't leave commented out code in place
- Avoid multi-level nesting
- Avoid multi-level ifs, never use else if
- Never use goto
- Avoid else branches if possible
- Write tests in compact form by fitting struct fields to a single line (up to 130 characters)
- Before any significant refactoring, ensure all tests pass and consider creating a new branch
- When refactoring, editing, or fixing failed tests:
    - Do not redesign fundamental parts of the code architecture
    - If unable to fix an issue with the current approach, report the problem and ask for guidance
    - Focus on minimal changes to address the specific issue at hand
    - Preserve the existing patterns and conventions of the codebase

## Backend Code Style Guidelines

### Import Organization
- Organize imports in the following order:
    1. Standard library packages first (e.g., "fmt", "context")
    2. A blank line separator
    3. Third-party packages
    4. A blank line separator
    5. Project imports (e.g., "gitlab.com/postgres-ai/database-lab/v3/pkg/*")
- Example:
  ```go
  import (
      "context"
      "fmt"
      "net/http"

      "github.com/docker/docker/api/types"
      "github.com/gorilla/mux"

      "gitlab.com/postgres-ai/database-lab/v3/pkg/util/branching"
  )
  ```

### Error Handling
- Return errors to the caller rather than using panics
- Use descriptive error messages that help with debugging
- Use error wrapping: `fmt.Errorf("failed to process request: %w", err)`
- Check errors immediately after function calls
- Return early when possible to avoid deep nesting

### Variable Naming
- Use descriptive camelCase names for variables and functions
- Good: `notFoundHandler`, `requestContext`, `userID`
- Bad: `not_found_handler`, `x`, `temp1`
- Be consistent with abbreviations (e.g., `httpClient` not `HTTPClient`)
- Local scope variables can be short (e.g., "lmt" instead of "orderLimit")
- Use constants for magic numbers and strings
- Use meaningful names for constants and enums

### Function Parameters
- Group related parameters together logically
- Use descriptive parameter names that indicate their purpose
- Consider using parameter structs for functions with many (4+) parameters
- If function returns 3 or more results, consider wrapping in Result/Response struct
- If function accepts 3 or more input parameters, consider wrapping in Request/Input struct (but never add context to struct)

### Documentation
- All exported functions, types, and methods must have clear godoc comments
- Begin comments with the name of the element being documented
- Include usage examples for complex functions
- Document any non-obvious behavior or edge cases
- All comments should be lowercase, except for godoc public functions and methods
- IMPORTANT: all comments except godoc comments must be lowercase, test messages must be lowercase, log messages must be lowercase

### Code Structure
- Keep code modular with focused responsibilities
- Limit file sizes to 300-500 lines when possible
- Group related functionality in the same package
- Use interfaces to define behavior and enable mocking for tests
- Keep code minimal and avoid unnecessary complexity
- Don't keep old functions for imaginary compatibility
- Interfaces should be defined on the consumer side (idiomatic Go)
- Aim to pass interfaces but return concrete types when possible
- Consider nested functions when they simplify complex functions

### Code Layout
- Keep cyclomatic complexity under 30
- Function size preferences:
    - Aim for functions around 50-60 lines when possible
    - Don't break down functions too small as it can reduce readability
    - Maintain focus on a single responsibility per function
- Keep lines under 130 characters when possible
- Avoid if-else chains and nested conditionals:
    - Never use long if-else-if chains; use switch statements instead
    - Prefer early returns to reduce nesting depth
    - Extract complex conditions into separate boolean functions or variables
    - Use context structs or functional options instead of multiple boolean flags

### Testing
- Write thorough tests with descriptive names (e.g., `TestRouter_HandlesMiddlewareCorrectly`)
- Prefer subtests or table-based tests, using Testify
- Use table-driven tests for testing multiple cases with the same logic
- Test both success and error scenarios
- Mock external dependencies to ensure unit tests are isolated and fast
- Aim for at least 80% code coverage
- Keep tests compact but readable
- If test has too many subtests, consider splitting it to multiple tests
- Never disable tests without a good reason and approval
- Important: Never update code with special conditions to just pass tests
- Don't create new test files if one already exists matching the source file name
- Add new tests to existing test files following the same naming and structuring conventions
- Don't add comments before subtests, t.Run("description") already communicates what test case is doing
- Never use godoc-style comments for test functions
