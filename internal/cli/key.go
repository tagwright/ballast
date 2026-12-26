// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/secret"
)

// newKeyCmd builds "ballast key <service>". Deliberately independent of
// buildCommonDeps: it must keep working with only the master secret
// available, with no Docker socket and no running container at all, since
// that is exactly the situation a disaster-recovery run is in.
func newKeyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "key <service>",
		Short: "Print a service's repository password (disaster recovery)",
		Long: `key derives and prints <service>'s restic repository password to stdout,
and nothing else.

This is a DISASTER RECOVERY command. It needs only the master secret
(repo-master-key, resolved the same way the daemon resolves it via
--config/BALLAST_SECRETS_DIR) and works with no Docker socket and no
running container: exactly the situation you're in once the compose stack
that used to run "ballast daemon" for this service is gone.

It is not the password of a service with a ballast.password-secret label. The
repository of such a service opens only with the value of the secret the label
names, which no command can derive. When the service's container is still there,
key warns about it on stderr.

The printed value is a restic repository password: treat it with the same
care you would any other credential. It is what "restic -r <repo>
snapshots" (or any other restic command run by hand) needs as
RESTIC_PASSWORD or RESTIC_PASSWORD_FILE to open the service's repository
directly. Avoid leaving it in shell history or an unencrypted log; prefer
piping straight into RESTIC_PASSWORD_FILE or a password manager over
pasting it somewhere it will linger.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			service := args[0]

			cfg, _, err := loadConfigAndWarn(cfgFile)
			if err != nil {
				return err
			}
			resolver := secret.FileEnvResolver(cfg.SecretsDir)

			master, err := secret.LoadMaster(resolver)
			if err != nil {
				return fmt.Errorf("load master secret: %w", err)
			}

			password, err := secret.DeriveRepoPassword(master, service)
			if err != nil {
				return fmt.Errorf("derive repo password: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), password)
			warnPasswordSecret(cmd.Context(), cfg, service, cmd.ErrOrStderr())
			return nil
		},
	}
}

// warnPasswordSecret says it when a container of service has a password secret,
// because the printed password does not open its repository then. It looks after
// the password is out and says nothing when it cannot look, since the command is
// for a host where the containers, and the socket, can be gone.
func warnPasswordSecret(ctx context.Context, cfg *config.Config, service string, stderr io.Writer) {
	rt, err := buildRuntime(cfg)
	if err != nil {
		return
	}
	defer func() { _ = rt.Close() }()
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	found, err := discoverContainers(ctx, rt, cfg)
	if err != nil {
		return
	}
	for _, c := range found {
		if c.spec.Service == service && c.spec.PasswordSecret != "" {
			fmt.Fprintf(stderr, "warning: this password does not open the repository of container %s. The one that does is in the secret %q, which its ballast.password-secret label names\n",
				c.container.Name, c.spec.PasswordSecret)
		}
	}
}
