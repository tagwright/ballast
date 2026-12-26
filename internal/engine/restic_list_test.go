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

	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// fakeRestic writes a shell script standing in for the restic binary: it
// records its argv to args.txt next to it and prints stdout, then exits code.
func fakeRestic(t *testing.T, stdout string, code int) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args.txt")
	bin = filepath.Join(dir, "restic")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\ncat <<'EOF'\n" + stdout + "\nEOF\nexit " + string(rune('0'+code)) + "\n"
	testscript.Write(t, bin, script)
	return bin, argsFile
}

func testRepo() Repo {
	return Repo{URL: "/nonexistent-repo", Password: func() (string, error) { return "pw", nil }}
}

// TestResticListParsesLsJSON runs List against a stand-in restic that prints
// real `restic ls --json` shapes: the snapshot header, the listed directory
// itself, its direct children, and a deeper node. List returns every node but
// the header and leaves the filtering to the caller.
func TestResticListParsesLsJSON(t *testing.T) {
	out := strings.Join([]string{
		`{"time":"2026-12-24T03:00:00Z","tree":"abc","paths":["/b"],"hostname":"h","id":"6ddbafdc","struct_type":"snapshot"}`,
		`{"name":"b","type":"dir","path":"/b","struct_type":"node"}`,
		`{"name":"2026-12-24","type":"dir","path":"/b/2026-12-24","struct_type":"node"}`,
		`{"name":"pull.log","type":"file","path":"/b/pull.log","struct_type":"node"}`,
		`{"name":"x","type":"file","path":"/b/2026-12-24/x","struct_type":"node"}`,
	}, "\n")
	bin, argsFile := fakeRestic(t, out, 0)
	var got []Node
	err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b", func(n Node) { got = append(got, n) })
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []Node{
		{Name: "b", Type: "dir", Path: "/b"},
		{Name: "2026-12-24", Type: "dir", Path: "/b/2026-12-24"},
		{Name: "pull.log", Type: "file", Path: "/b/pull.log"},
		{Name: "x", Type: "file", Path: "/b/2026-12-24/x"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
	args, _ := os.ReadFile(argsFile)
	if want := "ls\n--no-lock\n--json\n6ddbafdc\n/b\n"; string(args) != want {
		t.Errorf("restic argv = %q, want %q", args, want)
	}
}

func TestResticListFailureSurfaces(t *testing.T) {
	bin, _ := fakeRestic(t, "", 1)
	if err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b", func(Node) {}); err == nil {
		t.Fatal("List returned nil for a restic that exited 1")
	}
	bin, _ = fakeRestic(t, "not json", 0)
	if err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "/b", func(Node) {}); err == nil {
		t.Fatal("List returned nil for unparseable output")
	}
}

// The whole snapshot is listed without a folder, and a listing that ends in the
// middle, or in a failure, is an error and not a short listing.
func TestResticListWholeSnapshot(t *testing.T) {
	nodes := strings.Repeat(`{"name":"x","type":"file","path":"/b/x","struct_type":"node"}`+"\n", 5000)
	for _, tc := range []struct {
		name, stdout string
		exit         int
		wantErr      string
	}{
		{name: "whole", stdout: nodes},
		{name: "cut off", stdout: nodes + `{"name":"y","type":"fi`, wantErr: "parse output"},
		{name: "failed", stdout: nodes, exit: 1, wantErr: "exit 1"},
	} {
		bin, argsFile := fakeRestic(t, tc.stdout, tc.exit)
		n := 0
		err := NewRestic(bin).List(context.Background(), testRepo(), "6ddbafdc", "", func(Node) { n++ })
		if n != 5000 {
			t.Errorf("%s: %d nodes, want 5000", tc.name, n)
		}
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: List = %v, want an error: %q", tc.name, err, tc.wantErr)
		}
		args, _ := os.ReadFile(argsFile)
		if want := "ls\n--no-lock\n--json\n6ddbafdc\n"; string(args) != want {
			t.Errorf("%s: restic argv = %q, want %q", tc.name, args, want)
		}
	}
}

// Lines come whole, however the output is cut into writes, and the last one
// comes without a newline at its end too.
func TestLineWriter(t *testing.T) {
	const text = "one\n\n  \ntwo\r\nthree"
	for size := 1; size <= len(text); size++ {
		var got []string
		w := &lineWriter{each: func(line []byte) { got = append(got, string(line)) }}
		for rest := text; rest != ""; {
			n := min(size, len(rest))
			if wrote, err := w.Write([]byte(rest[:n])); wrote != n || err != nil {
				t.Fatalf("Write = %d, %v, want %d", wrote, err, n)
			}
			rest = rest[n:]
		}
		w.end()
		if want := []string{"one", "two", "three"}; !reflect.DeepEqual(got, want) {
			t.Errorf("writes of %d bytes: %q, want %q", size, got, want)
		}
	}
}
