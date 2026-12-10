#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Ballast S3 object-storage backend integration test: proves the restic S3
# code path against a local SeaweedFS S3 gateway standing in for Cloudflare R2 (real R2 is
# out of scope here, no credentials, and R2 is just an S3-compatible
# endpoint restic talks to the same way). It exercises the identical
# destination.env -> child-process-env -> restic S3 credential path a real
# R2 destination uses.
#
# It creates a user network, starts a throwaway SeaweedFS S3 server on it, creates
# a bucket, starts a throwaway labeled service (busybox with canary data in
# a volume, ballast.repo=s3test), runs ballast backup/restore attached to
# that network so it resolves the S3 container by name, confirms objects
# landed in the bucket, and diffs the restored canary against the
# original.
#
# Every Docker object this script creates is named with the prefix
# "ballast-itest-" (containers, volumes, network) or tagged "ballast:itest"
# (image). It never touches any other container, volume, network, or image.
# Cleanup runs on exit (success, failure, or interrupt) via the trap below.
#
# Usage: test/integration/run-s3.sh [--keep]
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

NET=ballast-itest-net
S3SRV=ballast-itest-s3srv
SVC=ballast-itest-s3-svc
VOL=ballast-itest-s3-data
IMAGE=ballast:itest
CFG="$HARNESS_DIR/s3.itest.yml"
SECRETS="$HARNESS_DIR/secrets-s3"
RESTORE="$HARNESS_DIR/restore-s3"

# Both images are pinned by digest. The tags are what the digests were pulled
# as. The MinIO images this test first used (minio/minio, minio/mc) are no
# longer published, so SeaweedFS serves S3 and the AWS CLI makes the bucket
# and lists it.
S3_IMAGE=chrislusf/seaweedfs@sha256:ac75168c58bd25cb9a01ae7e41647373c53a20894ed5696f3aa2d17f12a29e6f   # chrislusf/seaweedfs:latest
CLI_IMAGE=amazon/aws-cli@sha256:79f6b42c51f4a3666db5f387a68c997e68910d2f1224183381cf6f39e947bbb9   # amazon/aws-cli:latest
S3_PORT=8333
S3_ACCESS_KEY=itestkey
S3_SECRET_KEY=itestsecret123
BUCKET=ballast-itest

aws() {
  docker run --rm --network "$NET" --entrypoint aws \
    -e AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" -e AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
    -e AWS_DEFAULT_REGION=us-east-1 "$CLI_IMAGE" \
    --endpoint-url "http://$S3SRV:$S3_PORT" "$@"
}

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  if [ "$KEEP" -eq 1 ]; then
    log "skipping cleanup (--keep); remove ballast-itest-* by hand when done"
    return
  fi
  log "cleanup"
  docker rm -f "$SVC" >/dev/null 2>&1 || true
  docker rm -f "$S3SRV" >/dev/null 2>&1 || true
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "${RESTORE:?}"/* 2>/dev/null || true
}
trap cleanup EXIT

# --- host layout ------------------------------------------------------------

log "checking Docker volumes root"
DOCKER_ROOT="$(docker info --format '{{.DockerRootDir}}')"
VOLUMES_ROOT="$DOCKER_ROOT/volumes"
echo "DockerRootDir: $DOCKER_ROOT"
if [ "$VOLUMES_ROOT" != "/var/lib/docker/volumes" ]; then
  echo "NOTE: volumes root differs from the default baked into s3.itest.yml (/var/lib/docker/volumes)." >&2
  echo "      Add a host_roots entry mapping $VOLUMES_ROOT to itself before running this harness." >&2
  exit 1
fi

mkdir -p "$SECRETS" "$RESTORE"

# --- secrets -----------------------------------------------------------------

if [ ! -s "$SECRETS/repo-master-key" ]; then
  log "generating repo-master-key"
  openssl rand -base64 32 > "$SECRETS/repo-master-key"
fi
printf '%s' "$S3_ACCESS_KEY" > "$SECRETS/r2-access-key-id"
printf '%s' "$S3_SECRET_KEY" > "$SECRETS/r2-secret-access-key"

# --- build ---------------------------------------------------------------

log "building $IMAGE"
docker build -f "$REPO_ROOT/Dockerfile" -t "$IMAGE" "$REPO_ROOT"

# --- network + S3 server ---------------------------------------------------

log "creating $NET"
docker network rm "$NET" >/dev/null 2>&1 || true
docker network create "$NET" >/dev/null

log "starting $S3SRV"
docker rm -f "$S3SRV" >/dev/null 2>&1 || true
docker run -d --name "$S3SRV" \
  --network "$NET" \
  -e AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" \
  -e AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
  "$S3_IMAGE" server -s3 -dir=/data

log "creating bucket $BUCKET"
ready=0
for i in $(seq 1 60); do
  if aws s3 mb "s3://$BUCKET" >/dev/null 2>&1; then
    echo "bucket ready after ${i}s"
    ready=1
    break
  fi
  sleep 1
done
if [ "$ready" -ne 1 ]; then
  echo "FAIL: the S3 server did not become ready / bucket creation failed in time" >&2
  docker logs "$S3SRV" 2>&1 | tail -40
  exit 1
fi

# --- test service ------------------------------------------------------------

log "creating $SVC with canary data in $VOL"
docker rm -f "$SVC" >/dev/null 2>&1 || true
docker volume rm "$VOL" >/dev/null 2>&1 || true
docker run -d --name "$SVC" \
  -v "$VOL":/data \
  --label ballast.enable=true \
  --label ballast.repo=s3test \
  busybox sh -c 'mkdir -p /data && echo "ballast-itest-s3-canary-$(date +%s)" > /data/canary.txt && sleep 3600'

sleep 1
ORIGINAL_CANARY="$(docker exec "$SVC" cat /data/canary.txt)"
echo "canary: $ORIGINAL_CANARY"

ballast() {
  docker run --rm \
    --network "$NET" \
    -v /var/run/docker.sock:/var/run/docker.sock:ro \
    -v "$VOLUMES_ROOT":"$VOLUMES_ROOT":ro \
    -v "$SECRETS":/run/ballast/secrets:ro \
    -v "$CFG":/etc/ballast/ballast.yml:ro \
    -v "$RESTORE":/restore \
    "$IMAGE" "$@" --config /etc/ballast/ballast.yml
}

# --- backup ------------------------------------------------------------------

log "ballast backup $SVC (destination s3test / SeaweedFS S3)"
ballast backup "$SVC"

# --- confirm objects landed in the the bucket -------------------------------

log "checking the bucket for objects"
OBJ_COUNT="$(aws s3 ls --recursive "s3://$BUCKET" | grep -c . || true)"
echo "objects in bucket: $OBJ_COUNT"
if [ "$OBJ_COUNT" -eq 0 ]; then
  echo "FAIL: no objects found in the bucket $BUCKET after backup" >&2
  exit 1
fi
echo "PASS: backup wrote objects into the bucket"

# --- snapshots ---------------------------------------------------------------

log "ballast snapshots $SVC"
SNAP_OUT="$(ballast snapshots "$SVC")"
echo "$SNAP_OUT"
if [ "$(echo "$SNAP_OUT" | tail -n +2 | grep -c .)" -eq 0 ]; then
  echo "FAIL: ballast snapshots reported none from the S3 destination" >&2
  exit 1
fi
echo "PASS: ballast snapshots lists the snapshot from S3"

# --- restore -------------------------------------------------------------

log "ballast restore $SVC"
ballast restore "$SVC" --target /restore

RESTORED_FILE="$(find "$RESTORE" -name canary.txt | head -1)"
if [ -z "$RESTORED_FILE" ]; then
  echo "FAIL: canary.txt not found under $RESTORE after restore" >&2
  exit 1
fi
RESTORED_CANARY="$(cat "$RESTORED_FILE")"

echo "original canary:  $ORIGINAL_CANARY"
echo "restored canary:  $RESTORED_CANARY"
if [ "$ORIGINAL_CANARY" != "$RESTORED_CANARY" ]; then
  echo "FAIL: restored canary does not match the original" >&2
  exit 1
fi
echo "PASS: restored canary byte-matches the original, from the S3 (SeaweedFS) backend"

log "done"
