// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/daemon"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/secret"
	"github.com/tagwright/core/runtime"
)

// defaultDockerSocket is used when cfg.Runtime is "docker" and neither
// cfg.Socket nor DOCKER_HOST names a socket, matching internal/daemon's own
// default.
const defaultDockerSocket = "/var/run/docker.sock"

// commonDeps holds the collaborators every subcommand except "daemon" and
// "key" needs: both of those build their own, narrower set (daemon.Run
// wires itself up internally; key needs only the master secret, and must
// keep working with no Docker socket at all).
type commonDeps struct {
	Config   *config.Config
	Resolver secret.Resolver
	Runtime  runtime.Runtime
	Engine   engine.Engine
	Notifier *courier.Beacon
	Logger   *slog.Logger
}

// buildCommonDeps loads configPath and wires up the logger, secret
// resolver, Docker runtime, and restic engine, exactly as the daemon does.
// The master secret is not loaded here: BuildRepo resolves it lazily through
// the resolver only when a master-derived repo password is actually needed,
// so a missing master is never an error at wiring time (and a per-service
// ballast.password-secret works with no master at all).
func buildCommonDeps(configPath string) (*commonDeps, error) {
	logger, err := newLogger()
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	resolver := secret.FileEnvResolver(cfg.SecretsDir)

	rt, err := buildRuntime(cfg)
	if err != nil {
		return nil, fmt.Errorf("build runtime: %w", err)
	}

	eng := engine.NewRestic("")
	eng.Logger = logger

	return &commonDeps{
		Config:   cfg,
		Resolver: resolver,
		Runtime:  rt,
		Engine:   eng,
		Logger:   logger,
	}, nil
}

// withNotifier builds d.Notifier from d.Config, for the one command
// ("backup") whose run should report its outcome through the same channels
// a scheduled daemon run would. It calls internal/daemon's BuildNotifier
// directly rather than duplicating that wiring here, so the CLI and the
// daemon can never drift apart on how a config maps onto beacon's types.
func (d *commonDeps) withNotifier() error {
	notifier, err := daemon.BuildNotifier(d.Config, d.Resolver)
	if err != nil {
		return fmt.Errorf("build notifier: %w", err)
	}
	d.Notifier = notifier
	return nil
}

// buildRuntime constructs the Runtime adapter cfg.Runtime selects, the same
// way internal/daemon.buildRuntime does: Docker (the default) or Podman,
// both talking to a Docker Engine API-compatible socket. Duplicated rather
// than exported from internal/daemon, since that package's Run is meant to
// be the daemon's single self-contained wiring path.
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

// The concrete Docker and Podman runtime adapters must satisfy every optional
// capability ballast's verify path relies on. These compile-time assertions
// pin that: if a future core drops Provisioner or NetworkInspector from either
// adapter, ballast stops compiling here rather than degrading silently at run
// time. This is the version-skew guard behind requireRuntimeCapabilities.
var (
	_ runtime.Runtime          = (*runtime.DockerRuntime)(nil)
	_ runtime.Provisioner      = (*runtime.DockerRuntime)(nil)
	_ runtime.NetworkInspector = (*runtime.DockerRuntime)(nil)
	_ runtime.Runtime          = (*runtime.PodmanRuntime)(nil)
	_ runtime.Provisioner      = (*runtime.PodmanRuntime)(nil)
	_ runtime.NetworkInspector = (*runtime.PodmanRuntime)(nil)
)

// requireRuntimeCapabilities fails loudly, at the point the runtime is built,
// when the adapter does not provide the optional capabilities ballast's verify
// path needs: Provisioner (standing up throwaway containers, volumes, and
// networks) and NetworkInspector (confirming a throwaway network is internal
// before the record attests isolation). The concrete Docker and Podman adapters
// always satisfy both -- the compile-time assertions above pin that -- so this
// can only fire if a ballast-side wrapper drops one of the optional methods,
// surfacing the skew once, by name, at startup, instead of as a per-verify
// runtime_unavailable inconclusive that reads like a data problem. It would NOT
// have caught #896, whose failing record was files mode and never touched a
// provisioner; it is the defensive fix for a future wrapper.
func requireRuntimeCapabilities(rt runtime.Runtime) error {
	if _, ok := rt.(runtime.Provisioner); !ok {
		return fmt.Errorf("runtime %T does not implement runtime.Provisioner (PullImage/CreateContainer/CreateNetwork/CreateVolume and teardown), which ballast verify container and stream-restore modes require", rt)
	}
	if _, ok := rt.(runtime.NetworkInspector); !ok {
		return fmt.Errorf("runtime %T does not implement runtime.NetworkInspector (ListNetworks), which ballast verify needs to confirm throwaway network isolation", rt)
	}
	return nil
}

// dockerSocket resolves the Docker API socket path the same way
// internal/daemon.dockerSocket does: cfg.Socket if set, otherwise
// DOCKER_HOST (with a "unix://" scheme prefix stripped, since
// runtime.NewDocker wants a bare path), otherwise the conventional default.
// Duplicated rather than exported from internal/daemon, since that
// package's Run is meant to be the daemon's single self-contained wiring
// path.
func dockerSocket(cfg *config.Config) string {
	if cfg.Socket != "" {
		return cfg.Socket
	}
	if v := os.Getenv("DOCKER_HOST"); v != "" {
		return strings.TrimPrefix(v, "unix://")
	}
	return defaultDockerSocket
}

// podmanSocket resolves the Podman API socket path the same way
// internal/daemon.podmanSocket does: cfg.Socket if set, otherwise
// CONTAINER_HOST (with a "unix://" scheme prefix stripped), otherwise
// empty, which tells runtime.NewPodman to fall back to its own
// rootless/rootful default.
func podmanSocket(cfg *config.Config) string {
	if cfg.Socket != "" {
		return cfg.Socket
	}
	if v := os.Getenv("CONTAINER_HOST"); v != "" {
		return strings.TrimPrefix(v, "unix://")
	}
	return ""
}

// discoverService lists rt's containers and returns the BackupSpec for the
// one whose discovered service name equals service. It returns a nil spec
// and a nil error if no container currently resolves to that service name
// (not opted in, or the container simply doesn't exist right now): that is
// the normal disaster-recovery case, and the caller is expected to fall
// back to explicit --destination/--repo-path flags rather than treat it as
// a failure.
func discoverService(ctx context.Context, rt runtime.Runtime, cfg *config.Config, service string) (*discovery.BackupSpec, error) {
	containers, err := rt.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	for _, c := range containers {
		spec, _, err := discovery.Discover(c, cfg)
		if spec != nil && spec.Service == service {
			return spec, err
		}
	}
	return nil, nil
}

// discoverAllServices lists rt's containers and returns the BackupSpec for
// every one that is currently discoverable and enabled. A discovery
// validation error on one container does not stop the others (the daemon's
// own discovery pass is what alerts on that); it is simply dropped here, so
// one misconfigured service never blanks out "ballast snapshots" for every
// other one.
func discoverAllServices(ctx context.Context, rt runtime.Runtime, cfg *config.Config) ([]*discovery.BackupSpec, error) {
	containers, err := rt.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	var specs []*discovery.BackupSpec
	for _, c := range containers {
		spec, _, err := discovery.Discover(c, cfg)
		if spec != nil && err == nil {
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

// resolveRepo resolves the repository for service, the same way for both
// "ballast snapshots" and "ballast restore": if the service's container is
// currently discoverable, its own spec builds the repository, exactly as a
// scheduled backup would build it. Otherwise destFlag and repoPathFlag (the
// command's --destination and --repo-path flags) build a synthetic spec
// directly, which is what makes these commands usable for disaster recovery
// once the container, and its labels, are gone.
func resolveRepo(ctx context.Context, d *commonDeps, service, destFlag, repoPathFlag string) (engine.Repo, error) {
	spec, err := discoverService(ctx, d.Runtime, d.Config, service)
	if err != nil {
		return engine.Repo{}, fmt.Errorf("discover service %q: %w", service, err)
	}

	if spec == nil {
		if destFlag == "" {
			return engine.Repo{}, fmt.Errorf(
				"service %q not found via Docker discovery; pass --destination (and --repo-path, if it differs from the service name) for disaster recovery",
				service)
		}
		repoPath := repoPathFlag
		if repoPath == "" {
			repoPath = service
		}
		spec = &discovery.BackupSpec{
			Service:     service,
			Destination: destFlag,
			RepoPath:    repoPath,
		}
	}

	return orchestrator.BuildRepo(spec, d.Config, d.Resolver)
}
