// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package record defines ballast.run.v1, the machine-readable document Ballast
// writes once per backup run. It is a pure data-and-IO package: the
// orchestrator builds a Run from a finished run's facts and hands it here to
// serialize and persist.
//
// The struct mirrors the frozen ballast.run.v1 schema field for field. The
// canonical schema lives in the billet-evidence repository, not here (a
// licensing-placement decision is pending); docs/RECORDS.md describes the
// record in prose and points at it. Every optional value is an explicit null
// (a pointer with no omitempty), never an absent member, because the contract
// requires a reader to tell not-known from not-reported and the required list
// is the full member list.
package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tagwright/ballast/internal/safename"
)

// RecordType is the discriminator every run record carries.
const RecordType = "ballast.run.v1"

// Run is one ballast.run.v1 document.
type Run struct {
	Record         string            `json:"record"`
	RunID          string            `json:"run_id"`
	HostID         string            `json:"host_id"`
	Runtime        string            `json:"runtime"`
	RuntimeRef     map[string]string `json:"runtime_ref"`
	Service        string            `json:"service"`
	RepoID         string            `json:"repo_id"`
	RepoProperties RepoProperties    `json:"repo_properties"`
	Trigger        string            `json:"trigger"`
	RequestedBy    *string           `json:"requested_by"`
	SnapshotID     *string           `json:"snapshot_id"`
	SnapshotTime   *string           `json:"snapshot_time"`
	StartedAt      string            `json:"started_at"`
	FinishedAt     string            `json:"finished_at"`
	DurationMs     uint64            `json:"duration_ms"`
	Paths          []string          `json:"paths"`
	BytesAdded     uint64            `json:"bytes_added"`
	FilesNew       uint64            `json:"files_new"`
	BytesProcessed *uint64           `json:"bytes_processed"`
	FilesProcessed *uint64           `json:"files_processed"`
	Streams        []Stream          `json:"streams"`
	Hooks          Hooks             `json:"hooks"`
	StoppedForBkp  bool              `json:"stopped_for_backup"`
	Retention      *Retention        `json:"retention"`
	Manifest       *Manifest         `json:"manifest"`
	Exit           int               `json:"exit"`
	Error          *string           `json:"error"`
	BallastVersion string            `json:"ballast_version"`
	Engine         Engine            `json:"engine"`
}

// RepoProperties is the repository fact block. Each member is null when the
// property was not assessed, never inferred.
type RepoProperties struct {
	Backend   *string `json:"backend"`
	Offsite   *bool   `json:"offsite"`
	Immutable *bool   `json:"immutable"`
	Encrypted *bool   `json:"encrypted"`
}

// Stream is one stream.<id> outcome.
type Stream struct {
	ID         string  `json:"id"`
	Filename   string  `json:"filename"`
	Bytes      uint64  `json:"bytes"`
	Exit       int     `json:"exit"`
	DurationMs uint64  `json:"duration_ms"`
	Error      *string `json:"error"`
}

// Hooks carries the pre and post consistency-hook outcomes, each null when the
// hook was not declared.
type Hooks struct {
	Pre  *Hook `json:"pre"`
	Post *Hook `json:"post"`
}

// Hook is one exec.pre or exec.post outcome.
type Hook struct {
	Exit       int     `json:"exit"`
	DurationMs uint64  `json:"duration_ms"`
	Error      *string `json:"error"`
}

// Retention is the forget pass outcome, null on the run when it did not run.
type Retention struct {
	Applied          bool    `json:"applied"`
	SnapshotsRemoved uint64  `json:"snapshots_removed"`
	Error            *string `json:"error"`
}

// Manifest is the backup-time manifest handle, null when none was recorded.
type Manifest struct {
	Entries  uint64 `json:"entries"`
	Bytes    uint64 `json:"bytes"`
	Digest   string `json:"digest"`
	Location string `json:"location"`
}

// Engine names the backup engine and its version.
type Engine struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Marshal renders r as indented JSON with a trailing newline.
func Marshal(r *Run) ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("record: marshal: %w", err)
	}
	return append(data, '\n'), nil
}

// CountSuccessfulRuns reports how many successful run records exist for service
// under stateDir, reading exactly the runs/<service>/ tree Write persists into.
// A run counts as successful when its record's exit is 0, which the run-record
// builder sets only for a run that produced and kept a snapshot.
//
// It is ballast's "has this service ever backed up before" signal, used to tell
// a genuinely new service (which should auto-initialize its repository on its
// first backup) apart from a service whose destination has vanished (which must
// fail loudly rather than be silently re-initialized). That distinction is only
// as reliable as stateDir's persistence: these records must live on a durable
// mount that survives a container restart and recreation, or a
// previously-backed-up service would look new and defeat the safeguard. In the
// deployment stateDir is /var/lib/ballast, backed by the persistent
// ballast-state named volume for exactly this reason.
//
// A missing runs/<service>/ directory means the service has no history and
// returns 0 with no error (the ordinary new-service case). A file that cannot
// be read or parsed as a run record is skipped rather than failing the count,
// so one malformed record cannot wedge the guard; a directory that exists but
// cannot be listed is a real error, returned to the caller to handle.
func CountSuccessfulRuns(stateDir, service string) (int, error) {
	count := 0
	_, err := readRuns(stateDir, service, func(data []byte) error {
		// Decode only the exit field: a partially-written or
		// schema-drifted record should still be classifiable by the one
		// field this signal depends on, without coupling the count to the
		// full record shape.
		var rec struct {
			Exit int `json:"exit"`
		}
		err := json.Unmarshal(data, &rec)
		if err == nil && rec.Exit == 0 {
			count++
		}
		return err
	})
	return count, err
}

// readRuns hands each run record of service under stateDir to read, and counts
// those that cannot be read or that read refuses. A service without a folder has
// none.
func readRuns(stateDir, service string, read func(data []byte) error) (unread int, err error) {
	dir := filepath.Join(stateDir, "runs", service)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("record: read runs dir %q: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil {
			err = read(data)
		}
		if err != nil {
			unread++
		}
	}
	return unread, nil
}

// RunsOf returns the host's run records of service under stateDir. Releases back to
// 00.05.00 wrote them.
//
// A record with another host's identity does not count: a state folder that was
// copied to a second host, and given an identity of its own there, still has the
// first one's. unread counts the records that say nothing, because they cannot be
// read or are cut short. A folder that cannot be listed counts as one of them.
func RunsOf(stateDir, service, hostID string) (runs []Run, unread int) {
	if stateDir == "" || safename.Name(service) != nil {
		return nil, 0
	}
	unread, err := readRuns(stateDir, service, func(data []byte) error {
		var run Run
		err := json.Unmarshal(data, &run)
		if err == nil && run.HostID == hostID {
			runs = append(runs, run)
		}
		return err
	})
	if err != nil {
		unread++
	}
	return runs, unread
}

// Read returns the record of one run of service, as Write left it.
func Read(stateDir, service, runID string) (*Run, error) {
	for _, name := range []string{service, runID} {
		if err := safename.Name(name); err != nil {
			return nil, fmt.Errorf("record: %w", err)
		}
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "runs", service, runID+".json"))
	if err != nil {
		return nil, fmt.Errorf("record: read: %w", err)
	}
	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("record: parse run %s of %s: %w", runID, service, err)
	}
	return &run, nil
}

// FirstSeen returns when the daemon first saw service, for one that has no run on
// record. The first call notes now, and later ones read that. A note that does not say,
// or that is still to come, from a clock that was wrong, is made anew.
//
// The note is one line with the time in stateDir/first-seen/<service>, outside the
// folders of the records, so nothing that reads those meets it. It is small, and is
// never deleted: ballast cannot tell a service that is gone from one that is away.
func FirstSeen(stateDir, service string, now time.Time) (time.Time, error) {
	if err := safename.Name(service); err != nil {
		return time.Time{}, fmt.Errorf("record: invalid service name: %w", err)
	}
	dir := filepath.Join(stateDir, "first-seen")
	path := filepath.Join(dir, service)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, fmt.Errorf("record: read first sight: %w", err)
	}
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil && !at.After(now) {
		return at, nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return time.Time{}, fmt.Errorf("record: create dir %q: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".new-*")
	if err != nil {
		return time.Time{}, fmt.Errorf("record: write first sight: %w", err)
	}
	_, err = f.WriteString(now.UTC().Format(time.RFC3339) + "\n")
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return time.Time{}, fmt.Errorf("record: write first sight: %w", err)
	}
	return now, nil
}

// Write persists r under stateDir/runs/<service>/<run_id>.json and returns the
// path it wrote. Parent directories are created as needed.
func Write(stateDir string, r *Run) (string, error) {
	if err := safename.Name(r.Service); err != nil {
		return "", fmt.Errorf("record: invalid service name: %w", err)
	}
	dir := filepath.Join(stateDir, "runs", r.Service)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("record: create dir %q: %w", dir, err)
	}
	path := filepath.Join(dir, r.RunID+".json")

	data, err := Marshal(r)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", fmt.Errorf("record: write %q: %w", path, err)
	}
	return path, nil
}
