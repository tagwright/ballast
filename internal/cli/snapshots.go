// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/orchestrator"
)

// newSnapshotsCmd builds "ballast snapshots [service]".
func newSnapshotsCmd() *cobra.Command {
	var flags repoFlags

	cmd := &cobra.Command{
		Use:   "snapshots [service]",
		Short: "List snapshots",
		Long: `snapshots lists restic snapshots for one service, or for every currently
discoverable enabled service if no service is named.

The repository is the one the ballast.* labels of the service's container name,
as for a scheduled backup and for "ballast restore". --destination, --repo-path
and --password-secret each replace what the labels say, and stderr says so. With
--destination this also works once the container, and its labels, are gone.

With no service argument, only currently discoverable services are listed: there
is no label-free way to enumerate services that no longer exist. A repository
that cannot be listed, and a service that is skipped because its labels do not
work, is named on stderr, and the exit status is then 1.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			names := []string{"destination", "repo-path", "password-secret"}
			if err := notEmpty(cmd, names...); err != nil {
				return err
			}
			if len(args) == 0 && slices.ContainsFunc(names, cmd.Flags().Changed) {
				return errors.New("--destination, --repo-path and --password-secret need the name of a service")
			}

			d, err := buildCommonDeps(cfgFile)
			if err != nil {
				return err
			}
			defer func() { _ = d.Runtime.Close() }()

			ctx := cmd.Context()
			out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()

			if len(args) == 1 {
				service := args[0]
				_, repo, err := resolveRepo(ctx, d, service, flags, stderr)
				if err != nil {
					return err
				}
				snaps, err := d.Engine.Snapshots(ctx, repo)
				if err != nil {
					return fmt.Errorf("list snapshots for %q: %w", service, err)
				}
				return printSnapshots(out, []snapshotList{{service, snaps}})
			}

			specs, skipped, err := discoverServices(ctx, d, stderr)
			if err != nil {
				return err
			}
			if len(specs) == 0 && skipped == 0 {
				fmt.Fprintln(out, "no enabled services discovered")
				return nil
			}

			var lists []snapshotList
			failed := 0
			for _, spec := range specs {
				snaps, err := listSnapshots(ctx, d, spec)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					failed++
					fmt.Fprintf(stderr, "could not list the snapshots of %q in %s: %v\n", spec.Service, repoID(spec), err)
					continue
				}
				lists = append(lists, snapshotList{spec.Service, snaps})
			}
			if len(lists) > 0 {
				if err := printSnapshots(out, lists); err != nil {
					return err
				}
			}
			if failed+skipped > 0 {
				return fmt.Errorf("the list is not complete: %d of %d services are missing, see above", failed+skipped, len(specs)+skipped)
			}
			return nil
		},
	}

	flags.add(cmd)

	return cmd
}

// listSnapshots lists the repository of a service that was discovered.
func listSnapshots(ctx context.Context, d *commonDeps, spec *discovery.BackupSpec) ([]engine.Snapshot, error) {
	repo, err := orchestrator.BuildRepo(spec, d.Config, d.Resolver)
	if err != nil {
		return nil, err
	}
	return d.Engine.Snapshots(ctx, repo)
}

// snapshotList is the snapshots in the repository of one service.
type snapshotList struct {
	service string
	snaps   []engine.Snapshot
}

// shortID returns the start of a snapshot's ID, as restic shows it.
func shortID(id string) string { return id[:min(8, len(id))] }

// printSnapshots renders a readable id/time/host/tags/paths table across
// every list, sorted by service name and then by snapshot time.
func printSnapshots(w io.Writer, lists []snapshotList) error {
	sort.SliceStable(lists, func(i, j int) bool { return lists[i].service < lists[j].service })

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tID\tTIME\tHOST\tTAGS\tPATHS")

	for _, l := range lists {
		snaps := l.snaps
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Time.Before(snaps[j].Time) })

		for _, s := range snaps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				l.service, shortID(s.ID), s.Time.Format(time.RFC3339), s.Host,
				strings.Join(s.Tags, ","), strings.Join(s.Paths, ","))
		}
	}

	return tw.Flush()
}
