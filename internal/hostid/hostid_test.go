// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package hostid

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestGenerateIsValidAndUnique(t *testing.T) {
	a, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	b, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !Valid(a) || !Valid(b) {
		t.Fatalf("generated ids not valid: %q %q", a, b)
	}
	if a == b {
		t.Fatalf("two generated ids collided: %q", a)
	}
}

func TestValid(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"h_3f9c1a2b7e8d4c5f", true},
		{"h_dead", true},
		{"h_dea", false},            // fewer than 4 hex
		{"h_DEADBEEF", false},       // uppercase not allowed
		{"3f9c1a2b", false},         // missing prefix
		{"h_", false},               // no hex
		{"h_" + longHex(65), false}, // more than 64 hex
		{"h_" + longHex(64), true},  // exactly 64 hex
	}
	for _, c := range cases {
		if got := Valid(c.id); got != c.want {
			t.Errorf("Valid(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}

func longHex(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestLoadOrCreatePersistsAndReloads(t *testing.T) {
	dir := t.TempDir()

	first, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatalf("first LoadOrCreate: %v", err)
	}
	if !Valid(first) {
		t.Fatalf("first id not valid: %q", first)
	}

	second, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatalf("second LoadOrCreate: %v", err)
	}
	if second != first {
		t.Fatalf("identity changed across reload: %q != %q", second, first)
	}

	// The file exists at the documented path.
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Fatalf("host_id file missing: %v", err)
	}
}

func TestLoadOrCreateCreatesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "state")
	id, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatalf("LoadOrCreate on missing dir: %v", err)
	}
	if !Valid(id) {
		t.Fatalf("id not valid: %q", id)
	}
}

func TestLoadOrCreateRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("not-a-host-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil {
		t.Fatalf("expected error on corrupt host_id file, got nil")
	}
}

// limited runs the test binary again as a process that calls LoadOrCreate on
// dir, and returns what it prints. With full set it cannot write a byte to any
// file, as on a disk that is full.
func limited(dir string, full bool) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "HOSTID_TEST_DIR="+dir)
	if full {
		cmd.Env = append(cmd.Env, "HOSTID_TEST_FULL=1")
	}
	return cmd
}

func TestHelperProcess(t *testing.T) {
	dir := os.Getenv("HOSTID_TEST_DIR")
	if dir == "" {
		return
	}
	if os.Getenv("HOSTID_TEST_FULL") != "" {
		signal.Ignore(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{}); err != nil {
			t.Fatal(err)
		}
	}
	id, err := LoadOrCreate(dir)
	if err != nil {
		fmt.Println("error:", err)
	} else {
		fmt.Println("id:", id)
	}
	os.Exit(0)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// A write that fails leaves no file, and the next start makes an identity.
func TestLoadOrCreateOnAFullDisk(t *testing.T) {
	dir := t.TempDir()
	out, err := limited(dir, true).Output()
	if err != nil || !strings.HasPrefix(string(out), "error: ") || !strings.Contains(string(out), FileName) {
		t.Fatalf("on a full disk LoadOrCreate gave %q (%v), want an error that names the file", out, err)
	}
	if got := names(t, dir); len(got) != 0 {
		t.Errorf("a write that failed left %q", got)
	}
	if id, err := LoadOrCreate(dir); err != nil || !Valid(id) {
		t.Errorf("after there is space again LoadOrCreate gave %q, %v", id, err)
	}
}

// An empty file is replaced, and what is not empty is refused and stays.
func TestLoadOrCreateReplacesOnlyAnEmptyFile(t *testing.T) {
	for _, tc := range []struct {
		body     string
		replaced bool
	}{{"", true}, {"\n", false}, {" ", false}, {"h_", false}, {"h_dead\n\n", false}, {"\x00\x00", false}} {
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		id, err := LoadOrCreate(dir)
		if (err == nil) != tc.replaced {
			t.Errorf("a file with %q gave %q, %v, want it replaced: %v", tc.body, id, err, tc.replaced)
		}
		want := tc.body
		if tc.replaced {
			want = id + "\n"
		}
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("a file with %q holds %q afterwards, want %q", tc.body, got, want)
		}
		if got := names(t, dir); len(got) != 1 {
			t.Errorf("the state dir holds %q, want %s alone", got, FileName)
		}
	}
}

// The file is readable to others, as it always was.
func TestLoadOrCreateMode(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadOrCreate(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o444 != 0o444 {
		t.Errorf("the file has mode %v, want it readable to all", info.Mode())
	}
}

// Processes that start at once agree on one identity, on a new state dir and on
// one with the empty file.
func TestLoadOrCreateRace(t *testing.T) {
	for _, empty := range []bool{false, true} {
		for range 4 {
			dir := t.TempDir()
			if empty {
				if err := os.WriteFile(filepath.Join(dir, FileName), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var cmds []*exec.Cmd
			var outs []*bytes.Buffer
			for range 5 {
				cmd, out := limited(dir, false), new(bytes.Buffer)
				cmd.Stdout = out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				cmds, outs = append(cmds, cmd), append(outs, out)
			}
			for _, cmd := range cmds {
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
			}
			stored, err := LoadOrCreate(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, out := range outs {
				if out.String() != "id: "+stored+"\n" {
					t.Errorf("with an empty file %v, a process got %q and %q is stored", empty, out, stored)
				}
			}
		}
	}
}
