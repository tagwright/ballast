// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/orchestrator"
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

// begin marks the service of spec as being backed up to its repository until end is
// called. ok is false when it is already: the job of a container that was made anew
// can come while the one of the old container waits. That one saves the new
// container then, see current, so a second backup right after it adds nothing. A new
// container in another repository is not saved by the old job, so it does not count.
func (r *registry) begin(spec *discovery.BackupSpec) (end func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := spec.Service + "\x00" + repoKey(spec)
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

// register adds or replaces spec's scheduled job. If a different container
// already owns spec.Service, the new spec is rejected as a duplicate: the
// existing registration is left in place, an alert says so, and offerName looks
// at the new one again when the name is free. The exception is a running
// container whose name a stopped one holds, as when a leftover is listed first, a
// host is still starting its containers when the daemon lists them, or a
// container did not come up again after its backup. The running one takes the
// name.
//
// A schedule label that does not work never costs the service its backup: it
// runs on the global schedule instead, and an alert says so.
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
		Schedule: spec.Schedule,
		Before:   r.before(spec.Service, repoKey(spec), log, unlessMuted(spec, notifier)),
		Run: func(ctx context.Context) {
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
		},
	}
	if job.Schedule == "" {
		job.Schedule = deps.Config.Schedule
	}
	err := sched.Add(job)
	if err != nil && spec.Schedule != "" {
		log.Error("daemon: the service's schedule does not work, using the global one",
			"service", spec.Service, "schedule", spec.Schedule, "using", deps.Config.Schedule, "error", err)
		if r.firstTime(spec.ContainerID, "schedule") {
			notify(log, notifier, courier.LevelError, "Ballast: bad schedule",
				fmt.Sprintf("service %s: ballast.schedule %q %s. The service is backed up on the global schedule %q until the label is fixed.",
					spec.Service, spec.Schedule, scheduleProblem(err), deps.Config.Schedule))
		}
		job.Schedule = deps.Config.Schedule
		err = sched.Add(job)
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

// unregisterContainer drops the service of a container that is gone, if it has
// one, and forgets all that is kept about the container. It returns the name of
// the service, for the caller to log, or "" if there was none.
func (r *registry) unregisterContainer(sched *schedule.Scheduler, containerID string) string {
	service := r.giveUp(sched, containerID)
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
