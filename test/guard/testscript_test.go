// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package guard

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// No process can start while a test writes a script. One that did would hold the
// script open for writing, and running it would fail with "text file busy". The
// script here is a pipe, so its writing stands still until the other end is read.
func TestNoProcessStartsWhileAScriptIsWritten(t *testing.T) {
	const body = "#!/bin/sh\nexit 7\n"
	hold := func(write func(path string)) (held bool) {
		pipe := filepath.Join(t.TempDir(), "script")
		if err := syscall.Mkfifo(pipe, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			write(pipe)
		}()
		// Go starts a process only while it holds this lock alone.
		for end := time.Now().Add(2 * time.Second); !held && time.Now().Before(end); time.Sleep(time.Millisecond) {
			if held = !syscall.ForkLock.TryLock(); !held {
				syscall.ForkLock.Unlock()
			}
		}
		if got, err := os.ReadFile(pipe); err != nil || string(got) != body {
			t.Errorf("the script reads %q, %v", got, err)
		}
		<-done
		if !syscall.ForkLock.TryLock() {
			t.Fatal("the lock is still held after the script was written")
		}
		syscall.ForkLock.Unlock()
		return held
	}
	if !hold(func(path string) { testscript.Write(t, path, body) }) {
		t.Error("a process can start while testscript.Write has the script open")
	}
	// The same without the lock, to see that this test would notice.
	if hold(func(path string) { _ = os.WriteFile(path, []byte(body), 0o755) }) {
		t.Error("a plain write holds the lock too, so this proves nothing")
	}

	script := filepath.Join(t.TempDir(), "bin", "script")
	testscript.Write(t, script, body)
	if err := exec.Command(script).Run(); err == nil || err.Error() != "exit status 7" {
		t.Errorf("the script ended with %v, want exit status 7", err)
	}
}
