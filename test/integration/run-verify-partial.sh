#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Partial-restore verify against real restic: proves, end to end at the verify
# level, that ballast.verify.include and ballast.verify.include-newest restore
# only the selected path, that restic honors the backslash escape in the include
# a folder named with *, ? or [ needs, and that a selection which finds nothing
# is inconclusive with no scratch directory.
#
# Like run-ensurerepo-guard.sh this is deliberately NOT a Docker-container
# itest: internal/verify/verify_itest_test.go (build tag "integration") holds
# the TestRealRestic* tests, which need a restic binary and nothing else, no
# Docker socket and no network beyond fetching restic. The script runs them
# inside a throwaway container (golang:1.26.12 plus the same checksum-pinned
# restic the Dockerfile ships), uses `go test -json`, and fails unless every
# named test reports pass, so a test that was skipped or never ran cannot read
# as green.
#
# The only Docker object it creates is the runner container
# "ballast-itest-verify-partial-runner", removed whether the test passes or not.
# It never touches the Docker socket, another container, volume, network or
# image.
#
# Usage: test/integration/run-verify-partial.sh

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HARNESS_DIR/../.." && pwd)"

RUNNER=ballast-itest-verify-partial-runner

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
REQUIRED_TESTS="TestRealResticPartialNewest TestRealResticPartialBracketFolder TestRealResticPartialNoMatch"

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  log "cleanup"
  docker rm -f "$RUNNER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "running the TestRealResticPartial* tests in a throwaway golang:1.26.12 + restic container"
docker run --rm --name "$RUNNER" \
  --label autogatus.enable=false --memory 4g --memory-swap 4g \
  --label "org.techgaud.oc-hold=${OC_HOLD:-none}" \
  -e RESTIC_VERSION="$RESTIC_VERSION" \
  -e RESTIC_SHA256="$RESTIC_SHA256" \
  -e REQUIRED_TESTS="$REQUIRED_TESTS" \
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
    out=/tmp/verify-partial.json
    rc=0
    go test -buildvcs=false -tags integration ./internal/verify/ -run "^TestRealResticPartial" -count=1 -json >"$out" || rc=$?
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

echo "PASS: partial-restore verify against real restic"

log "done"
