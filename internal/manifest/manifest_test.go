// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var sha256Prefixed = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func writeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"a.txt":       "hello",
		"sub/b.txt":   "world!!",
		"sub/c.empty": "",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestBuildCountsAndDigest(t *testing.T) {
	root := writeTree(t)
	loc := filepath.Join(t.TempDir(), "m", "run.json")

	h, err := Build(context.Background(), Backup{Roots: []string{root}}, loc)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if h.Entries != 3 {
		t.Fatalf("entries = %d, want 3", h.Entries)
	}
	if h.Bytes != uint64(len("hello")+len("world!!")+0) {
		t.Fatalf("bytes = %d", h.Bytes)
	}
	if !sha256Prefixed.MatchString(h.Digest) {
		t.Fatalf("digest %q not sha256-prefixed", h.Digest)
	}
	if h.Location != loc {
		t.Fatalf("location = %q, want %q", h.Location, loc)
	}

	// The digest is the SHA-256 of the exact file bytes on disk.
	body, err := os.ReadFile(loc)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	sum := sha256.Sum256(body)
	if want := "sha256:" + hex.EncodeToString(sum[:]); want != h.Digest {
		t.Fatalf("digest %q does not match file bytes %q", h.Digest, want)
	}

	var doc Manifest
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("manifest is not valid json: %v", err)
	}
	if doc.Record != Record {
		t.Fatalf("record = %q", doc.Record)
	}
	for _, e := range doc.Entries {
		if !sha256Prefixed.MatchString(e.SHA256) {
			t.Fatalf("entry sha %q not prefixed", e.SHA256)
		}
	}
}

func TestBuildDeterministic(t *testing.T) {
	root := writeTree(t)
	h1, err := Build(context.Background(), Backup{Roots: []string{root}}, filepath.Join(t.TempDir(), "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Build(context.Background(), Backup{Roots: []string{root}}, filepath.Join(t.TempDir(), "2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if h1.Digest != h2.Digest {
		t.Fatalf("digest not deterministic: %q != %q", h1.Digest, h2.Digest)
	}
}

// TestExcluderPatterns pins restic's --exclude and --exclude-caches rules.
// TestRealResticExcludes compares them with restic itself.
func TestExcluderPatterns(t *testing.T) {
	for _, tc := range []struct {
		patterns string // comma-separated
		covered  []string
		not      []string
	}{
		{"*.log", []string{"/v/x.log", "/v/a/x.log", "/v/x.log/y"}, []string{"/v/x.logs", "/v/log"}},
		{"cache", []string{"/v/cache", "/v/cache/x", "/v/a/cache/x"}, []string{"/v/cache2", "/v/mycache"}},
		{"/v/cache", []string{"/v/cache", "/v/cache/x"}, []string{"/v/a/v/cache", "/cache"}},
		{"/v/cache/", []string{"/v/cache/x"}, []string{"/v/x"}},
		{"a/b", []string{"/v/a/b", "/v/a/b/c"}, []string{"/v/a/c/b", "/v/b"}},
		{"/v/**/tmp", []string{"/v/tmp", "/v/a/tmp", "/v/a/b/tmp/x"}, []string{"/w/tmp", "/v/tmpx"}},
		{"/v/*/tmp", []string{"/v/a/tmp"}, []string{"/v/tmp", "/v/a/b/tmp"}},
		{"*.log,!keep.log", []string{"/v/x.log"}, []string{"/v/keep.log"}},
		{"!keep.log,*.log", []string{"/v/keep.log"}, []string{"/v/x"}},
		{"", nil, []string{"/v/x"}},
	} {
		x := newExcluder(strings.Split(tc.patterns, ","), false)
		for want, paths := range map[bool][]string{true: tc.covered, false: tc.not} {
			for _, p := range paths {
				if got := x.covers(p); got != want {
					t.Errorf("patterns %q cover %s: %v, want %v", tc.patterns, p, got, want)
				}
			}
		}
	}
}

// tooDeep makes a folder that has a file and that cannot be read to its end, by
// root either: at some depth the paths in it are longer than the system takes. It
// stands in for a mount that no longer answers.
func tooDeep(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	in, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := in.WriteFile("f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.MkdirAll(strings.Repeat(strings.Repeat("d", 200)+"/", 25)+"end", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(_ string, _ fs.DirEntry, err error) error { return err }); err == nil {
		t.Fatal("precondition: the folder can be read")
	}
}

// An excluded folder that cannot be read costs a good backup nothing. Any other
// one does, since what it holds is then unknown.
func TestBuildSkipsAnExcludedFolderItCannotRead(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	tooDeep(t, filepath.Join(root, "dead"))
	for _, excludes := range [][]string{{"dead"}, {"dead/*"}, {"other"}} {
		h, err := Build(context.Background(), Backup{Roots: []string{root}, Excludes: excludes,
			Saved: func(_ context.Context, each func(string)) error { each(filepath.Join(root, "a")); return nil }}, filepath.Join(t.TempDir(), "m.json"))
		if excludes[0] == "other" {
			if err == nil {
				t.Errorf("excludes %q: Build passed over a folder it could not read, %+v", excludes, h)
			}
		} else if err != nil || h.Entries != 1 || h.LeftOut != 1 {
			t.Errorf("excludes %q: %d entries, %d left out, %v; want 1 and 1", excludes, h.Entries, h.LeftOut, err)
		}
	}
}

// The engine never leaves out a path it is given. So a cache tag beside a mount,
// or a pattern that names a mount of a single file, keeps nothing out, and a file
// the snapshot lacks is a loss.
func TestBuildNeverExcludesTheRootItself(t *testing.T) {
	dir := t.TempDir()
	vol := filepath.Join(dir, "vol")
	if err := os.Mkdir(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{dir + "/CACHEDIR.TAG": "Signature: 8a477f597d28d172789f06886806bc55", vol + "/f": "x", vol + "/lost": "x", dir + "/app.conf": "x"} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h, err := Build(context.Background(), Backup{Roots: []string{vol, dir + "/app.conf"}, Excludes: []string{"*.conf"}, ExcludeCaches: true,
		Saved: func(_ context.Context, each func(string)) error { each(vol + "/f"); return nil }}, filepath.Join(t.TempDir(), "m.json"))
	if err != nil || h.Entries != 3 || h.LeftOut != 0 {
		t.Errorf("%d entries, %d left out, %v; want 3 entries and none left out", h.Entries, h.LeftOut, err)
	}
}

// TestBuildLeavesOutOnlyWhatAnExcludeKeptOut builds the manifest of one tree
// against snapshots that lack one file or another. Only a file that an exclude
// covers and the snapshot lacks may be left out: a file that is missing without
// that reason is a loss, and its verify has to find it.
func TestBuildLeavesOutOnlyWhatAnExcludeKeptOut(t *testing.T) {
	const tag = "Signature: 8a477f597d28d172789f06886806bc55\n"
	files := map[string]string{
		"a": "a", "x.log": "log", "sub/b": "b", "sub/y.log": "log",
		"cache/CACHEDIR.TAG": tag + "# made by a program", "cache/big": "big", "cache/deep/CACHEDIR.TAG": tag, "cache/deep/er": "x",
		"fake/CACHEDIR.TAG": "no signature", "fake/f": "f",
		"caf\xe9.log": "one", "caf\xe8.log": "two", "caf\xe9.txt": "three",
	}
	for _, tc := range []struct {
		name     string
		excludes []string
		caches   bool
		lacks    []string // what the snapshot does not have
		listErr  error
		leftOut  []string
		listed   bool
		wantErr  string
	}{
		{name: "no excludes, nothing is asked", lacks: []string{"a", "x.log"}},
		{name: "an exclude that covers nothing, nothing is asked", excludes: []string{"*.iso"}, lacks: []string{"a"}},
		{name: "a pattern", excludes: []string{"[xy].log"}, lacks: []string{"x.log", "sub/y.log"},
			leftOut: []string{"x.log", "sub/y.log"}, listed: true},
		{name: "a pattern, and files lost without a reason", excludes: []string{"[xy].log"}, lacks: []string{"x.log", "sub/y.log", "a", "sub/b"},
			leftOut: []string{"x.log", "sub/y.log"}, listed: true},
		{name: "a covered file that was saved all the same", excludes: []string{"[xy].log"}, lacks: []string{"x.log"},
			leftOut: []string{"x.log"}, listed: true},
		{name: "a cache folder keeps its tag", caches: true, lacks: []string{"cache/big", "cache/deep/CACHEDIR.TAG", "cache/deep/er"},
			leftOut: []string{"cache/big", "cache/deep/CACHEDIR.TAG", "cache/deep/er"}, listed: true},
		{name: "a cache folder that lost its tag, too", caches: true, lacks: []string{"cache/CACHEDIR.TAG", "cache/big", "cache/deep/CACHEDIR.TAG", "cache/deep/er", "fake/f"},
			leftOut: []string{"cache/big", "cache/deep/CACHEDIR.TAG", "cache/deep/er"}, listed: true},
		{name: "caches are not excluded", lacks: []string{"cache/big"}},
		{name: "names that read the same, both left out", excludes: []string{"caf?.log"}, lacks: []string{"caf\xe9.log", "caf\xe8.log"},
			leftOut: []string{"caf\xe9.log", "caf\xe8.log"}, listed: true},
		{name: "names that read the same, both saved", excludes: []string{"caf?.log"}, listed: true},
		{name: "names that read the same, and one is gone", excludes: []string{"caf\xe9.log"}, lacks: []string{"caf\xe9.log"},
			listed: true, wantErr: "1 of the 2 files"},
		{name: "the snapshot cannot be listed", excludes: []string{"*.log"}, listErr: errors.New("restic ls failed"),
			listed: true, wantErr: "restic ls failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var want []string
			for name, body := range files {
				p := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(tc.leftOut, name) {
					want = append(want, p)
				}
			}
			slices.Sort(want)

			listed := false
			loc := filepath.Join(t.TempDir(), "m.json")
			h, err := Build(context.Background(), Backup{Roots: []string{root}, Excludes: tc.excludes, ExcludeCaches: tc.caches,
				Saved: func(_ context.Context, each func(string)) error {
					listed = true
					each(root)
					for name := range files {
						if !slices.Contains(tc.lacks, name) {
							each(string([]rune(filepath.Join(root, name)))) // as JSON text has it
						}
					}
					return tc.listErr
				}}, loc)
			if listed != tc.listed {
				t.Errorf("the snapshot was listed: %v, want %v", listed, tc.listed)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Build = %v, want an error with %q", err, tc.wantErr)
				}
				if _, err := os.Stat(loc); err == nil {
					t.Error("a manifest was written")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			m, err := Load(loc)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range m.Entries {
				got = append(got, e.Path)
			}
			if !slices.Equal(got, want) {
				t.Errorf("the manifest has\n%q, want\n%q", got, want)
			}
			if h.Entries != uint64(len(want)) || h.LeftOut != uint64(len(tc.leftOut)) {
				t.Errorf("handle = %+v, want %d entries and %d left out", h, len(want), len(tc.leftOut))
			}
		})
	}
}

// A path that JSON text cannot hold comes back from a manifest as it was. A
// manifest without such a path has no field for it, and one from an earlier
// release loads as it did.
func TestManifestKeepsEveryPath(t *testing.T) {
	root := writeTree(t)
	odd := filepath.Join(root, "caf\xe9.txt")
	if err := os.WriteFile(odd, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	loc := filepath.Join(t.TempDir(), "m.json")
	links := map[string]string{"/srv/current": "/srv/v1"}
	if _, err := Build(context.Background(), Backup{Roots: []string{root}, Links: links}, loc); err != nil {
		t.Fatal(err)
	}
	m, err := Load(loc)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Entries) != 4 || m.Entries[1].Path != odd || !maps.Equal(m.Links, links) {
		t.Errorf("manifest = %+v, want 4 entries, the second %q, and the links %v", m, odd, links)
	}
	if body, _ := os.ReadFile(loc); strings.Count(string(body), "path_base64") != 1 {
		t.Errorf("want path_base64 on one entry alone: %s", body)
	}

	old := `{"record":"ballast.manifest.v1","entries":[{"path":"/v/caf` + "\uFFFD" + `","size":1,"sha256":"sha256:00"}]}`
	if err := os.WriteFile(loc, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err = Load(loc)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Entry{Path: "/v/caf\uFFFD", Size: 1, SHA256: "sha256:00"}); len(m.Entries) != 1 || !reflect.DeepEqual(m.Entries[0], want) || m.Links != nil {
		t.Errorf("manifest = %+v, want %+v alone", m, want)
	}
}
