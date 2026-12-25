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
)

// fakeEngineAPI serves one running container, app, with ballast.stop=true, and
// records the calls that stop and start it.
type fakeEngineAPI struct {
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
	const labels = `{"ballast.enable":"true","ballast.name":"app","ballast.stop":"true"}`
	const mounts = `[{"Type":"volume","Name":"appdata","Source":"/var/lib/docker/volumes/appdata/_data","Destination":"/data","RW":true}]`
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
// sigs, one second apart, once a backup or the daemon's event watch is under
// way.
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
	bin := filepath.Join(dir, "ballast")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/ballast").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	started := filepath.Join(dir, "backup-started")
	write("bin/restic", "#!/bin/sh\ncase \"$1\" in backup)\n: > '"+started+"'\n"+backup+"\n;;\nsnapshots) echo '[]';;\nesac\n", 0o755)
	write("secrets/repo-master-key", "synthetic-test-master-for-hkdf-golden-vectors-01", 0o600)
	cfg := write("ballast.yml", "destinations:\n  local: {url: /repos}\ndefault_destination: local\nenable_stop: true\n"+
		"secrets_dir: "+filepath.Join(dir, "secrets")+"\nstate_dir: "+filepath.Join(dir, "state")+"\n", 0o644)

	// A socket path is limited to about 100 bytes, which t.TempDir can pass.
	sockDir, err := os.MkdirTemp("", "api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	api = &fakeEngineAPI{}
	go func() { _ = http.Serve(l, api) }()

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
		return err == nil || api.isWatched()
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
	_, err, _, out := runInterrupted(t, ":", []string{"daemon"}, syscall.SIGTERM)
	if err != nil {
		t.Errorf("the daemon ended with %v, want exit 0:\n%s", err, out)
	}
}
