// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

package check

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/engine"
)

// realRepo makes a repository with one snapshot of files random files of mb
// megabytes. test/integration/run-restic.sh runs the tests that use it.
func realRepo(t *testing.T, files, mb int) engine.Repo {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Fatal("restic is not on PATH, run test/integration/run-restic.sh")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range files {
		body := make([]byte, mb<<20)
		_, _ = rand.Read(body)
		if err := os.WriteFile(filepath.Join(data, string(rune('a'+i))), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo := engine.Repo{URL: filepath.Join(dir, "repo"), Password: func() (string, error) { return "synthetic", nil }}
	eng := engine.NewRestic("")
	if err := eng.EnsureRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Backup(context.Background(), engine.BackupRequest{Repo: repo, Host: "svc", Paths: []string{data}}); err != nil {
		t.Fatal(err)
	}
	return repo
}

// repoFiles are the files of repo that match pattern, and at least one.
func repoFiles(t *testing.T, repo engine.Repo, pattern string) []string {
	t.Helper()
	found, _ := filepath.Glob(filepath.Join(repo.URL, pattern))
	if len(found) == 0 {
		t.Fatalf("the repository has no %s", pattern)
	}
	return found
}

// flip changes one byte in the middle of the largest pack of repo.
func flip(t *testing.T, repo engine.Repo) {
	t.Helper()
	var largest string
	var data []byte
	for _, pack := range repoFiles(t, repo, "data/*/*") {
		if body, err := os.ReadFile(pack); err != nil {
			t.Fatal(err)
		} else if len(body) > len(data) {
			largest, data = pack, body
		}
	}
	data[len(data)/2] ^= 0xff
	if err := errors.Join(os.Chmod(largest, 0o644), os.WriteFile(largest, data, 0o644)); err != nil {
		t.Fatal(err)
	}
}

// TestRealResticCheckRecords holds the records against what the real restic says
// about a repository that is locked, gone, damaged or not opened with the
// password.
func TestRealResticCheckRecords(t *testing.T) {
	remove := func(pattern string) func(*testing.T, *engine.Repo) {
		return func(t *testing.T, repo *engine.Repo) {
			for _, f := range repoFiles(t, *repo, pattern) {
				if err := os.Remove(f); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	cut := func(pattern string) func(*testing.T, *engine.Repo) {
		return func(t *testing.T, repo *engine.Repo) {
			f := repoFiles(t, *repo, pattern)[0]
			if err := errors.Join(os.Chmod(f, 0o644), os.Truncate(f, 40)); err != nil {
				t.Fatal(err)
			}
		}
	}
	const errorsFound = "restic reported errors: "
	for _, tc := range []struct {
		name                       string
		change                     func(*testing.T, *engine.Repo)
		readData                   bool
		result, code, opens, holds string
	}{
		{"healthy", func(*testing.T, *engine.Repo) {}, true, "pass", "", "", ""},
		{"a pack is gone", remove("data/*/*"), false, "fail", "check_errors", errorsFound, "does not exist"},
		{"a pack is cut", cut("data/*/*"), false, "fail", "check_errors", errorsFound, "unexpected file size"},
		{"a byte is wrong, not read", func(t *testing.T, r *engine.Repo) { flip(t, *r) }, false, "pass", "", "", ""},
		{"a byte is wrong", func(t *testing.T, r *engine.Repo) { flip(t, *r) }, true, "fail", "check_errors", errorsFound, "contains"},
		{"the index is gone", remove("index/*"), false, "fail", "check_errors", errorsFound, "not found in repository"},
		{"the index is cut", cut("index/*"), false, "fail", "check_errors", errorsFound, "error loading index"},
		{"the snapshot is cut", cut("snapshots/*"), false, "fail", "check_errors", errorsFound, "snapshot error"},
		{"the key is cut", cut("keys/*"), false, "fail", "check_errors", errorsFound, "invalid data returned"},
		{"the config is cut", cut("config"), false, "fail", "check_errors", errorsFound, "is damaged"},
		{"no repository", func(_ *testing.T, r *engine.Repo) { r.URL += "-elsewhere" }, false,
			"inconclusive", "repo_unreachable", "there is no repository at this location: ", "exit 10"},
		{"wrong password", func(_ *testing.T, r *engine.Repo) { r.Password = func() (string, error) { return "another", nil } }, false,
			"inconclusive", "repo_unreachable", "the repository refused the password: ", "exit 12"},
		// restic says the same about these two as about the two above, so a check
		// cannot tell them apart. RECORDS.md says so.
		{"the config is gone", remove("config"), false, "inconclusive", "repo_unreachable", "there is no repository at this location: ", "exit 10"},
		{"the keys are gone", remove("keys/*"), false, "inconclusive", "repo_unreachable", "the repository refused the password: ", "exit 12"},
		{"locked", lock, false, "inconclusive", "other", "the repository is locked by another process, and stayed locked for 2m: ", "already locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := realRepo(t, 1, 2)
			tc.change(t, &repo)
			eng := readDataEngine{engine.NewRestic(""), tc.readData}
			outcome(t, "real "+tc.name, context.Background(), eng, repo, tc.result, tc.code, tc.opens, tc.holds)
		})
	}
}

// readDataEngine checks with or without --read-data, whatever it is asked for.
type readDataEngine struct {
	*engine.Restic
	readData bool
}

func (e readDataEngine) Check(ctx context.Context, repo engine.Repo, _ bool) error {
	return e.Restic.Check(ctx, repo, e.readData)
}

// lock has a restic that is alive hold a lock on repo until the test ends.
func lock(t *testing.T, repo *engine.Repo) {
	holder := exec.Command("restic", "backup", "--stdin")
	holder.Env = append(os.Environ(), "RESTIC_REPOSITORY="+repo.URL, "RESTIC_PASSWORD=synthetic")
	stdin, err := holder.StdinPipe()
	if err == nil {
		err = holder.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = holder.Wait() })
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if locks, _ := os.ReadDir(filepath.Join(repo.URL, "locks")); len(locks) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock never came")
		}
	}
}

// TestRealResticCheckCutOff cancels a check that reads all data at one moment
// after the other. A repository with nothing wrong is never a fail, however the
// cancel comes out of restic. One with a wrong byte is a fail from the moment
// restic has named it, also when the check did not get to its end.
func TestRealResticCheckCutOff(t *testing.T) {
	named := regexp.MustCompile(`(?s)pack [0-9a-f]{64} contains .*signal terminated received`)
	for _, damaged := range []bool{false, true} {
		repo := realRepo(t, 6, 40)
		if damaged {
			flip(t, repo)
		}
		eng := readDataEngine{engine.NewRestic(""), true}
		start := time.Now()
		if err := eng.Check(context.Background(), repo, true); (err == nil) == damaged {
			t.Fatalf("damaged: %v, and the check ends with %v", damaged, err)
		}
		whole := time.Since(start)

		const moments = 40
		results := map[string]int{}
		cutOffFails := 0
		for i := range moments {
			ctx, cancel := context.WithCancel(context.Background())
			timer := time.AfterFunc(whole*time.Duration(i)/moments, cancel)
			c := Run(ctx, eng, repo, Params{Spec: testSpec(), HostID: "h_3f9c1a2b7e8d4c5f"})
			timer.Stop()
			cancel()
			valid(t, "real cut off", c)
			var code, reason string
			if c.Reason != nil {
				code, reason = *c.ReasonCode, *c.Reason
			}
			results[c.Result+" "+code]++
			found := named.MatchString(reason)
			switch {
			case c.Result == "fail" && !damaged, c.Result == "pass" && damaged, c.Result == "inconclusive" && (found || code != "cancelled"):
				t.Errorf("damaged: %v, cancelled after %v: %s %s: %s", damaged, whole*time.Duration(i)/moments, c.Result, code, reason)
			case c.Result == "inconclusive" && !strings.HasPrefix(reason, "the check was cancelled before it finished: "):
				t.Errorf("the reason does not open with the cause: %s", reason)
			case c.Result == "fail" && found:
				cutOffFails++
			}
		}
		t.Logf("damaged: %v, a whole check takes %v, results %v, cut off after the damage was named %d times", damaged, whole, results, cutOffFails)
		if results["inconclusive cancelled"] == 0 || damaged && cutOffFails == 0 {
			t.Errorf("damaged: %v, results %v, %d fails of a check that was cut off: the cancel never came at the moment this is about", damaged, results, cutOffFails)
		}
	}
}
