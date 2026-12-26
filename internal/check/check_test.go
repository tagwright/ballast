// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package check

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// fakeEngine drives the outcome mapping: it returns checkErr from Check and
// records the readData it was called with.
type fakeEngine struct {
	checkErr error
	version  string
	gotRead  bool
	called   bool
}

func (f *fakeEngine) Check(_ context.Context, _ engine.Repo, readData bool) error {
	f.called = true
	f.gotRead = readData
	return f.checkErr
}

func (f *fakeEngine) Name() string { return "restic" }

func (f *fakeEngine) Version(context.Context) string { return f.version }

func testSpec() *discovery.BackupSpec {
	return &discovery.BackupSpec{
		Service:       "librespeed-ts",
		Destination:   "local",
		RepoPath:      "librespeed-ts",
		ContainerName: "librespeed-ts",
		ContainerID:   "deadbeef",
	}
}

func fixedClock() func() time.Time {
	t := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	step := 0
	return func() time.Time {
		// started, then finished 1500ms later.
		out := t.Add(time.Duration(step) * 1500 * time.Millisecond)
		step++
		return out
	}
}

func TestRun_PassMetadata(t *testing.T) {
	eng := &fakeEngine{checkErr: nil, version: "0.17.0"}
	c := Run(context.Background(), eng, engine.Repo{}, Params{
		Spec:        testSpec(),
		HostID:      "h_abc",
		RuntimeName: "docker",
		Version:     "1.2.3",
		Trigger:     "schedule",
		ReadData:    false,
		Now:         fixedClock(),
	})

	if !eng.called || eng.gotRead {
		t.Fatalf("expected Check called with readData=false, called=%v read=%v", eng.called, eng.gotRead)
	}
	if c.Record != record.CheckRecordType {
		t.Errorf("record = %q, want %q", c.Record, record.CheckRecordType)
	}
	if c.Result != "pass" {
		t.Errorf("result = %q, want pass", c.Result)
	}
	if c.Reason != nil || c.ReasonCode != nil {
		t.Errorf("pass must carry null reason/reason_code, got %v / %v", c.Reason, c.ReasonCode)
	}
	if c.Method != record.CheckMethodMetadata {
		t.Errorf("method = %q, want %q", c.Method, record.CheckMethodMetadata)
	}
	if c.DurationMs != 1500 {
		t.Errorf("duration_ms = %d, want 1500", c.DurationMs)
	}
	if c.Engine.Version != "0.17.0" {
		t.Errorf("engine version = %q, want 0.17.0", c.Engine.Version)
	}
	if c.RepoID != "local:librespeed-ts" {
		t.Errorf("repo_id = %q, want local:librespeed-ts", c.RepoID)
	}
}

func TestRun_ReadDataMethod(t *testing.T) {
	eng := &fakeEngine{}
	c := Run(context.Background(), eng, engine.Repo{}, Params{
		Spec: testSpec(), ReadData: true, Now: fixedClock(),
	})
	if !eng.gotRead {
		t.Errorf("expected Check called with readData=true")
	}
	if c.Method != record.CheckMethodReadData {
		t.Errorf("method = %q, want %q", c.Method, record.CheckMethodReadData)
	}
}

// scriptEngine is the real restic driver over a shell script, for whatever
// command body stands in for. An unlock always works. The script says when it is
// under way through the file ready.
func scriptEngine(t *testing.T, body string) (eng *engine.Restic, ready string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "restic")
	ready = filepath.Join(dir, "ready")
	script := "#!/bin/sh\ncase \"$1\" in version) echo 'restic 0.20.0 compiled'; exit;; unlock) exit;; esac\n" +
		"on_term() { trap \"$1\" TERM; : > '" + ready + "'; while :; do sleep 0.05; done; }\n" + body + "\n"
	testscript.Write(t, bin, script)
	return engine.NewRestic(bin), ready
}

// valid checks c against what ballast.check.v1 says about a result, its code and
// its reason, and writes it to BALLAST_RECORD_OUT, if that is set, for a pass
// with the schema itself.
func valid(t *testing.T, name string, c *record.Check) {
	t.Helper()
	if c.Result == "pass" {
		if c.Reason != nil || c.ReasonCode != nil {
			t.Errorf("a pass with the reason %v and the code %v", c.Reason, c.ReasonCode)
		}
	} else if c.Reason == nil || *c.Reason == "" || c.ReasonCode == nil {
		t.Fatalf("a %s without a reason or a code", c.Result)
	} else {
		if !slices.Contains([]string{"check_errors", "repo_unreachable", "cancelled", "other"}, *c.ReasonCode) {
			t.Errorf("the code %q is not in the contract", *c.ReasonCode)
		}
		if len(*c.Reason) > 4096 || !utf8.ValidString(*c.Reason) {
			t.Errorf("a reason of %d bytes, valid UTF-8: %v", len(*c.Reason), utf8.ValidString(*c.Reason))
		}
	}
	dir := os.Getenv("BALLAST_RECORD_OUT")
	if dir == "" {
		return
	}
	data, err := record.MarshalCheck(c)
	if err == nil {
		err = errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "check-"+strings.ReplaceAll(name, " ", "-")+".json"), data, 0o644))
	}
	if err != nil {
		t.Fatal(err)
	}
}

// What restic 0.20.0 prints, which TestRealResticCheckRecords has from restic
// itself.
const (
	packGone    = "pack 46f74c8cae1c57d06d12b5bb89e5dda618c0885149cc47b72db317587f54dd8b: does not exist"
	packDamaged = "pack a93752ff9702782c6cb0ae61d409a6d67acd74dcfe562805271a3ae192d434c7 contains 1 errors: [blob 8e403d12: ciphertext verification failed]"
	gotTerm     = "\rsignal terminated received, cleaning up "
	refused     = "unexpected HTTP response (403): 403 Forbidden"
	lockLost    = "Fatal: failed to refresh lock in time"
)

// The causes a reason opens with when a check did not get to a verdict.
const (
	notOpened = "restic could not open the repository: "
	notLocked = "restic could not lock the repository: "
	noVerdict = "restic ended without a verdict on the repository: "
	lostLock  = "restic could not keep its lock on the repository, and stopped: "
)

// TestRun_Outcomes runs the check over a real child process for every way it can
// end. A repository with errors in it is a fail, whatever ended the check after
// restic had named them. One that nobody looked at is inconclusive, and its
// reason opens with the cause and goes on with restic's own message.
func TestRun_Outcomes(t *testing.T) {
	const (
		runs    = iota // to its end
		cancels        // the context is cancelled once the child is under way
		expires        // the context has a limit of 2 seconds
	)
	say := func(lines ...string) string {
		return "cat >&2 <<'END'\n" + strings.Join(lines, "\n") + "\nEND\n"
	}
	// whenStopped prints first, waits for the SIGTERM, prints then and exits.
	whenStopped := func(first, then string, exit int) string {
		return first + "stopped() {\n" + then + "exit " + strconv.Itoa(exit) + "\n}\non_term stopped"
	}
	for _, tc := range []struct {
		name   string
		ctx    int
		body   string
		result string
		code   string
		opens  string
		holds  string
	}{
		{"no errors", runs, "exit 0", "pass", "", "", ""},

		{"a pack is gone", runs, say(packGone, "", "Fatal: repository contains errors") + "exit 1",
			"fail", "check_errors", "restic reported errors: ", packGone},
		{"a key file is damaged", runs, say("Fatal: LoadRaw(<key/a5a45bf701>): invalid data returned") + "exit 1",
			"fail", "check_errors", "restic reported errors: ", "invalid data returned"},
		{"the config file is damaged", runs, say("Fatal: config or key d91e6e598f44 is damaged: ciphertext verification failed") + "exit 1",
			"fail", "check_errors", "restic reported errors: ", "is damaged"},
		{"the config file is empty", runs, say("config file has zero size, invalid repository?", "main.runCheck") + "exit 1",
			"fail", "check_errors", "restic reported errors: ", "zero size"},
		{"the backend goes in the middle", runs, say("List(data) failed: "+refused, refused, packGone, "Fatal: repository contains errors") + "exit 1",
			"fail", "check_errors", "restic reported errors: ", "List(data) failed"},

		{"a backend that refuses", runs, say("Stat(<config/>) failed: "+refused, "Fatal: unable to open config file: "+refused, "rest:https://backup.example.invalid/") + "exit 1",
			"inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"a backend that refuses the config", runs, say("Fatal: config cannot be loaded: "+refused) + "exit 1",
			"inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"a backend that refuses the keys", runs, say("Load(<key/8695ccdd05>, 0, 0) failed: "+refused, "Fatal: "+refused) + "exit 1",
			"inconclusive", "repo_unreachable", notOpened, "403 Forbidden"},
		{"a host that does not answer", runs, say("Fatal: unable to open repository at sftp:nas:/repo: unable to start the sftp session, error: EOF") + "exit 1",
			"inconclusive", "repo_unreachable", notOpened, "sftp session"},
		{"more tries than a reason holds", runs, "i=0; while [ $i -lt 200 ]; do echo 'Stat(<config/>) returned error, retrying after 60s: connection refused' >&2; i=$((i+1)); done; " +
			"echo 'Fatal: unable to open config file: connection refused' >&2; exit 1",
			"inconclusive", "repo_unreachable", notOpened, "[truncated]"},
		{"a backend that takes no lock", runs, say("Save(<lock/16e0becbd3>) failed: "+refused, "unable to create lock in backend: "+refused) + "exit 1",
			"inconclusive", "other", notLocked, "403 Forbidden"},
		{"a lock file is damaged", runs, say("Fatal: invalid lock file: LoadRaw(<lock/0123456789>): invalid data returned") + "exit 1",
			"inconclusive", "other", notLocked, "invalid lock file"},
		{"a backend that goes before the check begins", runs, say("List(snapshot) failed: "+refused, refused) + "exit 1",
			"inconclusive", "other", noVerdict, "List(snapshot) failed"},
		{"an exit code of a later restic", runs, say("Fatal: something new") + "exit 13",
			"inconclusive", "other", noVerdict, "something new"},
		{"the lock is lost", runs, say("unable to refresh lock: "+refused, lockLost, "context canceled") + "exit 130",
			"inconclusive", "other", lostLock, "unable to refresh lock"},
		{"the lock is lost, and then packs are missing", runs, say("failed to refresh stale lock: "+refused, packGone, "context canceled") + "exit 130",
			"inconclusive", "other", lostLock, "failed to refresh stale lock"},
		{"a damaged pack, then the lock is lost", runs, say(packDamaged, lockLost, "context canceled") + "exit 130",
			"fail", "check_errors", "restic reported errors: ", packDamaged},
		{"more errors than a reason holds", runs, "i=0; while [ $i -lt 200 ]; do echo '" + packGone + "é' >&2; i=$((i+1)); done; exit 1",
			"fail", "check_errors", "restic reported errors: ", "[truncated]"},
		{"a message that is not UTF-8", runs, `printf 'Fatal: caf\351\n' >&2; exit 1`,
			"inconclusive", "repo_unreachable", notOpened, "Fatal: caf�"},

		{"no repository", runs, say("Fatal: repository does not exist: unable to open config file: stat /repo/config: no such file or directory") + "exit 10",
			"inconclusive", "repo_unreachable", "there is no repository at this location: ", "stat /repo/config"},
		{"locked", runs, say("unable to create lock in backend: repository is already locked by PID 541 on db by root (UID 0, GID 0)") + "exit 11",
			"inconclusive", "other", "the repository is locked by another process, and stayed locked for 2m: ", "PID 541 on db"},
		{"wrong password", runs, say("Fatal: wrong password or no key found") + "exit 12",
			"inconclusive", "repo_unreachable", "the repository refused the password: ", "wrong password or no key found"},
		{"no memory", runs, say("fatal error: failed to reserve page summary memory", "", "runtime stack:") + "exit 2",
			"inconclusive", "other", "restic crashed before it finished: ", "page summary memory"},
		{"killed", runs, "kill -9 $$",
			"inconclusive", "other", "restic was killed before it finished: ", "killed"},
		{"interrupted by someone else", runs, say("\rsignal interrupt received, cleaning up ", "context canceled") + "exit 130",
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "exit 130"},
		{"interrupted by someone else while it opens the key", runs, say("\rsignal interrupt received, cleaning up ", "Fatal: wrong password or no key found") + "exit 12",
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "exit 12"},
		{"interrupted by someone else while it reads the config", runs, say("\rsignal interrupt received, cleaning up ", "Fatal: unable to open config file: context canceled") + "exit 1",
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "exit 1"},
		// As long as ballast waits for the end of the output, and a little more.
		{"something it started keeps its output open", runs, "sleep 33 & exit 0",
			"inconclusive", "other", "restic ended without an error, but something it had started kept its output open for 30s more", "restic check: exit 0: "},
		{"interrupted without a word", runs, "exit 130",
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "exit 130"},

		{"cancelled", cancels, "on_term -",
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "restic check"},
		{"out of time", expires, "on_term -",
			"inconclusive", "cancelled", "the check ran out of time after 2s: ", "restic check"},
		{"cancelled while it reads the config", cancels, whenStopped("", say(gotTerm, "Fatal: unable to open config file: context canceled"), 1),
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "unable to open config file"},
		{"out of time while it opens the key", expires, whenStopped("", say(gotTerm, "Fatal: wrong password or no key found"), 12),
			"inconclusive", "cancelled", "the check ran out of time after 2s: ", "exit 12"},
		{"cancelled while it lists the packs", cancels, whenStopped("", say(gotTerm, "context canceled", packGone, "context canceled"), 130),
			"inconclusive", "cancelled", "the check was cancelled before it finished: ", "exit 130"},

		{"a damaged pack, then cancelled", cancels, whenStopped(say(packDamaged), say(gotTerm, "context canceled"), 130),
			"fail", "check_errors", "restic reported errors: ", packDamaged},
		{"a damaged tree, then out of time", expires, whenStopped(say("error for tree 6c95fbdd:", "  id 6c95fbdd8dcc not found in repository"), say(gotTerm, "context canceled"), 130),
			"fail", "check_errors", "restic reported errors: ", "error for tree 6c95fbdd"},
		{"a damaged snapshot, then killed", runs, say("snapshot error b093264e4dec: failed to load snapshot b093264e: invalid data returned") + "kill -9 $$",
			"fail", "check_errors", "restic reported errors: ", "snapshot error b093264e4dec"},
		{"its verdict comes as the signal does", cancels, whenStopped("", say(gotTerm, "Fatal: repository contains errors"), 1),
			"fail", "check_errors", "restic reported errors: ", "repository contains errors"},
		{"an exit of its own as the time runs out", cancels, whenStopped("", say("Fatal: config cannot be loaded: invalid data in config file, too short"), 1),
			"fail", "check_errors", "restic reported errors: ", "invalid data in config file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The script is written first: a child another test starts meanwhile
			// would have it open, and a file open for writing does not run.
			eng, ready := scriptEngine(t, tc.body)
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			if tc.ctx == expires {
				ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			}
			defer cancel()
			if tc.ctx == cancels {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(ready); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			outcome(t, tc.name, ctx, eng, testRepo(), tc.result, tc.code, tc.opens, tc.holds)
		})
	}

	t.Run("no restic", func(t *testing.T) {
		outcome(t, "no restic", context.Background(), engine.NewRestic(filepath.Join(t.TempDir(), "restic")), testRepo(),
			"inconclusive", "other", "restic could not be started: ", "no such file or directory")
	})
	t.Run("no password", func(t *testing.T) {
		eng, _ := scriptEngine(t, "exit 0")
		repo := engine.Repo{Password: func() (string, error) { return "", errors.New("no master secret") }}
		outcome(t, "no password", context.Background(), eng, repo,
			"inconclusive", "other", "restic could not be started: ", "no master secret")
	})
}

func testRepo() engine.Repo {
	return engine.Repo{URL: "/repo", Password: func() (string, error) { return "synthetic", nil }}
}

// outcome runs one check and compares its record.
func outcome(t *testing.T, name string, ctx context.Context, eng Engine, repo engine.Repo, result, code, opens, holds string) {
	t.Helper()
	c := Run(ctx, eng, repo, Params{Spec: testSpec(), HostID: "h_3f9c1a2b7e8d4c5f"})
	valid(t, name, c)
	var gotCode, reason string
	if c.Reason != nil {
		gotCode, reason = *c.ReasonCode, *c.Reason
	}
	t.Logf("%s, %q: %s", c.Result, gotCode, reason)
	if c.Result != result || gotCode != code {
		t.Errorf("%s with %q, want %s with %q. Its reason: %s", c.Result, gotCode, result, code, reason)
	}
	if !strings.HasPrefix(reason, opens) || !strings.Contains(reason, holds) {
		t.Errorf("reason = %q, want it to open with %q and to hold %q", reason, opens, holds)
	}
}

func TestBounded_TruncatesAtUTF8Boundary(t *testing.T) {
	// A long run of a multi-byte rune, so a naive byte cut could split one.
	long := strings.Repeat("é", 5000) // 2 bytes each => 10000 bytes
	got := bounded(long)
	if len(got) > reasonMaxBytes {
		t.Errorf("bounded length = %d, want <= %d", len(got), reasonMaxBytes)
	}
	if !utf8ValidString(got) {
		t.Errorf("bounded output is not valid UTF-8")
	}
	if !strings.HasSuffix(got, "[truncated]") {
		t.Errorf("bounded output should note truncation, got tail %q", tail(got))
	}
	// A short reason is returned unchanged.
	if bounded("short") != "short" {
		t.Errorf("bounded mangled a short reason")
	}
}

func utf8ValidString(s string) bool {
	for _, r := range s {
		if r == '�' {
			// range yields U+FFFD for an invalid sequence; a literal replacement
			// char in the input would also trip this, which the test never uses.
			return false
		}
	}
	return true
}

func tail(s string) string {
	if len(s) < 20 {
		return s
	}
	return s[len(s)-20:]
}
