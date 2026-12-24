// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeRestic writes a shell script standing in for the restic binary: it
// records its argv to args.txt next to it and prints stdout, then exits code.
func fakeRestic(t *testing.T, stdout string, code int) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args.txt")
	bin = filepath.Join(dir, "restic")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\ncat <<'EOF'\n" + stdout + "\nEOF\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func testRepo() Repo {
	return Repo{URL: "/nonexistent-repo", Password: func() (string, error) { return "pw", nil }}
}

// TestResticListParsesLsJSON runs List against a stand-in restic that prints
// real `restic ls --json` shapes: the snapshot header, the listed directory
// itself, its direct children, and a deeper node.
func TestResticListParsesLsJSON(t *testing.T) {
	out := strings.Join([]string{
		`{"time":"2026-12-24T03:00:00Z","tree":"abc","paths":["/b"],"hostname":"h","id":"6ddbafdc","struct_type":"snapshot"}`,
		`{"name":"b","type":"dir","path":"/b","struct_type":"node"}`,
		`{"name":"2026-12-24","type":"dir","path":"/b/2026-12-24","struct_type":"node"}`,
		`{"name":"pull.log","type":"file","path":"/b/pull.log","struct_type":"node"}`,
		`{"name":"x","type":"file","path":"/b/2026-12-24/x","struct_type":"node"}`,
	}, "\n")
	bin, argsFile := fakeRestic(t, out, 0)
	got, err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []Node{
		{Name: "2026-12-24", Type: "dir", Path: "/b/2026-12-24"},
		{Name: "pull.log", Type: "file", Path: "/b/pull.log"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
	args, _ := os.ReadFile(argsFile)
	if want := "ls\n--json\n6ddbafdc\n/b\n"; string(args) != want {
		t.Errorf("restic argv = %q, want %q", args, want)
	}
}

func TestResticListFailureSurfaces(t *testing.T) {
	bin, _ := fakeRestic(t, "", 1)
	if _, err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b"); err == nil {
		t.Fatal("List returned nil for a restic that exited 1")
	}
	bin, _ = fakeRestic(t, "not json", 0)
	if _, err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b"); err == nil {
		t.Fatal("List returned nil for unparseable output")
	}
}

func TestDirectChildren(t *testing.T) {
	nodes := []Node{
		{Path: "/"}, {Path: "/b"}, {Path: "/b/x"}, {Path: "/b/x/y"}, {Path: "/bb"}, {Path: "/c/x"},
	}
	for dir, want := range map[string][]string{
		"/b": {"/b/x"},
		"/":  {"/b", "/bb"},
		"/z": nil,
	} {
		var got []string
		for _, n := range DirectChildren(dir, nodes) {
			got = append(got, n.Path)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("DirectChildren(%q) = %v, want %v", dir, got, want)
		}
	}
}
