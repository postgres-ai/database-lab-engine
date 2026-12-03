# End-to-end test scripts

Each script provisions a ZFS pool, starts `dblab-server` from a built image, drives it through the
CLI or the HTTP API, and cleans up after itself. They run on the `dle-e2e` shell runners in the `e2e` stage of
`engine/.gitlab-ci.yml` — on merge requests, on `master`, and on `v*` tags, which must pass the full
matrix before any publish job runs.

The scripts share host-wide state: the `test_dblab_pool` pool, fixed container names and ports,
`~/.dblab/engine/meta`, and a cleanup that removes every container labeled `dblab_test`. Two runs
on one host destroy each other, so the `dle-e2e` runner on each host is configured with `limit = 1`.

| Script | Retrieval mode | Run by |
|---|---|---|
| `1.synthetic.sh` | synthetic data | `.bash-test-base` |
| `2.logical_generic.sh` | logical dump/restore from a local source | `.bash-test-base` |
| `4.physical_basebackup.sh` | physical restore via `pg_basebackup` | `.bash-test-base` |
| `6.clone_upgrade.sh` | clone major-version upgrade | `.bash-test-base` |
| `7.gitlab_42_compat.sh` | DBLab 4.2 API/CLI compatibility checks on DBLab 5 | `.bash-test-base` |
| `8.v5_migration_loop.sh` | DBLab 5 Slice 1: checkpoints/rewind, diff, verify-migration (lock duration, DELETE without WHERE, concurrent 409), Joe (statement timeout set to 5s), SIGKILL mid-rewind and racing a checkpoint create; PostgreSQL 17 and 18 only, reports a skip for other versions | `.bash-test-base` |
| `9.v5_logical_cdc.sh` | continuous `pgoutput` CDC with unified masking, partitions, DDL, and restart recovery | `.bash-test-base` |
| `10.v5_pull_push.sh` | DBLab 5 ZFS pull/push: manifest/stream, full and incremental receive, native OpenZFS resume token + `POST /pull/abort-receive`, `dle:received` `postgresql.auto.conf` cleanup, replication-stream refusal (also wrapped in an `-I` package), `dle:received` carried into a branch, and `requireMaskedForPull` rejection of self-declared headers; PostgreSQL 17 and 18 only | `.bash-test-base` |
| `11.v5_supabase_isolation.sh` | DBLab 5 `piiIsolated` zero-egress Docker network isolation, persistence across checkpoint rewind, clone reset, and engine restart, and clean stack teardown; PostgreSQL 17 and 18 only | `.bash-test-base` |
| `12.v42_upgrade.sh` | 4.2.2 to DBLab 5 upgrade: a v5 engine started over 4.2.2 state and config keeps every clone, snapshot and branch, destroys nothing, and keeps working; PostgreSQL 17 and 18 only | `.bash-test-base` |

The helpers are shared: `_prerequisites.ubuntu.sh` installs Docker, ZFS and the CLI tools,
`_zfs.file.sh` creates a file-backed pool, and `_cleanup.sh` tears containers, datasets and source
data down.

## The 4.2 upgrade test

`12.v42_upgrade.sh` pulls `postgresai/dblab-server:4.2.2`, pinned to the digest of that tag, from Docker Hub and fetches the 4.2.2 example config from the `v4.2.2` tag, so it needs network access to both. The DBLab 5 image is `registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}`, where `TAG` defaults to `CI_COMMIT_REF_SLUG`, as in `1.synthetic.sh`. The engine port and the clone port range come from `DLE_SERVER_PORT` and `DLE_PORT_POOL_FROM`/`DLE_PORT_POOL_TO`, which the other scripts use too. The refresh timetable is set to fire once a year, at a time 24 hours before the run, so no refresh can start during the test and destroy snapshots that phase 3 has made unused. The config keeps a real schedule, so `/status` still reports `retrieving.nextRefresh`. The script runs in three phases:

1. Build, restart and record on 4.2.2. The script starts the 4.2.2 engine, builds clones, branches and snapshots through the 4.2 HTTP API, and records the API responses, the ZFS dataset and property listing, and the identity of each clone container. It then turns on `retrieval.refresh.skipStartRefresh`, restarts 4.2.2 once, and records again. The difference between the two recordings is what a 4.2.2 restart changes on its own, and it seeds the list of volatile values.
2. Switch and compare. Only the engine container is replaced: the DBLab 5 image starts on the same mounts and the same `server.yml`, and the clone containers keep running. The script compares the new recording with the post-restart 4.2.2 one, checks that the ZFS listing is identical and that every clone container keeps its ID and start time, checks that each clone answers on the connection string 4.2.2 returned and holds its own rows, and checks that `GET /api/v5/clones` lists the four clones.
3. Operate on v5 and restart. The script resets, snapshots, branches, creates and destroys clones, checks that nothing besides the destroyed clone left the ZFS listing, and checks that a protected clone and a protected snapshot cannot be deleted. It then restarts the v5 engine and compares against the pre-restart v5 recording. Protected snapshots and branches with a scheduled deletion must survive.

Every engine stop uses `docker stop --time 60`, which is above the engine's built-in 30-second shutdown timeout, and the engine container must exit with code 0. Otherwise the engine might not have saved its clone sessions, and the test fails.

The comparison rule lives in `_compare_42.jq`: every key in the 4.2 response must exist in v5 with the same JSON type, stable values must match exactly, volatile values are compared by type only, and a key that exists only in v5 fails unless it is on an allowlist with a recorded reason. Each `value` and `type` line shows the old and the new value or type. Each volatile entry states the mechanism that makes the value change, naming the engine code where there is one. The restart comparison uses the same list without `engine.version`. The helper and the bash side of the verdict are self-tested at the start of every run, and a wrong verdict stops the script.

The script runs for the majors in `V42_UPGRADE_MAJORS` (default `17 18`) and reports `V42_UPGRADE_RESULT: skipped-version-not-supported` for the others. With `V42_UPGRADE_REQUIRED=true`, such a skip fails instead. A run prints `V42_UPGRADE_RESULT: executed postgres=<major>` after all phases pass. Jobs with `V5_MIGRATION_LOOP_REQUIRED=true` fail when `v42_upgrade.log` lacks `V42_UPGRADE_RESULT: executed`. Recordings are written to `v42_upgrade_out/` in the job's working directory.

## The gaps at 3 and 5

`3.physical_walg.sh` and `5.logical_rds.sh` were never invoked by any job. Both need infrastructure
CI does not have — a WAL-G archive with an existing base backup, and a live RDS instance with IAM
authentication — so they were replaced with manual runbooks rather than left to rot:

- [`docs/runbooks/manual-e2e-physical-walg.md`](../../docs/runbooks/manual-e2e-physical-walg.md)
- [`docs/runbooks/manual-e2e-logical-rds.md`](../../docs/runbooks/manual-e2e-logical-rds.md)

The numbering of the remaining scripts is left alone so existing pipeline logs and job output stay
searchable.

## Source data directories

`2.logical_generic.sh` and `4.physical_basebackup.sh` build a fresh source cluster on every run
under `${DLE_TEST_DATA_DIR:-/var/lib/dle_test}/<script>`, and `_cleanup.sh` removes that tree
before and after every job. The cluster is deliberately not reused across jobs: loading pgbench
takes seconds, while a kept directory inherits whatever an interrupted run or the host's cleanup
policy did to it. The default is on disk rather than under `/tmp`, which on Ubuntu >= 25.04 is a
tmpfs sized at half of RAM (#781). Override `DLE_TEST_DATA_DIR` to put the data elsewhere; only the
`<script>` subdirectories under it are removed.
