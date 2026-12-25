#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Retention against real restic: proves what ballast deletes and what it must
# not. Two streams with one filename keep every dump, a keep-tags label alone and
# a negative value delete nothing they should not, a mount that is a symlink is
# saved with the data behind it, two hosts on one repository keep all of their
# snapshots, a rebuilt host gets back to normal, and the first run on a
# repository from before snapshots named their host is a normal one.
#
# Like run-restic-locks.sh this is deliberately NOT a Docker-container itest:
# internal/orchestrator/retention_itest_test.go (build tag "integration") holds
# the TestRealRestic* tests, which run ballast's own backup with labels, a
# stand-in container runtime and a real restic binary, no Docker socket and no
# network beyond fetching restic. The script runs them inside a throwaway
# container (golang:1.26.12 plus the same checksum-pinned restic the Dockerfile
# ships), uses `go test -json`, and fails unless every named test reports pass,
# so a test that was skipped or never ran cannot read as green.
#
# It mounts nothing but the source (read-only) and a Go cache volume, and never
# touches the Docker socket, another container, network or image. Test data lives
# on a tmpfs inside the container.
#
# The only Docker object it creates is the runner container
# "ballast-itest-restic-retention-runner", removed whether the tests pass or not.
#
# Usage: test/integration/run-restic-retention.sh

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HARNESS_DIR/../.." && pwd)"

RUNNER=ballast-itest-restic-retention-runner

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

# Every test this scenario must see pass.
REQUIRED_TESTS="TestRealResticSharedFilenameKeepsEveryDump TestRealResticKeepTagsAloneKeepsTheNewest TestRealResticNegativeValueDeletesNothing TestRealResticSymlinkedMountIsRestored TestRealResticUnreadableLinkSavesTheRest TestRealResticTwoHostsKeepEverySnapshot TestRealResticRebuiltHost TestRealResticFirstRunAfterAnUpgrade"

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  log "cleanup"
  docker rm -f "$RUNNER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "running the TestRealRestic* tests of internal/orchestrator in a throwaway golang:1.26.12 + restic container"
docker run --rm --name "$RUNNER" \
  --label autogatus.enable=false --memory 4g --memory-swap 4g \
  --label "org.techgaud.oc-hold=${OC_HOLD:-none}" \
  --tmpfs /scratch:rw,exec,size=2g \
  -e RESTIC_VERSION="$RESTIC_VERSION" \
  -e RESTIC_SHA256="$RESTIC_SHA256" \
  -e REQUIRED_TESTS="$REQUIRED_TESTS" \
  -e TMPDIR=/scratch \
  -e GOCACHE=/gocache/build12612 -e GOMODCACHE=/gocache/mod -e GOTOOLCHAIN=local \
  -e GOPRIVATE='github.com/tagwright/*' -e GOFLAGS=-buildvcs=false \
  -v ballast-go-target:/gocache \
  -v "$REPO_ROOT":/src:ro \
  -w /build \
  golang:1.26.12 \
  bash -euo pipefail -c '
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends bzip2 ca-certificates wget >/dev/null
    wget -q -O /scratch/restic.bz2 "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/restic_${RESTIC_VERSION}_linux_amd64.bz2"
    echo "${RESTIC_SHA256}  /scratch/restic.bz2" | sha256sum -c -
    bunzip2 /scratch/restic.bz2
    mv /scratch/restic /usr/local/bin/restic
    chmod +x /usr/local/bin/restic
    restic version

    mkdir -p /build && cp -r /src /build/src
    cd /build/src
    out=/scratch/restic-retention.json
    rc=0
    go test -tags integration ./internal/orchestrator/ -run "^TestRealRestic" -count=1 -timeout 240s -json | tee "$out" >/dev/null || rc=$?
    # Human-readable view of the run.
    grep -o "\"Output\":\"[^\"]*\"" "$out" | sed "s/^\"Output\":\"//; s/\"$//" | sed "s/\\\\n/\n/g; s/\\\\t/\t/g" || true
    if [ "$rc" -ne 0 ]; then
      echo "FAIL: go test exited $rc" >&2
      exit 1
    fi
    for name in $REQUIRED_TESTS; do
      if ! grep -q "\"Action\":\"pass\".*\"Test\":\"${name}\"" "$out"; then
        echo "FAIL: ${name} did not report pass (skipped, failed or never ran)" >&2
        exit 1
      fi
      echo "pass: ${name}"
    done
  '

echo "PASS: retention against real restic"

log "done"
