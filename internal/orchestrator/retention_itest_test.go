// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

// retention_itest_test.go backs services up with a real restic, into a real
// repository on local disk, and counts what is left after retention: the cases
// in which ballast deleted, or never saved, what it should have kept. It needs a
// restic binary on PATH. test/integration/run-restic.sh runs it in a
// throwaway container that has one.
package orchestrator

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/testdata/testscript"
	"github.com/tagwright/ballast/internal/verify"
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
	roots  map[string]string
	bin    map[string]string // the restic of a host, when it is not the plain one
}

// TestMain sets what every restic of these tests shares. A test that sets it for
// itself cannot run beside others.
func TestMain(m *testing.M) {
	cache, err := os.MkdirTemp("", "restic-cache")
	if err == nil {
		err = errors.Join(os.Setenv("RESTIC_CACHE_DIR", cache),
			os.Setenv("TZ", "UTC")) // for restic's --time and its days
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(cache)
	os.Exit(code)
}

// newRealRepo also lets the test run beside others. Each restic command takes
// half a second or more to derive its key, and one after the other they add up to
// many minutes.
func newRealRepo(t *testing.T) *realRepo {
	t.Helper()
	t.Parallel()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Fatal("restic is not on PATH, run test/integration/run-restic.sh")
	}
	r := &realRepo{t: t, dir: t.TempDir(), labels: map[string]string{},
		mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/app", Destination: "/data"}},
		bin:    map[string]string{}}
	r.roots = map[string]string{"/srv": r.path("srv"), "/mnt/disk": r.path("disk")}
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

// script makes a restic of the host's own from a shell script, which has the time
// for its backups in $at.
func (r *realRepo) script(host string, at time.Time, body string) {
	r.t.Helper()
	r.bin[host] = r.path("bin/" + host)
	testscript.Write(r.t, r.bin[host], "#!/bin/sh\nat='"+at.Format(time.DateTime)+"'\n"+body)
}

// backupAt is a run of the host at a time of the test's own.
func (r *realRepo) backupAt(host string, at time.Time) (runRecordView, error) {
	r.t.Helper()
	r.script(host, at, `[ "$1" = backup ] && shift && set -- backup --time "$at" "$@"
exec restic "$@"
`)
	return r.backup(host, nil)
}

// night is midnight before the nth night, and some time.
func night(n int, later time.Duration) time.Time {
	return time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC).Add(later)
}

// ended tells how a run did: f when it deleted old snapshots by the policy, h
// when it passed without, and F when it failed without.
func ended(rec runRecordView, err error) string {
	switch applied := rec.Retention != nil; {
	case applied && err == nil:
		return "f"
	case !applied && err == nil:
		return "h"
	case !applied:
		return "F"
	}
	return "!"
}

// fromAnEarlierRelease fills the repository with a snapshot a night for the five
// nights before the first, which do not name their host. Host a made them, and has
// the run records.
func (r *realRepo) fromAnEarlierRelease() {
	r.t.Helper()
	r.filled("", night(-4, 0), night(-3, 0), night(-2, 0), night(-1, 0), night(0, 0))
	r.recorded("a")
}

// recorded leaves on the host what the last release wrote about the runs that
// saved the files without a host tag, and the dumps recorded has a record of.
func (r *realRepo) recorded(host string) {
	r.t.Helper()
	for _, s := range r.snapshots() {
		if slices.Contains(s.Tags, "fs") && !slices.ContainsFunc(s.Tags, func(tag string) bool { return strings.HasPrefix(tag, "host_id=") }) {
			recorded(r.t, r.path("own/"+host), "h_"+strings.Repeat(host, 8), s.ID, s.Time)
		}
	}
}

// filled makes the repository, with a snapshot for each time. They have the tags
// that ballast gives those of the host, and none for a host when it is "".
func (r *realRepo) filled(host string, times ...time.Time) {
	r.t.Helper()
	if err := os.MkdirAll(r.path("repos"), 0o755); err != nil {
		r.t.Fatal(err)
	}
	r.restic("init")
	r.saved(host, times...)
}

// saved adds a snapshot for each time, with the tags filled gives them.
func (r *realRepo) saved(host string, times ...time.Time) {
	r.t.Helper()
	args := []string{"backup", "--host", "app", "--tag", "ballast", "--tag", "service=app", "--tag", "fs"}
	if host != "" {
		args = append(args, "--tag", "host_id=h_"+strings.Repeat(host, 8))
	}
	for _, at := range times {
		r.restic(append(args, "--time", at.Format(time.DateTime), r.path("srv/app"))...)
	}
}

// dumped adds a dump of a stream without a host tag, as the last release made it.
func (r *realRepo) dumped(stream, text string, at time.Time) {
	r.t.Helper()
	r.resticReading(text, "backup", "--host", "app", "--tag", "ballast", "--tag", "service=app", "--tag", "stream="+stream,
		"--time", at.Format(time.DateTime), "--stdin", "--stdin-filename", stream)
}

// ofHosts lists the snapshots that name their host, as its letter and the time.
func (r *realRepo) ofHosts() []string {
	r.t.Helper()
	var got []string
	for _, s := range r.snapshots() {
		for _, tag := range s.Tags {
			if id, ok := strings.CutPrefix(tag, "host_id=h_"); ok {
				got = append(got, id[:1]+s.Time.UTC().Format(" 02T15:04:05"))
			}
		}
	}
	return got
}

// service is the service as discovery reads it now, on the host whose state
// folder is own/<host>. dumps maps a stream's command to what it prints.
func (r *realRepo) service(host string, dumps map[string]string) (*discovery.BackupSpec, runtime.Container, Deps) {
	r.t.Helper()
	rt := runtimetest.New()
	for cmd, out := range dumps {
		rt.ExecResults = append(rt.ExecResults, runtimetest.ExecResult{Match: cmd, Stdout: out})
	}
	d := Deps{
		Runtime: rt,
		Engine:  engine.NewRestic(r.bin[host]),
		Config: &config.Config{
			Destinations:       map[string]config.Destination{"local": {URL: r.path("repos")}},
			DefaultDestination: "local",
			HostRoots:          r.roots,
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
	c := runtime.Container{ID: "c1", Name: "app", State: "running", Labels: labels, Mounts: r.mounts}
	spec, _, err := discovery.Discover(c, d.Config)
	if err != nil {
		r.t.Fatal(err)
	}
	return spec, c, d
}

// backup is one run of the service on the host.
func (r *realRepo) backup(host string, dumps map[string]string) (runRecordView, error) {
	r.t.Helper()
	spec, _, d := r.service(host, dumps)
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
	return r.resticReading("", args...)
}

func (r *realRepo) resticReading(stdin string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("restic", args...)
	cmd.Stdin = strings.NewReader(stdin)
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

	Summary struct {
		Size uint64 `json:"total_bytes_processed"`
	}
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
	return filesIn(r.t, target)
}

// filesIn is what the files below dir hold, by their path in it.
func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		files[strings.TrimPrefix(p, dir)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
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

// A global policy that keeps nothing fails every run, and deletes nothing. With a
// tag to keep beside it, restic would delete all that lack the tag.
func TestRealResticKeepTagsOverAPolicyOfNothing(t *testing.T) {
	r := newRealRepo(t)
	r.global = "daily=0"
	for run := 1; run <= 2; run++ {
		rec, err := r.backup("a", nil)
		if err == nil || !strings.Contains(err.Error(), "no policy was specified") || rec.Retention != nil {
			t.Errorf("run %d ended with %v and retention %v, want restic's refusal and none", run, err, rec.Retention)
		}
		r.wantSnapshots(run, fmt.Sprintf("after run %d", run))
	}
	r.labels = map[string]string{"ballast.retention.keep-tags": "gold", "ballast.tags": "gold"}
	gold := *r.passes("a", true, nil).SnapshotID
	delete(r.labels, "ballast.tags")
	newest := *r.passes("a", true, nil).SnapshotID
	var got []string
	for _, s := range r.snapshots() {
		got = append(got, s.ID)
	}
	if !slices.Contains(got, gold) || !slices.Contains(got, newest) {
		t.Errorf("the snapshots left are %v, want the tagged one, %s, and the newest, %s, among them", got, gold, newest)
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

// Docker's folder is a link on the host. One entry of host_roots covers the whole
// host, where that link leads nowhere, and another the volumes, which are there.
func TestRealResticVolumeBelowALinkedFolder(t *testing.T) {
	r := newRealRepo(t)
	r.file("volumes/x/_data/db", "data")
	r.file("host/var/lib/f", "x")
	if err := os.Symlink("/data/docker", r.path("host/var/lib/docker")); err != nil {
		t.Fatal(err)
	}
	r.roots = map[string]string{"/": r.path("host"), "/var/lib/docker/volumes": r.path("volumes")}
	r.mounts = []runtime.Mount{{Type: runtime.MountVolume, Name: "x", Source: "/var/lib/docker/volumes/x/_data", Destination: "/data"}}
	files := r.restored(*r.passes("a", true, nil).SnapshotID)
	if want := map[string]string{r.path("volumes/x/_data/db"): "data"}; !reflect.DeepEqual(files, want) {
		t.Errorf("restored %v, want %v", files, want)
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
	if _, err := r.backup("b", nil); err == nil {
		t.Error("one more run of host b passed")
	}
	r.wantSnapshots(11, "after one more run of host b")
	// The way back that the notification names, once host a is gone.
	r.restic("tag", "--remove", "host_id=h_aaaaaaaa")
	r.passes("b", true, nil)
	// Its five snapshots can now be of a host that never had a tag, so they stay
	// until such a host has been silent for eight days. Of its own, restic keeps the
	// newest of the day, and the oldest of all while the policy is not full.
	r.wantSnapshots(6, "after host a's tag was removed")
	if got := ended(r.backupAt("b", time.Now().UTC().Add(193*time.Hour))); got != "f" {
		t.Errorf("the run after eight days ended %s, want f", got)
	}
	if left := len(r.notOfHost("b")); left > 1 {
		t.Errorf("%d of host a's snapshots are left after eight days", left)
	}
}

// Two hosts whose backups overlap, night after night. The one that ends first
// finds the repository locked by the other when it deletes, and gets the lock once
// the other has saved its snapshot. What it deletes must not depend on that.
func TestRealResticOverlappingBackupsKeepEverySnapshot(t *testing.T) {
	const nights = 3
	for _, tc := range []struct {
		name string
		at   time.Duration // when a starts, b does a second after midnight
		a, b string        // how their runs end
	}{
		{"the one that ends last starts first", 0, "hFF", "fhF"},
		{"the one that ends last starts last", 2 * time.Second, "hFF", "fFF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = "daily=3"
			r.fromAnEarlierRelease()
			var a, b string
			for n := 1; n <= nights; n++ {
				data := make([]byte, 2<<20)
				if _, err := rand.Read(data); err != nil {
					t.Fatal(err)
				}
				r.file("srv/app/f", string(data))
				held, listed, overlapped := r.path(fmt.Sprint("held", n)), r.path(fmt.Sprint("listed", n)), r.path(fmt.Sprint("overlapped", n))

				// a's backup stands still, with its lock, until b has its list of
				// snapshots. It is slow, so it cannot end before it is stopped. The
				// lock is there once a file has its name, an ID of 64 characters.
				r.script("a", night(n, tc.at), `[ "$1" = backup ] || exec restic "$@"
shift
restic backup --time "$at" --limit-upload 400 "$@" &
pid=$!
wait_for() { i=0; until ls $1 >/dev/null 2>&1 || [ $i -ge 600 ]; do sleep 0.05; i=$((i+1)); done; }
wait_for '`+r.path("repos/app/locks/"+strings.Repeat("?", 64))+`'
kill -STOP $pid
touch '`+held+`'
wait_for '`+listed+`'
[ -e '`+listed+`' ] && grep -q '^State:.T' /proc/$pid/status && touch '`+overlapped+`'
kill -CONT $pid
wait $pid
`)
				r.script("b", night(n, time.Second), `case "$*" in
backup*) shift; exec restic backup --time "$at" "$@";;
snapshots*|*--dry-run*) restic "$@"; code=$?; touch '`+listed+`'; exit $code;;
esac
exec restic "$@"
`)
				done := make(chan string, 1)
				go func() {
					defer close(done)
					done <- ended(r.backup("a", nil))
				}()
				for i := 0; i < 600; i++ {
					if _, err := os.Stat(held); err == nil {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
				b += ended(r.backup("b", nil))
				a += <-done
				if _, err := os.Stat(overlapped); err != nil {
					t.Fatalf("night %d: a's backup did not hold while b read its list, so this proves nothing: %v", n, err)
				}
			}
			if got := r.ofHosts(); len(got) != 2*nights {
				t.Errorf("%d of %d snapshots are left: %v", len(got), 2*nights, got)
			}
			if a != tc.a || b != tc.b {
				t.Errorf("a's runs ended %s and b's %s, want %s and %s", a, b, tc.a, tc.b)
			}
		})
	}
}

// Two hosts on one schedule start within a second, so their order is chance. When
// it swaps on night 2, each finds snapshots of the other older than its own.
func TestRealResticSwappedOrderKeepsEverySnapshot(t *testing.T) {
	r := newRealRepo(t)
	r.global = "daily=3"
	r.fromAnEarlierRelease()
	var got string
	for n, order := range []string{"ab", "ba", "ab"} {
		for i, host := range order {
			got += ended(r.backupAt(string(host), night(n+1, time.Duration(i)*9*time.Second)))
		}
	}
	if left := r.ofHosts(); len(left) != 6 {
		t.Errorf("%d of 6 snapshots are left: %v", len(left), left)
	}
	if want := "fhhFFF"; got != want {
		t.Errorf("the runs ended %s, want %s", got, want)
	}
}

// A rebuilt host runs without retention at first, and normally then. One that is
// up again two hours after the old host's last backup needs one run more.
func TestRealResticRebuiltHost(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first time.Time
		want  string
	}{
		{"a day after", night(3, 0), "hffff"},
		{"two hours after", night(2, 2*time.Hour), "hhfff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = "last=1"
			for n := 1; n <= 2; n++ {
				if got := ended(r.backupAt("a", night(n, 0))); got != "f" {
					t.Errorf("the old host's run %d ended %s, want f", n, got)
				}
			}
			r.wantSnapshots(1, "before the host was rebuilt")
			var got string
			for _, at := range []time.Time{tc.first, night(4, 0), night(5, 0), night(9, 0), night(11, 0)} {
				got += ended(r.backupAt("b", at))
				want := 1 // its own newest, and the old host's until that one has been silent for eight days
				if !strings.HasSuffix(got, "f") {
					want = 1 + len(got)
				} else if at.Before(night(10, 0)) {
					want = 2
				}
				if len(r.snapshots()) != want {
					t.Errorf("%d snapshots after the runs that ended %s, want %d", len(r.snapshots()), got, want)
				}
			}
			if got != tc.want {
				t.Errorf("the new host's runs ended %s, want %s", got, tc.want)
			}
		})
	}
}

// notOfHost lists the ids of the snapshots that do not have the tag of the host.
func (r *realRepo) notOfHost(host string) []string {
	r.t.Helper()
	var ids []string
	for _, s := range r.snapshots() {
		if !slices.Contains(s.Tags, "host_id=h_"+strings.Repeat(host, 8)) {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// A second host is set up beside one that backs up every night, and runs again
// before the first one does. No snapshot of the first may go, whatever the second
// one's policy says, and from the first one's next night on both fail. That holds
// too when the first one was upgraded only before its last night, so that the
// snapshots of all its other nights do not name a host.
func TestRealResticSecondHostInTheDaytime(t *testing.T) {
	const noon, minute = 12 * time.Hour, time.Minute
	for _, tc := range []struct {
		name, a, b string        // the hosts' policies
		rerun      time.Duration // how long after its last night a runs by hand, 0 for never
		runs       []time.Duration
		upgraded   bool // the first host, before its last night
		want       string
	}{
		{"twice at noon, one policy", "daily=7,weekly=4,monthly=6", "daily=7,weekly=4,monthly=6", 0, []time.Duration{noon, noon + 30*minute}, false, "hfFFF"},
		{"twice at noon, the second host keeps less", "daily=14", "last=3", 0, []time.Duration{noon, noon + 30*minute}, false, "hfFFF"},
		{"every hour, the second host keeps less", "daily=14", "daily=2", 0, []time.Duration{noon, noon + 60*minute, noon + 120*minute, noon + 180*minute}, false, "hfffFFF"},
		{"twice at noon, after a run by hand of the first", "last=14", "last=3", 5 * minute, []time.Duration{noon, noon + 30*minute}, false, "hfFFF"},
		{"after an upgrade, one policy", "daily=7,weekly=4,monthly=6", "daily=7,weekly=4,monthly=6", 0, []time.Duration{noon, noon + 30*minute}, true, "hfFFF"},
		{"after an upgrade, the second host keeps less", "daily=14", "last=3", 0, []time.Duration{noon, noon + 30*minute}, true, "hfFFF"},
		{"after an upgrade, every hour, the second host keeps less", "daily=14", "daily=2", 0, []time.Duration{noon, noon + 60*minute, noon + 120*minute, noon + 180*minute}, true, "hfffFFF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = tc.a
			var nights []time.Time
			for n := 1; n <= 9; n++ {
				nights = append(nights, night(n, 0))
			}
			r.filled(map[bool]string{false: "a", true: ""}[tc.upgraded], nights...)
			r.recorded("a")
			if got := ended(r.backupAt("a", night(10, 0))); got != "f" {
				t.Fatalf("a's run ended %s, want f", got)
			}
			if tc.rerun > 0 {
				if got := ended(r.backupAt("a", night(10, tc.rerun))); got != "f" {
					t.Fatalf("a's run by hand ended %s, want f", got)
				}
			}
			before := r.notOfHost("b")
			var got string
			run := func(host, policy string, at time.Time) {
				r.global = policy
				rec, err := r.backupAt(host, at)
				got += ended(rec, err)
				if host == "a" {
					before = append(before, *rec.SnapshotID)
				}
				if left := r.notOfHost("b"); !slices.Equal(left, before) {
					t.Fatalf("after the runs that ended %s, %d of a's %d snapshots are left: %v", got, len(left), len(before), left)
				}
			}
			for _, at := range tc.runs {
				run("b", tc.b, night(10, at))
			}
			run("a", tc.a, night(11, 0))
			run("b", tc.b, night(11, noon))
			run("a", tc.a, night(12, 0))
			if got != tc.want {
				t.Errorf("b's runs, a's next night, and one more run of each ended %s, want %s", got, tc.want)
			}
		})
	}
}

// Host a has backed up for nine nights with the last release. At noon host b runs
// for the first time, before host a has run since its upgrade, or beside a host a
// that is not upgraded. No snapshot has a host tag then, and b's policy keeps only
// three. None of a's may go. Once a is gone and overdue, all of them do.
func TestRealResticSecondHostBeforeTheFirstHasATag(t *testing.T) {
	const noon = 12 * time.Hour
	for _, tc := range []struct {
		name     string
		at       []time.Duration // b's runs, from night 9
		upgraded bool            // host a, before night 10
		want     string          // how b's runs end, then those after nights 10 and 11
	}{
		{"once, then the first host has its first run since the upgrade", []time.Duration{noon}, true, "fFF"},
		{"twice, then the first host has its first run since the upgrade", []time.Duration{noon, noon + time.Hour}, true, "ffFF"},
		{"once, and the first host stays on the last release", []time.Duration{noon}, false, "fff"},
		{"twice, and the first host stays on the last release", []time.Duration{noon, noon + time.Hour}, false, "ffff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			var nights []time.Time
			for n := 1; n <= 9; n++ {
				nights = append(nights, night(n, 0))
			}
			r.filled("", nights...)
			r.recorded("a")
			before := r.notOfHost("b")
			var got string
			run := func(at time.Time) {
				r.global = "last=3"
				rec, err := r.backupAt("b", at)
				got += ended(rec, err)
				if left := r.notOfHost("b"); !slices.Equal(left, before) {
					t.Fatalf("b's runs ended %s (%v), and %d of a's %d snapshots are left", got, err, len(left), len(before))
				}
			}
			for _, at := range tc.at {
				run(night(9, at))
			}
			for n := 10; n <= 11; n++ {
				if tc.upgraded {
					r.global = "daily=14"
					rec, _ := r.backupAt("a", night(n, 0))
					before = append(before, *rec.SnapshotID)
				} else {
					r.saved("", night(n, 0))
					before = r.notOfHost("b")
					if len(before) != n {
						t.Fatalf("%d snapshots without a tag, want %d", len(before), n)
					}
				}
				run(night(n, noon))
			}
			if got != tc.want {
				t.Errorf("b's runs ended %s, want %s", got, tc.want)
			}
			if tc.upgraded {
				return // b fails from now on, until a's tag is removed
			}
			// The newest one of a is among the last three once more.
			for n := 19; n <= 20; n++ {
				want := 20 - n
				if got := ended(r.backupAt("b", night(n, noon+time.Minute))); got != "f" || len(r.notOfHost("b")) != want {
					t.Errorf("b's run in night %d, when a was overdue, ended %s, and %d of a's snapshots are left, want f and %d", n, got, len(r.notOfHost("b")), want)
				}
			}
		})
	}
}

// The policy applies to the snapshots of a host that was rebuilt, once the old
// host has been silent for a week longer than usual, and to those that name no host from then on too. The new
// one warns no more than it did without that wait.
func TestRealResticRebuiltHostCleansUp(t *testing.T) {
	hours := func(from, to int) (at []time.Duration) {
		for h := from; h <= to; h++ {
			at = append(at, time.Duration(h)*time.Hour)
		}
		return at
	}
	for _, tc := range []struct {
		name, policy string
		old, new     []time.Duration
		upgraded     bool // the old host, before its last run
		want         string
		left         []int // of the old host's snapshots, after each run of the new one
	}{
		{"every hour, rebuilt in 40 minutes", "hourly=6", hours(0, 7), []time.Duration{460 * time.Minute, 520 * time.Minute, 580 * time.Minute, 175 * time.Hour, 177 * time.Hour, 197 * time.Hour, 199 * time.Hour},
			false, "hffffff", []int{6, 6, 6, 6, 1, 1, 0}}, // one is left after 177 hours, and a day counts for it
		{"every night, rebuilt at noon", "daily=3", []time.Duration{0, 24 * time.Hour, 48 * time.Hour, 72 * time.Hour}, []time.Duration{84 * time.Hour, 96 * time.Hour, 240 * time.Hour, 265 * time.Hour, 288 * time.Hour},
			false, "hffff", []int{3, 3, 3, 0, 0}},
		{"every night, upgraded before its last, rebuilt at noon", "daily=3", []time.Duration{0, 24 * time.Hour, 48 * time.Hour, 72 * time.Hour}, []time.Duration{84 * time.Hour, 96 * time.Hour, 240 * time.Hour, 265 * time.Hour, 288 * time.Hour},
			true, "hffff", []int{3, 3, 3, 0, 0}},
		{"every night before, every hour since noon", "daily=3", []time.Duration{0, 24 * time.Hour, 48 * time.Hour, 72 * time.Hour}, []time.Duration{84 * time.Hour, 85 * time.Hour, 107 * time.Hour, 265 * time.Hour, 289 * time.Hour, 313 * time.Hour},
			false, "hfffff", []int{3, 3, 3, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = tc.policy
			last := len(tc.old) - 1
			var before []time.Time
			for _, at := range tc.old[:last] {
				before = append(before, night(1, at))
			}
			r.filled(map[bool]string{false: "a", true: ""}[tc.upgraded], before...)
			r.recorded("a")
			if got := ended(r.backupAt("a", night(1, tc.old[last]))); got != "f" {
				t.Fatalf("the old host's run ended %s, want f", got)
			}
			var got string
			var left []int
			for _, at := range tc.new {
				got += ended(r.backupAt("b", night(1, at)))
				left = append(left, len(r.notOfHost("b")))
			}
			if got != tc.want {
				t.Errorf("the new host's runs ended %s, want %s", got, tc.want)
			}
			if !slices.Equal(left, tc.left) {
				t.Errorf("of the old host's snapshots %v were left, want %v", left, tc.left)
			}
		})
	}
}

// One host whose clock was ahead for one backup. The policies keep the snapshot
// from the future, and each later run still has its own when it ends.
func TestRealResticClockWasAhead(t *testing.T) {
	for _, tc := range []struct {
		policy string
		ahead  time.Duration
		left   []int
	}{
		{"last=1", 48 * time.Hour, []int{2, 2}},
		{"daily=7", 2 * time.Hour, []int{3, 3}}, // restic keeps the oldest too, while the policy is not full
	} {
		t.Run(tc.policy, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = tc.policy
			for _, at := range []time.Duration{0, tc.ahead} {
				if got := ended(r.backupAt("a", night(5, at))); got != "f" {
					t.Fatalf("a run ended %s, want f", got)
				}
			}
			var left []int
			for _, at := range []time.Duration{time.Hour, 90 * time.Minute} {
				rec, err := r.backupAt("a", night(5, at))
				if got := ended(rec, err); got != "f" {
					t.Errorf("a run after the clock was right again ended %s, want f", got)
				}
				all := r.snapshots()
				if !slices.ContainsFunc(all, func(s realSnapshot) bool { return s.ID == *rec.SnapshotID }) {
					t.Errorf("the run at %v said it was good, and its own snapshot, %s, is gone", at, *rec.SnapshotID)
				}
				left = append(left, len(all))
			}
			if !slices.Equal(left, tc.left) {
				t.Errorf("%v snapshots were left after each run, want %v", left, tc.left)
			}
		})
	}
}

// Host a backs up its files and two dumps every midnight. Host b stays on the last
// release and saves one dump into the same repository, every morning or right after
// that of a. When a is upgraded, its policy thins out a's own snapshots at once, the
// dumps by the size that restic gives them. None of b's may go.
func TestRealResticOldHostThatSavesOnlyADump(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    time.Duration // since midnight
	}{{"in the morning", 9 * time.Hour}, {"during the other host's run", 3 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			r.global = "last=3"
			const nights = 6
			var midnights []time.Time
			for n := 1; n <= nights; n++ {
				midnights = append(midnights, night(n, 0))
			}
			r.filled("", midnights...)
			r.recorded("a")
			for _, at := range midnights {
				r.dumped("db", "7 bytes", at.Add(time.Second))
				r.dumped("log", "8 bytes.", at.Add(2*time.Second))
				r.dumped("db", "a dump of b", at.Add(tc.b))
			}
			rec, err := r.backupAt("a", night(nights+1, 0))
			if got := ended(rec, err); got != "f" {
				t.Fatalf("a's first run after its upgrade ended %s (%v), want f", got, err)
			}
			got := map[string]int{}
			for _, s := range r.snapshots() {
				kind := strings.Join(s.Tags, " ")
				if s.Summary.Size == uint64(len("a dump of b")) {
					kind = "b"
				}
				got[kind]++
			}
			// Of the dumps called db, restic's newest three are two nights of a and b's,
			// or the other way round. The rest of a's go.
			want := map[string]int{"ballast service=app fs": 2, "ballast service=app fs host_id=h_aaaaaaaa": 1,
				"ballast service=app stream=db": 1, "ballast service=app stream=log": 3, "b": nights}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("left are %v, want %v", got, want)
			}
		})
	}
}

// The repository of an earlier release has snapshots that name no host. For the
// one host that uses it, the first runs after the upgrade are normal ones, in the
// same series, and the policy applies to the old snapshots too.
func TestRealResticFirstRunAfterAnUpgrade(t *testing.T) {
	r := newRealRepo(t)
	r.global = "last=3"
	r.fromAnEarlierRelease()
	old := r.snapshots()
	if len(old) != 5 {
		t.Fatalf("%d snapshots to begin with, want 5", len(old))
	}
	want := []string{old[2].ID, old[3].ID, old[4].ID}
	for run := 1; run <= 4; run++ {
		rec, err := r.backupAt("a", night(run, 0))
		if got := ended(rec, err); got != "f" {
			t.Fatalf("run %d ended %s, want f", run, got)
		}
		want = append(want[1:], *rec.SnapshotID)
		var got []string
		for _, s := range r.snapshots() {
			got = append(got, s.ID)
			if !reflect.DeepEqual(s.Paths, old[0].Paths) {
				t.Errorf("a snapshot of %v beside those of %v", s.Paths, old[0].Paths)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the snapshots left after run %d are %v, want the newest three, %v", run, got, want)
		}
	}
}

// lossyRestore is a restic whose restore loses a file.
type lossyRestore struct {
	*engine.Restic
	file string
}

func (e lossyRestore) Restore(ctx context.Context, req engine.RestoreRequest) error {
	if err := e.Restic.Restore(ctx, req); err != nil {
		return err
	}
	return os.Remove(filepath.Join(req.Target, e.file))
}

// verify is a files-mode verify of the newest snapshot, as a schedule or the
// command runs it. loses is a file the restore does not bring back, "" for none.
func (r *realRepo) verify(host, loses string) *record.Verify {
	r.t.Helper()
	spec, c, d := r.service(host, nil)
	repo, err := BuildRepo(spec, d.Config, d.Resolver)
	if err != nil {
		r.t.Fatal(err)
	}
	var eng verify.Engine = d.Engine.(*engine.Restic)
	if loses != "" {
		eng = lossyRestore{d.Engine.(*engine.Restic), loses}
	}
	v, err := verify.Run(context.Background(), spec, c, "latest", verify.Deps{Runtime: d.Runtime, Engine: eng, Repo: repo,
		StateDir: d.StateDir, HostID: d.HostID, HostRoots: d.Config.HostRoots, Trigger: "schedule"})
	if err != nil {
		r.t.Fatal(err)
	}
	line, _ := json.Marshal(v)
	r.t.Logf("verify %s", line)
	return v
}

// diskRuntime is an engine whose volumes are folders. tar fills them for real, and
// a probe finds them under the path of their mount.
type diskRuntime struct {
	*runtimetest.Runtime
	dir     string
	volumes map[string]string // folder by the path it is mounted at
}

func (d *diskRuntime) CreateContainer(ctx context.Context, spec runtime.ContainerSpec) (string, error) {
	for _, m := range spec.Mounts {
		d.volumes[m.Destination] = filepath.Join(d.dir, m.Volume)
		if err := os.MkdirAll(d.volumes[m.Destination], 0o755); err != nil {
			return "", err
		}
	}
	return d.Runtime.CreateContainer(ctx, spec)
}

func (d *diskRuntime) Exec(ctx context.Context, _ string, spec runtime.ExecSpec) (*runtime.ExecHandle, error) {
	script := spec.Cmd[2]
	for path, folder := range d.volumes {
		script = strings.ReplaceAll(script, path, folder)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Stdin = spec.Stdin
	out, err := cmd.Output()
	return &runtime.ExecHandle{Stdout: bytes.NewReader(out), Wait: func() (int, error) { return cmd.ProcessState.ExitCode(), err }}, nil
}

// verifyVolumes is a container-mode verify of the newest snapshot. It returns the
// files each volume had for the probe as well.
func (r *realRepo) verifyVolumes(host string) (*record.Verify, map[string]string) {
	r.t.Helper()
	spec, c, d := r.service(host, nil)
	repo, err := BuildRepo(spec, d.Config, d.Resolver)
	if err != nil {
		r.t.Fatal(err)
	}
	rt := &diskRuntime{Runtime: runtimetest.New(), dir: r.t.TempDir(), volumes: map[string]string{}}
	v, err := verify.Run(context.Background(), spec, c, "latest", verify.Deps{Runtime: rt, Engine: d.Engine.(*engine.Restic), Repo: repo,
		StateDir: d.StateDir, HostID: d.HostID, HostRoots: d.Config.HostRoots, Trigger: "schedule"})
	if err != nil {
		r.t.Fatal(err)
	}
	line, _ := json.Marshal(v)
	r.t.Logf("verify %s", line)
	if leaks := rt.Leaked(); len(leaks) != 0 {
		r.t.Errorf("leaked: %v", leaks)
	}
	files := map[string]string{}
	for path, folder := range rt.volumes {
		for name, body := range filesIn(r.t, folder) {
			files[path+name] = body
		}
	}
	return v, files
}

// wantManifests compares the host's manifests with those wanted, each named by the
// snapshot its run record has.
func (r *realRepo) wantManifests(host, when string, want ...string) {
	r.t.Helper()
	files, err := os.ReadDir(r.path("own/" + host + "/manifests/app"))
	if err != nil {
		r.t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		run, err := record.Read(r.path("own/"+host), "app", strings.TrimSuffix(f.Name(), ".json"))
		if err != nil {
			r.t.Fatal(err)
		}
		got = append(got, *run.SnapshotID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		r.t.Errorf("%s: the manifests are of the snapshots\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A month of nights with a policy of seven days. After each one there is a manifest
// for every snapshot that is left, and no other, and the restore test finds the one
// it needs.
func TestRealResticManifestsGoWithTheirSnapshot(t *testing.T) {
	r := newRealRepo(t)
	r.labels = map[string]string{"ballast.retention.daily": "7"}
	for n := 1; n <= 30; n++ {
		r.file("srv/app/f", fmt.Sprint("night ", n))
		if rec, err := r.backupAt("a", night(n, 3*time.Hour)); ended(rec, err) != "f" {
			t.Fatalf("night %d: %v", n, err)
		}
		snaps := r.snapshots()
		if len(snaps) != min(n, 7) {
			t.Fatalf("night %d: %d snapshots, want %d", n, len(snaps), min(n, 7))
		}
		ids := make([]string, len(snaps))
		for i, s := range snaps {
			ids[i] = s.ID
		}
		r.wantManifests("a", fmt.Sprint("night ", n), ids...)
	}
	if v := r.verify("a", ""); verdict(v) != "pass" {
		t.Errorf("the restore test says %s, want pass", verdict(v))
	}
	if runs, unread := record.RunsOf(r.path("own/a"), "app", "h_aaaaaaaa"); len(runs) != 30 || unread != 0 {
		t.Errorf("%d run records and %d unreadable, want 30 and 0", len(runs), unread)
	}
}

// "restic tag" and "restic rewrite" give a snapshot a new id. It is still the one its
// run saved, so its manifest stays until the snapshot goes.
func TestRealResticManifestOfARewrittenSnapshot(t *testing.T) {
	r := newRealRepo(t)
	r.labels = map[string]string{"ballast.retention.last": "1", "ballast.retention.keep-tags": "keep"}
	r.file("srv/app/g", "second")
	newest := func() string { snaps := r.snapshots(); return snaps[len(snaps)-1].ID }
	run := func() string {
		id := *r.passes("a", true, nil).SnapshotID
		time.Sleep(time.Second) // a record has whole seconds, and the next run is not in the same one
		return id
	}

	tagged := run()
	r.restic("tag", "--add", "keep", tagged)
	tagID := newest()
	taggedTwice := run()
	r.restic("tag", "--add", "keep", taggedTwice)
	r.restic("tag", "--add", "more", newest())
	rewritten := run()
	r.restic("tag", "--add", "keep", rewritten)
	r.restic("rewrite", "--forget", "--exclude", "g", newest())
	plain := run()
	last := run()
	for _, s := range r.snapshots() {
		if slices.Contains([]string{tagged, taggedTwice, rewritten, plain}, s.ID) {
			t.Fatalf("snapshot %s still has the id its run gave it, or was kept", s.ID)
		}
	}
	r.wantSnapshots(4, "after five runs")
	r.wantManifests("a", "after five runs", tagged, taggedTwice, rewritten, last)

	r.restic("tag", "--remove", "keep", tagID)
	latest := run()
	r.wantSnapshots(3, "after six runs")
	r.wantManifests("a", "after six runs", taggedTwice, rewritten, latest)
}

// verdict is the result of a verify and its reason code, if there is one.
func verdict(v *record.Verify) string {
	if v.ReasonCode == nil {
		return v.Result
	}
	return v.Result + " " + *v.ReasonCode
}

// A backup and then a files-mode verify of it. A good backup passes, whatever is
// excluded and however its files are named, and one that comes back without a
// file does not, excludes or none.
func TestRealResticFilesVerify(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		files   map[string]string
		after   string // a file that appears as soon as the snapshot is saved
		loses   string
		want    string
		checked uint64
	}{
		{name: "one file", want: "pass", checked: 1},
		{name: "one file, lost", loses: "f", want: "fail manifest_mismatch", checked: 1},
		{name: "an excluded file", labels: map[string]string{"exclude": "*.log"}, files: map[string]string{"x.log": "l"}, want: "pass", checked: 1},
		{name: "an excluded folder", labels: map[string]string{"exclude": "trash,!trash/keep"},
			files: map[string]string{"trash/x": "x", "trash/keep": "x"}, want: "pass", checked: 1},
		{name: "an excluded file, and another is lost", labels: map[string]string{"exclude": "*.log"},
			files: map[string]string{"x.log": "l", "g": "g"}, loses: "g", want: "fail manifest_mismatch", checked: 2},
		{name: "an excluded file, and another that the snapshot does not have", labels: map[string]string{"exclude": "*.log"},
			files: map[string]string{"x.log": "l"}, after: "late", want: "fail manifest_mismatch", checked: 2},
		{name: "an exclude, and a file that the snapshot does not have", labels: map[string]string{"exclude": "*.log"},
			after: "late", want: "fail manifest_mismatch", checked: 2},
		{name: "a cache folder", files: map[string]string{"cache/CACHEDIR.TAG": "Signature: 8a477f597d28d172789f06886806bc55", "cache/big": "b"}, want: "pass", checked: 2},
		{name: "a cache folder that is not excluded", labels: map[string]string{"exclude-caches": "false"},
			files: map[string]string{"cache/CACHEDIR.TAG": "Signature: 8a477f597d28d172789f06886806bc55", "cache/big": "b"}, want: "pass", checked: 3},
		{name: "nothing but excluded files", labels: map[string]string{"exclude": "f"}, want: "inconclusive other"},
		{name: "a Latin-1 name", files: map[string]string{"caf\xe9.txt": "x"}, want: "pass", checked: 2},
		{name: "a Latin-1 name, lost", files: map[string]string{"caf\xe9.txt": "x"}, loses: "caf\xe9.txt", want: "fail manifest_mismatch", checked: 2},
		{name: "a Latin-1 name, excluded", labels: map[string]string{"exclude": "caf*"}, files: map[string]string{"caf\xe9.txt": "x"}, want: "pass", checked: 1},
		{name: "Latin-1 names that read the same, one excluded", labels: map[string]string{"exclude": "caf\xe9*"},
			files: map[string]string{"caf\xe9": "x", "caf\xe8": "x"}, want: "inconclusive other"},
		{name: "expect behind 5000 bytes", labels: map[string]string{"verify.probe": `head -c 5000 /dev/zero | tr '\\0' x; echo ALLGOOD`, "verify.expect": "ALLGOOD"}, want: "pass", checked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRealRepo(t)
			for k, v := range tc.labels {
				r.labels["ballast."+k] = v
			}
			for name, body := range tc.files {
				r.file("srv/app/"+name, body)
			}
			if tc.after != "" {
				r.script("a", time.Now(), `restic "$@"
code=$?
[ "$1" != backup ] || echo x >'`+r.path("srv/app/"+tc.after)+`'
exit $code
`)
			}
			r.passes("a", true, nil)
			loses := ""
			if tc.loses != "" {
				loses = r.path("srv/app/" + tc.loses)
			}
			v := r.verify("a", loses)
			if got := verdict(v); got != tc.want {
				t.Errorf("verify = %s, want %s", got, tc.want)
			}
			if v.Checked["files"] != tc.checked {
				t.Errorf("checked %v, want %d files", v.Checked, tc.checked)
			}
			if paths := r.snapshots()[0].Paths; !slices.Equal(v.Restored.Items, paths) || !slices.Equal(paths, []string{r.path("srv/app")}) {
				t.Errorf("restored items %v, want the paths of the snapshot, %v", v.Restored.Items, paths)
			}
		})
	}
}

// When the snapshot cannot be listed after the backup, nobody knows what the
// excludes kept out. The backup is good, and its verify has nothing to go by.
func TestRealResticExcludesWithoutAListing(t *testing.T) {
	r := newRealRepo(t)
	r.labels["ballast.exclude"] = "*.log"
	r.file("srv/app/x.log", "l")
	r.script("a", time.Now(), `[ "$1" != ls ] || { echo "Fatal: no connection" >&2; exit 1; }
exec restic "$@"
`)
	if rec := r.passes("a", true, nil); rec.Manifest != nil {
		t.Errorf("manifest = %+v, want none", rec.Manifest)
	}
	if got := verdict(r.verify("a", "")); got != "inconclusive other" {
		t.Errorf("verify = %s, want inconclusive other", got)
	}
}

// A "current" link that has moved since the backup. The verify looks for the
// folder the snapshot has, not for the one the link leads to now.
func TestRealResticVerifyAfterTheLinkMoved(t *testing.T) {
	r := newRealRepo(t)
	r.file("disk/v1/f", "one")
	r.file("disk/v2/f", "two")
	link := func(to string) {
		_ = os.Remove(r.path("srv/current"))
		if err := os.Symlink(to, r.path("srv/current")); err != nil {
			t.Fatal(err)
		}
	}
	link("/mnt/disk/v1")
	r.mounts = append(r.mounts, runtime.Mount{Type: runtime.MountBind, Source: "/srv/current", Destination: "/release"})
	r.passes("a", true, nil)
	link("/mnt/disk/v2")

	v := r.verify("a", "")
	want := []string{r.path("srv/app"), r.path("disk/v1")}
	if verdict(v) != "pass" || !slices.Equal(v.Restored.Items, want) {
		t.Errorf("verify = %s of %v, want a pass of %v", verdict(v), v.Restored.Items, want)
	}
	for _, include := range []string{"include", "include-newest"} {
		r.labels = map[string]string{"ballast.verify." + include: "/release/f"}
		v = r.verify("a", "")
		if want := []string{r.path("disk/v1/f")}; verdict(v) != "pass" || !slices.Equal(v.Restored.Items, want) {
			t.Errorf("%s: verify = %s of %v, want a pass of %v", include, verdict(v), v.Restored.Items, want)
		}
		if got := verdict(r.verify("a", r.path("disk/v1/f"))); got != "fail manifest_mismatch" {
			t.Errorf("%s, lost: verify = %s, want a fail", include, got)
		}
	}
}

// Earlier releases saved a link and not the data behind it. No verify of such a
// snapshot is a pass.
func TestRealResticVerifyOfAnEarlierRelease(t *testing.T) {
	r := newRealRepo(t)
	r.file("disk/v1/f", "one")
	if err := os.Symlink("/mnt/disk/v1", r.path("srv/current")); err != nil {
		t.Fatal(err)
	}
	r.mounts[0].Source = "/srv/current"
	if err := os.MkdirAll(r.path("repos"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.restic("init")
	r.restic("backup", "--host", "app", "--tag", "fs", r.path("srv/current"))
	for _, include := range []string{"", "/data/f"} {
		if include != "" {
			r.labels["ballast.verify.include"] = include
		}
		if v := r.verify("a", ""); verdict(v) != "inconclusive other" || len(v.Restored.Items) != 0 && !slices.Equal(v.Restored.Items, []string{r.path("srv/current")}) {
			t.Errorf("include %q: verify = %s of %v, want inconclusive, and the link itself", include, verdict(v), v.Restored.Items)
		}
	}
}

// A container-mode verify of a service that has two volumes, one of them behind a
// symlink, and a dump that is saved after them. It boots on the files the backup
// saved, and never on less.
func TestRealResticContainerVerify(t *testing.T) {
	r := newRealRepo(t)
	r.file("srv/app/sub/g", "second")
	r.file("disk/v1/m", "one")
	r.file("disk/v2/m", "two")
	link := func(to string) {
		_ = os.Remove(r.path("srv/media"))
		if err := os.Symlink(to, r.path("srv/media")); err != nil {
			t.Fatal(err)
		}
	}
	link("/mnt/disk/v1")
	r.mounts = []runtime.Mount{
		{Type: runtime.MountVolume, Name: "app", Source: "/srv/app", Destination: "/data"},
		{Type: runtime.MountVolume, Name: "media", Source: "/srv/media", Destination: "/media"},
	}
	r.labels = map[string]string{"ballast.verify.mode": "container", "ballast.verify.image": "app:1", "ballast.verify.probe": "cat /data/f /media/m",
		"ballast.verify.expect": "firstone", "ballast.stream.db.command": "dump-db", "ballast.stream.db.filename": "db.sql"}
	rec := r.passes("a", true, map[string]string{"dump-db": "rows"})
	link("/mnt/disk/v2")

	v, files := r.verifyVolumes("a")
	want := map[string]string{"/data/f": "first", "/data/sub/g": "second", "/media/m": "one"}
	if verdict(v) != "pass" || *v.SnapshotID != *rec.SnapshotID || v.Checked["files"] != 3 || !reflect.DeepEqual(files, want) {
		t.Errorf("verify = %s of %s with %v, the volumes had %v; want a pass of %s with 3 files, %v", verdict(v), *v.SnapshotID, v.Checked, files, *rec.SnapshotID, want)
	}

	// The probe would pass on any volumes from here on.
	r.labels["ballast.verify.probe"], r.labels["ballast.verify.expect"] = "true", ""
	r.mounts = append(r.mounts, runtime.Mount{Type: runtime.MountVolume, Name: "new", Source: "/srv/new", Destination: "/new"})
	if err := os.MkdirAll(r.path("srv/new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.verifyVolumes("a"); verdict(v) != "inconclusive other" || !strings.Contains(*v.Reason, "volume new for /new is not in snapshot") {
		t.Errorf("a volume added since the backup: verify = %s %v, want inconclusive, and its name", verdict(v), v.Reason)
	}
	r.passes("a", true, map[string]string{"dump-db": "rows"})
	if v, _ := r.verifyVolumes("a"); verdict(v) != "pass" || v.Checked["files"] != 3 {
		t.Errorf("an empty volume that was saved: verify = %s of %v, want a pass of 3 files", verdict(v), v.Checked)
	}
	r.labels["ballast.volumes"] = "app,new"
	if v, _ := r.verifyVolumes("a"); verdict(v) != "inconclusive other" || !strings.Contains(*v.Reason, "volume media for /media is not backed up") {
		t.Errorf("a volume that ballast.volumes does not list: verify = %s %v, want inconclusive, and its name", verdict(v), v.Reason)
	}
	r.labels["ballast.volumes.exclude"] = "media"
	want = map[string]string{"/data/f": "first", "/data/sub/g": "second"}
	if v, files := r.verifyVolumes("a"); verdict(v) != "pass" || !slices.Equal(v.Restored.Items, []string{"/data", "/new"}) ||
		!strings.Contains(v.Dataset, "empty in this test: /media") || !reflect.DeepEqual(files, want) {
		t.Errorf("a volume left out by name: verify = %s of %v, %q, the volumes had %v; want a pass on the others with %v", verdict(v), v.Restored.Items, v.Dataset, files, want)
	}

	// An earlier release saved the link and not the data.
	r.labels["ballast.volumes"], r.labels["ballast.volumes.exclude"] = "app,media", ""
	r.mounts = r.mounts[:2]
	r.restic("backup", "--host", "app", "--tag", "ballast,fs", r.path("srv/app"), r.path("srv/media"))
	if v, _ := r.verifyVolumes("a"); verdict(v) != "inconclusive other" || !strings.Contains(*v.Reason, "a symlink at "+r.path("srv/media")) {
		t.Errorf("a snapshot of an earlier release: verify = %s %v, want inconclusive, and the link", verdict(v), v.Reason)
	}
}
