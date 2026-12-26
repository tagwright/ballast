// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/engine"
)

// newRestoreCmd builds "ballast restore <service>".
func newRestoreCmd() *cobra.Command {
	var (
		snapshotID string
		target     string
		include    []string
		flags      repoFlags
	)

	cmd := &cobra.Command{
		Use:   "restore <service>",
		Short: "Restore a snapshot",
		Long: `restore restores one snapshot of <service>'s repository into --target.

The repository is the one the ballast.* labels of the service's container name,
as for a scheduled backup and for "ballast snapshots". --destination, --repo-path
and --password-secret each replace what the labels say, and stderr says so. With
--destination this also works once the container, and its labels, are gone.

A backup saves the files of a service and each of its dumps as snapshots of
their own. "latest" is the newest snapshot of the files, and "stream=<id>" the
newest dump of that stream. When the repository holds dumps only, "latest"
restores the newest of them and says so on stderr. An id is taken as it is.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			service := args[0]
			if err := notEmpty(cmd, "snapshot", "destination", "repo-path", "password-secret"); err != nil {
				return err
			}

			d, err := buildCommonDeps(cfgFile)
			if err != nil {
				return err
			}
			defer func() { _ = d.Runtime.Close() }()

			ctx := cmd.Context()
			repo, err := resolveRepo(ctx, d, service, flags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			id, err := chooseSnapshot(ctx, d.Engine, repo, service, snapshotID, cmd.ErrOrStderr())
			if err != nil {
				return fmt.Errorf("restore %q: %w", service, err)
			}

			req := engine.RestoreRequest{
				Repo:       repo,
				SnapshotID: id,
				Target:     target,
				Include:    include,
			}
			if err := d.Engine.Restore(ctx, req); err != nil {
				return fmt.Errorf("restore %q: %w", service, err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "restored %s (snapshot %s) to %s\n", service, id, target)
			return nil
		},
	}

	cmd.Flags().StringVar(&snapshotID, "snapshot", "latest", `snapshot to restore: an ID, "latest", or "stream=<id>" for the newest dump of a stream`)
	cmd.Flags().StringVar(&target, "target", "", "destination directory to restore into (required)")
	cmd.Flags().StringArrayVar(&include, "include", nil, "restore only paths matching this pattern (repeatable)")
	flags.add(cmd)
	_ = cmd.MarkFlagRequired("target")

	return cmd
}

// chooseSnapshot returns what restic is given for the snapshot asked for. An ID
// stays as it is. "latest" and "stream=<id>" become the ID of the newest snapshot
// of that kind, because restic's own "latest" is the newest of any kind. A path
// after "latest", as in restic's "latest:/data", stays.
func chooseSnapshot(ctx context.Context, eng engine.Engine, repo engine.Repo, service, asked string, stderr io.Writer) (string, error) {
	kind, path := asked, ""
	if name, rest, ok := strings.Cut(asked, ":"); name == "latest" {
		kind = "fs"
		if ok {
			path = ":" + rest
		}
	} else if !strings.HasPrefix(asked, "stream=") {
		return asked, nil
	}

	snaps, err := eng.Snapshots(ctx, repo)
	if err != nil {
		return "", err
	}
	if len(snaps) == 0 {
		return "", errors.New("the repository has no snapshots")
	}
	var kinds []string
	for _, s := range snaps {
		if k := s.Kind(); k != "" && !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	slices.Sort(kinds)

	is := func(k string) bool { return k == kind }
	s, ok := engine.Latest(snaps, is)
	switch {
	case ok && is(s.Kind()):
	case ok && kind == "fs":
		fmt.Fprintf(stderr, "no snapshot of %s says whether it holds files or a dump. Restoring the newest, %s of %s\n",
			service, shortID(s.ID), s.Time.Format(time.RFC3339))
	case kind == "fs":
		s, _ = engine.Latest(snaps, func(k string) bool { return k != "" })
		fmt.Fprintf(stderr, "no snapshot of %s holds files. Restoring its newest dump, %s of %s (%s). The repository holds: %s. Name one with --snapshot\n",
			service, shortID(s.ID), s.Time.Format(time.RFC3339), s.Kind(), strings.Join(kinds, ", "))
	default:
		return "", fmt.Errorf("no snapshot in the repository is tagged %s, only these: %s", kind, strings.Join(kinds, ", "))
	}
	return s.ID + path, nil
}
