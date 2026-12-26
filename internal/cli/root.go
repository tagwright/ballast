// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package cli builds Ballast's Cobra command tree and is the CLI's only
// entry point: cmd/ballast/main.go calls Execute and does nothing else.
//
// Cobra is used specifically for two properties: it generates shell
// completion for every command and flag it knows about (the "completion"
// subcommand, added automatically), and it derives --help text straight
// from the command and flag definitions below, so help can never drift out
// of sync with the actual options the way a hand-rolled usage string can.
//
// The command tree:
//
//	ballast daemon              run the long-running service (the
//	                             container's default command)
//	ballast version              print the build version
//	ballast identity             print this host's stable host_id
//	ballast key <service>        print a service's repository password
//	                             (disaster recovery)
//	ballast snapshots [service]  list snapshots
//	ballast restore <service>    restore a snapshot
//	ballast backup <service>     force a backup now
//	ballast verify <service>     prove a snapshot restores
//	ballast check <service>      check a repository's integrity
//	ballast inventory            list the discovered service inventory
//
// Every subcommand except "daemon" and "key" shares a small set of
// collaborators (config, secret resolver, Docker runtime, restic engine)
// built once by buildCommonDeps in deps.go, rather than each command
// re-deriving its own wiring.
package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/config"
)

// cfgFile and logLevel back the root command's persistent flags. Cobra
// commands are typically small, long-lived singletons, so package-level
// vars bound by pflag are the idiomatic way to thread persistent flags
// through to every subcommand's RunE without passing them explicitly.
var (
	cfgFile  string
	logLevel string
)

// Execute builds the command tree and runs it against os.Args. version is
// the build-time version string (see cmd/ballast/main.go), reported by
// both "ballast version" and the auto-generated "ballast --version" flag.
//
// Every command runs under a context that SIGINT or SIGTERM ends, so an
// interrupted one cleans up first: restic removes its lock, a stopped
// container is started again, a verify destroys its scratch. The handler goes
// away with the first signal, so a second one kills a command at once. The
// daemon keeps its own, see newDaemonCmd.
//
// SIGHUP is caught and dropped. restic asks whether the process that made a
// lock on this host name is still there by sending it SIGHUP, and after a hard
// kill and a restart the id in an old lock can be ballast's own. It is caught
// and not ignored, because children inherit an ignored signal.
func Execute(version string) error {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	return newRootCmd(version).ExecuteContext(ctx)
}

// newRootCmd builds the root "ballast" command and attaches every
// subcommand. Cobra adds its own "completion" and "help" subcommands, and
// (because Version is set below) a "--version" flag, automatically: none
// of those are hand-rolled here.
func newRootCmd(version string) *cobra.Command {
	root := &cobra.Command{
		Use:   "ballast",
		Short: "Ballast is a label-driven backup daemon for Docker Compose services.",
		Long: `Ballast watches a container runtime for services opted in via ballast.*
(or tagwright.backup.*) labels, and backs each one up on its own schedule
through a pluggable engine (restic first). The daemon is the normal way to
run it; the other subcommands cover disaster recovery and one-off runs.`,
		Version:      version,
		SilenceUsage: true,
		// Resolve the config path once, before any subcommand runs, so a bare
		// --config falls back to $BALLAST_CONFIG. This is what lets a
		// `docker exec` into the daemon container (which inherits the
		// container's environment, including BALLAST_CONFIG) reach the same
		// ballast.yml the daemon uses, without repeating --config on every
		// command. No subcommand defines its own PersistentPreRunE, so this one
		// runs for all of them.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			cfgFile = resolveConfigPath(cfgFile)
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	root.SetVersionTemplate("ballast {{.Version}}\n")

	root.PersistentFlags().StringVar(&cfgFile, "config", "", "path to ballast.yml (default: $BALLAST_CONFIG, else none / env-only operation)")
	root.PersistentFlags().StringVar(&logLevel, "log-level", "info", "log level: debug, info, warn, error")

	root.AddCommand(newVersionCmd(version))
	root.AddCommand(newIdentityCmd())
	root.AddCommand(newDaemonCmd(version))
	root.AddCommand(newKeyCmd())
	root.AddCommand(newSnapshotsCmd())
	root.AddCommand(newRestoreCmd())
	root.AddCommand(newBackupCmd(version))
	root.AddCommand(newVerifyCmd(version))
	root.AddCommand(newCheckCmd(version))
	root.AddCommand(newInventoryCmd())

	return root
}

// resolveConfigPath picks the ballast.yml path to load: the explicit --config
// flag value if given, otherwise the BALLAST_CONFIG environment variable, and
// otherwise empty (env-only operation, unchanged). Factored out so the flag-vs-
// env precedence is unit-testable without executing the whole command tree.
func resolveConfigPath(flag string) string {
	if flag != "" {
		return flag
	}
	return os.Getenv("BALLAST_CONFIG")
}

// newVersionCmd prints the same "ballast <version>" line the pre-Cobra CLI
// printed for "version", "--version", and "-v". The auto-generated
// "ballast --version" flag (see Version above) is templated to match it.
func newVersionCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the ballast version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintf(cmd.OutOrStdout(), "ballast %s\n", version)
			return nil
		},
	}
}

// loadConfig loads the config at path and builds the logger it asks for. It is
// the only place where a command reads its config, because one that comes through
// a pipe is empty the second time.
func loadConfig(path string) (*config.Config, *slog.Logger, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, nil, fmt.Errorf("load config: %w", err)
	}
	logger, err := newLogger(cfg.Log.Format)
	if err != nil {
		return nil, nil, err
	}
	return cfg, logger, nil
}

// newLogger builds a slog.Logger from the --log-level persistent flag and the
// config's log.format (default "text", or "json"), writing to stderr so stdout
// stays free for command output that's meant to be captured or piped (snapshot
// listings, restore confirmations, "ballast key", and the "backup --json" run
// record).
func newLogger(format string) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(logLevel)); err != nil {
		return nil, fmt.Errorf("invalid --log-level %q: %w", logLevel, err)
	}

	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	if format == "json" {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		handler = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(handler), nil
}
