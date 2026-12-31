// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/execout"
	"github.com/tagwright/ballast/internal/manifest"
	"github.com/tagwright/core/runtime"
)

// errNoSnapshot is the run error when neither the filesystem pass nor any
// stream produced a snapshot. The run record carries the same text.
var errNoSnapshot = errors.New("orchestrator: run produced no snapshot")

// Running reports whether a container in state, as Inspect or List gives it,
// counts as running.
func Running(state string) bool { return !notRunningStates[state] }

// notRunningStates are the container states, in Docker's and Podman's words, in
// which a container's processes are not running. Any other state, paused,
// restarting and an unknown one included, counts as running: stopping such a
// container for its backup is what keeps the copy consistent.
var notRunningStates = map[string]bool{
	"created":     true,
	"configured":  true,
	"initialized": true,
	"exited":      true,
	"stopped":     true,
	"dead":        true,
	"removing":    true,
}

// runBackupSteps runs the stop/backup/start portion of the lifecycle
// (RunBackup's steps 4-7), then applies retention (step 8) if the backups
// succeeded and no old snapshot is at risk. The container, if stopped, is
// started again before retention runs and before this function returns,
// regardless of whether the backups themselves succeeded: the inner closure's
// defer is scoped tightly around stop-and-backup for exactly that reason.
func runBackupSteps(ctx context.Context, spec *discovery.BackupSpec, repo engine.Repo, d Deps, log *slog.Logger, out *runOutcome) error {
	backupErr := func() (stepErr error) {
		if spec.Stop {
			c, err := d.Runtime.Inspect(ctx, spec.ContainerID)
			if err != nil {
				return fmt.Errorf("inspect container before stopping it: %w", err)
			}
			if !Running(c.State) {
				// Neither stopped nor started: a service its operator took
				// down stays down. A warning, because an earlier run that was
				// killed can be what left it down.
				out.downState = c.State
				log.Warn("orchestrator: container is not running, and ballast did not start it",
					"service", spec.Service, "state", c.State)
			} else {
				// Registered before the stop: a stop that fails can still have
				// brought the container down, and a panic below must not leave
				// it down either.
				defer func() {
					if err := startContainer(ctx, d.Runtime, c, out.stopped); err != nil {
						// A failed restart is a loud failure, not a silent success:
						// the container ballast stopped for a consistent backup is
						// still down, so fold it into the run outcome (exit != 0,
						// error recorded) instead of only logging it. Combined with
						// any backup error above so both surface.
						log.Error("orchestrator: start container after backup", "service", spec.Service, "error", err)
						stepErr = combine(stepErr, fmt.Errorf("restart container after backup, it may be down: %w", err))
					}
				}()

				// The stop is not cut short when ctx ends. An engine carries on
				// with a stop whose client went away, and a start sent while the
				// container is still going down is answered "already started",
				// which would leave it down. So see the stop through, then start.
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
				err := d.Runtime.Stop(stopCtx, spec.ContainerID, defaultStopTimeoutSeconds)
				cancel()
				if err != nil {
					return fmt.Errorf("stop container: %w", err)
				}
				out.stopped = true
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("run ended while the container was stopping: %w", err)
				}
			}
		}

		var err error
		if len(spec.Paths) > 0 {
			res, berr := runFilesystemBackup(ctx, spec, repo, d)
			if berr != nil {
				err = fmt.Errorf("filesystem backup: %w", berr)
			} else {
				out.fsResult = &res
				// The filesystem pass succeeded and, if stop was requested, the
				// workload is still stopped here (its restart defer has not yet
				// fired), so the manifest is hashed over the same quiesced tree
				// the snapshot captured.
				recordManifest(ctx, spec, repo, d, log, out)
			}
		}
		// Also when every path was left out, so that the run fails on the link
		// and not on the snapshot there is none of.
		err = combine(err, out.linkErr)
		for _, stream := range spec.Streams {
			so, serr := runStreamBackup(ctx, spec, stream, repo, d)
			out.streams = append(out.streams, so)
			if serr != nil {
				err = combine(err, fmt.Errorf("stream %q backup: %w", stream.ID, serr))
			}
		}
		// A run with no filesystem snapshot and no stream snapshot backed
		// nothing up (a service with no paths and no streams, for example).
		// That is a failure, so the outcome, Health and the run record agree.
		if err == nil && resolveSnapshotID(out) == "" {
			err = errNoSnapshot
		}
		return err
	}()

	if backupErr != nil {
		return backupErr
	}

	return applyRetention(ctx, spec, repo, d, log, out)
}

// startContainer starts the container ballast stopped for its backup. before is
// what Inspect said ahead of the stop, and stopped is whether the stop came to
// its end.
//
// After a clean stop one start settles it. After a stop that failed or ran past
// its limit it does not: the engine can still be stopping the container, and it
// answers a start in that time with "already started" and then takes the
// container down. So startContainer goes on asking until the container has
// started since, which its start time shows, or startTimeout ends.
func startContainer(ctx context.Context, rt runtime.Runtime, before runtime.Container, stopped bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startTimeout)
	defer cancel()
	if stopped {
		return rt.Start(ctx, before.ID)
	}

	last := errors.New("the engine did not answer")
	for ctx.Err() == nil {
		startErr := rt.Start(ctx, before.ID)
		now, inspectErr := rt.Inspect(ctx, before.ID)
		if inspectErr == nil && now.State == "running" && !now.StartedAt.Equal(before.StartedAt) {
			return nil
		}
		if ctx.Err() == nil { // else the time ran out inside a call, and the answer before it says more
			last = combine(startErr, inspectErr)
			if last == nil {
				last = fmt.Errorf("last seen %s", now.State)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(startRetryInterval):
		}
	}
	return fmt.Errorf("its stop did not finish, and no new start was seen within %v: %w", startTimeout, last)
}

// recordManifest builds and writes the backup-time manifest for spec, but
// only when the service has verify configured (the opt-in trigger for the
// hash pass), state recording is enabled (d.StateDir set, a run id was
// generated), and there is a filesystem tree to hash. The handle is stored on
// out for the run record.
//
// A manifest failure is logged and swallowed: the backup itself has already
// succeeded, and the manifest is auxiliary compliance evidence, so its
// failure must not turn a good backup into a failed run. In that case the run
// record's manifest stays null, exactly as if verify were not configured.
//
// The snapshot does not have the files an exclude kept out of it, so neither
// does the manifest. When it meets one, it asks the snapshot, and an answer that
// does not come is a manifest failure too.
func recordManifest(ctx context.Context, spec *discovery.BackupSpec, repo engine.Repo, d Deps, log *slog.Logger, out *runOutcome) {
	if !spec.VerifyConfigured || d.StateDir == "" || out.runID == "" || len(spec.Paths) == 0 {
		return
	}

	location := filepath.Join(d.StateDir, "manifests", spec.Service, out.runID+".json")
	h, err := manifest.Build(ctx, manifest.Backup{
		Roots:         spec.Paths,
		Links:         spec.Links,
		Excludes:      spec.Excludes,
		ExcludeCaches: spec.ExcludeCaches,
		Saved: func(ctx context.Context, each func(string)) error {
			if out.fsResult.SnapshotID == "" {
				return errors.New("the engine did not name its snapshot")
			}
			return d.Engine.List(ctx, repo, out.fsResult.SnapshotID, "", func(n engine.Node) { each(n.Path) })
		},
	}, location)
	if err != nil {
		log.Warn("orchestrator: backup-time manifest failed; run record manifest will be null",
			"service", spec.Service, "error", err)
		return
	}
	if h.LeftOut > 0 {
		log.Info("orchestrator: excluded files are not in the backup-time manifest",
			"service", spec.Service, "excluded", h.LeftOut, "entries", h.Entries)
	}
	out.manifest = &h
}

// autoTags builds the automatic tag set Ballast applies to every snapshot on
// top of the service's own ballast.tags: "ballast", "service=<name>",
// "project=<project>" (only if the service belongs to a compose project),
// kind ("fs" for a filesystem backup, "stream=<id>" for a stream dump), and
// "host_id=<id>" (only if this host has an identity), which checkHosts reads.
func autoTags(spec *discovery.BackupSpec, kind, hostID string) []string {
	tags := make([]string, 0, len(spec.Tags)+5)
	tags = append(tags, spec.Tags...)
	tags = append(tags, "ballast", "service="+spec.Service)
	if spec.Project != "" {
		tags = append(tags, "project="+spec.Project)
	}
	tags = append(tags, kind)
	if hostID != "" {
		tags = append(tags, hostTag+hostID)
	}
	return tags
}

// runFilesystemBackup writes one snapshot of spec.Paths, returning the
// engine's result so the run record can report its bytes and files.
func runFilesystemBackup(ctx context.Context, spec *discovery.BackupSpec, repo engine.Repo, d Deps) (engine.BackupResult, error) {
	req := engine.BackupRequest{
		Repo:          repo,
		Host:          spec.Service,
		Tags:          autoTags(spec, "fs", d.HostID),
		Excludes:      spec.Excludes,
		ExcludeCaches: spec.ExcludeCaches,
		Paths:         spec.Paths,
	}
	return d.Engine.Backup(ctx, req)
}

// clampExit forces an exit code into the record's 0 to 255 range. A process
// terminated by a signal reports -1 through Go's ExitCode; that and any other
// out-of-range value become 1 (generic failure), so the record never carries
// an exit code the schema rejects.
func clampExit(code int) int {
	if code < 0 {
		return 1
	}
	if code > 255 {
		return 255
	}
	return code
}

// runStreamBackup execs stream's dump command in the container and pipes its
// stdout into the engine as a single stdin snapshot.
//
// The engine cannot be told that a dump failed. os.Pipe (what os/exec wires a
// generic io.Reader Stdin through) has no way to signal "the writer errored"
// to the reading end, only a plain close, which looks exactly like a clean end
// of input to the child. So the engine may commit a snapshot of a cut-off
// dump and report success, whether the dump command failed, ran out of time,
// or had its output closed by us. The verdict therefore comes from the dump
// alone: it is good only when its output was read to the end and it exited 0.
// Anything else is a failed dump whatever the engine reported, and a snapshot
// the engine wrote from it is deleted.
func runStreamBackup(ctx context.Context, spec *discovery.BackupSpec, stream discovery.StreamSpec, repo engine.Repo, d Deps) (streamOutcome, error) {
	start := time.Now()
	oc := streamOutcome{id: stream.ID, filename: stream.Filename}

	sctx := ctx
	if stream.Timeout > 0 {
		var cancel context.CancelFunc
		sctx, cancel = context.WithTimeout(ctx, stream.Timeout)
		defer cancel()
	}

	handle, err := d.Runtime.Exec(sctx, spec.ContainerID, runtime.ExecSpec{
		Cmd:  []string{"sh", "-c", stream.Command},
		User: stream.User,
	})
	if err != nil {
		oc.exit = 1
		oc.duration = time.Since(start)
		oc.err = fmt.Errorf("exec dump: %w", err)
		return oc, oc.err
	}

	dump := execout.New(sctx, handle)

	req := engine.BackupRequest{
		Repo:          repo,
		Host:          spec.Service,
		Tags:          autoTags(spec, "stream="+stream.ID, d.HostID),
		Excludes:      spec.Excludes,
		ExcludeCaches: spec.ExcludeCaches,
		Stdin:         dump,
		StdinFilename: stream.Filename,
	}
	res, backupErr := d.Engine.Backup(sctx, req)

	// The engine's child may have stopped reading before the end of the dump,
	// and its stdin copy may even still be in Read. Close the output before
	// asking for the exit, or a dump that is still writing would never end.
	_ = dump.Close()
	code, dumpErr := dump.Finish()

	oc.bytes = dump.Bytes()
	oc.exit = failedExit(code, dumpErr)

	if dumpErr != nil {
		oc.err = streamError(code, dumpErr, backupErr)
		// res.SnapshotID can be set even when backupErr is non-nil:
		// engine.Restic.Backup parses a real summary out of stdout regardless
		// of its own error, for exactly this reason.
		if res.SnapshotID != "" {
			delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
			defer cancel()
			if derr := d.Engine.DeleteSnapshots(delCtx, repo, res.SnapshotID); derr != nil {
				oc.err = fmt.Errorf("%w (additionally failed to delete resulting snapshot %s: %v)", oc.err, res.SnapshotID, derr)
			}
		}
		oc.duration = time.Since(start)
		return oc, oc.err
	}

	oc.result = res
	oc.produced = res.SnapshotID != ""
	oc.err = backupErr
	oc.duration = time.Since(start)
	return oc, backupErr
}

// streamError picks what a failed dump reports. A dump that failed by itself
// is the cause, whatever the engine said about the broken input. One that was
// cut because the engine stopped first is the engine's failure. When the time
// ran out or the run was cancelled, the engine's own words come along, since
// it can have failed before that while the dump sat silent.
func streamError(code int, dumpErr, backupErr error) error {
	if code != 0 && !errors.Is(dumpErr, execout.ErrUnfinished) {
		return fmt.Errorf("dump exited non-zero: %w", dumpErr)
	}
	if backupErr == nil {
		return fmt.Errorf("dump: %w", dumpErr)
	}
	if errors.Is(dumpErr, context.Canceled) || errors.Is(dumpErr, context.DeadlineExceeded) {
		return fmt.Errorf("dump: %w (engine: %w)", dumpErr, backupErr)
	}
	if errors.Is(dumpErr, io.ErrClosedPipe) {
		return backupErr
	}
	return fmt.Errorf("dump: %w", dumpErr)
}
