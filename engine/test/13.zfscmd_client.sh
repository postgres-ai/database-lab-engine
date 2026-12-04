#!/bin/bash
set -euxo pipefail

# Runs TestClient_AgainstRealZFS, the zfscmd client's test against real zfs and zpool commands, on a
# file-backed pool. The test skips itself without ZFSCMD_TEST_POOL, and a skip exits 0, so success
# is read from its PASS line rather than from the exit status.

DIR=${0%/*}
TEST_BINARY="${DIR}/../bin/zfscmd.test"

if [[ ! -x "${TEST_BINARY}" ]]; then
  echo "ERROR: ${TEST_BINARY} is missing; it is built by make build-zfscmd-test" >&2
  exit 1
fi

source "${DIR}/_zfs.file.sh"

ZFSCMD_TEST_POOL="test_dblab_pool" ZFSCMD_TEST_SUDO=1 \
  "${TEST_BINARY}" -test.v -test.run '^TestClient_AgainstRealZFS$' 2>&1 | tee zfscmd_test.log

if ! grep -q '^--- PASS: TestClient_AgainstRealZFS' zfscmd_test.log; then
  echo "ERROR: TestClient_AgainstRealZFS did not pass" >&2
  exit 1
fi

sudo zpool destroy test_dblab_pool
