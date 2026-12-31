# Label reference

This is the complete set of labels Ballast reads off a container. A test keeps
it in step with the code (`internal/discovery/*.go`).

## Prefixes

Every label below is written with the `ballast.` prefix. `tagwright.backup.`
is accepted as an identical alias for every one of them: `ballast.repo` and
`tagwright.backup.repo` mean exactly the same thing. A label under any other
namespace (`backup.*`, `com.example.*`, anything that is neither `ballast.`
nor `tagwright.backup.`) is not Ballast's and is silently ignored.

You can mix the two prefixes on the same service, but not on the same key:
setting both `ballast.repo` and `tagwright.backup.repo` to the *same* value
is fine, and setting them to *different* values is a validation error (the
service is skipped and the conflict is reported), since there is no silent
precedence between the two.

An unrecognized *suffix* under Ballast's own namespace is different, because
it is almost always a typo (`ballast.retenton.last` for
`ballast.retention.last`) or a label from a newer Ballast version. Ballast
does **not** silently ignore it and does **not** skip the service over it.
The daemon raises a loud alert (a Warning-level notification and a log line)
naming the unrecognized suffix, and the service is still backed up under its
recognized labels. The alert exists so an operator who believes they set a
policy never learns, months later, that the mistyped label did nothing; the
backup keeps running so a typo never silently costs a working backup.

A mistyped `ballast.enable` is the one typo that does cost the backup. So a
container that has no `ballast.enable` value, but does have an unrecognized
label (`ballast.enabled`), gets an Error-level alert that says it is not backed
up. Set `ballast.enable` to `"false"` to say that is intended. Recognized labels
without `ballast.enable` raise nothing, so a template can carry them.

## Alerts about labels

The daemon says what is wrong with a container's labels once for each container,
and once more at each start of the daemon. A container that crashes and starts again
says nothing new. One that is made anew in its place does:

- **Error**, when the service is not backed up: a value that does not parse, a
  combination that is not allowed, a mistyped `ballast.enable`, or a service
  name another container already has.
- **Error**, when a schedule does not work. The service is still backed up, on
  the global schedule. A global schedule that does not work falls back to
  `@daily`, and `prune_schedule` and `check_schedule` to `@weekly` and
  `@monthly`. With a `check_read_data_schedule` that does not work, that check
  does not run.
- **Error**, when the labels put old snapshots at risk: two streams with one
  file name, or a negative retention value. The service is still backed up, and
  none of its old snapshots are deleted until the label is fixed.
- **Warning**, when the service is backed up without all of what the labels or
  mounts ask for: an unrecognized label, a mount no `host_roots` entry covers,
  or a `ballast.volumes` token that matches nothing.

`ballast.notify.suppress` does not mute these. Use `ballast.volumes.exclude` to
leave out a mount on purpose, and the alert about it goes too.

A key in `ballast.yml` that Ballast does not know, and a config file that is
named but does not exist, are one **Warning** when the daemon starts. Backups go
on without what an unknown key asks for. A key at the top that starts with `x-`
gives no warning, so YAML anchors can live there. Without the file there are no
destinations, so every backup fails until it is there. The commands warn on
stderr too.

If two containers have the same service name, the one that is running is backed
up. If both run, the first one keeps the name. When it stops, the other one is
backed up instead if it is running, and an alert says that the stopped one is no
longer backed up. When it is removed, the other one is backed up even if it is
stopped. An alert about a duplicate name comes once for each pair of containers.
Containers made by
`docker compose run` carry the labels of their service and are always left out.
The commands pick a container in the same way, except that two running ones with
the name are an error that lists them. When the one that asks for a backup is stopped,
and one that runs has the name and other `ballast.*` labels but no `ballast.enable`,
as after a typo in it, they use the stopped one and warn on stderr.

A container that stops is still backed up on its schedule, until it is removed. Its
files are saved as they are. A dump needs a running container, so its run fails and
sends an Error. With `ballast.stop` the backup is made, and a Warning says that the
container is not running. The log has `daemon: container stopped, its backups go on`
when it stops. The same holds for a container that is made anew and does not start.
Ballast lists the containers ten seconds after one that it backs up is gone, and once
an hour, and takes in a stopped one when no other container has its service name.

A service is dropped when its container is removed, and there are two ways to tell:

- The daemon logs `daemon: service unregistered` with the name of the service.
- `ballast snapshots <service>` shows when it was last backed up.

Each time a service is registered, at the start of the daemon or for a container that
is made anew, the log has `daemon: service registered` with the container and the
schedule that is used.

## A backup that was missed

When Ballast or the container was not there at the scheduled time, one backup runs ten
minutes after it is back. It does not matter how many were missed. If the next regular
one comes sooner, that one does the work. The log says
`daemon: a backup was missed, it is made up for`, with the time as `runs_at`. The run
then reports itself as any other does, with the trigger `schedule`.

- Ballast tells that a backup was missed from the newest run record of the service
  under `state_dir`, good or failed. Records of another host and records with a time
  in the future do not count.
- For a service without a record, it counts from when Ballast first saw it. So a new
  service on a machine that is off each night is backed up too. Ballast keeps that time
  in `first-seen/<service>` under `state_dir`.
- A run that failed is not a missed one, since it sent its Error. A backup that was
  running when Ballast was stopped has failed too. One that was cut off by a kill or a
  power cut left no record, so it is made up for.
- Without a `state_dir`, nothing is made up for.
- After a change of the schedule, a slot of the new one can lie between the last run
  and now. That gives one extra backup.
- A service with `ballast.stop` is not made up for, since that would stop its
  container outside its schedule. A Warning says which backup it was and when the
  next one is.
- Prune, the checks and the restore test are not made up for. No backup is lost by
  one, and the next slot does the same work.

## Checks on a schedule

These are keys of `ballast.yml` and not labels. They hold for the repositories of all
services.

| What runs | Key | Variable | Default |
|---|---|---|---|
| `restic check`. It checks the structure of each repository and does not read the backed-up data. | `check_schedule` | `BALLAST_CHECK_SCHEDULE` | `@monthly` |
| `restic check --read-data`. It reads all of the data and finds a file that has gone bad on the disk. | `check_read_data_schedule` | `BALLAST_CHECK_READ_DATA_SCHEDULE` | off |

The second check reads every repository whole. That can take hours, and many storage
providers bill for it, so it is off until you set it. When both checks come due at the
same time, only the one that reads the data runs. The same alias for both, such as
`@monthly`, is the same time. Each check goes through the repositories one after the
other, writes a record for each, and sends an Error alert for one that is not a pass.

restic lets nothing else use a repository during a check. While the data is read:

- **The backup of that repository waits.** It starts when its check ends. If the
  next backup comes due while one still waits, that one is left out. So a repository
  that takes more than a day to read misses a backup. A container that is made anew
  while its backup waits gets that backup too.
- **All other backups run on time.** This check does not count for `concurrency`, so
  restic can run twice at once and needs the memory for it.
- **Prune, a scheduled verify and the plain check wait too.**
- **A command you run by hand does not wait as long.** `ballast backup` of that
  service gives up after two minutes and says that the repository is locked.

The check in turn waits for a job that is already at the repository. When a job has
waited for a day, on either side, one Error alert says which job it is, what it waits
for and what to do. For the backup and the verify of a service, `notify.suppress`
mutes it.

`check_schedule` works differently. That check is short and takes one of the
`concurrency` places. With the default of 1, a backup that comes due starts when the
check of all repositories has ended. With more, a backup of the repository that is
being checked waits for the check to end, and the other repositories go on.

There is no time limit on either check. When Ballast stops, a check that runs is cut
off, without an alert, and the next one is at the next scheduled time.

## Table

| Label | Type | Default | Description |
|---|---|---|---|
| `enable` | bool | `false` | Opts the service in. Every other label is ignored unless this is `true`, except that an unrecognized one raises an alert when this is not set. |
| `name` | string | compose service name, else container name | Pins the identity used for service naming, repository path, and the master-key-derived repo password. Set this before renaming a service if you want to keep its backup history; see [docs/RECOVERY.md](RECOVERY.md). A single name: it may not contain `/` or `\`, and may not be `.` or `..`. |
| `repo` | string | `default_destination` from `ballast.yml` | Selects a destination by name from the `destinations` map in `ballast.yml`. |
| `repo.path` | string | resolved service name | Sub-path within the destination's repository namespace. `/` is allowed inside it, but a `..` segment is rejected. `shared` and `/shared/` are one repository. Services that share a repository are backed up one after the other, also with a higher `concurrency`. |
| `password-secret` | string (secret name) | unset | Names a secret holding this service's repository password directly, bypassing master-key derivation. A single name, with the same rule as `name`. The master key does not open such a repository, so back the secret up off the host. See [RECOVERY.md](RECOVERY.md#how-repository-passwords-are-derived). |
| `volumes` | CSV of tokens, or `none` | all eligible mounts | Restricts filesystem discovery to the listed mounts. A bare token matches a named volume's name; a token starting with `/` matches a mount's container-side destination. `none` disables filesystem backup for this service entirely (streams and hooks still run). |
| `volumes.exclude` | CSV of tokens | none excluded | Same token grammar as `volumes`, but drops matches instead of selecting them. Applied after `volumes` narrows the set. |
| `exclude` | CSV of restic glob patterns | none | Paths to exclude from the backup. Mutually exclusive with `exclude.<n>`; setting both is a validation error. |
| `exclude.<n>` | string, indexed (`exclude.0`, `exclude.1`, ...) | none | Escape hatch for a single exclude pattern that itself contains a comma. Ascending index order; mutually exclusive with `exclude`. |
| `exclude-caches` | bool | `true` | Honors `CACHEDIR.TAG` to skip cache directories. |
| `retention.last` | int | `0` (unset) | Keep the last N snapshots regardless of time bucket. A negative value here, or in any label down to `retention.yearly`, is not a rule. It raises an Error alert, and no old snapshots are deleted until it is fixed. |
| `retention.hourly` | int | `0` (unset) | Keep N hourly snapshots. |
| `retention.daily` | int | `0` (unset) | Keep N daily snapshots. |
| `retention.weekly` | int | `0` (unset) | Keep N weekly snapshots. |
| `retention.monthly` | int | `0` (unset) | Keep N monthly snapshots. |
| `retention.yearly` | int | `0` (unset) | Keep N yearly snapshots. |
| `retention.within` | string (restic duration, e.g. `30d`) | unset | Keep every snapshot within this duration of now, in addition to the bucketed rules above. |
| `retention.keep-tags` | CSV | none | Snapshots carrying any of these tags are never forgotten. On its own it adds to the global policy, see [Notes](#notes). |
| `stream.<id>.command` | string, indexed by `<id>` | required if any `stream.<id>.*` label is set | Shell command run inside the service's container; its stdout is piped straight into the engine as one stdin snapshot entry. Requires `enable_exec: true` (or `BALLAST_ENABLE_EXEC=true`). |
| `stream.<id>.filename` | string | `<id>` | Name the stream's snapshot entry is stored under. Each stream of a service needs its own, because restic takes two dumps with one name for one series. Two streams with the same one raise an Error alert, and no old snapshots are deleted until one is renamed. Copy the dumps you still need to another place before you rename one. From the next run on, retention thins out those already saved under the shared name as one series. |
| `stream.<id>.user` | string | container's default user | User the stream command runs as. |
| `stream.<id>.timeout` | Go duration (e.g. `5m`) | `15m` | How long ballast waits for the stream to finish. Past that the run fails, and ballast deletes any snapshot made from the cut-off dump. The command itself may keep running in the container. |
| `exec.pre` | string | unset (hook not run) | Command run inside the service's container before the backup starts. Requires `enable_exec: true`. |
| `exec.pre.timeout` | Go duration | `5m` | How long ballast waits for `exec.pre`. Past that the run fails. The command itself may keep running in the container. |
| `exec.pre.user` | string | container's default user | User `exec.pre` runs as. |
| `exec.post` | string | unset (hook not run) | Command run inside the service's container after the backup finishes, fails or is cancelled. When it fails, the run does not fail for it, but its notification is a Warning titled "Backup OK, exec.post failed", with the error. The service may then still be in the state `exec.pre` left it in, such as a maintenance mode. A failed run says it too. Requires `enable_exec: true`. |
| `exec.post.timeout` | Go duration | `5m` | How long ballast waits for `exec.post`. Past that it has failed. The command itself may keep running in the container. `0` means `5m` here, not "no limit". |
| `exec.post.user` | string | container's default user | User `exec.post` runs as. |
| `stop` | bool | `false` | Stops the container for the duration of the filesystem backup, restarting it afterward. A container that is not running is backed up as it is and not started, and the run says so with a warning in the log and a Warning notification. A missed backup is not made up for. A Warning says which one it was and when the next one is. Requires `enable_stop: true` (or `BALLAST_ENABLE_STOP=true`). Incompatible with any `stream.<id>.*` label on the same service (a stopped container can't run a stream command). |
| `schedule` | cron expression or alias (e.g. `@daily`) | global `schedule` from `ballast.yml` (itself defaulting to `@daily`) | This service's own backup schedule. One that is not valid, or matches no date, raises an Error alert, and the service is backed up on the global schedule instead. When Ballast or the container was not there at the scheduled time, one backup runs ten minutes after it is back, see [A backup that was missed](#a-backup-that-was-missed). A run that failed is not made up for, since it sent its Error. After a change of the schedule there can be one extra backup. |
| `tags` | CSV | none | Extra tags on every snapshot of this service, beside Ballast's own: `ballast`, `service=<name>`, `project=<compose project>`, `fs` or `stream=<id>`, and `host_id=<id>`, the [identity](RECORDS.md#the-host-identity) of the host that made it. |
| `notify.suppress` | bool | `false` | Mutes this service's alert-channel notifications: its backups, both success and failure, and its scheduled verifies. [Alerts about its labels](#alerts-about-labels) still come through. The Gatus-style telemetry/health push still runs, since it isn't an alert. |
| `notify.on-success` | bool | `false` | Notifies this service's successful backups at Warning level instead of Info, so successes surface on channels configured to only forward warnings and errors. Failures already notify at Error and are unaffected. |
| `verify` | bool | `false` | Bare opt-in: a service carrying any `verify.*` label (or a bare `verify`) has a backup-time manifest built for it, and can be checked with `ballast verify`. The manifest is deleted with its snapshot. |
| `verify.mode` | `files`, `container`, `stream-restore` | `files` | The restore mechanism. `files` restores to a scratch directory and diffs the restored tree against the backup-time manifest. For a service that backs up no files and has one stream, it restores the newest dump of that stream and `verify.probe` tests it. With several streams, use `stream-restore`. When a mistake leaves out all of the files, such as a mistyped `volumes` or a missing `host_roots` entry, the verify is `inconclusive` and names it. `container` restores volume data into fresh scratch volumes, boots a throwaway copy of the service image with them attached on an isolated network, and runs the probe inside it. Every named volume of the container has to be in the snapshot, except those that `volumes.exclude` or `discover_exclude` leaves out. They are empty in the test, and the record names them. If any other volume is missing, or all are left out, the verify is `inconclusive`. A volume that `volumes` does not list counts as missing until `volumes.exclude` names it. `stream-restore` restores a streamed dump to scratch, boots a throwaway container of the declared image on an isolated network, pipes the dump into the restore client on its stdin, and runs the probe there. |
| `verify.probe` | string | unset | Shell command run in the throwaway container (`container` and `stream-restore`) or against the scratch directory (`files`); exit 0 is a pass. In `files` mode, whatever the probe left running is ended with it. Required for `container` and `stream-restore`. |
| `verify.expect` | string | unset | Optional check on the probe's stdout. A bare value is a **literal substring** the stdout must contain; prefix with `re:` to match as a **regular expression** instead (e.g. `re:^[1-9][0-9]*$` for a row-count assertion). A bare value is never interpreted as a regex, so metacharacters in a literal expect (a version like `1.0`) match literally rather than silently broadening the match into a false pass. An explicit `re:` pattern that does not compile matches nothing (fail closed). The first 1 MiB of the output is searched. Longer output without a match there is `inconclusive`, not a fail. |
| `verify.timeout` | Go duration | `10m` | Wall clock for the whole verify, including image pull and container start. `ballast verify --timeout <dur>` overrides it for a single invocation. |
| `verify.image` | string | the service's own image | Image for the throwaway container in `container` and `stream-restore` modes. |
| `verify.restore` | string | required for `stream-restore` | The dump-ingest command run inside the throwaway container with the restored dump piped to its stdin (e.g. `psql -U app -d app`). |
| `verify.ready` | string | unset | Optional readiness command, polled inside the throwaway container until it exits 0 (or the timeout elapses) before the dump is imported and the probe runs (e.g. `pg_isready -U app`). |
| `verify.env.<KEY>` | string | none | Environment entry for the throwaway container, most commonly the bootstrap credentials a database image needs (e.g. `verify.env.POSTGRES_PASSWORD`). These are throwaway-copy bootstrap values, not secrets resolved from a store. |
| `verify.user` | string | image's default user | User the probe, restore, and ready commands run as inside the throwaway container. |
| `verify.data-engine` | string | unset | Informational free-string hint recorded as the record's `data_engine` (`postgres`, `mariadb`, `mongo`, `files`, ...). Never validated against a list, never load-bearing; it only spares a consumer from parsing the dataset text. |
| `verify.schedule` | cron expression or alias | unset | Optional local schedule for single-host operators; the daemon runs the verify on this cadence, and raises an Error alert with the result and the reason for any verify that is not a pass or could not run. Neither the alert nor the log shows what the probe printed, which is in the verify record. A schedule that is not valid raises an Error alert, and no scheduled verify runs. Before the first backup there is nothing to restore. The test then writes an `inconclusive` record and sends no alert. Billet drives verify fleet-wide instead, so most deployments leave it unset. |
| `verify.include` | absolute container path | unset | Files mode only. Restore and check only this path (a file, or a directory and everything under it) instead of the whole snapshot. The path is clean (no trailing `/`, no `.` or `..` segment) and lies under a backed-up mount, named by its container-side destination like `ballast.volumes`. A path under no backed-up mount is a discovery warning and the verify is `inconclusive`. So is a path the snapshot does not hold, and a failed listing of the snapshot. Nothing is restored in any of these. Exclusive with `verify.include-newest`. Either label with `container` or `stream-restore` mode is a discovery error. A declared `verify.probe` runs from the scratch directory. It sees only the selection, which keeps its full path there. A probe that counts nights or names another night's folder will not find them. |
| `verify.include-newest` | absolute container path ending in a pattern | unset | Files mode only. Restore and check only the newest entry directly under a parent directory. The value is the parent, then `/`, then a pattern: the parent is literal, and the pattern is Go `path.Match` syntax on the last segment only (`/backups/20??-??-??`). Ballast takes the entries directly under the parent, of any type, whose name matches the pattern. It picks the highest name by byte order. Names must therefore sort in time order as text (ISO dates, zero-padded counters). Modification time is not used. Pick a pattern that excludes other entries: `/backups/*` picks `pull.log` when it sorts highest. No match is `inconclusive`, never a pass. A value with no pattern segment (`/`) is a discovery error. Same path, mode, exclusivity and probe rules as `verify.include`. |

## Notes

- **Booleans** are parsed with `strconv.ParseBool`: `"true"`/`"false"`,
  `"1"`/`"0"`, `"t"`/`"f"` all work. An absent or empty label falls back to
  the column above, not to `false`.
- **Retention is a replace, not a merge.** If a service sets *any*
  `retention.*` label, that service's policy is exactly what its labels say;
  the dimensions it doesn't set stay unset (not filled in from the global
  default). The global `retention:` policy from `ballast.yml` only applies
  when a service sets *no* retention label at all. See the global-config
  format in [ballast.example.yml](../ballast.example.yml).
- **`retention.keep-tags` alone is the exception.** It says what to keep and
  not how long to keep the rest, so the global policy applies as well. Without
  it, restic would delete every snapshot that lacks the tag, the newest
  included. When the global policy keeps nothing either, as `daily=0` does, the
  built-in default applies: `daily=7,weekly=4,monthly=6`.
- **Use one destination path per host.** Two hosts that back up a service of the
  same name to the same destination share one repository, and restic takes their
  snapshots for one series. Give each host its own path in the destination's
  `url`, such as `/repos/host-a` and `/repos/host-b`.
- **What Ballast does when two hosts share a repository.** Both go on backing up,
  and neither deletes a snapshot of a host that may still be in use:
  - A run fails when another host has saved a snapshot since this host's last run
    but one, or since its last when there was only one. The new snapshot is kept.
  - A run passes with a Warning when another host's snapshot is older than that,
    but lies between this host's own. Once that host no longer uses the
    repository, remove its tag with `restic tag --remove host_id=<id>`, and
    retention goes on.
  - A host that was rebuilt has a new identity. Its first run warns, and its
    second is normal. When it was rebuilt soon after the old host's last backup,
    the second run warns too.
  - A second host that runs twice before the first one runs again looks the same
    as a rebuilt host, so its second run passes and applies retention. It still
    deletes no snapshot that can be from a host that may be in use, and the log
    names the ones it kept. Those are the ones with that host's tag, and those
    without a host tag that are not known to be this host's. Ballast looks at the
    last five gaps between that host's backups, and counts a day for each one that
    is missing. A host may be in use until the longest gap and seven more days
    have passed since its last backup, or 1.5 times that gap when it is longer than
    two weeks. For a host that backs up every night that is eight days.
  - After that time its snapshots come under the policy of the host that still
    runs, and so do all those without a host tag. That is how a rebuilt host cleans
    up. It also happens to these hosts, though they are in use:
    - One that has been off, or has saved nothing, for that long.
    - One that backs up less often than every eight days, such as every 10 or 14
      days or once a month, and whose snapshots do not show it. Either it has only
      one, or its latest ones are all from a burst of runs by hand.
    - Any host, when its clock or that of the host that still runs is wrong by
      more than that time.
  - Two hosts that have the same `state_dir`, because it was copied or is shared,
    have one identity, and Ballast does not see them as two.
  - A Ballast container without a volume for `state_dir` has a new identity each
    time it is created. A one-off `ballast backup` in such a container always
    looks like a rebuilt host, so it never deletes old snapshots.
  - Snapshots from before version 00.07.01 have no host tag. Ballast takes one for
    this host's own when a run record of this host in `state_dir` accounts for it,
    by its ID or as the dump of that stream, size and time. Only the records of
    earlier versions count, since a run of 00.07.01 or later tags all it saves.
    Retention applies to those at once. So a single host cleans up as before from
    its first run after the upgrade. One mistake is possible. Another host
    can have saved a dump of the same stream and size during such a run. When this
    host's own dump is gone, Ballast takes the other one for its own.
  - Any other one can be from another host that has not run since its upgrade, or
    that still runs an earlier version. These are kept for as long after the newest
    one as another host's, by the longest of their own last five gaps. The log says
    so, and until when. Ballast cannot see how many hosts they are from and counts them as
    one. So it can delete those of a host that is in use but backs up less often
    than the gaps say. The same wait applies to a rebuilt host, to a host
    whose run records are gone, to the snapshot of a run that was killed or could
    not read every file, and to snapshots whose tag you removed with
    `restic tag --remove`. As the policy thins them out, the gaps grow, and the last
    few can stay for weeks.
  - A host that still runs an earlier version does not know the tag. No run fails or
    warns because of it, and its policy still deletes the other host's snapshots.
    So give a second host its own path before its first run.
- **A run keeps the snapshot it has just saved.** If the clock was ahead once, an
  older snapshot can have a later time, and the policy then keeps that one and not
  the new one. The run keeps both and passes with a Warning that names the one
  with the later time. If that time is wrong, delete it with `restic forget <id>`.
- **A mount whose source is a symlink is backed up as the data behind it.** The
  link's target is a path on the host, so Ballast looks for it through
  `host_roots`. The snapshot then has the path of the data, not of the link. A
  verify looks for it there, also when the link has moved since the backup. If
  no `host_roots` entry covers the target, or it is not there, the run fails and
  names the link and the target. The other mounts are still saved, and no old
  snapshots are deleted. If the link leads to a place that is Ballast's own (its
  image, its secrets or state folder, its config file, or a local destination), the
  mount is not saved at all. The run still fails and names the link, and says that
  nothing of it was saved. The image we ship tells Ballast that it runs in a container, with
  `BALLAST_IN_CONTAINER=true`, and only then does the image itself, `/proc`, `/sys`
  and `/dev` count as Ballast's own. Set it in an image of your own too.
- **Streams and hooks are gated globally.** `enable_exec: true` (or
  `BALLAST_ENABLE_EXEC=true`) must be set in `ballast.yml`/env before any
  `stream.*` or `exec.*` label takes effect; without it, a service that sets
  one is rejected with a validation error rather than silently ignored.
  Same for `stop` and `enable_stop`.
- Everything else Ballast needs (which destination a repo lives at, alert
  channels, `host_roots`, global excludes) is set once in `ballast.yml`, not
  per label. See [ballast.example.yml](../ballast.example.yml) for that side
  of the configuration.
- **The compose service/project fallback in `name` works the same under
  Podman.** podman-compose (and `podman compose`) label containers with the
  same `com.docker.compose.project`/`com.docker.compose.service` pair Docker
  uses, so `ballast.name`'s fallback to the compose service name resolves
  identically regardless of which runtime is selected. See the Podman
  section of [README.md](../README.md) for selecting the runtime itself,
  which is a `ballast.yml`/env setting, not a label.
- **Per-service channel routing is a possible future addition**, not
  implemented today: `notify.suppress` and `notify.on-success` only control
  whether and at what level a service notifies, not which configured
  channels receive it. Every channel in `ballast.yml` still sees every
  non-suppressed notification.
- **Verify is engine-agnostic.** `verify.mode` is the only closed vocabulary
  in the verify family; `verify.probe`, `verify.image`, `verify.restore`,
  `verify.data-engine`, and `verify.env.*` are all free strings you supply.
  Verifying MariaDB instead of Postgres is a different image, restore command,
  and probe, not a different mode. Ballast interprets none of them and
  special-cases no database.
- **Verify never touches the live service.** Every restored byte lands in a
  fresh scratch directory or fresh named volumes that ballast created, and any
  throwaway container is always placed on an isolated (internal) network with
  no route to production or the internet. The scratch is destroyed however
  the verify ends, by failure and timeout too, and the record reports whether it
  was. Only a Ballast that is killed in the middle leaves it behind. The next
  verify then removes everything but the scratch volumes, which are named
  `ballast-verify-<service>-<id>-vol<n>`. In `files` mode the probe runs on the ballast host with the scratch
  directory as its working directory, so use `files`-mode probes you trust.
- **A verify verdict is `pass`, `fail`, or `inconclusive`.** Only the probe
  (or the manifest diff in probe-less `files` mode) produces `pass`/`fail`; a
  snapshot that cannot be found, an image that cannot be pulled, a restore that
  fails, a manifest without a file in it, or a timeout is `inconclusive`, never a
  silent pass. The record schema
  is the frozen `ballast.verify.v1` contract; see [docs/RECORDS.md](RECORDS.md).
