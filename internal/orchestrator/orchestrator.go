// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package orchestrator runs one service's backup lifecycle end to end: it
// resolves the service's repository, runs the pre-hook, optionally stops the
// container, drives the engine over the filesystem paths and stream dumps
// discovery resolved, restarts the container, applies retention, runs the
// post-hook, and reports the outcome through courier. It is the integration
// layer that ties runtime, engine, discovery, config, secret, and beacon
// together; it holds no state of its own beyond a single run.
package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/execout"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/safename"
	"github.com/tagwright/ballast/internal/secret"
	"github.com/tagwright/ballast/internal/ulid"
	"github.com/tagwright/core/runtime"
)

// notifyTimeout bounds how long the final Notify/Report call is allowed to
// take. It runs on a context detached from the run's own ctx, so a run that
// was aborted (or a scheduler shutdown) never suppresses its own outcome
// report.
const notifyTimeout = 30 * time.Second

// defaultStopTimeoutSeconds is how long Runtime.Stop waits for a graceful
// stop before killing the container, for services with ballast.stop=true.
const defaultStopTimeoutSeconds = 30

// stopTimeout and startTimeout bound the calls that stop a container for its
// backup and start it again. Neither call is cut short by the run's own
// context, see runBackupSteps.
const (
	stopTimeout  = (defaultStopTimeoutSeconds + 30) * time.Second
	startTimeout = 60 * time.Second
)

// startRetryInterval is the pause between two tries to start a container whose
// stop did not finish, see startContainer.
const startRetryInterval = 2 * time.Second

// deleteTimeout bounds the removal of a snapshot made from a failed dump. It
// runs detached from the run's context, which may already have ended.
const deleteTimeout = 5 * time.Minute

// postHookTimeout bounds an exec.post hook whose label sets no limit
// (exec.post.timeout=0). The hook runs detached from the run's context, so
// without a limit nothing would end the wait for one that hangs.
const postHookTimeout = 5 * time.Minute

// Deps are the collaborators RunBackup needs. All fields are required except
// Notifier, which may be nil (outcome reporting is then skipped).
type Deps struct {
	Runtime  runtime.Runtime
	Engine   engine.Engine
	Config   *config.Config
	Resolver secret.Resolver
	Notifier *courier.Beacon
	Logger   *slog.Logger

	// StateDir, when non-empty, is where Ballast writes per-run state: the
	// backup-time manifest for a service with verify configured, and the
	// machine-readable run record. Empty disables every such write, leaving a
	// bare RunBackup (and every existing caller and test that does not set it)
	// byte-for-byte unchanged.
	StateDir string

	// HostID is the stable host identity. Every snapshot is tagged with it, and
	// the run record keys its host on it. Empty means there is none: no tag, and
	// no check for another host before retention.
	HostID string

	// Version is the ballast build version stamped into the run record's
	// ballast_version. Only read when a run record is produced.
	Version string

	// Trigger is what started the run (schedule, manual, event, remote) for the
	// run record. Only read when a run record is produced.
	Trigger string

	// RequestedBy is the remote requester's free identity, for a remote
	// trigger. Nil (a null in the record) otherwise.
	RequestedBy *string

	// JSON, when true, emits the run record on Stdout in addition to writing it
	// under StateDir.
	JSON bool

	// Stdout is where the JSON run record is emitted when JSON is true. A nil
	// Stdout falls back to os.Stdout.
	Stdout io.Writer

	// InContainer says that ballast runs in a container, so that a link that
	// leads to a path of its image is left out of the backup, see
	// discovery.Own. Nothing in ballast or in core can tell, so nothing sets it
	// yet, and the rule that needs it is off.
	InContainer bool

	// MountInfo is the file the mount table is read from when InContainer is
	// set. Empty is /proc/self/mountinfo.
	MountInfo string
}

// ownPaths is what ballast holds as its own, for a link that did not lead to its
// data: the folders of its secrets and state, of its config file, and the local
// destinations. The mount table is read only when ballast runs in a container,
// and one that cannot be read leaves only the folders.
func (d Deps) ownPaths(log *slog.Logger) discovery.Own {
	own := discovery.Own{InContainer: d.InContainer}
	own.Dirs = append(own.Dirs, d.StateDir)
	if cfg := d.Config; cfg != nil {
		own.Dirs = append(own.Dirs, cfg.SecretsDir, cfg.StateDir)
		if cfg.File != "" {
			if file, err := filepath.Abs(cfg.File); err == nil {
				// A config file at the top has the whole file system for a folder,
				// and all of it is not ballast's own.
				if dir := filepath.Dir(file); dir != "/" {
					own.Dirs = append(own.Dirs, dir)
				} else {
					own.Dirs = append(own.Dirs, file)
				}
			}
		}
		for _, dest := range cfg.Destinations {
			if p, ok := localPath(dest.URL); ok {
				own.Dirs = append(own.Dirs, p)
			}
		}
	}
	if d.InContainer {
		file := cmp.Or(d.MountInfo, "/proc/self/mountinfo")
		table, err := os.ReadFile(file)
		if err != nil {
			log.Warn("orchestrator: the mount table cannot be read, so a link to a path of ballast's image is not told from the data",
				"file", file, "error", err)
		}
		own.MountInfo = string(table)
	}
	return own
}

// localPath is the absolute path of a destination url that is a folder on the
// machine ballast runs on, as restic reads it: a path, or one after "local:".
// Any other scheme, such as "s3:" or "sftp:", is not.
func localPath(url string) (string, bool) {
	url = strings.TrimPrefix(url, "local:")
	if url == "" {
		return "", false
	}
	if i := strings.IndexAny(url, ":/"); i >= 0 && url[i] == ':' {
		return "", false
	}
	p, err := filepath.Abs(url)
	return p, err == nil
}

// logger returns d.Logger, falling back to slog.Default() if unset.
func (d Deps) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// RunBackup executes spec's full lifecycle:
//
//  1. build the service's engine.Repo from spec and d.Config
//  2. EnsureRepo
//  3. exec.pre (a non-zero exit aborts the run, but exec.post still runs)
//  4. stop the container, if spec.Stop and it is running
//  5. filesystem backup, if spec.Paths is non-empty, of the data behind any
//     path that is a symlink
//  6. stream backups, one per spec.Streams
//  7. start the container again, if it was stopped (before retention)
//  8. retention (forget), spec.Retention or the global default, unless it could
//     delete what it should not, see checkHosts and BackupSpec.RetentionHeld
//  9. exec.post, unconditionally, even when ctx has ended; its own failure
//     does not fail the run, but makes the notification a warning
//  10. report the outcome to beacon, both Notify and Report
//
// Every step after the first failure is skipped except exec.post and the
// final outcome report, which always run. The returned error is the first
// failure encountered, if any.
func RunBackup(ctx context.Context, spec *discovery.BackupSpec, d Deps) error {
	start := time.Now()
	log := d.logger()

	out := &runOutcome{}
	if id, err := ulid.New(); err == nil {
		out.runID = id
	} else {
		log.Warn("orchestrator: run id generation failed; per-run state will not be recorded",
			"service", spec.Service, "error", err)
	}

	var runErr error

	repo, err := BuildRepo(spec, d.Config, d.Resolver)
	if err != nil {
		runErr = fmt.Errorf("orchestrator: build repo: %w", err)
	}

	if runErr == nil {
		// Guard the engine's auto-init against a vanished destination: if this
		// service has backed up successfully before, a now-uninitialized
		// repository is a regression to surface, not a first backup to create.
		// The guard is consulted only on the would-init path, inside EnsureRepo.
		service := spec.Service
		stateDir := d.StateDir
		repo.GuardInit = func() error { return guardAutoInit(stateDir, service) }
		if err := d.Engine.EnsureRepo(ctx, repo); err != nil {
			runErr = fmt.Errorf("orchestrator: ensure repo: %w", err)
		}
	}

	if runErr == nil && spec.ExecPre != nil {
		oc, err := runHook(ctx, d.Runtime, spec.ContainerID, spec.ExecPre)
		out.pre = &oc
		if err != nil {
			runErr = fmt.Errorf("orchestrator: pre-hook: %w", err)
		}
	}

	if runErr == nil {
		// From here on spec has the paths that are backed up.
		spec, out.linkErr = discovery.ResolveLinks(spec, d.Config.HostRoots, d.ownPaths(log))
		runErr = runBackupSteps(ctx, spec, repo, d, log, out)
	}

	if spec.ExecPost != nil {
		// Detached from ctx: what exec.pre set up (a lock, a maintenance mode)
		// has to be undone for a cancelled run too.
		post := *spec.ExecPost
		if post.Timeout <= 0 {
			post.Timeout = postHookTimeout
		}
		oc, err := runHook(context.WithoutCancel(ctx), d.Runtime, spec.ContainerID, &post)
		out.post = &oc
		if err != nil {
			log.Warn("orchestrator: post-hook failed", "service", spec.Service, "error", err)
		}
	}

	finished := time.Now()
	reportOutcome(ctx, d, spec, out, runErr, finished.Sub(start), log)

	emitRunRecord(spec, d, log, out, runErr, start, finished)

	return runErr
}

// BuildRepo resolves spec's destination into an engine.Repo: the URL joins
// the named destination's URL with spec.RepoPath, the password closure
// derives from the master secret unless spec.PasswordSecret overrides it, and
// Env resolves every one of the destination's named secrets up front.
//
// The master secret is resolved LAZILY, inside the password closure, every
// time a repo password is actually needed (not once when the Repo is built).
// This is what lets a long-lived daemon self-heal: if the master secret is
// absent when a run starts, that run fails loudly with the load error, but a
// later run succeeds once the secret is present, with no daemon restart. A
// service with an explicit ballast.password-secret override never touches the
// master at all, so it keeps working even while the master is absent (granular
// degradation). Resolution stays off the build path entirely so BuildRepo
// itself never fails on a missing master.
//
// Exported so the daemon's maintenance jobs (prune, check) can build the
// same Repo for a service outside of a full RunBackup.
func BuildRepo(spec *discovery.BackupSpec, cfg *config.Config, resolver secret.Resolver) (engine.Repo, error) {
	dest, ok := cfg.Destinations[spec.Destination]
	if !ok {
		// No destinations at all almost always means the config never loaded
		// (a CLI invocation with no --config and no BALLAST_CONFIG), not a real
		// naming mistake. Say so, rather than the misleading "unknown
		// destination", which reads as if the name were wrong.
		if len(cfg.Destinations) == 0 {
			return engine.Repo{}, fmt.Errorf("orchestrator: no destinations configured (service %q requested destination %q); pass --config or set BALLAST_CONFIG to point at your ballast.yml", spec.Service, spec.Destination)
		}
		names := make([]string, 0, len(cfg.Destinations))
		for n := range cfg.Destinations {
			names = append(names, n)
		}
		sort.Strings(names)
		return engine.Repo{}, fmt.Errorf("orchestrator: unknown destination %q (configured: %s)", spec.Destination, strings.Join(names, ", "))
	}

	env := make(map[string]string, len(dest.Env))
	for envVar, secretName := range dest.Env {
		v, err := resolver(secretName)
		if err != nil {
			return engine.Repo{}, fmt.Errorf("orchestrator: resolve destination secret %q (for %s): %w", secretName, envVar, err)
		}
		env[envVar] = v
	}

	passwordSecret := spec.PasswordSecret
	service := spec.Service
	if err := safename.Name(service); err != nil {
		return engine.Repo{}, fmt.Errorf("orchestrator: invalid service name: %w", err)
	}
	if err := safename.RelPath(spec.RepoPath); err != nil {
		return engine.Repo{}, fmt.Errorf("orchestrator: invalid repo path: %w", err)
	}
	if spec.PasswordSecret != "" {
		if err := safename.Name(spec.PasswordSecret); err != nil {
			return engine.Repo{}, fmt.Errorf("orchestrator: invalid password secret name: %w", err)
		}
	}
	password := func() (string, error) {
		if passwordSecret != "" {
			return resolver(passwordSecret)
		}
		// Resolve the master fresh at call time, not at BuildRepo time, so a
		// daemon that started with no master self-heals once one is present.
		// A load failure (absent or invalid master) surfaces here as the run's
		// failure rather than being cached; it is never swallowed.
		master, err := secret.LoadMaster(resolver)
		if err != nil {
			return "", err
		}
		return secret.DeriveRepoPassword(master, service)
	}

	return engine.Repo{
		URL:      joinRepoURL(dest.URL, spec.RepoPath),
		Password: password,
		Env:      env,
	}, nil
}

// joinRepoURL appends sub as a path segment of base. base carries
// engine-native syntax (a local path or a backend URL like
// "s3:https://host/bucket"); sub is always a plain relative path segment, so
// a simple slash join is sufficient.
func joinRepoURL(base, sub string) string {
	if sub == "" {
		return base
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(sub, "/")
}

// runHook execs hook's command in the container, honoring its Timeout via a
// derived context and its User via ExecSpec.User. The command is run through
// "sh -c" since HookSpec.Command is a single shell command line, not an
// argv. Stdout is drained and discarded; a non-zero exit is returned as an
// error. A hook that outlives its Timeout, or ctx, is given up on and is an
// error too, though its command may keep running in the container.
func runHook(ctx context.Context, rt runtime.Runtime, containerID string, hook *discovery.HookSpec) (hookOutcome, error) {
	start := time.Now()
	oc := hookOutcome{}

	hctx := ctx
	if hook.Timeout > 0 {
		var cancel context.CancelFunc
		hctx, cancel = context.WithTimeout(ctx, hook.Timeout)
		defer cancel()
	}

	handle, err := rt.Exec(hctx, containerID, runtime.ExecSpec{
		Cmd:  []string{"sh", "-c", hook.Command},
		User: hook.User,
	})
	if err != nil {
		oc.exit = 1
		oc.duration = time.Since(start)
		oc.err = fmt.Errorf("exec: %w", err)
		return oc, oc.err
	}

	code, err := execout.Copy(hctx, io.Discard, handle)
	oc.exit = failedExit(code, err)
	oc.duration = time.Since(start)
	oc.err = err
	if code != 0 && !errors.Is(err, execout.ErrUnfinished) {
		oc.err = fmt.Errorf("non-zero exit: %w", err)
	}
	return oc, oc.err
}

// failedExit is the exit code a record carries for a command: its own code,
// or 1 when the command failed without one (it was given up on, or its exit
// could not be read), so a failed command never records exit 0.
func failedExit(code int, err error) int {
	if err != nil && code == 0 {
		return 1
	}
	return clampExit(code)
}

// reportOutcome builds a courier.Notification and courier.Health from runErr
// and hands both to d.Notifier. It runs on a context detached from ctx (with
// its own bounded timeout) so a cancelled run context never suppresses the
// outcome report, and it tolerates a nil Notifier by doing nothing.
//
// spec.NotifySuppress mutes the Notify call only: the Report call (telemetry
// / health push) always runs regardless, since it is not an alert channel.
// On success, spec.NotifyOnSuccess raises the notification from LevelInfo to
// LevelWarning so it surfaces on warn-and-above channels; failures always
// notify at LevelError either way. A run that found its ballast.stop container
// down says so, and is a LevelWarning when it succeeded: a ballast killed in the
// middle of a backup leaves a service down, and a plain "Backup OK" hides that.
// So is one whose exec.post failed, since the service can still be locked or in
// maintenance then, and one that deleted no old snapshots, since they pile up until the reason
// is gone, and one whose own snapshot the policy did not keep.
func reportOutcome(ctx context.Context, d Deps, spec *discovery.BackupSpec, out *runOutcome, runErr error, elapsed time.Duration, log *slog.Logger) {
	if d.Notifier == nil {
		return
	}

	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()

	ok := runErr == nil
	fields := map[string]string{
		"service":  spec.Service,
		"duration": elapsed.Round(time.Second).String(),
	}

	successLevel := courier.LevelInfo
	if spec.NotifyOnSuccess {
		successLevel = courier.LevelWarning
	}

	n := courier.Notification{
		Title:  fmt.Sprintf("Backup OK: %s", spec.Service),
		Body:   fmt.Sprintf("Backup completed for %s in %s.", spec.Service, elapsed.Round(time.Second)),
		Level:  successLevel,
		Fields: fields,
	}
	message := ""
	if !ok {
		n.Title = fmt.Sprintf("Backup FAILED: %s", spec.Service)
		n.Body = fmt.Sprintf("Backup for %s failed after %s: %v", spec.Service, elapsed.Round(time.Second), runErr)
		n.Level = courier.LevelError
		message = runErr.Error()
	}
	title := "Backup OK"
	var warnings []string // in full sentences
	if out.downState != "" {
		title += ", container not running"
		warnings = append(warnings, fmt.Sprintf("The container is not running (%s), and ballast did not start it. An interrupted backup can leave a container stopped. Start it if it should be running.", out.downState))
	}
	if out.post != nil && out.post.err != nil {
		title += ", exec.post failed"
		warnings = append(warnings, fmt.Sprintf("exec.post failed: %v.", out.post.err))
		if out.pre != nil {
			warnings = append(warnings, "The service may still be in the state exec.pre left it in.")
		}
	}
	if len(out.held) > 0 {
		title += ", no old snapshots deleted"
		warnings = append(append(warnings, "No old snapshots were deleted."), out.held...)
	}
	if len(out.overtaken) > 0 {
		title += ", another snapshot has a later time"
		warnings = append(warnings, out.overtaken...)
	}
	if len(warnings) > 0 {
		if ok {
			n.Title = title + ": " + spec.Service
			n.Level = courier.LevelWarning
			n.Body += " " + strings.Join(warnings, " ")
		} else {
			// The error goes last, since a channel cuts the end of a long text.
			n.Body = fmt.Sprintf("Backup for %s failed after %s. %s The backup's error: %v", spec.Service, elapsed.Round(time.Second), strings.Join(warnings, " "), runErr)
		}
	}

	if !spec.NotifySuppress {
		if err := d.Notifier.Notify(nctx, n); err != nil {
			log.Warn("orchestrator: notify failed", "service", spec.Service, "error", err)
		}
	}

	h := courier.Health{
		Name:     spec.Service,
		OK:       ok,
		Message:  message,
		Duration: elapsed,
	}
	if err := d.Notifier.Report(nctx, h); err != nil {
		log.Warn("orchestrator: telemetry report failed", "service", spec.Service, "error", err)
	}
}

// guardAutoInit decides whether the engine may auto-initialize a service's
// repository it has found uninitialized or empty. It is Ballast's regression
// guard against a vanished destination.
//
// Auto-init is correct for a genuinely new service's first backup, but for a
// service that has backed up successfully before it would silently create a
// fresh empty repository over a destination whose backups are gone (the repo
// dir wiped, or the destination now pointing at a fresh empty location),
// destroying the "your backups are gone" signal. So: prior successful runs
// recorded for the service plus a now-uninitialized destination is treated as a
// regression and refused with an error, which rides the normal failure path
// (reportOutcome -> courier.LevelError, "Backup FAILED: <service>"). No prior
// successful runs means a genuinely new service, and it returns nil to
// initialize as before.
//
// The signal is the per-run records under stateDir/runs/<service>/, so it is
// only as reliable as stateDir's persistence: in the deployment stateDir is a
// durable named volume (ballast-state) that outlives container recreation, for
// exactly this reason. With no stateDir configured there is no history to
// consult, so it preserves the original always-init behavior. A catastrophe
// that wipes BOTH the destination AND stateDir cannot be caught by a
// state-based signal; that is an accepted, documented gap of this approach.
//
// If the service's run-record state exists but cannot be read, it fails closed
// (refuses the init): that state only exists once the service has run before,
// so a loud, fixable error is safer than silently re-initializing over what may
// be lost backups.
func guardAutoInit(stateDir, service string) error {
	if stateDir == "" {
		return nil
	}
	n, err := record.CountSuccessfulRuns(stateDir, service)
	if err != nil {
		return fmt.Errorf("destination for %q is missing or empty and its prior-run history under the state directory could not be read (%v); refusing to silently re-initialize", service, err)
	}
	if n > 0 {
		return fmt.Errorf("destination for %q is missing or empty but %d prior successful backup(s) are recorded; refusing to silently re-initialize (investigate the destination: its backups appear to have vanished; if the repository was intentionally moved or reset, clear this service's run records under the state directory to allow a fresh initialize)", service, n)
	}
	return nil
}

// combine joins two errors, dropping whichever is nil, so callers that
// accumulate errors across an unbounded number of steps (streams) don't have
// to special-case the first one.
func combine(a, b error) error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return errors.Join(a, b)
}
