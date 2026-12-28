// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

// restic_lock_itest_test.go proves, against a real restic binary and a local
// repository, what ballast does about restic's lock: a cancelled command
// leaves none behind, a lock a killed command left is cleared, a command that
// runs into a live lock waits for it, and a live lock held by another host is
// never taken. It needs a restic binary on PATH and CAP_SYS_ADMIN (one test
// makes a process with a different hostname), and test/integration/
// run-restic.sh runs it in a throwaway container that has both.
package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

const lockItestPassword = "ballast-itest-restic-locks-password"

// requireRestic skips a test that needs the restic binary when there is none,
// so a plain `go test -tags integration` run on a machine without it does not
// fail. The scenario script fails unless every named test reports pass.
func requireRestic(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not found on PATH; the engine integration tests run in a container that has it, see test/integration/README.md")
	}
}

// lockRepo is a throwaway repository on local disk, driven both through the
// engine (what ballast does) and through the restic binary itself (what the
// test uses to look at the repository).
type lockRepo struct {
	t   *testing.T
	r   *Restic
	dir string
	// repo is what the engine is handed.
	repo Repo
}

func newLockRepo(t *testing.T) *lockRepo {
	t.Helper()
	requireRestic(t)
	dir := filepath.Join(t.TempDir(), "repo")
	l := &lockRepo{
		t:   t,
		r:   NewRestic(""),
		dir: dir,
		repo: Repo{
			URL:      dir,
			Password: func() (string, error) { return lockItestPassword, nil },
		},
	}
	if err := l.r.EnsureRepo(context.Background(), l.repo); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	return l
}

func (l *lockRepo) env() []string {
	return append(os.Environ(), "RESTIC_REPOSITORY="+l.dir, "RESTIC_PASSWORD="+lockItestPassword)
}

// restic runs the restic binary directly against the repository.
func (l *lockRepo) restic(args ...string) string {
	l.t.Helper()
	cmd := exec.Command("restic", args...)
	cmd.Env = l.env()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		l.t.Fatalf("restic %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String()
}

// locks lists the repository's lock ids, sorted, as restic itself reports them.
func (l *lockRepo) locks() []string {
	l.t.Helper()
	ids := strings.Fields(l.restic("list", "locks", "--no-lock"))
	sort.Strings(ids)
	return ids
}

// waitForLock returns once some process has put a lock in the repository. restic
// writes the lock under a temporary name first, and a process that is killed before
// it has renamed the file leaves no lock. A lock's own name is its ID, 64 characters.
func (l *lockRepo) waitForLock() {
	l.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if locks, _ := filepath.Glob(filepath.Join(l.dir, "locks", strings.Repeat("?", 64))); len(locks) > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	l.t.Fatal("no lock appeared in the repository within 60s")
}

// randomFiles writes n files of mb megabytes of incompressible data into dir.
func randomFiles(t *testing.T, dir string, n, mb int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		f, err := os.Create(filepath.Join(dir, "f"+string(rune('a'+i))))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(f, rand.Reader, int64(mb)<<20); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// backupDir backs dir up through the engine and returns the snapshot id.
func (l *lockRepo) backupDir(dir string) string {
	l.t.Helper()
	res, err := l.r.Backup(context.Background(), BackupRequest{Repo: l.repo, Host: "svc", Paths: []string{dir}})
	if err != nil {
		l.t.Fatalf("seed Backup: %v", err)
	}
	return res.SnapshotID
}

// cancelledOnce runs do in the background, waits for restic to take its lock,
// cancels the context, and returns do's error.
func (l *lockRepo) cancelledOnce(do func(ctx context.Context) error, afterCancel func()) error {
	l.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- do(ctx) }()
	l.waitForLock()
	cancel()
	if afterCancel != nil {
		afterCancel()
	}
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		l.t.Fatal("the command did not stop within 60s of the cancel")
		return nil
	}
}

// noSnapshot is an id no snapshot has.
var noSnapshot = strings.Repeat("0", 64)

// assertClean checks that a cancel left the repository usable: no lock, and a
// delete, which needs an exclusive lock, goes through.
func (l *lockRepo) assertClean(err error) {
	l.t.Helper()
	if ids := l.locks(); len(ids) != 0 {
		l.t.Fatalf("locks left after the cancel: %v (the command returned %v)", ids, err)
	}
	if !errors.Is(err, context.Canceled) {
		l.t.Fatalf("the cancelled command returned %v, want it to report context.Canceled (did it finish before the cancel?)", err)
	}
	if err := l.r.DeleteSnapshots(context.Background(), l.repo, noSnapshot); err != nil {
		l.t.Fatalf("DeleteSnapshots after the cancel: %v", err)
	}
}

func TestRealResticLockCancelPathsBackup(t *testing.T) {
	l := newLockRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	randomFiles(t, data, 4, 48)
	err := l.cancelledOnce(func(ctx context.Context) error {
		_, err := l.r.Backup(ctx, BackupRequest{Repo: l.repo, Host: "svc", Paths: []string{data}})
		return err
	}, nil)
	l.assertClean(err)
}

func TestRealResticLockCancelStdinBackup(t *testing.T) {
	l := newLockRepo(t)
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write([]byte("the start of a dump")) }()
	err := l.cancelledOnce(func(ctx context.Context) error {
		_, err := l.r.Backup(ctx, BackupRequest{Repo: l.repo, Host: "svc", Stdin: pr, StdinFilename: "dump.sql"})
		return err
	}, func() { _ = pw.CloseWithError(errors.New("cancelled")) })
	l.assertClean(err)
}

func TestRealResticLockCancelRestore(t *testing.T) {
	l := newLockRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	randomFiles(t, data, 4, 48)
	id := l.backupDir(data)
	target := filepath.Join(t.TempDir(), "out")
	err := l.cancelledOnce(func(ctx context.Context) error {
		return l.r.Restore(ctx, RestoreRequest{Repo: l.repo, SnapshotID: id, Target: target})
	}, nil)
	l.assertClean(err)
}

// seedPrunable leaves a repository with data no snapshot holds, so prune has
// work to do.
func (l *lockRepo) seedPrunable() {
	l.t.Helper()
	dir := filepath.Join(l.t.TempDir(), "data")
	randomFiles(l.t, dir, 4, 48)
	first := l.backupDir(dir)
	if err := os.RemoveAll(dir); err != nil {
		l.t.Fatal(err)
	}
	randomFiles(l.t, dir, 4, 48)
	l.backupDir(dir)
	if err := l.r.DeleteSnapshots(context.Background(), l.repo, first); err != nil {
		l.t.Fatalf("DeleteSnapshots: %v", err)
	}
}

func TestRealResticLockCancelPrune(t *testing.T) {
	l := newLockRepo(t)
	l.seedPrunable()
	err := l.cancelledOnce(func(ctx context.Context) error {
		return l.r.Prune(ctx, l.repo)
	}, nil)
	l.assertClean(err)
}

// A prune killed outright (as a container stop or the kernel would) leaves its
// exclusive lock. The next ballast commands clear it, because the process that
// made it is gone.
func TestRealResticLockKilledPruneIsCleared(t *testing.T) {
	l := newLockRepo(t)
	l.seedPrunable()

	prune := exec.Command("restic", "prune")
	prune.Env = l.env()
	if err := prune.Start(); err != nil {
		t.Fatal(err)
	}
	l.waitForLock()
	if err := prune.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = prune.Wait()
	if len(l.locks()) == 0 {
		t.Fatal("precondition: the killed prune left no lock (it finished first), so this proves nothing")
	}

	ctx := context.Background()
	data := filepath.Join(t.TempDir(), "data")
	randomFiles(t, data, 1, 1)
	if _, err := l.r.Backup(ctx, BackupRequest{Repo: l.repo, Host: "svc", Paths: []string{data}}); err != nil {
		t.Fatalf("Backup after a killed prune: %v", err)
	}
	if _, err := l.r.Snapshots(ctx, l.repo); err != nil {
		t.Fatalf("Snapshots after a killed prune: %v", err)
	}
	forget(t, l.r, l.repo, RetentionPolicy{Last: 1})
	if ids := l.locks(); len(ids) != 0 {
		t.Fatalf("locks left: %v", ids)
	}
}

// startForeignLock starts a restic backup in its own UTS namespace under the
// hostname other-host, waits until it holds a lock, then kills it with
// SIGKILL. The lock stays: its time is fresh and it names another host, so no
// process on this machine can tell whether its owner is alive.
func (l *lockRepo) startForeignLock() (lockID string) {
	l.t.Helper()
	// A real pipe, so the child's stdin is the file itself and Wait has no copy
	// to wait for. The write end stays open until the child is dead, so restic
	// keeps reading and keeps its lock.
	pr, pw, err := os.Pipe()
	if err != nil {
		l.t.Fatal(err)
	}
	defer pw.Close()
	defer pr.Close()
	cmd := exec.Command("sh", "-c", "hostname other-host && exec restic backup --stdin --stdin-filename x")
	cmd.Env = l.env()
	cmd.Stdin = pr
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUTS}
	if err := cmd.Start(); err != nil {
		l.t.Fatalf("cannot start a process with its own hostname (this test needs CAP_SYS_ADMIN): %v", err)
	}
	if _, err := pw.Write([]byte("x")); err != nil {
		l.t.Fatal(err)
	}
	l.waitForLock()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	ids := l.locks()
	if len(ids) != 1 {
		l.t.Fatalf("want exactly one lock from the foreign process, got %v", ids)
	}
	var lock struct {
		Hostname string `json:"hostname"`
	}
	if err := json.Unmarshal([]byte(l.restic("cat", "lock", ids[0], "--no-lock")), &lock); err != nil {
		l.t.Fatal(err)
	}
	if lock.Hostname != "other-host" {
		l.t.Fatalf("precondition: the lock names host %q, want other-host", lock.Hostname)
	}
	return ids[0]
}

// loggingRestic is a stand-in binary that records its argv and runs the real
// restic, so a test can see which commands ballast ran.
func loggingRestic(t *testing.T) (bin string, calls func() []string) {
	t.Helper()
	real, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal(err)
	}
	return scriptRestic(t, `exec '`+real+`' "$@"`)
}

// The proof that ballast never takes a live lock. A lock made by another host a
// moment ago stays when ballast's command finds it, runs a plain unlock, and
// fails with the locked error.
func TestRealResticLockForeignFreshLockSurvives(t *testing.T) {
	l := newLockRepo(t)
	old := retryLockWait
	retryLockWait = 2 * time.Second
	defer func() { retryLockWait = old }()

	id := l.startForeignLock()

	bin, calls := loggingRestic(t)
	err := NewRestic(bin).DeleteSnapshots(context.Background(), l.repo, noSnapshot)
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("DeleteSnapshots error = %v, want ErrLocked", err)
	}
	got := calls()
	if len(got) != 3 || got[1] != "unlock" || strings.Contains(strings.Join(got, "\n"), "--remove-all") {
		t.Fatalf("calls = %q, want the command, a plain unlock, and the command again", got)
	}
	if ids := l.locks(); len(ids) != 1 || ids[0] != id {
		t.Fatalf("locks = %v, want the other host's lock %s to still be there", ids, id)
	}
}

// A command that runs into a lock held by a live process waits for it and
// then succeeds, instead of failing the run. The listing of a snapshot does not
// wait: the backup that asks for it can have a container stopped.
func TestRealResticLockWaitsForLiveLock(t *testing.T) {
	l := newLockRepo(t)

	fifo := filepath.Join(t.TempDir(), "pw")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "data")
	randomFiles(t, data, 1, 1)
	id := l.backupDir(data)
	// restic key passwd holds the exclusive lock while it waits to read the new
	// password from the fifo.
	holder := exec.Command("restic", "key", "passwd", "--new-password-file", fifo)
	holder.Env = l.env()
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	l.waitForLock()
	released := time.Now().Add(10 * time.Second)
	go func() {
		time.Sleep(time.Until(released))
		_ = os.WriteFile(fifo, []byte(lockItestPassword), 0o600)
	}()

	nodes := 0
	if err := l.r.List(context.Background(), l.repo, id, "", func(Node) { nodes++ }); err != nil || nodes == 0 {
		t.Errorf("List while another command held the lock: %d nodes, %v", nodes, err)
	}
	if !time.Now().Before(released) {
		t.Error("List waited for the lock")
	}

	if _, err := l.r.Snapshots(context.Background(), l.repo); err != nil {
		t.Fatalf("Snapshots while another command held the lock: %v", err)
	}
	if time.Now().Before(released.Add(-time.Second)) {
		t.Fatal("Snapshots returned before the lock was released, so the lock was not the thing it waited for")
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("the lock holder: %v", err)
	}
}

// What restic says about the snapshots a policy would delete, and what it does
// with one that is gone, as after a forget of another host: it fails and deletes
// none of those it was given, so ballast has to leave the gone one out.
func TestRealResticForgetPlanThenDelete(t *testing.T) {
	l := newLockRepo(t)
	ctx := context.Background()
	if plan, err := l.r.PlanForget(ctx, l.repo, RetentionPolicy{Last: 1}); err == nil {
		t.Errorf("the plan for a repository without snapshots is %+v, want an error", plan)
	}

	data := filepath.Join(t.TempDir(), "data")
	randomFiles(t, data, 1, 1)
	var ids []string
	for range 4 {
		ids = append(ids, l.backupDir(data))
	}
	for name, policy := range map[string]RetentionPolicy{
		"no rule at all":             {},
		"a tag that no snapshot has": {KeepTags: []string{"gold"}},
		"a value restic cannot read": {Within: "soon"},
	} {
		if plan, err := l.r.PlanForget(ctx, l.repo, policy); err == nil {
			t.Errorf("%s: the plan is %+v, want an error", name, plan)
		}
	}

	// The plan needs no lock, so a backup that runs does not hold it up.
	holder := l.startForeignLock()
	plan, err := l.r.PlanForget(ctx, l.repo, RetentionPolicy{Last: 1})
	if err != nil {
		t.Fatalf("PlanForget while another host held a lock: %v", err)
	}
	if len(plan.Keep) != 1 || plan.Keep[0].ID != ids[3] || plan.Keep[0].Time.IsZero() || plan.Keep[0].Host != "svc" {
		t.Errorf("the plan keeps %+v, want the newest snapshot, %s", plan.Keep, ids[3])
	}
	var remove []string
	for _, s := range plan.Remove {
		remove = append(remove, s.ID)
	}
	slices.Sort(remove)
	if want := slices.Sorted(slices.Values(ids[:3])); !slices.Equal(remove, want) {
		t.Errorf("the plan removes %v, want %v", remove, want)
	}
	l.restic("unlock", "--remove-all")
	if left := l.locks(); len(left) != 0 {
		t.Fatalf("precondition: locks %v are left after %s was taken away", left, holder)
	}

	l.restic("forget", ids[0])
	if err := l.r.DeleteSnapshots(ctx, l.repo, ids[:3]...); err != nil {
		t.Errorf("DeleteSnapshots with one that is gone: %v", err)
	}
	if err := l.r.DeleteSnapshots(ctx, l.repo, ids[1]); err != nil {
		t.Errorf("DeleteSnapshots of one that is gone: %v", err)
	}
	left, err := l.r.Snapshots(ctx, l.repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != ids[3] {
		t.Errorf("the snapshots left are %+v, want %s alone", left, ids[3])
	}
}
