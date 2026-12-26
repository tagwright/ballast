#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Ballast time-based retention (keep-daily) integration test: proves the
# one piece of retention's behavior run-retention.sh structurally cannot,
# because keep-daily/weekly/monthly/yearly bucket snapshots by real
# calendar time, and Ballast has no way to backdate a snapshot's own
# timestamp (nor should it) through its own CLI.
#
# This is deliberately NOT a Docker-container itest like the other
# run-*.sh scripts here: it runs at the ENGINE level, per docs/TESTING.md's
# honest accounting of the gap. internal/engine/forget_time_itest_test.go
# (build-tag "integration", so it never runs under a plain "go test ./...")
# shells out directly to a real "restic backup --time" to seed a repository
# with snapshots at controlled synthetic times, then calls the exact
# production code path (engine.Restic.PlanForget and DeleteSnapshots, as
# applyRetention in internal/orchestrator/retention.go calls them) and asserts
# the exact surviving snapshot set for RetentionPolicy{Daily: 3}.
#
# It runs that Go test inside a throwaway container (golang:1.26.12 plus a
# pinned restic binary, matching the version this repo's own Dockerfile
# bundles) rather than assuming the host has a matching restic on PATH.
# That container is the only Docker object this script creates, named
# "ballast-itest-retention-time-runner"; it never touches the Docker
# socket, any other container, volume, network, or image, and is removed
# whether the test passes or fails (--rm).
#
# Usage: test/integration/run-retention-time.sh
#   (no --keep: there is nothing here to inspect afterward except test
#   output, which this script already prints in full)

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HARNESS_DIR/../.." && pwd)"

RUNNER=ballast-itest-retention-time-runner

# The restic release and checksum the production Dockerfile pins, read from it
# here so the two cannot drift apart. An empty read stops the run.
dockerfile_arg() {
  sed -n "s/^ARG $1=//p" "$REPO_ROOT/Dockerfile" | head -n 1
}
RESTIC_VERSION="$(dockerfile_arg RESTIC_VERSION)"
RESTIC_SHA256="$(dockerfile_arg RESTIC_SHA256)"
if [ -z "$RESTIC_VERSION" ] || [ -z "$RESTIC_SHA256" ]; then
  echo "FAIL: could not read RESTIC_VERSION and RESTIC_SHA256 from $REPO_ROOT/Dockerfile" >&2
  exit 1
fi

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  log "cleanup"
  docker rm -f "$RUNNER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "running TestForgetKeepDailyTimeBased in a throwaway golang:1.26.12 + restic container"
docker run --rm --name "$RUNNER" \
  -e RESTIC_VERSION="$RESTIC_VERSION" \
  -e RESTIC_SHA256="$RESTIC_SHA256" \
  -v "$REPO_ROOT":/src:ro \
  -w /tmp/build \
  golang:1.26.12 \
  bash -euo pipefail -c '
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends bzip2 ca-certificates wget >/dev/null
    wget -q -O /tmp/restic.bz2 "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/restic_${RESTIC_VERSION}_linux_amd64.bz2"
    echo "${RESTIC_SHA256}  /tmp/restic.bz2" | sha256sum -c -
    bunzip2 /tmp/restic.bz2
    mv /tmp/restic /usr/local/bin/restic
    chmod +x /usr/local/bin/restic
    restic version

    cp -r /src /tmp/build/src
    cd /tmp/build/src
    go test -buildvcs=false -tags integration ./internal/engine/... -run TestForgetKeepDailyTimeBased -v -count=1
  '

echo "PASS: TestForgetKeepDailyTimeBased (time-based keep-daily retention, at the engine level)"

log "done"
