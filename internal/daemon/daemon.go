// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package daemon wires every Ballast package together into the long-running
// backup daemon: it loads config, resolves secrets, builds the notifier, the
// runtime, and the engine, runs an initial discovery pass, watches the
// container socket for lifecycle changes, and drives the scheduler until its
// context is cancelled. The CLI calls Run as its daemon
// entry point.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/hostid"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/schedule"
	"github.com/tagwright/ballast/internal/secret"
	"github.com/tagwright/core/runtime"
)

// defaultDockerSocket is used when cfg.Runtime is "docker" and neither
// cfg.Socket nor DOCKER_HOST names a socket path.
const defaultDockerSocket = "/var/run/docker.sock"

// Deps carries run's collaborators. It is the testable seam: Run
// builds Deps from the config file and the environment, then hands off to run;
// a wiring test builds Deps directly with fakes (a core/runtime/runtimetest
// Runtime, a fake engine, a fake clock) and calls run to drive the real
// discover/watch/schedule/backup path with an injected failure, asserting it
// surfaces rather than passing silently.
//
// Everything here is a collaborator the production path constructs from config
// and a test substitutes: the runtime, the backup engine (the "backend-exec"),
// the notifier, and the scheduler clock. The remaining fields (Config, the
// secret Resolver, HostID, the record StateDir, Version) are the resolved
// configuration run threads through to the orchestrator; a test sets them
// directly. The master secret is not carried here: the orchestrator resolves
// it fresh per run through Resolver, so the daemon self-heals if it started
// before the master was provisioned.
type Deps struct {
	Runtime  runtime.Runtime
	Engine   engine.Engine
	Notifier *courier.Beacon
	Clock    func() time.Time // scheduler clock; nil defaults to time.Now

	Config   *config.Config
	Logger   *slog.Logger
	Version  string
	Resolver secret.Resolver
	HostID   string
	StateDir string

	InContainer bool // see orchestrator.Deps
}

// Run wires up every collaborator that cfg asks for, and hands off to run,
// which drives the scheduler and the runtime's lifecycle watch until ctx is
// cancelled. Signal handling belongs to the caller: Run and run only ever
// react to ctx. Run is the production entry point; run is the seam a wiring
// test drives with fakes.
func Run(ctx context.Context, cfg *config.Config, version string, inContainer bool, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}

	// The stable host identity gates run-record writing: without it a record
	// would carry no valid host_id, so if it cannot be resolved recording is
	// left off (StateDir stays empty) rather than writing invalid records.
	// Backups themselves are unaffected.
	hostID, herr := hostid.LoadOrCreate(cfg.StateDir)
	recordStateDir := cfg.StateDir
	if herr != nil {
		logger.Warn("daemon: host identity unavailable; run records disabled", "error", herr)
		recordStateDir = ""
	}

	resolver := secret.FileEnvResolver(cfg.SecretsDir)

	// Informational only: probe the master at startup so an operator sees a
	// clear boot-time warning if it is missing. The value is deliberately not
	// captured or threaded anywhere. The orchestrator resolves the master
	// fresh per run through resolver, so a daemon that started with no master
	// self-heals once one is provisioned, without a restart; only master-
	// derived backups fail in the meantime, and each such run fails loudly.
	if _, merr := secret.LoadMaster(resolver); merr != nil {
		logger.Warn("daemon: no master secret available at startup; master-derived backups will fail until one is provisioned, then self-heal on the next run with no restart (a per-service ballast.password-secret still works meanwhile)",
			"error", merr)
	}

	notifier, err := BuildNotifier(cfg, resolver)
	if err != nil {
		return fmt.Errorf("daemon: build notifier: %w", err)
	}

	rt, err := buildRuntime(cfg)
	if err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	defer func() {
		if err := rt.Close(); err != nil {
			logger.Warn("daemon: close runtime", "error", err)
		}
	}()

	eng := engine.NewRestic("")
	eng.Logger = logger

	return run(ctx, Deps{
		Runtime:  rt,
		Engine:   eng,
		Notifier: notifier,
		Clock:    time.Now,
		Config:   cfg,
		Logger:   logger,
		Version:  version,
		Resolver: resolver,
		HostID:   hostID,
		StateDir: recordStateDir,

		InContainer: inContainer,
	})
}

// run is the daemon's production loop, driven through the injectable Deps seam.
// It builds the scheduler (on d.Clock), runs an initial discovery pass, starts
// the lifecycle watch, and drives the scheduler until ctx is cancelled. It does
// not own d.Runtime's lifecycle: the caller that built the runtime closes it.
func run(ctx context.Context, d Deps) error {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := d.Clock
	if clock == nil {
		clock = time.Now
	}

	schedCfg, err := schedulerConfig(d.Config)
	if err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	schedCfg.Logger = logger

	out := newOutbox(d.Notifier, logger)
	defer out.close()
	schedCfg.OnDrop = func(job schedule.Job) {
		notify(logger, out, courier.LevelError, "Ballast: a scheduled job has ended",
			fmt.Sprintf("%s no longer runs, because its schedule %q has no next run. Change the schedule to bring it back.",
				describeJob(job.Name), job.Schedule))
	}

	for _, w := range d.Config.Warnings {
		logger.Warn("daemon: config: " + w)
	}
	if len(d.Config.Warnings) > 0 {
		notify(logger, out, courier.LevelWarning, "Ballast: problem in the config",
			"ballast has started, but without what does not work in its config:\n"+strings.Join(d.Config.Warnings, "\n"))
	}

	sched, err := schedule.New(schedCfg)
	if err != nil {
		return fmt.Errorf("daemon: build scheduler: %w", err)
	}
	sched.SetClock(clock)

	cfg := workingSchedules(d.Config, sched, logger, out)
	deps := orchestrator.Deps{
		Runtime:  d.Runtime,
		Engine:   d.Engine,
		Config:   cfg,
		Resolver: d.Resolver,
		Notifier: d.Notifier,
		Logger:   logger,
		StateDir: d.StateDir,
		HostID:   d.HostID,
		Version:  d.Version,
		Trigger:  "schedule",

		InContainer: d.InContainer,
	}

	if d.HostID == "" {
		logger.Error("daemon: no host identity, so no scheduled verify runs", "state_dir", cfg.StateDir)
		notify(logger, out, courier.LevelError, "Ballast: no scheduled restore tests",
			fmt.Sprintf("ballast could not read or create the identity of this host in state_dir %q, so no scheduled verify runs and no records are written. Backups go on. Check that ballast can write to that folder and that its host_id file is not damaged, then restart ballast. The log has the error.",
				cfg.StateDir))
	}

	reg := newRegistry()

	if err := discoverAll(ctx, d.Runtime, cfg, reg, sched, deps, logger, out); err != nil {
		return fmt.Errorf("daemon: initial discovery: %w", err)
	}

	scheduleMaintenance(sched, reg, deps, logger, out)

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchLoop(ctx, d.Runtime, cfg, reg, sched, deps, logger, out)
	}()

	sched.Run(ctx)
	<-watchDone

	return nil
}

// describeJob names a scheduler job for a notification.
func describeJob(name string) string {
	switch name {
	case pruneJob:
		return "The scheduled prune"
	case checkJob:
		return "The scheduled integrity check"
	case checkReadDataJob:
		return "The scheduled check that reads the backed-up data"
	}
	if service, ok := strings.CutSuffix(name, verifyJobSuffix); ok {
		return "The scheduled verify of " + service
	}
	return "The scheduled backup of " + name
}

// buildRuntime constructs the Runtime adapter cfg.Runtime selects: Docker
// (the default) or Podman, both talking to a Docker Engine API-compatible
// socket. Podman's own default-socket resolution (the rootless
// XDG_RUNTIME_DIR path, falling back to the rootful system socket) is left
// to runtime.NewPodman when cfg.Socket and CONTAINER_HOST are both unset,
// so that logic lives in one place.
func buildRuntime(cfg *config.Config) (runtime.Runtime, error) {
	var rt runtime.Runtime
	switch cfg.Runtime {
	case "", "docker":
		rt = runtime.NewDocker(dockerSocket(cfg))
	case "podman":
		rt = runtime.NewPodman(podmanSocket(cfg))
	default:
		return nil, fmt.Errorf("unknown runtime %q, want \"docker\" or \"podman\"", cfg.Runtime)
	}
	if err := requireRuntimeCapabilities(rt); err != nil {
		_ = rt.Close()
		return nil, err
	}
	return rt, nil
}

// requireRuntimeCapabilities fails loudly at daemon startup when the runtime
// adapter lacks an optional capability the scheduled verify path needs:
// Provisioner (throwaway containers, volumes, networks) and NetworkInspector
// (confirming a throwaway network is internal before the record attests
// isolation). The concrete Docker and Podman adapters always satisfy both (the
// compile-time assertions in internal/cli pin that for the whole module), so
// this only fires if a ballast-side wrapper drops one of the optional methods,
// surfacing the skew once, by name, at boot -- the airlock daemon uses the same
// startup pattern for its own NetworkInspector requirement. It guards
// against a future wrapper only.
func requireRuntimeCapabilities(rt runtime.Runtime) error {
	if _, ok := rt.(runtime.Provisioner); !ok {
		return fmt.Errorf("runtime %T does not implement runtime.Provisioner (PullImage/CreateContainer/CreateNetwork/CreateVolume and teardown), which ballast verify container and stream-restore modes require", rt)
	}
	if _, ok := rt.(runtime.NetworkInspector); !ok {
		return fmt.Errorf("runtime %T does not implement runtime.NetworkInspector (ListNetworks), which ballast verify needs to confirm throwaway network isolation", rt)
	}
	return nil
}

// dockerSocket resolves the Docker API socket path: cfg.Socket if set,
// otherwise DOCKER_HOST (with a "unix://" scheme prefix stripped, since
// NewDocker wants a bare path), otherwise the conventional default.
func dockerSocket(cfg *config.Config) string {
	if cfg.Socket != "" {
		return cfg.Socket
	}
	if v := os.Getenv("DOCKER_HOST"); v != "" {
		return strings.TrimPrefix(v, "unix://")
	}
	return defaultDockerSocket
}

// podmanSocket resolves the Podman API socket path: cfg.Socket if set,
// otherwise CONTAINER_HOST (with a "unix://" scheme prefix stripped, the
// same convention podman-remote itself uses), otherwise empty, which tells
// runtime.NewPodman to fall back to its own rootless/rootful default.
func podmanSocket(cfg *config.Config) string {
	if cfg.Socket != "" {
		return cfg.Socket
	}
	if v := os.Getenv("CONTAINER_HOST"); v != "" {
		return strings.TrimPrefix(v, "unix://")
	}
	return ""
}

// schedulerConfig maps cfg onto schedule.Config: cfg.Window is a single
// "HH:MM-HH:MM" string (per the label grammar's Fork 6) that schedule.Config
// wants split into its two clock-time bounds. cfg.Splay carries straight
// through: both are a *bool defaulting to "splay on" when nil, and cfg has
// already been through config.Load's applyDefaults by the time Run calls
// this, so cfg.Splay is never actually nil here in practice.
func schedulerConfig(cfg *config.Config) (schedule.Config, error) {
	var start, end string
	if cfg.Window != "" {
		parts := strings.SplitN(cfg.Window, "-", 2)
		if len(parts) != 2 {
			return schedule.Config{}, fmt.Errorf("invalid window %q, want HH:MM-HH:MM", cfg.Window)
		}
		start, end = parts[0], parts[1]
	}

	return schedule.Config{
		WindowStart: start,
		WindowEnd:   end,
		Concurrency: cfg.Concurrency,
		Splay:       cfg.Splay,
	}, nil
}
