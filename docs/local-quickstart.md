# Local quickstart (macOS and Ubuntu)

Run DBLab 5 locally on macOS (Apple Silicon or Intel) or Ubuntu 22.04/24.04 with one command and no Postgres.ai Cloud account.

## Start locally

Start with an empty PostgreSQL 18 cluster:

```bash
./engine/scripts/local/dblab-local.sh up
```

Start from a local `pg_dump` file or directory:

```bash
./engine/scripts/local/dblab-local.sh up --from pg_dump:/path/to/app.dump --pg-version 18
```

Start from a live source database using a connection string:

```bash
./engine/scripts/local/dblab-local.sh up \
  --from "dsn:postgresql://readonly:secret@db.internal:5432/app?sslmode=require" \
  --pg-version 17
```

Start with Supabase Postgres (`supabase_admin` superuser):

```bash
./engine/scripts/local/dblab-local.sh up --supabase
```

The command bootstraps OpenZFS, writes `~/.dblab/local/server.yml` (mode `0600`), enables the embedded UI, disables Cloud telemetry, creates an initial `@initial_data` snapshot for `empty` and `pg_dump` modes, and starts `dblab-server`. For `--from dsn:...`, passwords embedded in `user:pass@`, `?password=...`/`&password=...`, or keyword `password=...` are stripped from `connectionString` and passed via the `PGPASSWORD` environment variable rather than written to `server.yml`.

Default local endpoints:

- API: `http://127.0.0.1:2345`
- Embedded UI: `http://127.0.0.1:2346`
- Clone ports: `6000-6099`

## Go helper CLI (`dblab-local`)

Build the local helper binary to wire `engine/internal/local` into `dblab-local.sh` (which automatically invokes it when built):

```bash
cd engine && go build -o bin/dblab-local ./cmd/dblab-local
```

Supported subcommands:

- `dblab-local gen-config`: generate schema-valid `server.yml` with DSN password stripping
- `dblab-local watchdog-check`: check or recover ZFS pool, dataset mounts, and `rshared` propagation
- `dblab-local ttl-sweep`: sweep idle agent-managed clones via the local DBLab API

## macOS (Apple Silicon and Intel)

Install Colima and the Docker CLI first:

```bash
brew install colima docker
```

When you run `dblab-local.sh up` on macOS, it starts a Colima `vz` VM (profile `dblab`) and sets up an auto-expanding sparse ZFS pool (`dblab_pool`, default max size `64G`) with `autoexpand=on`, `feature@block_cloning=enabled` when supported, and `rshared` propagation on `/var/lib/dblab`.

If you prefer Lima directly, use the version-pinned template:

```bash
limactl start --name=dblab engine/scripts/local/lima-dblab-zfs.yaml
```

Both paths install `dblab-zfs-watchdog.service` inside the VM. After macOS sleep/wake, the watchdog checks for clock jumps, re-attaches the loop device if needed, re-imports `dblab_pool`, remounts datasets, and restores `rshared` propagation.

## Ubuntu 22.04 and 24.04

To bootstrap only the ZFS pool and pull multi-arch images (`linux/arm64` or `linux/amd64`):

```bash
./engine/scripts/local/ubuntu-zfs-setup.sh --pool-size 64G --pg-version 18
```

To use a dedicated block device instead of a sparse image:

```bash
./engine/scripts/local/ubuntu-zfs-setup.sh --device /dev/nvme1n1 --pg-version 18
```

## Parallel coding agents and idle TTL cleanup

Multiple coding agents can share one local snapshot without colliding on data or ports. Set the idle timeout during startup:

```bash
./engine/scripts/local/dblab-local.sh up --max-idle-minutes 30 --pool-size 64G
```

Each agent should create its own clone from the shared snapshot. In Go (`engine/internal/local`), `AgentCloneManager` enforces per-agent clone naming (`agent-<agent>-<task>-<seq>`), isolation labels (`dblab.local/managed`, `dblab.local/agent`, `dblab.local/task`, `dblab.local/snapshot`), a parallel clone cap, and automatic idle TTL sweeping that skips active or protected clones.

## Day-to-day commands

Check pool health, mount propagation, and running containers:

```bash
./engine/scripts/local/dblab-local.sh status
./engine/scripts/local/dblab-local.sh doctor
```

Preview the generated `server.yml` without modifying anything:

```bash
./engine/scripts/local/dblab-local.sh up --from empty --dry-run
```

Stop containers or reset local state:

```bash
./engine/scripts/local/dblab-local.sh down
./engine/scripts/local/dblab-local.sh reset --force
```

`reset --force` destroys the ZFS pool only when the local setup created it. A pool with the same
name that was already on the host, such as the pool of a DBLab server, is left in place, and the
command prints how to remove it by hand.
