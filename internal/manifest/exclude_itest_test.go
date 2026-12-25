// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRealResticExcludes backs one tree up with real restic for each set of
// patterns, and compares what is not in the snapshot with what the excluder
// covers. They have to be the same files: one restic keeps out and the excluder
// does not know of fails a good backup, and one the excluder covers without
// restic keeping it out can hide a loss. test/integration/run-restic.sh runs it.
func TestRealResticExcludes(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Fatal("restic is not on PATH, run test/integration/run-restic.sh")
	}
	const tag = "Signature: 8a477f597d28d172789f06886806bc55"
	dir := t.TempDir()
	root := filepath.Join(dir, "vol")
	for name, body := range map[string]string{
		"a": "a", "x.log": "x", "keep.log": "x", "a.log/in": "x", ".hidden": "x", "brackets[1]": "x", "back\\slash": "x", "sp ace": "x",
		"cache/x": "x", "cache/keep/y": "x", "one/cache/x": "x", "one/two/trash/x": "x", "one/trash/x": "x", "trash/x": "x", "trashx": "x",
		"tagged/CACHEDIR.TAG": tag, "tagged/x": "x", "tagged/in/CACHEDIR.TAG": tag, "tagged/in/y": "x",
		"longer/CACHEDIR.TAG": tag + "\n# more", "longer/x": "x", "short/CACHEDIR.TAG": tag[:20], "short/x": "x",
		"nosig/CACHEDIR.TAG": "", "nosig/x": "x", "caf\xe9.txt": "x", "caf\xe9.log": "x", "日本.log": "x",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "RESTIC_REPOSITORY="+filepath.Join(dir, "repo"), "RESTIC_PASSWORD=synthetic", "RESTIC_CACHE_DIR="+filepath.Join(dir, "restic-cache"))
	restic := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("restic", args...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic %q: %v\n%s", args, err, stderr.String())
		}
		return out
	}
	restic("init")

	for _, tc := range []struct {
		patterns []string
		caches   bool
	}{
		{nil, false}, {nil, true},
		{[]string{"*.log"}, true}, {[]string{"*.log", "!keep.log"}, false}, {[]string{"!keep.log", "*.log"}, false},
		{[]string{"cache"}, false}, {[]string{root + "/cache"}, false}, {[]string{root + "/cache/"}, false}, {[]string{"/cache"}, false},
		{[]string{"cache", "!cache/keep"}, false}, {[]string{"cache/*", "!cache/keep"}, false},
		{[]string{root + "/**/trash"}, false}, {[]string{root + "/*/trash"}, false}, {[]string{"one/**"}, false}, {[]string{"**/one/**/x"}, false},
		{[]string{"one/trash"}, false}, {[]string{"./trash"}, false}, {[]string{"one//trash"}, false}, {[]string{"trash*"}, false}, {[]string{"trash?"}, false},
		{[]string{".*"}, false}, {[]string{"?"}, false}, {[]string{"brackets[1]"}, false}, {[]string{`brackets\[1\]`}, false}, {[]string{"[a-b]"}, false}, {[]string{"[^a]"}, false},
		{[]string{`back\\slash`}, false}, {[]string{"sp ace"}, false}, {[]string{"caf?.txt"}, false}, {[]string{"caf\xe9.*"}, false}, {[]string{"日?.log"}, false},
		{[]string{"", "x.log"}, false}, {[]string{"*"}, false}, {[]string{"vol/a"}, false}, {[]string{"!*", "a"}, true},
		{[]string{"CACHEDIR.TAG"}, true}, {[]string{"**"}, false},
	} {
		args := []string{"backup", "--json"}
		for _, p := range tc.patterns {
			args = append(args, "--exclude", p)
		}
		if tc.caches {
			args = append(args, "--exclude-caches")
		}
		var id string
		for line := range bytes.Lines(restic(append(args, root)...)) {
			var msg struct {
				ID string `json:"snapshot_id"`
			}
			if err := json.Unmarshal(line, &msg); err != nil {
				t.Fatal(err)
			}
			id += msg.ID
		}
		saved := map[string]int{}
		for line := range bytes.Lines(restic("ls", "--json", id)) {
			var node struct{ Type, Path string }
			if err := json.Unmarshal(line, &node); err != nil {
				t.Fatal(err)
			}
			if node.Type == "file" {
				saved[node.Path]++
			}
		}

		// What Build keeps when the snapshot has none of the covered files is
		// what the excluder does not cover.
		loc := filepath.Join(t.TempDir(), "m.json")
		_, err := Build(context.Background(), Backup{Roots: []string{root}, Excludes: tc.patterns, ExcludeCaches: tc.caches,
			Saved: func(context.Context, func(string)) error { return nil }}, loc)
		if err != nil {
			t.Fatal(err)
		}
		m, err := Load(loc)
		if err != nil {
			t.Fatal(err)
		}
		kept := map[string]int{}
		for _, e := range m.Entries {
			kept[string([]rune(e.Path))]++
		}
		if !maps.Equal(kept, saved) {
			t.Errorf("patterns %q, caches %v:\nnot covered %q\nin the snapshot %q", tc.patterns, tc.caches,
				slices.Sorted(maps.Keys(kept)), slices.Sorted(maps.Keys(saved)))
		}
		t.Logf("patterns %s, caches %v: %d files saved", strings.Join(tc.patterns, " "), tc.caches, len(saved))
	}
}
