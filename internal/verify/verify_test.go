// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/manifest"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/core/runtime"
)

var baseTime = time.Date(2026, 9, 3, 3, 0, 0, 0, time.UTC)

// emit writes the record to VERIFY_RECORD_OUT (when set) under name.json so an
// external jsonschema pass can validate it against the frozen contract.
func emit(t *testing.T, name string, v *record.Verify) {
	t.Helper()
	out := os.Getenv("VERIFY_RECORD_OUT")
	if out == "" {
		return
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir out: %v", err)
	}
	data, err := record.MarshalVerify(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(out, name+".json"), data, 0o644); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

func baseSpec(service string, v discovery.VerifySpec) *discovery.BackupSpec {
	if v.Timeout == 0 {
		v.Timeout = time.Minute
	}
	v.Configured = true
	return &discovery.BackupSpec{
		Service:       service,
		Project:       "app",
		ContainerID:   "abc123def456",
		ContainerName: service,
		Image:         "postgres:16",
		Destination:   "b2",
		RepoPath:      "acme-backups/" + service,
		Verify:        v,
	}
}

func baseDeps(eng Engine, rt runtime.Runtime, stateDir string) Deps {
	return Deps{
		Runtime:     rt,
		Engine:      eng,
		Repo:        engine.Repo{URL: "b2:acme-backups"},
		StateDir:    stateDir,
		HostID:      "h_3f9c1a2b7e8d4c5f",
		Version:     "00.01.00b1",
		RuntimeName: "docker",
		Trigger:     "manual",
		NamePrefix:  "ballast-verify-itest",
		Now:         fixedClock(baseTime, 700*time.Millisecond),
	}
}

func mustRun(t *testing.T, spec *discovery.BackupSpec, c runtime.Container, d Deps) *record.Verify {
	t.Helper()
	v, err := Run(context.Background(), spec, c, "latest", d)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return v
}

// --- files mode -----------------------------------------------------------

func stageManifest(t *testing.T, stateDir, service, snapID string, files map[string][]byte) {
	t.Helper()
	var roots []string
	seen := map[string]bool{}
	for abs := range files {
		dir := filepath.Dir(abs)
		if !seen[dir] {
			seen[dir] = true
			roots = append(roots, dir)
		}
	}
	stageManifestRoots(t, stateDir, service, snapID, roots, files)
}

// stageManifestRoots materializes files on disk, builds a manifest over roots,
// and links it to snapID through a run record, the way a backup would.
func stageManifestRoots(t *testing.T, stateDir, service, snapID string, roots []string, files map[string][]byte) {
	t.Helper()
	manLoc := filepath.Join(stateDir, "manifests", service, "run1.json")
	// Materialize the source files so manifest.Build can hash them.
	for abs, content := range files {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h, err := manifest.Build(context.Background(), manifest.Backup{Roots: roots}, manLoc)
	if err != nil {
		t.Fatalf("manifest.Build: %v", err)
	}
	snap := snapID
	run := &record.Run{
		Record:     record.RecordType,
		RunID:      "run1",
		Service:    service,
		SnapshotID: &snap,
		Manifest:   &record.Manifest{Entries: h.Entries, Bytes: h.Bytes, Digest: h.Digest, Location: h.Location},
	}
	if _, err := record.Write(stateDir, run); err != nil {
		t.Fatalf("record.Write: %v", err)
	}
}

func TestFilesModePass(t *testing.T) {
	stateDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "data")
	files := map[string][]byte{
		filepath.Join(src, "a.txt"): []byte("alpha"),
		filepath.Join(src, "b.txt"): []byte("bravo"),
	}
	stageManifest(t, stateDir, "photos", "6ddbafdc", files)

	eng := &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "photos", Time: baseTime.Add(-time.Hour)}},
		files: files,
	}
	rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "photos"}}
	spec := baseSpec("photos", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
	spec.Paths = []string{src}

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
	emit(t, "files-pass", v)

	if v.Result != "pass" {
		t.Fatalf("Result = %q reason=%v", v.Result, deref(v.Reason))
	}
	if v.ManifestCompare == nil || v.ManifestCompare.Missing != 0 || v.ManifestCompare.Mismatched != 0 {
		t.Errorf("manifest_compare = %+v", v.ManifestCompare)
	}
	if v.Assertion != "manifest" || v.ReasonCode != nil {
		t.Errorf("assertion=%q reason_code=%v", v.Assertion, deref(v.ReasonCode))
	}
}

func TestFilesModeManifestMismatch(t *testing.T) {
	stateDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "data")
	files := map[string][]byte{filepath.Join(src, "a.txt"): []byte("alpha")}
	stageManifest(t, stateDir, "photos", "6ddbafdc", files)

	// The engine restores different bytes than the manifest recorded.
	eng := &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "photos", Time: baseTime.Add(-time.Hour)}},
		files: map[string][]byte{filepath.Join(src, "a.txt"): []byte("CORRUPT")},
	}
	rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "photos"}}
	spec := baseSpec("photos", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
	spec.Paths = []string{src}

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
	emit(t, "files-fail", v)

	if v.Result != "fail" || deref(v.ReasonCode) != "manifest_mismatch" {
		t.Fatalf("Result=%q code=%q", v.Result, deref(v.ReasonCode))
	}
}

// filesFixture is a files-mode service with one file, its snapshot and the
// manifest of it.
func filesFixture(t *testing.T, v discovery.VerifySpec) (*discovery.BackupSpec, Deps) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "srv", "a")
	files := map[string][]byte{file: []byte("a")}
	stateDir := t.TempDir()
	stageManifest(t, stateDir, "svc", "6ddbafdc", files)
	v.Mode = discovery.VerifyModeFiles
	spec := baseSpec("svc", v)
	spec.Paths = []string{filepath.Dir(file)}
	eng := &fakeEngine{snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "svc", Time: baseTime.Add(-time.Hour)}}, files: files}
	return spec, baseDeps(eng, &fakeRuntime{}, stateDir)
}

// A manifest without a file in it proves nothing, whatever came back.
func TestFilesModeEmptyManifest(t *testing.T) {
	stateDir := t.TempDir()
	stageManifestRoots(t, stateDir, "svc", "6ddbafdc", []string{t.TempDir()}, nil)
	for name, files := range map[string]map[string][]byte{"nothing restored": nil, "a file restored": {"/srv/a": []byte("a")}} {
		spec := baseSpec("svc", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
		spec.Paths = []string{"/srv"}
		v := mustRun(t, spec, runtime.Container{}, baseDeps(&fakeEngine{
			snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "svc", Time: baseTime}}, files: files}, &fakeRuntime{}, stateDir))
		if v.Result != "inconclusive" || deref(v.ReasonCode) != "other" || !strings.Contains(deref(v.Reason), "has no entry") {
			t.Errorf("%s: result=%s code=%s reason=%q, want inconclusive, other", name, v.Result, deref(v.ReasonCode), deref(v.Reason))
		}
		if v.ManifestCompare == nil || v.ManifestCompare.EntriesExpected != 0 || v.ManifestCompare.Extra != uint64(len(files)) {
			t.Errorf("%s: manifest_compare = %+v, want the empty manifest compared", name, v.ManifestCompare)
		}
	}
}

// A probe on the host that did not get to its end has no verdict, and nothing it
// started goes on. One that ended by itself keeps its verdict.
func TestHostProbeThatIsCutOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		probe   string // $F is a file outside the scratch directory
		cancel  bool
		expect  string
		result  string
		code    string
		exit    int // -1 for none
		stdout  string
		atLeast time.Duration
		atMost  time.Duration
	}{
		{name: "the shell itself", probe: "echo began; exec sleep 30", result: "inconclusive", code: "probe_timeout", exit: -1, stdout: "began\n", atMost: 4 * time.Second},
		{name: "a child in a pipe", probe: "sleep 30 | cat", result: "inconclusive", code: "probe_timeout", exit: -1, atMost: 4 * time.Second},
		{name: "a shell that waits for its child", probe: "(sleep 3; echo late >$F) & wait", result: "inconclusive", code: "probe_timeout", exit: -1, atMost: 4 * time.Second},
		{name: "a child in a group of its own", probe: "setsid sleep 30 | cat", result: "inconclusive", code: "probe_timeout", exit: -1, atMost: 8 * time.Second},
		{name: "cancelled", probe: "exec sleep 30", cancel: true, result: "inconclusive", code: "cancelled", exit: -1, atMost: 4 * time.Second},
		{name: "an exit code of its own", probe: "exit 3", result: "fail", code: "probe_failed", exit: 3, atMost: 4 * time.Second},
		{name: "done, and a process goes on", probe: "(sleep 7; echo late >$F) & echo ALLGOOD", expect: "ALLGOOD",
			result: "pass", stdout: "ALLGOOD\n", atLeast: 5 * time.Second, atMost: 6900 * time.Millisecond},
		{name: "done, a process goes on, and no match", probe: "(sleep 7; echo late >$F) & echo nothing", expect: "ALLGOOD",
			result: "inconclusive", code: "other", stdout: "nothing\n", atLeast: 5 * time.Second, atMost: 6900 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			late := filepath.Join(t.TempDir(), "late")
			timeout := 2 * time.Second
			if tc.atLeast > 0 || tc.cancel {
				timeout = time.Minute
			}
			spec, d := filesFixture(t, discovery.VerifySpec{Probe: "F=" + late + "; " + tc.probe, Expect: tc.expect, Timeout: timeout})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(time.Second, cancel)
			}
			start := time.Now()
			v, err := Run(ctx, spec, runtime.Container{}, "latest", d)
			took := time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
			if v.Result != tc.result || v.ReasonCode == nil != (tc.code == "") || tc.code != "" && *v.ReasonCode != tc.code {
				t.Errorf("result=%s code=%s reason=%q, want %s %s", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.result, tc.code)
			}
			if tc.code == "probe_timeout" && !strings.Contains(deref(v.Reason), "the probe was cut off: the verify ran out of time after ") {
				t.Errorf("reason = %q, want it to say so and to name the limit", deref(v.Reason))
			}
			if took < tc.atLeast || took > tc.atMost {
				t.Errorf("it took %v, want %v to %v", took, tc.atLeast, tc.atMost)
			}
			if o := v.ProbeOutput; o == nil || (o.Exit == nil) != (tc.exit == -1) || o.Exit != nil && *o.Exit != tc.exit || *o.StdoutExcerpt != tc.stdout {
				t.Errorf("probe_output = %+v, want exit %d and stdout %q", o, tc.exit, tc.stdout)
			}
			if !strings.Contains(tc.probe, "$F") {
				return
			}
			time.Sleep(time.Until(start.Add(8 * time.Second)))
			if _, err := os.Stat(late); err == nil {
				t.Error("a process of the probe went on after the verify")
			}
		})
	}
}

// verify.expect is matched against the first MiB of what the probe prints, and
// the record keeps the first 4096 bytes. No match in output that is longer
// proves nothing either way.
func TestProbeOutputLongerThanTheExcerpt(t *testing.T) {
	const x = "head -c %d /dev/zero | tr '\\0' x; "
	for _, tc := range []struct {
		name   string
		probe  string
		expect string
		result string
		code   string
		rows   bool
	}{
		{name: "a match after 5000 bytes", probe: fmt.Sprintf(x, 5000) + "echo ALLGOOD", expect: "ALLGOOD", result: "pass"},
		{name: "a match at the end of the first MiB", probe: fmt.Sprintf(x, 1<<20-2) + "echo OK", expect: "OK", result: "pass"},
		{name: "a match behind it", probe: fmt.Sprintf(x, 2<<20) + "echo ALLGOOD", expect: "ALLGOOD", result: "inconclusive", code: "other"},
		{name: "no match in 2 MiB", probe: fmt.Sprintf(x, 2<<20), expect: "ALLGOOD", result: "inconclusive", code: "other"},
		{name: "the end of the MiB is not the end", probe: fmt.Sprintf(x, 1<<20-2) + "echo OK; echo FAILED", expect: "re:OK$", result: "inconclusive", code: "other"},
		{name: "2 MiB and a bad exit", probe: fmt.Sprintf(x, 2<<20) + "exit 1", expect: "x", result: "fail", code: "probe_failed"},
		{name: "no match in 5000 bytes", probe: fmt.Sprintf(x, 5000), expect: "ALLGOOD", result: "fail", code: "expect_mismatch"},
		{name: "no match in a line", probe: "echo wrong", expect: "ALLGOOD", result: "fail", code: "expect_mismatch"},
		{name: "a count after 5000 spaces", probe: "printf '%5000s' 42", result: "pass", rows: true},
		{name: "a count, and more behind the MiB", probe: "echo 4; " + strings.Replace(fmt.Sprintf(x, 1<<20), " x;", " ' ';", 1) + "echo 2", result: "pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, d := filesFixture(t, discovery.VerifySpec{Probe: tc.probe, Expect: tc.expect})
			v := mustRun(t, spec, runtime.Container{}, d)
			if v.Result != tc.result || tc.code != "" && deref(v.ReasonCode) != tc.code {
				t.Errorf("result=%s code=%s reason=%.300q, want %s %s", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.result, tc.code)
			}
			if n := len(*v.ProbeOutput.StdoutExcerpt); n > 4096 {
				t.Errorf("the excerpt has %d bytes", n)
			}
			if _, ok := v.Checked["rows"]; ok != tc.rows {
				t.Errorf("checked = %v, want rows: %v", v.Checked, tc.rows)
			}
		})
	}

	// The probe of a throwaway container is read the same way.
	rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "app-db"}, execs: streamExecs(strings.Repeat("x", 2<<20), 0)}
	spec := streamSpec("app-db")
	spec.Verify.Expect = "ALLGOOD"
	if v := mustRun(t, spec, rt.container, baseDeps(streamEngine(), rt, t.TempDir())); v.Result != "inconclusive" || deref(v.ReasonCode) != "other" {
		t.Errorf("container: result=%s code=%s, want inconclusive, other", v.Result, deref(v.ReasonCode))
	}
}

// A mount that is a symlink: the verify looks where the snapshot has the data,
// wherever the link leads by now.
func TestPathsAreThoseOfTheSnapshot(t *testing.T) {
	dir := t.TempDir()
	at := func(p string) string { return filepath.Join(dir, p) }
	files := map[string][]byte{at("disk/v1/f"): []byte("one"), at("disk/v2/f"): []byte("two")}
	stageManifestRoots(t, at("unused"), "svc", "none", nil, files)
	if err := os.MkdirAll(at("srv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/mnt/disk/v2", at("srv/cur")); err != nil { // as it is now
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		links    map[string]string // what the manifest says
		manifest bool
		probe    string
		snap     []string // the paths of the snapshot
		files    []string // and its files
		want     string   // what is restored of the include, "" for nothing
		result   string
	}{
		{name: "the link has moved", manifest: true, links: map[string]string{at("srv/cur"): at("disk/v1")},
			snap: []string{at("disk/v1")}, files: []string{at("disk/v1/f")}, want: at("disk/v1/f"), result: "pass"},
		{name: "the link has moved, and its new folder is in the snapshot too", manifest: true, links: map[string]string{at("srv/cur"): at("disk/v1")},
			snap: []string{at("disk/v1"), at("disk/v2")}, files: []string{at("disk/v1/f"), at("disk/v2/f")}, want: at("disk/v1/f"), result: "pass"},
		{name: "the link stands, and there is no manifest", probe: "test -f ." + at("disk/v2/f"),
			snap: []string{at("disk/v2")}, files: []string{at("disk/v2/f")}, want: at("disk/v2/f"), result: "pass"},
		{name: "the link has moved, and there is no manifest", probe: "true",
			snap: []string{at("disk/v1")}, files: []string{at("disk/v1/f")}, result: "inconclusive"},
		// An earlier release saved the link and nothing behind it.
		{name: "the snapshot has the link itself", manifest: true,
			snap: []string{at("srv/cur")}, result: "inconclusive"},
		{name: "the snapshot has a folder that a link has replaced since", manifest: true,
			snap: []string{at("srv/cur")}, files: []string{at("srv/cur/f")}, want: at("srv/cur/f"), result: "pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			eng := &fakeEngine{snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "svc", Time: baseTime, Paths: tc.snap}}, files: map[string][]byte{}}
			var entries []manifest.Entry
			for _, f := range tc.files {
				eng.files[f] = []byte("one")
				entries = append(entries, manifest.Entry{Path: f, Size: 3, SHA256: "sha256:7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed"})
			}
			if tc.manifest {
				stageManifestRoots(t, stateDir, "svc", "6ddbafdc", nil, nil)
				body, err := json.Marshal(manifest.Manifest{Record: manifest.Record, Links: tc.links, Entries: entries})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(stateDir, "manifests", "svc", "run1.json"), body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, include := range []string{"", "/p/f"} {
				spec := baseSpec("svc", discovery.VerifySpec{Mode: discovery.VerifyModeFiles, Include: include, Probe: tc.probe})
				spec.Paths, spec.Sources = []string{at("srv/cur")}, []string{"/srv/cur"}
				if include != "" {
					spec.Verify.IncludeSnapshotPath = at("srv/cur/f")
				}
				d := baseDeps(eng, &fakeRuntime{}, stateDir)
				d.HostRoots = map[string]string{"/srv": at("srv"), "/mnt/disk": at("disk")}
				v := mustRun(t, spec, runtime.Container{}, d)
				if include == "" {
					if !slices.Equal(v.Restored.Items, tc.snap) {
						t.Errorf("restored items %v, want those of the snapshot, %v", v.Restored.Items, tc.snap)
					}
					continue
				}
				if v.Result != tc.result {
					t.Errorf("result=%s code=%s reason=%q, want %s", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.result)
				}
				if got := strings.Join(v.Restored.Items, ","); got != tc.want {
					t.Errorf("restored items %q, want %q", got, tc.want)
				}
			}
		})
	}
}

// --- stream-restore mode --------------------------------------------------

func streamSpec(service string) *discovery.BackupSpec {
	return baseSpec(service, discovery.VerifySpec{
		Mode:       discovery.VerifyModeStreamRestore,
		Image:      "postgres:16",
		DataEngine: "postgres",
		Restore:    "psql --set ON_ERROR_STOP=1 -U app -d app",
		Ready:      "pg_isready -U app",
		Probe:      "psql -tAc 'select count(*) from users'",
		Expect:     "re:^[1-9][0-9]*$",
		Env:        map[string]string{"POSTGRES_PASSWORD": "boot"},
	})
}

func streamEngine() *fakeEngine {
	return &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "app-db", Time: baseTime.Add(-time.Hour)}},
		files: map[string][]byte{"/db.sql": []byte("-- dump\nINSERT ...\n")},
	}
}

func streamExecs(probeOut string, probeExit int) []execResult {
	return []execResult{
		{match: "isready", stdout: "", exit: 0},
		{match: "ON_ERROR_STOP", stdout: "", exit: 0},
		{match: "count(*)", stdout: probeOut, exit: probeExit},
	}
}

func TestStreamRestorePass(t *testing.T) {
	stateDir := t.TempDir()
	rt := &fakeRuntime{
		container: runtime.Container{ID: "abc123def456", Name: "app-db"},
		execs:     streamExecs("417", 0),
	}
	v := mustRun(t, streamSpec("app-db"), rt.container, baseDeps(streamEngine(), rt, stateDir))
	emit(t, "stream-pass", v)

	if v.Result != "pass" {
		t.Fatalf("Result=%q reason=%q", v.Result, deref(v.Reason))
	}
	if v.Assertion != "probe_expect" || v.Checked["rows"] != 417 || v.Checked["files"] != 1 {
		t.Errorf("assertion=%q checked=%v", v.Assertion, v.Checked)
	}
	if !v.Environment.NetworkIsolated || v.Environment.Kind != "throwaway-container" {
		t.Errorf("environment=%+v", v.Environment)
	}
	if !v.ScratchDestroyed {
		t.Errorf("scratch not destroyed: %v", deref(v.ScratchDestroyErr))
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Errorf("leaked throwaway objects: %v", leaks)
	}
}

func TestStreamRestoreExpectMismatch(t *testing.T) {
	stateDir := t.TempDir()
	rt := &fakeRuntime{
		container: runtime.Container{ID: "abc123def456", Name: "app-db"},
		execs:     streamExecs("0", 0),
	}
	v := mustRun(t, streamSpec("app-db"), rt.container, baseDeps(streamEngine(), rt, stateDir))
	emit(t, "stream-fail", v)

	if v.Result != "fail" || deref(v.ReasonCode) != "expect_mismatch" {
		t.Fatalf("Result=%q code=%q", v.Result, deref(v.ReasonCode))
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Errorf("leaked: %v", leaks)
	}
}

func TestStreamRestoreImageUnavailable(t *testing.T) {
	stateDir := t.TempDir()
	rt := &fakeRuntime{
		container: runtime.Container{ID: "abc123def456", Name: "app-db"},
		execs:     streamExecs("417", 0),
		pullErr:   errImagePull{},
	}
	v := mustRun(t, streamSpec("app-db"), rt.container, baseDeps(streamEngine(), rt, stateDir))
	emit(t, "stream-inconclusive", v)

	if v.Result != "inconclusive" || deref(v.ReasonCode) != "image_unavailable" {
		t.Fatalf("Result=%q code=%q", v.Result, deref(v.ReasonCode))
	}
	// Nothing was restored or checked before the pull failed.
	if v.RestoreDurationMs != 0 || len(v.Checked) != 0 {
		t.Errorf("restore_ms=%d checked=%v, want both empty", v.RestoreDurationMs, v.Checked)
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Errorf("leaked: %v", leaks)
	}
}

// A command in the throwaway container that never ends is given up on when the
// verify's time runs out or it is cancelled. The record says which, in words and
// without what the command wrote to its stderr, and everything the verify created
// is torn down.
func TestStreamRestoreHungCommand(t *testing.T) {
	const row = "ERROR: near jane@example.invalid"
	for name, tc := range map[string]struct {
		hang   string
		stderr string
		cancel bool
		code   string
		reason string
	}{
		"probe":                     {"count(*)", "", false, "probe_timeout", "the probe was cut off: the verify ran out of time after 1s"},
		"import":                    {"ON_ERROR_STOP", "", false, "restore_timeout", "the import of the dump into the throwaway container was cut off: the verify ran out of time after 1s"},
		"ready":                     {"isready", "", false, "other", "the wait for the throwaway container to be ready was cut off: the verify ran out of time after 1s"},
		"probe, cancelled":          {"count(*)", "", true, "cancelled", "the probe was cut off: the verify was cancelled"},
		"probe with a stderr":       {"count(*)", row, false, "probe_timeout", "the probe was cut off: the verify ran out of time after 1s"},
		"import with a stderr":      {"ON_ERROR_STOP", row, false, "restore_timeout", "the import of the dump into the throwaway container was cut off: the verify ran out of time after 1s"},
		"import, cancelled, stderr": {"ON_ERROR_STOP", row, true, "cancelled", "the import of the dump into the throwaway container was cut off: the verify was cancelled"},
		"ready with a stderr":       {"isready", row, false, "other", "the wait for the throwaway container to be ready was cut off: the verify ran out of time after 1s"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := &fakeRuntime{
				container: runtime.Container{ID: "abc123def456", Name: "app-db"},
				execs:     streamExecs("417", 0),
			}
			for i := range rt.execs {
				if rt.execs[i].match == tc.hang {
					rt.execs[i].hangs, rt.execs[i].stderr = true, tc.stderr
				}
			}
			spec := streamSpec("app-db")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(time.Second, cancel)
			} else {
				spec.Verify.Timeout = time.Second
			}

			done := make(chan *record.Verify, 1)
			d := baseDeps(streamEngine(), rt, t.TempDir())
			go func() {
				v, err := Run(ctx, spec, rt.container, "latest", d)
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				done <- v
			}()
			select {
			case v := <-done:
				if v.Result != "inconclusive" || deref(v.ReasonCode) != tc.code {
					t.Errorf("Result=%q code=%q, want inconclusive %q", v.Result, deref(v.ReasonCode), tc.code)
				}
				if deref(v.Reason) != tc.reason {
					t.Errorf("reason = %q, want %q", deref(v.Reason), tc.reason)
				}
				if v.ProbeOutput != nil {
					t.Errorf("probe_output = %+v, want none for a probe that was cut off", v.ProbeOutput)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the verify had not returned 10s after its time ran out")
			}
			if leaks := rt.leaked(); len(leaks) != 0 {
				t.Errorf("leaked: %v", leaks)
			}
		})
	}
}

// Every step that can end a verify without a verdict says what it did and why it
// could not, in plain words, before the message of the engine or the runtime.
func TestInconclusiveNamesTheCause(t *testing.T) {
	const (
		late   = "the verify ran out of time after 1h0m0s: "
		locked = "the repository is locked by another process, and stayed locked for 2m: "
	)
	timedOut := fmt.Errorf("the message: %w", context.DeadlineExceeded)
	isLocked := fmt.Errorf("the message: %w", engine.ErrLocked)
	type fakes struct {
		eng *fakeEngine
		rt  *fakeRuntime
	}
	for _, tc := range []struct {
		name   string
		mode   discovery.VerifyMode
		fault  func(fakes)
		code   string
		reason string
	}{
		{"the list, locked", discovery.VerifyModeContainer, func(f fakes) { f.eng.snapsErr = isLocked }, "other", "list snapshots: " + locked},
		{"the list, no repository", discovery.VerifyModeStreamRestore, func(f fakes) { f.eng.snapsErr = fmt.Errorf("the message: %w", engine.ErrNoRepository) },
			"other", "list snapshots: there is no repository at this location: "},
		{"the list, password", discovery.VerifyModeContainer, func(f fakes) { f.eng.snapsErr = fmt.Errorf("the message: %w", engine.ErrWrongPassword) },
			"other", "list snapshots: the repository refused the password: "},
		{"the list, late", discovery.VerifyModeContainer, func(f fakes) { f.eng.snapsErr = timedOut }, "other", "list snapshots: " + late},
		{"the restore, locked", discovery.VerifyModeContainer, func(f fakes) { f.eng.restoreErr = isLocked }, "restore_failed", "restore snapshot %s: " + locked},
		{"the restore, late", discovery.VerifyModeContainer, func(f fakes) { f.eng.restoreErr = timedOut }, "restore_timeout", "restore snapshot %s: " + late},
		{"the restore of a dump, late", discovery.VerifyModeStreamRestore, func(f fakes) { f.eng.restoreErr = timedOut }, "restore_timeout", "restore snapshot %s: " + late},
		{"the image, late", discovery.VerifyModeContainer, func(f fakes) { f.rt.pullErr = timedOut }, "other", "pull postgres:16: " + late},
		{"the image for a dump, late", discovery.VerifyModeStreamRestore, func(f fakes) { f.rt.pullErr = timedOut }, "other", "pull postgres:16: " + late},
		{"the network, late", discovery.VerifyModeContainer, func(f fakes) { f.rt.createNetErr = timedOut }, "other", "create isolated network: " + late},
		{"the network for a dump, late", discovery.VerifyModeStreamRestore, func(f fakes) { f.rt.createNetErr = timedOut }, "other", "create isolated network: " + late},
		{"the volume, late", discovery.VerifyModeContainer, func(f fakes) { f.rt.createVolErr = timedOut }, "other",
			"create scratch volume for /var/lib/postgresql/data: " + late},
		{"the volume, for another reason", discovery.VerifyModeContainer, func(f fakes) { f.rt.createVolErr = errors.New("the message") }, "scratch_unavailable",
			"create scratch volume for /var/lib/postgresql/data: "},
		{"the container, late", discovery.VerifyModeContainer, func(f fakes) { f.rt.createContErr = timedOut }, "other", "create/start populator container: " + late},
		{"the container for a dump, late", discovery.VerifyModeStreamRestore, func(f fakes) { f.rt.createContErr = timedOut }, "other", "create/start throwaway container: " + late},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, rt, eng, stateDir := containerModeFixture(t)
			if tc.mode == discovery.VerifyModeStreamRestore {
				spec, eng = streamSpec("app-db"), streamEngine()
			}
			spec.Verify.Timeout = time.Hour
			tc.fault(fakes{eng, rt})
			v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
			want := strings.ReplaceAll(tc.reason, "%s", deref(v.SnapshotID)) + "the message"
			if v.Result != "inconclusive" || deref(v.ReasonCode) != tc.code || !strings.HasPrefix(deref(v.Reason), want) {
				t.Errorf("%s %s with the reason %q, want inconclusive %s with %q", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.code, want)
			}
		})
	}

	t.Run("the restore in files mode, late", func(t *testing.T) {
		f := newPSC(t, true)
		f.eng.restoreErr = timedOut
		v := f.run(t)
		if want := "restore snapshot " + deref(v.SnapshotID) + ": the verify ran out of time after "; deref(v.ReasonCode) != "restore_timeout" || !strings.HasPrefix(deref(v.Reason), want) {
			t.Errorf("%s with the reason %q, want restore_timeout with %q", deref(v.ReasonCode), deref(v.Reason), want)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		spec, rt, eng, stateDir := containerModeFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		eng.snapsErr = fmt.Errorf("the message: %w", context.Canceled)
		v, err := Run(ctx, spec, rt.container, "latest", baseDeps(eng, rt, stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if want := "list snapshots: the verify was cancelled: the message"; deref(v.ReasonCode) != "cancelled" || !strings.HasPrefix(deref(v.Reason), want) {
			t.Errorf("%s with the reason %q, want cancelled with %q", deref(v.ReasonCode), deref(v.Reason), want)
		}
	})
}

type errImagePull struct{}

func (errImagePull) Error() string { return "registry mirror unreachable" }

// --- container mode -------------------------------------------------------

func TestContainerModePass(t *testing.T) {
	stateDir := t.TempDir()
	const dataDir = "/var/lib/docker/volumes/appdata/_data"
	eng := &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "app-db", Time: baseTime.Add(-time.Hour)}},
		files: map[string][]byte{dataDir + "/PG_VERSION": []byte("16\n")},
	}
	c := runtime.Container{
		ID:   "abc123def456",
		Name: "app-db",
		Mounts: []runtime.Mount{
			{Type: runtime.MountVolume, Name: "appdata", Source: dataDir, Destination: "/var/lib/postgresql/data"},
		},
	}
	rt := &fakeRuntime{
		container: c,
		execs: []execResult{
			{match: "tar -x", stdout: "", exit: 0},
			{match: "isready", stdout: "", exit: 0},
			{match: "count(*)", stdout: "5", exit: 0},
		},
	}
	spec := baseSpec("app-db", discovery.VerifySpec{
		Mode:       discovery.VerifyModeContainer,
		Image:      "postgres:16",
		DataEngine: "postgres",
		Ready:      "pg_isready -U app",
		Probe:      "psql -tAc 'select count(*) from users'",
		Expect:     "re:^[1-9][0-9]*$",
		Env:        map[string]string{"POSTGRES_PASSWORD": "boot"},
	})
	spec.Paths, spec.Sources = []string{dataDir}, []string{dataDir}

	v := mustRun(t, spec, c, baseDeps(eng, rt, stateDir))
	emit(t, "container-pass", v)

	if v.Result != "pass" {
		t.Fatalf("Result=%q reason=%q", v.Result, deref(v.Reason))
	}
	if v.Restored.Kind != "volumes" || len(v.Restored.Items) != 1 {
		t.Errorf("restored=%+v", v.Restored)
	}
	if v.Checked["rows"] != 5 {
		t.Errorf("checked=%v", v.Checked)
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Errorf("leaked throwaway objects: %v", leaks)
	}
}

// tarFiles reads what a volume was filled with: each file's content by its name,
// and a folder's by its name with a slash. A cut archive is an error.
func tarFiles(t *testing.T, archive string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for tr := tar.NewReader(strings.NewReader(archive)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = string(body)
	}
}

// A container-mode verify passes only on the volumes of the service, as the
// snapshot has them. The probe here never looks at the data, like pg_isready, so
// nothing but the verify itself can notice that a volume booted empty.
func TestContainerModeVolumes(t *testing.T) {
	const data, media = "/var/lib/docker/volumes/data/_data", "/var/lib/docker/volumes/media/_data"
	const seenData, seenMedia = "/host/volumes/data/_data", "/host/volumes/media/_data"
	live := t.TempDir() // the service's own data, which no verify may take for restored
	if err := errors.Join(os.Mkdir(filepath.Join(live, "in"), 0o755), os.WriteFile(filepath.Join(live, "in", "f"), []byte("live"), 0o644)); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{seenData + "/a": []byte("a"), seenData + "/sub/b": []byte("b"), seenMedia + "/c": []byte("c")}
	dump := map[string][]byte{"/db.sql": []byte("dump")}
	snap := func(id string, hour int, tags ...string) engine.Snapshot {
		return engine.Snapshot{ID: id, Host: "app-db", Time: baseTime.Add(time.Duration(hour) * time.Hour), Tags: tags}
	}
	fs, stream := snap("f5f5f5f5", 1, "ballast", "service=db", "fs"), snap("d0d0d0d0", 2, "ballast", "service=db", "stream=db")

	for _, tc := range []struct {
		name    string
		snaps   []engine.Snapshot
		ask     string            // "latest" when empty
		seen    map[string]string // the path the backup saw each volume under, both when nil
		links   map[string]string // what the manifest says of them
		snapped map[string][]byte // the files of the snapshot, when they are not the usual ones
		linked  map[string]string // symlinks in the snapshot
		dirs    []string
		tags    []string // the labels' own
		id      string
		result  string
		code    string
		reason  string
		files   uint64
		volumes []map[string]string
		pulled  bool // for one that is not a pass: whether anything was restored
	}{
		{name: "a dump came after the files", snaps: []engine.Snapshot{fs, stream}, id: "f5f5f5f5", result: "pass", files: 3,
			volumes: []map[string]string{{"a": "a", "sub/": "", "sub/b": "b"}, {"c": "c"}}},
		{name: "the user has a tag that reads like a kind", snaps: []engine.Snapshot{fs, snap("d0d0d0d0", 2, "fs", "ballast", "stream=db")}, id: "f5f5f5f5", result: "pass", files: 3},
		{name: "only dumps", snaps: []engine.Snapshot{stream}, result: "inconclusive", code: "snapshot_missing",
			reason: "no snapshot of the service in the repository holds its files, which mode container restores"},
		{name: "no snapshot says its kind", snaps: []engine.Snapshot{snap("01d01d01", 1), snap("f5f5f5f5", 2)}, id: "f5f5f5f5", result: "pass", files: 3},
		{name: "a dump asked for by its id", snaps: []engine.Snapshot{fs, stream}, ask: "d0d0", id: "d0d0d0d0", result: "inconclusive", code: "other",
			reason: "volume data for /data is not in snapshot d0d0d0d0: it has nothing at " + seenData, pulled: true},
		{name: "a volume without files", snaps: []engine.Snapshot{fs}, snapped: map[string][]byte{seenData + "/a": []byte("a")}, dirs: []string{seenMedia}, id: "f5f5f5f5",
			result: "pass", files: 1, volumes: []map[string]string{{"a": "a"}, {}}},
		{name: "a volume that is not in the snapshot", snaps: []engine.Snapshot{fs}, snapped: map[string][]byte{seenData + "/a": []byte("a")}, id: "f5f5f5f5",
			result: "inconclusive", code: "other", reason: "volume media for /media is not in snapshot f5f5f5f5: it has nothing at " + seenMedia, pulled: true},
		{name: "a volume that nobody knows why it is not backed up", snaps: []engine.Snapshot{fs}, seen: map[string]string{data: seenData}, id: "f5f5f5f5",
			result: "inconclusive", code: "other", reason: "volume media for /media is not backed up: ballast did not see it when it read the labels"},
		{name: "a volume behind a symlink", snaps: []engine.Snapshot{fs}, seen: map[string]string{data: seenData, media: "/host/volumes/link"},
			links: map[string]string{"/host/volumes/link": seenMedia}, id: "f5f5f5f5", result: "pass", files: 3, volumes: []map[string]string{{"a": "a", "sub/": "", "sub/b": "b"}, {"c": "c"}}},
		{name: "the snapshot of an earlier release has the symlink", snaps: []engine.Snapshot{fs}, snapped: map[string][]byte{seenData + "/a": []byte("a")},
			linked: map[string]string{seenMedia: live}, id: "f5f5f5f5",
			result: "inconclusive", code: "other", reason: "volume media for /media is not in snapshot f5f5f5f5: it has a symlink at " + seenMedia + " and not the data behind it", pulled: true},
		{name: "a symlink above the volume leads out of the restore", snaps: []engine.Snapshot{fs}, snapped: map[string][]byte{seenData + "/a": []byte("a")},
			seen: map[string]string{data: seenData, media: "/host/volumes/out/in"}, linked: map[string]string{"/host/volumes/out": live}, id: "f5f5f5f5",
			result: "inconclusive", code: "other", reason: "volume media for /media is not in snapshot f5f5f5f5: /host/volumes/out/in cannot be followed inside the restored files: ", pulled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, rt, eng, stateDir := containerModeFixture(t)
			rt.container.Mounts = []runtime.Mount{
				{Type: runtime.MountVolume, Name: "media", Source: media, Destination: "/media"},
				{Type: runtime.MountVolume, Name: "data", Source: data, Destination: "/data"},
			}
			if tc.seen == nil {
				tc.seen = map[string]string{data: seenData, media: seenMedia}
			}
			spec.Paths, spec.Sources = nil, nil
			for source, seen := range tc.seen {
				spec.Paths, spec.Sources = append(spec.Paths, seen), append(spec.Sources, source)
			}
			eng.snaps, eng.links, eng.dirs = tc.snaps, tc.linked, tc.dirs
			eng.snapFiles = map[string]map[string][]byte{"f5f5f5f5": files, "d0d0d0d0": dump}
			if tc.snapped != nil {
				eng.snapFiles["f5f5f5f5"] = tc.snapped
			}
			if tc.links != nil {
				stageManifestRoots(t, stateDir, spec.Service, tc.id, nil, nil)
				body, err := json.Marshal(manifest.Manifest{Record: manifest.Record, Links: tc.links})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(stateDir, "manifests", spec.Service, "run1.json"), body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			v, err := Run(context.Background(), spec, rt.container, tc.ask, baseDeps(eng, rt, stateDir))
			if err != nil {
				t.Fatal(err)
			}
			if v.Result != tc.result || tc.code != "" && deref(v.ReasonCode) != tc.code || !strings.HasPrefix(deref(v.Reason), tc.reason) {
				t.Errorf("result=%s code=%s reason=%q, want %s %s %q", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.result, tc.code, tc.reason)
			}
			if got := deref(v.SnapshotID); got != tc.id && !(tc.id == "" && v.SnapshotID == nil) {
				t.Errorf("snapshot %s, want %s", got, tc.id)
			}
			if v.Checked["files"] != tc.files {
				t.Errorf("checked = %v, want %d files", v.Checked, tc.files)
			}
			for i, want := range tc.volumes {
				if i >= len(rt.stdins) {
					t.Fatalf("%d volumes were filled, want %d", len(rt.stdins), len(tc.volumes))
				}
				if got := tarFiles(t, rt.stdins[i]); !maps.Equal(got, want) {
					t.Errorf("volume %d was filled with %v, want %v", i, got, want)
				}
			}
			if v.Result != "pass" {
				if made := len(rt.createdNets) + len(rt.createdConts) + len(rt.createdVols); made != 0 {
					t.Errorf("%d objects were made before it was seen that a volume is missing", made)
				}
				if pulled := len(eng.restores) != 0; pulled != tc.pulled {
					t.Errorf("a restore ran: %v, want %v", pulled, tc.pulled)
				}
			}
			if leaks := rt.leaked(); len(leaks) != 0 {
				t.Errorf("leaked: %v", leaks)
			}
		})
	}
}

// A volume that the operator left out of the backup by name is empty in the test,
// and the record says so. Any other gap is inconclusive, and so is a service of
// which nothing is left. What is what comes from the labels and the config, as
// discovery reads them. The probe never looks at the data.
func TestContainerModeVolumeLeftOut(t *testing.T) {
	const root, data, cache = "/var/lib/docker/volumes", "/var/lib/docker/volumes/appdata/_data", "/var/lib/docker/volumes/cache/_data"
	const elsewhere = "/mnt/elsewhere/cache"
	exclude := func(tokens string) map[string]string { return map[string]string{"ballast.volumes.exclude": tokens} }
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		exclude []string        // discover_exclude
		source  string          // of the second volume, the usual one when empty, "-" for none
		saved   bool            // the snapshot has the second volume
		late    []runtime.Mount // since discovery
		reason  string          // of an inconclusive, empty for a pass
	}{
		{name: "by its name", labels: exclude("cache")},
		{name: "by its path", labels: exclude("/cache")},
		{name: "by its name, and ballast cannot see it", labels: exclude("cache"), source: elsewhere},
		{name: "by its name, beside a list of the others", labels: map[string]string{"ballast.volumes": "appdata", "ballast.volumes.exclude": "cache"}},
		{name: "by its name, though the list has it", labels: map[string]string{"ballast.volumes": "appdata,cache", "ballast.volumes.exclude": "cache"}},
		{name: "by discover_exclude", exclude: []string{"*cache*"}},
		{name: "by its name, since the snapshot was taken", labels: exclude("cache"), saved: true},

		{name: "no host_roots entry", source: elsewhere, reason: `volume cache for /cache is not backed up: no host_roots entry covers its folder on the host, "/mnt/elsewhere/cache"`},
		{name: "no host_roots entry, and another one is left out", labels: exclude("other"), source: elsewhere, reason: "volume cache for /cache is not backed up: no host_roots entry"},
		{name: "the engine does not say where it is", source: "-", reason: "volume cache for /cache is not backed up: no host_roots entry"},
		{name: "not in the snapshot", reason: "volume cache for /cache is not in snapshot 6ddbafdc: it has nothing at " + cache},
		{name: "a list does not name it", labels: map[string]string{"ballast.volumes": "appdata"},
			reason: "volume cache for /cache is not backed up: ballast.volumes does not name it. If that is on purpose, name it in ballast.volumes.exclude"},
		{name: "a list has it misspelled", labels: map[string]string{"ballast.volumes": "appdata,cahce"}, reason: "volume cache for /cache is not backed up: ballast.volumes does not name it"},
		{name: "a list has it, and discover_exclude too", labels: map[string]string{"ballast.volumes": "appdata,cache"}, exclude: []string{"*cache*"},
			reason: "volume cache for /cache is not backed up: ballast.volumes names it, but discover_exclude leaves it out"},
		{name: "a volume there since the labels were read", labels: exclude("cache"), late: []runtime.Mount{{Type: runtime.MountVolume, Name: "new", Source: root + "/new/_data", Destination: "/new"}},
			reason: "volume new for /new is not backed up: ballast did not see it"},
		{name: "every volume, by name", labels: exclude("appdata,cache"), reason: "ballast.volumes.exclude and discover_exclude leave every volume of the container out"},
		{name: "every volume, both ways", labels: exclude("appdata"), exclude: []string{"/cache"}, reason: "ballast.volumes.exclude and discover_exclude leave every volume of the container out"},
		{name: "every volume, by none", labels: map[string]string{"ballast.volumes": "none", "ballast.stream.db.command": "dump"}, reason: "volume cache for /cache is not backed up: ballast.volumes does not name it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, rt, eng, stateDir := containerModeFixture(t)
			if tc.saved {
				eng.files[cache+"/f"] = []byte("x")
			}
			source := strings.TrimPrefix(cmp.Or(tc.source, cache), "-")
			c := rt.container
			c.Image, c.State = "postgres:16", "running"
			c.Mounts = append(c.Mounts, runtime.Mount{Type: runtime.MountVolume, Name: "cache", Source: source, Destination: "/cache"})
			c.Labels = map[string]string{"ballast.enable": "true", "ballast.verify.mode": "container", "ballast.verify.probe": "true", "ballast.verify.ready": "pg_isready"}
			maps.Copy(c.Labels, tc.labels)
			spec, _, err := discovery.Discover(c, &config.Config{HostRoots: map[string]string{root: root}, DiscoverExclude: tc.exclude, EnableExec: true,
				Destinations: map[string]config.Destination{"local": {URL: "/repos"}}, DefaultDestination: "local"})
			if err != nil {
				t.Fatal(err)
			}
			c.Mounts = append(c.Mounts, tc.late...)

			v := mustRun(t, spec, c, baseDeps(eng, rt, stateDir))
			emit(t, "container-left-out-"+strings.ReplaceAll(tc.name, " ", "-"), v)
			if deref(v.SnapshotID) != "6ddbafdc" {
				t.Errorf("snapshot %s, want 6ddbafdc", deref(v.SnapshotID))
			}
			if tc.reason != "" {
				if v.Result != "inconclusive" || deref(v.ReasonCode) != "other" || !strings.HasPrefix(deref(v.Reason), tc.reason) {
					t.Errorf("result=%s code=%s reason=%q, want inconclusive other %q", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.reason)
				}
				if made := len(rt.createdNets) + len(rt.createdConts) + len(rt.createdVols); made != 0 {
					t.Errorf("%d objects were made before it was seen that a volume is missing", made)
				}
				return
			}
			const dest = "/var/lib/postgresql/data"
			if v.Result != "pass" || !slices.Equal(v.Restored.Items, []string{dest}) || v.Dataset != fixture.Service+" (volumes: "+dest+"; left out of the backup on purpose, empty in this test: /cache)" {
				t.Errorf("result=%s %s, items=%v, dataset=%q, want a pass on %s with /cache named as empty", v.Result, deref(v.Reason), v.Restored.Items, v.Dataset, dest)
			}
			if !slices.Equal(rt.mounted, []string{"/cache", dest}) {
				t.Errorf("the throwaway has volumes at %v, want both", rt.mounted)
			}
			filled := 0
			for _, archive := range rt.stdins {
				if archive != "" {
					filled++
				}
			}
			if filled != 1 || v.Checked["files"] != 1 {
				t.Errorf("%d volumes were filled, with %v, want one with one file", filled, v.Checked)
			}
			if leaks := rt.leaked(); len(leaks) != 0 {
				t.Errorf("leaked: %v", leaks)
			}
		})
	}
}

// The newest snapshot is the newest of the kind the mode restores, whichever was
// saved last, and one of the other kind never stands in for it.
func TestLatestIsOfTheKindTheModeRestores(t *testing.T) {
	stream := func(t *testing.T) (*discovery.BackupSpec, Deps) {
		rt := &fakeRuntime{execs: streamExecs("417", 0)}
		return streamSpec("svc"), baseDeps(streamEngine(), rt, t.TempDir())
	}
	files := func(t *testing.T) (*discovery.BackupSpec, Deps) {
		return filesFixture(t, discovery.VerifySpec{Probe: "true"})
	}
	for name, tc := range map[string]struct {
		mode    func(*testing.T) (*discovery.BackupSpec, Deps)
		kinds   string // of the snapshots, oldest first, behind a tag of the user's own and a plus, before an at sign and another service
		want    string // the id of the one it takes, which is its place
		missing string
	}{
		"files, then a dump":                  {files, "fs stream=db", "0", ""},
		"files, a dump, files":                {files, "fs stream=db fs", "2", ""},
		"dumps alone, for files":              {files, "stream=db stream=x", "", "no snapshot of the service in the repository holds its files, which mode files restores"},
		"a dump, then files, for a stream":    {stream, "stream=db fs", "0", ""},
		"two dumps, for a stream":             {stream, "stream=db stream=x", "1", ""},
		"files alone, for a stream":           {stream, "fs", "", "no snapshot of the service in the repository holds a stream, which mode stream-restore restores"},
		"no kind at all, for a stream":        {stream, "other other", "1", ""},
		"one with a kind and a newer without": {files, "fs other", "0", ""},

		"another service is newer":                     {files, "fs fs@web", "0", ""},
		"another service is newer, for a stream":       {stream, "stream=db stream=db@web", "0", ""},
		"another service has a kind, this one has not": {files, "other fs@web", "0", ""},
		"another service has the kind":                 {files, "stream=db fs@web", "", "no snapshot of the service in the repository holds its files, which mode files restores"},
		"only other services":                          {files, "fs@web fs@db fs@web", "", `no snapshot in the repository was saved for service "svc", only for "db", "web"`},
		"only another service, for a stream":           {stream, "stream=db@web", "", `no snapshot in the repository was saved for service "svc", only for "web"`},

		"files with the user's tag of a dump":               {files, "stream=live+fs", "0", ""},
		"files with the user's tag of a dump, for a stream": {stream, "stream=db stream=live+fs", "0", ""},
		"a dump with the user's tag of files, for files":    {files, "fs fs+stream=db", "0", ""},
	} {
		t.Run(name, func(t *testing.T) {
			spec, d := tc.mode(t)
			eng := d.Engine.(*fakeEngine)
			eng.snaps = nil
			for i, tag := range strings.Fields(tc.kinds) {
				tag, host, _ := strings.Cut(tag, "@")
				tags := []string{"ballast", tag}
				if own, kind, ok := strings.Cut(tag, "+"); ok {
					tags = []string{own, "ballast", kind}
				}
				eng.snaps = append(eng.snaps, engine.Snapshot{ID: fmt.Sprint(i), Host: cmp.Or(host, spec.Service), Time: baseTime.Add(time.Duration(i) * time.Hour), Tags: tags})
			}
			slices.Reverse(eng.snaps)
			v := mustRun(t, spec, runtime.Container{}, d)
			if tc.missing != "" {
				if v.Result != "inconclusive" || deref(v.ReasonCode) != "snapshot_missing" || deref(v.Reason) != tc.missing || v.SnapshotID != nil {
					t.Errorf("result=%s code=%s reason=%q snapshot=%s, want snapshot_missing %q", v.Result, deref(v.ReasonCode), deref(v.Reason), deref(v.SnapshotID), tc.missing)
				}
				return
			}
			if v.Result != "pass" || deref(v.SnapshotID) != tc.want {
				t.Errorf("result=%s %s of snapshot %s, want a pass of %s", v.Result, deref(v.Reason), deref(v.SnapshotID), tc.want)
			}
		})
	}
}

// A service that backs up no files, only a dump, has the dump tested by the probe
// of files mode. Which dump that is never depends on when one ended.
func TestFilesModeTestsADump(t *testing.T) {
	const good, bad = "CREATE TABLE users;", "pg_dump: error"
	one := map[string]string{"ballast.stream.db.command": "dump", "ballast.stream.db.filename": "app.sql"}
	two := map[string]string{"ballast.stream.db.command": "dump", "ballast.stream.db.filename": "app.sql",
		"ballast.stream.wiki.command": "dump", "ballast.stream.wiki.filename": "wiki.sql"}
	const probe = "grep -q 'CREATE TABLE' app.sql"
	for name, tc := range map[string]struct {
		labels   map[string]string
		volumes  string
		mount    string // on the host, /srv/data if empty, "none" for none
		probe    string
		snaps    string // stream=file=content, oldest first, split at a comma
		request  string
		result   string
		code     string
		reason   []string
		snapshot string
	}{
		"a good dump": {labels: one, volumes: "none", probe: probe, snaps: "db=app.sql=" + good, result: "pass", snapshot: "a0"},
		"a bad dump":  {labels: one, volumes: "none", probe: probe, snaps: "db=app.sql=" + good + ",db=app.sql=" + bad, result: "fail", code: "probe_failed", snapshot: "a1"},
		"a newer dump of a stream that is gone": {labels: one, volumes: "none", probe: probe,
			snaps: "db=app.sql=" + good + ",db2=app.sql=" + bad, result: "pass", snapshot: "a0"},
		"only a dump of a stream that is gone": {labels: one, volumes: "none", probe: probe,
			snaps: "db2=app.sql=" + good, result: "inconclusive", code: "snapshot_missing", reason: []string{`holds a dump of its stream "db"`}},
		"no probe": {labels: one, volumes: "none", snaps: "db=app.sql=" + good,
			result: "inconclusive", code: "snapshot_missing", reason: []string{"Set ballast.verify.probe"}},
		"no probe, and a snapshot that is named": {labels: one, volumes: "none", snaps: "db=app.sql=" + good, request: "a0",
			result: "inconclusive", code: "other", reason: []string{"no backup-time manifest", "ballast.verify.probe"}, snapshot: "a0"},
		"two streams": {labels: two, volumes: "none", probe: probe, snaps: "wiki=wiki.sql=" + good + ",db=app.sql=" + good,
			result: "inconclusive", code: "snapshot_missing", reason: []string{"2 streams", "ballast.verify.mode=stream-restore", "--snapshot"}},
		"two streams, and a snapshot that is named": {labels: two, volumes: "none", probe: probe,
			snaps: "db=app.sql=" + good + ",wiki=wiki.sql=" + good, request: "a0", result: "pass", snapshot: "a0"},
		"a mistyped volume": {labels: one, volumes: "/dta", probe: probe, snaps: "db=app.sql=" + good, result: "inconclusive", code: "snapshot_missing",
			reason: []string{`should back up files and backs up none: ballast.volumes token "/dta" on container "app" matches no eligible mount. Fix that, or set ballast.volumes=none`}},
		"a mount that no host_roots entry covers": {labels: one, mount: "/opt/data", probe: probe, snaps: "db=app.sql=" + good, result: "inconclusive", code: "snapshot_missing",
			reason: []string{`should back up files and backs up none: no host_roots entry covers mount /data (host source "/opt/data"), so it is skipped. Fix that, or set ballast.volumes=none`}},
		"both mistakes": {labels: one, volumes: "/data,/dta", mount: "/opt/data", probe: probe, snaps: "db=app.sql=" + good,
			result: "inconclusive", code: "snapshot_missing", reason: []string{`"/dta"`, ", and no host_roots entry"}},
		"a mount that is left out by name": {labels: map[string]string{"ballast.stream.db.command": "dump", "ballast.stream.db.filename": "app.sql", "ballast.volumes.exclude": "/data"},
			probe: probe, snaps: "db=app.sql=" + good, result: "pass", snapshot: "a0"},
		"no mounts": {labels: one, mount: "none", probe: probe, snaps: "db=app.sql=" + good, result: "pass", snapshot: "a0"},
		"a service that backs up files too": {labels: one, volumes: "/data", probe: probe, snaps: "db=app.sql=" + good,
			result: "inconclusive", code: "snapshot_missing", reason: []string{"holds its files"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			cfg.EnableExec = true
			cfg.HostRoots = map[string]string{"/srv": "/host/srv"}
			c := runtime.Container{
				ID: "abc123def456", Name: "app", Image: "postgres:16",
				Labels: map[string]string{"ballast.enable": "true", "ballast.volumes": tc.volumes, "ballast.verify.mode": "files"},
				Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: cmp.Or(tc.mount, "/srv/data"), Destination: "/data"}},
			}
			if tc.mount == "none" {
				c.Mounts = nil
			}
			maps.Copy(c.Labels, tc.labels)
			if tc.probe != "" {
				c.Labels["ballast.verify.probe"] = tc.probe
			}
			spec, _, err := discovery.Discover(c, cfg)
			if err != nil {
				t.Fatalf("Discover: %v", err)
			}
			eng := &fakeEngine{snapFiles: map[string]map[string][]byte{}}
			file := map[string]string{}
			for i, snap := range strings.Split(tc.snaps, ",") {
				part := strings.SplitN(snap, "=", 3)
				id, at := fmt.Sprintf("a%d", i), "/"+part[1]
				eng.snaps = append(eng.snaps, engine.Snapshot{ID: id, Host: "app", Time: baseTime.Add(time.Duration(i) * time.Hour),
					Tags: []string{"ballast", "stream=" + part[0]}, Paths: []string{at}})
				eng.snapFiles[id] = map[string][]byte{at: []byte(part[2])}
				file[id] = part[1]
			}
			v, err := Run(context.Background(), spec, c, cmp.Or(tc.request, "latest"), baseDeps(eng, &fakeRuntime{container: c}, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			if v.Result != tc.result || deref(v.ReasonCode) != cmp.Or(tc.code, "<nil>") || deref(v.SnapshotID) != cmp.Or(tc.snapshot, "<nil>") {
				t.Errorf("result=%s code=%s snapshot=%s reason=%q, want %s %s of %s", v.Result, deref(v.ReasonCode), deref(v.SnapshotID), deref(v.Reason), tc.result, tc.code, tc.snapshot)
			}
			for _, part := range tc.reason {
				if !strings.Contains(deref(v.Reason), part) {
					t.Errorf("reason %q does not say %q", deref(v.Reason), part)
				}
			}
			if tc.snapshot == "" {
				if len(eng.restores) != 0 {
					t.Errorf("restored %d snapshots without one to test", len(eng.restores))
				}
			} else if want := "app (stream: " + file[tc.snapshot] + ")"; v.Dataset != want {
				t.Errorf("dataset=%q, want %q", v.Dataset, want)
			}
		})
	}
}

// A volume that was filled in part is no volume, whatever tar's exit says, and
// nothing that filled it goes on.
func TestContainerModeVolumeNotFilled(t *testing.T) {
	for name, tc := range map[string]struct {
		fault   func(*fakeRuntime, *fakeEngine, *discovery.BackupSpec)
		code    string
		reason  string
		archive bool // whether tar had something to read
	}{
		"the restored files cannot all be read": {func(_ *fakeRuntime, eng *fakeEngine, _ *discovery.BackupSpec) {
			// Deeper than a path can be long, so that root cannot read it either.
			eng.onRestore = func(req engine.RestoreRequest) {
				in, err := os.OpenRoot(filepath.Join(req.Target, "/var/lib/docker/volumes/appdata/_data"))
				if err == nil {
					err = in.MkdirAll(strings.Repeat(strings.Repeat("d", 200)+"/", 25)+"end", 0o755)
				}
				if err != nil {
					t.Error(err)
				}
			}
		}, "restore_failed", "file name too long", true},
		"tar cannot start": {func(rt *fakeRuntime, _ *fakeEngine, _ *discovery.BackupSpec) {
			rt.execErr = errors.New("no such container")
		}, "restore_failed", "no such container", false},
		"tar ends early, with exit 0": {func(rt *fakeRuntime, _ *fakeEngine, _ *discovery.BackupSpec) {
			rt.noDrain = true
		}, "restore_failed", "tar ended before it had all of the restored files", false},
		"tar fails": {func(rt *fakeRuntime, _ *fakeEngine, _ *discovery.BackupSpec) {
			rt.execs[0].exit = 2
		}, "restore_failed", "tar extract exited 2", true},
		"tar hangs": {func(rt *fakeRuntime, _ *fakeEngine, spec *discovery.BackupSpec) {
			rt.noDrain, rt.execs[0].hangs, rt.execs[0].stderr = true, true, "ERROR: jane@example.invalid"
			spec.Verify.Timeout = time.Second
		}, "restore_timeout", "the copy into the scratch volume for /var/lib/postgresql/data was cut off: the verify ran out of time after 1s", false},
	} {
		t.Run(name, func(t *testing.T) {
			spec, rt, eng, stateDir := containerModeFixture(t)
			tc.fault(rt, eng, spec)
			v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
			if v.Result != "inconclusive" || deref(v.ReasonCode) != tc.code || !strings.Contains(deref(v.Reason), tc.reason) {
				t.Errorf("result=%s code=%s reason=%q, want inconclusive %s %q", v.Result, deref(v.ReasonCode), deref(v.Reason), tc.code, tc.reason)
			}
			if !strings.HasPrefix(deref(v.Reason), "the copy into the scratch volume for /var/lib/postgresql/data ") || strings.Contains(deref(v.Reason), "jane") {
				t.Errorf("reason = %q, want it to name the volume and not what tar printed", deref(v.Reason))
			}
			if v.Checked["files"] != 0 {
				t.Errorf("checked = %v, want no files", v.Checked)
			}
			if leaks := rt.leaked(); len(leaks) != 0 || !v.ScratchDestroyed {
				t.Errorf("leaked: %v, scratch %v", leaks, deref(v.ScratchDestroyErr))
			}
			stacks := make([]byte, 1<<20)
			if stacks = stacks[:goruntime.Stack(stacks, true)]; bytes.Contains(stacks, []byte("verify.writeTar")) {
				t.Error("the goroutine that reads the restored files goes on after the verify")
			}
			if tc.archive != (len(rt.stdins) == 1 && len(rt.stdins[0]) > 0) {
				t.Errorf("tar read %d archives, want one: %v", len(rt.stdins), tc.archive)
			}
			if end := strings.Repeat("\x00", 1024); tc.archive && strings.HasSuffix(rt.stdins[0], end) == strings.HasPrefix(name, "the restored") {
				t.Error("an archive has to end like one when all of the files are in it, and only then")
			}
		})
	}
}

// --- inconclusive: snapshot missing ---------------------------------------

func TestSnapshotMissing(t *testing.T) {
	stateDir := t.TempDir()
	eng := &fakeEngine{snaps: nil}
	rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "photos"}}
	spec := baseSpec("photos", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
	spec.Paths = []string{"/data"}

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
	if v.Result != "inconclusive" || deref(v.ReasonCode) != "snapshot_missing" {
		t.Fatalf("Result=%q code=%q", v.Result, deref(v.ReasonCode))
	}
	if v.SnapshotID != nil {
		t.Errorf("snapshot_id should be null, got %q", *v.SnapshotID)
	}
}

// --- reason-code classification -------------------------------------------

// baseOnlyRuntime exposes only the core runtime.Runtime method set. A type
// assertion to runtime.Provisioner or runtime.NetworkInspector against it
// fails, modelling a runtime built from a wrapper that dropped the optional
// capabilities. Embedding the interface (not a concrete type) is what keeps the
// concrete method set narrow.
type baseOnlyRuntime struct{ runtime.Runtime }

// TestResolveSnapshotErrorNotRuntimeUnavailable pins a bug that was fixed: a restic
// repo open/list failure is a backup-engine/repository error, classified
// "other", and never runtime_unavailable (which names only a missing
// container-runtime provisioning capability). Reusing runtime_unavailable here
// once sent the search for a broken repository toward the provisioner.
func TestResolveSnapshotErrorNotRuntimeUnavailable(t *testing.T) {
	stateDir := t.TempDir()
	eng := &fakeEngine{snapsErr: errRepoMissing{}}
	rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "photos"}}
	spec := baseSpec("photos", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
	spec.Paths = []string{"/data"}

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.Result != "inconclusive" {
		t.Fatalf("Result = %q, want inconclusive", v.Result)
	}
	if got := deref(v.ReasonCode); got != "other" {
		t.Fatalf("reason_code = %q, want other", got)
	}
	if deref(v.ReasonCode) == "runtime_unavailable" {
		t.Fatalf("restic repo error misclassified as runtime_unavailable")
	}
	// The restic error text is preserved as the reason detail, and no snapshot
	// was resolved.
	if v.Reason == nil || !bytesContains(*v.Reason, "repository does not exist") {
		t.Errorf("reason = %v, want it to carry the restic error text", deref(v.Reason))
	}
	if v.SnapshotID != nil {
		t.Errorf("snapshot_id should be null, got %q", *v.SnapshotID)
	}
}

// TestProvisionerAbsentIsRuntimeUnavailable is the contrast case: when the
// runtime genuinely lacks the Provisioner capability a container/stream verify
// needs, the reason_code IS runtime_unavailable, and nothing reclassifies it.
// This is the one site that legitimately owns that code.
func TestProvisionerAbsentIsRuntimeUnavailable(t *testing.T) {
	stateDir := t.TempDir()
	rt := &fakeRuntime{
		container: runtime.Container{ID: "abc123def456", Name: "app-db"},
		execs:     streamExecs("417", 0),
	}
	deps := baseDeps(streamEngine(), rt, stateDir)
	deps.Runtime = baseOnlyRuntime{rt} // drop Provisioner and NetworkInspector

	v := mustRun(t, streamSpec("app-db"), rt.container, deps)

	if v.Result != "inconclusive" || deref(v.ReasonCode) != "runtime_unavailable" {
		t.Fatalf("Result=%q code=%q, want inconclusive/runtime_unavailable", v.Result, deref(v.ReasonCode))
	}
	// It failed at the provisioner gate: nothing was restored or checked.
	if v.RestoreDurationMs != 0 || len(v.Checked) != 0 {
		t.Errorf("restore_ms=%d checked=%v, want both empty", v.RestoreDurationMs, v.Checked)
	}
}

// errRepoMissing mimics restic's "repository does not exist" as returned from
// Snapshots when the repo was never created (a service that was never backed up).
type errRepoMissing struct{}

func (errRepoMissing) Error() string {
	return "Fatal: unable to open config file: repository does not exist"
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// --- partial restore (verify.include, verify.include-newest) ----------------

// pscFixture is psc-prod-pull's layout: 71 UTC-dated folders, a pull.log at the
// root, and a half-built .partial-2026-12-25. The newest night holds three
// files. Snapshot paths live under root, which the spec maps to the container
// path /backups. The manifest covers the whole tree, as a backup of /backups
// does.
type pscFixture struct {
	spec     *discovery.BackupSpec
	eng      *fakeEngine
	rt       *fakeRuntime
	stateDir string
	root     string // snapshot path of /backups
	files    map[string][]byte
}

const pscNewest = "2026-12-24"

func newPSC(t *testing.T, withManifest bool) *pscFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "backups")
	files := map[string][]byte{
		filepath.Join(root, "pull.log"):                           []byte("pull log"),
		filepath.Join(root, ".partial-2026-12-25", "psc-db.dump"): []byte("half"),
	}
	day := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 71; i++ {
		name := day.AddDate(0, 0, i).Format("2006-01-02")
		files[filepath.Join(root, name, "psc-db.dump")] = []byte("dump " + name)
	}
	if _, ok := files[filepath.Join(root, pscNewest, "psc-db.dump")]; !ok {
		t.Fatalf("fixture lacks the newest night %s", pscNewest)
	}
	files[filepath.Join(root, pscNewest, "summary.txt")] = []byte("summary of the night")
	files[filepath.Join(root, pscNewest, "quake.sqlite")] = []byte("quake rows")

	stateDir := t.TempDir()
	if withManifest {
		stageManifestRoots(t, stateDir, "psc", "6ddbafdc", []string{root}, files)
	}
	f := &pscFixture{
		eng: &fakeEngine{
			snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "psc", Time: baseTime.Add(-time.Hour)}},
			files: files,
		},
		rt:       &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "psc"}},
		stateDir: stateDir,
		root:     root,
		files:    files,
	}
	f.newest("20??-??-??")
	return f
}

// newest labels the spec like ballast.verify.include-newest=/backups/<pattern>.
func (f *pscFixture) newest(pattern string) {
	f.spec = baseSpec("psc", discovery.VerifySpec{
		Mode:                 discovery.VerifyModeFiles,
		IncludeNewest:        "/backups",
		IncludeNewestPattern: pattern,
		IncludeSnapshotPath:  f.root,
	})
	f.spec.Paths = []string{f.root}
}

// include labels the spec like ballast.verify.include=<containerPath>.
func (f *pscFixture) include(containerPath string) {
	f.spec = baseSpec("psc", discovery.VerifySpec{
		Mode:                discovery.VerifyModeFiles,
		Include:             containerPath,
		IncludeSnapshotPath: filepath.Join(f.root, strings.TrimPrefix(containerPath, "/backups")),
	})
	f.spec.Paths = []string{f.root}
}

func (f *pscFixture) run(t *testing.T) *record.Verify {
	t.Helper()
	return mustRun(t, f.spec, f.rt.container, baseDeps(f.eng, f.rt, f.stateDir))
}

// noScratch asserts no scratch directory was ever made under stateDir.
func noScratch(t *testing.T, stateDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(stateDir, "verify-scratch")); !os.IsNotExist(err) {
		t.Errorf("a scratch dir was made for a verify that selected nothing (stat err=%v)", err)
	}
}

// wantRequiredMembers asserts the string members verify.v1.json requires to be
// non-empty are non-empty, environment.location included, which a verify that
// ends before it makes anything must still name.
func wantRequiredMembers(t *testing.T, v *record.Verify) {
	t.Helper()
	for name, val := range map[string]string{
		"verify_id":            v.VerifyID,
		"service":              v.Service,
		"dataset":              v.Dataset,
		"environment.kind":     v.Environment.Kind,
		"environment.location": v.Environment.Location,
		"ballast_version":      v.BallastVersion,
	} {
		if val == "" {
			t.Errorf("required member %s is empty on a %s/%s record", name, v.Result, deref(v.ReasonCode))
		}
	}
}

// wantPlannedThrowaway asserts an early-exit container or stream-restore record
// names the throwaway container it would have used, never a scratch dir. The
// expected name is built here from the id, not taken from the code under test.
func wantPlannedThrowaway(t *testing.T, v *record.Verify, image string) {
	t.Helper()
	name := "ballast-verify-itest-" + v.Service + "-" + strings.ToLower(v.VerifyID[len(v.VerifyID)-8:])
	e := v.Environment
	if e.Kind != "throwaway-container" || e.Location != name || !e.NetworkIsolated {
		t.Errorf("environment = %+v, want throwaway-container at %q, isolated", e, name)
	}
	if image == "" {
		if e.Image != nil || v.Image != nil || e.Network != nil {
			t.Errorf("no image known, but image=%v top=%v network=%v", e.Image, v.Image, e.Network)
		}
		return
	}
	if e.Image == nil || *e.Image != image || v.Image == nil || *v.Image != image {
		t.Errorf("image = %v / %v, want %q", e.Image, v.Image, image)
	}
	if e.Network == nil || *e.Network != name+"-net" {
		t.Errorf("network = %v, want %q", e.Network, name+"-net")
	}
}

// wantPlannedScratch asserts a files-mode early-exit record names a scratch dir.
func wantPlannedScratch(t *testing.T, v *record.Verify, stateDir string) {
	t.Helper()
	want := filepath.Join(stateDir, "verify-scratch", scratchDirPrefix+v.VerifyID)
	if v.Environment.Kind != "scratch-dir" || v.Environment.Location != want {
		t.Errorf("environment = %+v, want scratch-dir at %q", v.Environment, want)
	}
}

// TestEarlyExitRecordsNameTheirEnvironment: every record that ends before a
// scratch dir or throwaway exists still carries the non-empty
// environment.location the frozen schema requires, in each mode.
func TestEarlyExitRecordsNameTheirEnvironment(t *testing.T) {
	run := func(spec *discovery.BackupSpec, eng *fakeEngine, rt *fakeRuntime, stateDir string) *record.Verify {
		return mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
	}
	t.Run("base files snapshot missing", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "photos"}}
		spec := baseSpec("photos", discovery.VerifySpec{Mode: discovery.VerifyModeFiles})
		spec.Paths = []string{"/data"}
		v := run(spec, &fakeEngine{}, rt, stateDir)
		emit(t, "base-files-snapshot-missing", v)
		wantRequiredMembers(t, v)
		wantPlannedScratch(t, v, stateDir)
		noScratch(t, stateDir)
	})
	t.Run("partial snapshot missing", func(t *testing.T) {
		f := newPSC(t, true)
		f.eng.snaps = nil
		v := f.run(t)
		emit(t, "partial-snapshot-missing", v)
		wantRequiredMembers(t, v)
		noScratch(t, f.stateDir)
	})
	t.Run("container no volumes", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "db"}}
		spec := baseSpec("db", discovery.VerifySpec{Mode: discovery.VerifyModeContainer})
		v := run(spec, &fakeEngine{}, rt, stateDir)
		emit(t, "container-no-volumes", v)
		wantRequiredMembers(t, v)
		wantPlannedThrowaway(t, v, "postgres:16")
	})
	t.Run("container no image", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "db"}}
		spec := baseSpec("db", discovery.VerifySpec{Mode: discovery.VerifyModeContainer})
		spec.Image = ""
		v := run(spec, &fakeEngine{}, rt, stateDir)
		emit(t, "container-no-image", v)
		wantRequiredMembers(t, v)
		wantPlannedThrowaway(t, v, "")
	})
	t.Run("container runtime unavailable", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "db"}}
		spec := baseSpec("db", discovery.VerifySpec{Mode: discovery.VerifyModeContainer})
		deps := baseDeps(&fakeEngine{}, rt, stateDir)
		deps.Runtime = baseOnlyRuntime{rt}
		v := mustRun(t, spec, rt.container, deps)
		emit(t, "container-runtime-unavailable", v)
		wantRequiredMembers(t, v)
		wantPlannedThrowaway(t, v, "postgres:16")
	})
	t.Run("stream-restore runtime unavailable", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "app-db"}}
		deps := baseDeps(streamEngine(), rt, stateDir)
		deps.Runtime = baseOnlyRuntime{rt}
		v := mustRun(t, streamSpec("app-db"), rt.container, deps)
		emit(t, "stream-runtime-unavailable", v)
		wantRequiredMembers(t, v)
		wantPlannedThrowaway(t, v, streamSpec("app-db").Image)
	})
	t.Run("stream-restore no image", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "app-db"}}
		spec := streamSpec("app-db")
		spec.Image = ""
		spec.Verify.Image = ""
		v := mustRun(t, spec, rt.container, baseDeps(streamEngine(), rt, stateDir))
		emit(t, "stream-no-image", v)
		wantRequiredMembers(t, v)
		wantPlannedThrowaway(t, v, "")
	})
	t.Run("unknown mode", func(t *testing.T) {
		stateDir := t.TempDir()
		rt := &fakeRuntime{container: runtime.Container{ID: "abc123def456", Name: "db"}}
		spec := baseSpec("db", discovery.VerifySpec{Mode: discovery.VerifyMode("nope")})
		v := run(spec, &fakeEngine{}, rt, stateDir)
		wantRequiredMembers(t, v)
		wantPlannedScratch(t, v, stateDir)
	})
}

// wantNonPass asserts a record is an inconclusive with the given code and that
// nothing was restored.
func wantInconclusiveNoRestore(t *testing.T, f *pscFixture, v *record.Verify, code string) {
	t.Helper()
	if v.Result != "inconclusive" || deref(v.ReasonCode) != code {
		t.Fatalf("Result=%q code=%q reason=%q, want inconclusive %s", v.Result, deref(v.ReasonCode), deref(v.Reason), code)
	}
	if len(f.eng.restores) != 0 {
		t.Errorf("Restore was called %d time(s), want none", len(f.eng.restores))
	}
	noScratch(t, f.stateDir)
	wantRequiredMembers(t, v)
}

// TestPartialNewestPass is criteria 3, 4, 5 and 8 through verify.Run: the
// pattern picks the newest night, the engine gets one escaped include, and the
// pass counts that night alone with nothing extra in scratch.
func TestPartialNewestPass(t *testing.T) {
	f := newPSC(t, true)
	v := f.run(t)
	emit(t, "partial-newest-pass", v)

	if v.Result != "pass" {
		t.Fatalf("Result=%q code=%q reason=%q", v.Result, deref(v.ReasonCode), deref(v.Reason))
	}
	sel := filepath.Join(f.root, pscNewest)
	if len(f.eng.restores) != 1 || !reflect.DeepEqual(f.eng.restores[0].Include, []string{sel}) {
		t.Fatalf("restore requests = %+v, want exactly one with Include [%s]", f.eng.restores, sel)
	}
	mc := v.ManifestCompare
	if mc == nil || mc.Extra != 0 || mc.Missing != 0 || mc.Mismatched != 0 || mc.EntriesExpected != 3 || mc.EntriesMatched != 3 {
		t.Errorf("manifest_compare = %+v, want 3 matched and nothing extra", mc)
	}
	wantBytes := uint64(len("dump "+pscNewest) + len("summary of the night") + len("quake rows"))
	if v.Checked["files"] != 3 || v.Checked["bytes"] != wantBytes {
		t.Errorf("checked = %v, want files 3 bytes %d", v.Checked, wantBytes)
	}
	if v.Restored.Kind != "paths" || !reflect.DeepEqual(v.Restored.Items, []string{sel}) {
		t.Errorf("restored = %+v, want paths [%s]", v.Restored, sel)
	}
	if want := "psc (files: partial, /backups/" + pscNewest + ")"; v.Dataset != want {
		t.Errorf("dataset = %q, want %q", v.Dataset, want)
	}
}

// TestPartialNewestListsTheParent proves the listing is of the label's parent
// in snapshot coordinates and that the older nights never reach scratch.
func TestPartialNewestListsTheParent(t *testing.T) {
	f := newPSC(t, true)
	f.run(t)
	if !reflect.DeepEqual(f.eng.listDirs, []string{f.root}) {
		t.Errorf("List dirs = %v, want [%s]", f.eng.listDirs, f.root)
	}
}

// TestPartialStarPatternPicksPullLog pins criterion 3's warning: the bare
// /backups/* pattern selects pull.log, the highest name, not the newest night.
func TestPartialStarPatternPicksPullLog(t *testing.T) {
	f := newPSC(t, true)
	f.newest("*")
	v := f.run(t)
	want := filepath.Join(f.root, "pull.log")
	if !reflect.DeepEqual(v.Restored.Items, []string{want}) {
		t.Errorf("restored items = %v, want [%s]", v.Restored.Items, want)
	}
	if v.Result != "pass" || v.Checked["files"] != 1 {
		t.Errorf("Result=%q checked=%v, want pass over the one file", v.Result, v.Checked)
	}
}

// TestPartialIgnoresNodesOutsideTheParent proves criterion 3's last sentence:
// an engine listing that returns the directory itself and deeper nodes cannot
// move the pick.
func TestPartialIgnoresNodesOutsideTheParent(t *testing.T) {
	f := newPSC(t, true)
	f.eng.listRaw = []engine.Node{
		{Name: "backups", Type: "dir", Path: f.root},
		{Name: "2026-12-24", Type: "dir", Path: f.root + "/2026-12-24"},
		{Name: "2099-01-01", Type: "dir", Path: f.root + "/2026-12-24/2099-01-01"},
		{Name: "2098-01-01", Type: "dir", Path: "/elsewhere/2098-01-01"},
	}
	v := f.run(t)
	if want := []string{f.root + "/2026-12-24"}; !reflect.DeepEqual(v.Restored.Items, want) {
		t.Errorf("restored items = %v, want %v", v.Restored.Items, want)
	}
}

// TestPartialIncludeExactPath covers verify.include: the child whose name
// equals the label's last segment is the selection, files and folders alike.
func TestPartialIncludeExactPath(t *testing.T) {
	f := newPSC(t, true)
	f.include("/backups/2026-12-23")
	v := f.run(t)
	if v.Result != "pass" {
		t.Fatalf("Result=%q reason=%q", v.Result, deref(v.Reason))
	}
	sel := filepath.Join(f.root, "2026-12-23")
	if !reflect.DeepEqual(f.eng.restores[0].Include, []string{sel}) || !reflect.DeepEqual(f.eng.listDirs, []string{f.root}) {
		t.Errorf("include=%v list dirs=%v, want [%s] listing [%s]", f.eng.restores[0].Include, f.eng.listDirs, sel, f.root)
	}
	if v.Checked["files"] != 1 || v.ManifestCompare.Extra != 0 {
		t.Errorf("checked=%v compare=%+v", v.Checked, v.ManifestCompare)
	}
	if want := "psc (files: partial, /backups/2026-12-23)"; v.Dataset != want {
		t.Errorf("dataset = %q, want %q", v.Dataset, want)
	}
}

// TestPartialIncludeNameIsNotAPrefix proves a sibling whose name only starts
// like the selection is neither picked nor counted (criterion 5's boundary).
func TestPartialIncludeNameIsNotAPrefix(t *testing.T) {
	f := newPSC(t, false)
	f.files[filepath.Join(f.root, "2026-12-2", "x")] = []byte("sibling")
	stageManifestRoots(t, f.stateDir, "psc", "6ddbafdc", []string{f.root}, f.files)
	f.include("/backups/2026-12-2")
	v := f.run(t)
	if v.Result != "pass" || v.Checked["files"] != 1 || v.ManifestCompare.EntriesExpected != 1 {
		t.Errorf("Result=%q checked=%v compare=%+v, want pass over the one file of 2026-12-2 only", v.Result, v.Checked, v.ManifestCompare)
	}
}

// TestPartialNoMatchIsInconclusive is criterion 6, first half: nothing matches,
// so nothing is restored, no scratch exists, and the reason names the label, its
// value and the snapshot id.
func TestPartialNoMatchIsInconclusive(t *testing.T) {
	for name, set := range map[string]func(*pscFixture){
		"newest pattern": func(f *pscFixture) { f.newest("19??-??-??") },
		"include name":   func(f *pscFixture) { f.include("/backups/1999-01-01") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPSC(t, true)
			set(f)
			v := f.run(t)
			emit(t, "partial-nomatch-"+strings.ReplaceAll(name, " ", "-"), v)
			wantInconclusiveNoRestore(t, f, v, "other")
			label, value, _ := partialLabel(f.spec.Verify)
			for _, want := range []string{label, value, "6ddbafdc"} {
				if !strings.Contains(deref(v.Reason), want) {
					t.Errorf("reason %q does not name %q", deref(v.Reason), want)
				}
			}
			if len(v.Restored.Items) != 0 {
				t.Errorf("restored items = %v, want []", v.Restored.Items)
			}
			if want := fmt.Sprintf("psc (files: partial, %s)", value); v.Dataset != want {
				t.Errorf("dataset = %q, want %q", v.Dataset, want)
			}
		})
	}
}

// TestPartialUnmappedIsInconclusive: a well-formed path under no backed-up
// mount is inconclusive other, with no listing, no restore and no scratch.
func TestPartialUnmappedIsInconclusive(t *testing.T) {
	f := newPSC(t, true)
	f.spec.Verify.IncludeSnapshotPath = ""
	f.spec.Verify.IncludeUnmapped = true
	v := f.run(t)
	wantInconclusiveNoRestore(t, f, v, "other")
	if f.eng.listCalls != 0 {
		t.Errorf("List called %d time(s) for an unmapped path", f.eng.listCalls)
	}
	for _, want := range []string{"verify.include-newest", "/backups/20??-??-??", "6ddbafdc"} {
		if !strings.Contains(deref(v.Reason), want) {
			t.Errorf("reason %q does not name %q", deref(v.Reason), want)
		}
	}
}

// TestPartialManifestWithNoEntryUnderSelection is criterion 6, second half: a
// linked manifest that holds nothing under the selection, with no probe, is
// inconclusive, never a pass on zero files.
func TestPartialManifestWithNoEntryUnderSelection(t *testing.T) {
	f := newPSC(t, false)
	older := map[string][]byte{}
	for p, c := range f.files {
		if !strings.Contains(p, pscNewest) {
			older[p] = c
		}
	}
	stageManifestRoots(t, f.stateDir, "psc", "6ddbafdc", []string{f.root}, older)
	v := f.run(t)
	if v.Result != "inconclusive" || deref(v.ReasonCode) != "other" {
		t.Fatalf("Result=%q code=%q reason=%q, want inconclusive other", v.Result, deref(v.ReasonCode), deref(v.Reason))
	}
	if len(f.eng.restores) != 1 {
		t.Errorf("restores = %d, want 1 (the selection was found)", len(f.eng.restores))
	}
	if mc := v.ManifestCompare; mc == nil || mc.EntriesExpected != 0 {
		t.Errorf("manifest_compare = %+v, want zero entries expected", mc)
	}
}

// TestPartialNoManifestIsInconclusive: no manifest linked and no probe is the
// base's inconclusive other, unchanged by a selection.
func TestPartialNoManifestIsInconclusive(t *testing.T) {
	f := newPSC(t, false)
	v := f.run(t)
	if v.Result != "inconclusive" || deref(v.ReasonCode) != "other" || v.ManifestCompare != nil {
		t.Errorf("Result=%q code=%q compare=%+v", v.Result, deref(v.ReasonCode), v.ManifestCompare)
	}
}

// TestPartialSelectedFileMissingOrAltered is criterion 5's fail half: without a
// probe, a selected file that did not restore, or restored with other bytes,
// fails manifest_mismatch. The files outside the selection are not counted.
func TestPartialSelectedFileMissingOrAltered(t *testing.T) {
	sel := func(f *pscFixture, name string) string { return filepath.Join(f.root, pscNewest, name) }
	cases := map[string]func(*pscFixture){
		"missing": func(f *pscFixture) { delete(f.eng.files, sel(f, "quake.sqlite")) },
		"altered": func(f *pscFixture) { f.eng.files[sel(f, "quake.sqlite")] = []byte("CORRUPT") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPSC(t, true)
			f.eng.files = map[string][]byte{}
			for p, c := range f.files {
				f.eng.files[p] = c
			}
			mutate(f)
			v := f.run(t)
			if v.Result != "fail" || deref(v.ReasonCode) != "manifest_mismatch" {
				t.Fatalf("Result=%q code=%q reason=%q", v.Result, deref(v.ReasonCode), deref(v.Reason))
			}
			if mc := v.ManifestCompare; mc.EntriesExpected != 3 || mc.Missing+mc.Mismatched != 1 {
				t.Errorf("manifest_compare = %+v, want one bad file of the night's 3", mc)
			}
		})
	}
}

// TestPartialFilterIgnoresFilesOutsideSelection: a file the manifest holds
// outside the selection that is absent from the restore must not fail the verify.
func TestPartialFilterIgnoresFilesOutsideSelection(t *testing.T) {
	f := newPSC(t, true)
	// The older nights are in the manifest and were never restored. A pass
	// shows they were filtered out of the comparison, not counted missing.
	v := f.run(t)
	if v.Result != "pass" || v.ManifestCompare.Missing != 0 {
		t.Errorf("Result=%q compare=%+v, want pass with nothing missing", v.Result, v.ManifestCompare)
	}
}

// TestPartialProbe is criterion 7: with psc's probe, the night's dump decides.
func TestPartialProbe(t *testing.T) {
	probe := "find . -name psc-db.dump | grep -q ."
	t.Run("dump present passes", func(t *testing.T) {
		f := newPSC(t, true)
		f.spec.Verify.Probe = probe
		v := f.run(t)
		if v.Result != "pass" || v.Assertion != "probe" {
			t.Errorf("Result=%q assertion=%q reason=%q", v.Result, v.Assertion, deref(v.Reason))
		}
	})
	t.Run("night without the dump fails", func(t *testing.T) {
		f := newPSC(t, true)
		f.spec.Verify.Probe = probe
		delete(f.eng.files, filepath.Join(f.root, pscNewest, "psc-db.dump"))
		v := f.run(t)
		if v.Result != "fail" || deref(v.ReasonCode) != "probe_failed" {
			t.Errorf("Result=%q code=%q: older nights hold the dump but only the selection is restored", v.Result, deref(v.ReasonCode))
		}
	})
}

// TestPartialBracketInName is criterion 4 at the wiring level: a folder whose
// name holds pattern characters is restored literally, because the include
// reaches the engine escaped.
func TestPartialBracketInName(t *testing.T) {
	f := newPSC(t, false)
	weird := "20[24]*?\\x"
	f.files[filepath.Join(f.root, weird, "a.txt")] = []byte("a")
	f.files[filepath.Join(f.root, "2010-01-01", "b.txt")] = []byte("not selected")
	stageManifestRoots(t, f.stateDir, "psc", "6ddbafdc", []string{f.root}, f.files)
	f.newest("20\\[24]\\*\\?\\\\x")
	v := f.run(t)
	if v.Result != "pass" || v.Checked["files"] != 1 || v.ManifestCompare.Extra != 0 {
		t.Fatalf("Result=%q reason=%q checked=%v compare=%+v", v.Result, deref(v.Reason), v.Checked, v.ManifestCompare)
	}
	want := filepath.Join(f.root, "20\\[24]\\*\\?\\\\x")
	if len(f.eng.restores) != 1 || !reflect.DeepEqual(f.eng.restores[0].Include, []string{want}) {
		t.Errorf("include = %v, want [%s]", f.eng.restores[0].Include, want)
	}
}

// TestPartialRestoreFailureAsBase: a restore error after a selection maps as at
// the base, and the selection's scratch is still torn down.
func TestPartialRestoreFailureAsBase(t *testing.T) {
	f := newPSC(t, true)
	f.eng.restoreErr = fmt.Errorf("restic restore: exit 1")
	v := f.run(t)
	if v.Result != "inconclusive" || deref(v.ReasonCode) != "restore_failed" || !v.ScratchDestroyed {
		t.Errorf("Result=%q code=%q scratch destroyed=%v", v.Result, deref(v.ReasonCode), v.ScratchDestroyed)
	}
}

// TestPartialListFaultsSurface is criterion 10, the List fault knob's surfacing
// test: a listing error, a verify timeout during the listing and a parent
// cancellation during the listing each give the table's non-pass record, with
// nothing restored.
func TestPartialListFaultsSurface(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		f := newPSC(t, true)
		f.eng.listErr = fmt.Errorf("restic ls: exit 1: repository unreachable")
		v := f.run(t)
		emit(t, "partial-list-error", v)
		wantInconclusiveNoRestore(t, f, v, "other")
		if !strings.Contains(deref(v.Reason), "repository unreachable") {
			t.Errorf("reason %q lost the listing error", deref(v.Reason))
		}
	})
	t.Run("verify timeout", func(t *testing.T) {
		f := newPSC(t, true)
		f.eng.listBlock = true
		d := baseDeps(f.eng, f.rt, f.stateDir)
		short := 30 * time.Millisecond
		d.TimeoutOverride = &short
		v, err := Run(context.Background(), f.spec, f.rt.container, "latest", d)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		emit(t, "partial-list-timeout", v)
		wantInconclusiveNoRestore(t, f, v, "restore_timeout")
		if want := `for verify.include-newest "/backups/20??-??-??": the verify ran out of time after 30ms: `; !strings.Contains(deref(v.Reason), want) {
			t.Errorf("reason = %q, want it to hold %q", deref(v.Reason), want)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		f := newPSC(t, true)
		f.eng.listBlock = true
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.eng.onList = cancel
		v, err := Run(ctx, f.spec, f.rt.container, "latest", baseDeps(f.eng, f.rt, f.stateDir))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		emit(t, "partial-list-cancelled", v)
		wantInconclusiveNoRestore(t, f, v, "cancelled")
		if want := `for verify.include-newest "/backups/20??-??-??": the verify was cancelled: `; !strings.Contains(deref(v.Reason), want) {
			t.Errorf("reason = %q, want it to hold %q", deref(v.Reason), want)
		}
	})
}

// shapeOf reduces decoded JSON to its member names and value types, so two
// records can be compared without their values.
func shapeOf(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			out[k] = shapeOf(val)
		}
		return out
	case []any:
		return "array"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// TestPartialRecordShape is criterion 8: a partial record has the same members
// with the same types as a default files-mode record, so the frozen v1 schema
// still holds it.
func TestPartialRecordShape(t *testing.T) {
	decode := func(v *record.Verify) any {
		data, err := record.MarshalVerify(v)
		if err != nil {
			t.Fatal(err)
		}
		var m any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return shapeOf(m)
	}
	spec, c, eng, rt, stateDir := filesPassFixture(t)
	base := mustRun(t, spec, c, baseDeps(eng, rt, stateDir))

	f := newPSC(t, true)
	partial := f.run(t)
	if base.Result != "pass" || partial.Result != "pass" {
		t.Fatalf("results %q and %q, want both pass", base.Result, partial.Result)
	}
	if a, b := decode(base), decode(partial); !reflect.DeepEqual(a, b) {
		t.Errorf("partial record shape differs from the default:\n default %v\n partial %v", a, b)
	}
	if partial.Restored.Kind != "paths" || len(partial.Restored.Items) != 1 {
		t.Errorf("restored = %+v", partial.Restored)
	}
}

// TestDefaultMakesNoListAndNoInclude is criterion 9's call-side half: with
// neither label set, verify never lists and restores with a nil Include.
func TestDefaultMakesNoListAndNoInclude(t *testing.T) {
	spec, c, e, rt, stateDir := filesPassFixture(t)
	eng := e.(*fakeEngine)
	v := mustRun(t, spec, c, baseDeps(eng, rt, stateDir))
	if v.Result != "pass" {
		t.Fatalf("Result=%q", v.Result)
	}
	if eng.listCalls != 0 {
		t.Errorf("List called %d time(s) with no include label", eng.listCalls)
	}
	if len(eng.restores) != 1 || eng.restores[0].Include != nil {
		t.Errorf("restores = %+v, want one with a nil Include", eng.restores)
	}
}

// TestPartialChainFromDiscovery runs the path both `ballast verify` and the
// daemon take: discovery reads the labels and the mounts, verify runs on the
// spec it returns, and the engine receives the mapped, escaped include.
func TestPartialChainFromDiscovery(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.HostRoots = map[string]string{"/srv": "/host/srv"}
	c := runtime.Container{
		ID: "abc123def456", Name: "psc", Image: "psc:1",
		Labels: map[string]string{
			"ballast.enable":                "true",
			"ballast.volumes":               "/backups",
			"ballast.verify.mode":           "files",
			"ballast.verify.probe":          "true",
			"ballast.verify.include-newest": "/backups/20??-??-??",
		},
		Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/backups", Destination: "/backups"}},
	}
	spec, _, err := discovery.Discover(c, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	eng := &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "psc", Time: baseTime.Add(-time.Hour)}},
		files: map[string][]byte{
			"/host/srv/backups/2026-12-23/psc-db.dump": []byte("old"),
			"/host/srv/backups/2026-12-24/psc-db.dump": []byte("new"),
			"/host/srv/backups/pull.log":               []byte("log"),
		},
	}
	rt := &fakeRuntime{container: c}
	v := mustRun(t, spec, c, baseDeps(eng, rt, t.TempDir()))
	if v.Result != "pass" {
		t.Fatalf("Result=%q code=%q reason=%q", v.Result, deref(v.ReasonCode), deref(v.Reason))
	}
	if len(eng.restores) != 1 || !reflect.DeepEqual(eng.restores[0].Include, []string{"/host/srv/backups/2026-12-24"}) {
		t.Errorf("restore requests = %+v, want one include /host/srv/backups/2026-12-24", eng.restores)
	}
	if !reflect.DeepEqual(eng.listDirs, []string{"/host/srv/backups"}) {
		t.Errorf("List dirs = %v", eng.listDirs)
	}
	if want := "psc (files: partial, /backups/2026-12-24)"; v.Dataset != want {
		t.Errorf("dataset = %q, want %q", v.Dataset, want)
	}
}

// --- level 1: invariants over the input space --------------------------------

func TestNewestMatchPinned(t *testing.T) {
	names := []string{"pull.log", ".partial-2026-12-25", "2026-12-24", "2026-12-23", "2026-12-9", "20261224"}
	for pattern, want := range map[string]string{
		"20??-??-??": "2026-12-24",
		"*":          "pull.log",
		"2026-12-2?": "2026-12-24",
		"19*":        "",
	} {
		got, ok := newestMatch(pattern, names)
		if got != want || ok != (want != "") {
			t.Errorf("newestMatch(%q) = %q,%v, want %q", pattern, got, ok, want)
		}
	}
}

func FuzzNewestMatch(f *testing.F) {
	f.Add("20??-??-??", "pull.log\x002026-12-24\x002026-12-23\x00.partial-2026-12-25")
	f.Add("*", "a\x00b\x00")
	f.Add("[", "x")
	f.Fuzz(func(t *testing.T, pattern, joined string) {
		if _, err := path.Match(pattern, ""); err != nil {
			return
		}
		names := strings.Split(joined, "\x00")
		got, ok := newestMatch(pattern, names)
		var matching []string
		for _, n := range names {
			if m, _ := path.Match(pattern, n); m {
				matching = append(matching, n)
			}
		}
		if ok != (len(matching) > 0) {
			t.Fatalf("found=%v but %d names match %q", ok, len(matching), pattern)
		}
		if !ok {
			return
		}
		if m, _ := path.Match(pattern, got); !m {
			t.Fatalf("picked %q, which does not match %q", got, pattern)
		}
		for _, n := range matching {
			if n > got {
				t.Fatalf("picked %q but %q matches and sorts higher", got, n)
			}
		}
	})
}

// TestEscapeIncludePinned pins the escape on the characters restic reads as
// pattern syntax.
func TestEscapeIncludePinned(t *testing.T) {
	for in, want := range map[string]string{
		"/backups/2026-12-24": "/backups/2026-12-24",
		"/b/[x]*?":            `/b/\[x]\*\?`,
		`/b/a\b`:              `/b/a\\b`,
	} {
		if got := escapeInclude(in); got != want {
			t.Errorf("escapeInclude(%q) = %q, want %q", in, got, want)
		}
	}
}

func FuzzEscapeInclude(f *testing.F) {
	f.Add("/backups/2026-12-24", "/backups/2026-12-2")
	f.Add("/b/[x]*?\\", "/b/x")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, p, other string) {
		pat := escapeInclude(p)
		if m, err := path.Match(pat, p); err != nil || !m {
			t.Fatalf("escaped %q (%q) does not match itself: %v %v", p, pat, m, err)
		}
		if m, _ := path.Match(pat, other); m != (p == other) {
			t.Fatalf("escaped %q matches %q = %v, want %v", p, other, m, p == other)
		}
	})
}

func TestFilterEntriesBoundary(t *testing.T) {
	var entries []manifest.Entry
	for _, p := range []string{"/backups/2026-12-2", "/backups/2026-12-2/a", "/backups/2026-12-24/a", "/backups/2026-12-24", "/backups/2026-12-24x/a", "/backups"} {
		entries = append(entries, manifest.Entry{Path: p})
	}
	var got []string
	for _, e := range filterEntries(entries, "/backups/2026-12-2") {
		got = append(got, e.Path)
	}
	want := []string{"/backups/2026-12-2", "/backups/2026-12-2/a"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filterEntries = %v, want %v", got, want)
	}
	if got := filterEntries(entries, "/nothing"); got == nil || len(got) != 0 {
		t.Errorf("no entry under the selection must give an empty non-nil slice, got %#v", got)
	}
}

func FuzzFilterEntries(f *testing.F) {
	f.Add("/backups/2026-12-2", "/backups/2026-12-2\x00/backups/2026-12-24/a\x00/backups/2026-12-2/a")
	f.Add("/a", "/a\x00/ab\x00/a/b\x00/")
	f.Fuzz(func(t *testing.T, selected, joined string) {
		if !path.IsAbs(selected) || path.Clean(selected) != selected || selected == "/" {
			return
		}
		var entries []manifest.Entry
		for _, p := range strings.Split(joined, "\x00") {
			if !path.IsAbs(p) || path.Clean(p) != p {
				return
			}
			entries = append(entries, manifest.Entry{Path: p})
		}
		kept := map[string]int{}
		for _, e := range filterEntries(entries, selected) {
			kept[e.Path]++
		}
		selSegs := strings.Split(selected[1:], "/")
		for _, e := range entries {
			segs := strings.Split(strings.TrimPrefix(e.Path, "/"), "/")
			inside := len(segs) >= len(selSegs) && reflect.DeepEqual(segs[:len(selSegs)], selSegs)
			if inside && kept[e.Path] == 0 {
				t.Fatalf("%q is inside %q and was dropped", e.Path, selected)
			}
			if !inside && kept[e.Path] != 0 {
				t.Fatalf("%q is outside %q and was kept", e.Path, selected)
			}
		}
	})
}

func TestDirectChildren(t *testing.T) {
	nodes := []engine.Node{
		{Path: "/"}, {Path: "/b"}, {Path: "/b/x"}, {Path: "/b/x/y"}, {Path: "/bb"}, {Path: "/c/x"},
	}
	for dir, want := range map[string][]string{
		"/b": {"/b/x"},
		"/":  {"/b", "/bb"},
		"/z": nil,
	} {
		var got []string
		for _, n := range directChildren(dir, nodes) {
			got = append(got, n.Path)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("directChildren(%q) = %v, want %v", dir, got, want)
		}
	}
}
