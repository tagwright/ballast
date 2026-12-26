#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# A backup that is interrupted: proves, on the shipped image against a live
# engine and with real restic, that ballast cleans up after a signal.
#
# One service has ballast.stop=true and 64 MB of random data. Its backup is
# interrupted while the container is down and restic holds its lock:
#
#   1. SIGINT to "ballast backup"
#   2. SIGTERM to "ballast backup"
#   3. "docker stop" of the daemon during a scheduled backup
#
# After each one the container has been started again, and restic's lock is gone.
# The first two exit 1, and the daemon exits 0. At the end a backup nobody
# interrupts passes on the same repository.
#
# restic is slowed down, not replaced: a wrapper earlier on the PATH gives the
# real restic --limit-upload for "backup" and nothing else, so 64 MB take about a
# minute. A small pack size keeps the time restic needs to end at a few seconds.
#
# Every Docker object this script creates is named with the prefix
# "ballast-itest-" (containers, volume) or tagged "ballast:itest" (image). It
# never touches any other container, volume or image. Cleanup runs on exit
# (success, failure or interrupt).
#
# Usage: test/integration/run-interrupt.sh [--keep]
#   --keep  skip cleanup at the end (for debugging a failure)

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HARNESS_DIR/../.." && pwd)"

KEEP=0
for arg in "$@"; do
  case "$arg" in
    --keep) KEEP=1 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

SVC=ballast-itest-interrupt-svc
VOL=ballast-itest-interrupt-data
RUN=ballast-itest-interrupt-run
DAEMON=ballast-itest-interrupt-daemon
IMAGE=ballast:itest
CFG="$HARNESS_DIR/interrupt.itest.yml"
WORK="$HARNESS_DIR/work-interrupt"
REPOS="$WORK/repos"
SECRETS="$WORK/secrets"
SLOW="$WORK/slow-restic"

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  if [ "$KEEP" -eq 1 ]; then
    log "skipping cleanup (--keep); remove ballast-itest-* and $WORK by hand when done"
    return
  fi
  log "cleanup"
  docker rm -f "$RUN" "$DAEMON" "$SVC" >/dev/null 2>&1 || true
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  # Ballast ran as root, so the repository is root-owned. A container removes it.
  if [ -d "$WORK" ]; then
    docker run --rm --name ballast-itest-interrupt-clean \
      -v "$WORK":/w --entrypoint sh "$IMAGE" -c 'rm -rf /w/* /w/.[!.]*' >/dev/null 2>&1 || true
    rm -rf "$WORK" 2>/dev/null || true
  fi
}
trap cleanup EXIT

# wait_until <seconds> <what> <command...>: poll until the command succeeds.
wait_until() {
  local limit=$((SECONDS + $1)) what="$2"
  shift 2
  until "$@"; do
    if [ "$SECONDS" -ge "$limit" ]; then
      echo "FAIL: gave up waiting: $what" >&2
      return 1
    fi
    sleep 1
  done
}

running() { [ "$(docker inspect -f '{{.State.Running}}' "$1")" = true ]; }
started_at() { docker inspect -f '{{.State.StartedAt}}' "$SVC"; }

# locks prints the locks in the repository, one per line.
locks() {
  docker run --rm --name ballast-itest-interrupt-locks -v "$REPOS":/repos:ro --entrypoint sh "$IMAGE" \
    -c "if [ -d /repos/$SVC/locks ]; then ls /repos/$SVC/locks; fi"
}

# under_way: the container is down and restic holds a lock. The lock of an
# earlier command is gone by then, because only the backup runs with it down.
under_way() { ! running "$SVC" && [ -n "$(locks)" ]; }

# --- host layout ------------------------------------------------------------

log "checking Docker volumes root"
DOCKER_ROOT="$(docker info --format '{{.DockerRootDir}}')"
VOLUMES_ROOT="$DOCKER_ROOT/volumes"
if [ "$VOLUMES_ROOT" != "/var/lib/docker/volumes" ]; then
  echo "NOTE: volumes root differs from the default (/var/lib/docker/volumes)." >&2
  echo "      Add a host_roots entry mapping $VOLUMES_ROOT to itself before running this harness." >&2
  exit 1
fi

mkdir -p "$REPOS" "$SECRETS"
openssl rand -base64 32 > "$SECRETS/repo-master-key"
cat > "$SLOW" <<'EOF'
#!/bin/sh
if [ "$1" = backup ]; then
  shift
  set -- backup --limit-upload 1024 --pack-size 4 "$@"
fi
exec /usr/local/bin/restic "$@"
EOF
chmod 755 "$SLOW"

# --- build ---------------------------------------------------------------

log "building $IMAGE"
docker build -f "$REPO_ROOT/Dockerfile" -t "$IMAGE" "$REPO_ROOT"

MOUNTS=(
  -v /var/run/docker.sock:/var/run/docker.sock:ro
  -v "$VOLUMES_ROOT":"$VOLUMES_ROOT":ro
  -v "$REPOS":/repos
  -v "$SECRETS":/run/ballast/secrets:ro
  -v "$CFG":/etc/ballast/ballast.yml:ro
  -e BALLAST_ENABLE_STOP=true
)

# --- the service --------------------------------------------------------------

docker rm -f "$RUN" "$DAEMON" "$SVC" >/dev/null 2>&1 || true
docker volume rm "$VOL" >/dev/null 2>&1 || true

# --init and exec, so that the container ends at once on SIGTERM. run-stop.sh
# says why.
log "creating $SVC (ballast.stop=true) with 64 MB of random data"
docker run -d --init --name "$SVC" \
  -v "$VOL":/data \
  --label ballast.enable=true \
  --label ballast.repo=local \
  --label ballast.stop=true \
  busybox sh -c 'dd if=/dev/urandom of=/data/blob bs=1M count=64 2>/dev/null && touch /data/ready && exec sleep 3600'
wait_until 60 "the data of $SVC is written" docker exec "$SVC" test -f /data/ready

# assert_clean <what>: the container has been started again, and no lock is left.
assert_clean() {
  if ! running "$SVC"; then
    echo "FAIL: $SVC is not running after $1" >&2
    exit 1
  fi
  if [ "$(started_at)" = "$BEFORE" ]; then
    echo "FAIL: $SVC was never stopped, so $1 proves nothing" >&2
    exit 1
  fi
  local left
  left="$(locks)"
  if [ -n "$left" ]; then
    echo "FAIL: $1 left a lock in the repository: $left" >&2
    exit 1
  fi
  echo "PASS: $1: the container runs again, and no lock is left"
}

# --- 1 and 2. a signal to "ballast backup" ------------------------------------

for sig in SIGINT SIGTERM; do
  log "$sig to ballast backup while $SVC is down"
  BEFORE="$(started_at)"
  docker run -d --name "$RUN" "${MOUNTS[@]}" -v "$SLOW":/usr/local/sbin/restic:ro \
    "$IMAGE" backup "$SVC" --config /etc/ballast/ballast.yml >/dev/null
  if ! wait_until 60 "the backup is under way" under_way; then
    docker logs "$RUN" >&2
    exit 1
  fi
  docker kill --signal "$sig" "$RUN" >/dev/null
  if ! CODE="$(timeout 120 docker wait "$RUN")"; then
    echo "FAIL: ballast was still running two minutes after $sig" >&2
    docker logs "$RUN" >&2
    exit 1
  fi
  docker logs "$RUN" 2>&1 | tail -5
  if [ "$CODE" != 1 ]; then
    echo "FAIL: ballast exited $CODE after $sig, want 1" >&2
    exit 1
  fi
  docker rm "$RUN" >/dev/null
  assert_clean "$sig"
done

# --- 3. docker stop of the daemon ---------------------------------------------

log "docker stop of the daemon during a scheduled backup"
BEFORE="$(started_at)"
docker run -d --name "$DAEMON" "${MOUNTS[@]}" -v "$SLOW":/usr/local/sbin/restic:ro \
  -e BALLAST_SCHEDULE="@every 5s" \
  "$IMAGE" daemon --config /etc/ballast/ballast.yml >/dev/null
if ! wait_until 90 "a scheduled backup is under way" under_way; then
  docker logs "$DAEMON" >&2
  exit 1
fi
# Two minutes, the stop_grace_period in the README's compose files.
docker stop -t 120 "$DAEMON" >/dev/null
docker logs "$DAEMON" 2>&1 | tail -5
CODE="$(docker inspect -f '{{.State.ExitCode}}' "$DAEMON")"
if [ "$CODE" != 0 ]; then
  echo "FAIL: the daemon exited $CODE after docker stop, want 0" >&2
  exit 1
fi
assert_clean "docker stop of the daemon"

# --- a backup that nobody interrupts ------------------------------------------

log "a backup that nobody interrupts, on the same repository"
docker run --rm --name "$RUN" "${MOUNTS[@]}" \
  "$IMAGE" backup "$SVC" --config /etc/ballast/ballast.yml
SNAPS="$(docker run --rm --name "$RUN" "${MOUNTS[@]}" \
  "$IMAGE" snapshots "$SVC" --config /etc/ballast/ballast.yml | tail -n +2 | grep -c . || true)"
if [ "$SNAPS" -ne 1 ]; then
  echo "FAIL: the repository holds $SNAPS snapshots, want the one of the backup that finished" >&2
  exit 1
fi
echo "PASS: the next backup passes, and its snapshot is the only one"

log "done"
