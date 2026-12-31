// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package schedule

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"
)

// Default splay window, per the label grammar's Fork 6, applied when a
// Config leaves WindowStart/WindowEnd empty.
const (
	defaultWindowStart = "01:00"
	defaultWindowEnd   = "05:00"
)

// maxWait is the longest Run sleeps before it reads the clock again. A timer
// counts elapsed time, so without this limit a clock corrected during a long
// sleep would go unseen until the old next firing.
const maxWait = time.Minute

// clockBackTolerance is how far the clock may move back between two passes
// before pending firings are computed again.
const clockBackTolerance = time.Minute

// Job is one scheduled unit of work: a named backup run on a schedule
// expression.
type Job struct {
	// Name identifies the job and seeds the deterministic splay for period
	// alias schedules. It must be stable across restarts (the service name,
	// per the grammar's convention) or the job's splay slot moves.
	Name string

	// Schedule is a 5-field cron expression, "@every <dur>", or one of the
	// splayed period aliases: @hourly, @daily, @weekly, @monthly.
	Schedule string

	// First, when set, is when the job runs for the first time, unless Schedule
	// has a time that is no later. Schedule goes on from there.
	First time.Time

	// Run performs the job's work. It receives the Scheduler's Run context,
	// cancelled when the scheduler is shutting down.
	Run func(ctx context.Context)

	// Covers names another job whose work this one does too. When the two come
	// due together, only this one runs. On a period alias this job gets the
	// other's slot, so that they do come due together.
	Covers string

	// Before, when set, is called before the job takes a worker slot, so a wait
	// in it holds up no other job. The function it returns is called at the end.
	Before func(ctx context.Context) (after func())

	// NoSlot lets the job run beside the others, for one that would keep a slot
	// from them for hours.
	NoSlot bool
}

// Config configures a Scheduler.
type Config struct {
	// WindowStart and WindowEnd bound the splay window for @daily/@weekly/
	// @monthly, as local "HH:MM" clock times. Both default to "01:00" and
	// "05:00" when left empty.
	WindowStart, WindowEnd string

	// Concurrency caps how many jobs run at once. Defaults to 1 (serial),
	// matching the grammar's disk/uplink-protection intent.
	Concurrency int

	// Splay turns the deterministic per-service splay of period aliases
	// (@daily, @hourly, ...) on or off, mirroring config.Config.Splay. A nil
	// Splay defaults to true (splay on), matching the top-level config's own
	// default: only an explicit false actually disables it. Raw cron and
	// "@every <dur>" schedules are never splayed regardless of this setting.
	Splay *bool

	// OnDrop, when set, is told of a job the scheduler has stopped running
	// because its schedule has no next time. It is called with the Scheduler
	// locked, so it must return at once and not call the Scheduler.
	OnDrop func(Job)

	// Logger receives the scheduler's own warnings and errors. Defaults to
	// slog.Default() when nil.
	Logger *slog.Logger
}

// entry is a registered job plus its scheduling state.
type entry struct {
	job      Job
	next     NextFunc
	nextFire time.Time
	running  bool
}

// Scheduler fires each registered Job on its own schedule and dispatches
// due jobs through a bounded worker pool. If a job's previous run is still
// in flight when it comes due again, that firing is skipped and logged
// rather than queued, so a slow backup never piles up a backlog.
//
// A Scheduler is safe for concurrent Add/Remove while Run is executing.
type Scheduler struct {
	window      Window
	concurrency int
	splay       bool

	mu      sync.Mutex
	entries map[string]*entry
	now     func() time.Time
	// lastPass is the wall clock time of the latest collectDue pass or Add.
	lastPass time.Time

	wake chan struct{}
	sem  chan struct{}
	wg   sync.WaitGroup

	onDrop func(Job)
	log    *slog.Logger
}

// New builds a Scheduler from cfg, parsing its splay window once up front.
func New(cfg Config) (*Scheduler, error) {
	start := cfg.WindowStart
	if start == "" {
		start = defaultWindowStart
	}
	end := cfg.WindowEnd
	if end == "" {
		end = defaultWindowEnd
	}
	window, err := ParseWindow(start, end)
	if err != nil {
		return nil, err
	}

	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	splay := true
	if cfg.Splay != nil {
		splay = *cfg.Splay
	}

	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	return &Scheduler{
		window:      window,
		concurrency: concurrency,
		splay:       splay,
		entries:     make(map[string]*entry),
		now:         time.Now,
		wake:        make(chan struct{}, 1),
		sem:         make(chan struct{}, concurrency),
		onDrop:      cfg.OnDrop,
		log:         log,
	}, nil
}

// SetClock overrides the Scheduler's notion of "now". Intended for tests,
// so splay and next-fire logic can be exercised without waiting on the real
// clock; production callers can leave the default time.Now in place. Call
// it before Run, or concurrently with it (it is mutex-protected like
// Add/Remove), keeping in mind Run only reads the clock at points it would
// otherwise call time.Now.
func (s *Scheduler) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// Check reports the error Add would return for a job on expr, without adding
// one.
func (s *Scheduler) Check(expr string) error {
	_, err := Parse("", expr, s.window, s.splay)
	return err
}

// Add registers job, parsing its schedule and computing its first firing
// time from the current time, also before Run: a slot that passes until Run gets
// to the job is overdue then, and not lost. A job whose name already exists is
// replaced, and its prior entry is discarded.
func (s *Scheduler) Add(job Job) error {
	next, err := Parse(cmp.Or(job.Covers, job.Name), job.Schedule, s.window, s.splay)
	if err != nil {
		return fmt.Errorf("schedule: add %q: %w", job.Name, err)
	}

	s.mu.Lock()
	e, now := &entry{job: job, next: next}, s.now()
	s.entries[job.Name] = e
	s.plan(e, now)
	if now.After(s.lastPass) {
		s.lastPass = now.Round(0)
	}
	s.mu.Unlock()

	s.notifyWake()
	return nil
}

// Next returns the first time job's schedule has after the given one, in the zone
// of the Scheduler's clock, or the zero time when it has none. It is what the job
// itself would get, also on a period alias.
func (s *Scheduler) Next(job Job, after time.Time) (time.Time, error) {
	next, err := Parse(cmp.Or(job.Covers, job.Name), job.Schedule, s.window, s.splay)
	if err != nil {
		return time.Time{}, err
	}
	return next(after.In(s.Now().Location())), nil
}

// Remove unregisters the named job. It is a no-op if the name is not
// registered. A run already in flight for that job is not interrupted; it
// simply will not be rescheduled.
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	delete(s.entries, name)
	s.mu.Unlock()
}

// notifyWake interrupts a sleeping Run loop so it re-evaluates schedules
// immediately, e.g. after Add registers a job that is due sooner than
// whatever Run was already sleeping toward.
func (s *Scheduler) notifyWake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run is the scheduler loop: it computes the soonest next firing across all
// registered jobs, sleeps until then (for at most maxWait at a time, or until
// Add or ctx wakes it early), dispatches every job due at that instant, and
// repeats. Dispatch honors Concurrency via a bounded worker pool. Run returns
// once ctx is cancelled, after waiting for any in-flight jobs to finish.
func (s *Scheduler) Run(ctx context.Context) {
	defer s.wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		soonest, ready := s.collectDue()
		for _, e := range ready {
			s.dispatch(ctx, e)
		}
		if len(ready) > 0 {
			continue
		}

		wait := maxWait
		if !soonest.IsZero() {
			wait = max(0, min(wait, soonest.Sub(s.Now())))
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Now returns the Scheduler's current notion of "now".
func (s *Scheduler) Now() time.Time {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	return now()
}

// collectDue advances every entry's next-fire time up to the current
// instant, returning the entries ready to run right now and the soonest
// remaining next-fire time among the rest (zero if none are registered).
//
// An entry whose slot comes due while its previous run is still marked
// running is skipped (logged) rather than dispatched or queued: this is
// the overlap rule that keeps a slow job from piling up a backlog,
// including when the scheduler has fallen behind by more than one period.
//
// An entry that another ready one covers is not returned, see Job.Covers.
//
// When the clock has moved back since the last pass or Add, every entry still waiting
// for a time on the old clock is given its next firing on the new one.
func (s *Scheduler) collectDue() (soonest time.Time, ready []*entry) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	movedBack := now.Before(s.lastPass.Add(-clockBackTolerance))
	if movedBack {
		s.log.Warn("schedule: the clock moved back, computing the next runs again",
			"from", s.lastPass, "to", now)
	}
	// Round drops the monotonic reading time.Now carries. Two times that both
	// have one are compared by it, and it never moves back.
	s.lastPass = now.Round(0)

	for _, e := range s.entries {
		if movedBack {
			// Only ever earlier: an "@every" job counts elapsed time, so its
			// pending firing still stands.
			if next := e.next(now); next.After(now) && next.Before(e.nextFire) {
				e.nextFire = next
			}
		}

		ok := true
		for ok && !e.nextFire.After(now) {
			due := e.nextFire
			ok = s.advance(e, due)
			if !e.running {
				e.running = true
				ready = append(ready, e)
				break
			}
			if ok {
				s.log.Warn("schedule: skipping overlapping run",
					"job", e.job.Name, "scheduled", due)
			}
		}

		if ok && (soonest.IsZero() || e.nextFire.Before(soonest)) {
			soonest = e.nextFire
		}
	}

	covered := make(map[string]bool)
	for _, e := range ready {
		covered[e.job.Covers] = true
	}
	ready = slices.DeleteFunc(ready, func(e *entry) bool {
		if !covered[e.job.Name] {
			return false
		}
		e.running = false
		s.log.Info("schedule: left out, because a job that covers it runs now", "job", e.job.Name)
		return true
	})

	sort.Slice(ready, func(i, j int) bool { return ready[i].job.Name < ready[j].job.Name })
	return soonest, ready
}

// plan sets when e fires for the first time: at Job.First, or at the next time of
// its schedule when that comes no later. A job whose schedule has no next time
// still gets its first run. The caller holds s.mu.
func (s *Scheduler) plan(e *entry, now time.Time) {
	if first, next := e.job.First, e.next(now); !first.IsZero() && (first.Before(next) || !next.After(now)) {
		e.nextFire = first
		return
	}
	s.advance(e, now)
}

// advance moves e to its first firing after from. A schedule that has none is
// removed and logged, and advance returns false: asking it again would give the
// same answer, and a loop on that answer would hold up every other job. The
// caller holds s.mu.
func (s *Scheduler) advance(e *entry, from time.Time) bool {
	next := e.next(from)
	if !next.After(from) {
		s.log.Error("schedule: this schedule has no next run, so the job no longer runs. Change the schedule to bring it back",
			"job", e.job.Name, "schedule", e.job.Schedule, "after", from)
		delete(s.entries, e.job.Name)
		if s.onDrop != nil {
			s.onDrop(e.job)
		}
		return false
	}
	e.nextFire = next
	return true
}

// dispatch runs e's job in a worker goroutine, bounded by the Concurrency
// semaphore unless the job has NoSlot. e.running is already true (set by
// collectDue); dispatch clears it when the job finishes, or immediately if ctx is
// cancelled before a worker slot is acquired.
func (s *Scheduler) dispatch(ctx context.Context, e *entry) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.markDone(e)

		if e.job.Before != nil {
			defer e.job.Before(ctx)()
			if ctx.Err() != nil {
				return
			}
		}
		if !e.job.NoSlot {
			select {
			case s.sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-s.sem }()
		}
		e.job.Run(ctx)
	}()
}

// markDone clears e's running flag so a future firing is not skipped as an
// overlap.
func (s *Scheduler) markDone(e *entry) {
	s.mu.Lock()
	e.running = false
	s.mu.Unlock()
}
