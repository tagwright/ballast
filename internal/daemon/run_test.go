// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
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
