// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

// retention_itest_test.go backs services up with a real restic, into a real
// repository on local disk, and counts what is left after retention: the cases
// in which ballast deleted, or never saved, what it should have kept. It needs a
// restic binary on PATH. test/integration/run-restic-retention.sh runs it in a
// throwaway container that has one.
package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
)

const retentionItestPassword = "ballast-itest-restic-retention-password"

// realRepo is one repository on disk and the folders that are backed up into
// it. dir is the host's side and ballast's own at once: the host's /srv is
// dir/srv, and its /mnt/disk is dir/disk.
type realRepo struct {
	t      *testing.T
	dir    string
	labels map[string]string
	mounts []runtime.Mount
	global string // the retention of ballast.yml
}

func newRealRepo(t *testing.T) *realRepo {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Fatal("restic is not on PATH, run test/integration/run-restic-retention.sh")
	}
	r := &realRepo{t: t, dir: t.TempDir(), labels: map[string]string{},
		mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/app", Destination: "/data"}}}
	t.Setenv("RESTIC_CACHE_DIR", filepath.Join(r.dir, "cache"))
	r.file("srv/app/f", "first")
	return r
}

func (r *realRepo) path(p string) string { return filepath.Join(r.dir, p) }

func (r *realRepo) file(p, body string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.path(p)), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(r.path(p), []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// backup is one run of the host whose state folder is own/<host>. dumps maps a
// stream's command to what it prints.
func (r *realRepo) backup(host string, dumps map[string]string) (runRecordView, error) {
	r.t.Helper()
	rt := runtimetest.New()
	for cmd, out := range dumps {
		rt.ExecResults = append(rt.ExecResults, runtimetest.ExecResult{Match: cmd, Stdout: out})
	}
	d := Deps{
		Runtime: rt,
		Engine:  engine.NewRestic(""),
		Config: &config.Config{
			Destinations:       map[string]config.Destination{"local": {URL: r.path("repos")}},
			DefaultDestination: "local",
			HostRoots:          map[string]string{"/srv": r.path("srv"), "/mnt/disk": r.path("disk")},
			EnableExec:         true,
			Retention:          r.global,
		},
		Resolver: func(string) (string, error) { return retentionItestPassword, nil },
		StateDir: r.path("own/" + host),
		HostID:   "h_" + strings.Repeat(host, 8),
	}
	labels := map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw", "ballast.verify": "true"}
	for k, v := range r.labels {
		labels[k] = v
	}
	spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "app", State: "running", Labels: labels, Mounts: r.mounts}, d.Config)
	if err != nil {
		r.t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(d.StateDir, "runs", "app", "*.json"))
	runErr := RunBackup(context.Background(), spec, d)
	after, _ := filepath.Glob(filepath.Join(d.StateDir, "runs", "app", "*.json"))
	for _, f := range after {
		if slices.Contains(before, f) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			r.t.Fatal(err)
		}
		var line bytes.Buffer
		if err := json.Compact(&line, b); err != nil {
			r.t.Fatal(err)
		}
		r.t.Logf("record %s", line.Bytes())
		var rec runRecordView
		if err := json.Unmarshal(b, &rec); err != nil {
			r.t.Fatal(err)
		}
		if (rec.Exit == 0) != (runErr == nil) || (rec.Error == nil) != (runErr == nil) || rec.SnapshotID == nil {
			r.t.Errorf("record = %+v after a run that ended with %v", rec, runErr)
		}
		return rec, runErr
	}
	r.t.Fatalf("the run left no record, and ended with %v", runErr)
	return runRecordView{}, nil
}

// passes is backup for a run that has to pass, with retention applied or held.
func (r *realRepo) passes(host string, applied bool, dumps map[string]string) runRecordView {
	r.t.Helper()
	rec, err := r.backup(host, dumps)
	if err != nil {
		r.t.Fatalf("the run failed: %v", err)
	}
	if got := rec.Retention != nil && rec.Retention.Applied; got != applied {
		r.t.Errorf("retention applied: %v, want %v", got, applied)
	}
	return rec
}

// restic runs the restic binary itself on the repository.
func (r *realRepo) restic(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("restic", args...)
	cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+r.path("repos/app"), "RESTIC_PASSWORD="+retentionItestPassword)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("restic %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String()
}

type realSnapshot struct {
	ID    string
	Time  time.Time
	Paths []string
	Tags  []string
}

// snapshots lists the repository as restic itself reports it, oldest first.
func (r *realRepo) snapshots() []realSnapshot {
	r.t.Helper()
	var snaps []realSnapshot
	if err := json.Unmarshal([]byte(r.restic("snapshots", "--json")), &snaps); err != nil {
		r.t.Fatal(err)
	}
	slices.SortFunc(snaps, func(a, b realSnapshot) int { return a.Time.Compare(b.Time) })
	return snaps
}

func (r *realRepo) wantSnapshots(n int, when string) {
	r.t.Helper()
	if got := len(r.snapshots()); got != n {
		r.t.Fatalf("%d snapshots %s, want %d", got, when, n)
	}
}

// restored returns the files snapshot id brings back, by path.
func (r *realRepo) restored(id string) map[string]string {
	r.t.Helper()
	target := r.t.TempDir()
	r.restic("restore", id, "--target", target)
	files := map[string]string{}
	err := filepath.WalkDir(target, func(p string, e os.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		files[strings.TrimPrefix(p, target)] = string(b)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

// Two dumps with one file name are one series to restic, which keeps the newest
// of a day.
func TestRealResticSharedFilenameKeepsEveryDump(t *testing.T) {
	for _, second := range []string{"dump.sql", "/./dump.sql"} {
		t.Run(second, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = "daily=7"
			r.labels = map[string]string{"ballast.volumes": "none",
				"ballast.stream.app.command": "dump-app", "ballast.stream.app.filename": "dump.sql",
				"ballast.stream.wiki.command": "dump-wiki", "ballast.stream.wiki.filename": second}
			want := map[string]bool{}
			for run := 1; run <= 3; run++ {
				dumps := map[string]string{"dump-app": fmt.Sprint("app ", run), "dump-wiki": fmt.Sprint("wiki ", run)}
				r.passes("a", false, dumps)
				want[dumps["dump-app"]], want[dumps["dump-wiki"]] = true, true
			}
			got := map[string]bool{}
			for _, s := range r.snapshots() {
				got[r.restic("dump", s.ID, "/dump.sql")] = true
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the dumps left are %v, want %v", got, want)
			}
		})
	}

	// With names of their own the policy goes on working, on each by itself.
	r := newRealRepo(t)
	r.global = "last=1"
	r.labels = map[string]string{"ballast.volumes": "none",
		"ballast.stream.app.command": "dump-app", "ballast.stream.wiki.command": "dump-wiki"}
	for run := 1; run <= 3; run++ {
		r.passes("a", true, map[string]string{"dump-app": "app", "dump-wiki": "wiki"})
	}
	r.wantSnapshots(2, "with two file names")
}

func TestRealResticKeepTagsAloneKeepsTheNewest(t *testing.T) {
	r := newRealRepo(t)
	r.global = "last=1"
	r.labels = map[string]string{"ballast.retention.keep-tags": "pinned", "ballast.tags": "pinned"}
	pinned := *r.passes("a", true, nil).SnapshotID
	delete(r.labels, "ballast.tags")
	r.passes("a", true, nil)
	newest := *r.passes("a", true, nil).SnapshotID
	var got []string
	for _, s := range r.snapshots() {
		got = append(got, s.ID)
	}
	if want := []string{pinned, newest}; !reflect.DeepEqual(got, want) {
		t.Errorf("the snapshots left are %v, want the tagged one and the newest, %v", got, want)
	}
}

func TestRealResticNegativeValueDeletesNothing(t *testing.T) {
	r := newRealRepo(t)
	r.labels = map[string]string{"ballast.retention.daily": "-1", "ballast.retention.last": "1"}
	for run := 1; run <= 3; run++ {
		r.passes("a", false, nil)
		r.wantSnapshots(run, fmt.Sprintf("after run %d", run))
	}
}

func TestRealResticSymlinkedMountIsRestored(t *testing.T) {
	r := newRealRepo(t)
	r.file("disk/photos/a.jpg", "photo")
	if err := os.Symlink("/mnt/disk/photos", r.path("srv/photos")); err != nil {
		t.Fatal(err)
	}
	r.mounts = append(r.mounts, runtime.Mount{Type: runtime.MountBind, Source: "/srv/photos", Destination: "/photos"})
	files := r.restored(*r.passes("a", true, nil).SnapshotID)
	if want := map[string]string{r.path("srv/app/f"): "first", r.path("disk/photos/a.jpg"): "photo"}; !reflect.DeepEqual(files, want) {
		t.Errorf("restored %v, want %v", files, want)
	}

	// The folder behind the link can be a mount of the service, too.
	r.mounts = append(r.mounts, runtime.Mount{Type: runtime.MountBind, Source: "/mnt/disk/photos", Destination: "/again"})
	if files := r.restored(*r.passes("a", true, nil).SnapshotID); len(files) != 2 {
		t.Errorf("restored %v, want the same two files", files)
	}
}

// A link ballast cannot follow fails the run. Everything else is saved, and
// nothing of ballast's own is, though the link names a folder it has.
func TestRealResticUnreadableLinkSavesTheRest(t *testing.T) {
	r := newRealRepo(t)
	r.passes("a", true, nil) // makes the state folder
	for _, target := range []string{"/opt/photos", r.path("own/a")} {
		link := r.path("srv/photos")
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		r.mounts = []runtime.Mount{
			{Type: runtime.MountBind, Source: "/srv/photos", Destination: "/photos"},
			{Type: runtime.MountBind, Source: "/srv/app", Destination: "/data"},
		}
		rec, err := r.backup("a", nil)
		if err == nil || !strings.Contains(err.Error(), "/srv/photos") || !strings.Contains(err.Error(), "host_roots") {
			t.Errorf("link to %s: the run ended with %v, want an error that names the link and host_roots", target, err)
		}
		if rec.Retention != nil {
			t.Errorf("link to %s: retention ran", target)
		}
		if files, want := r.restored(*rec.SnapshotID), map[string]string{r.path("srv/app/f"): "first"}; !reflect.DeepEqual(files, want) {
			t.Errorf("link to %s: restored %v, want %v", target, files, want)
		}
	}
}

// Two hosts back one service name up to one repository, every night.
func TestRealResticTwoHostsKeepEverySnapshot(t *testing.T) {
	r := newRealRepo(t)
	for night := 1; night <= 5; night++ {
		for i, host := range []string{"a", "b"} {
			r.file("srv/app/f", fmt.Sprintf("host %s, night %d", host, night))
			rec, err := r.backup(host, nil)
			if (err != nil) != (night >= 2) {
				t.Errorf("host %s, night %d: the run ended with %v", host, night, err)
			}
			if first := host == "a" && night == 1; first != (rec.Retention != nil) {
				t.Errorf("host %s, night %d: retention is %v in the record", host, night, rec.Retention)
			}
			r.wantSnapshots(2*(night-1)+i+1, fmt.Sprintf("after host %s, night %d", host, night))
		}
	}
	// A run started by hand after a failed one is no reason to delete either.
	r.passes("b", false, nil)
	r.wantSnapshots(11, "after one more run of host b")
	// The way back that the notification names, once host a is gone.
	r.restic("tag", "--remove", "host_id=h_aaaaaaaa")
	r.passes("b", true, nil)
	// restic keeps the newest of the day, and the oldest of all while the policy
	// is not full.
	r.wantSnapshots(2, "after host a's tag was removed")
}

func TestRealResticRebuiltHost(t *testing.T) {
	r := newRealRepo(t)
	r.global = "last=1"
	r.passes("a", true, nil)
	r.passes("a", true, nil)
	r.wantSnapshots(1, "before the host was rebuilt")
	r.passes("b", false, nil)
	r.wantSnapshots(2, "after the rebuilt host's first run")
	r.passes("b", true, nil)
	r.wantSnapshots(1, "after its second run")
}

// The repository of an earlier release has snapshots that name no host. The
// first run after the upgrade is a normal one, in the same series.
func TestRealResticFirstRunAfterAnUpgrade(t *testing.T) {
	r := newRealRepo(t)
	r.global = "last=3"
	if err := os.MkdirAll(r.path("repos"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.restic("init")
	for day := 1; day <= 5; day++ {
		r.restic("backup", "--host", "app", "--tag", "ballast", "--tag", "service=app", "--tag", "fs",
			"--time", fmt.Sprintf("2026-01-0%d 03:00:00", day), r.path("srv/app"))
	}
	old := r.snapshots()
	if len(old) != 5 {
		t.Fatalf("%d snapshots to begin with, want 5", len(old))
	}
	id := *r.passes("a", true, nil).SnapshotID
	var got []string
	for _, s := range r.snapshots() {
		got = append(got, s.ID)
		if !reflect.DeepEqual(s.Paths, old[0].Paths) {
			t.Errorf("a snapshot of %v beside those of %v", s.Paths, old[0].Paths)
		}
	}
	if want := []string{old[3].ID, old[4].ID, id}; !reflect.DeepEqual(got, want) {
		t.Errorf("the snapshots left are %v, want the newest three, %v", got, want)
	}
}
