// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/schedule"
	"github.com/tagwright/core/runtime"
)

// watchRetryMin and watchRetryMax bound the pause before the watch subscribes
// again, or lists again: it doubles from the first to the second.
const (
	watchRetryMin = time.Second
	watchRetryMax = time.Minute
)

// watchWarnLimit and watchLostLimit are how long ballast can be without a sure
// view of the containers before that is a Warning, and an Error.
const (
	watchWarnLimit = time.Minute
	watchLostLimit = 5 * time.Minute
)

// relistEvery is how often the containers are listed when all is well. No event tells
// of a container that is made and does not start, and an hour is well inside the day
// that most backups are apart. One listing costs the engine next to nothing.
const relistEvery = time.Hour

// listTimeout bounds one listing of the containers. An engine that has stopped
// answering must not hold up the watch.
const listTimeout = time.Minute

// discoverAll lists every container the runtime knows about, running or not,
// and registers a scheduled job for each one that opts in. It is the daemon's
// initial discovery pass, run once before the watch loop and the scheduler
// start.
func discoverAll(ctx context.Context, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) error {
	containers, err := listContainers(ctx, rt)
	if err != nil {
		return err
	}

	for _, c := range containers {
		discoverOne(c, cfg, reg, sched, deps, log, notifier)
	}
	return nil
}

// listContainers lists every container, running or not, within listTimeout.
func listContainers(ctx context.Context, rt runtime.Runtime) ([]runtime.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	containers, err := rt.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("daemon: list containers: %w", err)
	}
	return containers, nil
}

// reconcile brings reg in line with the containers there are now, for what no
// event has told the watch: it drops what is gone, and registers what is there and
// not registered, by the rule for names at register. A container that is registered
// already is left as it is, so its schedule keeps its count.
//
// Only a container the engine itself says does not exist is dropped, and what was
// said about it is forgotten. One that
// is listed but not running stays, and one that is missing from the list is
// looked up first. The error says the picture is not complete, so the caller has
// to try again.
func reconcile(ctx context.Context, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) error {
	containers, err := listContainers(ctx, rt)
	if err != nil {
		return err
	}
	listed := make(map[string]bool, len(containers))
	for _, c := range containers {
		listed[c.ID] = true
		if spec := reg.specOf(c.ID); spec != nil {
			noteRunning(reg, spec, orchestrator.Running(c.State), log)
			// A list can call a container by the name another one has for it, so
			// refresh asks the engine for the container's own.
			listed[c.ID] = c.Name == spec.ContainerName
		}
	}

	var unsure error
	for _, id := range reg.containers() {
		if listed[id] {
			continue
		}
		if _, err := refresh(ctx, id, rt, cfg, reg, sched, deps, log, notifier); err != nil {
			unsure = err
		}
	}

	for _, c := range containers {
		if orchestrator.Running(c.State) {
			discoverOne(c, cfg, reg, sched, deps, log, notifier)
		}
	}
	// Only now the stopped ones, for the names that no running one has taken. One whose
	// name is taken is passed over without a word: it can be the next container of a
	// service in the middle of being made anew.
	for _, c := range containers {
		if orchestrator.Running(c.State) {
			continue
		}
		if spec, _, _ := discovery.Discover(c, cfg); spec != nil && reg.holder(spec.Service) == "" {
			discoverOne(c, cfg, reg, sched, deps, log, notifier)
		}
	}
	return unsure
}

// noteRunning records whether the container of spec is running, and logs it when
// it has stopped.
func noteRunning(reg *registry, spec *discovery.BackupSpec, running bool, log *slog.Logger) {
	if reg.setRunning(spec.ContainerID, running) {
		log.Info("daemon: container stopped, its backups go on", "service", spec.Service, "container", spec.ContainerID)
	}
}

// up reports whether c is running and has not ended just now, to be started
// again by the engine.
func up(c runtime.Container) bool {
	return orchestrator.Running(c.State) && c.State != "restarting"
}

// inspect looks container id up within listTimeout.
func inspect(ctx context.Context, rt runtime.Runtime, id string) (runtime.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	return rt.Inspect(ctx, id)
}

// refresh looks a registered container up and brings its registration in line
// with it. One that does not exist is dropped. One that was renamed gets the
// service name it has now, as a restart of the daemon would give it. With the
// same service name its schedule keeps its count.
func refresh(ctx context.Context, id string, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) (runtime.Container, error) {
	c, err := inspect(ctx, rt, id)
	if runtime.IsNotFound(err) {
		if service := reg.unregisterContainer(sched, id); service != "" {
			log.Info("daemon: service unregistered", "service", service, "container", id, "event", "gone")
		}
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("daemon: look up container %s: %w", id, err)
	}
	spec := reg.specOf(id)
	if spec == nil {
		return c, nil
	}
	noteRunning(reg, spec, up(c), log)
	if c.Name == spec.ContainerName {
		return c, nil
	}
	renamed, _, err := discovery.Discover(c, cfg)
	switch {
	case err != nil || renamed == nil:
		log.Error("daemon: a container was renamed, its backups go on under the old service name", "service", spec.Service, "container", id, "name", c.Name, "error", err)
	case renamed.Service == spec.Service:
		reg.replace(renamed)
	default:
		reg.giveUp(sched, id)
		log.Info("daemon: service unregistered", "service", spec.Service, "container", id, "event", "renamed")
		discoverOne(c, cfg, reg, sched, deps, log, notifier)
	}
	return c, nil
}

// discoverOne runs discovery against a single container and, if it opts in,
// registers its scheduled job. What is wrong with its labels is logged and
// alerted on once for each container and start of the daemon: at Error when the
// service is not backed up, or none of its old snapshots can be deleted, and at
// Warning when it is backed up, but not with all the operator asked for. A
// container that is registered already is left alone.
func discoverOne(c runtime.Container, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) {
	if reg.owns(c.ID) {
		return
	}
	spec, warnings, err := discovery.Discover(c, cfg)
	if spec == nil && err == nil {
		return // not opted in; the normal, silent case
	}
	first := reg.firstTime(c.ID, "labels")
	if discovery.IsOneOff(c) {
		if first {
			log.Info("daemon: a one-off container is not backed up", "container", c.Name)
		}
		return
	}
	reg.setRunning(c.ID, orchestrator.Running(c.State))
	if !first {
		// All of this has been said. The container can still be waiting for the
		// name another one held.
		if err == nil {
			reg.register(sched, deps, spec, log, notifier)
		}
		return
	}
	for _, w := range warnings {
		log.Warn("daemon: discovery warning", "warning", w)
	}
	if err != nil {
		log.Error("daemon: discovery failed", "container", c.Name, "error", err)
		notify(log, notifier, courier.LevelError, "Ballast: discovery error",
			fmt.Sprintf("container %s is not backed up: %v", c.Name, err))
		return
	}
	if len(warnings) > 0 {
		notify(log, notifier, courier.LevelWarning, "Ballast: discovery warning",
			fmt.Sprintf("service %s is backed up, but something in its labels or mounts does not work:\n%s", spec.Service, strings.Join(warnings, "\n")))
	}

	for _, why := range spec.RetentionHeld {
		log.Error("daemon: no old snapshots of the service are deleted", "service", spec.Service, "reason", why)
		notify(log, notifier, courier.LevelError, "Ballast: old snapshots are not deleted",
			fmt.Sprintf("service %s is backed up, but no old snapshots of it are deleted until this is fixed. %s", spec.Service, why))
	}

	// An unrecognized label suffix (a typo, or a label from a newer ballast) is
	// surfaced loudly but never stops the backup: the service is still
	// registered and backs up under its recognized labels. This is the honest
	// contract (docs/LABELS.md) that replaced silent-ignore, so an operator who
	// set a label that never applied hears about it.
	if len(spec.UnknownSuffixes) > 0 {
		joined := discovery.QuoteList(spec.UnknownSuffixes)
		log.Warn("daemon: unrecognized ballast label suffix", "container", c.Name, "service", spec.Service, "suffixes", joined)
		notify(log, notifier, courier.LevelWarning, "Ballast: unrecognized label suffix",
			fmt.Sprintf("service %s: unrecognized ballast label suffix(es) %s (a typo, or from a newer ballast version); the service is still being backed up, but these labels are not applied. See docs/LABELS.md for the accepted labels.", spec.Service, joined))
	}

	reg.register(sched, deps, spec, log, notifier)
}

// watchLoop keeps reg (and the scheduler) in sync with the runtime until ctx is
// cancelled. It subscribes to the lifecycle events: a start event discovers the
// container and adds its job, a destroy event removes it. A container that has
// only stopped keeps its job.
//
// After every subscribe it reconciles reg with a list of the containers, which
// covers what happened while no stream was there to tell, and again every
// relistEvery. It does so too when a backup that may have stopped its container
// ends, because the watch lets a die of that container pass while the backup runs,
// and a moment after a registered container is gone, see anewAfter. A stream that ends is
// subscribed to again, and a list that fails is asked for again, with a growing
// pause, for as long as it takes. Either one is a loss: a Warning once it has
// lasted watchWarnLimit, an Error at watchLostLimit, and a log line before that.
// It is over when a stream and a good list have held for watchRetryMax, so a
// stream that keeps breaking is one loss and not a series of them.
func watchLoop(ctx context.Context, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) {
	var (
		events <-chan runtime.Event
		errs   <-chan error
		cancel = func() {}

		subscribe = time.NewTimer(0) // time to subscribe
		refresh   = stoppedTimer()   // time to reconcile
		settled   = stoppedTimer()   // the new stream has held
		limit     = stoppedTimer()   // the loss has reached its next limit

		retry, relist = watchRetryMin, watchRetryMin // the next pauses

		up    bool          // subscribed, and the last reconcile went well
		since time.Time     // when the loss began, zero without one
		told  courier.Level // the alert that is out for it, LevelInfo for none
		fault watchFault    // what failed last
		cause error
	)
	defer func() { cancel() }()

	// tell sends the alert the loss is due, unless it is out.
	tell := func() {
		var level courier.Level
		var title, span string
		switch lasted := time.Since(since); {
		case lasted >= watchLostLimit:
			level, title, span = courier.LevelError, fault.still, fmt.Sprintf("%d minutes", watchLostLimit/time.Minute)
		case lasted >= watchWarnLimit:
			level, title, span = courier.LevelWarning, fault.lost, "a minute"
		}
		if level <= told {
			return
		}
		told = level
		log.Error("daemon: "+fault.what+" is not back", "after", span, "error", cause)
		notify(log, notifier, level, "Ballast: "+title,
			fmt.Sprintf("%s for %s. Scheduled backups go on. A container that starts now may not be backed up until this is fixed. Check the container engine and the socket ballast uses. Last error: %v",
				fault.body, span, cause))
	}
	failed := func(f watchFault, err error) {
		up, fault, cause = false, f, err
		settled.Stop()
		if since.IsZero() {
			since = time.Now()
			limit.Reset(watchWarnLimit)
			return
		}
		tell()
	}
	ended := func(err error) {
		cancel()
		events, errs = nil, nil
		refresh.Stop()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the stream ended")
		}
		log.Error("daemon: watch error", "error", err, "retry_in", retry)
		failed(streamFault, err)
		subscribe.Reset(retry)
		retry = min(2*retry, watchRetryMax)
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-subscribe.C:
			var sub context.Context
			sub, cancel = context.WithCancel(ctx)
			// An engine that takes the request and never answers would hold
			// Watch, and nothing else ends that.
			guard := time.AfterFunc(watchRetryMax, cancel)
			events, errs = rt.Watch(sub)
			guard.Stop()
			relist = watchRetryMin
			refresh.Reset(0)

		case ev, ok := <-events:
			if !ok {
				// The stream's error is sent before its events are closed, but
				// select can see the close first.
				var err error
				select {
				case err = <-errs:
				default:
				}
				ended(err)
				continue
			}
			if !handleEvent(ctx, ev, rt, cfg, reg, sched, deps, log, notifier) {
				refresh.Reset(0)
			}

		case err, ok := <-errs:
			if !ok {
				errs = nil // events is closed too, or about to be
				continue
			}
			ended(err)

		case <-reg.released:
			if events != nil { // else the next subscribe lists the containers
				refresh.Reset(0)
			}

		case <-refresh.C:
			if err := reconcile(ctx, rt, cfg, reg, sched, deps, log, notifier); err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("daemon: could not check the containers, trying again", "error", err, "retry_in", relist)
				failed(listFault, err)
				refresh.Reset(relist)
				relist = min(2*relist, watchRetryMax)
				continue
			}
			relist = watchRetryMin
			refresh.Reset(relistEvery)
			if !up {
				up = true
				settled.Reset(watchRetryMax)
			}

		case <-settled.C:
			retry = watchRetryMin
			if !since.IsZero() {
				since, told = time.Time{}, courier.LevelInfo
				limit.Stop()
				log.Info("daemon: " + fault.what + " is back")
			}

		case <-limit.C:
			if left := watchLostLimit - time.Since(since); left > 0 {
				limit.Reset(left)
			}
			if !up {
				tell()
			}
		}
	}
}

// watchFault is a way for the watch to lose sight of the containers, in the
// words its log lines and alerts use.
type watchFault struct{ what, lost, still, body string }

var (
	streamFault = watchFault{"the event stream", "container events lost", "container events still down",
		"ballast has had no steady stream of container events"}
	listFault = watchFault{"the container list", "container checks fail", "container checks still fail",
		"ballast has failed to list or look up containers"}
)

// stoppedTimer returns a timer that fires only once it is reset.
func stoppedTimer() *time.Timer {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

// handleEvent applies one runtime.Event to reg and sched. It returns false when
// it could not, and the containers have to be listed to find out what changed.
func handleEvent(ctx context.Context, ev runtime.Event, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) bool {
	switch ev.Type {
	case runtime.EventStart:
		if spec := reg.specOf(ev.ID); spec != nil {
			reg.setRunning(ev.ID, true)
			if reg.isHeld(ev.ID) {
				return true // a backup has started its container again
			}
			// It was registered when it started before, or it was listed before
			// its start event came through. A rename can have come in between.
			if _, err := refresh(ctx, ev.ID, rt, cfg, reg, sched, deps, log, notifier); err != nil {
				log.Error("daemon: inspect container after start event", "container", ev.ID, "error", err)
				return false
			}
			if reg.holder(spec.Service) == "" {
				return offerName(ctx, spec.Service, rt, cfg, reg, sched, deps, log, notifier)
			}
			return true
		}
		c, err := inspect(ctx, rt, ev.ID)
		if err != nil {
			log.Error("daemon: inspect container after start event", "container", ev.ID, "error", err)
			return false
		}
		// The container that has the name can be gone or renamed by now, as when
		// a tool that makes containers anew sets the old one aside first.
		if spec, _, err := discovery.Discover(c, cfg); err == nil && spec != nil && !discovery.IsOneOff(c) {
			if holder := reg.holder(spec.Service); holder != "" {
				if _, err := refresh(ctx, holder, rt, cfg, reg, sched, deps, log, notifier); err != nil {
					log.Error("daemon: look up the container that has a service name", "service", spec.Service, "container", holder, "error", err)
					return false
				}
			}
		}
		discoverOne(c, cfg, reg, sched, deps, log, notifier)

	case runtime.EventDie:
		spec := reg.specOf(ev.ID)
		if spec == nil || reg.isHeld(ev.ID) {
			// A backup that has stopped the container will start it again, and
			// no other one takes its name until then.
			return true
		}
		noteRunning(reg, spec, false, log)
		if len(reg.refused(spec.Service)) == 0 {
			return true
		}
		// The event can be read so late that the container runs again, as when a
		// backup has stopped it and started it since. Then it keeps its name.
		c, err := refresh(ctx, ev.ID, rt, cfg, reg, sched, deps, log, notifier)
		if err != nil {
			log.Error("daemon: look up a container that has stopped", "service", spec.Service, "container", ev.ID, "error", err)
			return false
		}
		if reg.holder(spec.Service) == ev.ID && up(c) {
			return true
		}
		return offerName(ctx, spec.Service, rt, cfg, reg, sched, deps, log, notifier)

	case runtime.EventDestroy:
		if service := reg.unregisterContainer(sched, ev.ID); service != "" {
			log.Info("daemon: service unregistered", "service", service, "container", ev.ID, "event", string(ev.Type))
			return offerName(ctx, service, rt, cfg, reg, sched, deps, log, notifier)
		}

	default:
		// EventStop and anything else the runtime might one day report are
		// not acted on: a stop that ends the container is followed by a die.
	}
	return true
}

// offerName registers a container for service, whose holder is down or gone,
// from the ones that were refused because it had the name. No event would come
// for them, since nothing about them has changed. One that runs comes first. One
// that is stopped gets the name only when nothing has it, as it would when the
// daemon starts. offerName returns false when the containers have to be listed
// instead.
func offerName(ctx context.Context, service string, rt runtime.Runtime, cfg *config.Config, reg *registry, sched *schedule.Scheduler, deps orchestrator.Deps, log *slog.Logger, notifier sender) bool {
	var running, stopped []runtime.Container
	for _, id := range reg.refused(service) {
		c, err := inspect(ctx, rt, id)
		if runtime.IsNotFound(err) {
			continue
		}
		if err != nil {
			log.Error("daemon: look up a container for a service name that is free", "service", service, "container", id, "error", err)
			return false
		}
		if up(c) {
			running = append(running, c)
		} else {
			stopped = append(stopped, c)
		}
	}
	for _, c := range append(running, stopped...) {
		if !up(c) && reg.holder(service) != "" {
			break
		}
		discoverOne(c, cfg, reg, sched, deps, log, notifier)
		if reg.holder(service) == c.ID {
			break
		}
	}
	return true
}
