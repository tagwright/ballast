# Recovery

This document is for the day something has gone wrong: the host is gone, the
compose stack is gone, or you just need a repository password and Ballast
is not running. Read it before you need it.

## How repository passwords are derived

Ballast does not store a password per repository. It stores exactly one
secret, the master key, and derives every service's restic repository
password from it with HKDF-SHA256, keyed on the service name. The derivation
is deterministic: the same master and the same service name always produce
the same password, every time, on any machine.

That has one consequence worth stating plainly: the master key plus the
service name is enough to recover a repository's password. No per-service
state, no database, no file Ballast wrote anywhere, is needed. If you have
the master and you know what the service was called, you can always get back
in.

There is one exception. A service with a `ballast.password-secret` label does
not use the master key. Its repository opens only with the value of the secret
the label names. For such a service, the master key and the name are not
enough, and nothing can derive the password. Back up that secret off the host,
as you do the master key, and write down which service uses it. The label is
gone when the container is.

## Generating the master

Generate the master with:

```
openssl rand -base64 32
```

Store the output as the SOPS secret named `repo-master-key`. It must be a
single line with no surrounding whitespace: Ballast trims leading and
trailing whitespace on read, but the value SOPS decrypts to disk (or the
environment variable it falls back to) should already be exactly one line,
with nothing else in the file.

Do not reuse a master key across installations you want to be able to
recover independently, and do not derive it from anything memorable. Let
`openssl rand` generate it.

## The catastrophic-loss property

Losing the master key is unrecoverable. There is no brute-force path around
it: restic repositories are encrypted with scrypt-derived keys from a
256-bit password, and a lost master means every derived password is gone
with it. There is no support request, no backup service, no amount of
compute that gets a repository back once the master that derived its
password is gone.

This means the master key is the single most important thing Ballast
touches, more important than any individual repository, because it is what
every repository ultimately depends on. Treat it accordingly:

- Back up the SOPS-encrypted master key file itself, off the host.
- Back up the age key that decrypts it, off the host, separately.

Both matter. An on-host-only age key dies with the host exactly as surely as
losing the master itself would: if the age key only ever lived on the
machine that failed, the SOPS-encrypted master you backed up elsewhere is
just ciphertext you can no longer open. Keep both copies somewhere that
survives the host being gone entirely, and keep them in a place you'll
actually remember to look during a real recovery.

## The rename caveat

A service's derived password is bound to its name: the HKDF info parameter
is `service:<name>`, so a different name derives a different password, and
therefore points at what restic sees as a different (and, to your existing
repository, unreachable) repository.

If you rename a service, its old repository is orphaned under the old
derivation unless you carry the old name forward on purpose. If you need to
rename a service but keep its backup history, pin the original name with the
`ballast.name` label rather than relying on the compose service name or
container name, so the identity used for derivation stays fixed across the
rename.

## Normal recovery

With Ballast still available, recovering a repository password is one
command:

```
ballast key <service>
```

This prints the service's repository password to stdout and nothing else.
It needs only the master secret, resolved the same way the daemon resolves
it, and works with no Docker socket and no running container, which is
exactly the situation a disaster-recovery run is usually in.

For a service with `ballast.password-secret`, this is not the password of its
repository. `ballast key` warns about it on stderr when it can still see the
service's container. Once the container is gone it cannot know, so check your
compose file. The password is then the value of the secret the label names.

Use the printed password with restic directly:

```
export RESTIC_PASSWORD_FILE=/path/to/password_file
# or: export RESTIC_PASSWORD=<the printed value>
restic -r <repo> snapshots
```

Avoid leaving the password in shell history or an unencrypted log. Prefer
piping it straight into `RESTIC_PASSWORD_FILE` or a password manager over
pasting it somewhere it will linger.

## Listing and restoring snapshots

Reaching for `ballast key` plus raw `restic` commands is rarely the first
move. If the Ballast binary and its config are both available, `ballast
snapshots` and `ballast restore` are the normal way to list and restore a
service's repository, and they resolve the repository automatically instead
of making you assemble a restic URL and password by hand.

```
ballast snapshots <service>
ballast restore <service> --target /path/to/restore/into
```

Both commands resolve the repository the same way: the `ballast.*` labels of
`<service>`'s container name it, exactly as for a scheduled backup. That is the
common case: the container that owns the repository is just stopped or
misbehaving, not gone.

For the actual disaster-recovery case, where the container (and its labels)
no longer exist at all, name the repository with flags:

```
ballast snapshots <service> --destination <name> [--repo-path <path>] [--password-secret <secret name>]
ballast restore <service> --destination <name> [--repo-path <path>] [--password-secret <secret name>] --target /path/to/restore/into
```

- `--destination` names a destination from `ballast.yml` (what `ballast.repo`
  would otherwise have selected).
- `--repo-path` is the sub-path within it. The default is the service name. A slash
  at its start or end makes no difference.
- `--password-secret` names the secret that holds the repository password, for a
  service that had `ballast.password-secret`. It takes the name of the secret and
  never the password.

### Check the backups of an app that is gone

Nothing checks the repository of an app once its container is gone. `ballast check`
does it by hand and takes the same flags:

```
ballast check <service> --destination <name> [--repo-path <path>] [--password-secret <secret name>] [--read-data]
```

The record goes on where those from before the container went end. With
`--read-data` restic also reads all of the backed-up data. Do that once after you
retire an app: its repository does not change any more. A path with no repository is
`inconclusive`, and Ballast makes nothing there.

### When the flags and the labels differ

A flag also counts while the container exists, so you can restore from another
copy than the one the labels name. Each flag replaces only its own label. The
rest still comes from the labels, `ballast.password-secret` included. stderr says
which repository is used when it is not the one of the labels.

With `--destination`, a command also goes on when Ballast cannot read the labels:
no engine answers, a label is wrong, or two running containers have the name. A
warning on stderr says so.

### Choosing the snapshot

A backup saves the files of a service as one snapshot, and each of its dumps
(`ballast.stream.<id>.*`) as another. The TAGS column of `ballast snapshots`
shows which is which: `fs` for the files, `stream=<id>` for a dump. `ballast
restore` takes one of them with `--snapshot`:

- `latest`, the default, is the newest snapshot of the files.
- `stream=<id>` is the newest dump of that stream.
- An ID is that snapshot, whatever it holds.

So a service with files and a database dump needs two restores. stderr says what
else there is, so check it before you use the files:

- When `latest` restores the files and the repository also holds dumps, stderr
  gives the time of both and the flag that restores the newest dump. After a
  service has moved from files to dumps, its last files snapshot can be years old.
- When the service has dumps only, `latest` restores the newest one.
- When more than one host saved snapshots of the service, stderr names the host of
  the one that is restored, and the newest of each other host, and says which of
  them is the one you are on. It also names the host when it is not that one, as
  after a host was rebuilt.

`latest` and `stream=<id>` take only snapshots that were saved under the service
name you give, which is the HOST column of `ballast snapshots`. Services can share
a repository, and a service can have been renamed. When there are only snapshots
of other names, the restore stops and lists those names. It also lists them when the
service has no snapshot of the kind you want, since that one can be there under its
old name. To restore one of them, pass its ID.

Repeat `--include <pattern>` to restore a subset of paths.

Use raw `restic` only when you have to: with a password from `ballast key` when
the config is gone, and with the [recipe below](#recovery-without-ballast) when
the `ballast` binary is gone too.

## Locked repositories

restic takes a lock on the repository while a command runs. When a command is
stopped (a daemon stop, a container recreate, a timeout), Ballast sends restic
SIGTERM first, and restic removes its own lock and exits. If restic is killed
outright instead (the kernel's out-of-memory killer, a stop that outlasts the
grace period, a power loss), its lock stays in the repository. A lock left by a
backup or restore does not block backups, but it makes `forget`, `prune` and
`check` fail with exit code 11. A lock left by a prune or check blocks
everything on that repository until it is cleared.

Ballast clears such a lock by itself, and only when it has to. When one of its
restic commands exits 11, Ballast runs a plain `restic unlock` once, then runs
the same command once more and waits up to two minutes for the lock. If the
repository is still locked, the run fails with restic's own error. An integrity
check is recorded as `inconclusive` then, and its reason says the repository is
locked. A command that finds no lock runs once.

The daemon's own jobs do not run into the lock of a scheduled check that reads the
data. They [wait until it is done](LABELS.md#checks-on-a-schedule).

A plain `restic unlock` removes only locks restic itself calls stale: a lock
more than 30 minutes old, or a lock made on the same host name by a process that
is gone. A live restic refreshes its lock every 5 minutes. So a second Ballast,
Billet or a restic you started by hand keeps its lock when its host name differs
from Ballast's, and Ballast waits for it instead. The second point below says
when the names are the same. Ballast never runs `restic unlock --remove-all`,
and you should not either while anything else uses the repository.

Two things to know:

- A container's host name changes when the container is recreated, so a lock
  left by a killed container is not "made on this host" from the new
  container's point of view. It clears once it is 30 minutes old. A run in that
  window can still fail with exit 11, and the next one succeeds.
- Two containers that share a repository must not share a host name. Each would
  judge the other's lock to belong to a process on its own host, look for that
  process in its own process list, find nothing, and remove a lock that is
  live. With a prune on one side and a backup on the other, that can damage the
  repository. The same fixed `hostname:` on both does this. So do
  `network_mode: host` and `uts: host`, which give a container the host's own
  name. Ballast can then also take the live lock of a restic you run by hand on
  that host. Leave all three out of Ballast's compose file, as the ones in the
  README do.

If you do need to clear a lock by hand, once you are sure nothing else is
running against the repository, use the plain form:

```
restic -r <repo> unlock
```

## Recovery without Ballast

If the Ballast binary itself is unavailable, the derivation is simple enough
to reproduce by hand with nothing but a standard library. This is the v1
construction, frozen: it will not change, and any future version bump ships
as a new, separately-named derivation rather than an edit to this one.

The construction:

- Hash: SHA-256
- IKM (secret): the master key's text bytes, used verbatim (not base64-decoded)
- Salt: `tagwright.ballast.repo-key.v1`
- Info: `service:<name>`
- Output length: 32 bytes
- Encoding: base64, URL-safe alphabet, no padding

Python (standard library only):

```python
import hashlib
import hmac
import base64

def derive_repo_password(master: str, service: str) -> str:
    ikm = master.encode("utf-8")
    salt = b"tagwright.ballast.repo-key.v1"
    info = ("service:" + service).encode("utf-8")

    prk = hmac.new(salt, ikm, hashlib.sha256).digest()

    okm = b""
    t = b""
    counter = 1
    while len(okm) < 32:
        t = hmac.new(prk, t + info + bytes([counter]), hashlib.sha256).digest()
        okm += t
        counter += 1
    okm = okm[:32]

    return base64.urlsafe_b64encode(okm).rstrip(b"=").decode("ascii")

# derive_repo_password("<master key text>", "<service name>")
```

Go (standard library plus `crypto/hkdf`, Go 1.24+):

```go
package main

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

func derivedRepoPassword(master, service string) (string, error) {
	info := "service:" + service
	key, err := hkdf.Key(sha256.New, []byte(master), []byte("tagwright.ballast.repo-key.v1"), info, 32)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(key), nil
}
```

Both snippets take the master key's raw text (not base64-decoded) and a
service name, and produce the same restic repository password `ballast key`
would. This is the entire recovery story once the tool itself is gone: the
master key, the service name, and this recipe. For a service with
`ballast.password-secret` it is the value of that secret instead.

## See also

- [README](../README.md), for how Ballast resolves secrets in normal
  operation.
- [SECURITY.md](SECURITY.md), for what the master key protects.
