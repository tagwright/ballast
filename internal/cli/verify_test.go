// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// The snapshot of a service whose mount is a symlink holds the folder behind
// it, so that is where "ballast verify" has to look for verify.include.
func TestVerifyLooksBehindASymlinkedMount(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"srv", "disk/photos"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/mnt/disk/photos", filepath.Join(dir, "srv/photos")); err != nil {
		t.Fatal(err)
	}
	argv := filepath.Join(dir, "argv")
	script := "#!/bin/sh\necho \"$*\" >> '" + argv + "'\n" +
		`case "$1" in snapshots) echo '[{"id":"0123abcd","hostname":"app","time":"2026-01-01T00:00:00Z"}]';; esac` + "\n"
	config := fmt.Sprintf("destinations:\n  local: {url: /repos}\ndefault_destination: local\nstate_dir: %s\nhost_roots:\n  /srv: %s\n  /mnt/disk: %s\n",
		filepath.Join(dir, "state"), filepath.Join(dir, "srv"), filepath.Join(dir, "disk"))
	testscript.Write(t, filepath.Join(dir, "bin/restic"), script)
	if err := os.WriteFile(filepath.Join(dir, "ballast.yml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	commandHost(t, dir, &fakeEngineAPI{
		labels: `{"ballast.enable":"true","ballast.password-secret":"pw","ballast.verify.include":"/photos/2026"}`,
		mounts: `[{"Type":"bind","Source":"/srv/photos","Destination":"/photos","RW":true}]`,
	})

	cmd := newRootCmd("test")
	cmd.SetArgs([]string{"verify", "app", "--config", filepath.Join(dir, "ballast.yml")})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	runErr := cmd.Execute() // the stand-in restic lists nothing, so this is no pass
	b, err := os.ReadFile(argv)
	if err != nil {
		t.Fatalf("no restic command ran, and the verify ended with %v", runErr)
	}
	if want := "ls --no-lock --json 0123abcd " + filepath.Join(dir, "disk/photos") + "\n"; !strings.Contains(string(b), want) {
		t.Errorf("restic ran\n%swant %s", b, want)
	}
}

// commandHost has a command of this test find the restic in dir/bin, the engine
// API api and the password pw, and leaves no --config behind.
func commandHost(t *testing.T, dir string, api *fakeEngineAPI) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "api") // a socket path is limited to about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	l, err := net.Listen("unix", filepath.Join(sockDir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = http.Serve(l, api) }()
	t.Setenv("PATH", filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	t.Setenv("BALLAST_SOCKET", filepath.Join(sockDir, "d.sock"))
	t.Setenv("BALLAST_SECRET_PW", "synthetic-password")
	previous := cfgFile
	t.Cleanup(func() { cfgFile = previous })
}
