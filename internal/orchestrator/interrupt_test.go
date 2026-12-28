// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/schedule"
	"github.com/tagwright/ballast/internal/testdata/testscript"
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

	mu     sync.Mutex
	calls  []string
	cmds   []string // command of exec e<n>
	starts int      // times the container was started
}

// setState moves the container to state, and counts it when that starts it.
func (f *fakeDocker) setState(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if state == "running" && f.state != "" && f.state != "running" {
		f.starts++
	}
	f.state = state
}

type execBehavior struct {
	noisy  bool   // writes stdout until its connection breaks
	silent bool   // never writes and never ends
	out    string // written first
	cut    bool   // the connection drops while the command still runs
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
		f.mu.Lock()
		state, startedAt := f.state, time.Date(2026, 1, 1+f.starts, 0, 0, 0, 0, time.UTC)
		f.mu.Unlock()
		if state == "" {
			state = "running"
		}
		fmt.Fprintf(w, `{"Id":"c1","Name":"/c1","State":{"Status":%q,"StartedAt":%q}}`, state, startedAt.Format(time.RFC3339Nano))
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
		var id int
		_, _ = fmt.Sscanf(p[strings.Index(p, "/exec/e"):], "/exec/e%d/json", &id)
		f.mu.Lock()
		cut := f.behavior(f.cmds[id]).cut
		f.mu.Unlock()
		if cut {
			fmt.Fprint(w, `{"ID":"e","ExitCode":null,"Running":true}`)
			return
		}
		fmt.Fprint(w, `{"ID":"e","ExitCode":0,"Running":false}`)
	case strings.HasSuffix(p, "/containers/c1/stop"):
		f.add("stop")
		if f.onStop != nil {
			f.onStop()
		}
		f.setState("exited")
		if f.stopErr {
			fail()
			return
		}
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(p, "/containers/c1/start"):
		f.add("start")
		f.setState("running")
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
	saved := `{"id":"` + testSnapshotID + `","time":"2026-01-01T00:00:00Z"}`
	script := "#!/bin/sh\ncase \"$1\" in backup) echo backup;; *) echo \"$*\";; esac >> '" + log + "'\n" +
		"case \"$1\" in\nbackup)\n" + backup + "\n;;\nforget)\n[ \"$2\" = --dry-run ] && exec echo '[{\"keep\":[" + saved + "]}]'\n" + forget + "\n;;\nsnapshots) echo '[" + saved + "]';;\nversion) echo 'restic 0.20.0';;\nesac\n"
	testscript.Write(t, bin, script)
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
	Exit       int      `json:"exit"`
	Error      *string  `json:"error"`
	SnapshotID *string  `json:"snapshot_id"`
	Stopped    bool     `json:"stopped_for_backup"`
	Paths      []string `json:"paths"`
	Retention  *struct {
		Applied bool `json:"applied"`
	} `json:"retention"`
	Manifest *struct {
		Location string `json:"location"`
	} `json:"manifest"`
	Streams []struct {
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
// a timeout, a cancel and a lost connection, and say so when the delete fails.
func TestCutDumpSnapshotIsDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		cancel bool
		forget string
		want   error // nil when the connection is lost
	}{
		"timeout":                    {false, "", context.DeadlineExceeded},
		"cancel":                     {true, "", context.Canceled},
		"timeout, the delete fails":  {false, "echo 'Fatal: repository is gone' >&2; exit 1", context.DeadlineExceeded},
		"cancel, the delete is slow": {true, "sleep 2", context.Canceled},
		"the connection is lost":     {false, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			lost := tc.want == nil
			fd := &fakeDocker{execs: map[string]execBehavior{"dump": {silent: !lost, cut: lost, out: "half a dump"}}}
			eng, calls := fakeRestic(t, readsToEOF, tc.forget)
			d := interruptDeps(t, fd.serve(t), eng)
			spec := interruptSpec("db")
			spec.Streams = []discovery.StreamSpec{{ID: "db", Command: "dump", Filename: "db", Timeout: time.Minute}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(time.Second, cancel)
			} else if !lost {
				spec.Streams[0].Timeout = time.Second
			}

			err := runWithin(t, 15*time.Second, ctx, spec, d)
			if lost && (err == nil || !strings.Contains(err.Error(), "the connection to the engine ended") || strings.Contains(err.Error(), "non-zero")) {
				t.Fatalf("run error = %v, want one that says the connection ended, and names no exit code", err)
			}
			if !lost && !errors.Is(err, tc.want) {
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

func (e *partReader) DeleteSnapshots(ctx context.Context, _ engine.Repo, ids ...string) error {
	_, e.hasDeadline = ctx.Deadline()
	e.deleted = append(e.deleted, ids...)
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

// exec.post.timeout=0 is a limit of five minutes, not none: the run has nothing
// else to end the wait for a hook that hangs.
func TestPostHookWithTimeoutZeroIsGivenUpOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := runtimetest.New()
		hook := make(chan struct{})
		rt.ExecResults = []runtimetest.ExecResult{{Match: "maintenance off", Block: hook}}
		d := interruptDeps(t, rt, okEngine{})
		d.Config.EnableExec, d.Config.DefaultDestination = true, "local"
		spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "hooks", State: "running", Labels: map[string]string{
			"ballast.enable": "true", "ballast.volumes": "none", "ballast.password-secret": "pw",
			"ballast.exec.post": "maintenance off", "ballast.exec.post.timeout": "0",
		}}, d.Config)
		if err != nil {
			t.Fatal(err)
		}
		spec.Paths = []string{t.TempDir()}

		var took time.Duration
		start := time.Now()
		go func() {
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Errorf("RunBackup: %v", err)
			}
			took = time.Since(start)
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		if took < 5*time.Minute || took > 6*time.Minute {
			t.Errorf("the run took %v (0 is still waiting after an hour), want the hook given up on after 5m", took)
		}
		close(hook) // the hook's reader ends with it
		synctest.Wait()
	})
}

// fullDisk is an engine that saves nothing.
type fullDisk struct{ okEngine }

func (fullDisk) Backup(context.Context, engine.BackupRequest) (engine.BackupResult, error) {
	return engine.BackupResult{}, errors.New("disk full")
}

// A post-hook that fails or hangs can leave the service locked or in maintenance.
// The one notification of the run says so, next to whatever else it has to say, and
// is not an Info. The run itself ends as it would have.
func TestNotificationTellsOfAFailedPostHook(t *testing.T) {
	const leftBehind = " The service may still be in the state exec.pre left it in."
	hang := make(chan struct{})
	defer close(hang)
	fails := runtimetest.ExecResult{Match: "maintenance off", Exit: 3}
	hangs := runtimetest.ExecResult{Match: "maintenance off", Block: hang}
	const exit3, gaveUp = " exec.post failed: non-zero exit: runtimetest: command exited 3.", " exec.post failed: gave up on the command before it ended (it may still be running in the container): context deadline exceeded."
	for _, tc := range []struct {
		name  string
		post  runtimetest.ExecResult
		noPre bool
		stop  bool // ballast.stop, and the container is down
		held  bool // no old snapshots are deleted
		fails bool // the backup does
		mute  bool
		level courier.Level
		title string
		ends  string // of the text
	}{
		{name: "it works", level: courier.LevelInfo, title: "Backup OK: app", ends: "."},
		{name: "it fails", post: fails, level: courier.LevelWarning, title: "Backup OK, exec.post failed: app", ends: exit3 + leftBehind},
		{name: "it hangs", post: hangs, level: courier.LevelWarning, title: "Backup OK, exec.post failed: app", ends: gaveUp + leftBehind},
		{name: "no exec.pre", post: fails, noPre: true, level: courier.LevelWarning, title: "Backup OK, exec.post failed: app", ends: exit3},
		{name: "with other warnings", post: fails, stop: true, held: true, level: courier.LevelWarning,
			title: "Backup OK, container not running, exec.post failed, no old snapshots deleted: app", ends: exit3 + leftBehind + " No old snapshots were deleted. A label is wrong."},
		{name: "the backup fails", post: fails, fails: true, level: courier.LevelError, title: "Backup FAILED: app", ends: "failed after 0s." + exit3 + leftBehind + " The backup's error: filesystem backup: disk full"},
		{name: "the backup fails, and it works", fails: true, level: courier.LevelError, title: "Backup FAILED: app", ends: "disk full"},
		{name: "notifications are off", post: fails, mute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := runtimetest.New()
			rt.Containers = []runtime.Container{{ID: "c1", Name: "app", State: "running"}}
			if tc.post.Match != "" {
				rt.ExecResults = []runtimetest.ExecResult{tc.post}
			}
			var eng engine.Engine = okEngine{}
			if tc.fails {
				eng = fullDisk{}
			}
			d := interruptDeps(t, rt, eng)
			notifier, sent := captureNotifier(t)
			d.Notifier = notifier
			spec := interruptSpec("app")
			spec.Paths, spec.NotifySuppress = []string{t.TempDir()}, tc.mute
			spec.ExecPost = &discovery.HookSpec{Command: "maintenance off", Timeout: 100 * time.Millisecond}
			if !tc.noPre {
				spec.ExecPre = &discovery.HookSpec{Command: "maintenance on", Timeout: time.Minute}
			}
			if tc.stop {
				spec.Stop, rt.Containers[0].State = true, "exited"
			}
			if tc.held {
				spec.RetentionHeld = []string{"A label is wrong."}
			}

			if err := RunBackup(context.Background(), spec, d); (err != nil) != tc.fails {
				t.Errorf("RunBackup: %v, want an error: %v", err, tc.fails)
			}
			if rec := readRunRecord(t, d.StateDir, "app"); (rec.Exit != 0) != tc.fails {
				t.Errorf("record exit = %d, want a failed run: %v", rec.Exit, tc.fails)
			}
			if tc.mute {
				if len(sent.sent) != 0 {
					t.Errorf("notify.suppress is set, and the run sent %+v", sent.sent)
				}
				return
			}
			if len(sent.sent) != 1 {
				t.Fatalf("notifications = %+v, want one", sent.sent)
			}
			n := sent.sent[0]
			if n.Level != tc.level || n.Title != tc.title || !strings.HasSuffix(n.Body, tc.ends) {
				t.Errorf("%q at %v: %q\nwant %q at %v, and a text that ends with %q", n.Title, n.Level, n.Body, tc.title, tc.level, tc.ends)
			}
			if told := strings.Count(n.Title+n.Body, "exec.post failed"); tc.post.Match == "" && told != 0 {
				t.Errorf("a hook that worked is said to have failed: %+v", n)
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

// slowStop is a runtime whose container goes down a while after it was asked to
// stop. Until then a start is answered the way Docker answers it: as done, with
// no effect.
type slowStop struct {
	*runtimetest.Runtime
	downAfter time.Duration // from the stop, 0 for never
	gaveUp    time.Duration // when Stop returns an error of its own, 0 to wait for the container
	startErr  error

	stopAt, startedAt time.Time
	up                bool // started again since it went down
	starts, inspects  int
}

func (r *slowStop) isDown() bool {
	return !r.stopAt.IsZero() && r.downAfter > 0 && !r.up && time.Since(r.stopAt) >= r.downAfter
}

func (r *slowStop) Inspect(context.Context, string) (runtime.Container, error) {
	r.inspects++
	c := runtime.Container{ID: "c1", State: "running", StartedAt: r.startedAt}
	if r.isDown() {
		c.State = "exited"
	}
	return c, nil
}

func (r *slowStop) Stop(ctx context.Context, _ string, _ int) error {
	r.stopAt = time.Now()
	var gaveUp, down <-chan time.Time
	if r.gaveUp > 0 {
		gaveUp = time.After(r.gaveUp)
	}
	if r.downAfter > 0 {
		down = time.After(r.downAfter)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gaveUp:
		return errors.New("container did not receive an exit event")
	case <-down:
		return nil
	}
}

func (r *slowStop) Start(context.Context, string) error {
	r.starts++
	if r.isDown() {
		if r.startErr != nil {
			return r.startErr
		}
		r.up, r.startedAt = true, time.Now()
	}
	return nil
}

// A stop that does not finish in time goes on in the engine, and the container
// goes down after ballast has already asked it to start. ballast keeps asking
// until the container has really started again. When it never sees that, the
// run's error and its record say that the container may be down.
func TestStopThatFinishesLateIsFollowedByAStart(t *testing.T) {
	for name, tc := range map[string]struct {
		rt   slowStop
		up   bool   // the container runs at the end, and ballast knows it
		says string // in the run's error
	}{
		"in time":                        {rt: slowStop{downAfter: 10 * time.Second}, up: true},
		"after the limit on the stop":    {rt: slowStop{downAfter: 63 * time.Second}, up: true, says: "deadline exceeded"},
		"at the end of the second limit": {rt: slowStop{downAfter: 117 * time.Second}, up: true, says: "deadline exceeded"},
		"after the engine gave up on it": {rt: slowStop{downAfter: 40 * time.Second, gaveUp: 35 * time.Second}, up: true, says: "exit event"},
		"never":                          {rt: slowStop{}, says: "last seen running"},
		"late, and the start fails":      {rt: slowStop{downAfter: 63 * time.Second, startErr: errors.New("port is taken")}, says: "port is taken"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &tc.rt
				rt.Runtime, rt.startedAt = runtimetest.New(), time.Now().Add(-time.Hour)
				d := interruptDeps(t, rt, okEngine{})
				spec := interruptSpec("app")
				spec.Paths, spec.Stop = []string{t.TempDir()}, true

				began := time.Now()
				err := RunBackup(context.Background(), spec, d)
				if took := time.Since(began); took > stopTimeout+startTimeout {
					t.Errorf("the run took %v, want at most %v", took, stopTimeout+startTimeout)
				}

				time.Sleep(10 * time.Minute) // whatever the engine still had under way is over
				if up := !rt.isDown() && rt.up; up != tc.up {
					t.Errorf("started again = %v after %d starts, want %v", up, rt.starts, tc.up)
				}
				const mayBeDown = "restart container after backup, it may be down"
				rec := readRunRecord(t, d.StateDir, "app")
				if tc.says == "" {
					if err != nil {
						t.Errorf("RunBackup: %v", err)
					}
					if rt.starts != 1 || rt.inspects != 1 || rec.Exit != 0 {
						t.Errorf("a clean stop took %d starts and %d inspects with exit %d, want 1, 1 and 0", rt.starts, rt.inspects, rec.Exit)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), mayBeDown) == tc.up {
					t.Errorf("run error = %v, want one with %q, and with %q: %v", err, tc.says, mayBeDown, !tc.up)
				}
				if rec.Exit == 0 || rec.Error == nil || *rec.Error != err.Error() {
					t.Errorf("record exit = %d error = %v, want the run's own error", rec.Exit, rec.Error)
				}
			})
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

// ballast.stop acts on a container that is running, and on no other. One that
// was already down is backed up as it is. The run succeeds and says so in a
// warning, in the log and to the notifier, since "Backup OK" alone would hide a
// service that an interrupted run left down.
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
			var logs bytes.Buffer
			d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			notifier, sent := captureNotifier(t)
			d.Notifier = notifier
			spec := interruptSpec("app")
			spec.Paths, spec.Stop = []string{t.TempDir()}, true

			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if got := fd.seen(); !reflect.DeepEqual(got, want) {
				t.Errorf("runtime saw %q, want %q", got, want)
			}
			rec := readRunRecord(t, d.StateDir, "app")
			if rec.Stopped != (want != nil) {
				t.Errorf("stopped_for_backup = %v for a container that was %s", rec.Stopped, state)
			}
			if rec.Exit != 0 || rec.Error != nil || rec.SnapshotID == nil {
				t.Errorf("record exit = %d error = %v snapshot = %v, want a good run", rec.Exit, rec.Error, rec.SnapshotID)
			}

			level, says := courier.LevelInfo, "Backup OK: app"
			if want == nil {
				level, says = courier.LevelWarning, "The container is not running ("+state+"), and ballast did not start it."
			}
			if len(sent.sent) != 1 || sent.sent[0].Level != level || !strings.Contains(sent.sent[0].Title+"\n"+sent.sent[0].Body, says) {
				t.Errorf("notifications = %+v, want one at level %v with %q", sent.sent, level, says)
			}
			warned := strings.Contains(logs.String(), "level=WARN") && strings.Contains(logs.String(), "ballast did not start it")
			if warned != (want == nil) {
				t.Errorf("warned in the log = %v for a container that was %s:\n%s", warned, state, logs.String())
			}

			spec.NotifySuppress = true
			fd.setState(state)
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if len(sent.sent) != 1 {
				t.Errorf("notify.suppress is set, and the run still sent %+v", sent.sent[1:])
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
