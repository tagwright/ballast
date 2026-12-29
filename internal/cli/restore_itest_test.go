//go:build integration

// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tagwright/ballast/internal/record"
)

// The real binary restores with real restic, from repositories that hold more than
// the files of one service. Every snapshot is saved as ballast saves it, or as
// another tool would. It needs restic and no Docker socket, see run-restic.sh.
func TestRealResticRestoreTakesTheRightSnapshot(t *testing.T) {
	type snapshot struct{ host, tags, day, text string }
	shared := map[string]string{"ballast.repo.path": "shared", "ballast.password-secret": "app-pw"}
	for _, tc := range []struct {
		name     string
		labels   map[string]string
		saved    []snapshot
		snapshot string
		want     string // the text that comes back, "" for an error and no file
		says     []string
	}{
		{"files of long ago and a dump of yesterday", nil,
			[]snapshot{{"app", "service=app,fs", "2025-01-01", "old files"}, {"app", "service=app,stream=db", "2026-12-25", "dump"}},
			"", "old files", []string{"2025-01-01T03:00:00Z", "2026-12-25T03:00:00Z", "--snapshot stream=db"}},
		{"the dump that the message names", nil,
			[]snapshot{{"app", "service=app,fs", "2025-01-01", "old files"}, {"app", "service=app,stream=db", "2026-12-25", "dump"}},
			"stream=db", "dump", nil},
		{"two services in one repository", shared,
			[]snapshot{{"app", "service=app,fs", "2026-12-24", "of app"}, {"web", "service=web,fs", "2026-12-25", "of web"}}, "", "of app", nil},
		{"only another service in the repository", shared,
			[]snapshot{{"web", "service=web,fs", "2026-12-25", "of web"}}, "", "", []string{`only for "web"`, "--snapshot"}},
		{"two hosts in one repository", nil,
			[]snapshot{{"app", "fs,host_id=h_aaaa", "2026-12-24", "of a"}, {"app", "fs,host_id=h_bbbb", "2026-12-25", "of b"}}, "", "of b", []string{"is from host h_bbbb", "from host h_aaaa"}},
		{"snapshots of a release that named no host", nil,
			[]snapshot{{"app", "ballast,service=app,project=p,fs", "2026-12-24", "older"}, {"app", "ballast,service=app,project=p,fs", "2026-12-25", "newer"}}, "", "newer", nil},
		{"a newer snapshot of another tool", nil,
			[]snapshot{{"app", "ballast,service=app,fs", "2026-12-24", "of app"}, {"nas", "", "2026-12-25", "of nas"}}, "", "of app", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t, ctr("app-1", "app", "running", tc.labels))
			h.env = []string{"PATH=" + os.Getenv("PATH"), "RESTIC_CACHE_DIR=" + h.dir + "/cache"}
			h.write("ballast.yml", "destinations:\n  local:\n    url: \""+h.dir+"/repos\"\ndefault_destination: local\n"+
				"secrets_dir: "+h.dir+"/secrets\nstate_dir: "+h.dir+"/state\n", 0o644)
			h.write("src/data", "", 0o644)
			repo, pw := "app", derived(t, "app")
			if tc.labels != nil {
				repo, pw = "shared", "the-real-password"
			}
			restic := func(args ...string) {
				t.Helper()
				cmd := exec.Command("restic", args...)
				cmd.Dir = filepath.Join(h.dir, "src")
				cmd.Env = append(os.Environ(), "TZ=UTC", "RESTIC_REPOSITORY="+filepath.Join(h.dir, "repos", repo), "RESTIC_PASSWORD="+pw, "RESTIC_CACHE_DIR="+h.dir+"/cache")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("restic %v: %v\n%s", args, err, out)
				}
			}
			restic("init")
			for _, s := range tc.saved {
				h.write("src/data", s.text, 0o644)
				args := []string{"backup", "--host", s.host, "--time", s.day + " 03:00:00", "data"}
				if s.tags != "" {
					args = append(args, "--tag", s.tags)
				}
				restic(args...)
			}

			args := []string{"restore", "app", "--target", h.dir + "/out"}
			if tc.snapshot != "" {
				args = append(args, "--snapshot", tc.snapshot)
			}
			r := h.run(args...)
			got, err := os.ReadFile(filepath.Join(h.dir, "out/data"))
			if string(got) != tc.want || (err == nil) != (tc.want != "") || (r.exit == 0) != (tc.want != "") {
				t.Errorf("exit %d, restored %q, want %q\n%v", r.exit, got, tc.want, r)
			}
			if tc.says == nil && strings.TrimSpace(r.stderr) != "" {
				t.Errorf("stderr is %q, want nothing", r.stderr)
			}
			says(t, "stderr", r.stderr, tc.says...)
		})
	}
}

// The real binary checks the repository of an app whose container is gone, with
// real restic. Its records go on where those from before it went end.
func TestRealResticCheckWithoutTheContainer(t *testing.T) {
	var h *host
	setup := func(containers ...map[string]any) {
		was := h
		h = newHost(t, containers...)
		if was != nil {
			h.dir = was.dir // the same repository and records, and other containers
		}
		h.write("ballast.yml", "destinations:\n  local:\n    url: \""+h.dir+"/repos\"\ndefault_destination: local\n"+
			"secrets_dir: "+h.dir+"/secrets\nstate_dir: "+h.dir+"/state\n", 0o644)
		h.env = []string{"PATH=" + os.Getenv("PATH"), "RESTIC_CACHE_DIR=" + h.dir + "/cache"}
	}
	setup(ctr("app-1", "app", "running", map[string]string{"ballast.repo.path": "apps/app"}))
	repo := filepath.Join(h.dir, "repos/apps/app")
	h.write("src/data", strings.Repeat("what the app had saved. ", 4096), 0o644)
	for _, args := range [][]string{{"init"}, {"backup", "--host", "app", "--tag", "service=app,fs", h.dir + "/src/data"}} {
		cmd := exec.Command("restic", args...)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+repo, "RESTIC_PASSWORD="+derived(t, "app"), "RESTIC_CACHE_DIR="+h.dir+"/cache")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v: %v\n%s", args, err, out)
		}
	}
	check := func(what, result, method, repoID string, args ...string) {
		t.Helper()
		r := h.run(append([]string{"check", "app", "--json"}, args...)...)
		var c record.Check
		if err := json.Unmarshal([]byte(r.stdout), &c); err != nil {
			t.Fatalf("%s: %v\n%v", what, err, r)
		}
		if c.Result != result || c.Method != method || c.RepoID != repoID || c.Service != "app" || (r.exit == 0) != (result == "pass") {
			t.Errorf("%s: exit %d, %s, want %s of %s with method %s", what, r.exit, r.stdout, result, repoID, method)
		}
		written, err := os.ReadFile(filepath.Join(h.dir, "state/checks/app", c.CheckID+".json"))
		if err != nil || string(written) != r.stdout {
			t.Errorf("%s: the record in state_dir is %q, %v", what, written, err)
		}
		t.Logf("%s: %s", what, r.stdout)
	}
	check("with the container", "pass", "metadata", "local:apps/app")
	setup()
	gone := []string{"--destination", "local", "--repo-path", "apps/app"}
	check("without it", "pass", "metadata", "local:apps/app", gone...)
	check("a wrong path", "inconclusive", "metadata", "local:apps/ap", "--destination", "local", "--repo-path", "apps/ap")
	if _, err := os.Stat(filepath.Join(h.dir, "repos/apps/ap")); !os.IsNotExist(err) {
		t.Errorf("a check of a wrong path made something there: %v", err)
	}

	packs, _ := filepath.Glob(filepath.Join(repo, "data/*/*"))
	if len(packs) == 0 {
		t.Fatal("the repository has no packs")
	}
	for _, pack := range packs {
		body, err := os.ReadFile(pack)
		if err != nil {
			t.Fatal(err)
		}
		body[len(body)/2] ^= 0xff
		if err := os.Chmod(pack, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pack, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check("a damaged pack, read", "fail", "read-data", "local:apps/app", append(gone, "--read-data")...)
}
