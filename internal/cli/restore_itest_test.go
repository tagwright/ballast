//go:build integration

// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
