// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package record

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeRun persists a minimal run record for service with the given run id and
// exit code, through the same Write path production uses, so the count under
// test reads exactly what a real run leaves behind.
func writeRun(t *testing.T, stateDir, service, runID string, exit int) {
	t.Helper()
	r := &Run{
		Record:  RecordType,
		RunID:   runID,
		Service: service,
		Exit:    exit,
	}
	if _, err := Write(stateDir, r); err != nil {
		t.Fatalf("Write(%s/%s): %v", service, runID, err)
	}
}

func TestCountSuccessfulRuns_NoHistory(t *testing.T) {
	dir := t.TempDir()

	// A service that has never run has no runs/<service>/ directory at all.
	// This is the ordinary new-service case and must count as zero, with no
	// error, so its first backup is allowed to auto-initialize.
	n, err := CountSuccessfulRuns(dir, "brand-new-service")
	if err != nil {
		t.Fatalf("CountSuccessfulRuns on missing history: %v", err)
	}
	if n != 0 {
		t.Errorf("count = %d, want 0 for a service with no run history", n)
	}
}

func TestCountSuccessfulRuns_CountsOnlyExitZero(t *testing.T) {
	dir := t.TempDir()

	// Two successful runs (exit 0) and one failed run (exit 1) for the service.
	writeRun(t, dir, "gitea", "01J000000000000000000000A0", 0)
	writeRun(t, dir, "gitea", "01J000000000000000000000A1", 1)
	writeRun(t, dir, "gitea", "01J000000000000000000000A2", 0)

	// A different service's records must not leak into gitea's count.
	writeRun(t, dir, "nextcloud", "01J000000000000000000000B0", 0)

	n, err := CountSuccessfulRuns(dir, "gitea")
	if err != nil {
		t.Fatalf("CountSuccessfulRuns: %v", err)
	}
	if n != 2 {
		t.Errorf("count = %d, want 2 (only the exit-0 records for gitea)", n)
	}
}

func TestCountSuccessfulRuns_OnlyFailures(t *testing.T) {
	dir := t.TempDir()

	// A service whose only history is failed runs never took a real backup, so
	// nothing was lost: it must count as zero and be allowed to auto-init.
	writeRun(t, dir, "flaky", "01J000000000000000000000C0", 1)
	writeRun(t, dir, "flaky", "01J000000000000000000000C1", 1)

	n, err := CountSuccessfulRuns(dir, "flaky")
	if err != nil {
		t.Fatalf("CountSuccessfulRuns: %v", err)
	}
	if n != 0 {
		t.Errorf("count = %d, want 0 when every prior run failed", n)
	}
}

func TestCountSuccessfulRuns_SkipsUnparseableAndNonJSON(t *testing.T) {
	dir := t.TempDir()

	writeRun(t, dir, "svc", "01J000000000000000000000D0", 0)

	runsDir := filepath.Join(dir, "runs", "svc")
	// A half-written / corrupt record file must be skipped, not fail the count.
	if err := os.WriteFile(filepath.Join(runsDir, "corrupt.json"), []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A non-.json file (a stray temp file, say) must be ignored entirely.
	if err := os.WriteFile(filepath.Join(runsDir, "notes.txt"), []byte("exit 0"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := CountSuccessfulRuns(dir, "svc")
	if err != nil {
		t.Fatalf("CountSuccessfulRuns: %v", err)
	}
	if n != 1 {
		t.Errorf("count = %d, want 1 (corrupt and non-json entries skipped)", n)
	}
}

// TestWriteRejectsTraversingService: Write joins the service name into a path
// under the state dir, so a name that climbs out of it must be refused.
func TestWriteRejectsTraversingService(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	for _, svc := range []string{"../escape", "a/b", ".."} {
		if _, err := Write(state, &Run{Service: svc, RunID: "r1"}); err == nil {
			t.Errorf("Write accepted service %q", svc)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err == nil {
		t.Error("Write created a directory outside the state dir")
	}
}

// TestFirstSeenIsOutsideTheRecords notes services with odd names. Each keeps its first
// time, and no reader of records finds anything.
func TestFirstSeenIsOutsideTheRecords(t *testing.T) {
	dir := t.TempDir()
	first := time.Date(2026, 1, 2, 9, 0, 0, 123, time.UTC)
	names := []string{"photos", "runs", "app.json", "..x", "-rf", "a b", "Zürich ✓", "new\nline", strings.Repeat("x", 255)}
	for _, name := range names {
		if at, err := FirstSeen(dir, name, first); err != nil || !at.Equal(first) {
			t.Errorf("first sight of %q: %v, %v", name, at, err)
		}
		at, err := FirstSeen(dir, name, first.Add(48*time.Hour))
		if err != nil || !at.Equal(first.Truncate(time.Second)) {
			t.Errorf("second sight of %q: %v, %v, want the time of the first", name, at, err)
		}
		if runs, unread := RunsOf(dir, name, "h_0000000000000000"); len(runs)+unread != 0 {
			t.Errorf("%q has %d runs and %d records that cannot be read", name, len(runs), unread)
		}
		if n, err := CountSuccessfulRuns(dir, name); n != 0 || err != nil {
			t.Errorf("%q has %d good runs, %v", name, n, err)
		}
	}
	top, err := os.ReadDir(dir)
	if err != nil || len(top) != 1 || top[0].Name() != "first-seen" {
		t.Errorf("the state folder has %v (%v), want only first-seen", top, err)
	}
	if notes, _ := os.ReadDir(filepath.Join(dir, "first-seen")); len(notes) != len(names) {
		t.Errorf("%d notes, want %d", len(notes), len(names))
	}
	for _, name := range []string{"", "..", "a/b", "../runs", strings.Repeat("x", 256)} {
		if _, err := FirstSeen(dir, name, first); err == nil {
			t.Errorf("%q was noted, want an error", name)
		}
	}
}
