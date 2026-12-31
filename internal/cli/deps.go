// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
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

// loadConfigAndWarn is loadConfig for every command but the daemon, which has its
// own way to say what in the config does not work. Here it goes to the log.
func loadConfigAndWarn(configPath string) (*config.Config, *slog.Logger, error) {
	cfg, logger, err := loadConfig(configPath)
	if err != nil {
		return nil, nil, err
	}
	for _, w := range cfg.Warnings {
		logger.Warn("config: " + w)
	}
	return cfg, logger, nil
}

// buildCommonDeps loads configPath and wires up the logger, secret
// resolver, Docker runtime, and restic engine, exactly as the daemon does.
// The master secret is not loaded here: BuildRepo resolves it lazily through
// the resolver only when a master-derived repo password is actually needed,
// so a missing master is never an error at wiring time (and a per-service
// ballast.password-secret works with no master at all).
func buildCommonDeps(configPath string) (*commonDeps, error) {
	cfg, logger, err := loadConfigAndWarn(configPath)
	if err != nil {
		return nil, err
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

// inContainer reports whether ballast runs in a container. The image we ship says
// so itself, with this variable in its Dockerfile. A container that was made from
// another image and does not set it counts as a host.
func inContainer() bool {
	yes, _ := strconv.ParseBool(os.Getenv("BALLAST_IN_CONTAINER"))
	return yes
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
// runtime_unavailable inconclusive that reads like a data problem. It guards
// against a future wrapper only: a files-mode verify never touches a provisioner,
// so it says nothing about one that fails.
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

// candidate is a container with ballast labels, as discovery sees it.
type candidate struct {
	container runtime.Container
	spec      *discovery.BackupSpec
	err       error // what is wrong with its labels, and spec is then not fit for a backup
}

// discoverContainers returns every container with ballast labels, running or
// not. One made by "docker compose run" is left out, as it is by the daemon.
func discoverContainers(ctx context.Context, rt runtime.Runtime, cfg *config.Config) ([]candidate, error) {
	containers, err := rt.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var found []candidate
	for _, c := range containers {
		spec, _, err := discovery.Discover(c, cfg)
		if spec != nil && !discovery.IsOneOff(c) {
			found = append(found, candidate{container: c, spec: spec, err: err})
		}
	}
	return found, nil
}

// named returns the containers of found that count for service. A stopped one
// counts only when none with the name runs.
func named(found []candidate, service string) []candidate {
	var running, stopped []candidate
	for _, c := range found {
		switch {
		case c.spec.Service != service:
		case orchestrator.Running(c.container.State):
			running = append(running, c)
		default:
			stopped = append(stopped, c)
		}
	}
	if len(running) > 0 {
		return running
	}
	return stopped
}

// oneRuns reports whether what named returned are containers that run.
func oneRuns(cs []candidate) bool {
	return len(cs) > 0 && orchestrator.Running(cs[0].container.State)
}

// byEnable splits found into the containers that ask for a backup and those that
// never did and are only in it for a label that ballast does not know.
func byEnable(found []candidate) (asked, never []candidate) {
	for _, c := range found {
		if discovery.HasEnable(c.container) {
			asked = append(asked, c)
		} else {
			never = append(never, c)
		}
	}
	return asked, never
}

// findService returns the container of service, or nil when there is none. More
// than one is an error that lists them. A container whose labels do not work
// comes back with an error too, unless another one has the name: the daemon leaves
// out a container that does not work, or that never asked for a backup, and backs
// up the other. A running one that does not work still counts for more than a
// stopped one that does, so that no command takes a stale copy for the service.
func findService(ctx context.Context, d *commonDeps, service string) (*candidate, error) {
	found, err := discoverContainers(ctx, d.Runtime, d.Config)
	if err != nil {
		return nil, err
	}
	asked, never := byEnable(found)
	same := named(asked, service)
	if len(same) == 0 {
		same = named(never, service)
	}
	if working := slices.DeleteFunc(slices.Clone(same), func(c candidate) bool { return c.err != nil }); len(working) > 0 {
		same = working
	}
	switch len(same) {
	case 0:
		return nil, nil
	case 1:
		if same[0].err != nil {
			return &same[0], fmt.Errorf("service %q was found in container %s, but its labels do not work: %w", service, same[0].container.Name, same[0].err)
		}
		// Not an error, or a container of another project with a stray label could
		// keep a stopped service from its backup.
		if other := named(never, service); !oneRuns(same) && oneRuns(other) {
			d.Logger.Warn("using a stopped container for this service. One that runs has the same service name, and is skipped because of its labels",
				"service", service, "stopped", same[0].container.Name, "running", containerNames(other), "labels", other[0].err)
		}
		return &same[0], nil
	default:
		return nil, fmt.Errorf("%d containers have the service name %q: %s. Set ballast.name on all but one of them, or stop the ones you do not mean", len(same), service, containerNames(same))
	}
}

// containerNames lists containers for a message, with the state of each.
func containerNames(cs []candidate) string {
	names := make([]string, len(cs))
	for i, c := range cs {
		names[i] = fmt.Sprintf("%s (%s)", c.container.Name, c.container.State)
	}
	return strings.Join(names, ", ")
}

// requireService is findService for a command that needs the container.
func requireService(ctx context.Context, d *commonDeps, service string) (*candidate, error) {
	c, err := findService(ctx, d, service)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("service %q not found: no container has ballast.enable=true and this service name", service)
	}
	return c, nil
}

// discoverServices returns the spec of every service, for the commands that show
// all of them. What it leaves out, and names that more than one container has,
// it says on stderr. skipped counts the services it left out.
func discoverServices(ctx context.Context, d *commonDeps, stderr io.Writer) (specs []*discovery.BackupSpec, skipped int, err error) {
	found, err := discoverContainers(ctx, d.Runtime, d.Config)
	if err != nil {
		return nil, 0, err
	}
	asked, never := byEnable(found)
	seen := make(map[string]bool)
	for _, c := range found {
		service := c.spec.Service
		if seen[service] {
			continue
		}
		seen[service] = true

		same, other := named(asked, service), named(never, service)
		if oneRuns(same) && !oneRuns(other) {
			other = nil // a leftover, which counts no more than one with the label would
		}
		var working []candidate
		for _, c := range slices.Concat(same, other) {
			if c.err != nil {
				skipped++
				fmt.Fprintf(stderr, "skipped service %q (container %s), its labels do not work: %v\n", service, c.container.Name, c.err)
				continue
			}
			working = append(working, c)
			specs = append(specs, c.spec)
		}
		if len(working) > 1 {
			fmt.Fprintf(stderr, "%d containers have the service name %q, and the daemon backs up only one of them: %s\n", len(working), service, containerNames(working))
		}
	}
	return specs, skipped, nil
}

// repoID names a service's repository as <destination>:<repo path>.
func repoID(spec *discovery.BackupSpec) string { return spec.Destination + ":" + spec.RepoPath }

// repoFlags are the flags with which "ballast restore", "ballast snapshots" and
// "ballast check" name a repository. One that is given counts for more than the
// labels of the service's container, and is all there is once that container is
// gone.
type repoFlags struct {
	destination, repoPath, passwordSecret string
}

func (f *repoFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.destination, "destination", "", "named destination from ballast.yml, used instead of the one in the container's labels")
	cmd.Flags().StringVar(&f.repoPath, "repo-path", "", "repository sub-path in the destination, used instead of the one in the container's labels (default: the service name)")
	cmd.Flags().StringVar(&f.passwordSecret, "password-secret", "", "name of the secret that holds the repository password, for a service with ballast.password-secret whose container is gone (a name, never the password itself)")
}

// notEmpty refuses a flag that is given without a value, as from a shell variable
// that is not set. Read as "not given", it would lead to another repository or
// snapshot than the one the person means.
func notEmpty(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		if f := cmd.Flags().Lookup(name); f.Changed && f.Value.String() == "" {
			return fmt.Errorf("--%s is empty", name)
		}
	}
	return nil
}

// lookupTimeout bounds the look at the containers in a command that can do
// without them.
const lookupTimeout = 10 * time.Second

// resolveRepo resolves the repository of service, the same way for "ballast
// snapshots", "ballast restore" and "ballast check". The labels of the service's
// container name it, exactly as for a scheduled backup, and each flag that is
// given replaces what they say. With --destination the command does not need the
// container, so it goes on when there is none, or when its labels cannot be read.
// stderr gets every way in which the repository is not the one of the labels.
//
// spec says which repository that is, and which container, if there is one. It
// has nothing else of the labels.
func resolveRepo(ctx context.Context, d *commonDeps, service string, flags repoFlags, stderr io.Writer) (spec *discovery.BackupSpec, repo engine.Repo, err error) {
	lookup, cancel := ctx, context.CancelFunc(func() {})
	if flags.destination != "" {
		lookup, cancel = context.WithTimeout(ctx, lookupTimeout)
	}
	defer cancel()
	c, err := findService(lookup, d, service)
	switch {
	case ctx.Err() != nil:
		return nil, engine.Repo{}, ctx.Err()
	case flags.destination == "" && err != nil:
		return nil, engine.Repo{}, fmt.Errorf("%w. To name the repository yourself, pass --destination (and --repo-path, if it is not the service name)", err)
	case flags.destination == "" && c == nil:
		return nil, engine.Repo{}, fmt.Errorf(
			"service %q not found via Docker discovery; pass --destination (and --repo-path, if it differs from the service name) for disaster recovery",
			service)
	}

	if flags.passwordSecret != "" {
		// The error does not repeat the value, which can be a password given by
		// mistake.
		if _, err := d.Resolver(flags.passwordSecret); err != nil {
			return nil, engine.Repo{}, fmt.Errorf("--password-secret: ballast cannot read a secret of that name in %s or from the environment. The flag takes the name of a secret, not the password", d.Config.SecretsDir)
		}
	}

	spec = &discovery.BackupSpec{Service: service}
	if c != nil {
		spec.Project, spec.ContainerID, spec.ContainerName = c.spec.Project, c.spec.ContainerID, c.spec.ContainerName
		spec.Destination, spec.RepoPath, spec.PasswordSecret = c.spec.Destination, c.spec.RepoPath, c.spec.PasswordSecret
	}
	labels := *spec
	spec.Destination = cmp.Or(flags.destination, spec.Destination)
	// The same repository in another spelling, as "/app" for "app", is no other one.
	if path := strings.Trim(flags.repoPath, "/"); flags.repoPath != "" && (spec.RepoPath == "" || path != strings.Trim(spec.RepoPath, "/")) {
		spec.RepoPath = cmp.Or(path, "/") // "/" is the destination itself
	}
	spec.RepoPath = cmp.Or(spec.RepoPath, service)
	spec.PasswordSecret = cmp.Or(flags.passwordSecret, spec.PasswordSecret)

	if err != nil {
		fmt.Fprintf(stderr, "warning: %v\nusing repository %s, as the flags say\n", err, repoID(spec))
		if spec.PasswordSecret == "" {
			fmt.Fprintln(stderr, "if the service has ballast.password-secret, name that secret with --password-secret")
		}
	} else if c != nil && repoID(spec) != repoID(&labels) {
		fmt.Fprintf(stderr, "using repository %s, as the flags say, and not %s from the labels of container %s\n", repoID(spec), repoID(&labels), c.container.Name)
	}
	if c != nil && spec.PasswordSecret != labels.PasswordSecret {
		fmt.Fprintf(stderr, "using the password in secret %q, as --password-secret says, and not the one the labels of container %s point to\n", spec.PasswordSecret, c.container.Name)
	}

	repo, err = orchestrator.BuildRepo(spec, d.Config, d.Resolver)
	return spec, repo, err
}
