// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

package check

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/testdata/testscript"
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

// flip changes one byte in the middle of the largest pack of repo, and returns
// that pack.
func flip(t *testing.T, repo engine.Repo) (largest string) {
	t.Helper()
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
	return largest
}

// serve puts repo behind restic's REST protocol, for a backend that can fail. Once
// fails says so for a request, it and every later one gets the answer status, or
// has its connection cut when that is 0.
func serve(t *testing.T, repo *engine.Repo, status int, fails func(method, path string) bool) {
	t.Helper()
	dir := repo.URL
	var failed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		if failed.Load() || fails(r.Method, path) {
			failed.Store(true)
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
			return
		}
		kind, id, _ := strings.Cut(path, "/")
		file := filepath.Join(dir, kind, id)
		if kind == "data" && id != "" {
			file = filepath.Join(dir, kind, id[:2], id)
		}
		switch {
		case r.Method == http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err = errors.Join(err, os.WriteFile(file, body, 0o600)); err != nil {
				t.Error(err)
			}
		case r.Method == http.MethodDelete:
			_ = os.Remove(file)
		case kind != "config" && id == "":
			type entry struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
			}
			list := []entry{}
			_ = filepath.WalkDir(file, func(_ string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if info, err := d.Info(); err == nil {
						list = append(list, entry{d.Name(), info.Size()})
					}
				}
				return nil
			})
			w.Header().Set("Content-Type", "application/vnd.x.restic.rest.v2")
			_ = json.NewEncoder(w).Encode(list)
		default:
			http.ServeFile(w, r, file)
		}
	}))
	t.Cleanup(srv.Close)
	repo.URL = "rest:" + srv.URL + "/"
}

// TestRealResticCheckRecords holds the records against what the real restic says
// about a repository that is locked, gone, damaged or not opened with the
// password, and about a backend that does not answer.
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
	cutTo := func(size int64, pattern string) func(*testing.T, *engine.Repo) {
		return func(t *testing.T, repo *engine.Repo) {
			f := repoFiles(t, *repo, pattern)[0]
			if err := errors.Join(os.Chmod(f, 0o644), os.Truncate(f, size)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cut := func(pattern string) func(*testing.T, *engine.Repo) { return cutTo(40, pattern) }
	never := func(string, string) bool { return false }
	always := func(string, string) bool { return true }
	// at is the request for the file or list at path, or for any file below it.
	at := func(method, path string) func(string, string) bool {
		return func(m, p string) bool {
			return m == method && (p == path || strings.HasSuffix(path, "/") && strings.HasPrefix(p, path))
		}
	}
	behind := func(status int, fails func(method, path string) bool) func(*testing.T, *engine.Repo) {
		return func(t *testing.T, repo *engine.Repo) { serve(t, repo, status, fails) }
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
		{"the config is cut short", cutTo(10, "config"), false, "fail", "check_errors", errorsFound, "invalid data in config file"},
		{"the config is empty", cutTo(0, "config"), false, "fail", "check_errors", errorsFound, "config file has zero size"},
		{"a lock file is cut", func(t *testing.T, r *engine.Repo) {
			id := strings.Repeat("0123456789abcdef", 4)
			if err := os.WriteFile(filepath.Join(r.URL, "locks", id), []byte("not a lock"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false, "inconclusive", "other", notLocked, "invalid lock file"},

		{"behind a server", behind(200, never), true, "pass", "", "", ""},
		{"behind a server, a byte is wrong", func(t *testing.T, r *engine.Repo) { flip(t, *r); serve(t, r, 200, never) }, true,
			"fail", "check_errors", errorsFound, "contains"},
		{"behind a server, the key is cut", func(t *testing.T, r *engine.Repo) { cut("keys/*")(t, r); serve(t, r, 200, never) }, false,
			"fail", "check_errors", errorsFound, "invalid data returned"},
		{"the backend is down", func(t *testing.T, r *engine.Repo) {
			serve(t, r, 0, always)
			// restic goes on trying for 15 minutes. The design before that one
			// gives up after ten tries, with the same words.
			r.Env = map[string]string{"RESTIC_FEATURES": "backend-error-redesign=false"}
		}, false, "inconclusive", "repo_unreachable", notOpened, "EOF"},
		{"the backend refuses the login", behind(401, always), false, "inconclusive", "repo_unreachable", notOpened, "401 Unauthorized"},
		{"the backend refuses access", behind(403, always), false, "inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"the backend refuses the keys", behind(403, at("GET", "keys")), false, "inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"the backend refuses one key", behind(403, at("GET", "keys/")), false, "inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"the backend refuses the config", behind(403, at("GET", "config")), false, "inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"the backend refuses a lock", behind(403, at("POST", "locks/")), false, "inconclusive", "other", notLocked, "403 Forbidden"},
		{"the backend stops before the snapshots", behind(403, at("GET", "snapshots")), false, "inconclusive", "other", noVerdict, "403 Forbidden"},
		// From here on restic calls what it cannot read an error in the
		// repository, and gives its verdict. RECORDS.md says so.
		{"the backend stops before the index", behind(403, at("GET", "index")), false, "fail", "check_errors", errorsFound, "403 Forbidden"},
		{"the backend stops before the packs", behind(403, at("GET", "data")), false, "fail", "check_errors", errorsFound, "403 Forbidden"},
		{"the backend stops as the packs are read", behind(403, at("GET", "data/")), true, "fail", "check_errors", errorsFound, "403 Forbidden"},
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
		// The name of a lock is its ID, 64 characters. A longer one is a lock that
		// restic is still writing.
		if locks, _ := filepath.Glob(filepath.Join(repo.URL, "locks", strings.Repeat("?", 64))); len(locks) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock never came")
		}
	}
}

// cancelOn is a restic that calls cancel as soon as it has printed a line that
// matches word, and otherwise is the real one. told says whether it has, once the
// check is over.
func cancelOn(t *testing.T, word *regexp.Regexp, cancel func()) (eng readDataEngine, told func() bool) {
	t.Helper()
	dir := t.TempDir()
	bin, said := filepath.Join(dir, "restic"), filepath.Join(dir, "said")
	// The exec leaves restic the process that gets the signal. Both copies end with
	// it, and the engine reads until they do.
	testscript.Write(t, bin, `#!/bin/sh
mkfifo "$0.$$.out" "$0.$$.err"
tee -a '`+said+`' <"$0.$$.out" &
tee -a '`+said+`' <"$0.$$.err" >&2 &
exec restic "$@" >"$0.$$.out" 2>"$0.$$.err"
`)
	if err := syscall.Mkfifo(said, 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := os.OpenFile(said, os.O_RDWR, 0) // also to write, so that it does not end between two commands
	if err != nil {
		t.Fatal(err)
	}
	heard, done := false, make(chan struct{})
	go func() {
		defer close(done)
		for scan := bufio.NewScanner(lines); scan.Scan(); {
			if !heard && word.MatchString(scan.Text()) {
				heard = true
				cancel()
			}
		}
	}()
	return readDataEngine{engine.NewRestic(bin), true}, func() bool {
		_ = lines.Close()
		<-done
		return heard
	}
}

// TestRealResticCheckCutOff cancels a check that reads all data at one moment
// after the other: before it starts, and as soon as restic has said each of the
// things it says on its way. A repository with nothing wrong is never a fail, however
// the cancel comes out of restic. One with a wrong byte is a fail from the moment
// restic has named it, also when the check did not get to its end.
//
// How much restic still does after a cancel is chance, so any of those checks can get
// to its end. One more check of each repository cannot, because one pack never comes.
func TestRealResticCheckCutOff(t *testing.T) {
	named := regexp.MustCompile(`(?s)pack [0-9a-f]{64} contains .*signal terminated received`)
	const allData, damage = "^read all data", "^pack [0-9a-f]{64} contains "
	for _, damaged := range []bool{false, true} {
		repo := realRepo(t, 6, 40)
		wrong := ""
		words := []string{"", "^create exclusive lock", "^load indexes", "^check all packs", "^check snapshots, trees and blobs", allData}
		if damaged {
			wrong = flip(t, repo)
			words = append(words, damage)
		}
		eng := readDataEngine{engine.NewRestic(""), true}
		if err := eng.Check(context.Background(), repo, true); (err == nil) == damaged {
			t.Fatalf("damaged: %v, and the check ends with %v", damaged, err)
		}

		results := map[string]int{}
		cutOffFails := 0
		cutOff := func(repo engine.Repo, word string) string {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if word == "" {
				cancel()
			}
			eng, told := cancelOn(t, regexp.MustCompile(word), cancel)
			c := Run(ctx, eng, repo, Params{Spec: testSpec(), HostID: "h_3f9c1a2b7e8d4c5f"})
			if !told() && word != "" {
				t.Errorf("damaged: %v, restic never said %q, so nothing cancelled the check", damaged, word)
			}
			valid(t, "real cut off", c)
			var code, reason string
			if c.Reason != nil {
				code, reason = *c.ReasonCode, *c.Reason
			}
			results[c.Result+" "+code]++
			found := named.MatchString(reason)
			switch {
			case c.Result == "fail" && !damaged, c.Result == "pass" && damaged, c.Result == "inconclusive" && (found || code != "cancelled"),
				c.Result != "fail" && word == damage:
				t.Errorf("damaged: %v, cancelled at %q: %s %s: %s", damaged, word, c.Result, code, reason)
			case c.Result == "inconclusive" && !strings.HasPrefix(reason, "the check was cancelled before it finished: "):
				t.Errorf("the reason does not open with the cause: %s", reason)
			case c.Result == "fail" && found:
				cutOffFails++
			}
			return c.Result
		}
		const moments = 40
		for i := range moments {
			cutOff(repo, words[i%len(words)])
		}

		// The pack that never comes is a large one, so it has files in it and is not
		// read before restic reads all data.
		var never string
		for _, pack := range repoFiles(t, repo, "data/*/*") {
			if info, err := os.Stat(pack); err != nil {
				t.Fatal(err)
			} else if pack != wrong && info.Size() > 1<<20 {
				never = "data/" + filepath.Base(pack)
			}
		}
		over := make(chan struct{})
		behind := repo
		serve(t, &behind, 200, func(_, path string) bool {
			if path == never {
				<-over
			}
			return false
		})
		before := cutOffFails
		result := cutOff(behind, words[len(words)-1])
		close(over)
		if want := map[bool]string{false: "inconclusive", true: "fail"}[damaged]; result != want || damaged && cutOffFails == before {
			t.Errorf("damaged: %v, a check that cannot get to its end is %s, want %s and restic's word that it was cut off", damaged, result, want)
		}

		t.Logf("damaged: %v, results %v, cut off after the damage was named %d times", damaged, results, cutOffFails)
		if results["inconclusive cancelled"] == 0 || damaged && cutOffFails == 0 {
			t.Errorf("damaged: %v, results %v, %d fails of a check that was cut off: the cancel never came at the moment this is about", damaged, results, cutOffFails)
		}
	}
}
