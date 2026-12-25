// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/schedule"
)

// These tests drive RunBackup through the runtime's real client against a fake
// engine API on a unix socket, and mostly through the real restic driver with a
// shell script in restic's place. The faults they cover live between those
// parts: a hijacked connection nobody closes, and a child's stdin.

// fakeDocker speaks enough of the Docker API for the runtime's real client.
type fakeDocker struct {
	state      string // the container's state, "running" when empty
	inspectErr bool
	stopErr    bool
	onStop     func()

	// execs maps a word in an exec's command to how that command behaves. A
	// command with no entry ends at once with exit 0.
	execs map[string]execBehavior

	mu    sync.Mutex
	calls []string
	cmds  []string // command of exec e<n>
}

type execBehavior struct {
	noisy  bool   // writes stdout until its connection breaks
	silent bool   // never writes and never ends
	out    string // written first
}

func (f *fakeDocker) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

// seen returns the calls so far that changed something: exec, stop, start.
func (f *fakeDocker) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeDocker) behavior(cmd string) execBehavior {
	for word, b := range f.execs {
		if strings.Contains(cmd, word) {
			return b
		}
	}
	return execBehavior{}
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	w.Header().Set("Api-Version", "1.47")
	w.Header().Set("Content-Type", "application/json")
	fail := func() {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"injected engine failure"}`)
	}
	switch {
	case strings.HasSuffix(p, "/_ping"):
		fmt.Fprint(w, "OK")
	case strings.HasSuffix(p, "/containers/c1/json"):
		if f.inspectErr {
			fail()
			return
		}
		state := f.state
		if state == "" {
			state = "running"
		}
		fmt.Fprintf(w, `{"Id":"c1","Name":"/c1","State":{"Status":%q}}`, state)
	case strings.HasSuffix(p, "/containers/c1/exec"):
		var body struct{ Cmd []string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		cmd := strings.Join(body.Cmd, " ")
		f.mu.Lock()
		id := len(f.cmds)
		f.cmds = append(f.cmds, cmd)
		f.calls = append(f.calls, "exec "+cmd)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":"e%d"}`, id)
	case strings.Contains(p, "/exec/e") && strings.HasSuffix(p, "/start"):
		var id int
		_, _ = fmt.Sscanf(p[strings.Index(p, "/exec/e"):], "/exec/e%d/start", &id)
		f.mu.Lock()
		b := f.behavior(f.cmds[id])
		f.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprint(c, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		if b.out != "" {
			_, _ = c.Write(stdoutFrame([]byte(b.out)))
		}
		for frame := stdoutFrame(make([]byte, 32768)); b.noisy; time.Sleep(5 * time.Millisecond) {
			if _, err := c.Write(frame); err != nil {
				return
			}
		}
		if b.silent {
			_, _ = io.Copy(io.Discard, c)
		}
	case strings.Contains(p, "/exec/e") && strings.HasSuffix(p, "/json"):
		// What a real engine answers for a command that is still running, too:
		// no exit code yet reads as 0.
		fmt.Fprint(w, `{"ID":"e","ExitCode":0,"Running":false}`)
	case strings.HasSuffix(p, "/containers/c1/stop"):
		f.add("stop")
		if f.onStop != nil {
			f.onStop()
		}
		if f.stopErr {
			fail()
			return
		}
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(p, "/containers/c1/start"):
		f.add("start")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"not faked"}`)
	}
}

// stdoutFrame wraps b in the header the engine multiplexes exec output with.
func stdoutFrame(b []byte) []byte {
	frame := make([]byte, 8, 8+len(b))
	frame[0] = 1
	binary.BigEndian.PutUint32(frame[4:], uint32(len(b)))
	return append(frame, b...)
}

func (f *fakeDocker) serve(t *testing.T) runtime.Runtime {
	t.Helper()
	dir, err := os.MkdirTemp("", "fd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = http.Serve(l, f) }()
	return runtime.NewDocker(filepath.Join(dir, "d.sock"))
}

const testSnapshotID = "abcdef0123456789"

// readsToEOF is a restic that takes every byte of its input as a good dump,
// ignores SIGTERM, and saves a snapshot. It is what real restic does with a
// dump that is cut off, when it gets to the end before the signal.
const readsToEOF = `trap '' TERM
cat >/dev/null
echo '{"message_type":"summary","snapshot_id":"` + testSnapshotID + `"}'`

// fakeRestic is the real restic driver over a shell script. backup is the body
// of the script's backup command, forget that of its forget command. The func
// it returns lists the calls so far, without the backup's flags.
func fakeRestic(t *testing.T, backup, forget string) (engine.Engine, func() []string) {
	t.Helper()
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "restic"), filepath.Join(dir, "calls.txt")
	script := "#!/bin/sh\ncase \"$1\" in backup) echo backup;; *) echo \"$*\";; esac >> '" + log + "'\n" +
		"case \"$1\" in\nbackup)\n" + backup + "\n;;\nforget)\n" + forget + "\n;;\nversion) echo 'restic 0.20.0';;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return engine.NewRestic(bin), func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

func contains(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

func interruptDeps(t *testing.T, rt runtime.Runtime, eng engine.Engine) Deps {
	t.Helper()
	return Deps{
		Runtime:  rt,
		Engine:   eng,
		Config:   &config.Config{Retention: "daily=7", Destinations: map[string]config.Destination{"local": {URL: "/repos"}}},
		Resolver: func(string) (string, error) { return "synthetic-password", nil },
		StateDir: t.TempDir(),
		HostID:   "h_0123456789ab",
	}
}

func interruptSpec(service string) *discovery.BackupSpec {
	return &discovery.BackupSpec{Service: service, ContainerID: "c1", ContainerName: service,
		Destination: "local", RepoPath: service, PasswordSecret: "pw"}
}

// runWithin runs RunBackup and fails the test if it has not returned after max.
func runWithin(t *testing.T, max time.Duration, ctx context.Context, spec *discovery.BackupSpec, d Deps) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- RunBackup(ctx, spec, d) }()
	select {
	case err := <-done:
		return err
	case <-time.After(max):
		t.Fatalf("RunBackup had not returned after %v", max)
		return nil
	}
}

// runRecordView is the part of a run record these tests read.
type runRecordView struct {
	Exit       int     `json:"exit"`
	Error      *string `json:"error"`
	SnapshotID *string `json:"snapshot_id"`
	Stopped    bool    `json:"stopped_for_backup"`
	Streams    []struct {
		Exit  int     `json:"exit"`
		Error *string `json:"error"`
	} `json:"streams"`
}

func readRunRecord(t *testing.T, stateDir, service string) runRecordView {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(stateDir, "runs", service, "*.json"))
	if len(files) != 1 {
		t.Fatalf("%d run records for %s, want 1", len(files), service)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var r runRecordView
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// A hook or a dump that never ends is given up on at its timeout, whether it
// is silent or keeps writing, and the run's record says it failed.
func TestExecTimeoutEndsTheRun(t *testing.T) {
	for name, b := range map[string]execBehavior{"silent": {silent: true}, "noisy": {noisy: true}} {
		for _, kind := range []string{"pre-hook", "stream"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				fd := &fakeDocker{execs: map[string]execBehavior{"hang": b}}
				eng, calls := fakeRestic(t, readsToEOF, "")
				d := interruptDeps(t, fd.serve(t), eng)
				spec := interruptSpec("svc")
				limit := time.Second
				if kind == "pre-hook" {
					spec.Paths = []string{t.TempDir()}
					spec.ExecPre = &discovery.HookSpec{Command: "hang", Timeout: limit}
				} else {
					limit = 3 * time.Second
					spec.Streams = []discovery.StreamSpec{{ID: "db", Command: "hang", Filename: "db", Timeout: limit}}
				}

				err := runWithin(t, limit+10*time.Second, context.Background(), spec, d)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("run error = %v, want one that wraps context.DeadlineExceeded", err)
				}
				rec := readRunRecord(t, d.StateDir, "svc")
				if rec.Exit != 1 || rec.Error == nil || *rec.Error == "" {
					t.Errorf("record exit = %d error = %v, want exit 1 with an error", rec.Exit, rec.Error)
				}
				if kind == "pre-hook" && contains(calls(), "backup") {
					t.Error("a backup ran after its pre-hook failed")
				}
				if kind == "stream" && (len(rec.Streams) != 1 || rec.Streams[0].Exit == 0) {
					t.Errorf("streams = %+v, want one with a non-zero exit", rec.Streams)
				}
			})
		}
	}
}

// With one worker slot, a service whose hook hangs must not keep the next
// service from its backup.
func TestHungHookFreesTheWorkerSlot(t *testing.T) {
	fd := &fakeDocker{execs: map[string]execBehavior{"hang": {silent: true}}}
	eng, _ := fakeRestic(t, `echo '{"message_type":"summary","snapshot_id":"`+testSnapshotID+`"}'`, "")
	d := interruptDeps(t, fd.serve(t), eng)

	sched, err := schedule.New(schedule.Config{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	hung, next := interruptSpec("hung"), interruptSpec("next")
	hung.Paths, next.Paths = []string{t.TempDir()}, []string{t.TempDir()}
	hung.ExecPre = &discovery.HookSpec{Command: "hang", Timeout: 2 * time.Second}

	hungStarted, nextDone := make(chan struct{}), make(chan error, 8)
	var once sync.Once
	add := func(name string, run func(context.Context)) {
		if err := sched.Add(schedule.Job{Name: name, Schedule: "@every 1s", Run: run}); err != nil {
			t.Fatal(err)
		}
	}
	add("hung", func(ctx context.Context) {
		once.Do(func() { close(hungStarted) })
		_ = RunBackup(ctx, hung, d)
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { sched.Run(ctx); close(stopped) }()
	defer func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("the scheduler was still waiting for a job 10s after its cancel")
		}
	}()
	<-hungStarted // it holds the only slot from here on
	add("next", func(ctx context.Context) {
		select {
		case nextDone <- RunBackup(ctx, next, d):
		default:
		}
	})

	select {
	case err := <-nextDone:
		if err != nil {
			t.Fatalf("the next service's backup failed: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the next service was not backed up within 20s of a hung hook with a 2s timeout")
	}
}

// When the engine fails while the dump is still running, the run ends well
// before the dump's timeout and reports the engine's failure.
func TestStreamEngineFailsFirst(t *testing.T) {
	const text = "Fatal: unable to save snapshot: no space left on device"
	for name, tc := range map[string]struct {
		exec    execBehavior
		timeout time.Duration
	}{
		"noisy": {execBehavior{noisy: true}, time.Minute},
		// The engine returns with its copy of the dump still blocked in Read.
		"silent": {execBehavior{silent: true, out: "first bytes"}, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			fd := &fakeDocker{execs: map[string]execBehavior{"dump": tc.exec}}
			eng, _ := fakeRestic(t, "echo '"+text+"' >&2; exit 1", "")
			d := interruptDeps(t, fd.serve(t), eng)
			spec := interruptSpec("full")
			spec.Streams = []discovery.StreamSpec{{ID: "db", Command: "dump", Filename: "db", Timeout: tc.timeout}}

			err := runWithin(t, 10*time.Second, context.Background(), spec, d)
			if err == nil || !strings.Contains(err.Error(), text) {
				t.Fatalf("run error = %v, want the engine's text", err)
			}
			rec := readRunRecord(t, d.StateDir, "full")
			if rec.Exit != 1 || rec.Error == nil || !strings.Contains(*rec.Error, text) {
				t.Errorf("record exit = %d error = %v, want exit 1 and the engine's text", rec.Exit, rec.Error)
			}
			if strings.Contains(err.Error(), io.ErrClosedPipe.Error()) {
				t.Errorf("error %q names the pipe ballast closed, not only the cause", err)
			}
		})
	}
}

// The end of a cut-off dump looks like a normal end of input to restic, which
// saves it as a good snapshot. The run must fail and delete that snapshot, for
// a timeout and for a cancel, and say so when the delete fails.
func TestCutDumpSnapshotIsDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		cancel bool
		forget string
		want   error
	}{
		"timeout":                    {false, "", context.DeadlineExceeded},
		"cancel":                     {true, "", context.Canceled},
		"timeout, the delete fails":  {false, "echo 'Fatal: repository is gone' >&2; exit 1", context.DeadlineExceeded},
		"cancel, the delete is slow": {true, "sleep 2", context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			fd := &fakeDocker{execs: map[string]execBehavior{"dump": {silent: true, out: "half a dump"}}}
			eng, calls := fakeRestic(t, readsToEOF, tc.forget)
			d := interruptDeps(t, fd.serve(t), eng)
			spec := interruptSpec("db")
			spec.Streams = []discovery.StreamSpec{{ID: "db", Command: "dump", Filename: "db", Timeout: time.Minute}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(time.Second, cancel)
			} else {
				spec.Streams[0].Timeout = time.Second
			}

			err := runWithin(t, 15*time.Second, ctx, spec, d)
			if !errors.Is(err, tc.want) {
				t.Fatalf("run error = %v, want one that wraps %v", err, tc.want)
			}
			if got := calls(); !contains(got, "forget "+testSnapshotID) {
				t.Errorf("restic calls = %q, want the cut dump's snapshot forgotten", got)
			}
			rec := readRunRecord(t, d.StateDir, "db")
			if rec.SnapshotID != nil {
				t.Errorf("record names snapshot %q for a cut dump", *rec.SnapshotID)
			}
			if len(rec.Streams) != 1 || rec.Streams[0].Exit == 0 || rec.Streams[0].Error == nil {
				t.Errorf("streams = %+v, want one failed stream", rec.Streams)
			}
			said := strings.Contains(err.Error(), "failed to delete resulting snapshot "+testSnapshotID) &&
				strings.Contains(err.Error(), "repository is gone")
			if deleteFails := strings.Contains(tc.forget, "exit 1"); said != deleteFails {
				t.Errorf("error %q, want it to name a snapshot left behind: %v", err, deleteFails)
			}
		})
	}
}

// partReader is an engine that saves a snapshot without reading the dump to
// its end, the way restic would after a lost pipe.
type partReader struct {
	okEngine
	deleted     []string
	deleteErr   error
	hasDeadline bool
}

func (e *partReader) Backup(_ context.Context, req engine.BackupRequest) (engine.BackupResult, error) {
	_, err := req.Stdin.Read(make([]byte, 4))
	return engine.BackupResult{SnapshotID: testSnapshotID}, err
}

func (e *partReader) DeleteSnapshot(ctx context.Context, _ engine.Repo, id string) error {
	_, e.hasDeadline = ctx.Deadline()
	e.deleted = append(e.deleted, id)
	return e.deleteErr
}

// A dump whose output was not read to its end is a failed dump even when the
// engine reports success and the runtime reports exit 0, with no timeout or
// cancel involved.
func TestUnreadDumpIsAFailedDump(t *testing.T) {
	fd := &fakeDocker{execs: map[string]execBehavior{"dump": {noisy: true}}}
	eng := &partReader{}
	d := interruptDeps(t, fd.serve(t), eng)
	spec := interruptSpec("db")
	spec.Streams = []discovery.StreamSpec{{ID: "db", Command: "dump", Filename: "db", Timeout: time.Minute}}

	if err := runWithin(t, 10*time.Second, context.Background(), spec, d); err == nil {
		t.Fatal("a dump that was never read to its end was reported as a good backup")
	}
	if !reflect.DeepEqual(eng.deleted, []string{testSnapshotID}) {
		t.Errorf("deleted snapshots = %q, want %q", eng.deleted, testSnapshotID)
	}
	if !eng.hasDeadline {
		t.Error("the delete runs with no time limit")
	}
	if rec := readRunRecord(t, d.StateDir, "db"); rec.Exit != 1 || rec.SnapshotID != nil {
		t.Errorf("record exit = %d snapshot = %v, want exit 1 and none", rec.Exit, rec.SnapshotID)
	}
}

// duringBackup is an engine that calls f in the middle of a backup.
type duringBackup struct {
	engine.Engine
	f func()
}

func (e duringBackup) Backup(ctx context.Context, r engine.BackupRequest) (engine.BackupResult, error) {
	e.f()
	return e.Engine.Backup(ctx, r)
}

// A cancelled run still undoes what its pre-hook did, and a post-hook that
// hangs is given up on at its own timeout.
func TestCancelStillRunsThePostHook(t *testing.T) {
	for name, b := range map[string]execBehavior{"ends": {}, "hangs": {silent: true}} {
		t.Run(name, func(t *testing.T) {
			fd := &fakeDocker{execs: map[string]execBehavior{"maintenance off": b}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			eng, _ := fakeRestic(t, "exec sleep 20", "")
			d := interruptDeps(t, fd.serve(t), duringBackup{eng, cancel})
			spec := interruptSpec("hooks")
			spec.Paths = []string{t.TempDir()}
			spec.ExecPre = &discovery.HookSpec{Command: "maintenance on", Timeout: time.Minute}
			spec.ExecPost = &discovery.HookSpec{Command: "maintenance off", Timeout: time.Second}

			if err := runWithin(t, 10*time.Second, ctx, spec, d); !errors.Is(err, context.Canceled) {
				t.Fatalf("run error = %v, want one that wraps context.Canceled", err)
			}
			want := []string{"exec sh -c maintenance on", "exec sh -c maintenance off"}
			if got := fd.seen(); !reflect.DeepEqual(got, want) {
				t.Errorf("runtime saw %q, want %q", got, want)
			}
		})
	}
}

// Whatever goes wrong once a stop has been asked for, the container is asked
// to start again.
func TestStoppedContainerIsAlwaysStarted(t *testing.T) {
	for name, tc := range map[string]struct {
		cancelInStop, stopErr, panics bool
	}{
		"the run is cancelled during the stop": {cancelInStop: true},
		"the stop fails":                       {stopErr: true},
		"a later step panics":                  {panics: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fd := &fakeDocker{stopErr: tc.stopErr}
			if tc.cancelInStop {
				fd.onStop = cancel
			}
			eng := engine.Engine(okEngine{})
			if tc.panics {
				eng = duringBackup{eng, func() { panic("injected panic") }}
			}
			d := interruptDeps(t, fd.serve(t), eng)
			spec := interruptSpec("app")
			spec.Paths, spec.Stop = []string{t.TempDir()}, true

			func() {
				defer func() {
					if r := recover(); (r != nil) != tc.panics {
						t.Errorf("recovered %v, want a panic: %v", r, tc.panics)
					}
				}()
				if err := RunBackup(ctx, spec, d); err == nil {
					t.Error("the run reported success")
				}
			}()
			if got, want := fd.seen(), []string{"stop", "start"}; !reflect.DeepEqual(got, want) {
				t.Errorf("runtime saw %q, want %q", got, want)
			}
		})
	}
}

// stopStartContexts records the state of the contexts a runtime's Stop and
// Start are called with.
type stopStartContexts struct {
	*runtimetest.Runtime
	inStop    func()
	stopEnded bool // the stop's context ended with the run's
	bounded   bool // the start's context is alive and has a deadline
}

func (r *stopStartContexts) Stop(ctx context.Context, _ string, _ int) error {
	r.inStop()
	r.stopEnded = ctx.Err() != nil
	return nil
}

func (r *stopStartContexts) Start(ctx context.Context, _ string) error {
	_, ok := ctx.Deadline()
	r.bounded = ok && ctx.Err() == nil
	return nil
}

// A cancel does not abandon a stop halfway: an engine answers a start sent
// during a stop with "already started", and the container would end up down.
func TestCancelSeesTheStopThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &stopStartContexts{Runtime: runtimetest.New(), inStop: cancel}
	rt.Containers = []runtime.Container{{ID: "c1", State: "running"}}
	eng, calls := fakeRestic(t, "", "")
	d := interruptDeps(t, rt, eng)
	spec := interruptSpec("app")
	spec.Paths, spec.Stop = []string{t.TempDir()}, true

	if err := RunBackup(ctx, spec, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want one that wraps context.Canceled", err)
	}
	if rt.stopEnded {
		t.Error("the stop was abandoned when the run was cancelled")
	}
	if !rt.bounded {
		t.Error("the start ran on an ended context or one with no time limit")
	}
	if contains(calls(), "backup") {
		t.Error("a backup started after the run was cancelled")
	}
}

// ballast.stop acts on a container that is running, and on no other.
func TestStopLeavesAStoppedContainerAlone(t *testing.T) {
	stopStart := []string{"stop", "start"}
	for state, want := range map[string][]string{
		"running":    stopStart,
		"paused":     stopStart,
		"restarting": stopStart,
		"exited":     nil,
		"created":    nil,
		"dead":       nil,
	} {
		t.Run(state, func(t *testing.T) {
			fd := &fakeDocker{state: state}
			d := interruptDeps(t, fd.serve(t), okEngine{})
			spec := interruptSpec("app")
			spec.Paths, spec.Stop = []string{t.TempDir()}, true

			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if got := fd.seen(); !reflect.DeepEqual(got, want) {
				t.Errorf("runtime saw %q, want %q", got, want)
			}
			if rec := readRunRecord(t, d.StateDir, "app"); rec.Stopped != (want != nil) {
				t.Errorf("stopped_for_backup = %v for a container that was %s", rec.Stopped, state)
			}
		})
	}
}

// A container whose state cannot be read is not stopped, and the run fails.
func TestInspectFailureFailsBeforeTheStop(t *testing.T) {
	fd := &fakeDocker{inspectErr: true}
	eng, calls := fakeRestic(t, "", "")
	d := interruptDeps(t, fd.serve(t), eng)
	spec := interruptSpec("app")
	spec.Paths, spec.Stop = []string{t.TempDir()}, true

	err := RunBackup(context.Background(), spec, d)
	if err == nil || !strings.Contains(err.Error(), "injected engine failure") {
		t.Fatalf("run error = %v, want the inspect failure", err)
	}
	if got := fd.seen(); len(got) != 0 {
		t.Errorf("runtime saw %q, want no stop and no start", got)
	}
	if contains(calls(), "backup") {
		t.Error("a backup ran on a container that was to be stopped first")
	}
}

// A run cancelled while the backed-up tree is hashed stops hashing, in the
// middle of a file too, so the container it stopped comes back at once.
func TestCancelEndsTheManifestPass(t *testing.T) {
	dir := t.TempDir()
	big, err := os.Create(filepath.Join(dir, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	// Sparse, so it takes no space, and far more than can be hashed in 10s.
	if err := big.Truncate(1 << 40); err != nil {
		t.Fatal(err)
	}
	big.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fd := &fakeDocker{}
	d := interruptDeps(t, fd.serve(t), duringBackup{okEngine{}, func() { time.AfterFunc(500*time.Millisecond, cancel) }})
	spec := interruptSpec("app")
	spec.Paths, spec.Stop, spec.VerifyConfigured = []string{dir}, true, true

	_ = runWithin(t, 10*time.Second, ctx, spec, d)
	if got, want := fd.seen(), []string{"stop", "start"}; !reflect.DeepEqual(got, want) {
		t.Errorf("runtime saw %q, want %q", got, want)
	}
	if left, _ := filepath.Glob(filepath.Join(d.StateDir, "manifests", "app", "*")); len(left) != 0 {
		t.Errorf("a cancelled pass left a manifest: %q", left)
	}
}
