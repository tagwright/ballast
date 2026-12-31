#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# Ballast against real restic, with nothing else live. Six packages have such
# tests:
#
#   internal/engine: a cancelled command leaves no lock (a paths backup, a stdin
#   backup, a restore and a prune), a lock a killed prune left is cleared by the
#   next commands, a command that runs into a live lock waits for it, a lock
#   another host made a moment ago is never taken, and what restic answers when
#   asked what a policy would delete, and when a snapshot to delete is gone.
#
#   internal/orchestrator: what ballast deletes and what it must not. Two streams
#   with one filename keep every dump, a keep-tags label and a negative value
#   delete nothing they should not, a mount that is or lies below a symlink is
#   saved with its data, two hosts on one repository keep all of their snapshots,
#   overlapping backups, a changed order and a second host set up at noon
#   included, a rebuilt host gets back to normal and cleans up after the old one, a
#   run keeps its own snapshot when an older one has a later time, and the first run
#   on a repository from before snapshots named their host is a normal one. A second
#   host deletes none of those snapshots while the first may still run, also when
#   it is the first to run with a tag. After each of 30 nights there is a manifest
#   for each snapshot that is left and no other, and one whose snapshot got a new id
#   from "restic tag" or "restic rewrite" stays. Then a
#   files-mode verify of a backup: a good one
#   passes, with excludes, a cache folder or a Latin-1 name too, one that lost a
#   file does not, and a mount that is a symlink is looked for where the snapshot
#   has it. And a container-mode verify, on a stand-in runtime: it boots on the
#   volumes the backup saved, or not at all.
#
#   internal/manifest: which files restic leaves out for a pattern or a cache tag,
#   compared with the ones ballast says it does.
#
#   internal/check: the record of a check of a repository that is good, locked,
#   gone, damaged, out of reach or refuses the password, and of one that is
#   cancelled at any moment. The locked one takes the two minutes ballast waits for
#   a lock.
#
#   internal/cli: which snapshot "ballast restore" takes from a repository that
#   holds more than the files of one service, and what it says about the rest. And
#   "ballast check" of an app whose container is gone: a good repository, a damaged
#   pack, and a path where there is none.
#
#   internal/daemon: the two scheduled checks of a good repository and of one with a
#   wrong byte, which only the one that reads the data finds.
#
# Like run-verify-partial.sh this is deliberately NOT a Docker-container itest:
# restic_lock_itest_test.go, exclude_itest_test.go, the two check_itest_test.go, restore_itest_test.go and retention_itest_test.go
# (build tag "integration") hold the TestRealRestic* tests, which need a restic binary and no Docker socket.
# The script runs them inside a throwaway container (golang:1.26.12 plus the same
# checksum-pinned restic the Dockerfile ships, the one thing it downloads), uses
# `go test -json`, and fails unless every named test reports pass, so a test that
# was skipped or never ran cannot read as green.
#
# The container gets CAP_SYS_ADMIN, in its own namespaces, for one reason: the
# foreign-lock test starts a restic process under a different hostname (a
# fresh UTS namespace) so the lock it leaves is, to this machine, another
# host's. It mounts nothing but the source (read-only) and a Go cache volume,
# and never touches the Docker socket, another container, network or image.
# Test data lives on a tmpfs inside the container.
#
# The only Docker object it creates is the runner container
# "ballast-itest-restic-runner", removed whether the tests pass or not.
#
# Usage: test/integration/run-restic.sh

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HARNESS_DIR/../.." && pwd)"

RUNNER=ballast-itest-restic-runner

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
REQUIRED_TESTS="TestRealResticLockCancelPathsBackup TestRealResticLockCancelStdinBackup TestRealResticLockCancelRestore TestRealResticLockCancelPrune TestRealResticLockKilledPruneIsCleared TestRealResticLockForeignFreshLockSurvives TestRealResticLockWaitsForLiveLock TestRealResticForgetPlanThenDelete
TestRealResticSharedFilenameKeepsEveryDump TestRealResticKeepTagsAloneKeepsTheNewest TestRealResticKeepTagsOverAPolicyOfNothing TestRealResticNegativeValueDeletesNothing TestRealResticSymlinkedMountIsRestored TestRealResticVolumeBelowALinkedFolder TestRealResticUnreadableLinkSavesTheRest TestRealResticTwoHostsKeepEverySnapshot TestRealResticOverlappingBackupsKeepEverySnapshot TestRealResticSwappedOrderKeepsEverySnapshot TestRealResticSecondHostInTheDaytime TestRealResticSecondHostBeforeTheFirstHasATag TestRealResticRebuiltHost TestRealResticManifestsGoWithTheirSnapshot TestRealResticManifestOfARewrittenSnapshot TestRealResticRebuiltHostCleansUp TestRealResticClockWasAhead TestRealResticFirstRunAfterAnUpgrade TestRealResticOldHostThatSavesOnlyADump
TestRealResticExcludes TestRealResticFilesVerify TestRealResticExcludesWithoutAListing TestRealResticVerifyAfterTheLinkMoved TestRealResticVerifyOfAnEarlierRelease TestRealResticContainerVerify
TestRealResticCheckRecords TestRealResticCheckCutOff
TestRealResticRestoreTakesTheRightSnapshot TestRealResticCheckWithoutTheContainer
TestRealResticScheduledChecks TestRealResticCatchUpOfABusyContainer"

log() { printf '\n=== %s ===\n' "$1"; }

cleanup() {
  log "cleanup"
  docker rm -f "$RUNNER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "running the TestRealRestic* tests in a throwaway golang:1.26.12 + restic container"
docker run --rm --name "$RUNNER" \
  --label autogatus.enable=false --memory 4g --memory-swap 4g \
  --label "org.techgaud.oc-hold=${OC_HOLD:-none}" \
  --cap-add SYS_ADMIN \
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
    out=/scratch/restic.json
    rc=0
    go test -tags integration ./internal/check/ ./internal/cli/ ./internal/daemon/ ./internal/engine/ ./internal/manifest/ ./internal/orchestrator/ -run "^TestRealRestic" -count=1 -timeout 900s -json | tee "$out" >/dev/null || rc=$?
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

echo "PASS: ballast against real restic"

log "done"
