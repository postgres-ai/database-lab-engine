# End-to-end test scripts

Each script provisions a ZFS pool, starts `dblab-server` from a built image, drives it through the
CLI, and cleans up after itself. Upstream they run on the `dle-e2e` shell runners in the `e2e` stage of
`engine/.gitlab-ci.yml` — on merge requests, on `master`, and on `v*` tags, which must pass the full
matrix before any publish job runs.

The fork pipeline runs Go integration with its own Docker daemon. A maintainer
runs the ZFS matrix separately for fork MRs as described below.

The scripts share host-wide state: the `test_dblab_pool` pool, fixed container names and ports,
`~/.dblab/engine/meta`, and a cleanup that removes every container labeled `dblab_test`. Two runs
on one host destroy each other, so the `dle-e2e` runner on each host is configured with `limit = 1`.

| Script | Retrieval mode | Run by |
|---|---|---|
| `1.synthetic.sh` | synthetic data | `.bash-test-base` |
| `2.logical_generic.sh` | logical dump/restore from a local source | `.bash-test-base` |
| `4.physical_basebackup.sh` | physical restore via `pg_basebackup` | `.bash-test-base` |
| `6.clone_upgrade.sh` | clone major-version upgrade | `.bash-test-base` |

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

## Fork verification

Maintainers run the ZFS tests separately for fork MRs. The fork pipeline can
pass without ZFS, and GitLab does not enforce the separate result at merge time.
Wait for the fork pipeline to pass and review the commit, including CI,
Makefiles, Dockerfiles and tests. The fork author controls the fork pipeline.
If a maintainer pushes to the fork branch and image pushes fail with
`denied: access forbidden`, have the fork owner start a new pipeline for
the same commit from the MR's **Pipelines** tab.

1. In the upstream project, go to **Build → Pipelines**,
   open [New pipeline](https://gitlab.com/postgres-ai/database-lab/-/pipelines/new?ref=master)
   and select `master`. Avoid links supplied by a fork or its MR. They can prefill
   variables such as `BASH_ENV` that run code on the controller before any checks.
2. Under **Inputs**, enter `<MR number>@<full reviewed SHA>` in **fork_verify**.
   Use the number without `!` and all 40 lowercase hex digits. The fork's
   `empty-job` log prints the value for copying. Compare it with the reviewed
   commit in GitLab. Leave **Variables** empty and select **New pipeline**.
   Leaving **fork_verify** empty starts a regular pipeline. If you enter
   `fork_verify` or `FORK_VERIFY` under **Variables** instead, GitLab blocks
   pipeline creation. Clear that variable and use **Inputs**.
3. Open `ZFS verification !<MR number>@<SHA>`. Its only jobs are
   `verify-fork-zfs-17` and `verify-fork-zfs-18`. Wait for both to pass.
   Before merging, check that the final `ZFS passed` line in each job log
   matches the MR number and current head SHA. A push requires fresh review
   and a new pipeline.

Each job uses its GitLab job token to check the open MR, source and target projects,
head commit and successful fork MR pipeline before and after the ZFS tests.
The test host fetches the upstream MR head ref and rejects any SHA mismatch before
checkout. It builds the binaries and Docker images locally, uses the upstream test
scripts, and never pushes images. The PostgreSQL 17 job must complete the 17→18 upgrade.
Same-project MRs keep the normal automatic jobs and do not use this workflow.

### Runner setup

- Keep `master` protected with merge and push restricted to Maintainers. Keep
  parent pipelines for forks disabled. Verification uses a pipeline input and
  works with pipeline variables disabled.
- An existing trusted shell runner can serve as the controller if it is protected,
  locked to this project and runs only trusted jobs. Give it the `dle-fork-zfs`
  tag and disable untagged jobs. The controller checks out protected `master`
  and needs Bash, Git, curl, jq and OpenSSH. Keep upstream credentials and SSH
  keys on the controller. Only the separate ZFS host runs the candidate.
- Point the controller's SSH alias `dle-fork-host` at an existing ZFS test machine.
  Pin its host key, configure a dedicated identity file and disable agent, port
  and filesystem forwarding. The SSH client starts with only `HOME` and `PATH`.
  Check `ssh -G dle-fork-host` for unexpected `sendenv` and `setenv` entries.
  Each job builds from the public MR ref in a temporary directory under the
  test user's home. No VM provisioning is needed.
- Reserve the machine for fork tests. The `dle-fork-zfs` resource group serializes
  the two versions across verification pipelines. A host lock prevents overlapping
  runs by the same test account. Other runners, including `dle-e2e`, do not
  respect this lock. Keep regular CI jobs on separate hosts.
- **Tags only route jobs.** Reviewed code with Docker and sudo access can modify
  a persistent host and affect later results. Cleanup removes normal test state
  and local image tags. It cannot restore trust. Keep credentials, access to
  metadata and internal networks, and trusted workloads off the test host.
  Allow public downloads. Quarantine and restore the host from a trusted image
  if compromise is suspected or before returning it to trusted workloads.
- Use an amd64 Linux host with Git, Go 1.27, Make, Bash, flock, tar, passwordless
  sudo, curl, jq, mikefarah/yq v4, psql, local Docker and ZFS. Run
  `ssh dle-fork-host 'go version'` from the controller to check the non-interactive
  search path. Confirm `sudo docker info`,
  `sudo zpool list`, `/dev/zfs`, shared mount propagation under
  `/var/lib/test/dblab_mount` and the Docker bridge gateway `172.17.0.1`.
  The shell tests use host-wide mounts and ports. No persistent test data is needed.

### Local checks

Run `bash .gitlab/ci/test-verify-fork.sh` from a trusted checkout with jq and
mikefarah/yq v4 installed. The test reads the job commands from the CI files
and uses local fixtures for GitLab, SSH and the host commands. It checks the
input, both jobs, a push during verification, lock contention, upgrade results
and cleanup without starting a pipeline or connecting to a test host.
