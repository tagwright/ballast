#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Partial-restore verify on the shipped image: proves, through the real
# "ballast verify --json" CLI against a live Docker socket, that
# ballast.verify.include-newest restores only the newest matching folder of a
# bind-mounted, psc-shaped tree, that a pattern matching nothing is
# inconclusive with a non-zero exit, and that a service with neither label
# still gets the full-restore record. No other scenario runs "ballast verify"
# as a command.
#
# Three services share one bind-mounted tree (dated folders, a pull.log, a
# half-written .partial folder), each backed up once by "ballast backup":
#
#   1. ballast.verify.include-newest=/backups/20??-??-??: verify passes, the
#      record's dataset reads "<service> (files: partial, /backups/2026-12-24)",
#      restored.kind is "paths" and restored.items holds exactly one entry, the
#      newest folder, in the host path Ballast sees it under.
#   2. ballast.verify.include-newest=/backups/19??-??-??: matches nothing, so
#      verify is inconclusive (reason_code "other"), exits non-zero, and
#      restores nothing.
#   3. ballast.verify=true and no include label: the record is the full-restore
#      record, dataset "<service> (files: 1 paths)", items the whole mount.
#
# A fourth service is verified in container mode. It has a named volume and a
# stream, and the newest snapshot is the dump of the stream:
#
#   4. ballast.verify.mode=container: the files snapshot goes into a fresh volume
#      of a throwaway nginx, and the probe reads the restored file there. The live
#      file has changed since the backup, so only the restored one can pass. No
#      throwaway container, network or volume is left behind.
#
# Every step records its name when it ends, and the script fails at the end
# unless every required step is on the list, so a step that was skipped or never
# reached cannot read as a pass.
#
# Every Docker object this script creates is named with the prefix
# "ballast-itest-" (containers) or tagged "ballast:itest" (image). It never
# touches any other container, volume or image. Cleanup runs on exit.
#
# Usage: test/integration/run-verify-live.sh [--keep]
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

SVC_NEWEST=ballast-itest-vp-newest
SVC_NOMATCH=ballast-itest-vp-nomatch
SVC_FULL=ballast-itest-vp-full
SVC_CONTAINER=ballast-itest-vp-container
VOL_CONTAINER=ballast-itest-vp-data
THROWAWAY=ballast-itest-verify # the start of the name of what a verify creates
IMAGE=ballast:itest
CFG="$HARNESS_DIR/verify-live.itest.yml"
WORK="$HARNESS_DIR/work-verify-live"
TREE="$WORK/backups"
REPOS="$WORK/repos"
STATE="$WORK/state"
SECRETS="$WORK/secrets"

REQUIRED_STEPS="backup-newest backup-nomatch backup-full verify-newest verify-nomatch verify-full backup-container verify-container"
DONE_STEPS=""

log() { printf '\n=== %s ===\n' "$1"; }
step_done() { DONE_STEPS="$DONE_STEPS $1"; echo "PASS: $1"; }

cleanup() {
  if [ "$KEEP" -eq 1 ]; then
    log "skipping cleanup (--keep); remove ballast-itest-* and $WORK by hand when done"
    return
  fi
  log "cleanup"
  docker rm -f "$SVC_NEWEST" "$SVC_NOMATCH" "$SVC_FULL" "$SVC_CONTAINER" >/dev/null 2>&1 || true
  # Only a verify that was killed leaves any of these.
  docker ps -aq --filter "name=$THROWAWAY-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network ls -q --filter "name=$THROWAWAY-" | xargs -r docker network rm >/dev/null 2>&1 || true
  docker volume ls -q --filter "name=$THROWAWAY-" | xargs -r docker volume rm >/dev/null 2>&1 || true
  docker volume rm "$VOL_CONTAINER" >/dev/null 2>&1 || true
  # Ballast ran as root, so the state and repos are root-owned: remove them the
  # same way, through a throwaway container on the ballast image's own base.
  if [ -d "$WORK" ]; then
    docker run --rm --name ballast-itest-vp-clean \
      -v "$WORK":/w --entrypoint sh "$IMAGE" -c 'rm -rf /w/* /w/.[!.]*' >/dev/null 2>&1 || true
    rmdir "$WORK" 2>/dev/null || true
  fi
}
trap cleanup EXIT

# jfield <json> <python expression over d>: print one field of a record.
jfield() {
  python3 -c 'import json, sys; d = json.loads(sys.argv[1]); print(eval(sys.argv[2]))' "$1" "$2"
}

# expect <what> <got> <want>
expect() {
  if [ "$2" != "$3" ]; then
    echo "FAIL: $1: got [$2], want [$3]" >&2
    exit 1
  fi
}

# --- host layout ------------------------------------------------------------

VOLUMES_ROOT="$(docker info --format '{{.DockerRootDir}}')/volumes"
if [ "$VOLUMES_ROOT" != "/var/lib/docker/volumes" ]; then
  echo "NOTE: volumes root differs from the default (/var/lib/docker/volumes)." >&2
  echo "      Add a host_roots entry mapping $VOLUMES_ROOT to itself before running this harness." >&2
  exit 1
fi

mkdir -p "$TREE" "$REPOS" "$STATE" "$SECRETS"
for d in 2026-12-22 2026-12-23 2026-12-24 .partial-2026-12-25; do
  mkdir -p "$TREE/$d"
  echo "payload-$d" > "$TREE/$d/data.txt"
done
echo "pull log" > "$TREE/pull.log"

# --- secrets -----------------------------------------------------------------

openssl rand -base64 32 > "$SECRETS/repo-master-key"

# --- build ---------------------------------------------------------------

log "building $IMAGE"
docker build -f "$REPO_ROOT/Dockerfile" -t "$IMAGE" "$REPO_ROOT"

# The bind source is mounted at the same path inside Ballast and mapped to
# itself with BALLAST_HOST_ROOTS, so Ballast reads the tree where the host has it.
ballast() {
  docker run --rm \
    -v /var/run/docker.sock:/var/run/docker.sock:ro \
    -v "$TREE":"$TREE":ro \
    -v "$VOLUMES_ROOT":"$VOLUMES_ROOT":ro \
    -e BALLAST_HOST_ROOTS="$TREE=$TREE" \
    -e BALLAST_ENABLE_EXEC=true \
    -e BALLAST_VERIFY_NAME_PREFIX="$THROWAWAY" \
    -v "$REPOS":/repos \
    -v "$STATE":/var/lib/ballast \
    -v "$SECRETS":/run/ballast/secrets:ro \
    -v "$CFG":/etc/ballast/ballast.yml:ro \
    "$IMAGE" "$@" --config /etc/ballast/ballast.yml
}

docker rm -f "$SVC_NEWEST" "$SVC_NOMATCH" "$SVC_FULL" "$SVC_CONTAINER" >/dev/null 2>&1 || true
docker volume rm "$VOL_CONTAINER" >/dev/null 2>&1 || true

start_service() { # name, then extra labels
  local name="$1"; shift
  docker run -d --name "$name" \
    -v "$TREE":/backups:ro \
    --label ballast.enable=true \
    --label ballast.repo=local \
    "$@" \
    busybox sleep 3600 >/dev/null
}

log "creating the three services over one bind-mounted tree"
start_service "$SVC_NEWEST" --label 'ballast.verify.include-newest=/backups/20??-??-??'
start_service "$SVC_NOMATCH" --label 'ballast.verify.include-newest=/backups/19??-??-??'
start_service "$SVC_FULL" --label ballast.verify=true
sleep 1

for pair in "backup-newest:$SVC_NEWEST" "backup-nomatch:$SVC_NOMATCH" "backup-full:$SVC_FULL"; do
  log "ballast backup ${pair#*:}"
  ballast backup "${pair#*:}"
  step_done "${pair%%:*}"
done

# run_verify <service>: sets OUT (the record) and RC (the exit status).
run_verify() {
  set +e
  OUT="$(ballast verify "$1" --json 2>"$WORK/verify-stderr.log")"
  RC=$?
  set -e
  echo "$OUT"
  echo "exit status: $RC"
}

# =============================================================================
# 1. include-newest: pass, partial dataset, exactly one restored item.
# =============================================================================

log "ballast verify --json $SVC_NEWEST"
run_verify "$SVC_NEWEST"
expect "newest exit status" "$RC" 0
expect "newest result" "$(jfield "$OUT" 'd["result"]')" pass
expect "newest dataset" "$(jfield "$OUT" 'd["dataset"]')" "$SVC_NEWEST (files: partial, /backups/2026-12-24)"
expect "newest restored.kind" "$(jfield "$OUT" 'd["restored"]["kind"]')" paths
expect "newest restored.items count" "$(jfield "$OUT" 'len(d["restored"]["items"])')" 1
expect "newest restored.items" "$(jfield "$OUT" 'd["restored"]["items"][0]')" "$TREE/2026-12-24"
# Only the selected night may have been restored. A full restore would leave the
# other nights, the dot folder and pull.log behind as extras and fail here.
NIGHT_FILES="$(find "$TREE/2026-12-24" -type f | wc -l | tr -d ' ')"
expect "newest manifest_compare.extra" "$(jfield "$OUT" 'd["manifest_compare"]["extra"]')" 0
expect "newest manifest_compare.entries_expected" "$(jfield "$OUT" 'd["manifest_compare"]["entries_expected"]')" "$NIGHT_FILES"
expect "newest manifest_compare.entries_matched" "$(jfield "$OUT" 'd["manifest_compare"]["entries_matched"]')" "$NIGHT_FILES"
expect "newest checked.files" "$(jfield "$OUT" 'd["checked"]["files"]')" "$NIGHT_FILES"
step_done verify-newest

# =============================================================================
# 2. a pattern that matches nothing: inconclusive, non-zero exit.
# =============================================================================

log "ballast verify --json $SVC_NOMATCH"
run_verify "$SVC_NOMATCH"
if [ "$RC" -eq 0 ]; then
  echo "FAIL: a verify that matched nothing exited 0" >&2
  exit 1
fi
expect "nomatch result" "$(jfield "$OUT" 'd["result"]')" inconclusive
expect "nomatch reason_code" "$(jfield "$OUT" 'd["reason_code"]')" other
# Nothing was restored.
expect "nomatch restored.items" "$(jfield "$OUT" 'd["restored"]["items"]')" "[]"
expect "nomatch checked.files" "$(jfield "$OUT" 'd["checked"].get("files", 0)')" 0
expect "nomatch checked.bytes" "$(jfield "$OUT" 'd["checked"].get("bytes", 0)')" 0
expect "nomatch environment.location set" "$(jfield "$OUT" 'bool(d["environment"]["location"])')" True
step_done verify-nomatch

# =============================================================================
# 3. neither label: the full-restore record, as before partial restore.
# =============================================================================

log "ballast verify --json $SVC_FULL"
run_verify "$SVC_FULL"
expect "full exit status" "$RC" 0
expect "full result" "$(jfield "$OUT" 'd["result"]')" pass
expect "full dataset" "$(jfield "$OUT" 'd["dataset"]')" "$SVC_FULL (files: 1 paths)"
expect "full restored.items" "$(jfield "$OUT" 'd["restored"]["items"]')" "['$TREE']"
step_done verify-full

# =============================================================================
# 4. container mode, for a service with a volume and a stream.
# =============================================================================

log "creating $SVC_CONTAINER (nginx, a named volume and a stream)"
docker run -d --name "$SVC_CONTAINER" \
  -v "$VOL_CONTAINER":/usr/share/nginx/html \
  --label ballast.enable=true \
  --label ballast.repo=local \
  --label ballast.stream.export.command='echo a dump' \
  --label ballast.stream.export.filename=export.txt \
  --label ballast.verify.mode=container \
  --label ballast.verify.ready='test -f /usr/share/nginx/html/canary.txt' \
  --label ballast.verify.probe='cat /usr/share/nginx/html/canary.txt' \
  --label ballast.verify.expect='as it was at the backup' \
  nginx:alpine >/dev/null
docker exec "$SVC_CONTAINER" sh -c 'echo as it was at the backup > /usr/share/nginx/html/canary.txt'
LIVE_FILES="$(docker exec "$SVC_CONTAINER" find /usr/share/nginx/html -type f | wc -l | tr -d ' ')"

log "ballast backup $SVC_CONTAINER"
ballast backup "$SVC_CONTAINER"
SNAPS="$(ballast snapshots "$SVC_CONTAINER")"
echo "$SNAPS"
FS_ID="$(awk '$5 ~ /(^|,)fs(,|$)/ { print $2 }' <<<"$SNAPS")"
expect "the kind of the newest snapshot" "$(tail -n 1 <<<"$SNAPS" | grep -c 'stream=export' || true)" 1
expect "the number of files snapshots" "$(wc -w <<<"$FS_ID" | tr -d ' ')" 1
step_done backup-container

docker exec "$SVC_CONTAINER" sh -c 'echo changed since > /usr/share/nginx/html/canary.txt'

log "ballast verify --json $SVC_CONTAINER"
run_verify "$SVC_CONTAINER"
expect "container result" "$(jfield "$OUT" '(d["result"], d["reason"])')" "('pass', None)"
expect "container exit status" "$RC" 0
expect "container mode" "$(jfield "$OUT" 'd["mode"]')" container
expect "container snapshot is the one of the files" "$(jfield "$OUT" "d['snapshot_id'].startswith('$FS_ID')")" True
expect "container dataset" "$(jfield "$OUT" 'd["dataset"]')" "$SVC_CONTAINER (volumes: /usr/share/nginx/html)"
expect "container checked.files" "$(jfield "$OUT" 'd["checked"]["files"]')" "$LIVE_FILES"
expect "container network_isolated" "$(jfield "$OUT" 'd["environment"]["network_isolated"]')" True
expect "container scratch_destroyed" "$(jfield "$OUT" 'd["scratch_destroyed"]')" True
LEFT="$(docker ps -a --filter "name=$THROWAWAY-" --format '{{.Names}}'
  docker network ls --filter "name=$THROWAWAY-" --format '{{.Name}}'
  docker volume ls --filter "name=$THROWAWAY-" --format '{{.Name}}')"
expect "throwaway objects left" "$LEFT" ""
expect "the live file" "$(docker exec "$SVC_CONTAINER" cat /usr/share/nginx/html/canary.txt)" "changed since"
step_done verify-container

# --- every named step must have run ------------------------------------------

for s in $REQUIRED_STEPS; do
  case " $DONE_STEPS " in
    *" $s "*) ;;
    *) echo "FAIL: step $s did not run" >&2; exit 1 ;;
  esac
done

log "done"
