// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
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
