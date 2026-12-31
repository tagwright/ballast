// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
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
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/schedule"
	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
)

// These cover the lifecycle-event wiring: handleEvent maps one socket event onto
// a registry mutation, and watchLoop pumps the event and error streams into it.
// This is the socket-event-to-effect layer the enforce floor exists to protect,
// so the failure knob matters here: a start event whose Inspect fails must be
// heard, not silently dropped, and a die must actually remove the service.

// watchTestCfg is a minimal config a start event can discover a service from: a
// destination, a default, and a schedule so the discovered spec registers.
func watchTestCfg() *config.Config {
	return &config.Config{
		Destinations:       map[string]config.Destination{"local": {URL: "/repos"}},
		DefaultDestination: "local",
		Schedule:           "@daily",
	}
}

func newSched(t *testing.T) *schedule.Scheduler {
	t.Helper()
	sched, err := schedule.New(schedule.Config{})
	if err != nil {
		t.Fatalf("schedule.New: %v", err)
	}
	return sched
}

// TestHandleEvent_StartRegistersDiscoveredService proves a start event inspects
// the container and registers the opted-in service it discovers.
func TestHandleEvent_StartRegistersDiscoveredService(t *testing.T) {
	rt := runtimetest.New()
	rt.Containers = []runtime.Container{{
		ID:    "c-web",
		Name:  "web",
		State: "running",
		Image: "nginx",
		Labels: map[string]string{
			"ballast.enable":  "true",
			"ballast.name":    "web",
			"ballast.volumes": "none",
		},
	}}
	cfg := watchTestCfg()
	reg := newRegistry()

	handleEvent(context.Background(), runtime.Event{Type: runtime.EventStart, ID: "c-web"},
		rt, cfg, reg, newSched(t), orchestrator.Deps{Config: cfg}, discardLog(), nil)

	if got := len(reg.specs()); got != 1 {
		t.Fatalf("a start event for an opted-in container registered %d services, want 1", got)
	}
}

// TestHandleEvent_StartInspectFailureSurfaces proves that when the post-start
// Inspect fails, the failure surfaces in the daemon log and NO service is
// registered off a container the daemon could not actually read. A silent skip
// here would leave an operator believing a just-started service is protected.
func TestHandleEvent_StartInspectFailureSurfaces(t *testing.T) {
	rt := runtimetest.New()
	rt.Faults.Inspect = errors.New("injected inspect failure")

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := watchTestCfg()
	reg := newRegistry()

	handleEvent(context.Background(), runtime.Event{Type: runtime.EventStart, ID: "c-web"},
		rt, cfg, reg, newSched(t), orchestrator.Deps{Config: cfg}, log, nil)

	out := buf.String()
	if !contains(out, "inspect container after start event") {
		t.Fatalf("inspect failure after a start event did not surface in the log; log:\n%s", out)
	}
	if !contains(out, "injected inspect failure") {
		t.Fatalf("the start-event inspect error text was not logged; log:\n%s", out)
	}
	if got := len(reg.specs()); got != 0 {
		t.Fatalf("a container the daemon could not inspect was still registered (%d specs): the failure did not stop the registration", got)
	}
}

// TestHandleEvent_DieKeepsTheService proves a die event leaves the service of a
// container registered, and that a destroy event removes it.
func TestHandleEvent_DieKeepsTheService(t *testing.T) {
	cfg := watchTestCfg()
	sched := newSched(t)
	reg := newRegistry()
	deps := orchestrator.Deps{Config: cfg}

	spec := &discovery.BackupSpec{
		Service:     "web",
		ContainerID: "c-web",
		Destination: "local",
		RepoPath:    "web",
		Schedule:    "@daily",
	}
	reg.register(sched, deps, spec, discardLog(), nil)
	if len(reg.specs()) != 1 {
		t.Fatalf("precondition: service not registered")
	}

	handleEvent(context.Background(), runtime.Event{Type: runtime.EventDie, ID: "c-web"},
		nil, cfg, reg, sched, deps, discardLog(), nil)

	if got := len(reg.specs()); got != 1 {
		t.Fatalf("a die event left %d services registered, want 1 (a stopped container keeps its backup)", got)
	}

	handleEvent(context.Background(), runtime.Event{Type: runtime.EventDestroy, ID: "c-web"},
		nil, cfg, reg, sched, deps, discardLog(), nil)

	if got := len(reg.specs()); got != 0 {
		t.Fatalf("a destroy event left %d services registered, want 0", got)
	}
}

// TestHandleEvent_StopIsNotActedOn proves an EventStop (e.g. Ballast's own
// Runtime.Stop during a run) is deliberately ignored: a stopped-but-not-dead
// container is not a lifecycle change discovery reacts to, so the service stays
// registered.
func TestHandleEvent_StopIsNotActedOn(t *testing.T) {
	cfg := watchTestCfg()
	sched := newSched(t)
	reg := newRegistry()
	deps := orchestrator.Deps{Config: cfg}

	spec := &discovery.BackupSpec{
		Service:     "web",
		ContainerID: "c-web",
		Destination: "local",
		RepoPath:    "web",
		Schedule:    "@daily",
	}
	reg.register(sched, deps, spec, discardLog(), nil)

	handleEvent(context.Background(), runtime.Event{Type: runtime.EventStop, ID: "c-web"},
		nil, cfg, reg, sched, deps, discardLog(), nil)

	if got := len(reg.specs()); got != 1 {
		t.Fatalf("an EventStop changed the registry (%d specs), want the service left registered", got)
	}
}

// TestWatchLoop_DrivesStartDieAndError exercises the loop itself: it pumps a
// start (register), a die and a destroy (unregister), a mid-stream error (which must reach the
// log, not be swallowed), then a clean stream close. The loop outlives both ends
// of its stream and returns when its context is cancelled.
func TestWatchLoop_DrivesStartDieAndError(t *testing.T) {
	rt := runtimetest.New()
	rt.Containers = []runtime.Container{{
		ID:    "c-web",
		Name:  "web",
		State: "running",
		Image: "nginx",
		Labels: map[string]string{
			"ballast.enable":  "true",
			"ballast.name":    "web",
			"ballast.volumes": "none",
		},
	}}
	cfg := watchTestCfg()
	sched := newSched(t)
	reg := newRegistry()
	deps := orchestrator.Deps{Config: cfg}

	var logBuf syncBuffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchLoop(ctx, rt, cfg, reg, sched, deps, log, nil)
	}()

	rt.Emit(runtime.Event{Type: runtime.EventStart, ID: "c-web"})
	waitUntil(t, 5*time.Second, func() bool { return len(reg.specs()) == 1 },
		"start event never registered the service")

	rt.Emit(runtime.Event{Type: runtime.EventDie, ID: "c-web"})
	waitUntil(t, 5*time.Second, func() bool { return contains(logBuf.String(), "container stopped, its backups go on") },
		"die event was not acted on")
	if len(reg.specs()) != 1 {
		t.Fatal("die event unregistered the service")
	}
	rt.Emit(runtime.Event{Type: runtime.EventDestroy, ID: "c-web"})
	waitUntil(t, 5*time.Second, func() bool { return len(reg.specs()) == 0 },
		"destroy event never unregistered the service")

	rt.Fail(errors.New("injected watch stream error"))
	waitUntil(t, 5*time.Second, func() bool { return contains(logBuf.String(), "injected watch stream error") },
		"a mid-stream watch error was swallowed instead of logged")

	rt.CloseWatch()
	waitUntil(t, 5*time.Second, func() bool { return contains(logBuf.String(), "the stream ended") },
		"a stream that closed without an error was not logged")
	select {
	case <-done:
		t.Fatal("watchLoop gave up when its event stream closed")
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watchLoop did not return after its context was cancelled")
	}
}

// waitUntil polls cond until it holds or the timeout elapses, failing with msg.
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// contains is a tiny readability wrapper so the assertions above read as intent.
func contains(haystack, needle string) bool {
	return bytes.Contains([]byte(haystack), []byte(needle))
}

// scriptedRuntime is the canonical fake with an event stream that a test can
// break, and containers it can start and take away while the daemon runs. As on
// a real engine every Watch opens a new stream, a broken stream sends its error
// and closes both channels, and Stop and Start raise events.
type scriptedRuntime struct {
	*runtimetest.Runtime

	// The hooks stand in for an engine that is away. Each may be nil.
	watch   func(n int) error                                                 // the nth Watch, from 1: an error ends that stream at once
	list    func(n int, all []runtime.Container) ([]runtime.Container, error) // the nth List, from 1
	inspect func(id string) error
	hang    string // the call that does not return until its context ends: "watch", "list" for the second one, or "inspect"
	noStart error  // what Start answers, and then the container stays down

	mu            sync.Mutex
	containers    []runtime.Container
	events        chan runtime.Event // nil while no stream is open
	errs          chan error
	watches       []time.Time
	lists         int
	stops, starts int
}

func newScriptedRuntime(containers ...runtime.Container) *scriptedRuntime {
	return &scriptedRuntime{Runtime: runtimetest.New(), containers: containers}
}

func (r *scriptedRuntime) List(ctx context.Context) ([]runtime.Container, error) {
	r.mu.Lock()
	r.lists++
	n, all := r.lists, slices.Clone(r.containers)
	r.mu.Unlock()
	if r.hang == "list" && n == 2 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if r.list != nil {
		return r.list(n, all)
	}
	return all, nil
}

func (r *scriptedRuntime) Inspect(ctx context.Context, id string) (runtime.Container, error) {
	if r.hang == "inspect" {
		<-ctx.Done()
		return runtime.Container{}, ctx.Err()
	}
	if r.inspect != nil {
		if err := r.inspect(id); err != nil {
			return runtime.Container{}, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.containers {
		if c.ID == id {
			return c, nil
		}
	}
	return r.Runtime.Inspect(ctx, id) // the fake's own "no such container"
}

func (r *scriptedRuntime) Watch(ctx context.Context) (<-chan runtime.Event, <-chan error) {
	if r.hang == "watch" {
		<-ctx.Done()
		events, errs := make(chan runtime.Event), make(chan error)
		close(errs)
		close(events)
		return events, errs
	}
	r.mu.Lock()
	r.watches = append(r.watches, time.Now())
	n := len(r.watches)
	r.mu.Unlock()
	var err error
	if r.watch != nil {
		err = r.watch(n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	events, errs := make(chan runtime.Event, 16), make(chan error, 1)
	r.events, r.errs = events, errs
	if err != nil {
		r.breakLocked(err)
	}
	return events, errs
}

// breakStream ends the open stream with err, as when the engine goes away.
func (r *scriptedRuntime) breakStream(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.breakLocked(err)
}

func (r *scriptedRuntime) breakLocked(err error) {
	if r.events == nil {
		return
	}
	r.errs <- err
	close(r.errs)
	close(r.events)
	r.events, r.errs = nil, nil
}

func (r *scriptedRuntime) emitLocked(typ runtime.EventType, id string) {
	if r.events != nil { // what happens while no stream is open, nobody hears of
		r.events <- runtime.Event{Type: typ, ID: id}
	}
}

// create makes a container that does not run. No event the watch hears says so.
func (r *scriptedRuntime) create(c runtime.Container) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.State = "created"
	r.containers = append(r.containers, c)
}

// start brings up a container, a new one or one there is already.
func (r *scriptedRuntime) start(c runtime.Container) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.State = "running"
	if i := slices.IndexFunc(r.containers, func(o runtime.Container) bool { return o.ID == c.ID }); i >= 0 {
		r.containers[i] = c
	} else {
		r.containers = append(r.containers, c)
	}
	r.emitLocked(runtime.EventStart, c.ID)
}

// die stops a container and leaves it in the list.
func (r *scriptedRuntime) die(id string) { r.dieInto(id, "exited") }

// dieInto is die for a container that the engine then has in state.
func (r *scriptedRuntime) dieInto(id, state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dieLocked(id, state)
}

func (r *scriptedRuntime) dieLocked(id, state string) {
	for i := range r.containers {
		if r.containers[i].ID == id {
			r.containers[i].State = state
		}
	}
	r.emitLocked(runtime.EventDie, id)
}

// remove takes a container away, as "docker rm -f" does. The watch reads its die
// when the container is gone. One that is to be seen stopped first gets a die.
func (r *scriptedRuntime) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.containers, func(c runtime.Container) bool { return c.ID == id && c.State == "running" }) {
		r.dieLocked(id, "exited")
	}
	r.containers = slices.DeleteFunc(r.containers, func(c runtime.Container) bool { return c.ID == id })
	r.emitLocked(runtime.EventDestroy, id)
}

// vanish takes a container away, and no event says so.
func (r *scriptedRuntime) vanish(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.containers = slices.DeleteFunc(r.containers, func(c runtime.Container) bool { return c.ID == id })
}

// rename gives a container another name, which raises no event the watch hears.
func (r *scriptedRuntime) rename(id, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.containers {
		if r.containers[i].ID == id {
			r.containers[i].Name = name
		}
	}
}

func (r *scriptedRuntime) Stop(_ context.Context, id string, _ int) error {
	r.die(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops++
	return nil
}

func (r *scriptedRuntime) Start(ctx context.Context, id string) error {
	if r.noStart != nil {
		return r.noStart
	}
	c, err := r.Inspect(ctx, id)
	if err != nil {
		return err
	}
	r.start(c)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts++
	return nil
}

func (r *scriptedRuntime) stopsAndStarts() (stops, starts int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops, r.starts
}

// watchTimes lists when the daemon subscribed, in seconds since start.
func (r *scriptedRuntime) watchTimes(start time.Time) []float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []float64
	for _, at := range r.watches {
		out = append(out, at.Sub(start).Seconds())
	}
	return out
}

// watched runs the daemon over rt in a synctest bubble, with each service on the
// global schedule expr, for as long as drive takes, and stops it.
func watched(t *testing.T, rt func() *scriptedRuntime, expr string, drive func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture)) (logs string) {
	t.Helper()
	stateDir := t.TempDir()
	notifier, sent := captureNotifier(t)
	var buf syncBuffer
	synctest.Test(t, func(t *testing.T) {
		rt, eng := rt(), &backupEngine{}
		stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier,
			Logger: slog.New(slog.NewJSONHandler(&buf, nil)), Config: volumeConfig(stateDir, expr)})
		drive(t, rt, eng, sent)
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	return buf.String()
}

var (
	optedIn    = map[string]string{"ballast.enable": "true"}
	errAway    = errors.New("engine is away")
	streamLost = alert{courier.LevelWarning, []string{"container events lost", "engine is away"}}
	streamDown = alert{courier.LevelError, []string{"container events still down", "5 minutes", "engine is away"}}
	checksFail = alert{courier.LevelWarning, []string{"container checks fail", "a minute", "engine is away"}}
	checksDown = alert{courier.LevelError, []string{"container checks still fail", "5 minutes", "engine is away"}}
)

// after waits d and then for the daemon to have dealt with what is due.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// TestRun_WatchComesBack breaks the first event stream. What happened to the
// containers while no stream was open is made up for: a new one is backed up, a
// removed one is not, and one that was replaced under its name is followed.
func TestRun_WatchComesBack(t *testing.T) {
	fake := func() *scriptedRuntime {
		return newScriptedRuntime(volumeContainer("kept", optedIn), volumeContainer("removed", optedIn), volumeContainer("replaced", optedIn))
	}
	watched(t, fake, "@every 1m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
		after(time.Second)
		rt.breakStream(errAway)
		rt.start(volumeContainer("added", optedIn))
		rt.remove("c-removed")
		rt.remove("c-replaced")
		successor := volumeContainer("replaced", optedIn)
		successor.ID, successor.Mounts[0].Source = "c-successor", "/var/lib/docker/volumes/successor/_data"
		rt.start(successor)
		after(2 * time.Minute)

		for service, want := range map[string]int{"kept": 2, "added": 1, "removed": 0, "replaced": 1} {
			if got := eng.count(service); got != want {
				t.Errorf("%s was backed up %d times, want %d", service, got, want)
			}
		}
		if got := eng.read("replaced"); !slices.Equal(got, []string{"/var/lib/docker/volumes/successor/_data"}) {
			t.Errorf("the backup of the replaced container read %v, want its successor's volume", got)
		}

		// The new stream works too.
		rt.start(volumeContainer("later", optedIn))
		after(time.Minute)
		if eng.count("later") != 1 {
			t.Errorf("a container that started on the new stream was backed up %d times, want 1", eng.count("later"))
		}
		checkAlerts(t, sent)
	})
}

// TestRun_EveryDropIsLogged breaks 200 streams. A stream sends its error and
// closes at the same moment, and the error has to be logged each time.
func TestRun_EveryDropIsLogged(t *testing.T) {
	logged := 0
	for range 200 {
		fake := func() *scriptedRuntime {
			rt := newScriptedRuntime()
			rt.watch = func(n int) error {
				if n == 1 {
					return errAway
				}
				return nil
			}
			return rt
		}
		logs := watched(t, fake, "@daily", func(t *testing.T, _ *scriptedRuntime, _ *backupEngine, _ *maintCapture) {
			after(time.Second)
		})
		if strings.Contains(logs, errAway.Error()) {
			logged++
		}
	}
	if logged != 200 {
		t.Errorf("%d of 200 dropped streams left their error in the log", logged)
	}
}

// TestRun_StartBetweenListAndWatch starts a container after the daemon has
// listed them and before its event stream is open.
func TestRun_StartBetweenListAndWatch(t *testing.T) {
	fake := func() *scriptedRuntime {
		rt := newScriptedRuntime(volumeContainer("app", optedIn))
		rt.watch = func(n int) error {
			if n == 1 {
				rt.start(volumeContainer("early", optedIn))
			}
			return nil
		}
		return rt
	}
	watched(t, fake, "@every 1m", func(t *testing.T, _ *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
		after(time.Minute + time.Second)
		if eng.count("app") != 1 || eng.count("early") != 1 {
			t.Errorf("app was backed up %d times and early %d times, want 1 and 1", eng.count("app"), eng.count("early"))
		}
		checkAlerts(t, sent)
	})
}

// TestRun_WatchRetriesAndAlerts checks when the daemon subscribes again to a
// stream that is lost, and when it says so.
func TestRun_WatchRetriesAndAlerts(t *testing.T) {
	t.Run("the engine stays away", func(t *testing.T) {
		fake := func() *scriptedRuntime {
			rt := newScriptedRuntime(volumeContainer("app", optedIn))
			rt.watch = func(int) error { return errAway }
			return rt
		}
		watched(t, fake, "@every 1h", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
			start := time.Now()
			after(time.Minute - time.Second)
			checkAlerts(t, sent)
			after(2 * time.Second)
			checkAlerts(t, sent, streamLost)
			after(4*time.Minute - 2*time.Second)
			checkAlerts(t, sent, streamLost)
			after(2 * time.Second)
			checkAlerts(t, sent, streamLost, streamDown)
			want := []float64{0, 1, 3, 7, 15, 31, 63, 123, 183, 243}
			if got := rt.watchTimes(start); !reflect.DeepEqual(got, want) {
				t.Errorf("subscribed at seconds %v, want %v", got, want)
			}
			after(3 * time.Hour)
			checkAlerts(t, sent, streamLost, streamDown)
			if n := eng.count("app"); n != 3 {
				t.Errorf("app was backed up %d times in three hours without a stream, want 3", n)
			}
		})
	})

	t.Run("back within the limit, and lost again later", func(t *testing.T) {
		fake := func() *scriptedRuntime {
			rt := newScriptedRuntime()
			rt.watch = func(n int) error {
				if n <= 8 { // up to second 123
					return errAway
				}
				return nil
			}
			return rt
		}
		logs := watched(t, fake, "@daily", func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, sent *maintCapture) {
			start := time.Now()
			after(time.Hour)
			checkAlerts(t, sent, streamLost)
			rt.breakStream(errAway)
			after(time.Hour)
			checkAlerts(t, sent, streamLost)
			got := rt.watchTimes(start)
			got = got[min(8, len(got)):]
			if want := []float64{183, 3601}; !reflect.DeepEqual(got, want) {
				t.Errorf("subscribed at seconds %v after the first eight, want %v: the pause starts over once a stream has held", got, want)
			}
		})
		if n := strings.Count(logs, "event stream is back"); n != 2 {
			t.Errorf("the log says %d times that the stream is back, want 2", n)
		}
	})

	t.Run("cut again and again, and back at once", func(t *testing.T) {
		fake := func() *scriptedRuntime { return newScriptedRuntime(volumeContainer("app", optedIn)) }
		logs := watched(t, fake, "@every 1h", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
			for i := range 100 {
				after([]time.Duration{62 * time.Second, 5 * time.Minute, 10 * time.Minute}[i%3])
				rt.breakStream(errAway)
			}
			after(30 * time.Second)
			checkAlerts(t, sent)
		})
		if n := strings.Count(logs, "daemon: watch error"); n != 100 {
			t.Errorf("%d of 100 dropped streams are in the log", n)
		}
	})

	t.Run("back just before a minute, then just after", func(t *testing.T) {
		var away atomic.Bool
		fake := func() *scriptedRuntime {
			rt := newScriptedRuntime()
			rt.watch = func(int) error {
				if away.Load() {
					return errAway
				}
				return nil
			}
			return rt
		}
		watched(t, fake, "@daily", func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, sent *maintCapture) {
			for _, tc := range []struct {
				back time.Duration // the daemon tries at seconds 31 and 63
				want []alert
			}{{20 * time.Second, nil}, {40 * time.Second, []alert{streamLost}}} {
				after(time.Hour)
				away.Store(true)
				rt.breakStream(errAway)
				after(tc.back)
				away.Store(false)
				after(time.Hour)
				checkAlerts(t, sent, tc.want...)
			}
		})
	})

	t.Run("a stream that never holds", func(t *testing.T) {
		watched(t, func() *scriptedRuntime { return newScriptedRuntime() }, "@daily", func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, sent *maintCapture) {
			for range 120 { // an hour, and up for most of it
				after(30 * time.Second)
				rt.breakStream(errAway)
			}
			synctest.Wait()
			checkAlerts(t, sent, streamLost, streamDown)
		})
	})

	t.Run("an engine that takes the request and never answers", func(t *testing.T) {
		fake := func() *scriptedRuntime {
			rt := newScriptedRuntime()
			rt.hang = "watch"
			return rt
		}
		watched(t, fake, "@daily", func(t *testing.T, _ *scriptedRuntime, _ *backupEngine, sent *maintCapture) {
			after(8 * time.Minute)
			checkAlerts(t, sent, alert{courier.LevelWarning, []string{"container events lost"}},
				alert{courier.LevelError, []string{"container events still down"}})
		})
	})
}

// TestRun_ContainerChecksFail has the engine fail to list or look up containers
// while its event stream is up. That is told as a lost stream is.
func TestRun_ContainerChecksFail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		list     func(all []runtime.Container) ([]runtime.Container, error)
		inspect  error
		breaks   bool // the stream breaks too, and is back at once
		newLater bool // the new container is not backed up until the engine is back
	}{
		{name: "lists and lookups", inspect: errAway, newLater: true,
			list: func([]runtime.Container) ([]runtime.Container, error) { return nil, errAway }},
		{name: "the lookup of a container that is not listed", inspect: errAway,
			list: func(all []runtime.Container) ([]runtime.Container, error) { return all[1:], nil }},
		{name: "lists, after a stream that broke", breaks: true,
			list: func([]runtime.Container) ([]runtime.Container, error) { return nil, errAway }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bad atomic.Bool
			fake := func() *scriptedRuntime {
				rt := newScriptedRuntime(volumeContainer("app", optedIn))
				rt.list = func(_ int, all []runtime.Container) ([]runtime.Container, error) {
					if bad.Load() {
						return tc.list(all)
					}
					return all, nil
				}
				rt.inspect = func(string) error {
					if bad.Load() {
						return tc.inspect
					}
					return nil
				}
				return rt
			}
			watched(t, fake, "@every 1h", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				fail := func() {
					bad.Store(true)
					if tc.breaks {
						rt.breakStream(errAway)
						after(2 * time.Second)
					}
					rt.start(volumeContainer("new", optedIn))
				}
				// The next try after 20 seconds of it is in time.
				after(time.Minute)
				fail()
				after(20 * time.Second)
				bad.Store(false)
				after(10 * time.Minute)
				checkAlerts(t, sent)
				rt.remove("c-new")

				after(10 * time.Minute)
				start := time.Now()
				fail()
				after(59*time.Second - time.Since(start))
				checkAlerts(t, sent)
				after(2 * time.Second)
				checkAlerts(t, sent, checksFail)
				after(5*time.Minute - time.Second - time.Since(start))
				checkAlerts(t, sent, checksFail)
				after(2 * time.Second)
				checkAlerts(t, sent, checksFail, checksDown)
				after(24 * time.Hour)
				checkAlerts(t, sent, checksFail, checksDown)
				if n := eng.count("app"); n < 24 {
					t.Errorf("app was backed up %d times in a day of it, want one an hour", n)
				}
				if got := eng.count("new") == 0; got != tc.newLater {
					t.Errorf("new has no backup: %v, want %v", got, tc.newLater)
				}

				bad.Store(false)
				after(2 * time.Hour)
				if eng.count("new") == 0 {
					t.Error("new is not backed up although the engine is back")
				}
				bad.Store(true)
				rt.remove("c-new")
				fail()
				after(2 * time.Minute)
				checkAlerts(t, sent, checksFail, checksDown, checksFail)
			})
		})
	}
}

// TestRun_EngineThatHangs has the engine not answer one call. That does not hold
// the watch for good.
func TestRun_EngineThatHangs(t *testing.T) {
	for _, call := range []string{"list", "inspect"} {
		t.Run(call, func(t *testing.T) {
			fake := func() *scriptedRuntime {
				rt := newScriptedRuntime()
				rt.hang = call
				return rt
			}
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, _ *maintCapture) {
				after(time.Second)
				rt.start(volumeContainer("new", optedIn))
				after(30 * time.Minute)
				if eng.count("new") == 0 {
					t.Error("new was never backed up after a call the engine did not answer")
				}
			})
		})
	}
}

// TestRun_FailedInspectIsMadeUpFor has the engine fail the one lookup that
// follows a start event.
func TestRun_FailedInspectIsMadeUpFor(t *testing.T) {
	watched(t, func() *scriptedRuntime {
		rt := newScriptedRuntime()
		failed := false
		rt.inspect = func(string) error {
			if !failed {
				failed = true
				return errAway
			}
			return nil
		}
		return rt
	}, "@every 1m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
		after(time.Second)
		rt.start(volumeContainer("app", optedIn))
		after(time.Minute)
		if n := eng.count("app"); n != 1 {
			t.Errorf("app was backed up %d times, want 1", n)
		}
		checkAlerts(t, sent)
	})
}

// TestRun_BadListDropsNothing gives the daemon lists it cannot trust after a
// lost stream. No service loses its backup over one, and a good list later
// brings in what started while no stream was open. The daemon asks for that list
// itself when it knows that the last one was no good.
func TestRun_BadListDropsNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		list    func(n int, all []runtime.Container) ([]runtime.Container, error)
		inspect func(id string) error
		silent  bool // nothing shows that the list is wrong
	}{
		{name: "an error", list: func(n int, all []runtime.Container) ([]runtime.Container, error) {
			return nil, errAway
		}},
		{name: "an error beside a part of the list", list: func(n int, all []runtime.Container) ([]runtime.Container, error) {
			return all[:1], errAway
		}},
		{name: "a part of the list", silent: true, list: func(n int, all []runtime.Container) ([]runtime.Container, error) {
			return all[:1], nil
		}},
		{name: "an empty list and no lookup", list: func(n int, all []runtime.Container) ([]runtime.Container, error) {
			return nil, nil
		}, inspect: func(string) error { return errAway }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bad atomic.Bool
			fake := func() *scriptedRuntime {
				rt := newScriptedRuntime(volumeContainer("one", optedIn), volumeContainer("two", optedIn), volumeContainer("gone", optedIn))
				rt.list = func(n int, all []runtime.Container) ([]runtime.Container, error) {
					if bad.Load() {
						return tc.list(n, all)
					}
					return all, nil
				}
				rt.inspect = func(id string) error {
					if bad.Load() && tc.inspect != nil {
						return tc.inspect(id)
					}
					return nil
				}
				return rt
			}
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				start := time.Now()
				after(time.Minute)
				bad.Store(true)
				rt.breakStream(errAway)
				rt.start(volumeContainer("new", optedIn))
				after(20 * time.Minute)
				for _, service := range []string{"one", "two", "gone"} {
					if got := eng.minutes(service, start); !reflect.DeepEqual(got, []float64{10, 20}) {
						t.Errorf("%s was backed up at minutes %v, want 10 and 20", service, got)
					}
				}

				bad.Store(false)
				if tc.silent {
					rt.breakStream(errAway)
				}
				rt.remove("c-gone")
				after(12 * time.Minute)
				if got := eng.minutes("two", start); !reflect.DeepEqual(got, []float64{10, 20, 30}) {
					t.Errorf("two was backed up at minutes %v, want 10, 20 and 30", got)
				}
				if eng.count("gone") != 2 || eng.count("new") != 1 {
					t.Errorf("after a good list, gone was backed up %d times and new %d times, want 2 and 1", eng.count("gone"), eng.count("new"))
				}
			})
		})
	}
}

// TestRun_OwnStopKeepsTheService backs up a service whose container ballast
// stops for five minutes. Neither its die and start events nor a list that shows
// it exited may touch its registration: the backup ends, the container is
// started, and the next runs come when they were due.
func TestRun_OwnStopKeepsTheService(t *testing.T) {
	stopping := map[string]string{"ballast.enable": "true", "ballast.stop": "true", "ballast.retenton.last": "7"}
	unknown := alert{courier.LevelWarning, []string{"retenton.last"}}
	for _, tc := range []struct {
		name   string
		breaks time.Duration // when the stream breaks, 0 for never
		want   []alert
	}{
		{"the stream holds", 0, []alert{unknown}},
		{"the stream breaks while the container is down", 12 * time.Minute, []alert{unknown}},
		{"the stream breaks just before the container is started", 15*time.Minute - 500*time.Millisecond, []alert{unknown}},
		{"the stream breaks just before the container is stopped", 10*time.Minute - 500*time.Millisecond, []alert{unknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := func() *scriptedRuntime { return newScriptedRuntime(volumeContainer("app", stopping)) }
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				start := time.Now()
				eng.mu.Lock()
				eng.during = func(string) { time.Sleep(5 * time.Minute) }
				eng.mu.Unlock()
				if tc.breaks > 0 {
					after(tc.breaks)
					rt.breakStream(errAway)
				}
				after(36*time.Minute - time.Since(start))
				if got := eng.minutes("app", start); !reflect.DeepEqual(got, []float64{10, 20, 30}) {
					t.Errorf("app was backed up at minutes %v, want 10, 20 and 30", got)
				}
				ended, _, _ := eng.totals()
				if stops, starts := rt.stopsAndStarts(); ended != 3 || stops != 3 || starts != 3 {
					t.Errorf("%d backups ended, %d stops and %d starts, want 3 of each", ended, stops, starts)
				}
				checkAlerts(t, sent, tc.want...)

				// A container somebody else stops keeps its backup too, and
				// ballast does not start it.
				rt.die("c-app")
				after(30 * time.Minute)
				if got := eng.minutes("app", start); !reflect.DeepEqual(got, []float64{10, 20, 30, 40, 50, 60}) {
					t.Errorf("app was backed up at minutes %v after its container was stopped by hand, want every tenth", got)
				}
				if stops, starts := rt.stopsAndStarts(); stops != 3 || starts != 3 {
					t.Errorf("%d stops and %d starts of a container that was stopped by hand, want still 3 of each", stops, starts)
				}
				checkAlerts(t, sent, tc.want...)
				var down []courier.Level
				for _, n := range sent.notifications() {
					if n.Title == "Backup OK, container not running: app" {
						down = append(down, n.Level)
					}
				}
				if want := []courier.Level{courier.LevelWarning, courier.LevelWarning, courier.LevelWarning}; !slices.Equal(down, want) {
					t.Errorf("the backups of the stopped container were reported at %v, want %v", down, want)
				}
			})
		})
	}
}

// TestRun_ReconcileKeepsTheSchedule loses the stream every four minutes. The
// count of an "@every" schedule goes on, and no alert is repeated, not even when
// the container is started again. One that is made anew is told of.
func TestRun_ReconcileKeepsTheSchedule(t *testing.T) {
	labels := map[string]string{"ballast.enable": "true", "ballast.schedule": "@dialy", "ballast.volumes": "app-data,app-dta"}
	fake := func() *scriptedRuntime {
		return newScriptedRuntime(
			volumeContainer("app", labels),
			volumeContainer("typo", map[string]string{"ballast.enabled": "true"}),
			containerNamed("other", "app"))
	}
	watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
		start := time.Now()
		for range 10 {
			after(4 * time.Minute)
			rt.breakStream(errAway)
		}
		after(time.Minute)
		if got := eng.minutes("app", start); !reflect.DeepEqual(got, []float64{10, 20, 30, 40}) {
			t.Errorf("app was backed up at minutes %v, want every tenth", got)
		}
		var about []string
		for _, n := range sent.alerts() {
			if !strings.Contains(n.Title, "container events") {
				about = append(about, n.Title)
			}
		}
		want := []string{"Ballast: discovery warning", "Ballast: bad schedule", "Ballast: discovery error", "Ballast: duplicate service name"}
		if !reflect.DeepEqual(about, want) {
			t.Errorf("alerts about containers: %q, want %q", about, want)
		}

		after(2 * time.Minute)
		before := len(sent.alerts())
		rt.die("c-typo")
		rt.start(volumeContainer("typo", map[string]string{"ballast.enabled": "true"}))
		synctest.Wait()
		if n := len(sent.alerts()) - before; n != 0 {
			t.Errorf("%d alerts when the container was started again, want none", n)
		}
		rt.remove("c-typo")
		anew := volumeContainer("typo", map[string]string{"ballast.enabled": "true"})
		anew.ID = "c-anew"
		rt.start(anew)
		synctest.Wait()
		if n := len(sent.alerts()) - before; n != 1 {
			t.Errorf("%d alerts when the container was made anew, want 1", n)
		}
	})
}

// containerNamed is a running container that claims another's service
// name.
func containerNamed(name, service string) runtime.Container {
	return volumeContainer(name, map[string]string{"ballast.enable": "true", "ballast.name": service})
}

// TestRun_RunningContainerHasTheName gives two containers one service name. The
// one that runs is backed up under it, whatever the order they are listed in,
// and the one that is left out is told of.
func TestRun_RunningContainerHasTheName(t *testing.T) {
	const live, stale = "/var/lib/docker/volumes/live-data/_data", "/var/lib/docker/volumes/stale-data/_data"
	oneOff := func(c runtime.Container) runtime.Container {
		c.Labels["com.docker.compose.oneoff"] = "True"
		return c
	}
	exited := func(c runtime.Container) runtime.Container {
		c.State = "exited"
		return c
	}
	duplicate := alert{courier.LevelError, []string{"duplicate service name", `"db"`}}
	refused := func(name string) alert {
		return alert{courier.LevelError, []string{"duplicate service name", "Container " + name + " is not backed up", `"db"`}}
	}
	bothRun := func() []runtime.Container {
		return []runtime.Container{containerNamed("stale", "db"), containerNamed("live", "db")}
	}
	takeover := alert{courier.LevelError, []string{"duplicate service name", `"db"`, "live, is backed up now", "stale, is no longer"}}
	takenBack := alert{courier.LevelError, []string{"duplicate service name", `"db"`, "stale, is backed up now", "live, is no longer"}}
	for _, tc := range []struct {
		name       string
		containers func() []runtime.Container
		then       func(rt *scriptedRuntime)
		away       int32 // how many lookups fail before the engine answers one
		reads      []string
		want       []alert
	}{
		{
			name: "an exited one is listed first",
			containers: func() []runtime.Container {
				return []runtime.Container{exited(containerNamed("stale", "db")), containerNamed("live", "db")}
			},
			reads: []string{live}, want: []alert{duplicate},
		},
		{
			name: "an exited one-off is listed first",
			containers: func() []runtime.Container {
				return []runtime.Container{oneOff(exited(containerNamed("stale", "db"))), containerNamed("live", "db")}
			},
			reads: []string{live},
		},
		{
			name: "a one-off runs",
			containers: func() []runtime.Container {
				return []runtime.Container{oneOff(containerNamed("stale", "db")), containerNamed("live", "db")}
			},
			then: func(rt *scriptedRuntime) {
				c := oneOff(containerNamed("later", "db"))
				rt.start(c)
			},
			reads: []string{live},
		},
		{
			name: "neither is up yet when the daemon starts",
			containers: func() []runtime.Container {
				return []runtime.Container{exited(containerNamed("stale", "db")), exited(containerNamed("live", "db"))}
			},
			then:  func(rt *scriptedRuntime) { rt.start(containerNamed("live", "db")) },
			reads: []string{live}, want: []alert{duplicate, takeover},
		},
		{
			name: "an exited one alone is still backed up",
			containers: func() []runtime.Container {
				return []runtime.Container{exited(containerNamed("stale", "db"))}
			},
			reads: []string{stale},
		},
		{
			name: "both run",
			containers: func() []runtime.Container {
				return []runtime.Container{containerNamed("live", "db"), containerNamed("stale", "db")}
			},
			reads: []string{live}, want: []alert{duplicate},
		},
		{
			name: "a second one starts beside one that was down when the daemon started",
			containers: func() []runtime.Container {
				return []runtime.Container{exited(containerNamed("live", "db"))}
			},
			then: func(rt *scriptedRuntime) {
				rt.start(containerNamed("live", "db"))
				after(time.Second)
				rt.start(containerNamed("stale", "db"))
			},
			reads: []string{live}, want: []alert{refused("stale")},
		},
		{
			name:       "both run, and the one with the name stops",
			containers: bothRun,
			then:       func(rt *scriptedRuntime) { rt.die("c-stale") },
			reads:      []string{live}, want: []alert{refused("live"), takeover},
		},
		{
			name:       "both run, and the one with the name is removed",
			containers: bothRun,
			then:       func(rt *scriptedRuntime) { rt.remove("c-stale") },
			reads:      []string{live}, want: []alert{refused("live")},
		},
		{
			name:       "a second one starts, and then the first is removed",
			containers: func() []runtime.Container { return bothRun()[:1] },
			then: func(rt *scriptedRuntime) {
				rt.start(containerNamed("live", "db"))
				after(90 * time.Second)
				rt.remove("c-stale")
			},
			reads: []string{live}, want: []alert{refused("live")},
		},
		{
			name:       "the one with the name stops and comes back",
			containers: bothRun,
			then: func(rt *scriptedRuntime) {
				rt.die("c-stale")
				after(time.Second)
				rt.start(containerNamed("stale", "db"))
			},
			reads: []string{live}, want: []alert{refused("live"), takeover, refused("stale")},
		},
		{
			name:       "both run, and the one with the name stops and is removed later",
			containers: bothRun,
			then: func(rt *scriptedRuntime) {
				rt.die("c-stale")
				after(time.Second)
				rt.remove("c-stale")
			},
			reads: []string{live}, want: []alert{refused("live"), takeover},
		},
		{
			name: "the live one is removed beside one that is down",
			containers: func() []runtime.Container {
				return []runtime.Container{containerNamed("live", "db"), exited(containerNamed("stale", "db"))}
			},
			then:  func(rt *scriptedRuntime) { rt.remove("c-live") },
			reads: []string{stale}, want: []alert{refused("stale")},
		},
		{
			name: "the live one is removed beside one that is down, and no event says so",
			containers: func() []runtime.Container {
				return []runtime.Container{containerNamed("live", "db"), exited(containerNamed("stale", "db"))}
			},
			then: func(rt *scriptedRuntime) {
				rt.vanish("c-live")
				rt.breakStream(errAway)
			},
			reads: []string{stale}, want: []alert{refused("stale")},
		},
		{
			name:       "the one with the name stops, comes back, and the other one stops",
			containers: bothRun,
			then: func(rt *scriptedRuntime) {
				rt.die("c-live")
				after(time.Second)
				rt.start(containerNamed("live", "db"))
				after(time.Second)
				rt.die("c-stale")
				after(time.Second)
				rt.start(containerNamed("stale", "db"))
				after(time.Second)
				rt.die("c-live")
				after(time.Second)
				rt.start(containerNamed("live", "db"))
				after(time.Second)
				rt.die("c-stale")
			},
			reads: []string{live}, want: []alert{refused("live"), takeover, refused("stale"), takenBack},
		},
		{
			name:       "the one with the name ends in a restart",
			containers: bothRun,
			then:       func(rt *scriptedRuntime) { rt.dieInto("c-stale", "restarting") },
			reads:      []string{live}, want: []alert{refused("live"), takeover},
		},
		{
			name:       "the engine fails the lookup when the name comes free",
			containers: bothRun,
			then:       func(rt *scriptedRuntime) { rt.remove("c-stale") },
			away:       1,
			reads:      []string{live}, want: []alert{refused("live")},
		},
		{
			name: "the live one stops beside one that is down",
			containers: func() []runtime.Container {
				return []runtime.Container{containerNamed("live", "db"), exited(containerNamed("stale", "db"))}
			},
			then:  func(rt *scriptedRuntime) { rt.die("c-live") },
			reads: []string{live}, want: []alert{refused("stale")},
		},
		{
			name: "the live one restarts beside one that is down",
			containers: func() []runtime.Container {
				return []runtime.Container{containerNamed("live", "db"), exited(containerNamed("stale", "db"))}
			},
			then: func(rt *scriptedRuntime) {
				rt.die("c-live")
				after(90 * time.Second)
				rt.start(containerNamed("live", "db"))
			},
			reads: []string{live}, want: []alert{refused("stale")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := func() *scriptedRuntime {
				rt := newScriptedRuntime(tc.containers()...)
				var asked atomic.Int32
				rt.inspect = func(string) error {
					if asked.Add(1) <= tc.away {
						return errAway
					}
					return nil
				}
				return rt
			}
			watched(t, fake, "@every 1m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				after(time.Second)
				if tc.then != nil {
					tc.then(rt)
				}
				after(2 * time.Minute)
				if got := eng.read("db"); !slices.Equal(got, tc.reads) {
					t.Errorf("the last backup of db read %v, want %v", got, tc.reads)
				}
				checkAlerts(t, sent, tc.want...)
			})
		})
	}
}

// TestRun_HolderThatStaysDownLosesTheName backs up a service whose container
// ballast stops for the backup. The container is down when the run ends, and no
// event comes after that. The second one that runs and wants the name gets it.
func TestRun_HolderThatStaysDownLosesTheName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start error         // what the engine answers when ballast starts the container again
		dies  time.Duration // when it is stopped by hand, 0 for never
	}{
		{"it does not start again", errors.New("port is already allocated"), 0},
		{"it is stopped by hand while the run looks for old snapshots", nil, 11*time.Minute + 30*time.Second},
		{"it is stopped by hand after the run", nil, 14 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := func() *scriptedRuntime {
				holder := containerNamed("holder", "db")
				holder.Labels["ballast.stop"] = "true"
				rt := newScriptedRuntime(holder, containerNamed("second", "db"))
				rt.noStart = tc.start
				return rt
			}
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				eng.mu.Lock()
				eng.during = func(string) { time.Sleep(time.Minute) }
				eng.planning = func() { time.Sleep(time.Minute) }
				eng.mu.Unlock()
				if tc.dies > 0 {
					after(tc.dies)
					rt.die("c-holder")
				}
				after(25*time.Minute - tc.dies)
				if got := eng.read("db"); !slices.Equal(got, []string{"/var/lib/docker/volumes/second-data/_data"}) {
					t.Errorf("after the next run was due the last backup of db had read %v, want the second container's volume", got)
				}
				refused := alert{courier.LevelError, []string{"Container second is not backed up"}}
				took := alert{courier.LevelError, []string{"duplicate service name", "second, is backed up now", "holder, is no longer"}}
				checkAlerts(t, sent, refused, took)
			})
		})
	}
}

// TestRun_OwnStopKeepsTheName backs up a service whose container ballast stops
// for the backup, while a second container wants its name. The name stays where
// it is through every backup.
func TestRun_OwnStopKeepsTheName(t *testing.T) {
	const slow = 5 * time.Minute
	holder := func() runtime.Container {
		c := containerNamed("holder", "db")
		c.Labels["ballast.stop"] = "true"
		return c
	}
	for _, tc := range []struct {
		name   string
		takes  time.Duration // how long a backup has the container stopped
		second bool          // the second container runs from the start
		drive  func(rt *scriptedRuntime)
	}{
		{name: "the second one waits", takes: slow, second: true},
		{name: "the second one starts while the stream has just broken", takes: slow, drive: func(rt *scriptedRuntime) {
			after(11 * time.Minute)
			rt.breakStream(errAway)
			after(time.Minute)
			rt.start(containerNamed("second", "db"))
		}},
		{name: "the watch hears of the stop when the container runs again", second: true, drive: func(rt *scriptedRuntime) {
			after(10*time.Minute - 5*time.Second)
			rt.start(volumeContainer("other", optedIn))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := func() *scriptedRuntime {
				rt := newScriptedRuntime(holder())
				if tc.second {
					rt.containers = append(rt.containers, containerNamed("second", "db"))
				}
				rt.inspect = func(id string) error { // the lookup of "other" keeps the watch busy
					if id == "c-other" {
						time.Sleep(20 * time.Second)
					}
					return nil
				}
				return rt
			}
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				start := time.Now()
				eng.mu.Lock()
				eng.during = func(string) { time.Sleep(tc.takes) }
				eng.mu.Unlock()
				if tc.drive != nil {
					tc.drive(rt)
				}
				for _, at := range []time.Duration{12, 16, 22, 26, 32} {
					after(at*time.Minute - time.Since(start))
					if got := eng.read("db"); !slices.Equal(got, []string{"/var/lib/docker/volumes/holder-data/_data"}) {
						t.Errorf("at minute %d the last backup of db had read %v, want the first container's volume", at, got)
					}
				}
				if n := eng.count("db"); n != 3 {
					t.Errorf("db was backed up %d times in 32 minutes, want 3", n)
				}
				checkAlerts(t, sent, alert{courier.LevelError, []string{"Container second is not backed up"}})
			})
		})
	}
}

// TestRun_StoppedContainerKeepsItsBackup stops the container of a service with
// files. Its next runs come when they were due, whether it stays down or starts
// again, and they end when the engine says that it is gone.
func TestRun_StoppedContainerKeepsItsBackup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drive func(rt *scriptedRuntime, start time.Time)
		want  []float64 // the minutes of the backups in 45 minutes
	}{
		{"it stays down", func(rt *scriptedRuntime, _ time.Time) { rt.die("c-app") }, []float64{10, 20, 30, 40}},
		{"it starts again", func(rt *scriptedRuntime, _ time.Time) {
			rt.die("c-app")
			after(9 * time.Minute)
			rt.start(volumeContainer("app", optedIn))
		}, []float64{10, 20, 30, 40}},
		{"it crashes every minute", func(rt *scriptedRuntime, start time.Time) {
			for time.Since(start) < 44*time.Minute {
				rt.dieInto("c-app", "restarting")
				after(30 * time.Second)
				rt.start(volumeContainer("app", optedIn))
				after(30 * time.Second)
			}
		}, []float64{10, 20, 30, 40}},
		{"it stops and no event says so", func(rt *scriptedRuntime, _ time.Time) {
			rt.breakStream(errAway)
			rt.die("c-app")
		}, []float64{10, 20, 30, 40}},
		{"it is removed later", func(rt *scriptedRuntime, start time.Time) {
			rt.die("c-app")
			after(15*time.Minute - time.Since(start))
			rt.remove("c-app")
		}, []float64{10}},
		{"it is removed while the stream is broken", func(rt *scriptedRuntime, start time.Time) {
			rt.die("c-app")
			after(15*time.Minute - time.Since(start))
			rt.breakStream(errAway)
			rt.remove("c-app")
		}, []float64{10}},
		{"it is removed and the event is lost", func(rt *scriptedRuntime, start time.Time) {
			rt.die("c-app")
			after(15*time.Minute - time.Since(start))
			rt.vanish("c-app")
		}, []float64{10, 20}}, // the run at minute 20 ends in a list, which finds it gone
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := func() *scriptedRuntime { return newScriptedRuntime(volumeContainer("app", optedIn)) }
			watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				start := time.Now()
				after(time.Minute)
				tc.drive(rt, start)
				after(45*time.Minute - time.Since(start))
				if got := eng.minutes("app", start); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("app was backed up at minutes %v, want %v", got, tc.want)
				}
				checkAlerts(t, sent)
			})
		})
	}
}

// TestRun_StopIsLoggedOnce stops a container, and the log says that its backups
// go on, once for each stop however the daemon hears of it.
func TestRun_StopIsLoggedOnce(t *testing.T) {
	const line = `"msg":"daemon: container stopped, its backups go on","service":"app","container":"c-app"`
	for _, lost := range []bool{false, true} {
		logs := watched(t, func() *scriptedRuntime { return newScriptedRuntime(volumeContainer("app", optedIn)) }, "@every 10m",
			func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, _ *maintCapture) {
				for range 2 {
					after(time.Minute)
					if lost {
						rt.breakStream(errAway)
					}
					rt.die("c-app")
					after(25 * time.Minute)
					rt.start(volumeContainer("app", optedIn))
				}
			})
		if n := strings.Count(logs, line); n != 2 {
			t.Errorf("event lost %v: %d lines for two stops, want 2:\n%s", lost, n, logs)
		}
	}
}

// TestRun_ContainerIsMadeAnew plays the orders in which tools replace a
// container. The new one is backed up with its own labels, the old one is not
// left behind, and only an old one that is still there and wants the same name
// is told of.
func TestRun_ContainerIsMadeAnew(t *testing.T) {
	composed := func(id, name string, labels map[string]string) runtime.Container {
		c := volumeContainer(name, labels)
		c.ID, c.Service = id, "web"
		c.Mounts[0].Source = "/var/lib/docker/volumes/" + id + "/_data"
		return c
	}
	plain := func(id, name string, labels map[string]string) runtime.Container {
		c := composed(id, name, labels)
		c.Service = ""
		return c
	}
	reads := func(id string) []string { return []string{"/var/lib/docker/volumes/" + id + "/_data"} }
	took := alert{courier.LevelError, []string{"duplicate service name", `"web"`, "no longer backed up"}}
	for _, tc := range []struct {
		name  string
		first runtime.Container
		drive func(rt *scriptedRuntime)
		reads []string // of the last backup of web
		count int      // backups of web in ten minutes
		want  []alert
	}{
		{"removed, then started", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.die("old")
			after(time.Second)
			rt.remove("old")
			rt.start(plain("new", "web", optedIn))
		}, reads("new"), 10, nil},
		{"under compose's temporary name", composed("old", "web-1", optedIn), func(rt *scriptedRuntime) {
			created := composed("new", "old_web-1", optedIn)
			created.State = "created"
			rt.mu.Lock()
			rt.containers = append(rt.containers, created)
			rt.mu.Unlock()
			rt.breakStream(errAway) // and the containers are listed in the middle of it
			after(5 * time.Second)
			rt.die("old")
			after(time.Second)
			rt.remove("old")
			rt.rename("new", "web-1")
			rt.start(composed("new", "web-1", optedIn))
		}, reads("new"), 10, nil},
		{"the old one is set aside under another name, and removed at the end", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.die("old")
			rt.rename("old", "web-old")
			after(time.Second)
			rt.start(plain("new", "web", optedIn))
			after(time.Second)
			rt.remove("old")
		}, reads("new"), 10, nil},
		{"the old one is removed after the new one has started", composed("old", "web-1", optedIn), func(rt *scriptedRuntime) {
			rt.die("old")
			after(time.Second)
			rt.start(composed("new", "web-2", optedIn))
			after(time.Second)
			rt.remove("old")
		}, reads("new"), 10, []alert{took}},
		{"the old one is gone, and no event said so", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.vanish("old")
			rt.start(plain("new", "web", optedIn))
		}, reads("new"), 10, nil},
		{"without ballast.enable", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.start(plain("new", "web", map[string]string{}))
		}, nil, 0, nil},
		{"with another schedule", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.start(plain("new", "web", map[string]string{"ballast.enable": "true", "ballast.schedule": "@every 5m"}))
		}, reads("new"), 2, nil},
		{"only renamed, and started again", plain("old", "web", optedIn), func(rt *scriptedRuntime) {
			rt.rename("old", "shop")
			rt.start(plain("old", "shop", optedIn))
		}, nil, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watched(t, func() *scriptedRuntime { return newScriptedRuntime(tc.first) }, "@every 1m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				after(time.Second)
				tc.drive(rt)
				after(10*time.Minute + 2*time.Second)
				if got := eng.read("web"); !slices.Equal(got, tc.reads) {
					t.Errorf("the last backup of web read %v, want %v", got, tc.reads)
				}
				if n := eng.count("web"); n != tc.count {
					t.Errorf("web was backed up %d times, want %d", n, tc.count)
				}
				if n := eng.count("web-old"); n != 0 {
					t.Errorf("the old container was backed up %d times under the name it was set aside with", n)
				}
				if tc.name == "only renamed, and started again" && eng.count("shop") != 10 {
					t.Errorf("shop was backed up %d times, want 10", eng.count("shop"))
				}
				var about []courier.Notification
				for _, n := range sent.alerts() {
					if !strings.Contains(n.Title, "container events") {
						about = append(about, n)
					}
				}
				if len(about) != len(tc.want) || len(about) > 0 && !strings.Contains(about[0].Body, tc.want[0].texts[2]) {
					t.Errorf("alerts %+v, want %+v", about, tc.want)
				}
			})
		})
	}
}

// TestRun_MadeAnewAndNotStarted makes a container that does not come up, with nothing
// but a listing to tell the daemon of it. It gets a service name that nothing has, as
// it would when the daemon starts, and one that is taken is left alone without a word.
func TestRun_MadeAnewAndNotStarted(t *testing.T) {
	named := func(id, name, service string, labels map[string]string) runtime.Container {
		c := volumeContainer(name, labels)
		c.ID, c.Service = id, service
		c.Mounts[0].Source = "/var/lib/docker/volumes/" + id + "/_data"
		return c
	}
	with := func(more ...string) map[string]string {
		all := map[string]string{"ballast.enable": "true"}
		for i := 0; i < len(more); i += 2 {
			all[more[i]] = more[i+1]
		}
		return all
	}
	old, anew := named("old", "web-1", "web", optedIn), named("new", "web-1", "web", optedIn)
	for _, tc := range []struct {
		name  string
		drive func(rt *scriptedRuntime)
		read  string // the container that the last backup of web read, "" for none after the drive
		count int    // the backups of web in the two hours after the drive
		want  []alert
	}{
		{"by compose", func(rt *scriptedRuntime) {
			rt.create(named("new", "old_web-1", "web", optedIn))
			rt.remove("old")
			rt.rename("new", "web-1")
		}, "new", 11, nil},
		{"after the old one was gone for a while", func(rt *scriptedRuntime) {
			rt.remove("old")
			after(5 * time.Minute)
			rt.create(anew) // the containers are listed an hour after the last time
		}, "new", 6, nil},
		{"it ran and ended while the stream was broken", func(rt *scriptedRuntime) {
			rt.breakStream(errAway)
			rt.remove("old")
			rt.start(anew)
			rt.die("new")
		}, "new", 12, nil},
		{"it starts after a minute", func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.create(named("new", "web-1", "web", with("ballast.nonsense", "1")))
			after(time.Minute)
			rt.start(named("new", "web-1", "web", with("ballast.nonsense", "1")))
			after(time.Minute)
			rt.breakStream(errAway)
		}, "new", 12, []alert{{courier.LevelWarning, []string{"unrecognized label suffix", "nonsense"}}}},
		{"without ballast.enable", func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.create(named("new", "web-1", "web", map[string]string{}))
		}, "", 0, nil},
		{"a one-off", func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.create(named("new", "web-run-1", "web", with("com.docker.compose.oneoff", "True")))
		}, "", 0, nil},
		{"a wrong label", func(rt *scriptedRuntime) {
			rt.remove("old")
			rt.create(named("new", "web-1", "web", with("ballast.stop", "perhaps")))
		}, "", 0, []alert{{courier.LevelError, []string{"container web-1 is not backed up", "perhaps"}}}},
		{"beside one that has the name", func(rt *scriptedRuntime) {
			rt.create(named("new", "copy", "web", with("ballast.nonsense", "1")))
			rt.breakStream(errAway)
		}, "old", 12, nil},
		{"beside one that has the name and is down", func(rt *scriptedRuntime) {
			rt.die("old")
			rt.create(named("new", "copy", "web", optedIn))
			rt.breakStream(errAway)
		}, "old", 12, nil},
		{"beside one that has the name and is removed later", func(rt *scriptedRuntime) {
			rt.create(named("new", "copy", "web", optedIn))
			rt.breakStream(errAway)
			after(90 * time.Second)
			rt.remove("old")
		}, "new", 11, nil},
		{"beside another one that runs, and the name is free", func(rt *scriptedRuntime) {
			rt.vanish("old")
			rt.create(anew)
			rt.mu.Lock()
			live := named("live", "copy", "web", optedIn)
			rt.containers = append(rt.containers, live)
			rt.mu.Unlock()
			rt.breakStream(errAway)
		}, "live", 12, nil},
		{"under a name that is not the last", func(rt *scriptedRuntime) {
			rt.create(named("new", "tmp", "", optedIn))
			rt.remove("old")
			after(5 * time.Second)
			rt.rename("new", "web")
		}, "new", 11, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := watched(t, func() *scriptedRuntime { return newScriptedRuntime(old) }, "@every 10m", func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, sent *maintCapture) {
				after(time.Second)
				tc.drive(rt)
				after(2*time.Hour + time.Second)
				if tc.count > 0 && !slices.Equal(eng.read("web"), []string{"/var/lib/docker/volumes/" + tc.read + "/_data"}) {
					t.Errorf("the last backup of web read %v, want the data of %s", eng.read("web"), tc.read)
				}
				if n := eng.count("web"); n != tc.count {
					t.Errorf("web was backed up %d times, want %d", n, tc.count)
				}
				checkAlerts(t, sent, tc.want...)
			})
			if strings.Contains(logs, `"service":"tmp"`) {
				t.Errorf("a container was registered under the name it had for a moment:\n%s", logs)
			}
		})
	}
}

// TestRun_ContainerLeavesDuringItsBackup has a backup of five minutes run while
// its container stops, is replaced or loses its name. The run comes to its end,
// no second one of the service begins beside it, and ballast.stop does not bring
// back what somebody else has taken away.
func TestRun_ContainerLeavesDuringItsBackup(t *testing.T) {
	for _, stop := range []string{"false", "true"} {
		labels := map[string]string{"ballast.enable": "true", "ballast.stop": stop}
		successor := func() runtime.Container {
			c := volumeContainer("app", labels)
			c.ID, c.Mounts[0].Source = "c-new", "/var/lib/docker/volumes/new/_data"
			return c
		}
		for _, tc := range []struct {
			name  string
			drive func(rt *scriptedRuntime)
			reads string // the folder that the last run read
			next  float64
		}{
			{"it stops", func(rt *scriptedRuntime) { rt.die("c-app") }, "app-data", 20},
			{"it is replaced", func(rt *scriptedRuntime) {
				rt.remove("c-app")
				rt.start(successor())
			}, "new", 22},
			{"it is replaced and the events are lost", func(rt *scriptedRuntime) {
				rt.breakStream(errAway)
				rt.remove("c-app")
				rt.start(successor())
				after(5 * time.Second)
			}, "new", 22},
		} {
			t.Run(tc.name+", ballast.stop "+stop, func(t *testing.T) {
				watched(t, func() *scriptedRuntime { return newScriptedRuntime(volumeContainer("app", labels)) }, "@every 10m",
					func(t *testing.T, rt *scriptedRuntime, eng *backupEngine, _ *maintCapture) {
						start := time.Now()
						eng.mu.Lock()
						eng.during = func(string) { time.Sleep(5 * time.Minute) }
						eng.mu.Unlock()
						after(12 * time.Minute)
						tc.drive(rt)
						after(29*time.Minute - time.Since(start))
						got := eng.minutes("app", start)
						if len(got) != 2 || got[0] != 10 || got[1] < tc.next || got[1] > tc.next+0.1 {
							t.Errorf("app was backed up at minutes %v, want 10 and %v", got, tc.next)
						}
						if ended, _, _ := eng.totals(); ended != 2 {
							t.Errorf("%d backups ended, want 2", ended)
						}
						if got := eng.read("app"); !slices.Equal(got, []string{"/var/lib/docker/volumes/" + tc.reads + "/_data"}) {
							t.Errorf("the last backup read %v, want the folder %s", got, tc.reads)
						}
					})
			})
		}
	}
}

// TestRun_CrashesAreToldOfOnce has containers crash and start five times. What is
// wrong with each comes in one alert, and two that take one name from each other
// by turns send one for each direction.
func TestRun_CrashesAreToldOfOnce(t *testing.T) {
	bad := func(name, service string) runtime.Container {
		c := containerNamed(name, service)
		c.Labels["ballast.schedule"] = "@dialy"
		c.Labels["ballast.verify.schedule"] = "@dialy"
		return c
	}
	for _, tc := range []struct {
		name  string
		first []runtime.Container
		turn  func(rt *scriptedRuntime)
		want  []string // the start of each alert's title, and a text of its body
	}{
		{"a label nobody knows", []runtime.Container{volumeContainer("typo", map[string]string{"ballast.enabled": "true"})}, func(rt *scriptedRuntime) {
			rt.die("c-typo")
			after(time.Minute)
			rt.start(volumeContainer("typo", map[string]string{"ballast.enabled": "true"}))
		}, []string{"container typo is not backed up"}},
		{"two that never run at once", []runtime.Container{bad("one", "db")}, func(rt *scriptedRuntime) {
			rt.die("c-one")
			after(time.Minute)
			rt.start(bad("two", "db"))
			after(time.Minute)
			rt.die("c-two")
			after(time.Minute)
			rt.start(bad("one", "db"))
		}, []string{`ballast.schedule "@dialy"`, `ballast.verify.schedule "@dialy"`,
			"one, is no longer backed up", `ballast.schedule "@dialy"`, `ballast.verify.schedule "@dialy"`, "two, is no longer backed up"}},
		{"two that both run", []runtime.Container{containerNamed("one", "db"), containerNamed("two", "db")}, func(rt *scriptedRuntime) {
			for _, name := range []string{"one", "two"} {
				rt.die("c-" + name)
				after(time.Minute)
				rt.start(containerNamed(name, "db"))
				after(time.Minute)
			}
		}, []string{"Container two is not backed up", "one, is no longer backed up", "Container one is not backed up", "two, is no longer backed up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watched(t, func() *scriptedRuntime { return newScriptedRuntime(tc.first...) }, "@every 1h", func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, sent *maintCapture) {
				after(time.Second)
				for range 5 {
					tc.turn(rt)
					after(time.Minute)
				}
				var bodies []string
				for _, n := range sent.alerts() {
					bodies = append(bodies, n.Body)
				}
				ok := len(bodies) == len(tc.want)
				for i := 0; ok && i < len(bodies); i++ {
					ok = strings.Contains(bodies[i], tc.want[i])
				}
				if !ok {
					t.Errorf("%d alerts, want %d with the texts %q:\n%s", len(bodies), len(tc.want), tc.want, strings.Join(bodies, "\n"))
				}
			})
		})
	}
}

// TestWatchLoop_ForgetsWhatIsGone runs over a thousand throwaway containers, of
// five kinds, beside a service that stays. Nothing of them is left in the registry,
// whether the event that ends one is heard or lost.
func TestWatchLoop_ForgetsWhatIsGone(t *testing.T) {
	sizes := func(reg *registry) map[string]int {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		out := map[string]int{}
		v := reflect.ValueOf(reg).Elem()
		for i := range v.NumField() {
			if f := v.Field(i); f.Kind() == reflect.Map {
				out[v.Type().Field(i).Name] = f.Len()
			}
		}
		for _, about := range reg.said {
			out["alerts said"] += len(about)
		}
		return out
	}
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("events lost %v", lost), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := newScriptedRuntime(containerNamed("kept", "db"))
				cfg := volumeConfig(t.TempDir(), "@every 1h")
				reg, sched, deps := newRegistry(), newSched(t), orchestrator.Deps{Config: cfg}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() {
					defer close(done)
					watchLoop(ctx, rt, cfg, reg, sched, deps, discardLog(), nil)
				}()
				synctest.Wait()
				before := sizes(reg)
				for i := range 220 {
					oneOff := volumeContainer(fmt.Sprint("run-", i), map[string]string{"ballast.enable": "true", "com.docker.compose.oneoff": "True"})
					rival := containerNamed(fmt.Sprint("rival-", i), "db")
					throwaways := []runtime.Container{
						volumeContainer(fmt.Sprint("good-", i), optedIn),
						volumeContainer(fmt.Sprint("typo-", i), map[string]string{"ballast.enabled": "true"}),
						volumeContainer(fmt.Sprint("other-", i), nil), oneOff, rival,
					}
					for _, c := range throwaways {
						rt.start(c)
						synctest.Wait()
					}
					rt.die("c-kept") // the rival takes its name, and it takes the name back
					synctest.Wait()
					rt.start(containerNamed("kept", "db"))
					synctest.Wait()
					rt.die(rival.ID)
					synctest.Wait()
					for _, c := range throwaways {
						if lost {
							rt.vanish(c.ID)
						} else {
							rt.remove(c.ID)
						}
						synctest.Wait()
					}
				}
				if lost {
					rt.breakStream(errAway)
					after(time.Minute)
				}
				if got := sizes(reg); !reflect.DeepEqual(got, before) {
					t.Errorf("the registry holds %v after the containers were gone, want %v as before", got, before)
				}
				if holder := reg.byContainer["c-kept"]; holder != "db" {
					t.Errorf("the container that stays has the service name %q, want db", holder)
				}
				cancel()
				<-done
			})
		})
	}
}

// TestRun_RegistrationIsLogged reads the log for the services that came in. Each
// registration has one line, with the schedule that is used, and a stop and a
// start add none.
func TestRun_RegistrationIsLogged(t *testing.T) {
	line := func(service, id, schedule string) string {
		return fmt.Sprintf(`"msg":"daemon: service registered","service":%q,"container":%q,"schedule":%q}`, service, id, schedule)
	}
	fake := func() *scriptedRuntime {
		return newScriptedRuntime(
			volumeContainer("app", optedIn),
			volumeContainer("own", map[string]string{"ballast.enable": "true", "ballast.schedule": "@every 5m"}),
			volumeContainer("bad", map[string]string{"ballast.enable": "true", "ballast.schedule": "@dialy"}),
			containerNamed("one", "db"), containerNamed("two", "db"))
	}
	logs := watched(t, fake, "@every 10m", func(t *testing.T, rt *scriptedRuntime, _ *backupEngine, _ *maintCapture) {
		after(time.Second)
		rt.breakStream(errAway) // a list of what is there already adds none either
		after(time.Minute)
		rt.die("c-app")
		after(time.Minute)
		rt.start(volumeContainer("app", optedIn))
		after(time.Minute)
		rt.remove("c-app")
		anew := volumeContainer("app", optedIn)
		anew.ID = "c-anew"
		rt.start(anew)
		after(time.Minute)
		rt.remove("c-one")
		after(time.Minute)
	})
	want := []string{line("app", "c-app", "@every 10m"), line("own", "c-own", "@every 5m"), line("bad", "c-bad", "@every 10m"),
		line("db", "c-one", "@every 10m"), line("app", "c-anew", "@every 10m"), line("db", "c-two", "@every 10m")}
	var got []string
	for _, l := range strings.Split(logs, "\n") {
		if _, about, ok := strings.Cut(l, `"level":"INFO",`); ok && strings.Contains(about, "daemon: service registered") {
			got = append(got, about)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the log has\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
