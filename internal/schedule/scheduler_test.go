// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package schedule

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// everyFunc builds a NextFunc that behaves like "@every d", for tests that
// need precise control over an entry's schedule without going through
// Parse.
func everyFunc(d time.Duration) NextFunc {
	return func(after time.Time) time.Time { return after.Add(d) }
}

func namesOf(entries []*entry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.job.Name
	}
	return names
}

func TestNewAppliesDefaultWindowAndConcurrency(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	want := mustWindow(t, defaultWindowStart, defaultWindowEnd)
	if s.window != want {
		t.Fatalf("window = %+v, want %+v", s.window, want)
	}
	if s.concurrency != 1 {
		t.Fatalf("concurrency = %d, want 1", s.concurrency)
	}
}

// TestNewDefaultsSplayOnWhenNil proves the Scheduler-level half of the
// BALLAST_SPLAY fix: a Config that leaves Splay nil (the zero value for a
// *bool, and what a caller who never touches the field produces) must still
// splay by default, not silently disable it.
func TestNewDefaultsSplayOnWhenNil(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !s.splay {
		t.Fatal("Scheduler.splay = false with a nil Config.Splay, want true (splay defaults on)")
	}
}

// TestNewHonorsExplicitSplayFalse proves an explicit Splay=false actually
// reaches the Scheduler, the other half of the fix: before this pass,
// Config.Splay was parsed and stored but Scheduler never read it at all.
func TestNewHonorsExplicitSplayFalse(t *testing.T) {
	disabled := false
	s, err := New(Config{Splay: &disabled})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.splay {
		t.Fatal("Scheduler.splay = true with Config.Splay = false, want false")
	}

	if err := s.Add(Job{Name: "svc", Schedule: "@daily"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s.mu.Lock()
	next := s.entries["svc"].next
	s.mu.Unlock()

	got := next(time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC))
	if got.Hour() != 0 || got.Minute() != 0 {
		t.Fatalf("splay disabled via Scheduler: expected @daily to fire at canonical midnight, got %v", got)
	}
}

func TestNewRejectsInvalidWindow(t *testing.T) {
	if _, err := New(Config{WindowStart: "not-a-time"}); err == nil {
		t.Fatal("expected an error for an invalid window")
	}
}

func TestAddAndRemove(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := s.Add(Job{Name: "svc", Schedule: "@daily"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s.mu.Lock()
	_, ok := s.entries["svc"]
	s.mu.Unlock()
	if !ok {
		t.Fatal("expected job to be registered")
	}

	s.Remove("svc")
	s.mu.Lock()
	_, ok = s.entries["svc"]
	s.mu.Unlock()
	if ok {
		t.Fatal("expected job to be removed")
	}

	// Removing an absent job must not panic.
	s.Remove("does-not-exist")
}

func TestAddReplacesExistingByName(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.Add(Job{Name: "svc", Schedule: "@daily"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := s.Add(Job{Name: "svc", Schedule: "@every 5m"}); err != nil {
		t.Fatalf("Add (replace): %v", err)
	}
	s.mu.Lock()
	got := s.entries["svc"].job.Schedule
	s.mu.Unlock()
	if got != "@every 5m" {
		t.Fatalf("schedule after replace = %q, want %q", got, "@every 5m")
	}
}

func TestAddInvalidScheduleIsNotRegistered(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.Add(Job{Name: "svc", Schedule: "garbage"}); err == nil {
		t.Fatal("expected an error for an invalid schedule")
	}
	s.mu.Lock()
	_, ok := s.entries["svc"]
	s.mu.Unlock()
	if ok {
		t.Fatal("job with an invalid schedule must not be registered")
	}
}

func TestCollectDueDispatchesReadyAndReportsSoonest(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })

	s.entries["ready"] = &entry{
		job:      Job{Name: "ready"},
		next:     everyFunc(time.Minute),
		nextFire: now.Add(-time.Second),
	}
	s.entries["future"] = &entry{
		job:      Job{Name: "future"},
		next:     everyFunc(time.Minute),
		nextFire: now.Add(30 * time.Second),
	}

	soonest, ready := s.collectDue()

	if names := namesOf(ready); len(names) != 1 || names[0] != "ready" {
		t.Fatalf("ready = %v, want [ready]", names)
	}
	if !ready[0].running {
		t.Fatal("dispatched entry should be marked running")
	}
	if !soonest.Equal(now.Add(30 * time.Second)) {
		t.Fatalf("soonest = %v, want %v", soonest, now.Add(30*time.Second))
	}
}

func TestCollectDueSkipsOverlappingRun(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })

	var buf bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&buf, nil))

	// Overdue by more than one interval, and still marked running: the
	// overlap rule must skip every missed firing (not queue a backlog) and
	// land nextFire strictly past now.
	s.entries["slow"] = &entry{
		job:      Job{Name: "slow"},
		next:     everyFunc(time.Minute),
		nextFire: now.Add(-90 * time.Second),
		running:  true,
	}

	soonest, ready := s.collectDue()

	if len(ready) != 0 {
		t.Fatalf("expected no dispatch while the previous run is in flight, got %v", namesOf(ready))
	}
	if !soonest.After(now) {
		t.Fatalf("soonest %v should have advanced strictly past now %v", soonest, now)
	}
	if !strings.Contains(buf.String(), "skipping overlapping run") {
		t.Fatalf("expected an overlap-skip log entry, got: %s", buf.String())
	}
}

func TestRunFiresRegisteredJob(t *testing.T) {
	s, err := New(Config{Concurrency: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var mu sync.Mutex
	calls := 0
	fired := make(chan struct{}, 1)

	err = s.Add(Job{
		Name:     "tick",
		Schedule: "@every 10ms",
		Run: func(ctx context.Context) {
			mu.Lock()
			calls++
			mu.Unlock()
			select {
			case fired <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(runDone)
	}()

	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("job never fired")
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	mu.Lock()
	defer mu.Unlock()
	if calls == 0 {
		t.Fatal("expected at least one call")
	}
}

func TestRunHonorsConcurrencyAcrossDifferentJobs(t *testing.T) {
	s, err := New(Config{Concurrency: 2})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var mu sync.Mutex
	inFlight := 0
	maxInFlight := 0
	release := make(chan struct{})

	run := func(ctx context.Context) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
	}

	if err := s.Add(Job{Name: "a", Schedule: "@every 10ms", Run: run}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := s.Add(Job{Name: "b", Schedule: "@every 10ms", Run: run}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(runDone)
	}()

	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		reached := maxInFlight >= 2
		mu.Unlock()
		if reached {
			break
		}
		select {
		case <-deadline:
			t.Fatal("never observed two jobs running concurrently")
		case <-time.After(5 * time.Millisecond):
		}
	}

	close(release)
	cancel()

	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// countLines is a log handler that counts records and ends the goroutine that
// writes too many, so a loop that never stops logging fails its test instead of
// hanging it.
type countLines struct{ n atomic.Int64 }

const tooManyLines = 1000

func (h *countLines) Enabled(context.Context, slog.Level) bool { return true }
func (h *countLines) Handle(context.Context, slog.Record) error {
	if h.n.Add(1) > tooManyLines {
		runtime.Goexit()
	}
	return nil
}
func (h *countLines) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countLines) WithGroup(string) slog.Handler      { return h }

// TestCollectDueDropsAScheduleThatStandsStill: a next-run function that does not
// move ahead ends its own job, with one log line, and never holds up the pass.
// The other job stays.
func TestCollectDueDropsAScheduleThatStandsStill(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, answer := range map[string]NextFunc{
		"the same time": func(after time.Time) time.Time { return after },
		"no time":       func(time.Time) time.Time { return time.Time{} },
		"an older time": func(after time.Time) time.Time { return after.Add(-time.Hour) },
	} {
		for state, stuck := range map[string]entry{
			"new":               {},
			"due":               {nextFire: now},
			"due while running": {nextFire: now, running: true},
		} {
			t.Run(name+", "+state, func(t *testing.T) {
				s, err := New(Config{})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				s.SetClock(func() time.Time { return now })
				lines := &countLines{}
				s.log = slog.New(lines)

				asked := 0
				stuck.job.Name = "stuck"
				stuck.next = func(after time.Time) time.Time {
					if asked++; asked > 1000 {
						runtime.Goexit()
					}
					return answer(after)
				}
				good := &entry{job: Job{Name: "good"}, next: everyFunc(time.Minute)}
				s.entries["stuck"], s.entries["good"] = &stuck, good

				var soonest time.Time
				var ready []*entry
				returned := false
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.plan(good, now)
					if state == "new" {
						s.plan(&stuck, now)
					}
					for range 2 { // a second pass is where a job just started is seen running
						var due []*entry
						soonest, due = s.collectDue()
						ready = append(ready, due...)
					}
					returned = true
				}()
				<-done

				if !returned {
					t.Fatal("collectDue was still asking for the next run after 1000 answers")
				}
				if n := lines.n.Load(); n != 1 {
					t.Errorf("%d log lines, want 1", n)
				}
				if _, ok := s.entries["stuck"]; ok {
					t.Error("the job is still registered, so every pass meets it again")
				}
				if want := now.Add(time.Minute); s.entries["good"] == nil || !soonest.Equal(want) {
					t.Errorf("soonest = %v, want the other job's %v", soonest, want)
				}
				wantReady := 0
				if state == "due" {
					wantReady = 1 // its time had come, so this run still happens
				}
				if len(ready) != wantReady {
					t.Errorf("ready = %v, want %d jobs", namesOf(ready), wantReady)
				}
			})
		}
	}
}

// TestClockMovedBack: a clock corrected backward by more than a minute gives
// every job its next run on the new clock. A smaller step changes nothing.
func TestClockMovedBack(t *testing.T) {
	start := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		expr   string
		period time.Duration
	}{
		{"@every 6h", 6 * time.Hour},
		{"@hourly", time.Hour},
		{"@daily", 24 * time.Hour},
		{"30 2 * * *", 24 * time.Hour},
		{"@weekly", 7 * 24 * time.Hour},
		{"@monthly", 31 * 24 * time.Hour},
	} {
		for _, back := range []time.Duration{0, 30 * time.Second, time.Minute, time.Minute + time.Second, 30 * 24 * time.Hour, 365 * 24 * time.Hour} {
			s, err := New(Config{})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			s.log = slog.New(&countLines{})
			now := start
			s.SetClock(func() time.Time { return now })
			if err := s.Add(Job{Name: "svc", Schedule: tc.expr}); err != nil {
				t.Fatalf("Add: %v", err)
			}
			before, _ := s.collectDue()
			now = start.Add(-back)
			got, ready := s.collectDue()

			if len(ready) != 0 {
				t.Errorf("%s, back %v: a job came due at the moment of the step", tc.expr, back)
			}
			if back <= time.Minute {
				if !got.Equal(before) {
					t.Errorf("%s, back %v: next run moved from %v to %v", tc.expr, back, before, got)
				}
			} else if !got.After(now) || got.Sub(now) > tc.period {
				t.Errorf("%s, back %v to %v: next run %v, want one within %v", tc.expr, back, now, got, tc.period)
			}
		}
	}
}

// wallBack is t with its wall clock moved back by d and its monotonic reading
// left alone, which is what time.Now returns after the host's clock is
// corrected. The time package has no way to make one. The layout is the one
// documented on time.Time, and the checks below fail if it ever changes.
func wallBack(t *testing.T, at time.Time, d time.Duration) time.Time {
	t.Helper()
	moved := at
	*(*uint64)(unsafe.Pointer(&moved)) -= uint64(d/time.Second) << 30
	if !moved.Round(0).Equal(at.Round(0).Add(-d)) || moved.Sub(at) != 0 {
		t.Fatalf("wallBack made %v from %v", moved, at)
	}
	return moved
}

// TestClockMovedBackOnARealClock is the same step as time.Now shows it. Its
// values carry a monotonic reading, by which the clock never went back. A daily
// job has to follow the corrected clock. An "@every" job counts elapsed time,
// so its pending run stands and its count does not start over.
func TestClockMovedBackOnARealClock(t *testing.T) {
	s, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.log = slog.New(&countLines{})
	start := time.Now()
	now := start
	s.SetClock(func() time.Time { return now })
	for name, expr := range map[string]string{"daily": "@daily", "every": "@every 6h"} {
		if err := s.Add(Job{Name: name, Schedule: expr}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	s.collectDue()

	now = wallBack(t, start.Add(time.Hour), 30*24*time.Hour)
	s.collectDue()

	if next := s.entries["daily"].nextFire; !next.After(now) || next.Sub(now) > 25*time.Hour {
		t.Errorf("daily: next run %v with the clock at %v, want one within a day", next, now)
	}
	if left := s.entries["every"].nextFire.Sub(now); left <= 4*time.Hour || left > 5*time.Hour {
		t.Errorf("every: %v left of 6h an hour in, want 5h", left)
	}
}

// bubbleClock is a clock for a synctest bubble: it starts at start and moves
// with the bubble's own time, plus whatever step is stored in it.
type bubbleClock struct {
	start time.Time
	began time.Time
	step  atomic.Int64
}

func newBubbleClock(start time.Time) *bubbleClock {
	return &bubbleClock{start: start, began: time.Now()}
}

func (c *bubbleClock) now() time.Time {
	return c.start.Add(time.Since(c.began) + time.Duration(c.step.Load()))
}

// startRun runs s until the test calls stop, which reports whether Run returned
// by itself after the cancel.
func startRun(s *Scheduler) (stop func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	returned := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
		returned = true
	}()
	return func() bool {
		cancel()
		<-done
		return returned
	}
}

// TestRunThroughTheAutumnChange drives Run through the night an hour repeats.
// Every hourly job runs once an hour, and Run still stops when it is told to.
func TestRunThroughTheAutumnChange(t *testing.T) {
	for zone, evening := range map[string]time.Time{
		"America/New_York":    time.Date(2026, 10, 31, 22, 0, 0, 0, mustZone(t, "America/New_York")),
		"America/Los_Angeles": time.Date(2026, 10, 31, 22, 0, 0, 0, mustZone(t, "America/Los_Angeles")),
		"Europe/Berlin":       time.Date(2026, 10, 24, 22, 0, 0, 0, mustZone(t, "Europe/Berlin")),
	} {
		t.Run(zone, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := New(Config{Concurrency: 4})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				s.log = slog.New(&countLines{})
				s.SetClock(newBubbleClock(evening).now)

				var hourly, every atomic.Int64
				for _, job := range []Job{
					{Name: "gitea", Schedule: "@hourly", Run: func(context.Context) { hourly.Add(1) }},
					{Name: "other", Schedule: "@every 30m", Run: func(context.Context) { every.Add(1) }},
				} {
					if err := s.Add(job); err != nil {
						t.Fatalf("Add: %v", err)
					}
				}
				stop := startRun(s)
				time.Sleep(10*time.Hour + time.Minute)
				synctest.Wait()

				if n := hourly.Load(); n != 10 {
					t.Errorf("the hourly job ran %d times in 10 hours, want 10", n)
				}
				if n := every.Load(); n != 20 {
					t.Errorf("the job beside it ran %d times in 10 hours, want 20", n)
				}
				if !stop() {
					t.Error("Run was stuck in a loop and could not stop")
				}
			})
		})
	}
}

// TestRunNoticesTheClockMovingBackWhileItSleeps: Run sleeps toward the next run
// for hours. A correction in that time has to be seen then, not when the old
// sleep ends.
func TestRunNoticesTheClockMovingBackWhileItSleeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Config{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		s.log = slog.New(&countLines{})
		clock := newBubbleClock(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC))
		s.SetClock(clock.now)
		var ran []time.Time
		if err := s.Add(Job{Name: "notes", Schedule: "@daily", Run: func(context.Context) { ran = append(ran, clock.now()) }}); err != nil {
			t.Fatalf("Add: %v", err)
		}
		stop := startRun(s)

		time.Sleep(time.Hour + 30*time.Second) // 13:00:30, waiting for 02:13:14
		clock.step.Store(int64(-(30*24 + 11) * time.Hour))
		time.Sleep(15 * time.Minute) // 02:15:30 on July 1, the slot is just past
		synctest.Wait()
		if len(ran) != 1 {
			t.Errorf("%d runs by %v, want the one due at 02:13:14", len(ran), clock.now())
		}
		stop()
	})
}

// TestOverlapWarningGoesToTheConfiguredLogger blocks a job's first run while
// later ones come due. They are skipped, and each skip is logged where the
// caller asked, not on the process-wide default logger.
func TestOverlapWarningGoesToTheConfiguredLogger(t *testing.T) {
	fallback := &countLines{}
	previous, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(fallback))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(os.Stderr) // SetDefault redirected the log package and does not put it back
		log.SetFlags(flags)
	})

	synctest.Test(t, func(t *testing.T) {
		configured := &countLines{}
		s, err := New(Config{Logger: slog.New(configured)})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		runs := 0
		if err := s.Add(Job{Name: "slow", Schedule: "@every 1m", Run: func(ctx context.Context) {
			runs++
			<-ctx.Done()
		}}); err != nil {
			t.Fatalf("Add: %v", err)
		}
		stop := startRun(s)
		time.Sleep(4*time.Minute + time.Second)
		synctest.Wait()
		if runs != 1 {
			t.Errorf("%d runs, want 1: the others came due while it was running", runs)
		}
		if got, other := configured.n.Load(), fallback.n.Load(); got != 3 || other != 0 {
			t.Errorf("%d warnings on the configured logger and %d on the default one, want 3 and 0", got, other)
		}
		stop()
	})
}

// A job that covers another one runs in its place when both are due, and the other
// runs again at its own next time.
func TestCollectDueLeavesOutACoveredJob(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return now })
	for _, job := range []Job{{Name: "check", Schedule: "0 3 * * *"}, {Name: "read", Schedule: "0 3 2 * *", Covers: "check"}, {Name: "other", Schedule: "0 3 * * *"}} {
		if err := s.Add(job); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"", "check other", "other read", "check other"} {
		_, ready := s.collectDue()
		if got := strings.Join(namesOf(ready), " "); got != want {
			t.Errorf("at %v: %q is ready, want %q", now, got, want)
		}
		for _, e := range ready {
			s.markDone(e)
		}
		now = time.Date(2026, 1, now.Day(), 3, 0, 0, 0, time.UTC)
		if want != "" {
			now = now.AddDate(0, 0, 1)
		}
	}
}

// With one slot, a job that waits in Before does not have it, and one with NoSlot
// takes none.
func TestWaitingAndSlotlessJobsLeaveTheSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Config{Concurrency: 1})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		start, ran := time.Now(), map[string]time.Duration{}
		var mu sync.Mutex
		run := func(name string, takes time.Duration) func(context.Context) {
			return func(context.Context) {
				mu.Lock()
				ran[name] = time.Since(start)
				mu.Unlock()
				time.Sleep(takes)
			}
		}
		after := 0
		for _, job := range []Job{
			{Name: "a waits", Run: run("a waits", 0), Before: func(context.Context) func() {
				time.Sleep(time.Hour)
				return func() { after++ }
			}},
			{Name: "b has no slot", Run: run("b has no slot", 2*time.Hour), NoSlot: true},
			{Name: "c is short", Run: run("c is short", time.Second)},
		} {
			job.Schedule = "@every 10h"
			if err := s.Add(job); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		time.Sleep(15 * time.Hour)
		cancel()
		<-done
		want := map[string]time.Duration{"a waits": 11 * time.Hour, "b has no slot": 10 * time.Hour, "c is short": 10 * time.Hour}
		if !maps.Equal(ran, want) || after != 1 {
			t.Errorf("ran at %v with %d calls after, want %v and 1", ran, after, want)
		}
	})
}

// A job with a first run time runs then, once, and on its schedule after it. A time
// of the schedule that is no later takes its place.
func TestJobFirst(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	nine := time.Date(2026, 7, 2, 9, 0, 0, 0, ny)
	leapDay := time.Date(2096, 3, 1, 9, 0, 0, 0, ny) // February 29 is eight years away then
	for _, tc := range []struct {
		name, expr string
		start      time.Time
		hours      time.Duration
		want       []string
	}{
		{"before the next time", "0 3 * * *", nine, 48, []string{"02 09:10", "03 03:00", "04 03:00"}},
		{"the next time is sooner", "5 9 * * *", nine, 25, []string{"02 09:05", "03 09:05"}},
		{"at the same moment", "10 9 * * *", nine, 25, []string{"02 09:10", "03 09:10"}},
		{"a minute before the next time", "11 9 * * *", nine, 25, []string{"02 09:10", "02 09:11", "03 09:11"}},
		{"counts elapsed time", "@every 6h", nine, 13, []string{"02 09:10", "02 15:10", "02 21:10"}},
		{"with a time zone", "CRON_TZ=UTC 0 14 * * *", nine, 25, []string{"02 09:10", "02 10:00", "03 10:00"}},
		{"the schedule has no next time", "0 3 29 2 *", leapDay, 48, []string{"01 09:10"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dropped []string
				s, err := New(Config{Logger: slog.New(&countLines{}), OnDrop: func(j Job) { dropped = append(dropped, j.Name) }})
				if err != nil {
					t.Fatal(err)
				}
				clock := newBubbleClock(tc.start)
				s.SetClock(clock.now)
				var got []string
				if err := s.Add(Job{Name: "app", Schedule: tc.expr, First: tc.start.Add(10 * time.Minute),
					Run: func(context.Context) { got = append(got, clock.now().Format("02 15:04")) }}); err != nil {
					t.Fatal(err)
				}
				stop := startRun(s)
				time.Sleep(tc.hours * time.Hour)
				synctest.Wait()
				stop()
				if !slices.Equal(got, tc.want) {
					t.Errorf("the job ran at %v, want %v", got, tc.want)
				}
				if ended := tc.start == leapDay; (len(dropped) == 1) != ended {
					t.Errorf("told that these jobs have ended: %v, want that to be %v", dropped, ended)
				}
			})
		})
	}
}

// TestSlotBeforeTheFirstPass adds a job and lets time go by before the scheduler gets
// to it, as when the daemon registers many services on a slow disk. A slot that passes
// then still runs. So does one of a job that is added later, and one of a clock that
// was set right in between.
func TestSlotBeforeTheFirstPass(t *testing.T) {
	start := time.Date(2026, 7, 2, 2, 59, 50, 0, time.UTC)
	for _, tc := range []struct {
		name, expr string
		running    bool          // whether Run was there before the job
		step       time.Duration // how far the clock is set in between
		hours      time.Duration
		want       []string
	}{
		{"a cron slot", "0 3 * * *", false, 0, 25, []string{"02 03:00:05", "03 03:00:00"}},
		{"elapsed time that is not over", "@every 1h", false, 0, 2, []string{"02 03:59:50", "02 04:59:50"}},
		{"elapsed time that is over", "@every 10s", false, 0, 0, []string{"02 03:00:05"}},
		{"added while it runs", "0 3 * * *", true, 0, 25, []string{"02 03:00:00", "03 03:00:00"}},
		{"elapsed time, added while it runs", "@every 1h", true, 0, 2, []string{"02 03:59:50", "02 04:59:50"}},
		{"the clock was a month ahead", "0 3 * * *", false, -30 * 24 * time.Hour, 25, []string{"03 03:00:00"}},
		{"the clock was a month ahead, added while it runs", "0 3 * * *", true, -30 * 24 * time.Hour, 24, []string{"02 03:00:00", "03 03:00:00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := New(Config{Logger: slog.New(&countLines{})})
				if err != nil {
					t.Fatal(err)
				}
				clock := newBubbleClock(start)
				s.SetClock(clock.now)
				var stop func() bool
				if tc.running {
					stop = startRun(s)
					synctest.Wait()
				}
				var got []string
				if err := s.Add(Job{Name: "app", Schedule: tc.expr, Run: func(context.Context) { got = append(got, clock.now().Format("02 15:04:05")) }}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(15 * time.Second)
				clock.step.Store(int64(tc.step))
				if !tc.running {
					stop = startRun(s)
				}
				time.Sleep(tc.hours * time.Hour)
				synctest.Wait()
				stop()
				if !slices.Equal(got, tc.want) {
					t.Errorf("the job ran at %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// Next gives, for any time and in any zone it is written in, the time at which the
// job would come due if it were added then.
func TestNextIsWhatTheJobGets(t *testing.T) {
	for _, zone := range []string{"UTC", "America/New_York", "Europe/Berlin", "Asia/Kolkata"} {
		loc := mustZone(t, zone)
		var from []time.Time
		for _, day := range []time.Time{ // around both clock changes, a leap day, and with no February 29 near
			time.Date(2026, 3, 7, 20, 0, 0, 0, loc), time.Date(2026, 3, 28, 20, 0, 0, 0, loc), time.Date(2026, 10, 24, 20, 0, 0, 0, loc),
			time.Date(2026, 10, 31, 20, 0, 0, 0, loc), time.Date(2028, 2, 28, 20, 0, 0, 0, loc), time.Date(2096, 3, 1, 0, 0, 0, 0, loc),
		} {
			for n := range 40 {
				from = append(from, day.Add(time.Duration(n)*17*time.Minute+time.Duration(n)*time.Second))
			}
		}
		for _, splay := range []bool{true, false} {
			now := from[0]
			s, err := New(Config{Splay: &splay, Logger: slog.New(&countLines{})})
			if err != nil {
				t.Fatal(err)
			}
			s.SetClock(func() time.Time { return now })
			for _, job := range []Job{
				{Name: "app", Schedule: "0 3 * * *"}, {Name: "app", Schedule: "30 2 * * *"}, {Name: "app", Schedule: "30 1 * * *"},
				{Name: "app", Schedule: "CRON_TZ=Asia/Tokyo 0 3 * * *"}, {Name: "app", Schedule: "0 3 29 2 *"}, {Name: "app", Schedule: "@every 7h"},
				{Name: "app", Schedule: "@hourly"}, {Name: "app", Schedule: "@daily"}, {Name: "app", Schedule: "@weekly"},
				{Name: "app", Schedule: "@monthly"}, {Name: "app", Schedule: "@daily", Covers: "other"},
			} {
				for _, now = range from {
					s.lastPass = time.Time{} // no step of the clock
					if err := s.Add(job); err != nil {
						t.Fatal(err)
					}
					want, _ := s.collectDue()
					got, err := s.Next(job, now.UTC())
					if err != nil || !got.Equal(want) {
						t.Fatalf("%s, splay %v, %+v after %v: %v, %v, want %v", zone, splay, job, now, got, err, want)
					}
				}
			}
		}
	}
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Next(Job{Name: "app", Schedule: "0 3 31 4 *"}, time.Now()); !errors.Is(err, ErrNeverFires) {
		t.Errorf("a schedule that matches no date gives %v, want ErrNeverFires", err)
	}
}
