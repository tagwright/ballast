// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package testscript writes the shell scripts that tests run, such as a stand-in
// for restic. It is below a testdata folder because only tests use it.
package testscript

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Write makes path a script that can be run, with body in it, and the folder it
// is in.
//
// No process starts while the script is open for writing. A process that a
// parallel test starts has a copy of every open file until its exec, and for as
// long as one of them can write to the script, running it fails with "text file
// busy". Closing the script first does not help against a copy.
func Write(t testing.TB, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(body), 0o755)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}
