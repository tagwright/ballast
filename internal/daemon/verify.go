// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/schedule"
	"github.com/tagwright/ballast/internal/verify"
)

// verifyJobName is the scheduler job key for a service's local verify schedule,
// distinct from its backup job so both can be registered and removed
// independently.
func verifyJobName(service string) string { return service + verifyJobSuffix }

const verifyJobSuffix = " (verify)"

// scheduleVerify registers a service's optional local verify.schedule as its own
// scheduler job, lower priority than the backup itself in that it is only added
// when explicitly configured. Billet drives verify fleet-wide instead, so this
// exists for single-host operators. It is a no-op unless a verify schedule is
// set and a stable host identity is available (a verify record must carry a
// valid host_id).
func (r *registry) scheduleVerify(sched *schedule.Scheduler, deps orchestrator.Deps, spec *discovery.BackupSpec, log *slog.Logger, notifier sender) {
	if !spec.Verify.Configured || spec.Verify.Schedule == "" {
		return
	}
	if deps.HostID == "" {
		log.Warn("daemon: verify schedule ignored; no stable host identity for the verify record", "service", spec.Service)
		return
	}

	err := sched.Add(schedule.Job{
		Name:     verifyJobName(spec.Service),
		Schedule: spec.Verify.Schedule,
		Before:   r.before(verifyJobName(spec.Service), repoKey(spec), log, unlessMuted(spec, notifier)),
		Run: func(ctx context.Context) {
			r.turns.alone(ctx, verifyJobName(spec.Service), repoKey(spec), log, unlessMuted(spec, notifier), func() {
				runScheduledVerify(ctx, r, deps, r.current(spec), log, notifier)
			})
		},
	})
	if err != nil {
		log.Error("daemon: schedule verify job failed", "service", spec.Service, "error", err)
		if r.firstTime(spec.ContainerID, "verify schedule") {
			notify(log, notifier, courier.LevelError, "Ballast: bad schedule",
				fmt.Sprintf("service %s: ballast.verify.schedule %q %s. No scheduled verify runs for the service until the label is fixed. Its backups go on.",
					spec.Service, spec.Verify.Schedule, scheduleProblem(err)))
		}
	}
}

// runScheduledVerify runs one scheduled verify for spec. It re-inspects the
// container for its current image and volume layout, builds the repo, and drives
// internal/verify with a schedule trigger.
//
// Anything but a pass is an Error notification: nobody sees a scheduled verify
// run, so an unread log line is all that would tell of a backup that does not
// restore. ballast.notify.suppress mutes it. A verify that the daemon's own stop
// cut off sends nothing either, since its outcome says nothing about the backup.
// One that had its verdict before the stop does, even when the stop came while it
// cleaned up. Nor does one before the first backup, see noBackupYet.
func runScheduledVerify(ctx context.Context, reg *registry, deps orchestrator.Deps, spec *discovery.BackupSpec, log *slog.Logger, notifier sender) {
	alert := func(title, body string) {
		if !spec.NotifySuppress {
			notify(log, notifier, courier.LevelError, title, body)
		}
	}
	const notRun = "Ballast: restore test did not run"

	container, err := deps.Runtime.Inspect(ctx, spec.ContainerID)
	if err != nil {
		log.Error("daemon: verify inspect container", "service", spec.Service, "error", err)
		if ctx.Err() == nil {
			alert(notRun, fmt.Sprintf("Scheduled verify of %s did not run: inspect container: %v", spec.Service, err))
		}
		return
	}

	repo, err := orchestrator.BuildRepo(spec, deps.Config, deps.Resolver)
	if err != nil {
		log.Error("daemon: verify build repo", "service", spec.Service, "error", err)
		alert(notRun, fmt.Sprintf("Scheduled verify of %s did not run: %v", spec.Service, err))
		return
	}

	runtimeName := deps.Config.Runtime
	if runtimeName == "" {
		runtimeName = "docker"
	}

	eng := &listener{Engine: deps.Engine, service: spec.Service}
	v, err := verify.Run(ctx, spec, container, "latest", verify.Deps{
		Runtime:     deps.Runtime,
		Engine:      eng,
		Repo:        repo,
		Logger:      log,
		StateDir:    deps.StateDir,
		HostID:      deps.HostID,
		Version:     deps.Version,
		RuntimeName: runtimeName,
		HostRoots:   deps.Config.HostRoots,
		Trigger:     "schedule",
	})
	outcome := v.Result
	if v.ReasonCode != nil && v.Reason != nil {
		outcome = fmt.Sprintf("%s (%s): %s", v.Result, *v.ReasonCode, *v.Reason)
	}
	if v.ReasonCode != nil && *v.ReasonCode == "cancelled" {
		alert = func(string, string) {}
	}
	// The reason of a mismatch quotes what the probe printed, which can be
	// production data. That stays in the record, out of the log and the alert.
	mismatch := v.ReasonCode != nil && *v.ReasonCode == "expect_mismatch"
	if mismatch {
		outcome = fmt.Sprintf("%s (%s): the output of the probe did not match ballast.verify.expect %q.", v.Result, *v.ReasonCode, spec.Verify.Expect)
	}
	if err != nil {
		// The verify itself ran. What failed is keeping its record.
		log.Error("daemon: scheduled verify record not written", "service", spec.Service, "result", outcome, "error", err)
		alert("Ballast: restore test has no record",
			fmt.Sprintf("Scheduled verify of %s: the record could not be written: %v. The result was %s", spec.Service, err, outcome))
		return
	}
	if v.Result == "pass" {
		log.Info("daemon: scheduled verify complete", "service", spec.Service, "result", v.Result, "verify_id", v.VerifyID)
		return
	}
	if eng.nothing && reg.noBackupYet(deps, log, "verify", spec, eng.others) {
		return
	}
	log.Error("daemon: scheduled verify complete", "service", spec.Service, "result", outcome, "verify_id", v.VerifyID)
	title := "Ballast: restore test failed"
	if v.Result != "fail" {
		title = "Ballast: restore test " + v.Result
	}
	if mismatch {
		outcome += fmt.Sprintf(" The verify record %s has the output.", v.VerifyID)
	}
	alert(title, fmt.Sprintf("Scheduled verify of %s: %s", spec.Service, outcome))
}
