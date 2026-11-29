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
| `8.v5_migration_loop.sh` | DBLab 5 Slice 1: checkpoints/rewind, diff, verify-migration, Joe, SIGKILL mid-rewind and racing a checkpoint create; PostgreSQL 17 and 18 only, reports a skip for other versions | `.bash-test-base` |
| `9.v5_logical_cdc.sh` | continuous `pgoutput` CDC with unified masking, partitions, DDL, and restart recovery | `.bash-test-base` |
| `10.v5_pull_push.sh` | DBLab 5 ZFS pull/push: manifest/stream, full and incremental receive, native OpenZFS resume token + `POST /pull/abort-receive`, `dle:received` `postgresql.auto.conf` cleanup, replication-stream refusal (also wrapped in an `-I` package), `dle:received` carried into a branch, and `requireMaskedForPull` rejection of self-declared headers; PostgreSQL 17 and 18 only | `.bash-test-base` |
| `11.v5_supabase_isolation.sh` | DBLab 5 `piiIsolated` zero-egress Docker network isolation, persistence across checkpoint rewind, clone reset, and engine restart, and clean stack teardown; PostgreSQL 17 and 18 only | `.bash-test-base` |

The helpers are shared: `_prerequisites.ubuntu.sh` installs Docker, ZFS and the CLI tools,
`_zfs.file.sh` creates a file-backed pool, and `_cleanup.sh` tears containers, datasets and source
data down.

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
