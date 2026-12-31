// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/check"
	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/schedule"
)

// Default global schedules, applied when Config leaves one empty or gives one
// that does not work.
const (
	defaultSchedule      = "@daily"
	defaultPruneSchedule = "@weekly"
	defaultCheckSchedule = "@monthly"
)

// The scheduler job names of the maintenance jobs. The first two seed the splay
// of their schedules, so they stay as they are.
const (
	pruneJob         = "ballast:prune"
	checkJob         = "ballast:check"
	checkReadDataJob = "ballast:check-read-data"
)

// workingSchedules returns a copy of cfg in which the global schedules are ones
// sched accepts. One that is not is replaced by its default, with an alert,
// because the backups that depend on it must go on. The check that reads the data
// is off by default.
func workingSchedules(cfg *config.Config, sched *schedule.Scheduler, log *slog.Logger, notifier sender) *config.Config {
	working := *cfg
	for _, s := range []struct {
		value                       *string
		fallback, key, env, instead string
	}{
		{&working.Schedule, defaultSchedule, "schedule", "BALLAST_SCHEDULE",
			"Services without a working schedule of their own are backed up on"},
		{&working.PruneSchedule, defaultPruneSchedule, "prune_schedule", "BALLAST_PRUNE_SCHEDULE",
			"Prune runs on"},
		{&working.CheckSchedule, defaultCheckSchedule, "check_schedule", "BALLAST_CHECK_SCHEDULE",
			"The integrity check runs on"},
		{&working.CheckReadDataSchedule, "", "check_read_data_schedule", "BALLAST_CHECK_READ_DATA_SCHEDULE",
			"No check reads the backed-up data"},
	} {
		if *s.value == "" {
			*s.value = s.fallback
			continue
		}
		err := sched.Check(*s.value)
		if err == nil {
			continue
		}
		log.Error("daemon: a global schedule does not work, using the default",
			"setting", s.key, "schedule", *s.value, "using", s.fallback, "error", err)
		instead := s.instead
		if s.fallback != "" {
			instead += fmt.Sprintf(" %q", s.fallback)
		}
		notify(log, notifier, courier.LevelError, "Ballast: bad schedule",
			fmt.Sprintf("%s %q %s. %s until it is fixed. Set it with %s in ballast.yml, or with %s.",
				s.key, *s.value, scheduleProblem(err), instead, s.key, s.env))
		*s.value = s.fallback
	}
	return &working
}

// turns has the daemon's own jobs use a repository one at a time. restic lets
// nothing else use one during a prune or a check, so a job that ran into one would
// give up after two minutes.
//
// There are two waits. The check that reads the data can take hours, so the other
// jobs wait for it, and it for them, before they take a worker slot, see use and
// read. No two repositories are read at once. The other jobs wait for each other
// when they have a slot, see alone. If they did so before, one with the repository
// could wait for the slot of one that waits for the repository. As it is, a job
// that has a repository waits for nothing here, so its turn always ends.
type turns struct {
	mu      sync.Mutex
	reading string              // the repository that is read now, "" for none
	jobs    map[string][]string // the other jobs, by their repository
	busy    map[string]string   // the one of them that works at each repository now
	changed chan struct{}       // closed when one of these has ended
}

// everyRepo stands for all repositories, for a job that goes through them.
const everyRepo = "*"

// repoKey names the repository of spec among those of the daemon. The path can be
// written in more than one way.
func repoKey(spec *discovery.BackupSpec) string {
	return spec.Destination + "\x00" + strings.TrimPrefix(path.Clean("/"+spec.RepoPath), "/")
}

// use waits until repo is not being read, and keeps it from being read until done
// is called. job is the one that uses it.
func (t *turns) use(ctx context.Context, job, repo string, log *slog.Logger, notifier sender) (done func()) {
	done, _ = t.wait(ctx, func() bool {
		return t.reading == "" || repo != everyRepo && repo != t.reading
	}, func() func() {
		t.jobs[repo] = append(t.jobs[repo], job)
		return func() {
			i := slices.Index(t.jobs[repo], job)
			if t.jobs[repo] = slices.Delete(t.jobs[repo], i, i+1); len(t.jobs[repo]) == 0 {
				delete(t.jobs, repo)
			}
		}
	}, func() func() bool { return waiting(job, t.reader, log, notifier) })
	return done
}

// read waits until no other job uses repo, and holds back those that come until
// done is called. ok is false when ctx ended first.
func (t *turns) read(ctx context.Context, repo string, log *slog.Logger, notifier sender) (done func(), ok bool) {
	return t.wait(ctx, func() bool {
		return t.reading == "" && len(t.jobs[repo])+len(t.jobs[everyRepo]) == 0
	}, func() func() {
		t.reading = repo
		return func() { t.reading = "" }
	}, func() func() bool {
		return waiting(checkReadDataJob, func() string { return t.users(repo) }, log, notifier)
	})
}

// alone does work once no other job works at repo, and keeps them away meanwhile.
// job is the one that does it, and it has its worker slot. When ctx has ended,
// work is not done.
func (t *turns) alone(ctx context.Context, job, repo string, log *slog.Logger, notifier sender, work func()) {
	done, _ := t.wait(ctx, func() bool {
		return t.busy[repo] == ""
	}, func() func() {
		t.busy[repo] = job
		return func() { delete(t.busy, repo) }
	}, func() func() bool {
		return waiting(job, func() string { return t.worker(repo) }, log, notifier)
	})
	defer done()
	if ctx.Err() == nil { // the turn can come with the stop
		work()
	}
}

// worker says for an alert which job works at repo.
func (t *turns) worker(repo string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.busy[repo] == "" {
		return "another job" // it has just ended
	}
	return inSentence(t.busy[repo])
}

// reader says for an alert what a job that uses a repository waits for.
func (t *turns) reader() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	job := inSentence(checkReadDataJob)
	if t.reading == "" {
		return job
	}
	return job + ", which is at the repository " + strings.Replace(t.reading, "\x00", ":", 1)
}

// users says for an alert what a read of repo waits for.
func (t *turns) users(repo string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var jobs []string
	for _, job := range slices.Concat(t.jobs[repo], t.jobs[everyRepo]) {
		if name := inSentence(job); !slices.Contains(jobs, name) {
			jobs = append(jobs, name)
		}
	}
	return strings.Join(jobs, " and ")
}

// inSentence is describeJob for the middle of a sentence.
func inSentence(job string) string { return "t" + strings.TrimPrefix(describeJob(job), "T") }

// wait waits until free, and then calls take at once and what take returned when
// done is called. All of them are called with t locked. waiting is called once if
// it has to wait, and what it returned when the wait is over.
func (t *turns) wait(ctx context.Context, free func() bool, take func() func(), waiting func() (over func() bool)) (done func(), ok bool) {
	for waits := false; ; waits = true {
		t.mu.Lock()
		if free() {
			giveBack := take()
			t.mu.Unlock()
			return func() {
				t.mu.Lock()
				defer t.mu.Unlock()
				giveBack()
				close(t.changed)
				t.changed = make(chan struct{})
			}, true
		}
		changed := t.changed
		t.mu.Unlock()

		if !waits {
			defer waiting()()
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return func() {}, false
		}
	}
}

// waitAlert is how long a job waits for its turn at a repository before an alert
// says so. What it waits for may never end, and then nothing else tells of the
// backups that are left out.
const waitAlert = 24 * time.Hour

// waiting logs that job waits for its turn, and raises one alert when it still does
// after waitAlert. blocker says what it waits for. The wait ends with over.
func waiting(job string, blocker func() string, log *slog.Logger, notifier sender) (over func() bool) {
	log.Info("daemon: a job waits for its turn at a repository", "job", job, "for", blocker())
	return time.AfterFunc(waitAlert, func() {
		what := blocker()
		log.Error("daemon: a job has waited for a day", "job", job, "for", what)
		notify(log, notifier, courier.LevelError, "Ballast: a job has waited for a day",
			fmt.Sprintf("%s has waited for a day for %s. It goes on when that has ended, and no other run of it starts before. If that hangs, as when a storage does not answer, restart ballast. A backup that was missed is then made up for, unless its service has ballast.stop, and the other jobs run at their next scheduled time.",
				describeJob(job), what))
	}).Stop
}

// before is the Before of a scheduler job that uses repo: it waits while the
// check that reads the data is at it.
func (r *registry) before(job, repo string, log *slog.Logger, notifier sender) func(ctx context.Context) func() {
	return func(ctx context.Context) func() {
		return r.turns.use(ctx, job, repo, log, notifier)
	}
}

// scheduleMaintenance registers the global maintenance jobs: prune, check, and
// the check that reads the data when it has a schedule. Each goes through the
// distinct repositories of every currently known service (deduplicated by
// destination+repo path, since several services can never share a repo path
// within one destination, but the same distination/path pair should still only be
// pruned or checked once per tick) and runs the corresponding engine operation on
// each, when no other job of the daemon works at it. Once ctx ends they start on no
// further repository, and what ctx itself cut short is no alert.
//
// The check that reads the data covers the other one. It takes no worker slot,
// because it can take hours, and the backups of all other services go on
// meanwhile.
func scheduleMaintenance(sched *schedule.Scheduler, reg *registry, deps orchestrator.Deps, log *slog.Logger, notifier sender) {
	if err := sched.Add(schedule.Job{
		Name:     pruneJob,
		Schedule: deps.Config.PruneSchedule,
		Before:   reg.before(pruneJob, everyRepo, log, notifier),
		Run: func(ctx context.Context) {
			runMaintenance(ctx, "prune", reg, deps, log, notifier, deps.Engine.Prune)
		},
	}); err != nil {
		log.Error("daemon: schedule prune failed", "error", err)
	}

	if err := sched.Add(schedule.Job{
		Name:     checkJob,
		Schedule: deps.Config.CheckSchedule,
		Before:   reg.before(checkJob, everyRepo, log, notifier),
		Run: func(ctx context.Context) {
			runCheckMaintenance(ctx, reg, deps, log, notifier, false)
		},
	}); err != nil {
		log.Error("daemon: schedule check failed", "error", err)
	}

	if deps.Config.CheckReadDataSchedule == "" {
		return
	}
	if err := sched.Add(schedule.Job{
		Name:     checkReadDataJob,
		Schedule: deps.Config.CheckReadDataSchedule,
		Covers:   checkJob,
		NoSlot:   true,
		Run: func(ctx context.Context) {
			runCheckMaintenance(ctx, reg, deps, log, notifier, true)
		},
	}); err != nil {
		log.Error("daemon: schedule check that reads the data failed", "error", err)
	}
}

// runCheckMaintenance runs an integrity check against every distinct
// (destination, repo path) pair among reg's currently known services, one after
// the other, and writes a ballast.check.v1 record for each. readData selects the
// method, which the record names: the cheap structural check, or the one that
// reads all of the data. Neither is a restore test. Each waits for its turn at a
// repository, see turns. The check itself always runs; only the
// evidence write is gated on a state dir and a stable host identity being
// available.
func runCheckMaintenance(ctx context.Context, reg *registry, deps orchestrator.Deps, log *slog.Logger, notifier sender, readData bool) {
	seen := make(map[string]bool)

	for _, spec := range reg.specs() {
		if ctx.Err() != nil {
			return
		}
		key := repoKey(spec)
		if seen[key] {
			continue
		}
		seen[key] = true
		if !readData {
			reg.turns.alone(ctx, checkJob, key, log, notifier, func() {
				runCheckOne(ctx, reg, spec, deps, log, notifier, false)
			})
			continue
		}
		done, ok := reg.turns.read(ctx, key, log, notifier)
		if !ok {
			return
		}
		runCheckOne(ctx, reg, spec, deps, log, notifier, true)
		done()
	}
}

// runCheckOne builds spec's repo, runs one integrity check, logs the outcome, and
// writes the record. Anything but a pass is an Error notification with the reason
// of the record. A check that the daemon's own stop cut off sends none, since its
// outcome says nothing about the repository, and neither does one before the first
// backup, see noBackupYet.
func runCheckOne(ctx context.Context, reg *registry, spec *discovery.BackupSpec, deps orchestrator.Deps, log *slog.Logger, notifier sender, readData bool) {
	repo, err := orchestrator.BuildRepo(spec, deps.Config, deps.Resolver)
	if err != nil {
		log.Error("daemon: maintenance failed", "action", "check", "service", spec.Service, "error", err)
		notify(log, notifier, courier.LevelError, "Ballast: integrity check did not run",
			fmt.Sprintf("Scheduled check of %s did not run: %v", spec.Service, err))
		return
	}

	runtimeName := deps.Config.Runtime
	if runtimeName == "" {
		runtimeName = "docker"
	}

	eng := &listener{Engine: deps.Engine, service: spec.Service}
	c := check.Run(ctx, eng, repo, check.Params{
		Spec:        spec,
		HostID:      deps.HostID,
		RuntimeName: runtimeName,
		Version:     deps.Version,
		Trigger:     "schedule",
		ReadData:    readData,
	})

	// A non-pass does not stop the sweep over the other repositories.
	if c.Result == "pass" {
		log.Info("daemon: maintenance completed", "action", "check", "service", spec.Service, "method", c.Method)
	} else if !eng.nothing || !reg.noBackupYet(deps, log, "check", spec, false) {
		log.Error("daemon: maintenance failed", "action", "check", "service", spec.Service, "method", c.Method, "result", c.Result, "error", *c.Reason)
		title := "Ballast: integrity check did not finish"
		if c.Result == "fail" {
			title = "Ballast: integrity check failed"
		}
		if ctx.Err() == nil || *c.ReasonCode != "cancelled" {
			notify(log, notifier, courier.LevelError, title,
				fmt.Sprintf("Scheduled check of %s: %s (%s): %s", spec.Service, c.Result, *c.ReasonCode, *c.Reason))
		}
	}

	// Write the evidence when a state dir and a stable host identity are both
	// available (the same gate the run and verify records use). A failed write
	// only warns: an integrity check's evidence must never take the maintenance
	// sweep down.
	if deps.StateDir == "" || deps.HostID == "" {
		return
	}
	if _, werr := record.WriteCheck(deps.StateDir, c); werr != nil {
		log.Warn("daemon: write check record failed", "service", spec.Service, "check_id", c.CheckID, "error", werr)
	}
}

// listener is the engine for a check or a restore test, whose records do not say all
// that noBackupYet has to know. It notes what restic found for service.
type listener struct {
	engine.Engine
	service string
	nothing bool // there is no repository, or no snapshot of service in it
	others  bool // there are snapshots of other services
}

// Version is optional for an engine, so embedding one does not pass it on.
func (l *listener) Version(context.Context) string { return engine.VersionOf(l.Engine) }

func (l *listener) Check(ctx context.Context, repo engine.Repo, readData bool) error {
	err := l.Engine.Check(ctx, repo, readData)
	l.nothing = errors.Is(err, engine.ErrNoRepository)
	return err
}

func (l *listener) Snapshots(ctx context.Context, repo engine.Repo) ([]engine.Snapshot, error) {
	snaps, err := l.Engine.Snapshots(ctx, repo)
	own, others := engine.SavedFor(snaps, l.service)
	l.nothing = errors.Is(err, engine.ErrNoRepository) || err == nil && len(own) == 0
	l.others = len(others) > 0
	return snaps, err
}

// noBackupYet reports whether action found nothing at the repository of spec only
// because the first backup is still to come, and logs that. It is asked after the
// failure and not before the job: a server that has lost its state_dir still has a
// repository to look after.
//
// A good run on record says that there was a backup, so what is missing now is lost.
// When the repository is missing or empty, one of any service that uses it does. When
// it holds others, the snapshots of other services, only one of the service itself
// does. Without a state_dir, or with a record that cannot be read, nobody knows, and
// the answer is no.
func (r *registry) noBackupYet(deps orchestrator.Deps, log *slog.Logger, action string, spec *discovery.BackupSpec, others bool) bool {
	if deps.StateDir == "" {
		return false
	}
	services := []string{spec.Service}
	for _, s := range r.specs() {
		if !others && repoKey(s) == repoKey(spec) {
			services = append(services, s.Service)
		}
	}
	for _, service := range services {
		good, err := record.CountSuccessfulRuns(deps.StateDir, service)
		_, unread := record.RunsOf(deps.StateDir, service, deps.HostID)
		if good > 0 || err != nil || unread > 0 {
			return false
		}
	}
	log.Info("daemon: there is no backup yet", "action", action, "service", spec.Service)
	return true
}

// runMaintenance runs do against every distinct (destination, repo path)
// pair among reg's currently known services.
func runMaintenance(ctx context.Context, action string, reg *registry, deps orchestrator.Deps, log *slog.Logger, notifier sender, do func(ctx context.Context, repo engine.Repo) error) {
	seen := make(map[string]bool)

	for _, spec := range reg.specs() {
		if ctx.Err() != nil {
			return
		}
		key := repoKey(spec)
		if seen[key] {
			continue
		}
		seen[key] = true

		reg.turns.alone(ctx, pruneJob, key, log, notifier, func() {
			if err := runMaintenanceOne(ctx, action, spec, deps, log, do); err != nil {
				if errors.Is(err, engine.ErrNoRepository) && reg.noBackupYet(deps, log, action, spec, false) {
					return
				}
				log.Error("daemon: maintenance failed", "action", action, "service", spec.Service, "error", err)
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return
				}
				notify(log, notifier, courier.LevelError, "Ballast: maintenance failed",
					fmt.Sprintf("scheduled %s for %s failed: %v", action, spec.Service, err))
			} else {
				log.Info("daemon: maintenance completed", "action", action, "service", spec.Service)
			}
		})
	}
}

// runMaintenanceOne builds spec's repo and runs do against it once.
func runMaintenanceOne(ctx context.Context, action string, spec *discovery.BackupSpec, deps orchestrator.Deps, log *slog.Logger, do func(ctx context.Context, repo engine.Repo) error) error {
	repo, err := orchestrator.BuildRepo(spec, deps.Config, deps.Resolver)
	if err != nil {
		return err
	}
	return do(ctx, repo)
}
