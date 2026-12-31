# Machine-readable records

Ballast writes one JSON document per backup run (a `ballast.run.v1` record),
one per verify (a `ballast.verify.v1` record), and one per repository integrity
check (a `ballast.check.v1` record). They are the source of truth about what a
run, a verify, or a check did, meant to be read by machines, not just tailed
in a log. The compliance tooling in the wider tagwright suite consumes these
records, but the format stands on its own and needs nothing external to read.

## Where records go

Every run writes its record to:

```
<state_dir>/runs/<service>/<run_id>.json
```

`state_dir` defaults to `/var/lib/ballast` and is set by `state_dir` in
`ballast.yml` or `BALLAST_STATE_DIR`. `run_id` is a ULID (26 Crockford base32
characters), sortable by time, so a service's records list in run order.

`ballast backup <service> --json` additionally prints the same record to
stdout. In that mode stdout carries only the record: the human "backup
complete" line is suppressed, and Ballast's own logs stay on stderr (switch
them to structured output with `log.format: json`, see `ballast.example.yml`).

Records are only written once a run can be attributed to a host: they carry
the stable `host_id` (see `ballast identity`), which is generated once and
persisted in the state directory. If that identity cannot be resolved,
recording is skipped rather than writing a record with no valid host.

Beside the record folders, `<state_dir>/first-seen/<service>` holds one line with the
time at which the daemon first saw a service that had no run on record. It is not a
record. Ballast uses it to tell whether the first backup was missed, and never deletes
it. You can delete it. Ballast then counts from the next time it registers the service,
if there is still no run on record.

## The host identity

`host_id` is the string `h_` followed by 4 to 64 lowercase hex characters,
drawn once from a CSPRNG and persisted at `<state_dir>/host_id`. It is stable
across container recreation, which is what lets a fleet view join a host's
records over time. `ballast identity` prints it (generating it on first run).
A corrupt or unreadable `host_id` file is an error, never silently replaced,
so a host's identity cannot drift out from under the records already keyed on
it. Only an empty file is replaced, because it never held one. Without an
identity the daemon writes no records and runs no scheduled verifies. Backups go
on, and an Error alert says so when the daemon starts.

## What a record contains

Field by field (see the schema for exact types and the null rules):

- `record` is the constant `ballast.run.v1`, the discriminator a reader
  dispatches on.
- `run_id`, `host_id`, `service` identify the run, the host, and the service.
- `runtime` and `runtime_ref` are the runtime seam: `runtime` is the engine
  (`docker` or `podman`), and `runtime_ref` is an open map carrying
  `container_name`, `container_id`, and `compose_project` when the service
  belongs to a compose project.
- `repo_id` is the destination name and the repository path within it, no
  credentials. `repo_properties` reports what Ballast can actually assess
  about the repository: `backend` (read from the destination URL),
  `encrypted` (always true, a fact of the restic engine), and `offsite` and
  `immutable` left `null` because Ballast will not infer them from a URL. A
  consumer treats `null` as not assessed, never as false.
- `trigger` is what started the run (`schedule`, `manual`, `event`,
  `remote`), and `requested_by` names a remote requester when there is one. A run
  that makes up for a missed backup has the trigger `schedule`.
- `snapshot_id` and `snapshot_time` describe the snapshot the run produced,
  and are both `null` when it produced none. `snapshot_time` is the RPO
  reference point.
- `started_at`, `finished_at`, `duration_ms` time the run. Timestamps are
  RFC 3339 UTC with a literal `Z`; durations are integer milliseconds. Ballast reads
  `started_at` of the newest run record of a service, good or failed and whatever its
  `repo_id`, to tell whether a backup was missed. Records of another host and
  records with a time in the future do not count. A service without records counts
  from when Ballast first saw it, see [Where records go](#where-records-go).
- `paths` are the host-visible filesystem paths backed up (empty for a
  stream-only service). For a mount that is a symlink, that is the path of the
  data behind it. `bytes_added` and `files_new` are the engine's own
  accounting; `bytes_processed` and `files_processed` are the totals scanned,
  `null` when no snapshot was produced.
- `streams[]` is one entry per `stream.<id>` label, each with its own
  `bytes`, `exit`, `duration_ms`, and `error`, because a stream can fail
  while the filesystem pass succeeds. `exit` is `1` for a dump that has no exit
  code of its own, because it ran past its timeout, the run was cancelled, or
  the engine failed first.
- `hooks.pre` and `hooks.post` are the exec-hook outcomes, `null` when the
  hook was not declared.
- `stopped_for_backup` says whether `ballast.stop` stopped the workload for
  the filesystem pass. It is `false` for a container that was not running.
- `retention` is the forget pass outcome, `null` when it did not run. It does
  not run after a failed backup, or when restic refuses the policy or does not
  list the snapshots. It is held when it could delete the wrong snapshots: two
  streams share a file name, a retention label is negative, or another host backs
  up to the same repository. A run can pass with it held. The log and the run's
  notification say why.
- `manifest` is the backup-time manifest handle (see below), `null` when none
  was recorded.
- `exit` and `error` are the run's outcome. `exit` is `0` only when the run
  produced a snapshot with no error; a run that fails, or that produces no
  snapshot at all, is a non-zero `exit` with an `error`.
- `engine` names the backup engine and its version (`restic` today), and
  `ballast_version` is the Ballast build.

## The backup-time manifest

When a service has any `verify.*` label configured, and it has a filesystem
tree to back up, Ballast records a manifest of that tree at backup time: one
entry per file with its path, size, and SHA-256, hashed while the workload is
quiesced so it reflects exactly what the snapshot captured. The record's
`manifest` field is the handle to it: `entries`, `bytes`, a `digest` over the
manifest file, and its `location` under the state directory. A later
files-mode verify diffs a restored snapshot against this manifest.

A file that `ballast.exclude` or `ballast.exclude-caches` kept out of the
snapshot is not in the manifest. For each file an exclude covers, Ballast looks
in the new snapshot, and leaves the file out only when it is not there. A file
that is missing from the snapshot for any other reason stays in the manifest,
and the verify of that snapshot fails. That includes a file that was created
after the snapshot and before the manifest. `ballast.stop` prevents that. A
folder an exclude covers does not have to be readable: Ballast passes over what
it cannot read there, as in a mount that no longer answers. A mount itself is
never excluded, whatever a pattern or a cache tag beside it says. When
the snapshot cannot be listed, no manifest is recorded. The same happens when
two file names differ only in bytes that are not valid UTF-8 and the snapshot
has just one of them.

A manifest is kept as long as its snapshot. After a run has applied retention,
Ballast deletes each manifest of the service whose snapshot is no longer in the
repository. It keeps one when it cannot be sure: when no readable run record of this
host and this repository names it, or when the snapshot got a new ID from `restic
tag` or `restic rewrite`. A run that failed, or in which retention was held, deletes
none. The run record is never deleted and keeps `entries`, `bytes` and `digest`, but
its `location` may then name a file that is gone, and the file list of a backup that
is itself gone cannot be opened any more. If you need the file list of a backup for
longer than the backup, copy the manifest elsewhere. A manifest that cannot be
deleted is one warning in the log, and the run stays good.

The manifest file is Ballast's own format and can change between releases. An
entry whose path is not valid UTF-8 has the exact path in `path_base64`. `links`
says where the data of a symlinked mount was when the backup ran.

A manifest from a release before 00.07.01 still loads. It lists excluded files
too, and has a wrong name for a file whose name is not valid UTF-8, so a verify
of such a snapshot fails with `manifest_mismatch`. The next backup records a
right one.

The manifest costs a full hash pass over the files in it, so it is deliberately
opt-in by the presence of verify configuration. A service with no verify
config records `manifest: null` and runs no hash pass.

## The canonical schema

The `ballast.run.v1`, `ballast.verify.v1` and `ballast.check.v1` schemas are
frozen and live in the billet-evidence repository, not in this one, alongside
`common.v1.json` and worked golden examples:

```
billet-evidence/schema/ballast/run.v1.json
billet-evidence/schema/ballast/verify.v1.json
billet-evidence/schema/ballast/check.v1.json
billet-evidence/schema/ballast/common.v1.json
billet-evidence/golden/ballast/run-pass.json
billet-evidence/golden/ballast/run-fail.json
billet-evidence/golden/ballast/verify-pass.json
billet-evidence/golden/ballast/verify-fail.json
billet-evidence/golden/ballast/verify-inconclusive.json
billet-evidence/golden/ballast/check-pass.json
billet-evidence/golden/ballast/check-fail.json
```

`internal/record` in this repository is the Go mirror of those schemas, and its
output validates against them. The schema JSON is intentionally not duplicated
here.

## The verify record: ballast.verify.v1

`ballast verify <service>` writes one `ballast.verify.v1` document per
invocation, the machine-readable proof that a snapshot restores. It goes to:

```
<state_dir>/verifies/<service>/<verify_id>.json
```

and, with `ballast verify <service> --json`, to stdout as well (stdout carries
only the record in that mode). `verify_id` is a ULID, like `run_id`. The record
keys its evidence on the same stable `host_id`, so a verify is refused if that
identity cannot be resolved.

Field by field (see the schema for exact types and the null rules):

- `record` is the constant `ballast.verify.v1`.
- `verify_id`, `host_id`, `service`, `runtime`, `runtime_ref`, `repo_id`,
  `trigger`, `requested_by`, `engine`, `ballast_version` mean exactly what they
  do on a run record. `ballast verify --requested-by <who>` sets `trigger` to
  `remote` and `requested_by` to `<who>`; without it the local CLI path records
  `manual` and a null `requested_by`.
- `snapshot_requested` is the `--snapshot` argument as given (`latest` or an
  id). `latest` is the newest snapshot of what the mode restores: the files of
  the service for `files` and `container`, and a stream for `stream-restore`. A
  repository that has none of that kind gives `snapshot_missing`. So does one that
  only has snapshots of other services. For a service that backs up no files and has
  one stream, `files` takes the newest dump of that stream and has the probe test it.
  Without a probe, or with several streams, that is `snapshot_missing` too, and the
  reason says what to set. So it is for a service whose files are all left out by
  mistake, and the reason names the mistake. An id is taken as given. `snapshot_id` and
  `snapshot_time` are the snapshot actually resolved and restored, `null` only
  when none could be resolved (`snapshot_missing`).
- `mode` is the one closed enum on this seam: `files`, `container`, or
  `stream-restore`.
- `dataset` is human text describing what was restored; `restored` is its
  machine form: `{kind: stream|volumes|paths, items}`.
- `data_engine`, `image`, `probe`, `expect` are the operator's free-string
  configuration echoed back. `data_engine` is informational and never
  load-bearing; `image` is `null` in files mode.
- `assertion` names what decided the outcome: `manifest`, `probe`, or
  `probe_expect` (forced to `manifest` when there is no probe).
- `timeout_ms` is the effective wall clock: the `verify.timeout` label (or its
  10m default), or the `ballast verify --timeout` override when one was given.
- `environment` records where the restore ran: `{kind: scratch-dir |
  throwaway-container, location, image, network, network_isolated}`.
  `network_isolated` is the segregation fact. On a throwaway-container record it
  is a verified attestation, not an assumption: the throwaway is always placed
  on an internal network, and the runtime's network inspector confirms the
  created network reports internal before the verify proceeds. `true` means that
  confirmation succeeded; `false` means the network was positively observed to
  be non-internal. If isolation cannot be confirmed at all (the runtime lacks
  the network-inspector capability, the network listing fails, or the created
  network is not found), the verify is recorded `inconclusive` rather than
  asserting an unverified `true` -- an unconfirmed segregation fact never rides
  as `true` on a passing record.
- `started_at`, `finished_at`, and the three `*_duration_ms` fields time the
  verify; the total is judged for RTO and the parts (restore, probe) for
  tuning.
- `result` is `pass`, `fail`, or `inconclusive`. `reason_code` is a closed
  classification and `reason` its human text: a pass carries neither, a
  non-pass carries both. `inconclusive` (its codes: `probe_timeout`,
  `restore_failed`, `restore_timeout`, `snapshot_missing`, `image_unavailable`,
  `scratch_unavailable`, `runtime_unavailable`, `cancelled`, `other`) is never
  a pass anywhere downstream. Its `reason` names what the verify was doing and
  the cause, such as the time limit it hit or a locked repository.
- `expect` is matched against the first 1 MiB of the probe's stdout. When the
  probe printed more and nothing in that part matched, the verify is
  `inconclusive` with `other`, because the match can be in the rest. A regular
  expression has to match before the end of that part. The same holds for a
  files-mode probe that ended while a process it had started kept its output
  open: the output is read for 5 more seconds.
- `checked` is an open integer map; `files`, `bytes`, `rows` are documented
  keys, and any other (`documents`, `objects`, ...) is permitted. `files` counts
  the entries of the manifest in files mode, the regular files put into the
  volumes in container mode, and is 1 for the dump of a stream. `rows` is set
  when the probe printed one whole number and nothing else.
- `manifest_compare` is the files-mode diff against the backup-time manifest
  (`entries_expected`, `entries_matched`, `mismatched`, `missing`, `extra`),
  `null` in the other modes.
- `probe_output` is a bounded excerpt of the probe's stdout (4096 bytes) plus a
  SHA-256 over the full stdout, `null` when no probe ran. In files mode, `exit`
  is `null` for a probe that was cut off by the timeout or a cancel, and the
  excerpt has what it printed until then.
- `scratch_destroyed` and `scratch_destroy_error` report the teardown: a leaked
  scratch copy of production data is a finding in its own right, so cleanup is
  part of the evidence.

**Volumes in container mode.** Each named volume of the container is filled from
the path the backup saved it under. A volume that `ballast.volumes.exclude` or
`discover_exclude` leaves out of the backup is empty in the test, as it would be
after a real restore. `restored.items` then has only the other volumes, and
`dataset` names the empty ones: `<service> (volumes: /data; left out of the backup on
purpose, empty in this test: /cache)`. Both settings are read when the verify runs, so
an older snapshot can have the data of such a volume. A pass covers only what
`restored.items` lists.

A bind mount is not part of a container-mode test, also when it is backed up, and the
record does not name it.

Any other volume that is not in the snapshot makes the verify `inconclusive` with
`other`. The `reason` names the volume, and no container is made. That holds for a
volume that no `host_roots` entry covers, one that `ballast.volumes` does not list,
and one that is new since the backup. It also holds when every volume is left out.
An empty volume that is in the snapshot is fine. A volume that could not be filled
to the end is `inconclusive` too.

**Verifies side by side.** Verifies can run at the same time. While a verify has
anything of its own, it holds a lock on
`<state_dir>/verify-scratch/ballast-verify-<verify_id>.lock`. Each verify starts by
removing what crashed ones left: scratch folders, containers and networks that
carry the id of a verify whose lock is free, also when the container still runs.
Ballast cannot find a scratch volume that way, so one that a crash left stays until
you remove it.
What has no lock file comes from a release before 00.07.01, or from a Ballast with
another `state_dir`. It is removed once its verify began over 24 hours ago and none
of its containers runs. If one still runs after that time, it stays, and each verify
logs a warning with its name. The file system of `state_dir` has to support `flock`.
Where it does not, a verify is `inconclusive` with `scratch_unavailable`.

**Partial verify marker.** A files-mode verify of a service with
`verify.include` or `verify.include-newest` restores one path of the snapshot,
and the record stays inside the v1 shape: nothing is added and every member
keeps its type. The marker is in three existing fields. `dataset` reads
`<service> (files: partial, <container path>)`, where the path is the selection
as the container sees it (for `verify.include-newest`, the folder the pattern
picked). `restored` is `{kind: paths, items: [<path>]}` with one item. That item is the
selection as the snapshot holds it, the host path Ballast backed up from after
`host_roots` translation, not the container path. `checked` and
`manifest_compare` cover the selected set only. The backup-time manifest is
narrowed to the selection on a `/` boundary (`/backups/2026-12-2` takes in
nothing under `/backups/2026-12-24`). So `checked.files` and `checked.bytes`
are that set's count and size, and `extra` counts files restored beyond it. A service with
neither label has a `dataset` of `<service> (files: N paths)` and `items` naming
every path in the snapshot. When the snapshot holds a dump, `dataset` is
`<service> (stream: <file name>)`, as it is for `stream-restore`.

**A mount that is a symlink.** The paths are those of the snapshot, and not where
the link leads when the verify runs. The manifest says where the data was. Without
a manifest that says so, the path is used as it is when the snapshot has it, and
otherwise the link as it is now, if the snapshot has what it leads to. A snapshot
from a release before 00.07.01 has the link itself and none of the data, so its
verify is `inconclusive`. This holds in files mode and in container mode.

A files-mode verify without a probe is `inconclusive` with `other` when the
snapshot has no linked manifest, and when the manifest has no entry. There is
nothing to assert against, and a pass on an empty set would prove nothing.

A partial verify is `inconclusive` with `reason_code` `other`, and nothing
restored, when the selection finds nothing to check. Four things cause it. The
`verify.include-newest` pattern matches no entry. A `verify.include` path is
not in the snapshot. The path lies under no backed-up mount. The snapshot's
listing fails. A listing that times out is `restore_timeout`. One cut off by
cancellation is `cancelled`. With no probe, so is a manifest with no entry under
the selection, with `other`. When a verify ends before it makes its
environment, `environment` still names the one planned for the mode. Files mode
names the scratch directory path. Container and stream-restore modes name the
throwaway container, with its image and network when the image is known.

Only the probe (or, in probe-less files mode, the manifest diff) turns a verify
into `pass` or `fail`. Everything that stops the assertion from running at all,
a missing snapshot, an unpullable image, a failed or timed-out restore, is
`inconclusive`, never a silent pass.

## The check record: ballast.check.v1

`ballast check <service>` runs an integrity check on the service's repository
and writes one `ballast.check.v1` document per invocation, the machine-readable
evidence that the repository is internally consistent. The daemon writes the
same record for each check on its schedules, `check_schedule` and
`check_read_data_schedule`. It goes to:

```
<state_dir>/checks/<service>/<check_id>.json
```

and, with `ballast check <service> --json`, to stdout as well (stdout carries
only the record in that mode). `check_id` is a ULID, like `run_id`. The record
keys its evidence on the same stable `host_id`, so a check is refused (CLI) or
its record write is skipped (daemon) if that identity cannot be resolved.

**A check is not a restore test.** An integrity check proves the repository is
internally consistent; `ballast verify` is the separate evidence that a
snapshot actually restores and runs. These are SEPARATE evidence downstream: a
check record must never be folded into or counted as verify evidence. A passing
integrity check does not prove restorability, and a metadata check does not even
prove the stored bytes are intact.

Field by field (see the schema for exact types and the null rules):

- `record` is the constant `ballast.check.v1`.
- `check_id`, `host_id`, `service`, `runtime`, `runtime_ref`, `repo_id`,
  `trigger`, `requested_by`, `engine`, `ballast_version` mean exactly what they
  do on a run or verify record. `ballast check --requested-by <who>` sets
  `trigger` to `remote` and `requested_by` to `<who>`; without it the local CLI
  path records `manual`, and the daemon's scheduled check records `schedule`,
  each with a null `requested_by`. For an app whose container is gone,
  `ballast check <service> --destination <name>` records an empty `runtime_ref`.
  `service` and `repo_id` are the same as before, so its records go on in one line.
- `method` is the critical distinction, and it must not be lost or blurred:
  - `metadata` is `restic check`: it walks the repository's structure and index
    and confirms every referenced pack and blob is present and internally
    consistent, but it does NOT read the pack data. It is the cheap, run-often
    claim, and it is the weaker one. The daemon runs it on `check_schedule`.
  - `read-data` is `restic check --read-data` (the CLI's `--read-data` flag, and the
    daemon's `check_read_data_schedule`): it
    additionally reads every pack and re-hashes its data, catching bit rot and
    silent backend corruption the metadata pass cannot. It reads the whole
    repository and is the stronger, slower claim.

  A compliance report must not present a `metadata` check as if it were a
  `read-data` check: the former proves internal consistency only, the latter
  proves the bytes still hash, and neither proves anything restores.
- `started_at`, `finished_at`, `duration_ms` time the check.
- `result` is `pass`, `fail`, or `inconclusive`. `reason_code` is a closed
  classification (`check_errors`, `repo_unreachable`, `cancelled`, `other`) and
  `reason` its human text, capped at 4096 bytes: a pass carries neither, a
  non-pass carries both. `reason` opens with the cause in plain words, and
  restic's own message follows.

| What happened | `result` | `reason_code` | `reason` opens with |
|---|---|---|---|
| restic found no errors | `pass` | `null` | |
| restic reported errors | `fail` | `check_errors` | restic reported errors |
| The check was cancelled | `inconclusive` | `cancelled` | the check was cancelled before it finished |
| The check hit a time limit | `inconclusive` | `cancelled` | the check ran out of time after (the limit) |
| The repository is locked (restic exit 11) | `inconclusive` | `other` | the repository is locked by another process, and stayed locked for 2m |
| There is no repository (exit 10) | `inconclusive` | `repo_unreachable` | there is no repository at this location |
| The password is refused (exit 12) | `inconclusive` | `repo_unreachable` | the repository refused the password |
| restic cannot open the repository, for example because the backend is down or refuses the login | `inconclusive` | `repo_unreachable` | restic could not open the repository |
| restic cannot make its lock, for example because the backend takes no writes or a lock file is damaged | `inconclusive` | `other` | restic could not lock the repository |
| restic loses its lock during the check | `inconclusive` | `other` | restic could not keep its lock on the repository, and stopped |
| restic was killed, for example for lack of memory | `inconclusive` | `other` | restic was killed before it finished |
| restic crashed (exit 2) | `inconclusive` | `other` | restic crashed before it finished |
| restic exited 0, but its output did not end within 30 seconds | `inconclusive` | `other` | restic ended without an error, but something it had started kept its output open for 30s more |
| restic did not start | `inconclusive` | `other` | restic could not be started |
| restic ended in any other way | `inconclusive` | `other` | restic ended without a verdict on the repository |

An `inconclusive` check says nothing about the state of the repository. It is
neither a pass nor proof of damage. restic's answers set some limits:

- A `fail` needs restic's word: its verdict that the repository contains errors, a
  damaged or missing pack, tree or snapshot that it named, or a key or config file
  that it calls damaged. The exit code is not enough, because restic exits 1 for
  damage and for a backend it cannot reach.
- When the backend goes away in the middle of a check, restic lists all it could not
  read as errors in the repository and gives its verdict. So the record is a `fail`.
  The `reason` then has the backend's own error, as in
  `List(data) failed: unexpected HTTP response (403)`. Run the check again before
  you follow any `restic repair` command in it.
- When restic has named a damaged pack, tree or snapshot and the check is then cut
  off, the record is a `fail`. What restic names after it was told to stop does
  not count.
- A repository that lost its `config` file reads as "no repository", and one that
  lost all of its key files reads as a refused password, because restic gives the
  same answer. Look into an `inconclusive` check of a repository that worked
  before.

The daemon sends an Error alert with the same `reason` for every scheduled check
that is not a pass. Its title says "integrity check failed" for a `fail` and
"integrity check did not finish" for an `inconclusive` one. A check that the
daemon's own stop cut off sends no alert. Its record is `inconclusive` with
`cancelled`. Nor does a check of a repository that is not there send one, when no good
run is on record for the service or, with the repository missing or empty, for any
service that uses it. The record is written as for any check, with
`repo_unreachable`, and the daemon's log says `daemon: there is no backup yet`. The
same holds for a scheduled verify that finds no snapshot, and for prune. With one good
run on record, or without a `state_dir`, it is an Error as before.

The check result is reflected in the CLI exit status (0 for pass, non-zero for
fail or inconclusive), the same as verify.

## The inventory record: ballast.inventory.v1

`ballast inventory --json` writes one `ballast.inventory.v1` document to stdout:
the set of services Ballast currently discovers and would back up and verify, on
this host, right now. Unlike the run and verify records it is not persisted, it
is produced on demand and carries no `_id`: it is a point-in-time view a
controller reads over a process boundary. The Billet agent is that consumer: it
shells to the `ballast` binary (it never links it) and reads this document for
its heartbeat, to know which services on a host are enrolled and whether each is
set up to be proven restorable.

It is built from exactly the same discovery pass and label semantics the daemon
drives, so the inventory matches what Ballast would actually back up and verify:
a service appears only when its container is currently discoverable with
`ballast.enable=true` (or the `tagwright.backup.*` alias), and every field is the
daemon's own resolved view, never a re-read of raw labels.

A service whose labels do not work is not backed up, so it is not in the
document, and stderr names it and the label. When two running containers have one
service name, both are in it and stderr says so. The exit status is 0 in both
cases.

Field by field:

- `record` is the constant `ballast.inventory.v1`, the discriminator a reader
  dispatches on.
- `host_id` is the same stable host identity the run and verify records key on
  (see `ballast identity`); inventory is refused if it cannot be resolved, so a
  document never carries an invalid host.
- `generated_at` is when the inventory was taken, RFC 3339 UTC with a literal
  `Z`, like every other timestamp here.
- `services[]` is one entry per discovered service, sorted by `name` so the same
  host yields a stable document across heartbeats regardless of the runtime's
  listing order. Each entry carries:
  - `name` is the resolved service identity (`ballast.name`, else the compose
    service, else the container name), the same identity the other records and
    the other subcommands use.
  - `runtime` is the engine (`docker` or `podman`) and `runtime_ref` is the same
    open runtime locator map the run and verify records carry: `container_name`
    and `container_id` always, `compose_project` when the service belongs to a
    compose project.
  - `enabled` is whether the service is opted in. It is always `true` for a
    listed service, since discovery yields no entry for a container that is not
    enabled; it is carried explicitly so the field is unambiguous to a reader.
  - `repo_id` is the destination name, a colon, then the repository path within
    it, exactly as on a run or verify record, no credentials.
  - `verify_configured` is whether the service carries any `verify.*` label, the
    same opt-in flag that turns on the backup-time manifest. `probe_declared` is
    the narrower fact of whether a `verify.probe` is set. A service can be
    verify-configured (files mode) without declaring a probe.
  - `backup_schedule` is the service's own `ballast.schedule` when it set one,
    and `null` when it did not (the global default schedule then applies). A
    reader treats `null` as "unset", never as an empty schedule.

The `ballast.inventory.v1` schema is not yet formally frozen. If one is
published, it lives alongside the run and verify schemas in the
billet-evidence repository (`billet-evidence/schema/ballast/`), the schema home
for every Ballast record, and this prose is the contract until then.
