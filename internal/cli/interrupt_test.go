// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// fakeEngineAPI serves one running container, app, with ballast.stop=true, and
// records the calls that stop and start it.
type fakeEngineAPI struct {
	labels, mounts string // of the container, in JSON, when set

	mu       sync.Mutex
	calls    []string
	watching bool // the daemon has asked for the event stream
}

func (f *fakeEngineAPI) isWatched() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watching
}

func (f *fakeEngineAPI) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeEngineAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	labels, mounts := f.labels, f.mounts
	if labels == "" {
		labels = `{"ballast.enable":"true","ballast.name":"app","ballast.stop":"true"}`
	}
	if mounts == "" {
		mounts = `[{"Type":"volume","Name":"appdata","Source":"/var/lib/docker/volumes/appdata/_data","Destination":"/data","RW":true}]`
	}
	w.Header().Set("Api-Version", "1.47")
	w.Header().Set("Content-Type", "application/json")
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/_ping"):
		fmt.Fprint(w, "OK")
	case strings.HasSuffix(p, "/containers/json"):
		fmt.Fprintf(w, `[{"Id":"c1","Names":["/app"],"Image":"x","State":"running","Labels":%s,"Mounts":%s}]`, labels, mounts)
	case strings.HasSuffix(p, "/containers/c1/json"):
		fmt.Fprintf(w, `{"Id":"c1","Name":"/app","State":{"Status":"running"},"Config":{"Image":"x","Labels":%s},"Mounts":%s}`, labels, mounts)
	case strings.HasSuffix(p, "/events"):
		f.mu.Lock()
		f.watching = true
		f.mu.Unlock()
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	case strings.HasSuffix(p, "/containers/c1/stop"), strings.HasSuffix(p, "/containers/c1/start"):
		f.mu.Lock()
		f.calls = append(f.calls, p[strings.LastIndex(p, "/")+1:])
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"not faked"}`)
	}
}

// runInterrupted builds the real binary, starts it against a fake engine API
// and a restic whose backup command runs the shell script backup, and sends it
// sigs, one second apart, once a backup is under way. With no backup script it
// waits for the daemon's event watch instead. It passes the environment on, so
// a test can set ballast's own variables, and BALLAST_TEST_LOCKED for a
// repository that is locked until restic is told to wait and that an unlock
// does not clear.
func runInterrupted(t *testing.T, backup string, args []string, sigs ...os.Signal) (api *fakeEngineAPI, waitErr error, took time.Duration, output string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bin := buildBallast(t, dir)
	started := filepath.Join(dir, "backup-started")
	testscript.Write(t, filepath.Join(dir, "bin/restic"), "#!/bin/sh\n"+`if [ -n "$BALLAST_TEST_LOCKED" ]; then
case "$*" in unlock) exit 1;; *--retry-lock*) ;; *) exit 11;; esac
fi
`+"case \"$1\" in backup)\n: > '"+started+"'\n"+backup+"\n;;\nforget) echo '[{\"keep\":[{\"id\":\"abcdef0123456789\"}]}]';;\nesac\n")
	write("secrets/repo-master-key", "synthetic-test-master-for-hkdf-golden-vectors-01", 0o600)
	cfg := write("ballast.yml", "destinations:\n  local: {url: /repos}\ndefault_destination: local\nenable_stop: true\n"+
		"secrets_dir: "+filepath.Join(dir, "secrets")+"\nstate_dir: "+filepath.Join(dir, "state")+"\n", 0o644)

	api = &fakeEngineAPI{}
	sock := serveUnix(t, api)

	var out lockedBuffer
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
		"BALLAST_SOCKET="+sock, "BALLAST_CONFIG="+cfg)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second // a killed ballast leaves its restic behind
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	underWay := func() bool {
		_, err := os.Stat(started)
		return err == nil || backup == "" && api.isWatched()
	}
	for deadline := time.Now().Add(20 * time.Second); !underWay(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("ballast %v never got going:\n%s", args, out.String())
		}
	}

	start := time.Now()
	for i, sig := range sigs {
		if i > 0 {
			time.Sleep(time.Second)
		}
		_ = cmd.Process.Signal(sig)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case waitErr = <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("ballast %v was still running 20s after %v:\n%s", args, sigs, out.String())
	}
	return api, waitErr, time.Since(start), out.String()
}

// buildBallast builds the real binary into dir and returns its path.
func buildBallast(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "ballast")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/ballast").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// serveUnix serves h on a unix socket and returns the socket's path.
func serveUnix(t *testing.T, h http.Handler) string {
	t.Helper()
	// A socket path is limited to about 100 bytes, which t.TempDir can pass.
	dir, err := os.MkdirTemp("", "api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = http.Serve(l, h) }()
	return sock
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// An interrupted backup starts the container it stopped, and exits non-zero.
func TestInterruptedBackupStartsTheContainer(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			api, err, _, out := runInterrupted(t, "exec sleep 60", []string{"backup", "app"}, sig)
			if got, want := api.seen(), []string{"stop", "start"}; !reflect.DeepEqual(got, want) {
				t.Errorf("engine saw %q, want %q", got, want)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("ballast ended with %v, want exit 1:\n%s", err, out)
			}
		})
	}
}

// A second signal kills a command whose cleanup takes too long.
func TestSecondSignalKills(t *testing.T) {
	_, err, took, _ := runInterrupted(t, "trap '' TERM INT\nsleep 15", []string{"backup", "app"},
		syscall.SIGINT, syscall.SIGINT)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
		t.Errorf("ballast ended with %v, want it killed by the second SIGINT", err)
	}
	if took > 8*time.Second {
		t.Errorf("ballast ended %v after the first signal, want it to end at the second, 1s later", took)
	}
}

// The daemon still ends cleanly, with exit 0, when it is told to stop.
func TestDaemonStopsOnSignal(t *testing.T) {
	_, err, _, out := runInterrupted(t, "", []string{"daemon"}, syscall.SIGTERM)
	if err != nil {
		t.Errorf("the daemon ended with %v, want exit 0:\n%s", err, out)
	}
}

// slowCleanup is a restic that takes three seconds to end after a SIGTERM.
const slowCleanup = "trap 'sleep 3; exit 130' TERM\nwhile :; do sleep 0.1; done"

// A second and a third signal do not end the daemon while it cleans up. It
// starts the container its backup had stopped, and exits 0.
func TestRepeatedSignalLeavesTheDaemonItsCleanup(t *testing.T) {
	t.Setenv("BALLAST_SCHEDULE", "@every 1s")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			api, err, took, out := runInterrupted(t, slowCleanup, []string{"daemon"}, sig, sig, sig)
			if err != nil {
				t.Errorf("the daemon ended with %v, want exit 0:\n%s", err, out)
			}
			if got, want := api.seen(), []string{"stop", "start"}; !reflect.DeepEqual(got, want) {
				t.Errorf("engine saw %q, want %q", got, want)
			}
			if took < 2500*time.Millisecond {
				t.Errorf("the daemon was gone after %v, so its cleanup did not outlast the signals", took)
			}
		})
	}
}

// SIGHUP ends neither a command nor the daemon. restic sends it to the process
// whose id is in a lock, which after a restart can be ballast.
func TestHangupIsNotTheEnd(t *testing.T) {
	t.Run("command", func(t *testing.T) {
		api, err, _, out := runInterrupted(t, `sleep 2; echo '{"message_type":"summary","snapshot_id":"abcdef0123456789"}'`,
			[]string{"backup", "app"}, syscall.SIGHUP)
		if err != nil || !strings.Contains(out, "backup complete: app") {
			t.Errorf("ballast ended with %v, want a finished backup:\n%s", err, out)
		}
		if got, want := api.seen(), []string{"stop", "start"}; !reflect.DeepEqual(got, want) {
			t.Errorf("engine saw %q, want %q", got, want)
		}
	})
	t.Run("daemon", func(t *testing.T) {
		_, err, took, out := runInterrupted(t, "", []string{"daemon"}, syscall.SIGHUP, syscall.SIGTERM)
		if err != nil || took < time.Second {
			t.Errorf("the daemon ended with %v after %v, want exit 0 at the SIGTERM, 1s after the SIGHUP:\n%s", err, took, out)
		}
	})
}

// A warning from the restic driver is written the way log.format says, by a
// command and by the daemon.
func TestUnlockWarningUsesTheConfiguredLogger(t *testing.T) {
	t.Setenv("BALLAST_TEST_LOCKED", "1")
	t.Setenv("BALLAST_LOG_FORMAT", "json")
	t.Setenv("BALLAST_SCHEDULE", "@every 1s")
	for _, args := range [][]string{{"backup", "app"}, {"daemon"}} {
		t.Run(args[0], func(t *testing.T) {
			_, _, _, out := runInterrupted(t, "exec sleep 60", args, syscall.SIGTERM)
			warned := 0
			for _, line := range strings.Split(out, "\n") {
				if !strings.Contains(line, "restic unlock after a locked repository failed") {
					continue
				}
				warned++
				if !strings.HasPrefix(line, "{") {
					t.Errorf("with log.format json ballast wrote %q", line)
				}
			}
			if warned == 0 {
				t.Errorf("no warning about the failed unlock:\n%s", out)
			}
		})
	}
}
