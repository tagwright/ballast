// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
)

// benignEngine is a no-op engine.Engine whose every method succeeds. The
// failure this test injects is at the runtime layer (the stream dump exec), so
// the engine must not be what fails: it is here only so RunBackup reaches the
// stream step where the injected fault lands.
type benignEngine struct{}

func (benignEngine) EnsureRepo(context.Context, engine.Repo) error { return nil }
func (benignEngine) Backup(context.Context, engine.BackupRequest) (engine.BackupResult, error) {
	return engine.BackupResult{}, nil
}
func (benignEngine) PlanForget(context.Context, engine.Repo, engine.RetentionPolicy) (engine.ForgetPlan, error) {
	return engine.ForgetPlan{}, nil
}
func (benignEngine) DeleteSnapshots(context.Context, engine.Repo, ...string) error { return nil }
func (benignEngine) Prune(context.Context, engine.Repo) error                      { return nil }
func (benignEngine) Check(context.Context, engine.Repo, bool) error                { return nil }
func (benignEngine) Snapshots(context.Context, engine.Repo) ([]engine.Snapshot, error) {
	return nil, nil
}
func (benignEngine) List(context.Context, engine.Repo, string, string, func(engine.Node)) error {
	return nil
}
func (benignEngine) Restore(context.Context, engine.RestoreRequest) error { return nil }
func (benignEngine) Name() string                                         { return "benign" }

// TestRun_InjectedDumpFailureSurfaces is the exemplar Level 2 wiring test for
// the Testing Standard: it drives ballast through its real
// production entry seam, run(Deps), with the canonical fake runtime, injects a
// failure on a runtime operation (the stream dump exec), and asserts that
// failure SURFACES in the run record as a non-zero exit with an error, never a
// silent pass. Without the injected fault (Faults.Exec) this test would prove
// only the happy path, which the suite audit found is where the fake tier
// misses every real bug; the standard forbids a double with no error knob for
// exactly that reason.
func TestRun_InjectedDumpFailureSurfaces(t *testing.T) {
	stateDir := t.TempDir()

	rt := runtimetest.New()
	rt.Containers = []runtime.Container{{
		ID:    "c-abc123",
		Name:  "kimai-db",
		State: "running",
		Image: "mysql:8.4",
		Labels: map[string]string{
			"ballast.enable":              "true",
			"ballast.name":                "kimai",
			"ballast.volumes":             "none",
			"ballast.stream.dump.command": "mysqldump --databases kimai",
			"ballast.schedule":            "@every 1ms",
		},
	}}
	// The injected failure: the dump exec fails on demand. This is the knob
	// the standard requires a wiring test to trip.
	injected := errors.New("injected dump failure")
	rt.Faults.Exec = injected

	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}

	splayOff := false
	cfg := &config.Config{
		Runtime:            "docker",
		Destinations:       map[string]config.Destination{"local": {URL: "/repos"}},
		DefaultDestination: "local",
		Retention:          "daily=7",
		EnableExec:         true,
		Concurrency:        1,
		Splay:              &splayOff,
		StateDir:           stateDir,
	}

	deps := Deps{
		Runtime:  rt,
		Engine:   benignEngine{},
		Notifier: notifier,
		Clock:    rt.Clock.Now, // fake clock drives the scheduler deterministically
		Config:   cfg,
		Version:  "test",
		HostID:   "h_0000000000000000",
		StateDir: stateDir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx, deps) }()

	recPath := waitForRunRecord(t, filepath.Join(stateDir, "runs", "kimai"), 10*time.Second)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after ctx cancel")
	}

	var rec struct {
		Exit  int     `json:"exit"`
		Error *string `json:"error"`
	}
	b, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("read run record: %v", err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("unmarshal run record: %v", err)
	}

	if rec.Exit == 0 {
		t.Fatalf("injected dump failure did not surface: run record has exit 0 (a silent success)")
	}
	if rec.Error == nil || *rec.Error == "" {
		t.Fatalf("injected dump failure did not surface: run record has no error string")
	}
}

// TestRun_InjectedListFailureSurfaces asserts that a failure of the initial
// discovery's container List (Faults.List) surfaces as an error RETURN from
// run, never a daemon that starts up having quietly discovered nothing. This
// is the discover-seam companion to the dump-exec wiring test above: List is
// the runtime op the initial discovery pass depends on, and its failure must
// abort startup loudly.
func TestRun_InjectedListFailureSurfaces(t *testing.T) {
	stateDir := t.TempDir()

	rt := runtimetest.New()
	injected := errors.New("injected list failure")
	rt.Faults.List = injected

	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}

	deps := Deps{
		Runtime:  rt,
		Engine:   benignEngine{},
		Notifier: notifier,
		Clock:    rt.Clock.Now,
		Config:   baseConfig(stateDir),
		Version:  "test",
		HostID:   "h_0000000000000000",
		StateDir: stateDir,
	}

	// run returns synchronously here: the initial discovery pass fails before
	// the watch goroutine or the scheduler ever start.
	err = run(context.Background(), deps)
	if err == nil {
		t.Fatal("injected List failure did not surface: run returned nil (a silent start with no discovery)")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("run error does not wrap the injected List failure: %v", err)
	}
}

// TestRun_InjectedWatchFailureSurfaces asserts that an error delivered on the
// lifecycle watch's error channel (Faults.Watch) surfaces in the daemon log
// rather than being swallowed. The watch loop is a background goroutine with no
// return value and no run record, so its structured error log is the surface
// the standard requires it not to drop silently.
func TestRun_InjectedWatchFailureSurfaces(t *testing.T) {
	stateDir := t.TempDir()

	rt := runtimetest.New()
	injected := errors.New("injected watch failure")
	rt.Faults.Watch = injected

	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	deps := Deps{
		Runtime:  rt,
		Engine:   benignEngine{},
		Notifier: notifier,
		Logger:   logger,
		Clock:    rt.Clock.Now,
		Config:   baseConfig(stateDir),
		Version:  "test",
		HostID:   "h_0000000000000000",
		StateDir: stateDir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx, deps) }()

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logBuf.String(), "daemon: watch error") {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("injected watch failure did not surface in the daemon log within 10s; log:\n%s", logBuf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after ctx cancel")
	}

	if !strings.Contains(logBuf.String(), "injected watch failure") {
		t.Fatalf("watch-error log did not carry the injected error text; log:\n%s", logBuf.String())
	}
}

// TestRun_InjectedStopFailureSurfaces asserts that a failure to stop a
// ballast.stop=true service's container (Faults.Stop) surfaces in that run's
// record as a non-zero exit with an error, never a silent success. Driven
// through the full run(Deps) seam so the scheduler actually fires the backup
// and the record is written the production way. The bubble drives the clock
// through the minute ballast spends on starting a container whose stop failed.
func TestRun_InjectedStopFailureSurfaces(t *testing.T) {
	synctest.Test(t, injectedStopFailure)
}

func injectedStopFailure(t *testing.T) {
	stateDir := t.TempDir()

	rt := runtimetest.New()
	rt.Containers = []runtime.Container{{
		ID:    "c-stop01",
		Name:  "pg",
		State: "running",
		Image: "postgres:16",
		Labels: map[string]string{
			"ballast.enable":   "true",
			"ballast.name":     "pg",
			"ballast.volumes":  "none",
			"ballast.stop":     "true",
			"ballast.schedule": "@every 1ms",
		},
	}}
	injected := errors.New("injected stop failure")
	rt.Faults.Stop = injected

	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}

	cfg := baseConfig(stateDir)
	cfg.EnableStop = true // the global gate ballast.stop requires

	deps := Deps{
		Runtime:  rt,
		Engine:   benignEngine{},
		Notifier: notifier,
		Clock:    time.Now,
		Config:   cfg,
		Version:  "test",
		HostID:   "h_0000000000000000",
		StateDir: stateDir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx, deps) }()

	recPath := waitForRunRecord(t, filepath.Join(stateDir, "runs", "pg"), 2*time.Minute)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Minute): // the next run may have begun
		t.Fatal("run did not return after ctx cancel")
	}

	var rec struct {
		Exit  int     `json:"exit"`
		Error *string `json:"error"`
	}
	b, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("read run record: %v", err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("unmarshal run record: %v", err)
	}

	if rec.Exit == 0 {
		t.Fatal("injected stop failure did not surface: run record has exit 0 (a silent success)")
	}
	if rec.Error == nil || *rec.Error == "" {
		t.Fatal("injected stop failure did not surface: run record has no error string")
	}
	if !strings.Contains(*rec.Error, injected.Error()) || !strings.Contains(*rec.Error, "it may be down") {
		t.Fatalf("record error = %q, want the stop failure and that the container may be down", *rec.Error)
	}
}

// countingEngine counts the backups that reach it, by service, and keeps the
// ones for hold open until their context ends.
type countingEngine struct {
	benignEngine
	mu   sync.Mutex
	runs map[string]int
	hold string
}

func (e *countingEngine) EnsureRepo(ctx context.Context, repo engine.Repo) error {
	service := filepath.Base(repo.URL)
	e.mu.Lock()
	e.runs[service]++
	e.mu.Unlock()
	if service == e.hold {
		<-ctx.Done()
	}
	return ctx.Err()
}

func (e *countingEngine) count(service string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runs[service]
}

// backupEngine makes a snapshot of every backup, and notes when each one began
// and what it read. The hooks, where set, stand in for a slow or failing restic.
type backupEngine struct {
	benignEngine
	during    func(service string) // runs while a backup does
	planning  func()               // runs while the old snapshots are looked for
	snapshots func() ([]engine.Snapshot, error)
	restore   func(context.Context) error
	maintain  func(ctx context.Context, repo string) error // is a prune or a check
	reading   func(ctx context.Context, repo string) error // is a check that reads the data, in place of maintain

	mu             sync.Mutex
	began          map[string][]time.Time
	paths          map[string][]string
	ended          int
	prunes, checks int
	methods        map[string][]string // of the checks of each service, in order
}

func (e *backupEngine) Backup(_ context.Context, req engine.BackupRequest) (engine.BackupResult, error) {
	service := filepath.Base(req.Repo.URL)
	e.mu.Lock()
	if e.began == nil {
		e.began, e.paths = map[string][]time.Time{}, map[string][]string{}
	}
	e.began[service] = append(e.began[service], time.Now())
	e.paths[service] = req.Paths
	during := e.during
	e.mu.Unlock()
	if during != nil {
		during(service)
	}
	e.mu.Lock()
	e.ended++
	e.mu.Unlock()
	return engine.BackupResult{SnapshotID: "0123abcd"}, nil
}

func (e *backupEngine) PlanForget(context.Context, engine.Repo, engine.RetentionPolicy) (engine.ForgetPlan, error) {
	e.mu.Lock()
	planning := e.planning
	e.mu.Unlock()
	if planning != nil {
		planning()
	}
	return engine.ForgetPlan{Keep: []engine.Snapshot{{ID: "0123abcd", Time: time.Now()}}}, nil
}

func (e *backupEngine) Prune(ctx context.Context, repo engine.Repo) error {
	e.mu.Lock()
	e.prunes++
	e.mu.Unlock()
	return e.maintained(ctx, repo)
}

func (e *backupEngine) Check(ctx context.Context, repo engine.Repo, readData bool) error {
	service, method := filepath.Base(repo.URL), "metadata"
	if readData {
		method = "read-data"
	}
	e.mu.Lock()
	e.checks++
	if e.methods == nil {
		e.methods = map[string][]string{}
	}
	e.methods[service] = append(e.methods[service], method)
	e.mu.Unlock()
	if readData && e.reading != nil {
		return e.reading(ctx, service)
	}
	return e.maintained(ctx, repo)
}

func (e *backupEngine) maintained(ctx context.Context, repo engine.Repo) error {
	if e.maintain == nil {
		return nil
	}
	return e.maintain(ctx, filepath.Base(repo.URL))
}

func (e *backupEngine) Snapshots(_ context.Context, repo engine.Repo) ([]engine.Snapshot, error) {
	if e.snapshots != nil {
		return e.snapshots()
	}
	return []engine.Snapshot{{ID: "0123abcd", Host: filepath.Base(repo.URL), Time: time.Now()}}, nil
}

func (e *backupEngine) Restore(ctx context.Context, _ engine.RestoreRequest) error {
	if e.restore != nil {
		return e.restore(ctx)
	}
	return nil
}

// count is how many backups of service have begun.
func (e *backupEngine) count(service string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.began[service])
}

// read is what the last backup of service read.
func (e *backupEngine) read(service string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.paths[service]
}

// listingEngine notes the folders a verify asks a snapshot for.
type listingEngine struct {
	backupEngine
	listed []string
}

func (e *listingEngine) List(_ context.Context, _ engine.Repo, _, dir string, _ func(engine.Node)) error {
	e.listed = append(e.listed, dir)
	return nil
}

// The snapshot of a service whose mount is a symlink holds the folder behind
// it, so that is where a scheduled verify has to look for verify.include.
func TestScheduledVerifyLooksBehindASymlinkedMount(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"srv", "disk/photos"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/mnt/disk/photos", filepath.Join(dir, "srv/photos")); err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig(filepath.Join(dir, "state"))
	cfg.HostRoots = map[string]string{"/srv": filepath.Join(dir, "srv"), "/mnt/disk": filepath.Join(dir, "disk")}
	c := runtime.Container{ID: "c1", Name: "app", State: "running",
		Labels: map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw", "ballast.verify.include": "/photos/2026"},
		Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/photos", Destination: "/photos"}}}
	spec, _, err := discovery.Discover(c, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt, eng := runtimetest.New(), &listingEngine{}
	rt.Containers = []runtime.Container{c}
	runScheduledVerify(context.Background(), newRegistry(), orchestrator.Deps{Runtime: rt, Engine: eng, Config: cfg, StateDir: cfg.StateDir,
		HostID: "h_0000000000000000", Resolver: func(string) (string, error) { return "synthetic-password", nil }}, spec, discardLog(), nil)
	if want := []string{filepath.Join(dir, "disk/photos")}; !slices.Equal(eng.listed, want) {
		t.Errorf("the verify listed %v, want %v", eng.listed, want)
	}
}

// totals counts the backups that have ended, the prunes and the checks.
func (e *backupEngine) totals() (ended, prunes, checks int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ended, e.prunes, e.checks
}

// minutes lists when the backups of service began, in minutes since start.
func (e *backupEngine) minutes(service string, start time.Time) []float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []float64
	for _, at := range e.began[service] {
		out = append(out, at.Sub(start).Minutes())
	}
	return out
}

// volumeContainer is a running container with one named volume and the given
// labels.
func volumeContainer(name string, labels map[string]string) runtime.Container {
	return runtime.Container{
		ID:     "c-" + name,
		Name:   name,
		State:  "running",
		Image:  "busybox",
		Labels: labels,
		Mounts: []runtime.Mount{{
			Type: runtime.MountVolume, Name: name + "-data",
			Source: "/var/lib/docker/volumes/" + name + "-data/_data", Destination: "/data",
		}},
	}
}

// volumeConfig is baseConfig for containers with a named volume, with the
// global schedule set and ballast.stop allowed.
func volumeConfig(stateDir, expr string) *config.Config {
	cfg := baseConfig(stateDir)
	cfg.HostRoots = map[string]string{"/var/lib/docker/volumes": "/var/lib/docker/volumes"}
	cfg.EnableStop = true
	cfg.Schedule = expr
	return cfg
}

// runaway is a log handler that ends the goroutine that writes a thousand
// records to it, so a loop that never stops logging fails its test instead of
// hanging it.
type runaway struct{ n atomic.Int64 }

func (h *runaway) Enabled(context.Context, slog.Level) bool { return true }
func (h *runaway) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *runaway) WithGroup(string) slog.Handler            { return h }
func (h *runaway) Handle(context.Context, slog.Record) error {
	if h.n.Add(1) >= 1000 {
		goruntime.Goexit()
	}
	return nil
}

// catchDefaultLog points the process-wide default logger at a runaway handler
// for one test.
func catchDefaultLog(t *testing.T) *runaway {
	t.Helper()
	caught := &runaway{}
	previous, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(caught))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(os.Stderr) // SetDefault redirected the log package and does not put it back
		log.SetFlags(flags)
	})
	return caught
}

// startDaemon runs the daemon in a synctest bubble, on the bubble's clock, over
// the given containers.
func startDaemon(eng engine.Engine, notifier *courier.Beacon, logs io.Writer, stateDir string, containers ...runtime.Container) (stop func() error) {
	rt := runtimetest.New()
	rt.Containers = containers
	return startDeps(Deps{
		Runtime:  rt,
		Engine:   eng,
		Notifier: notifier,
		Logger:   slog.New(slog.NewJSONHandler(logs, nil)),
		Config:   baseConfig(stateDir),
	})
}

// startDeps runs the daemon in a synctest bubble over d, on the bubble's clock
// unless d has one. stop cancels it and returns run's error, or an error if run
// never got to return.
func startDeps(d Deps) (stop func() error) {
	if d.Clock == nil {
		d.Clock = time.Now
	}
	d.Version = "test"
	d.HostID = "h_0000000000000000"
	d.StateDir = d.Config.StateDir
	ctx, cancel := context.WithCancel(context.Background())
	err := errors.New("run did not return: the scheduler was stuck in a loop")
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = run(ctx, d)
	}()
	return func() error {
		cancel()
		<-done
		return err
	}
}

// TestRun_ScheduleThatNeverFires drives the daemon with one service whose label
// names April 31 and one that runs every minute, for an hour. The bad label is
// logged as an error, the other service is backed up every minute, and the
// daemon stops when it is told to.
func TestRun_ScheduleThatNeverFires(t *testing.T) {
	stateDir := t.TempDir()
	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}
	catchDefaultLog(t)
	synctest.Test(t, func(t *testing.T) {
		eng := &countingEngine{runs: map[string]int{}}
		var logs syncBuffer
		stop := startDaemon(eng, notifier, &logs, stateDir,
			scheduledContainer("april", "0 3 31 4 *"), scheduledContainer("good", "@every 1m"))

		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		if n := eng.count("good"); n != 60 {
			t.Errorf("the service beside the bad schedule was backed up %d times in an hour, want 60", n)
		}
		if err := stop(); err != nil {
			t.Error(err)
		}
		if out := logs.String(); !strings.Contains(out, `0 3 31 4 *\" matches no date`) {
			t.Errorf("no error names the schedule that never fires, log:\n%s", out)
		}
	})
}

// TestRun_SchedulerUsesTheDaemonLogger holds one backup open while the next is
// due. The scheduler's overlap warning has to reach the daemon's own logger, in
// the format the operator configured, and not the process-wide default.
func TestRun_SchedulerUsesTheDaemonLogger(t *testing.T) {
	stateDir := t.TempDir()
	notifier, err := courier.New(courier.Config{}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}
	fallback := catchDefaultLog(t)
	synctest.Test(t, func(t *testing.T) {
		eng := &countingEngine{runs: map[string]int{}, hold: "slow"}
		var logs syncBuffer
		stop := startDaemon(eng, notifier, &logs, stateDir, scheduledContainer("slow", "@every 1m"))

		time.Sleep(2*time.Minute + time.Second)
		synctest.Wait()
		if n := eng.count("slow"); n != 1 {
			t.Errorf("%d backups started, want the one that is still running", n)
		}
		if out := logs.String(); !strings.Contains(out, "skipping overlapping run") {
			t.Errorf("the overlap warning is not in the daemon's log:\n%s", out)
		}
		if n := fallback.n.Load(); n != 0 {
			t.Errorf("%d records went to the default logger, want 0", n)
		}
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
}

// scheduledContainer is an opted-in container that has a schedule of its own.
func scheduledContainer(name, expr string) runtime.Container {
	return runtime.Container{
		ID:    "c-" + name,
		Name:  name,
		State: "running",
		Image: "busybox",
		Labels: map[string]string{
			"ballast.enable":   "true",
			"ballast.name":     name,
			"ballast.volumes":  "none",
			"ballast.schedule": expr,
		},
	}
}

// baseConfig is the minimal daemon config the run-seam wiring tests share: one
// local destination, a default retention, splay off and single concurrency for
// determinism, and the given state dir.
func baseConfig(stateDir string) *config.Config {
	splayOff := false
	return &config.Config{
		Runtime:            "docker",
		Destinations:       map[string]config.Destination{"local": {URL: "/repos"}},
		DefaultDestination: "local",
		Retention:          "daily=7",
		Concurrency:        1,
		Splay:              &splayOff,
		StateDir:           stateDir,
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent writes and reads, so a test
// can poll a logger's output while the daemon's own goroutines write to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// waitForRunRecord polls dir until a run-record JSON file appears, returning its
// path, or fails the test after timeout.
func waitForRunRecord(t *testing.T, dir string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
				return filepath.Join(dir, e.Name())
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no run record appeared under %s within %v", dir, timeout)
	return ""
}

// outage is a daemon that comes back at 09:00 on January 2, 2000, the time of a
// synctest bubble, after some time in which it was off.
type outage struct {
	rt   *scriptedRuntime
	eng  *backupEngine
	cfg  *config.Config
	sent *maintCapture
	zone *time.Location
	logs syncBuffer

	notifier *courier.Beacon
	halt     func() error
}

// afterOutage runs f in a bubble at 09:00 on January 2, over containers on the global
// schedule 0 3 * * *. f starts the daemon, which is stopped after it.
func afterOutage(t *testing.T, f func(t *testing.T, o *outage), containers ...runtime.Container) {
	t.Helper()
	o := &outage{cfg: volumeConfig(t.TempDir(), "0 3 * * *"), rt: newScriptedRuntime(containers...), eng: &backupEngine{}, zone: time.UTC}
	o.cfg.PruneSchedule, o.cfg.CheckSchedule = "@every 900h", "@every 900h"
	o.notifier, o.sent = captureNotifier(t)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(33 * time.Hour)
		f(t, o)
		if o.halt != nil {
			o.stop(t)
		}
	})
}

func (o *outage) start() {
	o.halt = startDeps(Deps{Runtime: o.rt, Engine: o.eng, Notifier: o.notifier, Config: o.cfg,
		Clock: func() time.Time { return time.Now().In(o.zone) }, Logger: slog.New(slog.NewJSONHandler(&o.logs, nil))})
}

func (o *outage) stop(t *testing.T) {
	t.Helper()
	if err := o.halt(); err != nil {
		t.Error(err)
	}
	o.halt = nil
}

// on is the time that "02 09:10" stands for.
func on(t *testing.T, when string) time.Time {
	t.Helper()
	at, err := time.Parse("2006-01-02 15:04", "2000-01-"+when)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// until waits for a time and for the daemon to have dealt with what is due then.
func (o *outage) until(t *testing.T, when string) {
	t.Helper()
	after(time.Until(on(t, when)))
}

// ran puts a run of service that began at when on record. change may be nil.
func (o *outage) ran(t *testing.T, service, when string, change func(*record.Run)) {
	t.Helper()
	at := on(t, when)
	run := &record.Run{RunID: "run-" + at.Format("0102150405"), HostID: "h_0000000000000000", Service: service, RepoID: "local:" + service,
		StartedAt: at.Format(time.RFC3339)}
	if change != nil {
		change(run)
	}
	if _, err := record.Write(o.cfg.StateDir, run); err != nil {
		t.Fatal(err)
	}
}

// backedUp compares when the backups of service began with want.
func (o *outage) backedUp(t *testing.T, service string, want ...string) {
	t.Helper()
	o.eng.mu.Lock()
	defer o.eng.mu.Unlock()
	var got []string
	for _, at := range o.eng.began[service] {
		got = append(got, at.Format("02 15:04"))
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s was backed up at %v, want %v", service, got, want)
	}
}

// logged compares how often the log has text with want.
func (o *outage) logged(t *testing.T, want int, text string) {
	t.Helper()
	if n := strings.Count(o.logs.String(), text); n != want {
		t.Errorf("the log has %q %d times, want %d:\n%s", text, n, want, o.logs.String())
	}
}

const (
	missedLine = `"level":"WARN","msg":"daemon: a backup was missed, it is made up for"`
	stopLine   = `"level":"WARN","msg":"daemon: a backup was missed, and ballast.stop keeps it from being made up for"`
)

// TestRun_MissedBackup starts the daemon after an outage, with different schedules
// and runs on record, and looks at the backups of the next day.
func TestRun_MissedBackup(t *testing.T) {
	labels := func(more ...string) map[string]string {
		all := map[string]string{"ballast.enable": "true"}
		for i := 0; i < len(more); i += 2 {
			all[more[i]] = more[i+1]
		}
		return all
	}
	schedule := func(expr string) map[string]string { return labels("ballast.schedule", expr) }
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	ran := func(whens ...string) func(*testing.T, *outage) {
		return func(t *testing.T, o *outage) {
			for _, when := range whens {
				o.ran(t, "app", when, nil)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		before func(t *testing.T, o *outage)
		want   []string // the backups until 12:00 on January 3
		log    string   // a line that the log has once, "" for none about a missed backup
	}{
		{"one slot", labels(), ran("01 03:00"), []string{"02 09:10", "03 03:00"}, missedLine + `,"service":"app","missed":"2000-01-02T03:00:00Z","runs_at":"2000-01-02T09:10:00Z"`},
		{"many slots", schedule("0 * * * *"), ran("01 03:00"), nil, `"missed":"2000-01-01T04:00:00Z","runs_at":"2000-01-02T09:10:00Z"`},
		{"none", labels(), ran("01 03:00", "02 03:00"), []string{"03 03:00"}, ""},
		{"nothing on record", labels(), ran(), []string{"03 03:00"}, ""},
		{"no state_dir", labels(), func(t *testing.T, o *outage) { ran("01 03:00")(t, o); o.cfg.StateDir = "" }, []string{"03 03:00"}, ""},

		{"the last run failed", labels(), func(t *testing.T, o *outage) {
			ran("01 03:00")(t, o)
			o.ran(t, "app", "02 03:00", func(r *record.Run) { r.Exit = 1 })
		}, []string{"03 03:00"}, ""},
		{"missed after a failed run", labels(), func(t *testing.T, o *outage) {
			o.ran(t, "app", "01 03:00", func(r *record.Run) { r.Exit = 1 })
		}, []string{"02 09:10", "03 03:00"}, missedLine},
		{"a run to another repository", labels(), func(t *testing.T, o *outage) {
			o.ran(t, "app", "02 03:00", func(r *record.Run) { r.RepoID = "local:elsewhere" })
		}, []string{"03 03:00"}, ""},
		{"missed after a run to another destination", labels(), func(t *testing.T, o *outage) {
			o.ran(t, "app", "01 03:00", func(r *record.Run) { r.RepoID = "attic:app" })
		}, []string{"02 09:10", "03 03:00"}, missedLine},
		{"a run of another host", labels(), func(t *testing.T, o *outage) {
			ran("01 03:00")(t, o)
			o.ran(t, "app", "02 03:00", func(r *record.Run) { r.HostID = "h_1111111111111111" })
		}, []string{"02 09:10", "03 03:00"}, missedLine},
		{"a run that is still to come", labels(), ran("01 03:00", "09 03:00"), []string{"02 09:10", "03 03:00"}, missedLine},
		{"only runs that are still to come", labels(), ran("09 03:00"), []string{"03 03:00"}, "daemon: no run record says when the service was last backed up"},
		{"a record that cannot be read", labels(), func(t *testing.T, o *outage) {
			ran("01 03:00")(t, o)
			damaged(t, o)
		}, []string{"02 09:10", "03 03:00"}, missedLine},
		{"only one that cannot be read", labels(), damaged, []string{"03 03:00"}, "daemon: no run record says when the service was last backed up"},

		{"the regular slot is sooner", schedule("5 9 * * *"), ran("01 09:05"), nil, ""},
		{"the regular slot is sooner, and one was missed", schedule("5 8,9 * * *"), ran("01 09:05"), []string{"02 09:05", "03 08:05", "03 09:05"}, `"missed":"2000-01-02T08:05:00Z","runs_at":"2000-01-02T09:05:00Z"`},
		{"the regular slot is at the same moment", schedule("10 8,9 * * *"), ran("01 09:10"), []string{"02 09:10", "03 08:10", "03 09:10"}, missedLine},
		{"the regular slot is a minute after", schedule("11 8,9 * * *"), ran("01 09:11"), []string{"02 09:10", "02 09:11", "03 08:11", "03 09:11"}, missedLine},
		{"elapsed time", schedule("@every 12h"), ran("01 15:00"), []string{"02 09:10", "02 21:10", "03 09:10"}, `"missed":"2000-01-02T03:00:00Z"`},
		{"elapsed time that is not over", schedule("@every 20h"), ran("01 15:00"), []string{"03 05:00"}, ""},
		{"a schedule that does not work", schedule("@dialy"), ran("01 03:00"), []string{"02 09:10", "03 03:00"}, missedLine},
		{"a period alias", schedule("@daily"), func(t *testing.T, o *outage) {
			splay := true
			o.cfg.Splay = &splay // app is at 03:04:29
			ran("01 03:04")(t, o)
		}, nil, missedLine},
		{"a clock that is ahead of UTC", labels(), func(t *testing.T, o *outage) {
			o.zone = tokyo
			ran("01 18:00")(t, o) // 03:00 there, and the slot after it is still to come
		}, []string{"02 18:00"}, ""},
		{"a schedule with a time zone", schedule("CRON_TZ=Asia/Tokyo 0 3 * * *"), ran("01 17:59"), []string{"02 09:10", "02 18:00"}, `"missed":"2000-01-01T18:00:00Z"`},
		{"a container that is down", labels(), func(t *testing.T, o *outage) {
			ran("01 03:00")(t, o)
			o.rt.containers[0].State = "exited"
		}, []string{"02 09:10", "03 03:00"}, missedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterOutage(t, func(t *testing.T, o *outage) {
				tc.before(t, o)
				o.start()
				o.until(t, "03 12:00")
				switch tc.name {
				case "many slots": // the one at 09:10, and then each hour
					tc.want = []string{"02 09:10"}
					for at := on(t, "02 10:00"); !at.After(time.Now()); at = at.Add(time.Hour) {
						tc.want = append(tc.want, at.Format("02 15:04"))
					}
				case "a period alias":
					tc.want = []string{"02 09:10", o.regular(t)}
				case "the regular slot is sooner":
					tc.want = []string{"02 09:05", "03 09:05"}
				}
				o.backedUp(t, "app", tc.want...)
				if tc.log == "" {
					o.logged(t, 0, "a backup was missed")
					o.logged(t, 0, "no run record says")
				} else {
					o.logged(t, 1, tc.log)
				}
				if tc.name != "a schedule that does not work" {
					checkAlerts(t, o.sent)
				}
			}, volumeContainer("app", tc.labels))
		})
	}
}

// damaged puts a run record that is cut short under app.
func damaged(t *testing.T, o *outage) {
	t.Helper()
	dir := filepath.Join(o.cfg.StateDir, "runs", "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cut.json"), []byte(`{"record": "ballast.run.v1", "started_at": "2000-01-02T0`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// regular is when the last backup of app began, which has to be in the window that
// the period aliases use.
func (o *outage) regular(t *testing.T) string {
	t.Helper()
	o.eng.mu.Lock()
	defer o.eng.mu.Unlock()
	all := o.eng.began["app"]
	if len(all) == 0 || all[len(all)-1].Hour() < 1 || all[len(all)-1].Hour() > 4 {
		t.Fatalf("no backup in the window: %v", all)
	}
	return all[len(all)-1].Format("02 15:04")
}

// TestRun_CatchUpAndWhatComesBetween has something happen in the ten minutes before a
// missed backup is made up for, or while it waits. There is one backup in all, of the
// container that has the name then, and no slot is lost.
func TestRun_CatchUpAndWhatComesBetween(t *testing.T) {
	made := func(id, name string, more map[string]string) runtime.Container {
		c := volumeContainer(name, maps.Clone(optedIn))
		maps.Copy(c.Labels, more)
		c.ID, c.Mounts[0].Source = id, "/var/lib/docker/volumes/"+id+"/_data"
		return c
	}
	stop := map[string]string{"ballast.stop": "true"}
	// busy has a prune of an hour come at 09:05, so the catch-up waits from 09:10 to
	// 10:05. The regular slot is at 09:30.
	busy := func(o *outage) {
		o.cfg.Schedule, o.cfg.PruneSchedule, o.cfg.Concurrency = "30 9 * * *", "5 9 2 * *", 2
		o.eng.maintain = func(context.Context, string) error { time.Sleep(time.Hour); return nil }
	}
	for _, tc := range []struct {
		name   string
		drive  func(t *testing.T, o *outage) // starts the daemon
		want   []string                      // the backups of app until 12:00 on January 3
		reads  string                        // the folder of the last one
		missed int                           // lines that say one was missed
		alerts []alert
	}{
		{"another run saves the service", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:08")
			o.ran(t, "app", "02 09:07", nil)
		}, []string{"03 03:00"}, "old", 1, nil},
		{"another run saves the service, and fails", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:08")
			o.ran(t, "app", "02 09:07", func(r *record.Run) { r.Exit = 1 })
		}, []string{"03 03:00"}, "old", 1, nil},
		{"the container is made anew", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.remove("old")
			o.rt.start(made("new", "app", nil))
		}, []string{"02 09:15", "03 03:00"}, "new", 2, nil},
		{"the container is made anew after it was made up for", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:20")
			o.rt.remove("old")
			o.rt.start(made("new", "app", nil))
		}, []string{"02 09:10", "03 03:00"}, "new", 1, nil},
		{"the container is removed", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.remove("old")
		}, nil, "", 1, nil},
		{"the container is back after a slot", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "03 02:00")
			o.rt.remove("old")
			o.until(t, "03 04:00")
			o.rt.start(made("new", "app", nil))
		}, []string{"02 09:10", "03 04:10"}, "new", 2, nil},
		{"a running container takes the name", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.start(made("new", "rival", map[string]string{"ballast.name": "app"}))
			o.until(t, "02 09:06")
			o.rt.die("old")
		}, []string{"02 09:16", "03 03:00"}, "new", 2, []alert{
			{courier.LevelError, []string{"rival is not backed up"}}, {courier.LevelError, []string{"rival, is backed up now"}}}},
		{"a container that has the name loses it", func(t *testing.T, o *outage) {
			o.rt.containers = append(o.rt.containers, made("new", "rival", map[string]string{"ballast.name": "app"}))
			o.start()
			o.until(t, "02 09:05")
			o.rt.remove("old")
		}, []string{"02 09:15", "03 03:00"}, "new", 2, []alert{{courier.LevelError, []string{"rival is not backed up"}}}},
		{"the container is renamed", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.rename("old", "shop")
			o.rt.start(made("old", "shop", nil))
			o.until(t, "03 12:00")
			o.backedUp(t, "shop", "03 03:00")
		}, nil, "", 1, nil},
		{"ballast starts again and again", func(t *testing.T, o *outage) {
			for _, when := range []string{"02 09:05", "02 09:14", "02 09:20", "02 09:29"} {
				o.start()
				o.until(t, when)
				o.stop(t)
			}
			o.start()
		}, []string{"02 09:39", "03 03:00"}, "old", 5, nil},
		{"ballast starts again when it was made up for", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:11")
			o.stop(t)
			o.start()
		}, []string{"02 09:10", "03 03:00"}, "old", 1, nil},
		{"it runs still at the regular slot", func(t *testing.T, o *outage) {
			o.cfg.Schedule = "30 9 * * *"
			o.eng.during = func(string) { time.Sleep(time.Hour) }
			o.start()
		}, []string{"02 09:10", "03 09:30"}, "old", 1, nil},
		{"it waits still at the regular slot", func(t *testing.T, o *outage) {
			busy(o)
			o.start()
		}, []string{"02 10:05", "03 09:30"}, "old", 1, nil},
		{"it waits, and another run saves the service", func(t *testing.T, o *outage) {
			busy(o)
			o.start()
			o.until(t, "02 09:50")
			o.ran(t, "app", "02 09:45", nil)
		}, []string{"03 09:30"}, "old", 1, nil},
		// The regular slot that passed after that run is made up for all the same.
		{"it waits, and another run saves the service before the regular slot", func(t *testing.T, o *outage) {
			busy(o)
			o.start()
			o.until(t, "02 09:25")
			o.ran(t, "app", "02 09:20", nil)
		}, []string{"02 10:05", "03 09:30"}, "old", 1, nil},
		{"it waits, and the records are gone", func(t *testing.T, o *outage) {
			busy(o)
			o.start()
			o.until(t, "02 09:25")
			if err := os.RemoveAll(filepath.Join(o.cfg.StateDir, "runs")); err != nil {
				t.Error(err)
			}
		}, []string{"02 10:05", "03 09:30"}, "old", 1, nil},
		{"it waits, and the container is made anew", func(t *testing.T, o *outage) {
			busy(o)
			o.start()
			o.until(t, "02 09:15")
			o.rt.remove("old")
			o.rt.start(made("new", "app", nil))
		}, []string{"02 10:05", "03 09:30"}, "new", 1, nil},
		{"it waits, and the container is made anew with ballast.stop", func(t *testing.T, o *outage) {
			busy(o)
			o.cfg.Schedule = "30 8 * * *"
			o.start()
			o.until(t, "02 09:15")
			o.rt.remove("old")
			o.rt.start(made("new", "app", stop))
		}, []string{"03 08:30"}, "new", 1, []alert{{courier.LevelWarning, []string{"a backup was missed", "2000-01-01 08:30 UTC", "2000-01-03 08:30 UTC"}}}},
		// The backup of the slot is late, not missed.
		{"the regular backup waits, and the container is made anew", func(t *testing.T, o *outage) {
			busy(o)
			o.ran(t, "app", "01 09:30", nil)
			o.start()
			o.until(t, "02 09:40")
			o.rt.remove("old")
			o.rt.start(made("new", "app", stop))
		}, []string{"02 10:05", "03 09:30"}, "new", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterOutage(t, func(t *testing.T, o *outage) {
				o.ran(t, "app", "01 03:00", nil)
				tc.drive(t, o)
				o.until(t, "03 12:00")
				o.backedUp(t, "app", tc.want...)
				if got := o.eng.read("app"); tc.want != nil && !slices.Equal(got, []string{"/var/lib/docker/volumes/" + tc.reads + "/_data"}) {
					t.Errorf("the last backup read %v, want the folder %s", got, tc.reads)
				}
				o.logged(t, tc.missed, missedLine)
				checkAlerts(t, o.sent, tc.alerts...)
			}, made("old", "app", nil))
		})
	}
}

// TestRun_MissedBackupOfAContainerToStop has ballast.stop. The container is not
// stopped outside its schedule. One Warning tells of each time that a backup was
// missed, and a container that is made anew does not bring it again.
func TestRun_MissedBackupOfAContainerToStop(t *testing.T) {
	app := volumeContainer("app", map[string]string{"ballast.enable": "true", "ballast.stop": "true"})
	anew := app
	anew.ID = "c-new"
	told := func(due, next string) alert {
		return alert{courier.LevelWarning, []string{"The backup of app due at " + due + " UTC did not run, because ballast or the container was not there. It is not made up for, because it would stop the container outside its schedule. The next one is at " + next + " UTC."}}
	}
	first := told("2000-01-02 03:00", "2000-01-03 03:00")
	for _, tc := range []struct {
		name  string
		drive func(t *testing.T, o *outage)
		want  []string // the backups until 12:00 on January 3
		lines int
		told  []alert
	}{
		{"one slot", func(t *testing.T, o *outage) { o.start() }, []string{"03 03:00"}, 1, []alert{first}},
		{"it is made anew", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.remove(app.ID)
			o.rt.start(anew)
		}, []string{"03 03:00"}, 1, []alert{first}},
		{"it is away over the next slot too", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "03 02:00")
			o.rt.remove(app.ID)
			o.until(t, "03 04:00")
			o.rt.start(anew)
		}, nil, 2, []alert{first, told("2000-01-03 03:00", "2000-01-04 03:00")}},
		{"it is made anew without ballast.stop", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 09:05")
			o.rt.remove(app.ID)
			plain := volumeContainer("app", optedIn)
			plain.ID = anew.ID
			o.rt.start(plain)
		}, []string{"02 09:15", "03 03:00"}, 1, []alert{first}},
		{"the regular slot is sooner than ten minutes", func(t *testing.T, o *outage) {
			o.cfg.Schedule = "5 9 * * *"
			o.ran(t, "app", "01 09:04", nil)
			o.start()
		}, []string{"02 09:05", "03 09:05"}, 1, []alert{told("2000-01-01 09:05", "2000-01-02 09:05")}},
		{"the alerts are muted", func(t *testing.T, o *outage) {
			o.rt.containers[0].Labels = maps.Clone(app.Labels)
			o.rt.containers[0].Labels["ballast.notify.suppress"] = "true"
			o.start()
		}, []string{"03 03:00"}, 1, nil},
		{"none was missed", func(t *testing.T, o *outage) {
			o.ran(t, "app", "02 03:00", nil)
			o.start()
		}, []string{"03 03:00"}, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterOutage(t, func(t *testing.T, o *outage) {
				o.ran(t, "app", "01 03:00", nil)
				tc.drive(t, o)
				o.until(t, "03 12:00")
				o.backedUp(t, "app", tc.want...)
				if stops, _ := o.rt.stopsAndStarts(); tc.name != "it is made anew without ballast.stop" && stops != len(tc.want) {
					t.Errorf("the container was stopped %d times, want %d", stops, len(tc.want))
				}
				o.logged(t, tc.lines, stopLine)
				checkAlerts(t, o.sent, tc.told...)
			}, app)
		})
	}
}

// TestRun_FirstBackupIsMissed starts and stops the daemon around the slots of a service
// that was never backed up. Its first backup is made up for like any other, counted from
// when ballast first saw the service. A new service waits for its slot.
func TestRun_FirstBackupIsMissed(t *testing.T) {
	const cannot = `"level":"WARN","msg":"daemon: ballast cannot keep when it first saw the service`
	const unknown = "daemon: no run record says when the service was last backed up"
	// away has the daemon stopped from 23:00 on the day to 09:00 on the next one.
	away := func(t *testing.T, o *outage, day int) {
		o.until(t, fmt.Sprintf("%02d 23:00", day))
		o.stop(t)
		o.until(t, fmt.Sprintf("%02d 09:00", day+1))
	}
	note := func(o *outage) string { return filepath.Join(o.cfg.StateDir, "first-seen", "app") }
	put := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	container := func(id string, labels map[string]string) runtime.Container {
		c := volumeContainer("app", labels)
		c.ID = id
		return c
	}
	stop := map[string]string{"ballast.enable": "true", "ballast.stop": "true"}
	for _, tc := range []struct {
		name  string
		drive func(t *testing.T, o *outage)
		want  []string // the backups until 12:00 on January 4
		note  string   // what the note has in the end, "" for none
		lines map[string]int
		told  []alert
	}{
		{"off each night", func(t *testing.T, o *outage) {
			o.start()
			away(t, o, 2)
			o.start()
			away(t, o, 3)
			o.start()
		}, []string{"03 09:10", "04 09:10"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 2}, nil},
		{"on at the slot", func(t *testing.T, o *outage) { o.start() },
			[]string{"03 03:00", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 0}, nil},
		{"started often before the slot", func(t *testing.T, o *outage) {
			for hour := 9; hour < 23; hour++ {
				o.until(t, fmt.Sprintf("02 %02d:00", hour))
				o.start()
				o.until(t, fmt.Sprintf("02 %02d:30", hour))
				o.stop(t)
			}
			o.start()
		}, []string{"03 03:00", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 0}, nil},
		{"elapsed time that is never over", func(t *testing.T, o *outage) {
			o.cfg.Schedule = "@every 20h"
			o.start()
			away(t, o, 2)
			o.start()
			away(t, o, 3)
			o.start()
		}, []string{"03 09:10", "04 09:10"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 2}, nil},
		{"the container is away over the slot, and made anew", func(t *testing.T, o *outage) {
			o.start()
			o.until(t, "02 20:00")
			o.rt.remove("c-app")
			o.until(t, "03 07:00")
			o.rt.start(container("c-new", optedIn))
		}, []string{"03 07:10", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 1}, nil},
		{"with ballast.stop", func(t *testing.T, o *outage) {
			o.rt.containers[0] = container("c-app", stop)
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 0, stopLine: 1},
			[]alert{{courier.LevelWarning, []string{"The backup of app due at 2000-01-03 03:00 UTC did not run", "The next one is at 2000-01-04 03:00 UTC."}}}},
		{"ballast.stop comes while the backup waits for its turn", func(t *testing.T, o *outage) {
			o.start()
			away(t, o, 2)
			o.eng.during = func(service string) {
				if service == "other" {
					time.Sleep(30 * time.Minute)
				}
			}
			other := volumeContainer("other", map[string]string{"ballast.enable": "true", "ballast.schedule": "9 9 * * *"})
			o.rt.containers = append(o.rt.containers, other)
			o.start()
			o.until(t, "03 09:20")
			o.rt.remove("c-app")
			o.rt.start(container("c-new", stop))
		}, []string{"04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{stopLine: 1},
			[]alert{{courier.LevelWarning, []string{"The backup of app due at 2000-01-03 03:00 UTC did not run"}}}},
		{"it has a run on record", func(t *testing.T, o *outage) {
			o.ran(t, "app", "02 03:00", nil)
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"03 09:10", "04 03:00"}, "", map[string]int{missedLine: 1}, nil},
		{"without ballast.enable", func(t *testing.T, o *outage) {
			o.rt.containers[0] = container("c-app", map[string]string{})
			o.start()
			away(t, o, 2)
			o.start()
		}, nil, "", nil, nil},
		{"without a state_dir", func(t *testing.T, o *outage) {
			dir := o.cfg.StateDir
			o.cfg.StateDir = ""
			o.start()
			away(t, o, 2)
			o.start()
			o.until(t, "04 11:00")
			o.stop(t)
			o.cfg.StateDir = dir
		}, []string{"04 03:00"}, "", map[string]int{missedLine: 0, cannot: 0}, nil},
		{"the note cannot be written", func(t *testing.T, o *outage) {
			put(t, filepath.Join(o.cfg.StateDir, "first-seen"), "a file and not a folder")
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"04 03:00"}, "", map[string]int{missedLine: 0, cannot: 2}, nil}, // once for each start
		{"the note says nothing", func(t *testing.T, o *outage) {
			put(t, note(o), "")
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"03 09:10", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 1, cannot: 0}, nil},
		{"the clock was years ahead at first sight", func(t *testing.T, o *outage) {
			put(t, note(o), "2031-01-01T00:00:00Z\n")
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"03 09:10", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 1}, nil},
		{"the clock was years behind at first sight", func(t *testing.T, o *outage) {
			put(t, note(o), "1970-01-01T00:00:07Z\n")
			o.start()
		}, []string{"02 09:10", "03 03:00", "04 03:00"}, "1970-01-01T00:00:07Z\n", map[string]int{missedLine: 1}, nil},
		{"only a record that cannot be read", func(t *testing.T, o *outage) {
			damaged(t, o)
			o.start()
			away(t, o, 2)
			o.start()
		}, []string{"03 09:10", "04 03:00"}, "2000-01-02T09:00:00Z\n", map[string]int{missedLine: 1, unknown: 2}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterOutage(t, func(t *testing.T, o *outage) {
				tc.drive(t, o)
				o.until(t, "04 12:00")
				o.backedUp(t, "app", tc.want...)
				for text, n := range tc.lines {
					o.logged(t, n, text)
				}
				checkAlerts(t, o.sent, tc.told...)
				got, err := os.ReadFile(note(o))
				if string(got) != tc.note || (err == nil) != (tc.note != "") {
					t.Errorf("the note is %q (%v), want %q", got, err, tc.note)
				}
				if left, _ := filepath.Glob(filepath.Join(o.cfg.StateDir, "first-seen", ".*")); len(left) > 0 {
					t.Errorf("left behind: %v", left)
				}
				if o.halt == nil {
					o.start() // for afterOutage to stop
				}
			}, volumeContainer("app", optedIn))
		})
	}
}

// TestRun_ManyMissedBackups has 40 services miss their slot. With one worker they are
// backed up one after the other, each once, and again at their next slot. The jobs
// beside the backups are not made up for.
func TestRun_ManyMissedBackups(t *testing.T) {
	var all []runtime.Container
	for i := range 40 {
		all = append(all, volumeContainer(fmt.Sprintf("app-%02d", i), map[string]string{"ballast.enable": "true",
			"ballast.verify.probe": "true", "ballast.verify.schedule": "0 4 * * *"}))
	}
	afterOutage(t, func(t *testing.T, o *outage) {
		o.cfg.PruneSchedule, o.cfg.CheckSchedule = "0 5 * * *", "0 6 * * *"
		o.eng.during = func(string) { time.Sleep(2 * time.Minute) }
		for _, c := range all {
			o.ran(t, c.Name, "01 03:00", nil)
		}
		o.start()
		o.until(t, "03 02:59")
		var want []string
		var got []string
		for i, c := range all {
			want = append(want, on(t, "02 09:10").Add(time.Duration(i)*2*time.Minute).Format("02 15:04"))
			for _, at := range o.eng.began[c.Name] {
				got = append(got, at.Format("02 15:04"))
			}
			if n := o.eng.count(c.Name); n != 1 {
				t.Errorf("%s was backed up %d times, want 1", c.Name, n)
			}
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("backups began at %v, want %v", got, want)
		}
		verifies, _ := filepath.Glob(filepath.Join(o.cfg.StateDir, "verifies", "*", "*.json"))
		if _, prunes, checks := o.eng.totals(); prunes+checks+len(verifies) != 0 {
			t.Errorf("%d prunes, %d checks and %d restore tests before their slot, want none", prunes, checks, len(verifies))
		}
		o.until(t, "03 04:59")
		for _, c := range all {
			if n := o.eng.count(c.Name); n != 2 {
				t.Errorf("%s was backed up %d times by the next day, want 2", c.Name, n)
			}
		}
		o.logged(t, 40, missedLine)
		o.logged(t, 0, "skipping overlapping run")
	}, all...)
}

// TestRun_SlotWhileTheDaemonStarts has 40 services registered over the slot, with a
// second gone at each look at the clock, as on a disk that is slow to give the run
// records. Each is backed up once: at once, or ten minutes later when the slot had
// passed before its turn. The start is a second later each time, so the slot falls
// between any two steps of a registration.
func TestRun_SlotWhileTheDaemonStarts(t *testing.T) {
	var all []runtime.Container
	for i := range 40 {
		all = append(all, volumeContainer(fmt.Sprintf("app-%02d", i), optedIn))
	}
	for lead := range 8 {
		t.Run(fmt.Sprintf("%d s", 50+lead), func(t *testing.T) {
			afterOutage(t, func(t *testing.T, o *outage) {
				for _, c := range all {
					o.ran(t, c.Name, "02 03:00", nil)
				}
				time.Sleep(time.Until(on(t, "03 03:00")) - time.Duration(50+lead)*time.Second)
				o.halt = startDeps(Deps{Runtime: o.rt, Engine: o.eng, Notifier: o.notifier, Config: o.cfg, Logger: slog.New(slog.NewJSONHandler(&o.logs, nil)),
					Clock: func() time.Time {
						now := time.Now().UTC()
						if strings.Count(o.logs.String(), "daemon: service registered") < len(all) {
							time.Sleep(time.Second)
						}
						return now
					}})
				o.until(t, "03 04:00")
				for _, c := range all {
					if n := o.eng.count(c.Name); n != 1 {
						t.Errorf("%s was backed up %d times by 04:00, want 1", c.Name, n)
					}
				}
				checkAlerts(t, o.sent)
			}, all...)
		})
	}
}

// TestRun_CatchUpThatFails has the container of a dump down when a missed backup is
// made up for. The run fails with the usual Error, and that is not a missed backup, so
// another start of the daemon does not try again before the next slot.
func TestRun_CatchUpThatFails(t *testing.T) {
	db := volumeContainer("db", map[string]string{"ballast.enable": "true", "ballast.volumes": "none", "ballast.stream.dump.command": "pg_dumpall"})
	db.State = "exited"
	afterOutage(t, func(t *testing.T, o *outage) {
		o.cfg.EnableExec = true
		o.rt.Faults.Exec = errors.New("container c-db is not running")
		o.ran(t, "db", "01 03:00", nil)
		failures := func() (n int) {
			for _, sent := range o.sent.notifications() {
				if sent.Title == "Backup FAILED: db" && sent.Level == courier.LevelError && strings.Contains(sent.Body, "is not running") {
					n++
				}
			}
			return n
		}
		o.start()
		o.until(t, "02 09:11")
		if n := failures(); n != 1 {
			t.Errorf("%d alerts about the failed backup, want 1: %+v", n, o.sent.notifications())
		}
		o.stop(t)
		o.start()
		o.until(t, "03 02:59")
		if n := failures(); n != 1 {
			t.Errorf("%d alerts after another start, want 1", n)
		}
		o.until(t, "03 03:01")
		if n := failures(); n != 2 {
			t.Errorf("%d alerts after the next slot, want 2", n)
		}
		o.logged(t, 1, missedLine)
	}, db)
}
