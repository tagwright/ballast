// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package engine defines the backup engine Ballast drives, and the restic
// implementation of it. Ballast owns discovery, scheduling, and orchestration;
// the engine owns the bytes. The interface is intentionally small and functional
// (no restic-specific vocabulary leaks into the method set) so a second driver,
// most likely kopia, can slot in later without forcing a relabel or a rewrite.
//
// One repository per service is the model: every Repo here is a single service's
// isolated repository, with its own password and its own lock domain.
package engine

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

// ErrNotImplemented is returned by driver methods that are not wired up yet.
var ErrNotImplemented = errors.New("engine: not implemented")

// Errors a driver reports for the three repository states a caller treats
// differently. They match with errors.Is, whatever text the engine printed.
var (
	// ErrNoRepository means there is no repository at the location (restic
	// exit 10).
	ErrNoRepository = errors.New("engine: no repository at this location")
	// ErrLocked means another process holds a lock on the repository (restic
	// exit 11).
	ErrLocked = errors.New("engine: repository is locked")
	// ErrWrongPassword means the repository password was refused (restic exit
	// 12).
	ErrWrongPassword = errors.New("engine: wrong repository password")
)

// ErrCheckErrors is what an error of Check matches when the check found errors
// in the repository, also when it was cut off after that, or could not even open the
// repository for a damaged file. Any other error of Check says nothing about the
// state of the repository.
var ErrCheckErrors = errors.New("engine: the repository has errors")

// Other ends of a Check.
var (
	// ErrNotOpened means the check could not open the repository, because the
	// backend is down, for example, or refuses the login.
	ErrNotOpened = errors.New("engine: the repository could not be opened")
	// These are for Cause alone.
	errNotLocked = errors.New("engine: the repository could not be locked")
	errLockLost  = errors.New("engine: the lock on the repository was lost")
	errNoVerdict = errors.New("engine: no verdict on the repository")
)

// Engine is a backup engine Ballast can drive. Implementations shell out to a
// proven backup tool and parse its structured output. They must not lose or
// mutate data on their own initiative: Ballast decides when to forget and prune.
type Engine interface {
	// EnsureRepo initializes the repository if it does not yet exist, and is a
	// no-op if it does.
	EnsureRepo(ctx context.Context, repo Repo) error

	// Backup writes one snapshot. Exactly one source is set on the request:
	// Paths for a filesystem backup, or Stdin for a streamed dump. Backup
	// returns once the engine has ended, and a Read of Stdin can then still be
	// in progress. The caller ends it, by closing what it reads from.
	Backup(ctx context.Context, req BackupRequest) (BackupResult, error)

	// PlanForget sorts every snapshot in the repository into those a retention
	// policy keeps and those it does not. It deletes nothing and waits for no
	// lock. A policy with no rule, a repository with no snapshots, and an answer
	// that cannot be read are errors.
	PlanForget(ctx context.Context, repo Repo, policy RetentionPolicy) (ForgetPlan, error)

	// DeleteSnapshots removes the snapshots with these IDs and no others. An ID
	// that is already gone is not an error. It does not prune repository data;
	// that is a separate step.
	DeleteSnapshots(ctx context.Context, repo Repo, ids ...string) error

	// Prune reclaims space from data no snapshot references.
	Prune(ctx context.Context, repo Repo) error

	// Check verifies repository integrity. See ErrCheckErrors for what its error
	// means.
	Check(ctx context.Context, repo Repo, readData bool) error

	// Snapshots lists the snapshots in a repository.
	Snapshots(ctx context.Context, repo Repo) ([]Snapshot, error)

	// Restore restores a snapshot to a target directory.
	Restore(ctx context.Context, req RestoreRequest) error

	// List calls each with the nodes an engine reports for dir in a snapshot,
	// from tree metadata alone: nothing is restored. dir is a path as the
	// snapshot holds it (an absolute path), and "" is the whole snapshot with
	// everything in it. The nodes may include dir itself or deeper ones, so a
	// caller that wants the entries directly under dir filters them. They come
	// one at a time and are not kept, so a snapshot can hold any number. When
	// List fails, the nodes so far are not the whole listing.
	List(ctx context.Context, repo Repo, snapshotID, dir string, each func(Node)) error

	// Name identifies the driver, e.g. "restic".
	Name() string
}

// Repo is one service's isolated repository.
type Repo struct {
	// URL is the engine-native location, e.g. "/repos/photos" or
	// "s3:https://acc.r2.cloudflarestorage.com/bucket/photos". It is built from a
	// named destination in Ballast's config, never from a label, so engine-native
	// syntax stays out of the public grammar.
	URL string

	// Password resolves the repository password lazily. It is passed to the child
	// process via a file or environment variable, never on the argv and never
	// logged. For Ballast this derives from the master key (HKDF) unless a
	// per-service secret overrides it.
	Password func() (string, error)

	// Env carries backend credentials (e.g. AWS_ACCESS_KEY_ID) into the child
	// process environment only. Resolved from named secrets, never from labels.
	Env map[string]string

	// GuardInit, when non-nil, is consulted by EnsureRepo at the single moment
	// it has found the repository uninitialized or empty and is about to create
	// a fresh one. A non-nil return aborts that auto-initialization and becomes
	// EnsureRepo's error; a nil return (or a nil GuardInit) initializes exactly
	// as before. It is never called for a healthy repository, only on the
	// would-init path.
	//
	// This is how Ballast turns a silent auto-init into a loud failure for a
	// destination that has vanished: the orchestrator supplies a guard that
	// refuses the init when the service has backed up successfully before, so a
	// wiped or misconfigured destination surfaces as a failed run instead of
	// being papered over with an empty new repository (which would destroy the
	// "your backups are gone" signal). Leaving it nil preserves the original
	// always-init behavior, so every existing caller and test is unchanged. The
	// engine stays ignorant of what the guard consults; the decision lives with
	// the caller.
	GuardInit func() error
}

// versionTimeout bounds the lookup of an engine's version.
const versionTimeout = 10 * time.Second

// VersionOf returns the version of eng for a record. The lookup is an optional
// capability, a method Version(context.Context) string. An engine without it, or
// one that does not answer in versionTimeout, is "unknown", which the records
// permit.
func VersionOf(eng any) string {
	if v, ok := eng.(interface{ Version(context.Context) string }); ok {
		ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
		defer cancel()
		if got := v.Version(ctx); got != "" {
			return got
		}
	}
	return "unknown"
}

// BackupRequest is a single snapshot to write.
type BackupRequest struct {
	Repo Repo

	// Host pins restic's --host to the stable service name so container-id churn
	// never fragments snapshot grouping.
	Host string

	// Tags are applied to the snapshot (Ballast adds its automatic tags on top).
	Tags []string

	// Excludes are glob patterns to skip. ExcludeCaches honors CACHEDIR.TAG.
	Excludes      []string
	ExcludeCaches bool

	// Source: exactly one of Paths or Stdin is set.
	Paths         []string  // filesystem backup
	Stdin         io.Reader // streamed dump (piped from an exec), see Engine.Backup
	StdinFilename string    // stable filename for a streamed snapshot
}

// BackupResult reports what a backup produced.
type BackupResult struct {
	SnapshotID string
	BytesAdded uint64
	FilesNew   uint64
	Duration   time.Duration

	// BytesProcessed and FilesProcessed are the totals the engine scanned for
	// this snapshot (not just the new/changed bytes in BytesAdded/FilesNew).
	// restic reports them in its summary; the run record surfaces them as its
	// nullable bytes_processed/files_processed. They are zero, not an error,
	// for an engine or a backup that does not report them.
	BytesProcessed uint64
	FilesProcessed uint64
}

// RetentionPolicy mirrors restic's keep-* policy. A zero int means the dimension
// is unset. These names map cleanly onto kopia's keep fields too, keeping the
// interface engine-neutral. A service's labeled policy REPLACES the global one
// wholesale; there is no per-dimension merge.
type RetentionPolicy struct {
	Last     int
	Hourly   int
	Daily    int
	Weekly   int
	Monthly  int
	Yearly   int
	Within   string   // restic duration, e.g. "7d"; empty if unset
	KeepTags []string // snapshots with these tags are never forgotten
}

// ForgetPlan is what a retention policy would do to a repository. Every snapshot
// that was in the repository when the plan was made is in one of the lists.
type ForgetPlan struct {
	Keep   []Snapshot
	Remove []Snapshot
}

// Snapshot is one snapshot in a repository.
type Snapshot struct {
	ID       string
	Time     time.Time
	Host     string
	Tags     []string
	Paths    []string
	Hostname string
	Bytes    uint64 // that the backup read, 0 when the engine does not say
}

// Kind returns the tag that says what the snapshot holds: "fs" for the files of
// the service, "stream=<id>" for one of its dumps, and "" when it has neither. A
// run makes at most one of each kind. The tags of the user's own come before
// ballast's, so the last one that fits counts.
func (s Snapshot) Kind() string {
	for _, tag := range slices.Backward(s.Tags) {
		if tag == "fs" || strings.HasPrefix(tag, "stream=") {
			return tag
		}
	}
	return ""
}

// SavedFor splits the snapshots of a repository: those that were saved for service,
// and the sorted names of the others. ballast saves each one under the name of its
// service, and services can share a repository.
func SavedFor(snaps []Snapshot, service string) (own []Snapshot, others []string) {
	for _, s := range snaps {
		if s.Host == service {
			own = append(own, s)
		} else {
			others = append(others, s.Host)
		}
	}
	slices.Sort(others)
	return own, slices.Compact(others)
}

// Latest returns the newest snapshot of a kind that is accepts, see
// Snapshot.Kind. Only when no snapshot says its kind is it the newest of all.
func Latest(snaps []Snapshot, is func(kind string) bool) (latest Snapshot, ok bool) {
	tagged := slices.ContainsFunc(snaps, func(s Snapshot) bool { return s.Kind() != "" })
	for _, s := range snaps {
		if (!tagged || is(s.Kind())) && (!ok || s.Time.After(latest.Time)) {
			latest, ok = s, true
		}
	}
	return latest, ok
}

// Node is one entry in a snapshot's file tree.
type Node struct {
	Name string // last path segment
	Type string // restic node type: "file", "dir", "symlink", ...
	Path string // absolute path inside the snapshot, with U+FFFD for each byte that is not valid UTF-8
}

// RestoreRequest restores a snapshot (or the latest, if SnapshotID is "latest")
// to Target.
type RestoreRequest struct {
	Repo       Repo
	SnapshotID string
	Target     string
	Include    []string // restore only these paths, if set
}
