// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/schedule"
)

// registry tracks every service Ballast currently knows how to back up: its
// resolved spec, keyed by service name, and the reverse map from container
// ID to service name that lifecycle events (which carry only an ID) need to
// look a service back up. It is the "map service->spec under a mutex" the
// daemon watch loop and the initial discovery pass both drive.
type registry struct {
	mu          sync.Mutex
	byService   map[string]*discovery.BackupSpec
	byContainer map[string]string

	// said holds, for each container, the alerts that are out about it, so that
	// they come once for each start of the daemon, however often it starts.
	said map[string]map[string]bool

	// wants holds, for each container that does not have its service name because
	// another one has it, that name.
	wants map[string]string

	// held counts, for each container, the running backups that may have
	// stopped it (ballast.stop). No other container takes its name meanwhile.
	held map[string]int

	// saving holds the services whose backup runs now or waits for its turn at the
	// repository, each with that repository.
	saving map[string]bool

	// coming counts the backups that have come due and not ended, by service and
	// repository like saving. It has those that wait for a worker slot too.
	coming map[string]int

	// told holds, for each service with ballast.stop, when an alert last said that a
	// backup of it was missed. It goes by the service and not by the container, so a
	// container that is made anew does not bring the same alert again.
	told map[string]time.Time

	// released gets a value when the containers have to be listed: when the last
	// such backup of a container ends, since a die that came before was not acted
	// on, and after a backup of a container that is down, which can be gone
	// without an event that said so.
	released chan struct{}

	// down holds the containers that were not running when last looked at.
	down map[string]bool

	turns turns
}

func newRegistry() *registry {
	return &registry{
		byService:   make(map[string]*discovery.BackupSpec),
		byContainer: make(map[string]string),
		said:        make(map[string]map[string]bool),
		wants:       make(map[string]string),
		held:        make(map[string]int),
		saving:      make(map[string]bool),
		coming:      make(map[string]int),
		told:        make(map[string]time.Time),
		released:    make(chan struct{}, 1),
		down:        make(map[string]bool),
		turns:       turns{jobs: make(map[string][]string), busy: make(map[string]string), changed: make(chan struct{})},
	}
}

// owns reports whether containerID is registered for its service.
func (r *registry) owns(containerID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.byContainer[containerID]
	return ok
}

// holder returns the container that is registered for service, or "".
func (r *registry) holder(service string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if spec, ok := r.byService[service]; ok {
		return spec.ContainerID
	}
	return ""
}

// specOf returns the spec containerID is registered with, or nil.
func (r *registry) specOf(containerID string) *discovery.BackupSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byService[r.byContainer[containerID]]
}

// replace swaps in spec for the one its service has. The jobs of the service
// read it at their next run, and their schedules keep their count.
func (r *registry) replace(spec *discovery.BackupSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byService[spec.Service] = spec
}

// containers returns the ID of every container something is kept about, the
// registered ones and the ones that were only told of.
func (r *registry) containers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	known := maps.Clone(r.said)
	for id := range r.byContainer {
		known[id] = nil
	}
	return slices.Collect(maps.Keys(known))
}

// firstTime reports whether this is the first time what is said about
// containerID since the daemon started.
func (r *registry) firstTime(containerID, what string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.said[containerID][what] {
		return false
	}
	if r.said[containerID] == nil {
		r.said[containerID] = make(map[string]bool)
	}
	r.said[containerID][what] = true
	return true
}

// refusedFor and tookFrom are what firstTime is asked about a container that is
// refused because holder has its name, and about one that takes it from holder.
func refusedFor(holder string) string { return "refused for " + holder }
func tookFrom(holder string) string   { return "took from " + holder }

// refused returns the containers that want the name service and do not have it.
func (r *registry) refused(service string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id, name := range r.wants {
		if name == service {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// hold marks containerID as stopped by a running backup until release is
// called.
func (r *registry) hold(containerID string) (release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held[containerID]++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.held[containerID]--; r.held[containerID] == 0 {
			delete(r.held, containerID)
			r.look()
		}
	}
}

// look asks the watch to list the containers.
func (r *registry) look() {
	select {
	case r.released <- struct{}{}:
	default: // the watch has yet to take the one before, which is enough
	}
}

// setRunning records whether containerID is running, and reports whether it was
// until now and is not any more. One that a backup has stopped counts as running.
func (r *registry) setRunning(containerID string, running bool) (stopped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if running || r.held[containerID] > 0 {
		delete(r.down, containerID)
		return false
	}
	stopped = !r.down[containerID]
	r.down[containerID] = true
	return stopped
}

func (r *registry) isDown(containerID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.down[containerID]
}

func (r *registry) isHeld(containerID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held[containerID] > 0
}

// specs returns a snapshot of every currently registered spec.
func (r *registry) specs() []*discovery.BackupSpec {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*discovery.BackupSpec, 0, len(r.byService))
	for _, spec := range r.byService {
		out = append(out, spec)
	}
	return out
}

// current returns the spec of spec's service as it is now. The container can have
// been made anew while a job waited for its turn at the repository or for a worker
// slot. A service that is gone, or is in another repository now, keeps spec.
func (r *registry) current(spec *discovery.BackupSpec) *discovery.BackupSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now, ok := r.byService[spec.Service]; ok && repoKey(now) == repoKey(spec) {
		return now
	}
	return spec
}

// backupKey names the backups of spec's service to its repository.
func backupKey(spec *discovery.BackupSpec) string { return spec.Service + "\x00" + repoKey(spec) }

// beforeBackup is before for the backup of spec, and counts it as coming until it
// has ended.
func (r *registry) beforeBackup(spec *discovery.BackupSpec, log *slog.Logger, notifier sender) func(ctx context.Context) func() {
	key, before := backupKey(spec), r.before(spec.Service, repoKey(spec), log, notifier)
	count := func(n int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.coming[key] += n; r.coming[key] == 0 {
			delete(r.coming, key)
		}
	}
	return func(ctx context.Context) func() {
		count(1)
		after := before(ctx)
		return func() {
			after()
			count(-1)
		}
	}
}

// catchUpAfter is how long after its registration a service is backed up for a slot
// that was missed. After a reboot a database has to be up before it is dumped, and
// a ballast that is killed again and again in a backup does not try in a tight loop.
const catchUpAfter = 10 * time.Minute

// lastRun returns when the newest run on record of spec's service began, however it
// ended and whatever repository it went to, or the zero time when none is known.
// useless counts the records that do not say: one that cannot be read, and one with a
// time that is still to come, from a clock that was wrong.
func lastRun(deps orchestrator.Deps, spec *discovery.BackupSpec, now time.Time) (last time.Time, useless int) {
	runs, useless := record.RunsOf(deps.StateDir, spec.Service, deps.HostID)
	for _, run := range runs {
		at, err := time.Parse(time.RFC3339, run.StartedAt)
		if err != nil || at.After(now) {
			useless++
		} else if at.After(last) {
			last = at
		}
	}
	return last, useless
}

// slotSince returns the first slot of job after last, or the zero time when that has
// not passed at now.
func slotSince(sched *schedule.Scheduler, job schedule.Job, last, now time.Time) time.Time {
	slot, err := sched.Next(job, last)
	if err != nil || slot.After(now) {
		return time.Time{}
	}
	return slot
}

// catchUp looks for a slot of job that has passed since the last run of spec's
// service, because ballast or the container was not there. A service without a run on
// record counts from when ballast first saw it, so that one on a machine that is off at
// each slot gets a first backup too. catchUp returns when the job runs first, and the
// slot that this run makes up for. That is the zero time when nothing was missed, the
// next regular slot comes no later, or the service has ballast.stop. That one would be
// stopped at an hour nobody chose, so an alert says what was missed.
//
// The next regular slot counts from before the records are read, which can take a
// while on a slow disk. One that passes meanwhile is then overdue and not lost.
//
// A backup that has come due and waits, or runs, is not a missed one. It saves the
// container that is registered now, see current.
func (r *registry) catchUp(sched *schedule.Scheduler, deps orchestrator.Deps, spec *discovery.BackupSpec, job schedule.Job, log *slog.Logger, notifier sender) (first, makesUpFor time.Time) {
	now := sched.Now()
	next, _ := sched.Next(job, now) // Add returns the error
	last, useless := lastRun(deps, spec, now)
	if last.IsZero() {
		if deps.StateDir == "" {
			return next, time.Time{}
		}
		if useless > 0 {
			log.Warn("daemon: no run record says when the service was last backed up, so a missed backup counts from when ballast first noticed that", "service", spec.Service, "records", useless)
		}
		var err error
		if last, err = record.FirstSeen(deps.StateDir, spec.Service, now); err != nil {
			log.Warn("daemon: ballast cannot keep when it first saw the service, so a backup missed before the first one is not seen", "service", spec.Service, "error", err)
			return next, time.Time{}
		}
	}
	r.mu.Lock()
	coming := r.coming[backupKey(spec)] > 0
	if spec.Stop && r.told[spec.Service].After(last) {
		last = r.told[spec.Service]
	}
	r.mu.Unlock()
	missed := slotSince(sched, job, last, now)
	if coming || missed.IsZero() {
		return next, time.Time{}
	}
	if spec.Stop {
		r.tellMissed(sched, spec, job, missed, log, notifier)
		return next, time.Time{}
	}
	at := now.Add(catchUpAfter)
	regular := !next.IsZero() && !next.After(at)
	if regular {
		at = next
	}
	log.Warn("daemon: a backup was missed, it is made up for", "service", spec.Service, "missed", missed, "runs_at", at)
	if regular {
		return at, time.Time{}
	}
	return at, missed
}

// stillMissed looks at the records again when a backup that makes up for missed starts,
// and reports whether it has work to do. It can have waited for hours, in which
// another run has saved the service, or its container was made anew with ballast.stop.
func (r *registry) stillMissed(sched *schedule.Scheduler, deps orchestrator.Deps, spec *discovery.BackupSpec, job schedule.Job, missed time.Time, log *slog.Logger, notifier sender) bool {
	now := sched.Now()
	if last, _ := lastRun(deps, spec, now); !last.IsZero() {
		if missed = slotSince(sched, job, last, now); missed.IsZero() {
			log.Info("daemon: the missed backup is not needed any more, the service has been backed up since", "service", spec.Service, "last", last)
			return false
		}
	}
	if spec.Stop {
		r.tellMissed(sched, spec, job, missed, log, notifier)
		return false
	}
	return true
}

// tellMissed says that the backup due at missed did not run and is not made up for.
func (r *registry) tellMissed(sched *schedule.Scheduler, spec *discovery.BackupSpec, job schedule.Job, missed time.Time, log *slog.Logger, notifier sender) {
	now := sched.Now()
	next, _ := sched.Next(job, now)
	r.mu.Lock()
	r.told[spec.Service] = now
	r.mu.Unlock()
	log.Warn("daemon: a backup was missed, and ballast.stop keeps it from being made up for", "service", spec.Service, "missed", missed, "next", next)
	body := fmt.Sprintf("The backup of %s due at %s did not run, because ballast or the container was not there. It is not made up for, because it would stop the container outside its schedule.",
		spec.Service, missed.Format(alertTime))
	if !next.IsZero() {
		body += fmt.Sprintf(" The next one is at %s.", next.Format(alertTime))
	}
	notify(log, unlessMuted(spec, notifier), courier.LevelWarning, "Ballast: a backup was missed", body)
}

// alertTime is how an alert writes a time.
const alertTime = "2006-01-02 15:04 MST"

// begin marks the service of spec as being backed up to its repository until end is
// called. ok is false when it is already: the job of a container that was made anew
// can come while the one of the old container waits. That one saves the new
// container then, see current, so a second backup right after it adds nothing. A new
// container in another repository is not saved by the old job, so it does not count.
func (r *registry) begin(spec *discovery.BackupSpec) (end func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := backupKey(spec)
	if r.saving[key] {
		return nil, false
	}
	r.saving[key] = true
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.saving, key)
	}, true
}

// unlessMuted is to, or nothing when the service has ballast.notify.suppress.
func unlessMuted(spec *discovery.BackupSpec, to sender) sender {
	if spec.NotifySuppress {
		return nil
	}
	return to
}

// register adds or replaces spec's scheduled job. One rule says which container has
// a service name: the one that has it keeps it, except that a running container takes
// it from a stopped one. So a name that is free goes to a running container first, and
// to a stopped one only when no running one wants it.
//
// A container that is refused its name is a duplicate. An alert says so, and offerName
// looks at it again when the name is free. A running one meets a stopped one as when a
// leftover is listed first, a host is still starting its containers when the daemon
// lists them, or a container did not come up again after its backup.
//
// A schedule label that does not work never costs the service its backup: it
// runs on the global schedule instead, and an alert says so. A slot that has passed
// without a backup is made up for, see catchUp.
func (r *registry) register(sched *schedule.Scheduler, deps orchestrator.Deps, spec *discovery.BackupSpec, log *slog.Logger, notifier sender) {
	r.mu.Lock()
	if existing, ok := r.byService[spec.Service]; ok && existing.ContainerID != spec.ContainerID && r.down[existing.ContainerID] && !r.down[spec.ContainerID] {
		r.mu.Unlock()
		r.giveUp(sched, existing.ContainerID)
		log.Error("daemon: duplicate service name, the running container takes it from the stopped one",
			"service", spec.Service, "container", spec.ContainerID, "stopped_container", existing.ContainerID)
		if r.firstTime(spec.ContainerID, tookFrom(existing.ContainerID)) {
			notify(log, notifier, courier.LevelError, "Ballast: duplicate service name",
				fmt.Sprintf("Two containers have the service name %q. The running one, %s, is backed up now. The stopped one, %s, is no longer backed up. Set ballast.name on one of them.",
					spec.Service, spec.ContainerName, existing.ContainerName))
		}
		r.mu.Lock()
		r.wants[existing.ContainerID] = spec.Service
	}
	if existing, ok := r.byService[spec.Service]; ok && existing.ContainerID != spec.ContainerID {
		r.wants[spec.ContainerID] = spec.Service
		r.mu.Unlock()
		if !r.firstTime(spec.ContainerID, refusedFor(existing.ContainerID)) {
			return
		}
		log.Error("daemon: duplicate service name, skipping",
			"service", spec.Service, "container", spec.ContainerID, "existing_container", existing.ContainerID)
		notify(log, notifier, courier.LevelError, "Ballast: duplicate service name",
			fmt.Sprintf("Container %s is not backed up, because container %s already has the service name %q. Set ballast.name on one of them.",
				spec.ContainerName, existing.ContainerName, spec.Service))
		return
	}
	r.byService[spec.Service] = spec
	r.byContainer[spec.ContainerID] = spec.Service
	delete(r.wants, spec.ContainerID)
	r.mu.Unlock()

	job := schedule.Job{
		Name:     spec.Service,
		Schedule: cmp.Or(spec.Schedule, deps.Config.Schedule),
		Before:   r.beforeBackup(spec, log, unlessMuted(spec, notifier)),
	}
	var missed time.Time // the slot that the next run makes up for
	job.Run = func(ctx context.Context) {
		makesUpFor := missed
		missed = time.Time{}
		end, ok := r.begin(spec)
		if !ok {
			log.Warn("daemon: a backup is left out, because another one of the service runs now or waits for its turn", "service", spec.Service)
			return
		}
		defer end()
		r.turns.alone(ctx, spec.Service, repoKey(spec), log, unlessMuted(spec, notifier), func() {
			// All that depends on the container comes after the wait, in which
			// it can change.
			spec := r.current(spec)
			if !makesUpFor.IsZero() && !r.stillMissed(sched, deps, spec, job, makesUpFor, log, notifier) {
				return
			}
			if spec.Stop {
				defer r.hold(spec.ContainerID)()
			}
			if r.isDown(spec.ContainerID) {
				defer r.look()
			}
			if err := orchestrator.RunBackup(ctx, spec, deps); err != nil {
				log.Error("daemon: backup run failed", "service", spec.Service, "error", err)
			}
		})
	}
	add := func() error {
		job.First, missed = r.catchUp(sched, deps, spec, job, log, notifier)
		return sched.Add(job)
	}
	err := add()
	if err != nil && spec.Schedule != "" {
		log.Error("daemon: the service's schedule does not work, using the global one",
			"service", spec.Service, "schedule", spec.Schedule, "using", deps.Config.Schedule, "error", err)
		if r.firstTime(spec.ContainerID, "schedule") {
			notify(log, notifier, courier.LevelError, "Ballast: bad schedule",
				fmt.Sprintf("service %s: ballast.schedule %q %s. The service is backed up on the global schedule %q until the label is fixed.",
					spec.Service, spec.Schedule, scheduleProblem(err), deps.Config.Schedule))
		}
		job.Schedule = deps.Config.Schedule
		err = add()
	}
	if err != nil {
		log.Error("daemon: schedule job failed", "service", spec.Service, "error", err)
	} else {
		log.Info("daemon: service registered", "service", spec.Service, "container", spec.ContainerID, "schedule", job.Schedule)
	}

	// A service may also carry an optional local verify.schedule, registered as
	// its own lower-priority job. Billet drives verify fleet-wide instead, so
	// this is only ever added when the operator explicitly asked for it.
	r.scheduleVerify(sched, deps, spec, log, notifier)
}

// anewAfter is how long after a registered container is gone the containers are
// listed, for the one that was made in its place and did not start: no event tells of
// it. One that does start has done so by then, and is registered under the name it has
// in the end, which a tool can give it as the last step.
const anewAfter = 10 * time.Second

// unregisterContainer drops the service of a container that is gone, if it has
// one, and forgets all that is kept about the container. It returns the name of
// the service, for the caller to log, or "" if there was none.
func (r *registry) unregisterContainer(sched *schedule.Scheduler, containerID string) string {
	service := r.giveUp(sched, containerID)
	if service != "" {
		time.AfterFunc(anewAfter, r.look)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.said, containerID)
	delete(r.wants, containerID)
	delete(r.down, containerID)
	refused, took := refusedFor(containerID), tookFrom(containerID)
	for _, about := range r.said { // the others that were told of it
		delete(about, refused)
		delete(about, took)
	}
	return service
}

// giveUp takes the service name from a container that is still there, with the
// jobs that go with it. What was said about the container stays said. It returns
// the name, or "" if the container had none.
func (r *registry) giveUp(sched *schedule.Scheduler, containerID string) string {
	r.mu.Lock()
	service, ok := r.byContainer[containerID]
	delete(r.byContainer, containerID)
	if ok {
		delete(r.byService, service)
	}
	r.mu.Unlock()
	if !ok {
		return ""
	}
	sched.Remove(service)
	// Drop the service's verify job too, if it had one (a no-op otherwise).
	sched.Remove(verifyJobName(service))
	return service
}

// scheduleProblem says in plain words why the scheduler refused a schedule.
func scheduleProblem(err error) string {
	if errors.Is(err, schedule.ErrNeverFires) {
		return "matches no date"
	}
	return "is not a valid schedule"
}
