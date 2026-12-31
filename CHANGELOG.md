# Changelog

## v00.09.00

This release ends some habits of Ballast that surprise the person who runs it. It
dropped a container that stopped, said nothing about a backup that came due while it
was off, and sent the same alert at every start of a crashing container. No label and
no key of `ballast.yml` changes. But some things now happen without a changed
config, so read the next part before you upgrade.

### Before you upgrade

- **Old manifests are deleted.** The backup-time manifest is the file list that a
  restore test compares a snapshot with, and only a service with `verify` labels has
  one. Ballast now deletes the manifest of a snapshot that is no longer in the
  repository. The first good run of each service after the upgrade deletes those of
  all the snapshots that went before, and they do not come back. If you want to keep
  these file lists, copy the `manifests` folder out of the state folder first. Do the
  same if you pointed a destination at another repository under its old name, since
  Ballast takes both for the same one. Run records stay, with the count, the bytes and
  the digest of each manifest. The `location` in one can now name a file that is gone.
- **A container that stops is still backed up.** It stays on its schedule until it is
  removed. Its files are saved as they are. A dump cannot run in a stopped container,
  so a service that is down on purpose and has a dump sends an Error at each run. It
  goes on until the container is removed or `ballast.enable` is false. Before, a stop
  dropped the service, and a restart of Ballast took it back, so what you saw
  depended on when Ballast last started. The first of these Errors can come by day. A
  service that is down, has a dump and was backed up before has missed backups by now,
  so one is tried ten minutes after the new version starts.
- **A missed backup runs at an hour nobody scheduled.** When Ballast or the container
  was not there at a scheduled time, one backup runs ten minutes after it is back,
  however many were missed. If the next regular one comes sooner, that one does the
  work. So a deploy of Ballast at night can start a backup the next morning. This
  reads the run records under `state_dir`. For a service that has none, it counts from
  when Ballast first saw the service, so its first backup is made up for too. Without a
  `state_dir` nothing is made up for. A service with `ballast.stop` is not made up for
  either, since that would stop its container outside its schedule. It gets a Warning
  that names the backup that was missed and the next one. Prune, the checks and the
  restore test are not made up for.
- **A backup that Ballast stops in the middle of is not made up for.** Such a run has
  failed. It sends an Error, and the service is backed up again at its next scheduled
  time. This is what a normal stop, restart or update of Ballast does. After a kill or
  a power cut there is no record of the run, so it counts as missed and is made up for.

### New

- **The log says what happened to a service.** The line `daemon: service registered`
  has the container and the schedule that is used, once for each registration. The
  line `daemon: container stopped, its backups go on` comes when a container stops.
  The line `daemon: a backup was missed, it is made up for` has the time at which the
  made-up backup runs, as `runs_at`.
- **A running container that takes the name of a stopped one says so.** An Error alert
  names the stopped one as no longer backed up.
- **The image sets `BALLAST_IN_CONTAINER=true`.** With it, a mount that is a symlink
  Ballast cannot follow is also left out when it leads to a path of the image, `/proc`,
  `/sys` or `/dev`. Set it in an image of your own too. Without it only Ballast's own
  folders are left out. A Ballast that runs straight on a host keeps saving that path.

### Fixed

- **A container that was made anew and does not start keeps its backup.** Before, a
  failed start left the service out until Ballast was restarted. Ballast now lists the
  containers ten seconds after one that it backs up is gone, and once an hour. A
  stopped one that it finds is backed up when no other container has its service name.
- **A backup that comes due while Ballast starts is no longer lost.** It runs as soon
  as Ballast has registered all services.
- **A backup no longer fails because a prune ran at the same time.** With
  `concurrency` above 1, a prune, a check or a restore test that took more than two
  minutes made a backup of the same repository fail. Ballast's own jobs now wait for
  each other, one at a time at each repository. With the default of 1 nothing
  changes. A job that waits keeps its worker, so with many jobs at one repository
  others can wait too.
- **A container with `ballast.stop` keeps running while its backup waits.**
- **`ballast.repo.path` can be written in more than one way,** as `shared` and
  `/shared/`, and counts as one repository.
- **Prune, the integrity check and the restore test send no Error before the first
  backup of a service.** The log says `daemon: there is no backup yet`, and the
  records are written as before. Once a good run is on record, a missing repository
  is an Error as before, and so it is without a `state_dir`.
- **An alert about a container's labels, mounts or schedule comes once** for each
  container and start of the daemon, and not at every start of a container that
  crashes. An alert about a duplicate name comes once for each pair of containers.
- **A mount whose source is a symlink Ballast cannot follow no longer saves
  Ballast's own files.** When the path it leads to inside Ballast is Ballast's own,
  that is its secrets, state, config file or a local destination folder, the mount is
  left out. The run still fails and names the link, and says that nothing of it was
  saved. Before, restic saved whatever lay at that path inside the Ballast
  container. A service whose only mount is left out fails on the link and not on "no
  snapshot". No old snapshots are deleted in such a run.
- **restic's output is read line by line.** Ballast kept all of restic's error output
  in memory, and the status lines of a backup too. 64 MB of error output grew its
  memory by 336 MB and could get Ballast killed. Now it grows by under half a
  megabyte. The messages and records are the same.

## v00.08.00

Ballast can now check the backups of an app that is gone, and read all of the
backed-up data on a schedule. It also fixes a fault of v00.07.01. No label or default
changes.

### Fixed

- **A restore test of a service that saves only a dump works again.** v00.07.01 broke
  it for mode `files`. For a service with `ballast.volumes=none` and one stream, every
  verify was `inconclusive`, and a scheduled one sent an Error alert each time. The
  backups were good and were not affected. The probe decides again, as in v00.07.00. The
  `dataset` of the record now names the dump.
- Without a `ballast.verify.probe`, or with several streams, such a verify is still
  `inconclusive`. The reason now says what to set. v00.07.00 took the newest dump of
  any stream. It is also `inconclusive` when a mistake leaves out the files, such as a
  mistyped `ballast.volumes` or a missing `host_roots` entry. The reason names it.
- **A container that is made anew while its backup waits is backed up.** Behind a long
  job of another service, the backup went on with the old container. With
  `ballast.stop`, a stream or a hook it then failed.

### New

- **`ballast check` works when the container is gone.** It takes `--destination`,
  `--repo-path` and `--password-secret`, as `ballast snapshots` and `ballast restore`
  do. The record goes on where the earlier ones of the app end. Its `runtime_ref` is
  empty, because there is no container.
- **`check_read_data_schedule`**, or `BALLAST_CHECK_READ_DATA_SCHEDULE`, has Ballast
  read all of the backed-up data at that time. The monthly check does not read it, so
  it misses a file that has gone bad on the disk. The setting is off by default,
  because the check can take hours and many storage providers bill for it.
  [LABELS.md](docs/LABELS.md#checks-on-a-schedule) says what a backup does in the
  meantime. An Error alert says so when a job has waited for a day.

## v00.07.01

This release fixes several ways to lose backups, and more ways to miss that a backup
never ran. No label, default path or password changes, and a service that is backed up
today is still backed up after the upgrade. It is louder, though, and some alerts will
be new to you on the first day.

### Check these first

These lost data in every earlier release that had the feature, and the run said
"Backup OK". Details are under [Fixed](#fixed).

- Do two hosts back up a service of the same name to the same destination path?
- Do two streams of a service save under the same file name? That is
  `ballast.stream.<id>.filename`, or the stream's ID when the label is not set.
- Does a service have `ballast.retention.keep-tags` and no other retention label?
- Is the source of a mount a symlink on the host?

### Before you upgrade

**Set `stop_grace_period: 2m`** on the Ballast container, as the README's compose file
does now. Ballast uses the time to start a container it had stopped and to let restic
remove its lock. Docker's default of 10 seconds cuts that short.

**If two hosts share a repository**, upgrade both on the same day. A host on an earlier
release still deletes the other one's snapshots. Once both are upgraded, neither deletes
a snapshot the other has saved since, as long as both back up at least once a week and
their clocks are right. From the second night on the runs of both fail, until you give
one of them its own path:

1. Change the destination's `url` on that host, for example to `/repos/host-b`.
2. On the same host, move `runs/<service>` out of `state_dir` for each service that
   moves. Without that, Ballast sees earlier backups and an empty destination, takes
   the old ones for lost, and refuses to start a new repository.
3. In the old repository, remove the tag of the host that left, with
   `restic tag --remove host_id=<id>`. The alerts name the ID. The other host then
   cleans up again, first its own snapshots and about a week later those.

A host that was rebuilt gets one Warning, or two, and is back to normal after that. It
cleans up the old host's snapshots about a week later.
[LABELS.md](docs/LABELS.md#notes) has all the cases.

### New alerts on the first day

Errors:

- A scheduled verify that does not pass, or could not run. It was only a log line.
  Two cases may be new to you:
  - In container mode, a named volume that is not in the backup makes every verify
    `inconclusive`, so you get an Error each time until you act. Before, the test ran with
    that volume empty and could pass. The usual case is a volume that `ballast.volumes`
    does not list. If it is left out on purpose, name it in `ballast.volumes.exclude`.
  - In files mode, a service with `ballast.exclude` or `ballast.exclude-caches` fails
    once more if its verify runs before its first new backup, and one with a symlinked
    mount is `inconclusive`. Run `ballast backup` after the upgrade to avoid both.
- A container with a mistyped `ballast.enable`, such as `ballast.enabled`. It is not
  backed up, and nothing said so.
- Labels that Ballast cannot use, so that the service is not backed up. This was a
  Warning, which a channel with `min_level: error` never got.
- A schedule that is not valid or matches no date. The service now runs on the global
  schedule. Before, it was not backed up at all.
- Two streams with one file name, or a negative `ballast.retention.*` value. Backups go
  on, but no old snapshot of the service is deleted until you fix the label. The
  repository grows, and each run sends a Warning. Read the alert before you rename a
  stream.

Warnings, at each start of the daemon or the container:

- A mount that no `host_roots` entry covers, or an entry in `ballast.volumes` that
  matches nothing. To leave a mount out on purpose, name it in
  `ballast.volumes.exclude`.
- A key in `ballast.yml` that Ballast does not know, or a config file that is not there.

When Ballast loses its connection to the container engine you get a Warning after a
minute and an Error after five.

`ballast.notify.suppress` also mutes the alerts of scheduled verifies. It does not mute
those about labels, mounts and schedules.

Ballast cuts the text of an alert after 1,500 bytes, and sends Pushover 1,024 characters
at most. An alert that was cut says so, and the log has the rest.

### Runs that behave differently

- A mount whose source is a symlink is saved as the data behind it, so its next backup
  can be large, and the path in the snapshot is the real one. If Ballast cannot reach
  the data, the run fails and names the `host_roots` entry it needs. The other mounts
  are still saved.
- A negative number in the global `retention` of `ballast.yml` fails every run that
  uses it, after the snapshot is taken. It was ignored.
- `ballast.stop` no longer starts a container that was already stopped. The backup runs,
  and the notification is a Warning that says the container is down.
- An `exec.pre` or a dump that never ends fails its run at its timeout. The command may
  go on in the container.
- When `exec.post` fails or never ends, the run still passes, and the notification is a
  Warning titled "Backup OK, exec.post failed". It was a plain "Backup OK". The service
  may still be in the state `exec.pre` left it in, such as a maintenance mode. When the
  backup failed too, its alert says all that before the error.
- Containers made by `docker compose run` are never backed up.
- When a running and a stopped container have the same service name, the running one is
  backed up.
- When the repository is locked, Ballast removes the lock if restic calls it stale, and
  otherwise waits up to 2 minutes.
- Every new snapshot has one more tag, `host_id=<id>`.
- Snapshots from before the upgrade whose run was killed, or could not read every file,
  can stay longer than the policy says, usually for eight days after the last one. The
  log says until when.

### What a script can trip over

- `ballast restore` with no `--snapshot` takes the newest snapshot of the service's
  files. It took the newest of any kind, which for a service with a database dump was
  often the dump. Use `--snapshot stream=<id>` for a dump. A service that has only dumps
  still gets its newest one.
- `ballast restore` takes only snapshots saved under the service name you give. After a
  rename, pass the ID of the snapshot.
- `restore` and `snapshots` obey `--destination` and `--repo-path` while the container
  exists. They ignored them, so check what your script really asks for.
- Two running containers with one service name are an error in every command that takes
  a service, except `ballast key`. The first one was used.
- A repository flag or `--snapshot` with an empty value is an error, and so is
  `ballast snapshots --destination` without a service.
- `ballast snapshots` without a service lists what it can and exits 1 if anything is
  missing. It stopped at the first repository that failed.
- `ballast check` says `inconclusive`, not `fail`, for a repository that is locked,
  missing, cannot be reached or refuses the password. The exit status is still not 0.
- The alert for such a check is titled "Ballast: integrity check did not finish", and
  one that could not start "Ballast: integrity check did not run".
- Records keep every field and type. New values you can meet are `"retention": null` when
  no old snapshots were deleted on purpose, `exit: 1` for a dump that was given up on, and
  `probe_output.exit: null` for a files-mode probe that was cut off. `checked.files` has a
  real count in all three verify modes. [RECORDS.md](docs/RECORDS.md) has the rest.
- Ctrl-C lets a command clean up first, and that can take a minute or two when a
  container has to stop and start. A second Ctrl-C ends it at once.

### Fixed

Lost or unusable backups:

- **Data loss: two hosts with one repository deleted each other's snapshots.** It hit
  hosts that back up a service of the same name, with the same volume paths, to one
  destination path. To restic the two were one series, and each host's retention thinned
  out both.
- **Data loss: two streams with the same file name.** restic took their dumps for one
  series, so with a policy such as `daily=7` retention deleted the first stream's new
  dump in the same run.
- **Data loss: `ballast.retention.keep-tags` on its own.** It replaced the global policy,
  and retention deleted every snapshot without the tag, the newest included. The tags
  now come on top of the global policy.
- **Backups with nothing in them: a mount whose source is a symlink.** Only the link was
  saved, with none of the data. Snapshots from before this release still have only the
  link.
- **Half a dump kept as a good one.** When the connection to the container engine dropped
  during a dump, the part that had arrived was saved and the run passed. The run now
  fails and that snapshot is deleted.
- A negative `ballast.retention.*` value was ignored without a word, so the other labels
  could delete what it was meant to keep.
- After the clock had been ahead, retention could delete the snapshot the run had just
  saved, because an older one had a later time.

Backups that did not run, and services left down:

- Ctrl-C or a stop of Ballast in the middle of a backup could leave a `ballast.stop`
  container down. So could a stop that was slow or failed.
- One hook or dump that never ended held its place in the queue for good. With the
  default `concurrency: 1`, no other service was backed up until Ballast was restarted.
- With an `@hourly` schedule in a time zone west of UTC, every backup stopped when the
  clocks went back in autumn. A `@daily` one could do the same if its time was in the
  first hour of the day. A cron expression that matches no date, such as `0 3 31 4 *`,
  ran once when Ballast started and then stopped them all.
- After the connection to the container engine broke, containers that started later were
  not backed up, and removed ones were not dropped, until Ballast was restarted.
- A container that was turned away because another one had its service name was not
  backed up when that one went away, until it was restarted.
- A stopped restic command left its lock in the repository. Retention, prune and check
  then failed until someone ran `restic unlock`.
- When restic gave a long error, the alert of the failed backup could be too long for
  Discord or Telegram, and never arrived.
- When the clock was set back, backups waited until the old time came round again.
- `host_roots` with an entry for `/` matched nothing, so the mounts under it were skipped.
- Ballast took a repository it could not reach, or was not allowed to read, for one that
  did not exist, and the error hid the cause.
- A full disk could leave an empty `host_id` file, which Ballast then refused for good.

Verifies and checks with the wrong answer:

- A container-mode verify could pass without testing the backup. When the newest snapshot
  was a dump, or a volume was not in the snapshot, the test ran on empty volumes, and a
  probe that does not look at the data passed.
- When services share a repository, a verify could test a snapshot of another service.
- A files-mode verify without a probe passed when the manifest had no files in it. It is
  `inconclusive` now.
- A good backup could fail its files-mode verify because of excluded files or file names
  that are not valid UTF-8. In any mode it could fail when the probe printed more than 4 KB
  and the text in `ballast.verify.expect` came after that.
- Two verifies at the same time could remove each other's data, so a good backup was
  recorded as a bad one.
- A check that found the repository locked, or could not reach it, was recorded as a
  failed repository.

Secrets:

- A user and password in a repository URL, as in `rest:https://user:password@host/`, could
  appear in logs, run records and notifications when restic reported an error. If you use
  such a URL, search your old logs and records for it, and change the password if you find
  it.
- An error in `ballast.yml` could print the start of the value, which can be a password, to
  the log. It now gives the line and the key.

### Added

- `--password-secret` on `ballast restore` and `ballast snapshots`, for a service with
  `ballast.password-secret` whose container is gone.
- `ballast restore` says on stderr what else the repository holds: newer dumps, and
  snapshots of other hosts and services.
- The image has the license texts of Ballast, restic, Go and every linked module in
  `/usr/share/doc/ballast`.
