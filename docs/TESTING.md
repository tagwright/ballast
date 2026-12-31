# Testing

This is Ballast's test methodology and an honest accounting of what has
actually been proven to work, as opposed to what merely compiles.

## How we test

Three layers, in increasing order of how much they actually prove:

1. **Unit tests, in-tree** (`go test ./...`, run in CI). Pure-function
   coverage: label parsing, path/glob logic, the scheduler's cron and splay
   math. Fast, no Docker socket, no external services. Narrow by design:
   most of Ballast's packages talk directly to a live Docker socket or shell
   out to `restic`, and a unit test around those would either need a fake
   that drifts from the real API or wouldn't test anything real. See
   `internal/discovery/*_test.go` and `internal/schedule/*_test.go` for what
   exists today.

2. **`test/integration/` harness, against a live Docker socket.** This is
   where Ballast is actually proven end to end: build the real image from
   the real Dockerfile, run real throwaway containers, drive the real
   `ballast` binary through a real backup and restore against a real restic
   repository, and diff real bytes. Every object these scripts create is
   named `ballast-itest-*` (or tagged `ballast:itest`), never touches
   anything else on the host, and is torn down in a trap on exit (success,
   failure, or interrupt).

   `test/integration/run-all.sh` is the single harness entry point: it runs
   `run.sh` and every scenario below in sequence, and fails if any of them did.
   Both CI legs call it: `.github/workflows/ci-selfhosted.yml` runs it on every
   push to `main` on the self-hosted tagwright runner (against that runner's
   isolated privileged dind, never the production socket), and the release
   workflow runs it at the tag it is publishing and refuses to publish if it
   fails (`publish` `needs: harness`). Every scenario here drives a throwaway
   backend and is CI-gated; there is no operator-run bucket, so
   `test/integration/LAST-RUN` records `operator_run: none` and
   `test/enforce/check-last-run.sh` passes it trivially. A real R2 bucket or
   real Vanta, if ever exercised, would move into that operator-run bucket and
   be attested at the release sha. Twenty-four scenario scripts today:

   - `run.sh`: filesystem backup/restore against a local repo, plus a
     daemon scheduler smoke test (`@every 1m`, confirmed to fire a second
     scheduled backup on its own). First it checks that the image it built has
     the license text of every module in its two binaries.
   - `run-stream.sh`: the docker-exec-stdout-piped-into-`restic --stdin`
     path: a real Postgres container, a `ballast.stream.db.*` labeled dump,
     restore, and a failure-path check that a bogus dump command leaves no
     snapshot behind. Then two streams with one file name, over two runs: every
     dump stays, and each stream restores its own.
   - `run-exec-timeout.sh`: a silent and a noisy dump past a timeout of 5
     seconds, and one whose repository is on a full disk, under a daemon that
     backs up one service at a time. Each run ends with its cause, a fourth
     service is backed up after it, and no snapshot of a cut-off dump and no lock
     is left.
   - `run-interrupt.sh`: SIGINT and SIGTERM to `ballast backup`, and `docker
     stop` to the daemon, while the container is down for its backup and a real,
     slowed-down restic holds its lock. The container runs again and no lock is
     left.
   - `run-s3.sh`: the restic S3 backend against a local SeaweedFS S3 gateway standing in
     for Cloudflare R2 (see the R2 note below), including the
     `destination.env` → child-process-env → restic credential path.
   - `run-retention.sh`: forces five real backups of a `ballast.retention.
     last=3` labeled service and asserts the *exact* surviving snapshot set
     (not just a count), then runs a real daemon with short
     `BALLAST_PRUNE_SCHEDULE`/`BALLAST_CHECK_SCHEDULE` intervals and confirms
     both `internal/daemon/maintenance.go` actions complete without error,
     then runs `restic check --read-data` directly against the repository.
     Last, `ballast snapshots` waits for the lock another restic holds.
     See the Retention/Prune/Check section below for exactly what this does
     and does not prove.
   - `run-hooks.sh`: `ballast.exec.pre`/`ballast.exec.post`, gated by
     `BALLAST_ENABLE_EXEC`: both hooks write a distinct marker file into the
     volume being backed up; a `docker exec` after the run confirms both
     actually ran inside the container, and restoring the snapshot proves
     the ordering directly (the pre-marker is present, the post-marker is
     not, because the filesystem backup step runs strictly between the
     two). A second service with a non-zero `exec.pre` proves the run
     aborts with no snapshot written while `exec.post` still runs.
   - `run-stop.sh`: `ballast.stop=true`, gated by `BALLAST_ENABLE_STOP`:
     `docker events` watched across a real backup confirms the container
     was actually stopped (`die`) and started again (`start`), in that
     order, a fresh `State.StartedAt` confirms the restart, and the
     snapshot taken while stopped restores byte-for-byte. Also confirms
     discovery rejects `stop=true` combined with a stream backup.
   - `run-notify.sh`: a real `binwiederhier/ntfy` server and a
     `notifications: [{type: ntfy, ...}]` config, proving config →
     `daemon.BuildNotifier` → `orchestrator.reportOutcome` → courier → an
     actual message landing in the topic (title, body, and ntfy priority
     all checked, via ntfy's own JSON poll API), that
     `ballast.notify.suppress=true` produces no message, and that
     `ballast.notify.on-success=true` escalates a successful backup's
     message to Warning-level (ntfy priority 4). From the daemon, the alerts
     about a scheduled verify that fails and about a bad schedule.
   - `run-watch.sh`: the daemon's live socket-event watch path
     (`internal/daemon/watch.go`'s `watchLoop`), the one path every prior
     script left unproven since they all only exercise startup discovery
     (`discoverAll`, run once before the watch loop even starts). A real
     `ballast daemon` starts before a labeled container exists; the
     container is created while the daemon runs, and a real Docker "start"
     event drives discovery and a real backup (a snapshot lands in the
     repository). `docker stop` then leaves its backups going: the log says so,
     and another backup runs while the container is down. `docker rm -f` drives a
     real die+destroy event pair, confirmed by the `daemon: service unregistered`
     log line this pass added (see "Bugs found and fixed" below), and a full
     schedule interval afterward confirms no further backup fires. A second daemon then loses
     its engine: the socket proxy between them is killed, and a container created
     meanwhile is backed up once the proxy is back.
   - `run-splay.sh`: three services on the daemon's global schedule,
     proving `Concurrency=1` (the grammar's default) actually serializes
     overlapping backups rather than merely being documented to: each
     service's `exec.pre` sleeps 5 seconds and writes a whole-second start
     marker into a shared bind-mounted host directory, `exec.post` writes
     the end marker, and the script asserts no two services'
     `[start, end]` intervals ever overlap. The splay-slot-distinctness half
     of the claim (that a fleet on the same period alias lands on different
     slots) is proven separately at the unit level, since a real `@daily`
     wait is impractical for a live itest.
   - `run-volumes.sh`: multi-volume backup and narrowing
     (`internal/discovery/volumes.go`), never exercised end to end before
     (only `ballast.volumes=none` had been, via `run-stream.sh`): a service
     with two named volumes backs up both; `ballast.volumes=<name>` narrows
     to one, confirmed absent-vs-present in the restore;
     `ballast.volumes.exclude=<name>` proves the inverse; and a fourth
     service proves `ballast.exclude=<glob>` drops matching files and
     `ballast.exclude-caches=true` drops a real `CACHEDIR.TAG`-tagged
     directory's contents (per restic's documented behavior, the tag file
     and the now-empty directory itself survive) from the restored
     snapshot.
   - `run-dupe.sh`: two containers resolving to the same service name via
     `ballast.name`, proving `internal/daemon/registry.go`'s duplicate-
     service-name rejection live: the daemon logs the rejection of the
     second container, keeps running (no crash), `ballast restore` by that
     name alone is an error that lists both, and the latest snapshot
     after another full schedule round still only ever contains the first
     container's data, not a silent double-backup.
   - `run-alias.sh`: a service labeled entirely under `tagwright.backup.*`
     (no `ballast.*` label at all): a real backup, a snapshot listing
     confirming `tagwright.backup.tags` reached the snapshot, and a restore,
     proving the org-namespaced alias works identically to `ballast.*` end
     to end, not just at the unit level.
   - `run-conflict.sh`: a container labeling the same suffix differently
     under both prefixes (`ballast.repo=A` vs `tagwright.backup.repo=B`):
     rejected by the daemon's discovery pass (logged, never backed up, no
     crash) and by `ballast backup <service>`, which (after this pass's fix,
     see "Bugs found and fixed" below) surfaces the real conflict instead of
     a misleading "not found".
   - `run-password-secret.sh` covers `ballast.password-secret=<name>`: a real
     backup + restore round-trip through the named secret, plus the actual
     proof (not just the round-trip, which would also pass if the override
     silently did nothing): shelling out directly to the same restic binary
     Ballast bundles, the master-key-derived password (`ballast key`) is
     confirmed to **not** open the repository, while the named secret's own
     value does.
   - `run-repo-path.sh` exercises `ballast.repo.path=<subpath>`: a real backup
     lands at the overridden sub-path on the host-visible repos directory
     (a real restic `config` object found there), and explicitly does
     **not** exist at the default, un-overridden service-name path;
     restore then round-trips through the same override.
   - `run-sftp.sh`: the restic SFTP backend against a throwaway
     `atmoz/sftp` server on a `ballast-itest-net` user network: a real
     `sftp:user@host:path` destination, key-based auth via a fresh
     itest-only keypair, a real backup confirmed to have landed on the
     SFTP server's own filesystem (independent of Ballast's view), and a
     restore that byte-matches the canary. Found a real production gap
     doing this. See "Bugs found and fixed" below.
   - `run-retention-time.sh` is not a container itest like the sixteen
     above: it runs `internal/engine`'s `TestForgetKeepDailyTimeBased`
     (build-tag `integration`) inside a throwaway `golang:1.26` + `restic`
     container, seeding a repository with snapshots at controlled synthetic
     times via `restic backup --time` and exercising the real
     `engine.Restic` plan and delete with `RetentionPolicy{Daily: 3}`. See
     the "Retention / forget, time-based" row below for exactly what this
     proves and does not.
   - `run-ensurerepo-guard.sh` is also an engine-level test, not a container
     itest: it runs `internal/engine`'s `TestEnsureRepoGuard` (build-tag
     `integration`) inside a throwaway `golang:1.26` + `restic` container,
     driving `engine.Restic.EnsureRepo` against a real restic repository to
     prove both branches of the auto-init guard (`Repo.GuardInit`): a
     genuinely new service auto-initializes, while a service whose guard
     refuses the init (a destination that has vanished) gets
     that error surfaced and leaves no fresh repository behind. See the
     "Repository auto-init guard" row below.
   - `run-verify-partial.sh` is also not a container itest: it runs
     `internal/verify`'s `TestRealResticPartial*` tests (build-tag
     `integration`, restic only, no Docker socket) inside a throwaway
     `golang:1.26.12` + `restic` container, with the restic release and checksum read from the Dockerfile, under `go test -json`, and fails unless
     each named test reports pass. See the "Partial-restore verify" rows below.
   - `run-restic.sh` is also not a container itest: it runs the
     `TestRealRestic*` tests of `internal/check`, `internal/cli`, `internal/daemon`, `internal/engine`,
     `internal/manifest` and `internal/orchestrator` (build-tag `integration`, a real restic, a stand-in container runtime where
     one is needed, no Docker socket) inside a throwaway `golang:1.26.12` +
     `restic` container with `CAP_SYS_ADMIN` (one test starts a restic process
     under another host name), with the restic release and checksum read from
     the Dockerfile, under `go test -json`, and fails unless each named test
     reports pass. See the "Restic processes and locks", "Retention", "Manifests go
     with their snapshot", "Two hosts", "Symlinked mount", "Files-mode verify", "Container-mode verify" and
     "What a check records" rows below.
   - `run-verify-live.sh`: `ballast verify --json` on the shipped image, the
     one scenario that runs `ballast verify` as a command. Three services share a
     bind-mounted psc-shaped tree and are backed up once each: one with
     `verify.include-newest` (a pass, the partial `dataset`, exactly one
     `restored.items`), one whose pattern matches nothing (`inconclusive`,
     non-zero exit), and one with neither label (the full-restore record). A
     fourth, with a volume and a stream, is verified in container mode. It
     fails unless every step it names ran. See the "Partial-restore verify"
     rows below.
   - `run-podman.sh`: the Podman adapter (now `github.com/tagwright/core/runtime/podman.go`, moved out of ballast's embedded `pkg/runtime`) against
     a real Podman socket, not just a compile check, the first itest to do
     so. Stands up its own throwaway, self-contained nested Podman (a
     privileged `quay.io/podman/stable` container running Podman's
     Docker-compatible compat API service on a socket shared with the
     `ballast:itest` container via a Docker-managed named volume, not a
     host bind-mount path, since this harness can itself run inside a
     container whose filesystem is not the Docker host's), so there is no
     dependency on a Podman install on the host running it. Proves filesystem
     backup/restore byte-diffed against the real socket; the
     `io.podman.compose.*` compose-identity fallback (the test container
     carries no `com.docker.compose.*` pair at all, so a `project=...`
     snapshot tag proves the fallback branch specifically, not just the
     Docker-compat-label preference branch); the daemon's live watch loop
     discovering a container via a real Podman "start" event and firing a
     scheduled backup for it; and a regression check for a real bug found
     running against the live socket for the first time. See "Bugs found
     and fixed" below.

   See `test/integration/README.md` for how to run each one.

3. **Deliberately manual.** A few things are exercised by hand rather than
   by an automated harness, noted individually in the matrix below, mostly
   because they need a real external account (Cloudflare R2) or a real
   notification backend's live endpoint that isn't self-hostable the way
   ntfy is (an actual Discord webhook, SMTP relay, or Gatus instance),
   neither of which belongs in a repo-local test run.

## Inert-field audit

A "documented but inert" bug (config.Config.Exclude never merged into a
service's excludes; config.Config.Splay never read by the scheduler --
both found and the latter fixed this pass, see below) is worse than a
missing feature: it looks configured, ships in a `ballast.yml`, and does
nothing, with no error to notice. This pass traced EVERY field on
`config.Config` and EVERY label suffix `internal/discovery` accepts to the
line of code that actually consults it, not just the line that parses it.

**Every `config.Config` field:**

| Field | Status | Consulted at |
|---|---|---|
| `Destinations` | WIRED | `orchestrator.BuildRepo` |
| `DefaultDestination` | WIRED | `discovery.Discover` |
| `Schedule` | WIRED | `daemon/registry.go`'s `register` (per-service fallback) |
| `Window` | WIRED | `daemon.schedulerConfig` -> `schedule.Scheduler`'s splay window |
| `Splay` | **was INERT, fixed this pass** | `daemon.schedulerConfig` -> `schedule.Scheduler.splay` -> `schedule.Parse` |
| `Retention` | WIRED | `orchestrator/retention.go`'s `defaultRetentionPolicy` (global fallback) |
| `Exclude` | WIRED (fixed a prior pass) | `discovery.Discover`'s `mergeExcludes` |
| `DiscoverExclude` | WIRED | `discovery/volumes.go`'s `isEligibleMount` |
| `HostRoots` | WIRED | `discovery/volumes.go`'s `translateHostPath` |
| `SecretsDir` | WIRED | `secret.FileEnvResolver`, built in both `daemon.Run` and the CLI's `buildCommonDeps`/`key` command |
| `EnableExec` | WIRED | `discovery.validate` (gates `stream.*`/`exec.*`) |
| `EnableStop` | WIRED | `discovery.validate` (gates `stop`) |
| `PruneSchedule` | WIRED | `daemon/maintenance.go`'s `scheduleMaintenance` |
| `CheckSchedule` | WIRED | `daemon/maintenance.go`'s `scheduleMaintenance` |
| `Concurrency` | WIRED | `daemon.schedulerConfig` -> `schedule.Scheduler`'s worker pool |
| `Notifications` | WIRED | `daemon.BuildNotifier` |
| `Telemetry` | WIRED | `daemon.BuildNotifier` |
| `Runtime` | WIRED | `daemon.buildRuntime` / the CLI's own `buildRuntime` |
| `Socket` | WIRED | `daemon.dockerSocket`/`podmanSocket` / the CLI's own copies |

Every field is now WIRED. `Splay` was the only remaining inert one this
pass found; its intended wiring was mechanical (feed it into
`schedule.Parse` as the switch that already exists between "splay this
alias" and "parse it literally"), so it was fixed rather than left open --
see "Splay, fixed" under "Bugs found and fixed" below.

**Every label suffix `internal/discovery` accepts** (`enable`, `name`,
`repo`, `repo.path`, `password-secret`, `volumes`, `volumes.exclude`,
`exclude`, `exclude.<n>`, `exclude-caches`, `stream.<id>.*`, `exec.*`,
`stop`, `schedule`, `retention.*`, `tags`, `notify.*`) traces through to a
field on `discovery.BackupSpec` that `internal/orchestrator` (or
`internal/daemon/registry.go`, for `schedule`) actually consults, with no
exceptions found: **every label is WIRED.** This is not a surprise this
pass discovered fresh -- it is the state prior passes already got to by
fixing the third, fourth, and fifth bugs below (the two nil-spec bugs and
the global-exclude-merge bug), all of which were exactly this class of
problem at the label-parsing layer. This pass's job was confirming that
state still holds after the fact, field by field, not finding new label
bugs -- and it does hold: no label-level regressions, and no new inert
label found.

No field or label was left inert pending a design decision this pass: the
one inert field found (`Splay`) had an obvious, mechanical fix and was
fixed. If a future pass finds one that genuinely needs a design call
(ambiguous default, unclear interaction with another field), it belongs
here, called out explicitly, the same way `Splay` was called out and left
alone in the PRIOR pass before this one resolved it.

## Coverage matrix

Categories, precisely:

- **Integration-proven**: a `test/integration/*.sh` run has actually
  exercised this against live Docker, a real `restic` binary, and (where
  relevant) a real backend, and asserted a real outcome (byte-for-byte
  restore, an object landing in a bucket, a run aborting correctly).
- **Unit-tested**: covered by `go test`, no live socket or external
  service involved.
- **Compile-only**: the code builds and type-checks (every `docker build`
  in this repo's CI proves that much), and typically shares code paths with
  something that IS integration-proven, but the path itself has never
  actually run.
- **Not yet tested**: no test of any kind touches it today.

| Capability / path | Status | Notes |
|---|---|---|
| Filesystem backup + restore | **Integration-proven** | `run.sh`: canary file in a named volume, backed up, restored, byte-diffed. |
| Daemon scheduler | **Integration-proven** | `run.sh`: `@every 1m` fires a real second scheduled backup with no CLI involvement. |
| Daemon socket-event watch (add on container start, keep on die, drop on destroy) | **Integration-proven** | `run-watch.sh`: a real Docker "start" event for a container the daemon has never seen drives discovery and a real backup. `docker stop` keeps the job: `run-watch.sh` also stops the container and waits for a backup of it while it is down (**Compile-only (first run pending)**). `docker rm -f`'s die+destroy pair drops the scheduled job, confirmed by the `daemon: service unregistered` log line (added this pass, see "Bugs found and fixed"), and a full schedule interval afterward produces no further backup. Every prior itest only proved startup discovery (`discoverAll`), never the watch loop. |
| The event stream breaks | **Unit-tested (daemon entry point, stand-in runtime)** | `TestRun_WatchComesBack` (a container added, removed or replaced while no stream was open is made up for), `TestRun_StartBetweenListAndWatch`, `TestRun_EveryDropIsLogged` (200 of 200), `TestRun_WatchRetriesAndAlerts` (the pauses from 1 to 60 seconds, nothing for a stream that is back within a minute, one Warning after a minute, one Error after five, also for a stream that never holds and an engine that never answers), `TestRun_FailedInspectIsMadeUpFor`, `TestRun_ContainerChecksFail` (the same alerts when the stream is up and lists or lookups fail), `TestRun_EngineThatHangs` (a list or lookup that is never answered). `run-watch.sh` kills a socket proxy between the daemon and the engine and starts it again: **Compile-only (first run pending)**. **Not proven**: a real dockerd restarted with live-restore, and real Podman dropping its event stream. |
| Catching up never costs a backup | **Unit-tested (daemon entry point, stand-in runtime)** | `TestRun_BadListDropsNothing` (a list that fails, is cut short or is empty), `TestRun_OwnStopKeepsTheService` (the container `ballast.stop` has down for a running backup keeps its registration, whenever the stream breaks), `TestRun_ReconcileKeepsTheSchedule` (an `@every` count goes on, and no alert is repeated). |
| Two containers with one service name | **Unit-tested (daemon entry point, stand-in runtime)** | `TestRun_RunningContainerHasTheName` (the running one has the name whatever the order, `docker compose run` containers never do, and one that was refused takes over at once when the holder stops or is removed, unless it is down), `TestRun_OwnStopKeepsTheName` (the stop for a backup never hands the name over), `TestRun_HolderThatStaysDownLosesTheName` (it does when the container is still down as the backup ends). `run-dupe.sh` proves the rejection when both run. **Not proven**: a `ballast backup` run by hand, whose stop the daemon cannot tell from any other. |
| A container that stops keeps its backup | **Unit-tested (daemon entry point, stand-in runtime)** | `TestHandleEvent_DieKeepsTheService` (keep on die, drop on destroy), `TestRun_StoppedContainerKeepsItsBackup` (a files-only service is backed up at its slot while the container is down, and the runs end when the engine says it is gone), `TestRun_StopIsLoggedOnce`, `TestRun_ContainerIsMadeAnew` (the orders in which tools replace a container), `TestRun_MadeAnewAndNotStarted` (the new container never starts: it gets a service name that is free, and one that is taken is passed over without an alert), `TestRun_ContainerLeavesDuringItsBackup`, `TestRun_CrashesAreToldOfOnce` (five crashes, one alert for each container and each pair), `TestWatchLoop_ForgetsWhatIsGone` (over a thousand throwaway containers, nothing is left in the registry, also when the end event is lost) and `TestRun_RegistrationIsLogged` (one `daemon: service registered` line for each registration, and none for a stop and a start). |
| One job at a time at a repository | **Unit-tested (daemon entry point, stand-in engine)** | `TestRun_OneJobAtATimeAtARepository` (with two or five workers, a backup that comes due during a prune, a check or a restore test waits for it, and a job at another repository does not. With one worker, jobs due at the same moment all finish and none waits for its turn), `TestRun_ChangesWhileTheBackupWaits` (a container that is made anew or gone while its backup waits for a prune), `TestRun_StopEndsAWaitForARepository` and `TestTurns_NothingIsLeftBehind`. **Not proven**: a real prune that takes more than two minutes. |
| No Error before the first backup | **Unit-tested (daemon entry point, stand-in engine)** | `TestRun_NoBackupYet`: prune, the check and the restore test of a repository that is not there, or of a snapshot that is not there, send no alert and write the same records as before. With one good run on record, with no `state_dir` and with a record that cannot be read, they are an Error as before. `TestRun_ScheduledCheckAlerts` and `TestRun_ScheduledVerifyAlerts` keep their cases of "no repository" and "no snapshots" with a good run on record. |
| Missed backup | **Unit-tested (daemon entry point, stand-in runtime) + Integration-proven (restic only)** | `TestRun_MissedBackup` (an outage with different schedules and runs on record), `TestRun_CatchUpAndWhatComesBetween`, `TestRun_MissedBackupOfAContainerToStop` (a Warning, once, and no backup), `TestRun_ManyMissedBackups` (40 services, each backed up once), `TestRun_CatchUpThatFails`, `TestRun_FirstBackupIsMissed` (a service that was never backed up, on a machine that is off at each slot, also with a note that is damaged or cannot be written) and `TestRun_SlotWhileTheDaemonStarts` (the slot passes while 40 services are registered). `TestFirstSeenIsOutsideTheRecords`: no reader of records finds the note. In the scheduler, `TestJobFirst`, `TestSlotBeforeTheFirstPass` and `TestNextIsWhatTheJobGets`. With real restic, `TestRealResticCatchUpOfABusyContainer` (daemon in the test process, no socket): a container that writes the whole time gives a good snapshot. |
| restic's output is read as a stream | **Unit-tested (stand-in restic, real child processes)** | `internal/engine/restic_run_test.go`: `TestCheckStateFromAStream` and `TestCheckKeepsItsStateAndMessage` (every case of `checkState` gives the same answer, also with 64 MB of other lines before it), `TestCheckTakesNoMemoryForItsStderr` (64 MB of stderr raise the heap by under 5 MB), `TestBackupSummaryFromAStream` and `TestBackupSummaryBetween64MBOfStatusLines`, `TestLineWriterKeepsAtMostMaxOfALine`, `TestErrorHidesCredentialsAcrossTheCuts`. |
| Manifests go with their snapshot | **Unit-tested + Integration-proven (restic only)** | `TestManifestsGoWithTheirSnapshot`, `TestManifestsStayWithoutAListToGoBy`, `TestManifestOfARunInTheMiddleStays`, `TestManifestsOfAnOddlyNamedService`, `TestManifestsThatCannotBeDeleted`, `TestManifestsAfterAStopInTheMiddle` and `TestManifestsOfTenThousandRuns`. With real restic, `TestRealResticManifestsGoWithTheirSnapshot` (30 nights, one manifest for each snapshot that is left and no other) and `TestRealResticManifestOfARewrittenSnapshot` (a snapshot with a new ID from `restic tag` or `restic rewrite` keeps its manifest). |
| Commands: one container for a service name | **Unit-tested (real binary, stand-in engine socket and restic)** | `internal/cli/commands_test.go`: `TestOneContainerForAName` (`backup`, `check`, `verify`, `snapshots` and `restore` each pick the running one, never a one-off, and refuse two; one that never asked for a backup, or whose labels do not work, does not count beside a good one, but a stopped good one never stands in for a running one whose labels do not work, and a stopped one that is used beside a running one without `ballast.enable` gives a warning with both names), `TestStoppedLeftoverIsNotAService` (`snapshots` and `inventory` leave it out beside the one that runs), `TestBadLabelIsNamed`, `TestSkippedContainerDoesNotHideTheService`, `TestInventoryOfASharedName`. `run-dupe.sh` has the refusal live (first run pending). |
| Commands: the repository and the snapshot a restore takes | **Unit-tested (real binary, stand-in engine socket and restic) + Integration-proven (restic only, first run pending)** | `TestFlagsNameTheRepository` (each flag against the labels, down to the password restic gets), `TestDestinationWorksWithoutTheLabels` (two containers with the name, no socket), `TestFlagsThatCannotTakeEffect`, `TestPasswordSecretIsNotRepeated`, `TestRestoreChoosesTheSnapshot` (files, dumps, several services, a renamed one, several hosts, and snapshots of an earlier release or another tool: what is restored, what stderr says, and when nothing is). `TestRealResticRestoreTakesTheRightSnapshot` runs the main ones against real restic, in `run-restic.sh`. **Not proven**: the flags against a real restic. `run-stream.sh` restores a service with dumps only. |
| `ballast snapshots` and `ballast key` when something is missing | **Unit-tested (real binary, stand-in engine socket and restic)** | `TestSnapshotsListsWhatItCan`, `TestKeyWarnsAboutAPasswordSecret` (also with no socket), `TestKeyWithAnEngineThatHangs`. |
| An unknown config key, and a config file that is not there | **Unit-tested (daemon entry point, real binary)** | `TestLoadWarnsAboutUnknownKeys` (no value of a key shows, and a key that starts with `x-` at the top is none), `TestLoadWarnsAboutAMissingFile`, `TestLoadWithoutWarnings` (the example config has none), `TestRun_ConfigWarnings` (one Warning, and every backup goes on), `TestConfigWarningsOnTheCommandLine`, `TestLoadErrorShowsNoValue` (a value of the wrong type is an error with the line and the key, and no value), `TestConfigFromAPipe` (`key`, `identity`, `restore`, `backup` and `daemon` read their config once). |
| The host identity file | **Unit-tested (real processes)** | `TestLoadOrCreateOnAFullDisk` (a write that fails leaves no file), `TestLoadOrCreateReplacesOnlyAnEmptyFile`, `TestLoadOrCreateRace`. **Not proven**: a file system without hard links, and a power loss. |
| Alerts about labels and mounts | **Unit-tested (daemon entry point)** | `TestRun_LabelAlerts` (each problem at its level, and the cases that stay silent), `TestRun_BadScheduleFallsBack` (each schedule that can be wrong: the work goes on, on the fallback), `TestRun_ScheduleWithNoNextRun`. `run-notify.sh` has the alert about a bad schedule arrive at ntfy: **Compile-only (first run pending)**. |
| A scheduled verify that does not pass | **Unit-tested (daemon entry point, stand-in engine)** | `TestRun_ScheduledVerifyAlerts`: a fail, an inconclusive and every way it can end without a record is one Error with the reason, a pass, a muted service and a verify that the daemon's stop cut off send nothing. `TestRun_StopDuringTheTeardown`: a fail that was there before the stop is still an Error, and a channel that never answers does not hold up the stop. What the probe printed is in the record, and not in the alert or the log. `TestRun_NoHostIdentity`: one Error at start when no scheduled verify can run. `run-notify.sh` has the alert of a failed one arrive at ntfy: **Compile-only (first run pending)**. |
| An alert channel that is slow, or does not answer | **Unit-tested** | `TestRun_SlowChannelDoesNotHoldTheWatch`, `TestRun_StopWithAlertsStillQueued` (what is not delivered when the daemon stops is in the log). |
| Credentials in a repository URL | **Unit-tested** | `TestErrorHidesURLCredentials` (restic 0.20.0's own error text, a URL that is not valid included), `TestHideURLCredentialsAnyPassword` (every ASCII character inside a password, with Go's own parse errors), `TestRun_ScheduledVerifyAlerts` (a notification). |
| Multiple services, same schedule alias: `Concurrency=1` serialization | **Integration-proven** | `run-splay.sh`: three services with an artificial `exec.pre` delay, asserting from real whole-second start/end markers that no two services' backup runs ever overlap. |
| Splay-slot distinctness across a fleet (same period alias, different names) | **Unit-tested** | `internal/schedule/schedule_test.go`'s `TestDailySplayDistinctAcrossThreeServices` (three real service names, pairwise-distinct `@daily` slots), extending the existing pairwise `@hourly` test to a small fleet. A real `@daily` wait is impractical for a live itest. |
| `Splay`'s on/off toggle (`BALLAST_SPLAY`) | **Unit-tested** | Was inert (parsed, never read) before this pass -- see "Splay, fixed" under "Bugs found and fixed" below. Now: `internal/config/config_test.go` proves `Load` defaults `Splay` to true (a nil `*bool`, not the bool zero value) and honors an explicit `BALLAST_SPLAY=false`/`splay: false`; `internal/schedule/scheduler_test.go`'s `TestNewDefaultsSplayOnWhenNil`/`TestNewHonorsExplicitSplayFalse` prove `Scheduler` actually reads it; `internal/schedule/schedule_test.go`'s `TestSplayFalse*` prove `Parse(..., splay=false)` lands `@daily`/`@hourly` on the canonical, unsplayed boundary instead of a job-name-derived slot. No live itest: the distinction only matters for a real `@daily`/`@hourly` wait, which the existing splay-slot-distinctness gap above already rules out as impractical here. |
| Splay slots stay the same from release to release | **Unit-tested (golden)** | `TestSplaySlotsNeverMove` compares the next `@hourly`, `@daily`, `@weekly` and `@monthly` run of 204 names, in three windows and five time zones, with the slots v00.07.00 computed. |
| Period aliases across a clock change | **Unit-tested** | `TestSpringChangeDay` and `TestAutumnChangeDay` list the runs on the change day itself. `TestSplayedAliasesOverAYear` walks 2026 for 204 names in five time zones: `@daily` runs once on every date, `@hourly` runs are never more than 61 minutes apart, `@weekly` and `@monthly` miss nothing. `TestNextIsLaterFromAnyTime` starts from every seventh minute around each change, literal cron included. `TestRunThroughTheAutumnChange` drives the scheduler loop through the repeated hour. **Not proven**: a container with `TZ` set on a real change day. A literal cron time inside the hour spring skips does not run that day, as in standard cron. |
| A daemon restarted between midnight and a slot past midnight | **Unit-tested** | `TestDailyRunSurvivesARestart`: the next `@daily` run is the same from every moment before it, for 204 names, three windows and five time zones, on an ordinary day and around both clock changes. |
| A schedule that never fires, or stops advancing | **Unit-tested** | `TestNeverFiringScheduleIsRefused` (April 31 is refused with `ErrNeverFires`, February 29 is not), `TestCollectDueDropsAScheduleThatStandsStill` (one log line, and the other jobs go on), and through the daemon's own entry point `TestRun_ScheduleThatNeverFires` (the service beside it is backed up every minute for an hour, and the daemon stops when told) and `TestRun_ScheduleWithNoNextRun` (a job the scheduler drops raises an Error alert). |
| The host's clock is corrected backward | **Unit-tested** | `TestClockMovedBack` (up to a year back: the next run is within one period, and a step of a minute or less changes nothing), `TestClockMovedBackOnARealClock` (the same with the monotonic reading a real clock carries), `TestRunNoticesTheClockMovingBackWhileItSleeps`. |
| The scheduler and the restic driver log in the configured format | **Unit-tested** | `TestOverlapWarningGoesToTheConfiguredLogger`, and through the daemon `TestRun_SchedulerUsesTheDaemonLogger`. For restic, `TestUnlockWarningUsesTheConfiguredLogger` runs the real binary, as a command and as the daemon. |
| `host_roots` default volume resolution | **Unit-tested + Integration-proven** | Unit: `internal/discovery/volumes_test.go` (default Docker volumes root, a user `host_roots` entry merging with it rather than replacing it, one for the same root in another spelling winning over it, and `/` as an entry). Integration: every fs-backup itest run (`run.sh`, `run-s3.sh`) resolves a named volume with zero `host_roots` configuration, exactly the "add one label" README claim. |
| HKDF password derivation (`internal/secret/derive.go`) | **Unit-tested (golden value) + Integration-proven (indirectly)** | Unit: `internal/secret/derive_test.go`'s `TestDeriveRepoPasswordGoldenValues` pins `DeriveRepoPassword`'s output for a fixed master and three service names against exact base64 strings computed once with this code and hardcoded as constants. This is the tripwire the doc comment's "frozen v1 contract" warning asked for: a regression in the salt, info template, output length, or encoding fails this test immediately instead of silently orphaning every repository. `TestDeriveRepoPasswordDeterministic` and `TestDeriveRepoPasswordDistinctPerService` cover the two properties `ballast key <service>` depends on (same input always reproduces the same password; different service names never collide). `TestLoadMasterRejectsShortMaster` / `TestLoadMasterAcceptsMinimumLength` pin the `minMasterKeyBytes` (32) boundary on both sides. Integration: every itest backup+restore round trip only works if the same derivation reproduces the same password at write and read time, which has succeeded across all four itest suites. |
| Label discovery / parsing (`internal/discovery`) | **Unit-tested + Integration-proven** | Unit: default host-roots merge, `ballast.notify.*` labels including the `tagwright.backup.*` alias, the prefix-conflict error carrying a usable spec (`TestDiscoverPrefixConflictReturnsSpecAlongsideError`), and the global `exclude` list merging with a service's own (`TestDiscoverGlobalExcludeMergesWithLabel`). Integration: `ballast.enable`, `ballast.repo`, `ballast.volumes=none`, and `ballast.stream.<id>.*` end to end (`run-stream.sh`); named-volume mount discovery (`run.sh`, `run-s3.sh`); `ballast.volumes`/`ballast.volumes.exclude` narrowing, `ballast.exclude`, and `ballast.exclude-caches` (`run-volumes.sh`); `ballast.name` service-identity override and the duplicate-service-name rejection rule (`run-dupe.sh`); the `tagwright.backup.*` alias end to end including `tags` and `retention.last` (`run-alias.sh`); the `ballast.*`/`tagwright.backup.*` conflict-rejection rule via both the daemon and the CLI (`run-conflict.sh`); `ballast.password-secret` (`run-password-secret.sh`); and `ballast.repo.path` (`run-repo-path.sh`). Still not covered by any test: individual `retention.hourly`/`.weekly`/`.monthly`/`.yearly`/`.within`/`.keep-tags` label parsing beyond `retention.last` (`retention.daily`'s *outcome* is proven, but not from a label -- see the retention rows above), and the indexed `exclude.<n>` escape hatch (only the CSV `exclude` form has run). |
| Stream / DB-dump path (exec → `restic backup --stdin`) | **Integration-proven** | `run-stream.sh`: a real Postgres `pg_dump` piped through docker exec into restic, restored, and diffed against the original schema + canary row. Also proves the `BALLAST_ENABLE_EXEC` gate and `stream=<id>` snapshot tagging. |
| Stream dump failure path | **Integration-proven** | `run-stream.sh`: a bogus `stream.<id>.command` (`false`) makes the backup abort with a non-zero exit and leaves **no snapshot** behind. This was not true before this test suite found it. See the "Bug found and fixed" section below. |
| S3 backend + credential passing | **Integration-proven (via SeaweedFS)** | `run-s3.sh`: a local SeaweedFS S3 gateway stands in for the S3-compatible endpoint; the destination's `env` map resolves through the same secret → child-process-env → restic path a real S3-compatible destination uses, and the backup, snapshot listing, and restore all work against it, with objects confirmed present in the bucket. |
| Real Cloudflare R2 | **Not yet tested (requires operator credentials)** | R2 is just an S3-compatible endpoint from restic's point of view; SeaweedFS exercises the identical code path (`internal/engine/restic.go`'s `childEnv`, the `s3:` URL scheme, `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` env). What a local S3 server cannot prove: R2-specific network/auth behavior (real TLS endpoint, real R2 account restrictions, R2's actual latency/throughput characteristics). Someone with real R2 credentials should run a manual backup/restore against a throwaway R2 bucket before depending on this in production. |
| SFTP backend | **Integration-proven** | `run-sftp.sh`: a throwaway `atmoz/sftp` server, key-based auth via a fresh itest-only Ed25519 keypair, `strict host-key checking disabled` (a real deployment should pin the real server's host key instead -- this is a throwaway itest server whose host key is regenerated every run). Found and fixed a real production gap: the shipped image had no `ssh` binary, and restic's sftp backend execs one to open the connection -- an `sftp:` destination was accepted as config but every operation against it would have failed with "executable file not found in $PATH". See "SFTP backend needs an ssh client, fixed" below. |
| `ballast.password-secret` override | **Integration-proven** | `run-password-secret.sh`: a real backup + restore round-trips through a service's named secret, and -- the part a mere round-trip can't prove, since it would also pass if the override silently did nothing -- direct `restic` invocations (same binary Ballast bundles) confirm the master-key-derived password (`ballast key`) does **not** open the repository while the named secret's own value does. |
| `ballast.repo.path` override | **Integration-proven** | `run-repo-path.sh`: a real backup lands at the overridden sub-path on the host-visible repos directory (a real restic `config` object found there) and explicitly does **not** exist at the default, un-overridden service-name path; restore round-trips through the same override. |
| Retention / forget, count-based (`keep-last`) | **Integration-proven, outcome asserted** | `run-retention.sh`: a service labeled `ballast.retention.last=3` is backed up five times (each real backup also applies that policy, exactly as production does, see `applyRetention`). The script records the snapshot ID each run produces and asserts the final surviving set is *exactly* the 3 newest (iterations 3, 4, 5), i.e. that `keep-last` forgets the right snapshots, not merely that `forget` exits 0. |
| Retention / forget, time-based, `keep-daily` specifically | **Integration-proven, at the engine level** | `run-retention-time.sh` runs `internal/engine/forget_time_itest_test.go`'s `TestForgetKeepDailyTimeBased` (build-tag `integration`) inside a throwaway container: `restic backup --time` seeds six snapshots across five distinct calendar days (two on one day, to prove the same-day-keeps-only-the-newest bucketing rule, not just a count), then the real `engine.Restic.PlanForget` and `DeleteSnapshots` (one after the other, as `applyRetention` in `internal/orchestrator/retention.go` calls them) are applied with `RetentionPolicy{Daily: 3}`, and the exact surviving snapshot set is asserted by ID (the three most recent distinct days; the earlier of the two same-day snapshots is confirmed forgotten). This is at the engine level, not through Ballast's own CLI, because `BackupRequest` has no way to backdate a snapshot (nor should it). See the file's own doc comment. |
| Retention / forget, time-based, `keep-hourly`/`keep-weekly`/`keep-monthly`/`keep-yearly`/`keep-within` | **Not asserted** | `keep-daily` is now proven at the engine level (row above); the other five time-based dimensions share the identical `internal/engine/restic.go` `PlanForget` code path (one `restic forget --dry-run` invocation built from whichever `--keep-*`/`--keep-within` flags the policy sets) and the identical `TestForgetKeepDailyTimeBased` harness could extend to them, but nothing does yet. This is a smaller, more theoretical gap than before this pass (the code path itself is now exercised, just not every dimension of it), but still a real one. |
| Retention: the commands of an unchanged service | **Unit-tested (golden, stand-in restic)** | `TestArgvOfAnUnchangedService` compares the `backup` and `forget` commands of eleven services with those v00.07.00 ran. The differences are the `host_id=` tag, and that the forget is a dry run with the same policy, followed by a delete by id. |
| Retention: what is deleted is what was checked | **Unit-tested + Integration-proven (restic only)** | `TestOnlyListedSnapshotsAreDeleted`, `TestSnapshotListThatCannotBeTrusted` (a list that fails, or that lacks a snapshot of this run, deletes nothing and fails the run), `TestPlanForgetReadsOnlyAWholeAnswer`, `TestDeleteSnapshots`, `TestDeleteManySnapshots` (30,500 at once, more than one command line takes, one of them gone already). With real restic, `TestRealResticForgetPlanThenDelete`: the plan needs no lock, an empty repository and a policy restic refuses are errors, and a snapshot that is already gone does not keep the others from being deleted. |
| Retention: a run's own snapshot stays | **Unit-tested + Integration-proven (restic only)** | `TestOwnSnapshotIsNeverDeleted` (a snapshot from the future is what the policy keeps: the run keeps its own, deletes the rest, and warns with the name of the later one), `TestRealResticClockWasAhead` (`last=1` and `daily=7`). |
| Retention: `keep-tags` alone | **Unit-tested + Integration-proven (restic only)** | `TestKeepTagsAloneKeepsTheGlobalRules` (the label and the global policy, each alone and both), `TestRealResticKeepTagsAloneKeepsTheNewest` (the newest snapshot survives beside a tagged one) and `TestRealResticKeepTagsOverAPolicyOfNothing` (the same over a global `daily=0`, which by itself fails the run and deletes nothing). |
| Retention held: two streams with one file name, a negative value | **Unit-tested + Integration-proven (restic only)** | `TestLabelsThatHoldRetention` (the run passes, runs no forget, records `retention: null` and says why, and other labels hold nothing), `TestRun_LabelAlerts` (the daemon's Error alert), `TestNegativeGlobalPolicyFailsTheRun`. With real restic, `TestRealResticSharedFilenameKeepsEveryDump` (every dump of three runs is still there) and `TestRealResticNegativeValueDeletesNothing`. `run-stream.sh` has two streams with one file name on the shipped image: **Compile-only (first run pending)**. |
| Two hosts on one repository | **Unit-tested + Integration-proven (restic only, two state folders on one machine)** | `TestNoHostDeletesAnothersSnapshots` goes through every way three hosts can run in three nights, `TestHostsOnOneRepository` spells out the common ones, right after an upgrade and beside a host on the last release too, and says whose snapshots each run deletes, those without a host tag included. `TestSecondHostBesideOneWithoutATag` has a second host run at every mix of times beside a first one that has no tag yet, `TestSnapshotsWithoutATagNeedARecord` goes through what the state folder can hold, from a record as version 00.07.00 wrote it to one that is cut short, and which snapshots each record accounts for. `TestNoMixOfHostsLosesASnapshot` plays thousands of mixes of two or three hosts that save files, a dump or both, on schedules of their own that can overlap, each on the last release, upgraded at a point or new, with runs that fail, are cut off or leave no record, with one policy and with a policy each, and with dumps of different sizes and of one size. One of the hosts can be off for one to seven nights, or run once a week and have a single snapshot. No run of this release deletes a snapshot of a host that may still run, but for the two gaps below. `TestOneHostCleansUpAsBefore` and `TestRebuiltHostCleansUpInTheEnd` compare what is left with what the policy keeps, and `TestAnotherHostIsNamed`, `TestTagThatIsNoHost` and `TestNoHostIdentity` cover the edges. With real restic, `TestRealResticTwoHostsKeepEverySnapshot` (five nights, nothing deleted, both fail from the second on), `TestRealResticOverlappingBackupsKeepEverySnapshot` (one host's backup holds the lock while the other reads its list, in both start orders), `TestRealResticSwappedOrderKeepsEverySnapshot`, `TestRealResticSecondHostInTheDaytime` (a second host at noon beside a nightly one, whose policy keeps as much or less, deletes nothing of it, also when most of the first host's snapshots have no host tag), `TestRealResticSecondHostBeforeTheFirstHasATag` (the same when none of them has one, because the first host has not run since its upgrade or stays on the last release), `TestRealResticRebuiltHost`, `TestRealResticRebuiltHostCleansUp` (the policy reaches the old host's snapshots, and those without a host tag, once it has been silent for a week longer than usual), and `TestRealResticFirstRunAfterAnUpgrade` (a repository without host tags gets normal runs, in the same series, when the run records of the last release are there), and `TestRealResticOldHostThatSavesOnlyADump` (an upgraded host thins out its own files and dumps, and none of the dumps of a host on the last release, also when both ran at the same time). Not covered: two real machines with clocks that differ, what a host on a version without the tag deletes itself, and two hosts with one identity. **Gaps right after an upgrade**, which `TestNoMixOfHostsLosesASnapshot` leaves out by name: a dump of another host that has the stream name, the size and the time of one that this host saved on the last release and that is gone (`looksOwn`), and the snapshots without a tag of a host that backs up less often, when one of this host's own that has no record lies between them (`looksMoreOften`). **Accepted gap**: a host that is in use but has saved nothing for 1.5 times the longest of its last five gaps between backups looks like one that is gone, and the policy of a second host can then delete its snapshots. |
| Symlinked mount | **Unit-tested + Integration-proven (restic only)** | `TestSymlinkedMount` (relative, absolute and chained links, links above the mount, links above a narrower `host_roots` entry, the limit of 40, and every target that must not be followed, ballast's own state folder included, which is now left out of the backup and not saved), `TestSymlinkedMountUnderTheWholeHost`, `TestResolveLinksLeavesOutWhatIsBallastsOwn`, `TestResolveLinksLeavesOutNothingThatResolves`, `TestOwnInImage`, `TestLeftOutPathsAreBallastsOwn` (relative folders too, and data beside the config file is saved), `TestLeftOutPathAloneFailsOnTheLink`, `TestLocalPath`, `TestLoadKeepsTheConfigFilePath`, `TestImageSaysThatBallastRunsInAContainer`, and for `verify.include` `TestVerifyLooksBehindASymlinkedMount` and `TestScheduledVerifyLooksBehindASymlinkedMount`. With real restic, `TestRealResticSymlinkedMountIsRestored`, `TestRealResticVolumeBelowALinkedFolder` and `TestRealResticUnreadableLinkSavesTheRest`. For a container-mode verify see "Container-mode verify: the volumes" below. |
| Prune | **Integration-proven** | `run-retention.sh`: after the keep-last forget above has actually removed data, a real daemon with a short `BALLAST_PRUNE_SCHEDULE` runs prune (`internal/daemon/maintenance.go`'s scheduled path, the same one production uses) and the script confirms from the daemon's own logs that it completed with no error, then re-lists snapshots to confirm the repository is still valid (all 3 survivors still present) afterward. |
| Check | **Integration-proven, including `--read-data`** | `run-retention.sh`: the daemon's `BALLAST_CHECK_SCHEDULE` path runs `Check(ctx, repo, false)` and the script confirms a clean completion from the daemon logs. Separately, so as not to take ballast's word for it, the script also shells out directly to the same `restic` binary bundled in `ballast:itest` and runs `restic check --read-data` against the same repository (using the password `ballast key` derives), confirming "no errors were found" against real pack data. |
| Check of an app whose container is gone | **Unit-tested (real binary, stand-in engine socket and restic) + Integration-proven (restic only)** | `TestFlagsNameTheRepository` and `TestFlagsThatCannotTakeEffect` have the flags of `ballast check` beside those of restore. `TestRealResticCheckWithoutTheContainer`: the record has the `repo_id` it had with the container, a damaged pack is a `fail`, and a wrong path is `inconclusive` and stays empty. The steps at the end of `run-repo-path.sh` do the same on the shipped image, after a real `docker rm`, and have not run yet. |
| The scheduled check that reads the data | **Unit-tested (daemon entry point) + Integration-proven (restic only)** | `TestRealResticScheduledChecks`: with a wrong byte in a pack, the plain check passes, and this one is a `fail` with an Error alert. `TestRun_CheckThatReadsTheData`: which of the two checks run in a month, none without a schedule and one per repository when both come due together. `TestRun_BackupsDuringALongCheck`: while a repository is read for 30 hours, its own backup, a prune, a verify and the plain check wait, and the backups of the others run on time. `TestRun_TheReadWaitsToo`: a read that comes due during a backup or a prune waits for it. `TestRun_AWaitThatDoesNotEnd`: after a day one alert names the job that waits and what it waits for, on either side. `TestRun_RecreatedWhileItsBackupWaits`: a container made anew meanwhile gets its backup, and one only. `TestWaitingAndSlotlessJobsLeaveTheSlot` and `TestCollectDueLeavesOutACoveredJob` hold the scheduler to it. The steps at the end of `run-retention.sh` do the same on the shipped image and have not run yet. |
| What a check records | **Unit-tested (stand-in restic) + Integration-proven (restic only)** | `TestRun_Outcomes`: a real child process for every way a check can end, a cancel and a time limit at each stage included. Errors restic has named are a `fail` whatever ended the check, and a repository nobody could look at is `inconclusive` with the cause, whether the backend, the login or the lock kept restic out. `TestCheckPrintsTheReason`: the command prints the same reason, with and without `--json`. With real restic, `TestRealResticCheckRecords` (locked, gone, wrong password, a pack, an index, a snapshot, a key, a config and a lock file that are damaged, and a REST server that is down, refuses the login, or stops answering at each stage of the check) and `TestRealResticCheckCutOff` (a check of a good and of a damaged repository, each cancelled 40 times as soon as restic has said one of the things it says on its way, and once more while a pack never comes, so that it cannot get to its end). **Not proven**: S3 and SFTP backends, where restic can word a failure differently, the 15 minutes restic goes on trying to reach a backend that is down (the test has it give up after ten tries), and a lock lost during a check, which takes more than 20 minutes and is unit-tested only. |
| Alerts of the scheduled check and prune, and a stop during them | **Unit-tested (daemon entry point, stand-in restic)** | `TestRun_ScheduledCheckAlerts`: the alert has the reason of the record, and only errors in the repository are called a failed check. `TestRun_StopDuringMaintenance`: with five repositories and a channel that never answers, a stop starts on no further repository, is over in 10 seconds, and sends no alert for what it cut short. A failure from before the stop is still one. `TestScheduledPruneFailure_SurfacesToNotifier` and `TestScheduledCheckFailure_SurfacesToNotifier` cover a prune that fails and a check that never starts. A repository that is not there before the first backup sends none of these alerts, see "No Error before the first backup". |
| Repository auto-init guard (`EnsureRepo`) | **Unit-proven (decision logic) + integration-proven (engine behavior)** | The decision is unit-tested without restic: `record.CountSuccessfulRuns` (counts only exit-0 run records under `state_dir/runs/<service>/`, skips failures and unparseable files, treats a missing dir as zero) and `orchestrator.guardAutoInit` (prior successful runs plus an uninitialized destination → a regression error; no history or no `state_dir` → nil, i.e. auto-init as before). The engine behavior is integration-proven by `run-ensurerepo-guard.sh` / `TestEnsureRepoGuard` (build-tag `integration`) against a real restic repository: a new service (nil guard) auto-initializes, and a service whose `Repo.GuardInit` refuses gets that error surfaced verbatim with **no fresh repository created** (asserted by the absence of restic's `config` object on disk). The full production wiring (`orchestrator.RunBackup` building the guard from `d.StateDir`+`spec.Service`, its error riding `reportOutcome` → `courier.LevelError`) is not yet exercised by a live-daemon itest. **Accepted gap**: the guard's signal is `state_dir` run records, so a catastrophe wiping BOTH the destination AND `state_dir` cannot be caught (a previously-backed-up service then looks new); `state_dir` is a persistent named volume in the deployment for exactly this reason. |
| Notification channels actually firing | **Integration-proven (ntfy, end to end through Ballast's own orchestrator) + not yet tested (discord/smtp/webhook)** | `run-notify.sh`: a real `binwiederhier/ntfy` server, a `notifications` channel pointed at it in `notify.itest.yml`, and three real `ballast backup` runs. This is the one itest that exercises the *whole* path other suites don't: `config.ChannelConfig` → `daemon.BuildNotifier` → `orchestrator.reportOutcome` → `courier.Beacon.Notify` → a real HTTP POST → a message actually readable back from ntfy's own JSON poll API, with title, body, and priority all asserted. Also proves the per-service controls: `ballast.notify.suppress=true` produces no message at all, and `ballast.notify.on-success=true` raises a successful backup's message from ntfy priority 3 (default/`LevelInfo`) to 4 (high/`LevelWarning`). Every other itest still configures no `notifications` at all, so courier's built-in `log` fallback fires there instead; `discord`, `smtp`, and `webhook` backends remain untested from Ballast's side (they live in the `github.com/tagwright/courier` module and need a live external endpoint or account this harness doesn't have). `TestNoChannelGetsMoreThanItTakes`, over a stand-in server: an alert of the daemon and one of a backup are cut at 1,500 bytes, never inside a character, and a message to Pushover has 1,024 characters at most. `TestBuildNotifier_LongResticError` does the same for Discord with the alert of a failed backup. **Not proven**: Pushover and Discord themselves. |
| Gatus telemetry sink | **Not yet tested** | Same boundary as the other notification backends: lives in courier, needs a real Gatus push-URL target. No itest configures `telemetry`. |
| Exec pre/post hooks (`ballast.exec.pre`/`.post`) | **Integration-proven (pre-hook path) + unit-tested (post-hook failure path)** | `run-hooks.sh`: a service with both `exec.pre` and `exec.post` labels, each writing a distinct marker file into the volume being backed up. `docker exec` after the run confirms both hooks actually executed inside the container; restoring the resulting snapshot proves the ordering directly (the pre-marker is present in the snapshot, the post-marker is not, because `RunBackup`'s filesystem-backup step runs strictly between the two hooks), which is a stronger proof than a timestamp comparison would be. A second service with a non-zero `exec.pre` confirms the run aborts with **no snapshot written**, and that `exec.post` still runs regardless (`docker exec` confirms its own marker). `TestNotificationTellsOfAFailedPostHook`, over a stand-in runtime: an `exec.post` that fails or hangs leaves the run a pass, and the one notification is a Warning with the error, next to any other warning. A failed run has it too. **Not proven**: a failing `exec.post` against a live container. `exec.pre`/`exec.post`'s `.timeout`/`.user` sub-labels are also unexercised there. |
| Stop-for-consistency (`ballast.stop`, `BALLAST_ENABLE_STOP`) | **Integration-proven** | `run-stop.sh`: a `ballast.stop=true` labeled service. `docker events` watched across a real `ballast backup` confirms the container actually received a `die` event (stopped) followed by a `start` event (restarted), in that order; `docker inspect`'s `State.StartedAt` confirms a genuinely fresh start, not merely "still running"; and the snapshot the backup wrote restores byte-for-byte. Also confirms discovery's grammar rejects `stop=true` combined with a stream backup as incompatible (found a real bug doing this, see "Bugs found and fixed" below). **Not proven**: a direct concurrent-write race (i.e. that data really can't change mid-backup while stopped). The test container has no writer process to race against, so this is still resting on `runBackupSteps`' code structure (fs backup runs strictly inside the stop/defer-start closure) rather than an empirical race demonstration. Also unproven: the `defaultStopTimeoutSeconds` (30s) SIGKILL-after-timeout fallback path itself. The test container responds to `SIGTERM` immediately (`--init` + `exec sleep`), so only the graceful-stop path has actually run. |
| Podman adapter | **Integration-proven (compat API core paths) + partially unproven (see below)** | `run-podman.sh`: a real Podman 5.8 compat API socket (a self-contained nested Podman this itest stands up itself), driving `List`/`Inspect`/`Exec`/`Stop`/`Start`/`Watch` for real through `PodmanRuntime`'s shared `engineClient`. Proven: filesystem backup/restore byte-diffed against the real socket; the `io.podman.compose.*` compose-identity fallback (`podmanComposeIdentity`), specifically its no-`com.docker.compose.*`-present branch, via a real snapshot tag; the daemon's live `Watch` loop discovering a container via a real "start" event and firing a scheduled backup; and `Watch`'s "die or destroy" unregistration path, including the real bug this pass found and fixed (see "Bugs found and fixed" below). **Still not proven**: `Exec` against Podman (no itest here backs up a service via the exec/stream path, e.g. a DB dump, against Podman, only the filesystem-backup path, which never calls `Exec`); `Stop`/`Start` against Podman (no itest sets `ballast.stop=true` against a Podman-backed service, the way `run-stop.sh` does for Docker); the rootless per-user socket default (`defaultPodmanSocket`'s `XDG_RUNTIME_DIR`/`/run/user/<uid>` branches) and the rootful-default branch. This itest always passes an explicit `BALLAST_SOCKET`, so `NewPodman`'s own default-resolution logic has never executed under test, only been read; and `CONTAINER_HOST` env-var socket resolution (`internal/daemon`/`internal/cli`'s `podmanSocket`), which `run-podman.sh` also bypasses via the same explicit `BALLAST_SOCKET`. Also structurally unprovable by any itest here, and worth stating plainly: `engineClient.clientFor` hardcodes `"unix://"+socket` for both adapters, so a Podman deployment whose API is only reachable over TCP (no local socket at all) cannot be pointed at with `BALLAST_SOCKET` today. This is a real adapter limitation, not merely an untested path. |
| Failure paths generally | **Partial** | The stream-dump failure path, the `exec.pre` failure path, the `stop`+stream discovery-rejection path, the `ballast.*`/`tagwright.backup.*` prefix-conflict rejection (`run-conflict.sh`), and the duplicate-service-name rejection (`run-dupe.sh`) are all integration-proven (see above). `exec`/`stop` used without their global gate is enforced by code every non-exec/non-stop itest run implicitly relies on not tripping, but no test deliberately triggers and asserts it. Secret-not-found, wrong repository password, and unreachable-backend failures are untested. |
| Files-mode verify: excluded files | **Unit-tested + Integration-proven (restic only)** | `TestBuildLeavesOutOnlyWhatAnExcludeKeptOut`: the manifest leaves a file out only when an exclude covers it and the snapshot does not have it, and is not written when the snapshot cannot be listed. `TestExcluderPatterns` pins the pattern rules, and `TestRealResticExcludes` compares them with restic's own, for many sets of patterns over one tree, a mount beside a cache tag, a mount of a single file and an excluded folder that cannot be read included. `TestBuildSkipsAnExcludedFolderItCannotRead` and `TestBuildNeverExcludesTheRootItself` pin the last three. `TestRealResticFilesVerify` backs up and verifies: a good backup passes with a pattern, a cache folder or a Latin-1 name, and one without a file fails, whether the restore lost it or the snapshot never had it. `TestRealResticExcludesWithoutAListing`. `TestResticListWholeSnapshot` and `TestLineWriter` (a listing that is cut off or fails is an error). **Not proven**: what a listing of millions of files costs, and a mount that hangs instead of failing: the manifest waits for it. |
| Files-mode verify: names that are not valid UTF-8 | **Unit-tested + Integration-proven (restic only)** | `TestManifestKeepsEveryPath` (a manifest from an earlier release included), `TestRealResticFilesVerify`. |
| Files-mode verify: an empty manifest | **Unit-tested + Integration-proven (restic only)** | `TestFilesModeEmptyManifest`, `TestRealResticFilesVerify`: never a pass. |
| Files-mode verify: a probe that is cut off | **Unit-tested (real processes)** | `TestHostProbeThatIsCutOff`: the timeout is `probe_timeout`, a cancel `cancelled`, with a child in a pipe or in a process group of its own too, and what the probe left running is ended. A child that leaves the probe's process group is not. |
| `verify.expect` over long output | **Unit-tested** | `TestProbeOutputLongerThanTheExcerpt` (up to 1 MiB is searched, longer output with no match is `inconclusive`, in a throwaway container too), `TestExpectMatches` (a match that the cut could have made does not count). |
| Verify of a symlinked mount after the link moved | **Unit-tested + Integration-proven (restic only)** | `TestPathsAreThoseOfTheSnapshot`, `TestRealResticVerifyAfterTheLinkMoved`, and `TestRealResticVerifyOfAnEarlierRelease` for a snapshot that has the link and not the data. For container mode, the next row. |
| Container-mode verify: the volumes | **Unit-tested (stand-in runtime) + Integration-proven (restic only, stand-in runtime)** | `TestContainerModeVolumes`: each volume is filled from the path the backup saved it under, after `host_roots` and symlinks, and one that is not in the snapshot or not backed up makes the verify `inconclusive` before anything is made. `TestContainerModeVolumeLeftOut`: a volume left out by name is empty in the test and named in the record, and every other gap is `inconclusive`, with specs that come from discovery. The probe in both never looks at the data. `TestContainerModeVolumeNotFilled`: files that cannot all be read, and a tar that cannot start, fails, hangs or ends early, are never a pass, and no goroutine stays. With real restic and real tar, `TestRealResticContainerVerify`. `run-verify-live.sh` has a real engine, with its own volumes and the tar of an image: **Compile-only (first run pending)**. |
| Verify: which snapshot `latest` is | **Unit-tested + Integration-proven (restic only)** | `TestLatestIsOfTheKindTheModeRestores`, `TestContainerModeVolumes`, `TestRealResticContainerVerify`: the newest of the kind the mode restores, and never one of the other kind or of another service. A service with several streams gets the newest of them all. `TestFilesModeTestsADump` has files mode for a service that backs up no files: its one dump passes or fails by the probe, and without a probe or with several streams the reason says what to set. Files that are left out by mistake are never a pass. |
| Verify: several at once, and what a crash leaves | **Unit-tested (stand-in runtime, real processes and locks)** | `TestVerifyBesideARunningOne`: a verify that starts at any point of another one takes nothing of it away, and removes what a crashed one left. `TestSweepOfOneVerify` has the rules, and when a container that is left alone is named in the log. `TestFailedTeardownIsFinishedByTheNextVerify` has the leftovers of a failed cleanup, and `TestKilledVerifyIsSwept` a process killed with SIGKILL whose probe goes on. **Accepted gap**: a scratch volume that a hard crash leaves cannot be found through the runtime interface, and a `state_dir` on a network file system is untested. |
| The version of the engine in a record | **Unit-tested (stand-in restic)** | `TestVersionOfAHungRestic`: a restic that hangs costs the record 10 seconds and the version, and the next record asks again. |
| Partial-restore verify: labels (`verify.include`, `verify.include-newest`) | **Unit-tested** | `internal/discovery/verify_parse_test.go`: `TestParseVerifyIncludeValid`, `TestParseVerifyIncludeErrors` (both labels set, either with `container` or `stream-restore` mode, empty, relative, unclean, bad pattern, `/` alone), `TestDiscoverIncludeError`, `FuzzParseVerifyInclude`. `TestLabelSuffixGuardNegative_IncludeSuffixes` in `suffix_guard_test.go` keeps both suffixes in `knownSuffixes` and `docs/LABELS.md`. |
| Partial-restore verify: mapping a container path to the snapshot path | **Unit-tested** | `TestDiscoverIncludeMapping`, `TestDiscoverIncludeMountNotBackedUp` (a path under no backed-up mount warns and is marked unmapped), `TestMapContainerPathBoundary` (longest mount, `/` boundary: `/backupsX/y` does not map through `/backups`) and `FuzzMapContainerPath`. |
| Partial-restore verify: `Engine.List` | **Unit-tested (stand-in restic)** | `internal/engine/restic_list_test.go`: `TestResticListParsesLsJSON`, `TestResticListFailureSurfaces`, `TestDirectChildren`. A stand-in script plays `restic ls --json`, so the parser is proven against the documented output, and the real binary is proven by the real-restic row below. |
| Partial-restore verify: newest selection | **Unit-tested** | `internal/verify/verify_test.go`: `TestNewestMatchPinned`, `FuzzNewestMatch` (the pick is the highest matching name and no non-matching name is picked), `TestPartialNewestPass`, `TestPartialNewestListsTheParent`, `TestPartialStarPatternPicksPullLog` (pins the `/backups/*` trap `docs/LABELS.md` warns of), `TestPartialIgnoresNodesOutsideTheParent`, `TestPartialIncludeExactPath`, `TestPartialIncludeNameIsNotAPrefix`. |
| Partial-restore verify: include escaping | **Unit-tested + Integration-proven (restic only)** | `TestEscapeIncludePinned` and `FuzzEscapeInclude` (an escaped name read back as a `path.Match` pattern matches exactly itself), `TestPartialBracketInName` through the fake engine, and `TestRealResticPartialBracketFolder`, which restores a folder named with `[` through real restic. |
| Partial-restore verify: comparison filtered to the selection | **Unit-tested + Integration-proven (restic only)** | `TestFilterEntriesBoundary`, `FuzzFilterEntries` (no entry outside the selection is kept, none inside dropped, on a `/` boundary), `TestPartialSelectedFileMissingOrAltered`, `TestPartialFilterIgnoresFilesOutsideSelection`, `TestPartialProbe`, and `TestRealResticPartialNewest` (`extra` 0 and `checked` equal to the selected set against real restic). |
| Partial-restore verify: outcomes and faults | **Unit-tested** | `TestPartialNoMatchIsInconclusive`, `TestPartialUnmappedIsInconclusive`, `TestPartialManifestWithNoEntryUnderSelection`, `TestPartialNoManifestIsInconclusive`, `TestPartialRestoreFailureAsBase`, and `TestPartialListFaultsSurface` (a `List` error, a timeout during `List` and a cancellation during `List` each give a non-pass record, never a pass). `TestRealResticPartialNoMatch` proves a no-match leaves no restore and no scratch directory against real restic. |
| Partial-restore verify: record shape | **Unit-tested** | `TestPartialRecordShape` (same member set and types as the base record, `restored.kind` `paths`, `items` the one snapshot path, `dataset` `<service> (files: partial, <path>)`) and `TestPartialChainFromDiscovery` (labels through `discovery.Discover` then `verify.Run`, asserting the include the engine received, the path both `ballast verify` and the daemon's scheduled verify take). |
| Early-exit records satisfy the v1 schema's required members | **Unit-tested, plus a schema pass** | `TestEarlyExitRecordsNameTheirEnvironment` and `wantRequiredMembers` (used by every partial no-restore test) assert `environment.location` and the other required string members are non-empty on every record that ends before a scratch directory exists, in each mode. The emitted records were also validated with billet-evidence's own `validate.py` against `verify.v1.json`. |
| Verify with neither include label (unchanged record) | **Unit-tested (golden)** | `TestDefaultRecordGolden` pins the canonicalized record to a golden captured at the 00.06.01 release commit, and `TestDefaultMakesNoListAndNoInclude` asserts the engine sees no `List` and a nil `Include`. |
| Partial-restore verify against real restic, no socket | **Integration-proven (restic only)** | `run-verify-partial.sh` runs `TestRealResticPartialNewest`, `TestRealResticPartialBracketFolder` and `TestRealResticPartialNoMatch` in a throwaway container with the restic release and checksum the Dockerfile pins, and fails unless each reports pass. It drives `verify.Run` against a real repository seeded with a psc-shaped tree. |
| Restic processes and locks: the engine's retry and sentinels | **Unit-tested (stand-in restic)** | `internal/engine/restic_run_test.go`: `TestRunLockedUnlocksOnceThenRetriesWithWait` (exit 11 twice gives exactly the command, a plain `unlock`, and the command with `--retry-lock 2m`, and no call holds `--remove-all`), `TestRunLockedThenFreeSucceeds`, `TestRunLockedUnlockFailureStillRetries`, `TestStdinBackupNeverRetried` (one call, which waits for the lock), `TestRunNoLockKeepsArgv` (every command that finds no lock runs once with its old argv), `TestResticErrorSentinels` (exit 10, 11 and 12 match `ErrNoRepository`, `ErrLocked` and `ErrWrongPassword`, and nothing else does). |
| Restic processes and locks: cancel and timeout | **Unit-tested (stand-in restic) + Integration-proven (restic only)** | `TestRunCancelSendsTermAndReportsContext`, `TestRunDeadlineReportsContext` and `TestRunCancelKillsAChildThatIgnoresTerm` prove SIGTERM first, the kill after the grace period, and that the error reports the context. `run-restic.sh` runs `TestRealResticLockCancelPathsBackup`, `TestRealResticLockCancelStdinBackup`, `TestRealResticLockCancelRestore` and `TestRealResticLockCancelPrune` against real restic: each cancels the command once it holds its lock, then asserts no lock is left and a delete goes through. |
| Restic processes and locks: a lock left by a killed command | **Integration-proven (restic only)** | `TestRealResticLockKilledPruneIsCleared`: a prune killed with SIGKILL leaves its exclusive lock, and the next backup, snapshots and forget all succeed. |
| Restic processes and locks: never taking a live lock | **Integration-proven (restic only)** | `TestRealResticLockForeignFreshLockSurvives`: a lock made a moment ago under another host name stays after ballast's delete runs a plain unlock and fails with the locked error. `TestRealResticLockWaitsForLiveLock`: a command that finds a lock held by a live restic waits for its release and succeeds. The listing of a snapshot does not wait. `run-retention.sh` has `ballast snapshots` wait on the shipped image: **Compile-only (first run pending)**. **Accepted gap**: the local repository only, so SIGTERM cleanup on S3 and SFTP backends is unproven, and the 30 minute staleness rule is restic's own and is not exercised. |
| `EnsureRepo` treats only exit 10 as no repository | **Unit-tested (stand-in restic)** | `TestEnsureRepoAccessErrorDoesNotInit` (a 403 comes back with restic's text and starts neither the guard nor `init`), `TestEnsureRepoNoRepositoryInitializes`, `TestEnsureRepoGuardRefusalCarriesResticText`, `TestEnsureRepoWrongPasswordDoesNotInit`. |
| A hook or a dump that never ends | **Unit-tested (real client on a stand-in engine socket, stand-in restic)** | `internal/orchestrator/interrupt_test.go`: `TestExecTimeoutEndsTheRun` (a silent and a noisy pre-hook and stream each end the run at their timeout, with exit 1 and an error in the record), `TestHungHookFreesTheWorkerSlot` (the next service is backed up with concurrency 1). `internal/execout/execout_test.go`: `TestCopyVerdict`, `TestCopyEndsWithItsContext`, `TestCloseDrainsAPlainReader`. `run-exec-timeout.sh` has a real engine and a full disk: **Compile-only (first run pending)**. **Not proven**: that the command in the container ends, which ballast cannot make it do. |
| A cut-off dump is never kept as a good one | **Unit-tested (real client on a stand-in engine socket, stand-in restic)** | `TestCutDumpSnapshotIsDeleted` (a timeout, a cancel and a connection to the engine that drops while the dump is running each fail the run and forget the snapshot restic made, and a delete that fails is named in the error), `TestUnreadDumpIsAFailedDump` (the engine reports success on a dump it did not read to its end), `TestStdinBackupNeedsTheWholeDump`. **Not proven**: a connection that drops on a real engine. **Accepted gap**: when the connection drops between two blocks of output, and the command has exited with 0 before ballast asks the engine about it, that looks like the dump's normal end, and ballast keeps the snapshot. The same goes for a proxy that loses the last output of a command that has ended. |
| The license texts in the image | **Unit-tested (real ballast binary) + the image Compile-only (first run pending)** | `scripts/licenses.sh` collects them in the image build from the modules `go version -m` finds in the two binaries, and stops the build at a module that has none. `TestLicensesOfTheBallastBinary` compares the notice of the real ballast binary with the modules Go's own reader finds in it, and takes each part away in turn to see the check fail. `TestLicensesOfOtherModules` has a module with no license, one that is replaced, one that cannot be downloaded and a file that is no Go binary. `run.sh` runs the same check on the files in the built image, with the shipped restic, and checks the source label. |
| The engine fails while a dump is running | **Unit-tested (stand-in restic)** | `TestStreamEngineFailsFirst` (a silent and a noisy dump: the run ends in seconds and the record holds the engine's text), `TestStdinBackupEndsWithItsChild`. Run under the race detector, since the copy of the dump is still in its read at that point. |
| A hung command in a throwaway verify container | **Unit-tested** | `TestStreamRestoreHungCommand`: a hung probe is `probe_timeout`, a hung import `restore_timeout`, a cancel `cancelled`, and everything created is torn down. The reason names the limit and never quotes the stderr of the command, for which `TestCauseLeavesOutTheStderr` is the proof one level down. |
| The reason of an inconclusive verify | **Unit-tested (stand-in engine and runtime)** | `TestInconclusiveNamesTheCause`: each step that can end a verify without a verdict names the step, its volume, image or snapshot, and the cause: the time limit, a cancel, a locked repository, no repository or a refused password. `TestPartialListFaultsSurface` has the listing of a partial verify. |
| `exec.post` after a cancel | **Unit-tested** | `TestCancelStillRunsThePostHook`: the hook runs, and one that hangs is given up on at its own timeout. `TestPostHookWithTimeoutZeroIsGivenUpOn`: a timeout of `0` on the label is a limit of five minutes. |
| `ballast.stop`: the container is started again | **Unit-tested** | `TestStopThatFinishesLateIsFollowedByAStart` (a stop that ends after its limit, or after the engine gave up on it: the start is repeated until the container has started again, and a run that never sees that says the container may be down), `TestStoppedContainerIsAlwaysStarted` (a cancel during the stop, a stop that fails, a later panic), `TestCancelSeesTheStopThrough`, `TestCancelEndsTheManifestPass` (hashing stops in the middle of a file), `TestRunBackupSteps_FailedRestartSurfaces`. **Not proven**: a real engine that takes over a minute to stop a container. |
| `ballast.stop` on a container that is not running | **Unit-tested** | `TestStopLeavesAStoppedContainerAlone` (exited, created and dead: no stop and no start, the run succeeds, and it warns in the log and to the notifier, but not past `notify.suppress`), `TestInspectFailureFailsBeforeTheStop`. |
| An interrupted command | **Unit-tested (real binary, stand-in engine socket and restic)** | `internal/cli/interrupt_test.go`: `TestInterruptedBackupStartsTheContainer` (SIGINT and SIGTERM: the container is started and the exit code is 1), `TestSecondSignalKills`, `TestDaemonStopsOnSignal`, `TestRepeatedSignalLeavesTheDaemonItsCleanup` (three signals, and the daemon still starts the container and exits 0), `TestHangupIsNotTheEnd` (SIGHUP ends neither a command nor the daemon). `run-interrupt.sh` has a real engine and a real restic: **Compile-only (first run pending)**. |
| Partial-restore verify on the shipped image (`run-verify-live.sh`) | **Integration-proven** | It asserts a pass with the partial `dataset` and one `restored.items` for `verify.include-newest`, `inconclusive` with a non-zero exit for a pattern that matches nothing, and the full-restore record with neither label. |

## Bugs found and fixed

Writing the stream-dump failure-path check (`run-stream.sh`'s bogus
`stream.<id>.command` case) found a real bug: a stream dump that exited
non-zero could still leave a written snapshot in the repository, because
`os.Pipe` (what Go's `os/exec` wires a generic `io.Reader` `Stdin` through)
has no way to signal "the writer errored" to the reading end, only a plain
close, indistinguishable from a clean EOF. `restic` would see that as a
normal (if short or empty) end of input, commit a snapshot, and exit 0,
while the *Go-level* stdin-copy error still surfaced as `engine.Restic
.Backup`'s own returned error, discarding the real snapshot ID along with
it, so nothing could clean it up.

Fixed in `internal/engine/restic.go` (`Backup` now parses the summary out of
restic's stdout regardless of whether the invocation itself reported an
error, so a real `SnapshotID` comes back alongside the error when restic
wrote one anyway) and `internal/orchestrator/backup.go` (`runStreamBackup`
uses that to delete the snapshot via `engine.Engine.DeleteSnapshots`
before returning the dump's failure). See the commit history for the full
explanation; `run-stream.sh`'s failure-path check now asserts zero snapshots
land after a failed dump, and would catch a regression.

Writing `run-retention.sh`'s final `restic check --read-data` step found a
second thing worth recording, though it was a bug in the *harness script*,
not in Ballast itself: the first draft mounted the repository directory
read-only (`:ro`) for that direct `restic` invocation, on the reasoning that
`check` never writes snapshot or pack data. `restic check` still takes an
exclusive repository lock for its duration, which requires writing a lock
file under `<repo>/locks/`; against a read-only mount that write fails and
restic retries forever with growing backoff, hanging indefinitely instead of
producing a clean error. Fixed by dropping `:ro` from that one mount in
`test/integration/run-retention.sh`. Worth remembering operationally too:
nothing in Ballast's own engine or daemon code assumes a writable repo mount
for `check` (`internal/engine/restic.go`'s `Check` issues a plain `restic
check [--read-data]`), so a real deployment that mounts a repository
read-only for defense-in-depth would hit the identical hang.

Writing `run-stop.sh`'s stop+stream incompatibility check found a third bug,
this time a real one in Ballast itself, not a harness artifact: setting both
`ballast.stop=true` and a `ballast.stream.<id>.*` label on a container is
supposed to be rejected at discovery (`internal/discovery/discovery.go`'s
`validate` correctly returns an "incompatible" error for it), but `ballast
backup <service>` reported a generic "service ... not found" instead of that
error. `discovery.Discover`'s own doc comment promises a validation error is
"surfaced to the caller so it can alert", and every CLI call site that looks
up a single service by name (`internal/cli/deps.go`) matches a container by `BackupSpec.Service`
*before* checking the error, expecting `Discover` to hand back a non-nil
spec alongside a non-nil `validate()` error. `Discover`'s final branch
returned a `nil` spec instead, so those call sites' `if s == nil { continue
}` silently skipped straight past the very container being looked up, and
the real validation error (label conflicts, `stop`+stream, exec/stop used
without its gate, anything `validate()` rejects) was discarded in favor of
a misleading "not found". The daemon's own discovery pass
(`internal/daemon/watch.go`'s `discoverOne`) never hit this, since it only
checks the error and never needs the spec on that path, which is exactly
why it shipped unnoticed. Fixed in `internal/discovery/discovery.go` by
returning `spec` (not `nil`) alongside the `validate()` error.

Auditing `internal/discovery` and `internal/daemon` for this pass's breadth
tests, before even running anything, found the exact same class of bug a
second time at a different point inside `Discover`, plus two more real
bugs, none caught by any prior itest because none of them had ever labeled
a container to trigger the conditions:

**Fourth bug**: `normalizeLabels`' own conflict error (the same suffix set
to different values under `ballast.*` and `tagwright.backup.*`) made
`Discover` return a `nil` spec too, the identical failure mode the third bug
above already fixed for `validate()`'s errors, just one call earlier, before
a spec is even built. `run-conflict.sh` (written to prove the conflict is
rejected at all) caught it immediately: `ballast backup <service>` reported
"not found" instead of the real conflict. Fixed in
`internal/discovery/discovery.go` the same way as the third bug: `Discover`
now resolves a best-effort `Service` identity from what doesn't depend on
`norm` (the compose-service and container-name fallbacks in
`resolveServiceName` both work against a `nil` map) and returns it alongside
the error.

**Fifth bug**: `config.Config.Exclude` (documented on the struct itself as
"the global glob-exclude list, additive to any per-service `ballast.exclude`
labels", parsed from `BALLAST_EXCLUDE` or `ballast.yml`, with its own env
overlay code and default-handling) was never actually merged into any
service's `BackupSpec.Excludes` anywhere in the codebase. A fully wired,
fully documented setting that silently did nothing; nothing in the itest
suite ever set it, so nothing ever noticed. Found while auditing
`internal/discovery/discovery.go` for the `run-volumes.sh` excludes tests,
not by a failing test (this one wasn't itest-covered before the fix either,
see `TestDiscoverGlobalExcludeMergesWithLabel`). Fixed by merging
`cfg.Exclude` with the service's own `ballast.exclude`/`ballast.exclude.<n>`
in `Discover`.

**Sixth bug**: a die/destroy lifecycle event silently unregistered a
service's scheduled job. `internal/daemon/registry.go`'s
`unregisterContainer` removed it from both of `registry`'s maps and
cancelled the scheduler entry, but logged nothing at all. `register` already
logs on the way in, both the normal case (implicitly, via the scheduler) and
the duplicate-rejection case (explicitly); the corresponding way out had no
observable trace, so an operator watching the daemon's logs after a
container disappeared would see nothing until the next scheduled fire
silently never happened. Found while designing `run-watch.sh`'s removal
assertion, which needed exactly this signal to know *when* the
unregistration had actually taken effect rather than guessing from a fixed
sleep. Fixed by having `unregisterContainer` return the service name it
actually removed, and `watch.go`'s `handleEvent` logging
`"daemon: service unregistered"` when it isn't empty.

**Seventh bug, fixed this pass**: `config.Config.Splay` -- documented on
the struct itself as turning "the deterministic per-service splay of period
aliases ... on or off", parsed from `BALLAST_SPLAY` with its own env-overlay
code -- was never actually read by `internal/schedule` or `internal/daemon`:
the four period aliases (`@hourly`/`@daily`/`@weekly`/`@monthly`) were
always splayed regardless of the setting. This was found and deliberately
left as a documented gap by the prior pass (the analysis is still preserved
in git history), specifically because wiring a plain `bool` up naively would
have made the field's own zero value (`false`) silently *disable* the
anti-stampede splay by default, contradicting every doc comment describing
the feature -- a real design decision, not a mechanical fix, at the time.

Fixed this pass by changing `Splay` from `bool` to `*bool` in
`internal/config/config.go`: `nil` means "never set" and `applyDefaults`
resolves it to `true` (splay stays on by default, preserving today's
behavior exactly), while an explicit `splay: false` in `ballast.yml` or
`BALLAST_SPLAY=false` now actually reaches a concrete `false`.
`internal/schedule/scheduler.go`'s `Config` gained the identical `*bool`
field (same nil-means-true default), `Scheduler` resolves it once in `New`
into a concrete `splay bool`, and `schedule.Parse` gained a `splay bool`
parameter: when true, it behaves exactly as before (the four aliases land
on a job-name-derived slot inside the configured window); when false, it
falls through to `parseCron`, which -- for these particular strings --
means robfig/cron's own descriptor support, landing each alias on its
canonical, unsplayed boundary (top of the hour, midnight, Sunday midnight,
the 1st at midnight) instead. `internal/daemon/daemon.go`'s
`schedulerConfig` carries `cfg.Splay` straight through. See
`internal/config/config_test.go`, `internal/schedule/schedule_test.go`'s
`TestSplayFalse*`, and `internal/schedule/scheduler_test.go`'s
`TestNewDefaultsSplayOnWhenNil`/`TestNewHonorsExplicitSplayFalse` for the
tests proving both the default and the override actually take effect.

**Eighth bug, fixed this pass**: writing `run-sftp.sh` found that an
`sftp:user@host:path` destination -- accepted as config with no validation
at all, since `Destination.URL` is deliberately opaque, engine-native
syntax Ballast never parses -- could never actually work in the shipped
image. restic's sftp backend execs the `ssh` binary on `PATH` to open the
connection, and the production `Dockerfile`'s `alpine:3.20` runtime stage
installed nothing but the bundled `restic` binary itself, `ca-certificates`,
and `tzdata`. Every operation against a real `sftp:` destination would have
failed with "ssh: executable file not found in $PATH", silently (no
validation catches it; the failure only ever appears live, mid-backup).
Fixed by adding `openssh-client` to the `Dockerfile`'s `apk add` line, with
a comment explaining why it's there (Ballast itself never execs `ssh`;
restic does, underneath it). `run-sftp.sh` is what actually proves the fix:
a real backup and restore against a throwaway `atmoz/sftp` server, with
files confirmed to land on the server's own filesystem independent of
Ballast's view.

Writing `run-password-secret.sh`'s direct-`restic`-invocation proof (that
the master-key-derived password is correctly rejected, and the named
secret's own value is correctly accepted) found the exact same harness-only
bug `run-retention.sh` had already found and fixed once, in a different
script: a `:ro`-mounted repository directory makes any `restic` command
that takes a lock (which `restic snapshots` does by default, same as
`check`) hang forever retrying a lock-file write that can never succeed,
rather than surfacing a clean error. Not a bug in Ballast -- neither
`internal/engine/restic.go` nor any real Ballast operation ever needs to
run `restic` against a read-only repository mount -- but a real trap for
any one-off diagnostic `restic` invocation against a repo Ballast itself
manages. Fixed by adding `--no-lock` to `run-password-secret.sh`'s two
direct `restic snapshots` checks (the more correct fix here specifically,
since both are one-shot read-only diagnostics that don't need real lock
coordination at all, rather than dropping `:ro` the way `run-retention.sh`
did for its `check --read-data`, which does need to be able to write).

**Ninth bug, found and fixed running the Podman adapter against a real
socket for the first time**: `github.com/tagwright/core/runtime/engine.go`'s `mapEventAction`
(the shared code both `DockerRuntime` and `PodmanRuntime` use to normalize
the runtime's raw lifecycle-event action into Ballast's `EventType`) only
recognized `events.ActionDestroy` ("destroy") as a container-removal event.
Confirmed directly against a live Podman 5.8 socket, not merely inferred
from documentation (`curl --unix-socket <sock> http://localhost/v1.41/events`
while removing a container): Podman's compat API emits `"Action":"remove"`
for container removal, never `"destroy"`, a real, undocumented divergence
from Docker's own event vocabulary, not a Podman bug (Podman's own native
`podman events` output shows the identical "remove" verb, so this is
Podman's real behavior, not a compat-layer quirk). Docker itself always
fires `"die"` before `"destroy"` when a running container is force-removed,
and `internal/daemon/watch.go`'s `handleEvent` then unregistered a
service on `EventDie` alone (it no longer does, since a container that stops keeps its backups), so the common "remove a running,
daemon-registered container" case happened to still work by accident on
Podman even before this fix. The real gap: a container already stopped
*before* the daemon starts watching (discovered via the initial
`List(All:true)` pass in `discoverAll`, not a live "start" event, since
`discoverOne` never filters by `Container.State`) and then removed fires
only `"remove"`, with no `"die"` to fall back on. Its scheduled job leaked
forever, silently, with the daemon's own logs showing nothing at all.
Reproduced deliberately before fixing (a pre-fix build, built by stashing
the fix, produced zero unregistration log output for this exact sequence)
and confirmed fixed after (the identical sequence against the fixed build
produced `"daemon: service unregistered" ... event=destroy` as expected).
Fixed by mapping both `events.ActionDestroy` and `events.ActionRemove` to
`EventDestroy`; a real Docker daemon has never been observed to emit
`ActionRemove` for a container (only for other resource types, per
`moby/moby`'s own event vocabulary), so widening the match costs the
integration-proven Docker path nothing. `github.com/tagwright/core/runtime/engine_test.go`'s
`github.com/tagwright/core/runtime.TestMapEventActionDestroyAndRemoveBothMapToEventDestroy`
pins this at the unit level (the adapter and its test moved to core with the
drop of ballast's embedded `pkg/runtime`); `run-podman.sh`'s final step
reproduces the live scenario end to end against a real socket.

## Running the harness in a throwaway dind

Start the daemon with
`docker run -d --name ballast-dind --privileged --label autogatus.enable=false --memory 4g --memory-swap 4g -e DOCKER_TLS_CERTDIR= -v ballast-dind-target:/var/lib/docker docker:dind`
(create the volume with `--label org.techgaud.reap=ttl` so it is reused and
reaped). `docker:dind` exports `DOCKER_HOST=tcp://docker:2375`, so run inner
commands as `docker exec -e DOCKER_HOST=unix:///var/run/docker.sock ballast-dind ...`.
Install the scripts' needs with `apk add --no-cache bash openssl`, stream the
tree in with `tar --exclude=.git -cf - . | docker exec -i ballast-dind tar -xf - -C /w/ballast`,
then run `test/integration/run-s3.sh` or `test/integration/run-all.sh` with bash, using docker exec with the working directory set to /w/ballast.
The scripts bind-mount the dind's own socket, never the host's.

## What's still unproven, bluntly

- **Real R2.** The local S3 server proves the code path; it does not prove R2 itself. Run
  a manual backup/restore against a throwaway R2 bucket before trusting a
  production R2 destination.
- **Time-based retention beyond `keep-daily`** (`keep-hourly`/
  `keep-weekly`/`keep-monthly`/`keep-yearly`/`keep-within`). `keep-last` is
  proven with an exact surviving-set assertion (`run-retention.sh`), and
  `keep-daily` is now proven too, at the engine level, with synthetic
  timestamps (`run-retention-time.sh`, see the coverage matrix). The other
  five time-based dimensions share the identical `PlanForget` code path but
  have no test of their own extending the same technique to them.
- **Discord, SMTP, webhook notification delivery, and Gatus telemetry.**
  ntfy delivery is now integration-proven end to end through Ballast's own
  orchestrator (`run-notify.sh`); the other three courier notification
  backends and the Gatus telemetry sink still need a live external endpoint
  or account this repo-local harness doesn't have.
- **An `exec.post` that fails, live.** `run-hooks.sh` proves
  `exec.pre` failing aborts the run (no snapshot, `exec.post` still runs),
  but no itest gives `exec.post` itself a *failing* command. That the run
  passes with a Warning then is unit-tested over a stand-in runtime. The
  `.timeout` sub-labels are proven against a stand-in engine only, and
  `.user` is unexercised.
- **`ballast.stop`'s concurrent-write race and SIGKILL-after-timeout
  path.** `run-stop.sh` proves the container is genuinely stopped (a real
  `docker events` `die`) and restarted (`start`, a fresh `State.StartedAt`)
  around the backup, and that the resulting snapshot restores correctly.
  It does not (and structurally cannot, without a real writer process to
  race) prove data can't change mid-backup while stopped. That still
  rests on `runBackupSteps`' code structure, not an empirical race. The
  test container also responds to `SIGTERM` immediately, so the
  `defaultStopTimeoutSeconds` (30s) SIGKILL fallback path has never
  actually fired under test.
- **Podman, partially.** No longer entirely untested beyond compiling:
  `run-podman.sh` now proves filesystem backup/restore, the
  `io.podman.compose.*` compose-identity fallback, and the daemon's watch
  loop (`start` discovery and the `remove`-as-destroy unregistration
  path, including the real `mapEventAction` bug this pass found and fixed
  see "Bugs found and fixed") against a real Podman 5.8 socket. Still
  genuinely unproven: `Exec`/`Stop`/`Start` against Podman (no itest here
  exercises a stream/DB-dump backup or `ballast.stop` against a
  Podman-backed service, only Docker); `NewPodman`'s own rootless/rootful
  default-socket resolution and `CONTAINER_HOST` env parsing (every itest
  run passes an explicit `BALLAST_SOCKET`); and, structurally, any Podman
  deployment reachable only over TCP rather than a local socket, since
  `engineClient.clientFor` hardcodes a `unix://` scheme for both adapters.
- **Exec/stop used without their global gate, and secret/backend
  failures.** `run-stop.sh`'s `stop`+stream incompatibility and
  `run-conflict.sh`'s prefix conflict are now both deliberately triggered
  and asserted (the latter is also what found the fourth bug above). Still
  untriggered: a `ballast.stop`/`ballast.exec.*`/`ballast.stream.*` label
  used with `BALLAST_ENABLE_STOP`/`BALLAST_ENABLE_EXEC` left at its
  default-false. Secret-not-found, wrong repository password, and
  unreachable-backend failures also remain untested.
- **Individual retention label parsing beyond `retention.last`.**
  `run-retention.sh` proves `keep-last` end to end, and `run-alias.sh`
  additionally proves `retention.last` parses through the
  `tagwright.backup.*` alias. `retention.daily`'s *outcome* is now proven
  too, at the engine level (`run-retention-time.sh`), though not through a
  label -- it drives `engine.Restic` directly with a
  `RetentionPolicy{Daily: 3}` built by hand, not through
  `discovery.parseRetention` reading a `ballast.retention.daily` label off
  a container. `retention.hourly`/`.weekly`/`.monthly`/`.yearly`/`.within`/
  `.keep-tags` label parsing still has no test of its own, and none of the
  six dimensions is proven to parse correctly *from a label* the way
  `retention.last` is.
- **The indexed `ballast.exclude.<n>` escape hatch.** `run-volumes.sh`
  proves the CSV `ballast.exclude=<glob>` form end to end; the mutually
  exclusive indexed form (and the "setting both is a validation error" rule)
  has no itest of its own.
- **SFTP host-key pinning.** `run-sftp.sh` proves the SFTP backend and
  key-based auth work end to end, but disables strict host-key checking
  (`StrictHostKeyChecking no`, `UserKnownHostsFile /dev/null`) since the
  throwaway `atmoz/sftp` server's host key is regenerated every run. A real
  deployment should pin the real server's host key in its own `~/.ssh`
  config rather than copy the itest's disabled checking; nothing here
  proves Ballast (or restic) behaves correctly against a *mismatched* host
  key, only that a correctly-configured connection works.
