// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/daemon"
)

// newDaemonCmd builds "ballast daemon", the long-running service. It is
// the container's default command: daemon.Run does the rest of its wiring
// (secrets, notifier, runtime, engine, scheduler), so this command only needs to
// load the config, build the logger and call it with the command's context,
// which Execute ends on SIGINT or SIGTERM. version is threaded through so the
// daemon can stamp run records with ballast_version.
func newDaemonCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the Ballast backup daemon",
		Long: `daemon runs Ballast's long-running service: it loads config, discovers
containers opted in via their ballast.* (or tagwright.backup.*) labels,
watches the container runtime for lifecycle changes, and drives each
service's backup schedule until it receives SIGINT or SIGTERM.

This is the container's default command.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, logger, err := loadConfig(cfgFile)
			if err != nil {
				return err
			}

			// Execute stops listening at the first signal. The daemon goes on
			// catching the ones after it, so that none of them ends it while
			// it still has a stopped container to start. What limits its
			// cleanup is the grace period of whoever is stopping it.
			signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGTERM)

			return daemon.Run(cmd.Context(), cfg, version, inContainer(), logger)
		},
	}
}
