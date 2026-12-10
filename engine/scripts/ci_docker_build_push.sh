#!/bin/bash

set -euo pipefail

docker_file=${DOCKER_FILE:-"Dockerfile"}
tags=${TAGS:-""}
# Extra "--build-arg name=value" pairs, used by images that are parameterized at build time
# (Dockerfile.pg-upgrade takes the extended-postgres base it derives from).
build_args=${BUILD_ARGS:-""}
# Optional comma-separated target platforms for multi-arch buildx builds (e.g. "linux/amd64,linux/arm64").
# When unset, preserves the single-arch docker build + smoke test + docker push flow.
docker_platforms=${DOCKER_PLATFORMS:-""}

# Feature jobs derive image tags from the ref slug, so an unprotected ref slugged "master" or
# "latest" would overwrite the tags protected pipelines own, suffixed ones such as
# pg-upgrade:17-master included.
if [ "${CI_COMMIT_REF_PROTECTED:-false}" != "true" ]; then
  case "${CI_COMMIT_REF_SLUG:-}" in
    master|latest)
      echo "ERROR: refusing to push images from unprotected ref '${CI_COMMIT_REF_NAME:-unknown}'" >&2
      exit 1
      ;;
  esac
fi

if [ -n "${REGISTRY:-}" ]; then
  if [ -z "${REGISTRY_USER:-}" ] || [ -z "${REGISTRY_PASSWORD:-}" ]; then
    echo "ERROR: REGISTRY_USER and REGISTRY_PASSWORD must be set when REGISTRY is configured" >&2
    exit 1
  fi
  registry_user="$REGISTRY_USER"
  registry_password="$REGISTRY_PASSWORD"
  registry="$REGISTRY"
else
  registry_user="${CI_REGISTRY_USER}"
  registry_password="${CI_REGISTRY_PASSWORD}"
  registry="${CI_REGISTRY}"
fi

printf '%s' "${registry_password}" | docker login --username "$registry_user" --password-stdin "$registry"

tags_build=""
tags_push=""

IFS=',' read -ra ADDR string <<EOF
$tags
EOF

for tag in "${ADDR[@]}"; do
  lower_tag=$(printf '%s' "$tag" | tr '[:upper:]' '[:lower:]')
  tags_build="${tags_build} --tag ${lower_tag}"
  tags_push="${tags_push}${lower_tag}\n"
done

# Smoke-test the trimmed runtime images:
#   1. Docker CLI loads and runs (`docker --version`).
#   2. ZFS-bearing images still ship a working `zfs` binary. We use
#      `zfs --help` instead of `zfs --version` because the latter exits
#      non-zero when the kernel module is absent (the CI builder is DinD,
#      which has none) — `--help` only exercises the userspace binary.
#   3. None of the daemon / runtime / compose binaries that ship in the
#      full `docker:*` image (and are NOT needed in a CLI-only runtime)
#      have crept back in. The forbidden list is daemon-side only —
#      the `docker` CLI itself is required and stays.
run_smoke_test() {
  local target_dockerfile="$1"
  local smoke_image="$2"
  local platform_arg="${3:-}"
  local platform_flags=()

  if [ -n "${platform_arg}" ]; then
    platform_flags=(--platform "${platform_arg}")
  fi

  case "$target_dockerfile" in
    Dockerfile.dblab-server|Dockerfile.dblab-server-debug|Dockerfile.dblab-cli|Dockerfile.ci-checker)
      set -x
      docker run --rm "${platform_flags[@]}" "$smoke_image" docker --version
      set +x
      case "$target_dockerfile" in
        Dockerfile.dblab-server|Dockerfile.dblab-server-debug)
          set -x
          docker run --rm "${platform_flags[@]}" "$smoke_image" zfs --help >/dev/null
          set +x
          ;;
      esac
      for daemon in dockerd containerd ctr docker-buildx docker-compose; do
        # Pass the daemon name via env so it is never concatenated into the
        # inner shell string. `|| true` swallows `command -v`'s exit-1 for
        # "not found"; a real `docker run` failure (image won't start, etc.)
        # still aborts the build via `set -e` on the assignment itself.
        found=$(docker run --rm "${platform_flags[@]}" -e D="$daemon" "$smoke_image" sh -c 'command -v "$D" || true')
        if [ -n "$found" ]; then
          echo "ERROR: forbidden runtime binary '$daemon' is present in $smoke_image" >&2
          exit 1
        fi
      done
      ;;
    Dockerfile.pg-upgrade)
      # The upgrade image is only useful if it carries the target-major pg_upgrade, at least one
      # older server bindir to point --old-bindir at, and a runnable entrypoint.
      set -x
      docker run --rm "${platform_flags[@]}" --entrypoint sh "$smoke_image" -c '
        set -eu
        test -x /usr/local/bin/pg_upgrade_clone.sh
        test -x "/usr/lib/postgresql/${PG_MAJOR}/bin/pg_upgrade"
        ls -d /usr/lib/postgresql/*/bin/pg_ctl | grep -qv "/${PG_MAJOR}/bin/"
      '
      set +x
      ;;
  esac
}

# Multi-platform builds require:
#   1. A Dockerfile that either builds arch-independent / distro-packaged images (allowlisted below)
#      or compiles binaries per TARGETARCH. Dockerfiles that COPY a single precompiled host binary
#      (e.g. ./bin/dblab-server without TARGETARCH) would ship the wrong ELF architecture for other
#      platforms. Explicit platform selection requires architecture-aware Dockerfiles.
#   2. A docker-container buildx builder (the default docker driver cannot export multi-platform
#      manifest lists).
#   3. Per-platform smoke tests executed via `--load` BEFORE `--push`, so broken images are never
#      published to the registry.
if [ -n "${docker_platforms}" ]; then
  if [ "${#ADDR[@]}" -eq 0 ] || [ -z "${ADDR[0]:-}" ]; then
    echo "ERROR: multi-arch buildx push requires non-empty TAGS" >&2
    exit 1
  fi

  case "$docker_file" in
    Dockerfile.dblab-postgres-multiarch|Dockerfile.pg-upgrade|Dockerfile.swagger-ui)
      ;;
    *)
      if ! grep -q 'TARGETARCH' "$docker_file"; then
        echo "ERROR: refusing explicit platform build (${docker_platforms}) for ${docker_file}: Dockerfile does not use TARGETARCH and may copy a single-arch prebuilt binary" >&2
        exit 1
      fi
      ;;
  esac

  builder_name="${DOCKER_BUILDX_BUILDER:-dblab-multiarch}"
  if ! docker buildx use "$builder_name" >/dev/null 2>&1; then
    docker buildx create --name "$builder_name" --driver docker-container --use
  fi
  docker buildx inspect --bootstrap >/dev/null

  smoke_base=$(printf '%s' "${ADDR[0]}" | tr '[:upper:]' '[:lower:]')
  IFS=',' read -ra PLATFORMS <<< "${docker_platforms}"
  for plat in "${PLATFORMS[@]}"; do
    plat_trimmed=$(printf '%s' "$plat" | tr -d '[:space:]')
    [ -z "$plat_trimmed" ] && continue
    case "$docker_file" in
      Dockerfile.dblab-server|Dockerfile.dblab-server-debug|Dockerfile.dblab-cli|Dockerfile.ci-checker|Dockerfile.pg-upgrade)
        plat_slug=$(printf '%s' "$plat_trimmed" | tr '/:' '--')
        smoke_tag="${smoke_base}-smoke-${plat_slug}"
        set -x
        # shellcheck disable=SC2086 # build_args holds several flags and must split into words.
        docker buildx build --platform "${plat_trimmed}" --load --tag "${smoke_tag}" $build_args --file "$docker_file" .
        set +x
        run_smoke_test "$docker_file" "${smoke_tag}" "${plat_trimmed}"
        docker rmi -f "${smoke_tag}" >/dev/null 2>&1 || true
        ;;
    esac
  done

  set -x
  # shellcheck disable=SC2086 # tags_build and build_args hold several flags and must split into words.
  docker buildx build --platform "${docker_platforms}" --push $tags_build $build_args --file "$docker_file" .
  set +x
  exit 0
fi

set -x
docker build $tags_build $build_args --file $docker_file .
set +x

case "$docker_file" in
  Dockerfile.dblab-server|Dockerfile.dblab-server-debug|Dockerfile.dblab-cli|Dockerfile.ci-checker|Dockerfile.pg-upgrade)
    if [ "${#ADDR[@]}" -eq 0 ] || [ -z "${ADDR[0]:-}" ]; then
      echo "ERROR: smoke test cannot run, TAGS is empty" >&2
      exit 1
    fi
    smoke_image=$(printf '%s' "${ADDR[0]}" | tr '[:upper:]' '[:lower:]')
    run_smoke_test "$docker_file" "$smoke_image"
    ;;
esac

echo -e "$tags_push" | while read -r tag; do
  [ -z "$tag" ] && continue
  set -x
  docker push $tag
  set +x
done
