#!/bin/bash
# One-command Ubuntu 22.04/24.04 local ZFS pool bootstrapper for DBLab 5.
# Creates a sparse-file or device-backed dblab_pool with autoexpand=on and
# block_cloning=enabled, sets rshared mount propagation, installs a sleep/wake
# watchdog service, and pulls multi-arch images (linux/arm64 & linux/amd64).

set -euo pipefail

POOL_NAME="${DBLAB_POOL_NAME:-dblab_pool}"
POOL_SIZE="${DBLAB_POOL_SIZE:-64G}"
MOUNT_DIR="${DBLAB_MOUNT_DIR:-/var/lib/dblab}"
DISK_FILE="${DBLAB_DISK_FILE:-/var/lib/dblab/zfs-disk.img}"
BLOCK_DEVICE=""
PG_VERSION="${DBLAB_PG_VERSION:-18}"
SUPABASE=false
PULL_IMAGES=true
PLATFORM=""
DATASETS=(dataset_1 dataset_2 dataset_3)

usage() {
  cat <<'EOF'
Usage: ubuntu-zfs-setup.sh [options]

Options:
  --pool-name <name>     ZFS pool name (default: dblab_pool)
  --pool-size <size>     Sparse disk max size, e.g. 64G (default: 64G)
  --mount-dir <path>     Base mount directory (default: /var/lib/dblab)
  --disk-file <path>     Sparse backing file path (default: /var/lib/dblab/zfs-disk.img)
  --device <path>        Use a real block device instead of a sparse file (e.g. /dev/nvme1n1)
  --pg-version <17|18|19> Postgres major version image to pull (default: 18)
  --supabase             Pull Supabase Postgres image instead of extended-postgres
  --platform <arch>      Docker platform override: linux/arm64 or linux/amd64
  --skip-pull            Skip docker image pulls
  -h, --help             Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --pool-name) POOL_NAME="$2"; shift 2 ;;
    --pool-size) POOL_SIZE="$2"; shift 2 ;;
    --mount-dir) MOUNT_DIR="$2"; shift 2 ;;
    --disk-file) DISK_FILE="$2"; shift 2 ;;
    --device) BLOCK_DEVICE="$2"; shift 2 ;;
    --pg-version) PG_VERSION="$2"; shift 2 ;;
    --supabase) SUPABASE=true; shift ;;
    --platform) PLATFORM="$2"; shift 2 ;;
    --skip-pull) PULL_IMAGES=false; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; usage; exit 1 ;;
  esac
done

case "${PG_VERSION}" in
  17|18|19) ;;
  *) echo "Unsupported --pg-version '${PG_VERSION}'. Use 17, 18, or 19." >&2; exit 1 ;;
esac

if [[ -z "${PLATFORM}" ]]; then
  case "$(uname -m)" in
    aarch64|arm64) PLATFORM="linux/arm64" ;;
    x86_64|amd64)  PLATFORM="linux/amd64" ;;
    *) echo "Unsupported host architecture: $(uname -m)" >&2; exit 1 ;;
  esac
fi

SUDO=""
if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
  SUDO="sudo"
fi

POOL_MNT="${MOUNT_DIR}/${POOL_NAME}"

echo "==> Checking Ubuntu version and OpenZFS packages"
if [[ -f /etc/os-release ]]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  echo "Detected OS: ${PRETTY_NAME:-Linux} (${PLATFORM})"
fi

if ! command -v zfs >/dev/null 2>&1 || ! command -v zpool >/dev/null 2>&1; then
  echo "==> Installing zfsutils-linux"
  ${SUDO} apt-get update -qq
  ${SUDO} apt-get install -y -qq zfsutils-linux
fi

${SUDO} modprobe zfs || true
ZFS_VER="$(zfs version 2>/dev/null | head -n 1 || echo 'unknown')"
echo "OpenZFS version: ${ZFS_VER}"

echo "==> Configuring ${MOUNT_DIR} with rshared propagation"
${SUDO} mkdir -p "${MOUNT_DIR}" "${MOUNT_DIR}/configs" "${POOL_MNT}"
if [[ "$(findmnt -no PROPAGATION "${MOUNT_DIR}" 2>/dev/null || true)" != "shared" ]]; then
  ${SUDO} mount --bind "${MOUNT_DIR}" "${MOUNT_DIR}" 2>/dev/null || true
  ${SUDO} mount --make-rshared "${MOUNT_DIR}"
fi

VDEV=""
if [[ -n "${BLOCK_DEVICE}" ]]; then
  if [[ ! -b "${BLOCK_DEVICE}" ]]; then
    echo "Block device not found: ${BLOCK_DEVICE}" >&2
    exit 1
  fi
  VDEV="${BLOCK_DEVICE}"
  echo "==> Using block device ${VDEV}"
else
  if [[ ! -f "${DISK_FILE}" ]]; then
    echo "==> Creating auto-expanding sparse ZFS disk (${POOL_SIZE}) at ${DISK_FILE}"
    ${SUDO} install -m 600 /dev/null "${DISK_FILE}"
    ${SUDO} truncate -s "${POOL_SIZE}" "${DISK_FILE}"
  else
    echo "==> Reusing existing sparse ZFS disk at ${DISK_FILE}"
    ${SUDO} chmod 600 "${DISK_FILE}"
  fi

  LOOP_DEV="$(${SUDO} losetup -j "${DISK_FILE}" | cut -d: -f1 | head -n 1 || true)"
  if [[ -z "${LOOP_DEV}" ]]; then
    LOOP_DEV="$(${SUDO} losetup -fP --show "${DISK_FILE}")"
  fi
  VDEV="${LOOP_DEV}"
  echo "==> Loop device attached: ${VDEV}"
fi

if ! ${SUDO} zpool list -H "${POOL_NAME}" >/dev/null 2>&1; then
  if ${SUDO} zpool import -f -N "${POOL_NAME}" >/dev/null 2>&1; then
    echo "==> Imported existing pool ${POOL_NAME}"
  else
    echo "==> Creating ZFS pool ${POOL_NAME} on ${VDEV}"
    ${SUDO} zpool create -f \
      -o ashift=12 \
      -o autoexpand=on \
      -O compression=lz4 \
      -O atime=off \
      -O recordsize=128k \
      -O logbias=throughput \
      -m "${POOL_MNT}" \
      "${POOL_NAME}" \
      "${VDEV}"
    # mark the pool as created here, so that "dblab-local.sh reset --force" never destroys a pool
    # of the same name that this script only found.
    ${SUDO} zfs set dblab:local-setup=on "${POOL_NAME}"
  fi
else
  echo "==> ZFS pool ${POOL_NAME} already exists"
fi

echo "==> Enabling autoexpand and block_cloning on ${POOL_NAME}"
${SUDO} zpool set autoexpand=on "${POOL_NAME}"
if ${SUDO} zpool get -H -o value feature@block_cloning "${POOL_NAME}" >/dev/null 2>&1; then
  ${SUDO} zpool set feature@block_cloning=enabled "${POOL_NAME}" 2>/dev/null || true
else
  echo "Note: kernel OpenZFS module does not expose feature@block_cloning (requires OpenZFS 2.2+)."
fi

for DATASET in "${DATASETS[@]}"; do
  if ! ${SUDO} zfs list -H "${POOL_NAME}/${DATASET}" >/dev/null 2>&1; then
    echo "==> Creating dataset ${POOL_NAME}/${DATASET}"
    ${SUDO} zfs create -o mountpoint="${POOL_MNT}/${DATASET}" "${POOL_NAME}/${DATASET}"
  fi
done
${SUDO} zfs mount -a

if command -v systemctl >/dev/null 2>&1 && [[ -d /etc/systemd/system ]]; then
  echo "==> Installing dblab-zfs-watchdog.service"
  ${SUDO} tee /usr/local/bin/dblab-zfs-watchdog.sh >/dev/null <<'WATCHDOG_EOF'
#!/bin/bash
set -euo pipefail

POOL_NAME="${DBLAB_POOL_NAME:-dblab_pool}"
MOUNT_DIR="${DBLAB_MOUNT_DIR:-/var/lib/dblab}"
DISK_FILE="${DBLAB_DISK_FILE:-/var/lib/dblab/zfs-disk.img}"
INTERVAL="${DBLAB_WATCHDOG_INTERVAL:-15}"
JUMP_THRESHOLD="${DBLAB_SLEEP_JUMP_SECONDS:-30}"

ensure_mounts() {
  mkdir -p "${MOUNT_DIR}"

  if [[ "$(findmnt -no PROPAGATION "${MOUNT_DIR}" 2>/dev/null || true)" != "shared" ]]; then
    mount --bind "${MOUNT_DIR}" "${MOUNT_DIR}" 2>/dev/null || true
    mount --make-rshared "${MOUNT_DIR}"
  fi

  if [[ -n "${DISK_FILE}" && -f "${DISK_FILE}" ]]; then
    LOOP_DEV="$(losetup -j "${DISK_FILE}" | cut -d: -f1 | head -n 1 || true)"
    if [[ -z "${LOOP_DEV}" ]]; then
      losetup -fP "${DISK_FILE}" || true
    fi
  fi

  HEALTH="$(zpool list -H -o health "${POOL_NAME}" 2>/dev/null || echo 'MISSING')"
  if [[ "${HEALTH}" != "ONLINE" ]]; then
    echo "$(date -Iseconds) [dblab-zfs-watchdog] pool ${POOL_NAME} state=${HEALTH}; re-importing"
    zpool import -f -N "${POOL_NAME}" 2>/dev/null || true
  fi

  UNMOUNTED="$(zfs list -H -o name,mounted -r "${POOL_NAME}" 2>/dev/null | awk '$2 != "yes" {print $1}' || true)"
  if [[ -n "${UNMOUNTED}" ]]; then
    echo "$(date -Iseconds) [dblab-zfs-watchdog] remounting datasets: ${UNMOUNTED}"
    zfs mount -a || true
  fi
}

if [[ "${1:-}" == "--once" ]]; then
  ensure_mounts
  exit 0
fi

LAST_WALL="$(date +%s)"
ensure_mounts

while true; do
  sleep "${INTERVAL}"
  NOW_WALL="$(date +%s)"
  DELTA="$((NOW_WALL - LAST_WALL))"
  LAST_WALL="${NOW_WALL}"

  if [[ "${DELTA}" -gt "$((INTERVAL + JUMP_THRESHOLD))" ]]; then
    echo "$(date -Iseconds) [dblab-zfs-watchdog] sleep/wake clock jump detected (${DELTA}s); verifying ZFS mounts"
  fi
  ensure_mounts
done
WATCHDOG_EOF
  ${SUDO} chmod +x /usr/local/bin/dblab-zfs-watchdog.sh

  ${SUDO} tee /etc/systemd/system/dblab-zfs-watchdog.service >/dev/null <<UNIT_EOF
[Unit]
Description=DBLab ZFS sleep/wake mount watchdog
After=local-fs.target zfs-import.target zfs-mount.service
Before=docker.service

[Service]
Type=simple
Environment=DBLAB_POOL_NAME=${POOL_NAME}
Environment=DBLAB_MOUNT_DIR=${MOUNT_DIR}
Environment=DBLAB_DISK_FILE=${DISK_FILE}
ExecStartPre=/usr/local/bin/dblab-zfs-watchdog.sh --once
ExecStart=/usr/local/bin/dblab-zfs-watchdog.sh
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT_EOF
  ${SUDO} systemctl daemon-reload || true
  ${SUDO} systemctl enable --now dblab-zfs-watchdog.service || true
fi

if [[ "${PULL_IMAGES}" == "true" ]]; then
  if ! command -v docker >/dev/null 2>&1; then
    echo "Warning: docker is not installed; skipping image pulls." >&2
  else
    DB_IMAGE="postgresai/extended-postgres:${PG_VERSION}"
    if [[ "${SUPABASE}" == "true" ]]; then
      DB_IMAGE="public.ecr.aws/supabase/postgres:17.6.1.064"
    fi

    IMAGES=(
      "postgresai/dblab-server:latest"
      "${DB_IMAGE}"
      "postgresai/ce-ui:latest"
    )

    echo "==> Pulling multi-arch images for ${PLATFORM}"
    for IMG in "${IMAGES[@]}"; do
      echo "  pulling ${IMG} (${PLATFORM})"
      docker pull --platform "${PLATFORM}" "${IMG}" || echo "Warning: failed to pull ${IMG} for ${PLATFORM}; build or override locally if needed." >&2
    done
  fi
fi

echo "==> Done. Pool ${POOL_NAME} is ready at ${POOL_MNT}"
${SUDO} zpool status -x "${POOL_NAME}" || true
