// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode"

	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// scriptRestic writes a shell script standing in for the restic binary. The
// script appends one line of argv to calls.txt each time it runs, then runs
// body. It returns the binary path and a func that reads the calls so far.
func scriptRestic(t *testing.T, body string) (bin string, calls func() []string) {
	t.Helper()
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.txt")
	bin = filepath.Join(dir, "restic")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + callsFile + "'\n" + body + "\n"
	testscript.Write(t, bin, script)
	return bin, func() []string {
		b, err := os.ReadFile(callsFile)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			t.Fatal(err)
		}
		return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
}

func equalLines(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// A repository that stays locked gets exactly one plain unlock and one retry
// that waits for the lock, then the locked error comes back.
func TestRunLockedUnlocksOnceThenRetriesWithWait(t *testing.T) {
	bin, calls := scriptRestic(t, `case "$1" in unlock) exit 0;; esac
echo "unable to create lock in backend: repository is already locked" >&2
exit 11`)
	_, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Snapshots error = %v, want ErrLocked", err)
	}
	want := []string{"snapshots --json", "unlock", "snapshots --retry-lock 2m --json"}
	if got := calls(); !equalLines(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	for _, c := range calls() {
		if strings.Contains(c, "--remove-all") {
			t.Errorf("call %q removes every lock, which would take a live one", c)
		}
	}
}

// The retry that follows an unlock can succeed, and the command's output is
// what comes back.
func TestRunLockedThenFreeSucceeds(t *testing.T) {
	bin, calls := scriptRestic(t, `case "$1" in unlock) exit 0;; esac
if [ "$(wc -l < "$(dirname "$0")/calls.txt")" -le 1 ]; then exit 11; fi
echo '[]'`)
	snaps, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
	if err != nil {
		t.Fatalf("Snapshots error = %v, want nil after the retry", err)
	}
	if len(snaps) != 0 {
		t.Fatalf("snapshots = %v, want none", snaps)
	}
	if got, want := len(calls()), 3; got != want {
		t.Fatalf("%d calls, want %d: %q", got, want, calls())
	}
}

// A failed unlock is not a reason to skip the retry.
func TestRunLockedUnlockFailureStillRetries(t *testing.T) {
	bin, calls := scriptRestic(t, `case "$1" in unlock) echo "unlock broke" >&2; exit 1;; esac
exit 11`)
	err := NewRestic(bin).Prune(context.Background(), testRepo())
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Prune error = %v, want ErrLocked", err)
	}
	want := []string{"prune", "unlock", "prune --retry-lock 2m"}
	if got := calls(); !equalLines(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// A stdin backup is never run twice, because its dump is already partly read.
// It waits for the lock on its one attempt.
func TestStdinBackupNeverRetried(t *testing.T) {
	bin, calls := scriptRestic(t, `cat >/dev/null
exit 11`)
	_, err := NewRestic(bin).Backup(context.Background(), BackupRequest{
		Repo:          testRepo(),
		Host:          "svc",
		Stdin:         strings.NewReader("dump"),
		StdinFilename: "db.sql",
	})
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Backup error = %v, want ErrLocked", err)
	}
	want := []string{"backup --retry-lock 2m --json --host svc --stdin --stdin-filename db.sql"}
	if got := calls(); !equalLines(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// A restic that fails while its dump sits silent ends the backup at once, with
// restic's own error. The dump's Read is still blocked at that point.
func TestStdinBackupEndsWithItsChild(t *testing.T) {
	bin, _ := scriptRestic(t, `echo "Fatal: no space left on device" >&2
exit 1`)
	silent, stop := io.Pipe()
	defer stop.Close()
	done := make(chan error, 1)
	go func() {
		_, err := NewRestic(bin).Backup(context.Background(), BackupRequest{Repo: testRepo(), Stdin: silent})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no space left on device") {
			t.Fatalf("Backup error = %v, want restic's text", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Backup had not returned 5s after restic exited")
	}
}

// restic's exit 0 is a good backup only when restic had the whole dump: one
// that failed on the way, or that restic did not read to its end, is an error,
// and the snapshot id still comes back so the caller can delete it.
func TestStdinBackupNeedsTheWholeDump(t *testing.T) {
	const summary = `echo '{"message_type":"summary","snapshot_id":"abc123"}'`
	broken := errors.New("dump failed")
	silent, stop := io.Pipe()
	defer stop.Close()
	for name, tc := range map[string]struct {
		body  string
		stdin io.Reader
		ok    bool
	}{
		"whole dump":           {"cat >/dev/null; " + summary, strings.NewReader("dump"), true},
		"the dump failed":      {"cat >/dev/null; " + summary, io.MultiReader(strings.NewReader("du"), iotest.ErrReader(broken)), false},
		"restic stopped early": {summary, silent, false},
	} {
		t.Run(name, func(t *testing.T) {
			bin, _ := scriptRestic(t, tc.body)
			res, err := NewRestic(bin).Backup(context.Background(), BackupRequest{Repo: testRepo(), Stdin: tc.stdin})
			if (err == nil) != tc.ok {
				t.Errorf("Backup error = %v, want success: %v", err, tc.ok)
			}
			if name == "the dump failed" && !errors.Is(err, broken) {
				t.Errorf("Backup error = %v, want one that wraps the dump's", err)
			}
			if res.SnapshotID != "abc123" {
				t.Errorf("snapshot id = %q, want abc123", res.SnapshotID)
			}
		})
	}
}

// A command that finds no lock runs once with the argv it always had.
func TestRunNoLockKeepsArgv(t *testing.T) {
	bin, calls := scriptRestic(t, `echo '[{"keep":[],"remove":null}]'`)
	r := NewRestic(bin)
	ctx := context.Background()
	if _, err := r.Snapshots(ctx, testRepo()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PlanForget(ctx, testRepo(), RetentionPolicy{Last: 3, KeepTags: []string{"keep"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteSnapshots(ctx, testRepo(), "abc", "def"); err != nil {
		t.Fatal(err)
	}
	if err := r.Prune(ctx, testRepo()); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(ctx, testRepo(), true); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(ctx, RestoreRequest{Repo: testRepo(), SnapshotID: "abc", Target: "/t", Include: []string{"/a"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"snapshots --json",
		"forget --dry-run --no-lock --json --keep-last 3 --keep-tag keep",
		"forget abc def",
		"prune",
		"check --read-data",
		"restore abc --target /t --include /a",
	}
	if got := calls(); !equalLines(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// A plan is only what restic said in full. Anything else is an error, and never
// a plan that is short of some snapshots.
func TestPlanForgetReadsOnlyAWholeAnswer(t *testing.T) {
	const whole = `[{"tags":null,"host":"app","paths":["/d"],"keep":[{"time":"2026-01-03T00:00:03Z","paths":["/d"],"hostname":"app","tags":["ballast","fs"],"id":"8c4f","short_id":"8c","summary":{"files_new":1,"total_bytes_processed":7}}],"remove":[{"time":"2026-01-02T00:00:02Z","id":"b178"}],"reasons":[]},` +
		`{"host":"app","paths":["/db"],"keep":[{"time":"2026-01-01T00:00:01Z","id":"4ed8"}],"remove":null}]`
	bin, _ := scriptRestic(t, "echo '"+whole+"'")
	plan, err := NewRestic(bin).PlanForget(context.Background(), testRepo(), RetentionPolicy{Last: 1})
	if err != nil {
		t.Fatalf("PlanForget: %v", err)
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, d, 0, time.UTC) }
	want := ForgetPlan{
		Keep: []Snapshot{
			{ID: "8c4f", Time: day(3), Host: "app", Hostname: "app", Tags: []string{"ballast", "fs"}, Paths: []string{"/d"}, Bytes: 7},
			{ID: "4ed8", Time: day(1)}},
		Remove: []Snapshot{{ID: "b178", Time: day(2)}},
	}
	if !reflect.DeepEqual(plan, want) {
		t.Errorf("plan = %+v, want %+v", plan, want)
	}

	for name, body := range map[string]string{
		"nothing, as for a repository without snapshots": "true",
		"text":                  "echo 'would remove 3 snapshots'",
		"cut off":               "printf '%s' '" + whole[:len(whole)-2] + "'",
		"text after the answer": "echo '" + whole + "'; echo done",
		"another shape":         "echo '{\"keep\":[]}'",
		"a failure after it":    "echo '" + whole + "'; exit 1",
	} {
		bin, _ := scriptRestic(t, body)
		if plan, err := NewRestic(bin).PlanForget(context.Background(), testRepo(), RetentionPolicy{Last: 1}); err == nil || plan.Keep != nil || plan.Remove != nil {
			t.Errorf("%s: PlanForget = %+v, %v, want an error and no plan", name, plan, err)
		}
	}
}

// restic deletes nothing when one of the IDs is gone. Those that are left are
// tried again without it, and an error of any other kind comes back as it is.
func TestDeleteSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, forget, list string
		ids, want          []string
		fails              string
	}{
		{name: "all there", forget: "exit 0", ids: []string{"aa", "bb"}, want: []string{"forget aa bb"}},
		{name: "one gone", forget: `case "$*" in *aa*) exit 1;; esac`, list: "bb11 cc", ids: []string{"aa", "bb", "cc"},
			want: []string{"forget aa bb cc", "snapshots --json", "forget bb cc"}},
		{name: "all gone", forget: "exit 1", list: "dd", ids: []string{"aa", "bb"}, want: []string{"forget aa bb", "snapshots --json"}},
		{name: "none gone", forget: "echo broken >&2; exit 1", list: "aa bb", ids: []string{"aa", "bb"},
			want: []string{"forget aa bb", "snapshots --json"}, fails: "restic forget (2 snapshots): exit 1: broken"},
		{name: "one gone, then broken", forget: "echo broken >&2; exit 1", list: "bb", ids: []string{"aa", "bb"},
			want: []string{"forget aa bb", "snapshots --json", "forget bb", "snapshots --json"}, fails: "restic forget bb: exit 1: broken"},
		{name: "no list", forget: "echo broken >&2; exit 1", list: "-", ids: []string{"aa"},
			want: []string{"forget aa", "snapshots --json"}, fails: "broken"},
		{name: "locked", forget: "exit 11", list: "bb", ids: []string{"aa"},
			want: []string{"forget aa", "unlock", "forget --retry-lock 2m aa"}, fails: "exit 11"},
		{name: "no id", fails: "empty"},
		{name: "an empty id", ids: []string{"aa", ""}, fails: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var list []map[string]string
			for _, id := range strings.Fields(tc.list) {
				list = append(list, map[string]string{"id": id})
			}
			out, _ := json.Marshal(list)
			if tc.list == "-" {
				out = []byte("not a list")
			}
			bin, calls := scriptRestic(t, "case \"$1\" in\nforget) "+tc.forget+";;\nsnapshots) echo '"+string(out)+"';;\nesac")
			err := NewRestic(bin).DeleteSnapshots(context.Background(), testRepo(), tc.ids...)
			if tc.fails == "" && err != nil || tc.fails != "" && (err == nil || !strings.Contains(err.Error(), tc.fails)) {
				t.Errorf("DeleteSnapshots = %v, want an error with %q", err, tc.fails)
			}
			if got := calls(); !equalLines(got, tc.want) {
				t.Errorf("calls = %q, want %q", got, tc.want)
			}
		})
	}
}

// A command line has an end, and a repository whose snapshots were kept for a
// year can hold more than fit on one. They go in groups, and a group with one that
// is gone is tried again by itself.
func TestDeleteManySnapshots(t *testing.T) {
	const many = 30_500
	ids := make([]string, many)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i)
	}
	// The snapshot in the middle is gone, and the stand-in answers as restic does.
	gone := ids[1500]
	there, err := json.Marshal([]map[string]string{{"id": ids[1000]}, {"id": ids[1999]}})
	if err != nil {
		t.Fatal(err)
	}
	bin, calls := scriptRestic(t, "case \"$1 $*\" in\nforget*"+gone+"*) exit 1;;\nsnapshots*) echo '"+string(there)+"';;\nesac")
	if err := NewRestic(bin).DeleteSnapshots(context.Background(), testRepo(), ids...); err != nil {
		t.Fatalf("DeleteSnapshots of %d: %v", many, err)
	}
	var deletes []string
	lists := 0
	deleted := map[string]bool{}
	for _, call := range calls() {
		args := strings.Fields(call)
		if args[0] == "snapshots" {
			lists++
			continue
		}
		deletes = append(deletes, fmt.Sprint(args[0], " ", len(args)-1))
		if !slices.Contains(args, gone) {
			for _, id := range args[1:] {
				deleted[id] = true
			}
		}
	}
	// Of the second group the list has two left. The others go once each.
	want := []string{"forget 1000", "forget 1000", "forget 2"}
	for range 28 {
		want = append(want, "forget 1000")
	}
	want = append(want, "forget 500")
	if !slices.Equal(deletes, want) || lists != 1 {
		t.Errorf("the deletes were %v and %d lists, want %v and one list", deletes, lists, want)
	}
	if got := len(deleted); got != many-998 {
		t.Errorf("%d snapshots deleted, want %d", got, many-998)
	}

	// An error of a later group is returned, and no group after it is tried.
	bin, calls = scriptRestic(t, "case \"$1 $*\" in\nforget*"+gone+"*) echo broken >&2; exit 1;;\nsnapshots*) echo '[{\"id\":\""+gone+"\"}]';;\nesac")
	if err := NewRestic(bin).DeleteSnapshots(context.Background(), testRepo(), ids...); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("DeleteSnapshots = %v, want the error of restic", err)
	}
	if got := calls(); len(got) != 5 {
		t.Errorf("%d calls, want the first group, and then a delete and a list, twice", len(got))
	}
}

// The exit codes restic documents for the three repository states match the
// sentinels, and only those.
// A restic that hangs on its version costs a record 10 seconds and the version,
// and the next record asks again. Once there is an answer it is kept.
func TestVersionOfAHungRestic(t *testing.T) {
	bin, calls := scriptRestic(t, `[ -e "$0.ok" ] || sleep 60
echo "restic 0.20.0 compiled with go1.26 on linux/amd64"
`)
	r := NewRestic(bin)
	start := time.Now()
	if got := VersionOf(r); got != "unknown" {
		t.Errorf("version of a hung restic = %q, want unknown", got)
	}
	if took := time.Since(start); took < versionTimeout || took > versionTimeout+5*time.Second {
		t.Errorf("it took %v, want about %v", took, versionTimeout)
	}
	if err := os.WriteFile(bin+".ok", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := VersionOf(r); got != "0.20.0" {
			t.Errorf("version = %q, want 0.20.0", got)
		}
	}
	if n := len(calls()); n != 2 {
		t.Errorf("restic was asked %d times, want 2", n)
	}
	if got := VersionOf(struct{}{}); got != "unknown" {
		t.Errorf("version of an engine that has none = %q, want unknown", got)
	}
}

func TestResticErrorSentinels(t *testing.T) {
	cases := []struct {
		code int
		want error
	}{{10, ErrNoRepository}, {11, ErrLocked}, {12, ErrWrongPassword}}
	all := []error{ErrNoRepository, ErrLocked, ErrWrongPassword}
	for _, tc := range cases {
		// Exit 11 also triggers the unlock and retry, which exit the same way.
		bin, _ := scriptRestic(t, "exit "+strconv.Itoa(tc.code))
		_, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
		for _, s := range all {
			if got := errors.Is(err, s); got != (s == tc.want) {
				t.Errorf("exit %d: errors.Is(err, %v) = %v", tc.code, s, got)
			}
		}
	}
	bin, _ := scriptRestic(t, "exit 1")
	_, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
	for _, s := range all {
		if errors.Is(err, s) {
			t.Errorf("exit 1 matches %v", s)
		}
	}
}

// A cancelled command gets SIGTERM, which lets restic remove its lock, and
// the error says the context ended.
func TestRunCancelSendsTermAndReportsContext(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "term")
	bin, _ := scriptRestic(t, `trap 'echo got-term > '"'`+marker+`'"'; kill $pid; exit 130' TERM
sleep 30 &
pid=$!
wait`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := NewRestic(bin).Snapshots(ctx, testRepo())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %v to stop", d)
	}
	if b, _ := os.ReadFile(marker); !strings.Contains(string(b), "got-term") {
		t.Fatalf("the child never saw SIGTERM")
	}
}

func TestRunDeadlineReportsContext(t *testing.T) {
	bin, _ := scriptRestic(t, `trap 'kill $pid; exit 130' TERM
sleep 30 &
pid=$!
wait`)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := NewRestic(bin).Snapshots(ctx, testRepo())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

// A child that ignores SIGTERM is killed after the grace period, and a
// cancelled command does not unlock or retry.
func TestRunCancelKillsAChildThatIgnoresTerm(t *testing.T) {
	old := termGrace
	termGrace = 300 * time.Millisecond
	defer func() { termGrace = old }()

	bin, calls := scriptRestic(t, `trap '' TERM
sleep 30 &
wait`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := NewRestic(bin).Prune(ctx, testRepo())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %v to stop a child that ignores SIGTERM", d)
	}
	if got := calls(); len(got) != 1 {
		t.Fatalf("calls = %q, want the one prune", got)
	}
}

// Only restic's exit 10 means the repository is not there to be initialized.
// A 403 comes back with restic's own text and starts neither the guard nor
// init.
func TestEnsureRepoAccessErrorDoesNotInit(t *testing.T) {
	bin, calls := scriptRestic(t, `echo "Fatal: unable to open config file: Stat: 403 Forbidden" >&2
exit 1`)
	guarded := false
	repo := testRepo()
	repo.GuardInit = func() error { guarded = true; return nil }
	err := NewRestic(bin).EnsureRepo(context.Background(), repo)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("EnsureRepo error = %v, want one holding 403", err)
	}
	if guarded {
		t.Error("GuardInit ran for an access error")
	}
	if got := calls(); !equalLines(got, []string{"cat config"}) {
		t.Fatalf("calls = %q, want only cat config", got)
	}
}

func TestEnsureRepoNoRepositoryInitializes(t *testing.T) {
	bin, calls := scriptRestic(t, `case "$1" in init) exit 0;; esac
echo "Fatal: repository does not exist" >&2
exit 10`)
	guarded := false
	repo := testRepo()
	repo.GuardInit = func() error { guarded = true; return nil }
	if err := NewRestic(bin).EnsureRepo(context.Background(), repo); err != nil {
		t.Fatalf("EnsureRepo error = %v", err)
	}
	if !guarded {
		t.Error("GuardInit did not run on the would-init path")
	}
	if got := calls(); !equalLines(got, []string{"cat config", "init"}) {
		t.Fatalf("calls = %q", got)
	}
}

// When the guard refuses, its error is kept and restic's own text rides along.
func TestEnsureRepoGuardRefusalCarriesResticText(t *testing.T) {
	bin, calls := scriptRestic(t, `echo "Fatal: repository does not exist: unable to open config file" >&2
exit 10`)
	refusal := errors.New("refusing to re-initialize")
	repo := testRepo()
	repo.GuardInit = func() error { return refusal }
	err := NewRestic(bin).EnsureRepo(context.Background(), repo)
	if !errors.Is(err, refusal) {
		t.Fatalf("EnsureRepo error = %v, want the guard's refusal", err)
	}
	if !strings.Contains(err.Error(), "unable to open config file") {
		t.Errorf("error %q does not carry restic's text", err)
	}
	if got := calls(); !equalLines(got, []string{"cat config"}) {
		t.Fatalf("calls = %q, want no init", got)
	}
}

// A wrong password is not an uninitialized repository either.
func TestEnsureRepoWrongPasswordDoesNotInit(t *testing.T) {
	bin, calls := scriptRestic(t, `echo "Fatal: wrong password or no key found" >&2
exit 12`)
	err := NewRestic(bin).EnsureRepo(context.Background(), testRepo())
	if !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("EnsureRepo error = %v, want ErrWrongPassword", err)
	}
	if got := calls(); !equalLines(got, []string{"cat config"}) {
		t.Fatalf("calls = %q", got)
	}
}

// restic repeats the repository URL in some of its errors. What gets into the
// error has no user and password in it, and a URL that is not valid is left out.
// The texts about one that is not valid are restic 0.20.0's own.
func TestErrorHidesURLCredentials(t *testing.T) {
	for _, tc := range []struct{ stderr, want string }{
		{"unable to open repository at rest:https://backup:hunter2@rest.example.invalid:8000/app/: 403 Forbidden",
			"unable to open repository at rest:https://***@rest.example.invalid:8000/app/: 403 Forbidden"},
		{"unable to open repository at sftp://backup:it'shunter2@host.example.invalid//srv/repo: no route to host",
			"unable to open repository at sftp://***@host.example.invalid//srv/repo: no route to host"},
		{"Get https://backup:hun/ter2@rest.example.invalid/: refused",
			"Get https://***@rest.example.invalid/: refused"},
		{"Get https://backup:hunt@er2@rest.example.invalid/: bad",
			"Get https://***@rest.example.invalid/: bad"},
		{"Get https://rest.example.invalid/app: no such host, mail ops@example.invalid",
			"Get https://rest.example.invalid/app: no such host, mail ops@example.invalid"},
		{`manifest: parse "/var/lib/ballast/manifests/app/r.json": unexpected end of JSON input`,
			`manifest: parse "/var/lib/ballast/manifests/app/r.json": unexpected end of JSON input`},
		// The limit on the text must not cut a URL before its credentials are out.
		{strings.Repeat("x", maxStderrInError-20) + " https://backup:hunter2@rest.example.invalid/", "https://***"},

		{`Fatal: parsing repository location failed: parse "https://backup:hun/ter2@rest.example.invalid:8000/": invalid port ":hun" after host`,
			"exit 1: the repository URL is not valid"},
		{`Fatal: parsing repository location failed: parse "https://backup:hun": invalid port ":hun" after host`, // hun#ter2
			"the repository URL is not valid"},
		{`Fatal: parsing repository location failed: parse "https://backup:it's%zzhunter2@rest.example.invalid:8000/": invalid URL escape "%zz"`,
			"the repository URL is not valid"},
		{`{"message_type":"exit_error","code":1,"message":"Fatal: parsing repository location failed: parse \"https://backup:hun ter2@rest.example.invalid:8000/\": net/url: invalid userinfo"}`,
			"the repository URL is not valid"},
		{`{"message_type":"exit_error","code":1,"message":"Fatal: parsing repository location failed: parse \"https://backup:hun\\\"ter2@rest.example.invalid:8000/\": net/url: invalid userinfo"}`,
			"the repository URL is not valid"},
		{`{"message_type":"exit_error","code":1,"message":"Fatal: parsing repository location failed: parse \"https://KEYID:hun/ter2+er@s3.example.invalid/bucket/app\": invalid port \":hun\" after host"}`,
			"the repository URL is not valid"},
		{`Fatal: Fatal: create repository at rest:https://backup:it's%zzhunter2@rest.example.invalid:8000/ failed: Fatal: parsing repository location failed: parse "https://backup:it's%zzhunter2@rest.example.invalid:8000/": invalid URL escape "%zz"`,
			"the repository URL is not valid"},
	} {
		bin, _ := scriptRestic(t, `cat "$(dirname "$0")/stderr.txt" >&2; exit 1`)
		if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "stderr.txt"), []byte(tc.stderr), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("error = %v, want it to hold %q", err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "hun") {
			t.Errorf("the password is in the error: %v", err)
		}
	}
}

// Every ASCII character inside a password, in every form restic repeats a URL
// in: no piece of the password comes through. The parse errors are Go's own.
func TestHideURLCredentialsAnyPassword(t *testing.T) {
	valid, invalid := 0, 0
	for c := rune(1); c < 127; c++ {
		for _, rawURL := range []string{
			"https://backup:hun" + string(c) + "ter2@rest.example.invalid:8000/app",
			"//backup:hun" + string(c) + "ter2@rest.example.invalid/app",
			"backup:hun" + string(c) + "ter2@rest.example.invalid/app",
		} {
			var texts []string
			if _, err := url.Parse(rawURL); err != nil {
				invalid++
				said := "Fatal: parsing repository location failed: " + err.Error()
				inJSON, jerr := json.Marshal(map[string]string{"message": said})
				if jerr != nil {
					t.Fatal(jerr)
				}
				texts = []string{err.Error(), said, string(inJSON)}
				if unicode.IsPrint(c) {
					texts = append(texts, "Fatal: create repository at rest:"+rawURL+" failed: "+said)
				}
			} else if strings.HasPrefix(rawURL, "https:") {
				valid++
				texts = []string{"unable to open repository at rest:" + rawURL + ": 403 Forbidden", fmt.Sprintf("Get %q: 403 Forbidden", rawURL)}
			}
			for _, text := range texts {
				got := HideURLCredentials(text)
				if strings.Contains(got, "hun") || strings.Contains(got, "ter2") {
					t.Errorf("%q\nbecomes %q", text, got)
				}
				if !strings.Contains(got, "the repository URL is not valid") && !strings.Contains(got, "://***@rest.example.invalid:8000/app") {
					t.Errorf("%q\nbecomes %q, which says neither where nor what is wrong", text, got)
				}
			}
		}
	}
	if valid == 0 || invalid == 0 {
		t.Fatalf("%d valid and %d invalid URLs, want some of each", valid, invalid)
	}
}

// What restic check prints, as restic 0.20.0 does.
const (
	testPackGone    = "pack 46f74c8cae1c57d06d12b5bb89e5dda618c0885149cc47b72db317587f54dd8b: does not exist"
	testPackDamaged = "pack a93752ff9702782c6cb0ae61d409a6d67acd74dcfe562805271a3ae192d434c7 contains 1 errors: [blob 8e403d12: ciphertext verification failed]"
	testGotTerm     = "\rsignal terminated received, cleaning up "
	testRefused     = "unexpected HTTP response (403): 403 Forbidden"
	testLockLost    = "Fatal: failed to refresh lock in time"
	testVerdict     = "Fatal: repository contains errors"
)

// checkStateCases is every way a failed check has ended in the tests of the check
// package, and the edges of reading a stream: no newline at the end, a line that is
// too long, bytes that are not UTF-8, and an end in the middle of a line. Each has
// what restic printed on stderr, its exit code (-1 for a kill), and what ballast
// finds out of it.
var checkStateCases = []struct {
	name   string
	exit   int
	stderr string
	want   error
}{
	{"a pack is gone", 1, say(testPackGone, "", testVerdict), ErrCheckErrors},
	{"a key file is damaged", 1, say("Fatal: LoadRaw(<key/a5a45bf701>): invalid data returned"), ErrCheckErrors},
	{"the config file is damaged", 1, say("Fatal: config or key d91e6e598f44 is damaged: ciphertext verification failed"), ErrCheckErrors},
	{"the config file is empty", 1, say("config file has zero size, invalid repository?", "main.runCheck"), ErrCheckErrors},
	{"the backend goes in the middle", 1, say("List(data) failed: "+testRefused, testRefused, testPackGone, testVerdict), ErrCheckErrors},
	{"a backend that refuses", 1, say("Stat(<config/>) failed: "+testRefused, "Fatal: unable to open config file: "+testRefused, "rest:https://backup.example.invalid/"), ErrNotOpened},
	{"a backend that refuses the config", 1, say("Fatal: config cannot be loaded: " + testRefused), ErrNotOpened},
	{"a backend that refuses the keys", 1, say("Load(<key/8695ccdd05>, 0, 0) failed: "+testRefused, "Fatal: "+testRefused), ErrNotOpened},
	{"a host that does not answer", 1, say("Fatal: unable to open repository at sftp:nas:/repo: unable to start the sftp session, error: EOF"), ErrNotOpened},
	{"a backend that takes no lock", 1, say("Save(<lock/16e0becbd3>) failed: "+testRefused, "unable to create lock in backend: "+testRefused), errNotLocked},
	{"a lock file is damaged", 1, say("Fatal: invalid lock file: LoadRaw(<lock/0123456789>): invalid data returned"), errNotLocked},
	{"a backend that goes before the check begins", 1, say("List(snapshot) failed: "+testRefused, testRefused), errNoVerdict},
	{"an exit code of a later restic", 13, say("Fatal: something new"), errNoVerdict},
	{"the lock is lost", 130, say("unable to refresh lock: "+testRefused, testLockLost, "context canceled"), errLockLost},
	{"the lock is lost, and then packs are missing", 130, say("failed to refresh stale lock: "+testRefused, testPackGone, "context canceled"), errLockLost},
	{"a damaged pack, then the lock is lost", 130, say(testPackDamaged, testLockLost, "context canceled"), ErrCheckErrors},
	{"the lock is lost, and then the verdict", 1, say("failed to refresh stale lock: "+testRefused, testVerdict), ErrCheckErrors},
	{"no repository", 10, say("Fatal: repository does not exist: unable to open config file: stat /repo/config: no such file or directory"), nil},
	{"locked", 11, say("unable to create lock in backend: repository is already locked by PID 541 on db by root (UID 0, GID 0)"), nil},
	{"wrong password", 12, say("Fatal: wrong password or no key found"), nil},
	{"no memory", 2, say("fatal error: failed to reserve page summary memory", "", "runtime stack:"), nil},
	{"killed", -1, "", nil},
	{"interrupted by someone else", 130, say("\rsignal interrupt received, cleaning up ", "context canceled"), nil},
	{"interrupted while it opens the key", 12, say("\rsignal interrupt received, cleaning up ", "Fatal: wrong password or no key found"), nil},
	{"interrupted while it reads the config", 1, say("\rsignal interrupt received, cleaning up ", "Fatal: unable to open config file: context canceled"), nil},
	{"interrupted without a word", 130, "", nil},
	{"cancelled while it reads the config", 1, say(testGotTerm, "Fatal: unable to open config file: context canceled"), nil},
	{"cancelled while it lists the packs", 130, say(testGotTerm, "context canceled", testPackGone, "context canceled"), nil},
	{"a damaged pack, then cancelled", 130, say(testPackDamaged, testGotTerm, "context canceled"), ErrCheckErrors},
	{"a damaged tree, then out of time", 130, say("error for tree 6c95fbdd:", "  id 6c95fbdd8dcc not found in repository", testGotTerm, "context canceled"), ErrCheckErrors},
	{"a damaged snapshot, then killed", -1, say("snapshot error b093264e4dec: failed to load snapshot b093264e: invalid data returned"), ErrCheckErrors},
	{"its verdict comes as the signal does", 1, say(testGotTerm, testVerdict), ErrCheckErrors},
	{"an exit of its own as the time runs out", 1, say("Fatal: config cannot be loaded: invalid data in config file, too short"), ErrCheckErrors},
	{"many errors", 1, strings.Repeat(testPackGone+"é\n", 200), ErrCheckErrors},
	{"many tries", 1, strings.Repeat("Stat(<config/>) returned error, retrying after 60s: connection refused\n", 200) +
		"Fatal: unable to open config file: connection refused\n", ErrNotOpened},

	// The order inside a line: a finding in front of the signal counts, and one after it does not.
	{"a damaged pack in the line of the signal", 130, testPackGone + testGotTerm + "\n", ErrCheckErrors},
	{"a damaged pack after the signal in its line", 130, testGotTerm + testPackGone + "\n", nil},
	{"a damaged pack, a signal and a verdict on one line", 1, testPackGone + testGotTerm + testVerdict + "\n", ErrCheckErrors},
	{"a signal, and later the verdict", 1, say(testGotTerm, "context canceled", testPackGone, testVerdict), ErrCheckErrors},
	{"a signal, and the lock lost later", 130, say(testGotTerm, testLockLost), nil},
	{"the lock lost, and a signal later", 130, say(testLockLost, testGotTerm, testPackGone), nil},

	// The edges of a stream.
	{"the verdict has no newline", 1, strings.TrimSuffix(say(testPackGone, testVerdict), "\n"), ErrCheckErrors},
	{"the lost lock has no newline", 130, strings.TrimSuffix(say("context canceled", testLockLost), "\n"), errLockLost},
	{"CRLF line ends", 1, strings.ReplaceAll(say(testPackGone, testVerdict), "\n", "\r\n"), ErrCheckErrors},
	{"the stream ends in the middle of a finding", 1, say("List(data) failed: "+testRefused) + testPackGone[:30], errNoVerdict},
	{"the stream ends in the middle of the verdict", 1, say(testPackGone) + testVerdict[:20], ErrCheckErrors},
	{"the stream ends in the middle of the words of the end", 1, say("List(data) failed: "+testRefused) + "Fatal: unable to op", ErrNotOpened},
	{"the words after a carriage return are not a new line", 1, say("\r" + testVerdict), errNoVerdict},
	{"a finding that is indented is none", 1, say("  " + testPackGone), errNoVerdict},
	{"a line over 64 KiB, and then the verdict", 1, say(strings.Repeat("x", 3*maxLine+5), testVerdict), ErrCheckErrors},
	{"a line over 64 KiB with a finding at its start", 1, say(testPackGone + strings.Repeat(" x", maxLine)), ErrCheckErrors},
	{"a line over 64 KiB, and then a signal", 130, say(strings.Repeat("y", maxLine+1), testGotTerm, testPackGone), nil},
	{"a line over 64 KiB without a newline", 1, say(testPackGone) + strings.Repeat("x", 2*maxLine), ErrCheckErrors},
	{"bytes that are not UTF-8 around a finding", 1, "error for tree 6c95fbdd:\n\xff\xfe\xc3 id \x80 not found\nFatal: repository contains errors \xe9\n", ErrCheckErrors},
	{"a finding with bytes that are not UTF-8", 1, "pack " + strings.Repeat("a", 64) + ": caf\xe9 \xff\n", ErrCheckErrors},
	{"a message that is not UTF-8", 1, "Fatal: caf\xe9\n", ErrNotOpened},
}

// say is lines, each with a newline at its end.
func say(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

// chunk is a MiB of lines of n bytes each that say nothing a check decides on,
// such as restic prints while a backend is slow.
func chunk(n int, head string) []byte {
	tail := ""
	if head == "" {
		head = "Load(<data/0123456789>, 0, 4194304) returned error, retrying after 1.5s: dial tcp 192.0.2.1:443: i/o timeout "
	} else {
		tail = `"]}`
	}
	line := []byte(head)
	for len(line) < n-1-len(tail) {
		line = append(line, 'x')
	}
	line = append(line, tail...)
	return bytes.Repeat(append(line, '\n'), (1<<20)/n)
}

// writeBefore writes about size bytes of lines of n bytes to w, each of which begins
// with head, or with a line of restic's about a slow backend.
func writeBefore(t testing.TB, w io.Writer, size, n int, head string) {
	t.Helper()
	block := chunk(n, head)
	for written := 0; written < size; written += len(block) {
		if _, err := w.Write(block); err != nil {
			t.Fatal(err)
		}
	}
}

// writeIn writes text to w in pieces of size bytes, or all at once for 0.
func writeIn(t testing.TB, w io.Writer, text string, size int) {
	t.Helper()
	for text != "" {
		n := len(text)
		if size > 0 {
			n = min(size, n)
		}
		if _, err := w.Write([]byte(text[:n])); err != nil {
			t.Fatal(err)
		}
		text = text[n:]
	}
}

// stateOfStderr is what checkState says of a stderr that is text, after size bytes
// of other lines, written in pieces.
func stateOfStderr(t testing.TB, exit, size, piece int, text string) error {
	t.Helper()
	s := newStderrScan()
	writeBefore(t, s, size, 4096, "")
	writeIn(t, s, text, piece)
	s.end()
	return checkState(exit, s)
}

// Every case reads the same whole, in pieces, and after 64 MB of other lines. Where
// restic said what it found does not change what ballast finds, wherever it is in
// the stream.
func TestCheckStateFromAStream(t *testing.T) {
	for _, tc := range checkStateCases {
		for _, how := range []struct {
			name         string
			before, size int
		}{
			{"whole", 0, 0},
			{"in pieces of 7 bytes", 0, 7},
			{"after 64 MB of other lines, in pieces of 13 bytes", 64 << 20, 13},
		} {
			if got := stateOfStderr(t, tc.exit, how.before, how.size, tc.stderr); got != tc.want {
				t.Errorf("%s, %s: state = %v, want %v", tc.name, how.name, got, tc.want)
			}
		}
	}
}

// A real child for every case: the state and the message are what they were when
// all of stderr was kept.
func TestCheckKeepsItsStateAndMessage(t *testing.T) {
	sentinels := []error{ErrCheckErrors, ErrNotOpened, errNotLocked, errLockLost, errNoVerdict}
	for _, tc := range checkStateCases {
		body := `cat "$(dirname "$0")/stderr.txt" >&2; exit ` + strconv.Itoa(tc.exit)
		if tc.exit < 0 {
			body = `cat "$(dirname "$0")/stderr.txt" >&2; kill -9 $$`
		}
		bin, _ := scriptRestic(t, body)
		if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "stderr.txt"), []byte(tc.stderr), 0o600); err != nil {
			t.Fatal(err)
		}
		err := NewRestic(bin).Check(context.Background(), testRepo(), false)
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		for _, sentinel := range sentinels {
			if got := errors.Is(err, sentinel); got != (sentinel == tc.want) {
				t.Errorf("%s: errors.Is(err, %v) = %v, want %v", tc.name, sentinel, got, !got)
			}
		}
		if words := truncateOutput(HideURLCredentials(tc.stderr), maxStderrInError); words != "" {
			if want := fmt.Sprintf(": exit %d: %s", tc.exit, words); !strings.HasSuffix(err.Error(), want) || !strings.HasPrefix(err.Error(), "engine: check: restic check") {
				t.Errorf("%s: error = %.200q, want it to end with %.200q", tc.name, err.Error(), want)
			}
		}
	}
	// One of them whole, as a reader sees it.
	bin, _ := scriptRestic(t, `printf 'pack %s: does not exist\nFatal: repository contains errors\n' "$(printf 'a%.0s' $(seq 64))" >&2; exit 1`)
	err := NewRestic(bin).Check(context.Background(), testRepo(), false)
	const want = "engine: check: restic check: exit 1: pack aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa: does not exist\nFatal: repository contains errors"
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}

// The user and password of a URL are out of the message whatever the stderr is,
// also when the URL lies across the 4096 bytes that the message keeps, across the
// 64 KiB that ballast keeps, or has a password that is longer than that.
func TestErrorHidesCredentialsAcrossTheCuts(t *testing.T) {
	const url = " https://backup:hunter2@rest.example.invalid/app: 403 Forbidden"
	for _, tc := range []struct{ name, stderr string }{
		{"over 4096", strings.Repeat("x", maxStderrInError-20) + url},
		{"over 4096, and a lot more after it", strings.Repeat("x", maxStderrInError-20) + url + strings.Repeat(" y", maxStderrKept)},
		{"over 64 KiB", strings.Repeat("x", maxStderrKept-20) + url},
		{"over 64 KiB, with a lot more after it", strings.Repeat("x", maxStderrKept-20) + url + strings.Repeat(" y", maxStderrKept)},
		{"a password of 70 KiB", "unable to open repository at rest:https://backup:hunter2" + strings.Repeat("x", maxStderrKept+1000) + "@rest.example.invalid/app"},
		{"a password of 70 KiB, after other words", "Fatal: first " + "sftp://backup:hunter2" + strings.Repeat("x", 2*maxStderrKept) + "@host.example.invalid//srv"},
		{"over 64 KiB in a line that is cut there", strings.Repeat("x", 2*maxLine-20) + url + "\n"},
	} {
		bin, _ := scriptRestic(t, `cat "$(dirname "$0")/stderr.txt" >&2; exit 1`)
		if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "stderr.txt"), []byte(tc.stderr), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := NewRestic(bin).Snapshots(context.Background(), testRepo())
		if err == nil {
			t.Fatalf("%s: no error", tc.name)
		}
		if strings.Contains(err.Error(), "hun") || strings.Contains(err.Error(), "backup:") {
			t.Errorf("%s: the user or the password is in the error: %.200q", tc.name, err.Error()[max(0, len(err.Error())-300):])
		}
		if !strings.HasPrefix(tc.name, "a password") && len(err.Error()) < maxStderrInError/2 {
			t.Errorf("%s: the error is %d bytes, so what it keeps is gone", tc.name, len(err.Error()))
		}
	}
}

// restic backup --json: the summary is what a backup gives back, wherever it is in
// the stream and whatever is around it.
func TestBackupSummaryFromAStream(t *testing.T) {
	const (
		first  = `{"message_type":"summary","files_new":3,"data_added":2048,"total_files_processed":10,"total_bytes_processed":4096,"total_duration":1.5,"snapshot_id":"abc123"}`
		second = `{"message_type":"summary","snapshot_id":"def456"}`
		status = `{"message_type":"status","percent_done":0.5,"total_files":10,"files_done":5,"current_files":["/data/a"]}`
		noSum  = "engine: backup: no summary message in restic backup output"

		statusHead = `{"message_type":"status","current_files":["/data/`
	)
	want := BackupResult{SnapshotID: "abc123", BytesAdded: 2048, FilesNew: 3, Duration: 1500 * time.Millisecond, BytesProcessed: 4096, FilesProcessed: 10}
	long := `{"message_type":"status","current_files":["/` + strings.Repeat("d", 3*maxLine) + `"]}`
	for _, tc := range []struct {
		name   string
		stdout string
		want   string // "" is a summary
	}{
		{"only the summary", first + "\n", ""},
		{"a status first", say(status, status, first), ""},
		{"restic says more after it", say(status, first, status, `{"message_type":"error","error":{"message":"x"}}`, status), ""},
		{"two summaries", say(first, second), ""},
		{"no newline at the end", say(status) + first, ""},
		{"a half line after it", say(first) + `{"message_type":"stat`, ""},
		{"CRLF and space", "  " + first + "\r\n" + status + "\r\n", ""},
		{"lines that are not messages", say("restic: a note", "[1,2]", "null", `"summary"`, "7", "{", first, "}"), ""},
		{"a line over 64 KiB first", say(long, first), ""},
		{"a line over 64 KiB after it", say(first, long, status), ""},
		{"a line over 64 KiB with no newline after it", say(first) + long, ""},
		{"bytes that are not UTF-8 around it", "{\"message_type\":\"status\",\"x\":\"\xff\xfe\"}\n\xc3\n" + first + "\n\x80\xe9\n", ""},

		{"no summary", say(status, status), noSum},
		{"nothing", "", noSum},
		{"the stream ends in the middle of the summary", say(status) + first[:60], noSum},
		{"a summary of another message", say(`{"message_type":"summary_x"}`, `{"message":"summary"}`), noSum},
	} {
		check := func(how string, got BackupResult, found bool) {
			t.Helper()
			if found != (tc.want == "") {
				t.Errorf("%s, %s: found a summary = %v", tc.name, how, found)
			} else if found && got != want {
				t.Errorf("%s, %s: result = %+v, want %+v", tc.name, how, got, want)
			}
		}
		// A real child.
		bin, _ := scriptRestic(t, `cat "$(dirname "$0")/stdout.txt"`)
		if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "stdout.txt"), []byte(tc.stdout), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := NewRestic(bin).Backup(context.Background(), BackupRequest{Repo: testRepo(), Paths: []string{"/d"}})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s: Backup error = %v, want %q", tc.name, err, tc.want)
		}
		check("a child", got, err == nil)

		// The stream, whole, in pieces, and with 64 MB of other lines before or after it.
		for _, how := range []struct {
			name                string
			before, after, size int
		}{
			{"whole", 0, 0, 0},
			{"in pieces of 7 bytes", 0, 0, 7},
			{"after 64 MB of other lines", 64 << 20, 0, 0},
			{"before 64 MB of other lines", 0, 64 << 20, 0},
		} {
			var sum summaryScan
			w := &lineWriter{each: sum.line, max: maxLine}
			writeBefore(t, w, how.before, 4096, "")
			writeIn(t, w, tc.stdout, how.size)
			if how.after > 0 {
				w.Write([]byte("\n"))
				writeBefore(t, w, how.after, 4096, "")
			}
			w.end()
			check(how.name, sum.result, sum.found)
		}
	}
}

// 64 MB of status lines before the summary and 64 MB after it, from a real child.
func TestBackupSummaryBetween64MBOfStatusLines(t *testing.T) {
	const status = `{"message_type":"status","percent_done":0.5,"current_files":["/data/some/file"]}`
	bin, _ := scriptRestic(t, "yes '"+status+"' | head -c 67108864\necho\necho '{\"message_type\":\"summary\",\"snapshot_id\":\"abc123\"}'\nyes '"+status+"' | head -c 67108864")
	got, err := NewRestic(bin).Backup(context.Background(), BackupRequest{Repo: testRepo(), Paths: []string{"/d"}})
	if err != nil || got.SnapshotID != "abc123" {
		t.Errorf("Backup = %+v, %v, want the snapshot abc123", got, err)
	}
}

// A line is kept up to max bytes, and what is past it is dropped, with the lines
// after it still whole.
func TestLineWriterKeepsAtMostMaxOfALine(t *testing.T) {
	const text = "one\n \r two \r\n\n" + "0123456789abcdef\nxy\nlast\r"
	for _, tc := range []struct {
		raw  bool
		want []string
	}{
		{false, []string{"one", "two", "0123456789", "xy", "last"}},
		{true, []string{"one", " \r two \r", "0123456789", "xy", "last\r"}},
	} {
		for size := 1; size <= len(text); size++ {
			var got []string
			w := &lineWriter{each: func(line []byte) { got = append(got, string(line)) }, max: 10, raw: tc.raw}
			writeIn(t, w, text, size)
			w.end()
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("raw %v, writes of %d bytes: %q, want %q", tc.raw, size, got, tc.want)
			}
		}
	}
}

// 64 MB of stderr from a restic that fails take less than 5 MB of heap, and the check
// still has its verdict, which comes at the end. Its message is the start of the
// stderr. The heap is the most that is live while the command runs, above what was
// live before, after a collection every 20 ms. It is also what the reading makes
// into garbage, which has to stay small: a collection that runs while garbage is
// made counts what is made during it as live, so a regexp over every line, which
// makes some KB each, put the heap at 4 to 24 MB, for 1 MB of stderr as for 64.
func TestCheckTakesNoMemoryForItsStderr(t *testing.T) {
	const size = 64 << 20
	bin, _ := scriptRestic(t, `i=0; while [ $i -lt 3 ]; do echo 'List(data) failed: first lines'; i=$((i+1)); done >&2
yes 'Load(<data/0123456789>, 0, 4194304) returned error, retrying after 1.5s: dial tcp 192.0.2.1:443: i/o timeout' | head -c `+strconv.Itoa(size)+` >&2
echo >&2; echo 'Fatal: repository contains errors' >&2
exit 1`)
	r := NewRestic(bin)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stop, peaked := make(chan struct{}), make(chan uint64, 1)
	go func() {
		var peak uint64
		var m runtime.MemStats
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				peaked <- peak
				return
			case <-tick.C:
				runtime.GC() // what is left is live, not garbage that has not been collected yet
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
			}
		}
	}()
	err := r.Check(context.Background(), testRepo(), false)
	close(stop)
	peak := <-peaked
	runtime.ReadMemStats(&after)
	peak = max(peak, after.HeapAlloc)

	if !errors.Is(err, ErrCheckErrors) {
		t.Fatalf("Check error = %.200v, want the verdict at the end of 64 MB", err)
	}
	if want := "engine: check: restic check: exit 1: List(data) failed: first lines\nList(data) failed: first lines\n"; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("error = %.200q, want it to start with %q", err.Error(), want)
	}
	const limit = 5 << 20
	grew, made := int64(peak)-int64(before.HeapAlloc), after.TotalAlloc-before.TotalAlloc
	t.Logf("64 MB of stderr: heap grew by %d bytes at most, %d bytes were allocated", grew, made)
	if grew >= limit {
		t.Errorf("the heap grew by %d bytes while 64 MB of stderr came in, want less than %d", grew, limit)
	}
	const garbage = 16 << 20
	if made >= garbage {
		t.Errorf("%d bytes were allocated while 64 MB of stderr came in, want less than %d", made, garbage)
	}
}
