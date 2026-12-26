#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# A dump that never ends: proves, on the shipped image against a live engine and
# with real restic, that it costs its own run and no other one.
#
# The daemon backs up one service at a time, every 20 seconds. Three services
# have a stream whose command never ends:
#
#   silent  prints nothing. ballast.stream.db.timeout is 5s.
#   noisy   never stops printing. The same timeout.
#   full    never stops printing either and has no timeout of its own. Its
#           repository is on a disk of 24 MB, so restic gives up first.
#
# A fourth one, good, has a dump that works. Each of the three runs has to end
# with an error that names its cause, and good has to be backed up again after
# it. That can happen only when the one worker is free again. No snapshot of a
# dump that was cut off may be left, and no lock.
#
# Every Docker object this script creates is named with the prefix
# "ballast-itest-" (containers) or tagged "ballast:itest" (image). It never
# touches any other container, volume or image. Cleanup runs on exit (success,
# failure or interrupt).
#
# Usage: test/integration/run-exec-timeout.sh [--keep]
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

SILENT=ballast-itest-exec-silent
NOISY=ballast-itest-exec-noisy
FULL=ballast-itest-exec-full
GOOD=ballast-itest-exec-good
DAEMON=ballast-itest-exec-daemon
IMAGE=ballast:itest
CFG="$HARNESS_DIR/exec-timeout.itest.yml"
WORK="$HARNESS_DIR/work-exec-timeout"
REPOS="$WORK/repos"
SECRETS="$WORK/secrets"

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  if [ "$KEEP" -eq 1 ]; then
    log "skipping cleanup (--keep); remove ballast-itest-* and $WORK by hand when done"
    return
  fi
  log "cleanup"
  docker rm -f "$DAEMON" "$SILENT" "$NOISY" "$FULL" "$GOOD" >/dev/null 2>&1 || true
  # Ballast ran as root, so the repositories are root-owned. A container removes
  # them.
  if [ -d "$WORK" ]; then
    docker run --rm --name ballast-itest-exec-clean \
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

mkdir -p "$REPOS" "$SECRETS"
openssl rand -base64 32 > "$SECRETS/repo-master-key"

# --- build ---------------------------------------------------------------

log "building $IMAGE"
docker build -f "$REPO_ROOT/Dockerfile" -t "$IMAGE" "$REPO_ROOT"

# --- the services --------------------------------------------------------------

docker rm -f "$DAEMON" "$SILENT" "$NOISY" "$FULL" "$GOOD" >/dev/null 2>&1 || true

start_service() { # name, dump command, then extra labels
  local name="$1" command="$2"
  shift 2
  docker run -d --init --name "$name" \
    --label ballast.enable=true \
    --label ballast.volumes=none \
    --label ballast.stream.db.command="$command" \
    "$@" \
    busybox sleep 3600 >/dev/null
}

log "creating three services whose dump never ends, and one that works"
start_service "$SILENT" 'sleep 3600' --label ballast.stream.db.timeout=5s
# Nothing ends a command in a container whose reader has gone, and every run starts
# another one. So the two that keep a processor busy end by themselves after a
# minute, long after ballast has given up on them.
start_service "$NOISY" 'timeout 60 yes noise' --label ballast.stream.db.timeout=5s
start_service "$FULL" 'timeout 60 cat /dev/urandom' --label ballast.repo=full
start_service "$GOOD" 'echo a dump that ends'

log "starting $DAEMON (BALLAST_SCHEDULE=@every 20s, one backup at a time)"
docker run -d --name "$DAEMON" \
  -e BALLAST_SCHEDULE="@every 20s" \
  -e BALLAST_CONCURRENCY=1 \
  -e BALLAST_ENABLE_EXEC=true \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v "$REPOS":/repos \
  --tmpfs /full:size=24m \
  -v "$SECRETS":/run/ballast/secrets:ro \
  -v "$CFG":/etc/ballast/ballast.yml:ro \
  "$IMAGE" daemon --config /etc/ballast/ballast.yml >/dev/null

# --- each run ends, and the next service is backed up ---------------------------

# failure prints the first line that says the backup of a service failed, with
# its number in the daemon's log.
failure() {
  local logs
  logs="$(docker logs "$DAEMON" 2>&1)"
  awk -v service="service=$1 " 'index($0, "msg=\"daemon: backup run failed\"") && index($0, service) { print NR ":" $0; exit }' <<<"$logs"
}
failed() { [ -n "$(failure "$1")" ]; }

# good_after <line>: the service that works was backed up after that line.
good_after() {
  local logs
  logs="$(docker logs "$DAEMON" 2>&1)"
  tail -n "+$1" <<<"$logs" | grep "Backup OK: $GOOD" >/dev/null
}

give_up() {
  echo "FAIL: $1" >&2
  docker logs "$DAEMON" 2>&1 | tail -60 | cut -c1-600 >&2
  exit 1
}

check_service() { # service, what its error has to say
  log "$1"
  wait_until 120 "the run of $1 ends" failed "$1" || give_up "the backup of $1 did not end"
  local line
  line="$(failure "$1")"
  echo "$line" | cut -c1-600
  if ! grep -qF "$2" <<<"$line"; then
    give_up "the error of $1 does not say: $2"
  fi
  wait_until 120 "$GOOD is backed up after $1" good_after "${line%%:*}" || give_up "$GOOD was not backed up after $1"
  echo "PASS: the run of $1 ended, and $GOOD was backed up after it"
}

TIMED_OUT='gave up on the command before it ended (it may still be running in the container): context deadline exceeded'
check_service "$SILENT" "$TIMED_OUT"
check_service "$NOISY" "$TIMED_OUT"
check_service "$FULL" 'no space left on device'

# --- nothing of a cut-off dump is left --------------------------------------------

# The daemon goes first, so no run is under way while the script looks.
log "stopping $DAEMON, then looking at what is in the repositories"
docker stop -t 120 "$DAEMON" >/dev/null

snapshots() { # service: how many snapshots its repository holds
  docker run --rm --name ballast-itest-exec-snapshots \
    -e BALLAST_ENABLE_EXEC=true \
    -v /var/run/docker.sock:/var/run/docker.sock:ro \
    -v "$REPOS":/repos \
    -v "$SECRETS":/run/ballast/secrets:ro \
    -v "$CFG":/etc/ballast/ballast.yml:ro \
    "$IMAGE" snapshots "$1" --config /etc/ballast/ballast.yml > "$WORK/snapshots.txt" || return 1
  tail -n +2 "$WORK/snapshots.txt" | grep -c . || true
}

for svc in "$SILENT" "$NOISY"; do
  COUNT="$(snapshots "$svc")" || give_up "the snapshots of $svc cannot be listed"
  if [ "$COUNT" != 0 ]; then
    cat "$WORK/snapshots.txt" >&2
    give_up "$COUNT snapshots of the cut-off dumps of $svc are left"
  fi
done
COUNT="$(snapshots "$GOOD")" || give_up "the snapshots of $GOOD cannot be listed"
if [ "$COUNT" -lt 1 ]; then
  give_up "$GOOD has no snapshot"
fi
LOCKS="$(docker run --rm --name ballast-itest-exec-locks -v "$REPOS":/repos:ro --entrypoint sh "$IMAGE" \
  -c 'find /repos -path "*/locks/*"')"
if [ -n "$LOCKS" ]; then
  give_up "locks are left in the repositories: $LOCKS"
fi
echo "PASS: no snapshot of a cut-off dump is left, $GOOD has $COUNT, and there is no lock"

log "done"
