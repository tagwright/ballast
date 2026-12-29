// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/hostid"
	"github.com/tagwright/ballast/internal/orchestrator"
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
restores the newest of them. stderr says what else there is.

Both take only snapshots that were saved for <service>. When the repository holds
those of other services alone, restore names them and restores nothing. An ID is
taken as it is.`,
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
			_, repo, err := resolveRepo(ctx, d, service, flags, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			id, err := chooseSnapshot(ctx, d, repo, service, snapshotID, cmd.ErrOrStderr())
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
// of that kind that was saved for service, because restic's own "latest" is the
// newest of any kind and any service. A path after "latest", as in restic's
// "latest:/data", stays. stderr gets what else the person could have meant.
func chooseSnapshot(ctx context.Context, d *commonDeps, repo engine.Repo, service, asked string, stderr io.Writer) (string, error) {
	kind, path := asked, ""
	if name, rest, ok := strings.Cut(asked, ":"); name == "latest" {
		kind = "fs"
		if ok {
			path = ":" + rest
		}
	} else if !strings.HasPrefix(asked, "stream=") {
		return asked, nil
	}

	all, err := d.Engine.Snapshots(ctx, repo)
	if err != nil {
		return "", err
	}
	if len(all) == 0 {
		return "", errors.New("the repository has no snapshots")
	}
	snaps, others := engine.SavedFor(all, service)
	if len(snaps) == 0 {
		return "", fmt.Errorf("no snapshot in the repository was saved for service %q, only for %s", service, otherServices(service, others))
	}
	var kinds []string
	for _, s := range snaps {
		if k := cmp.Or(s.Kind(), "untagged"); !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	slices.Sort(kinds)
	holds := strings.Join(kinds, ", ")
	if len(others) > 0 {
		holds += ". It also holds snapshots saved for " + otherServices(service, others)
	}

	is := func(k string) bool { return k == kind }
	s, ok := engine.Latest(snaps, is)
	switch {
	case ok && is(s.Kind()):
		if rest := slices.DeleteFunc(kinds, is); kind == "fs" && len(rest) > 0 {
			other, _ := engine.Latest(snaps, func(k string) bool { return !is(k) })
			fmt.Fprintf(stderr, "restoring the files of %s, %s of %s. The repository also holds: %s. The newest of those is %s. To restore it, pass --snapshot %s\n",
				service, shortID(s.ID), s.Time.Format(time.RFC3339), strings.Join(rest, ", "), describe(other), cmp.Or(other.Kind(), shortID(other.ID)))
		}
	case ok && kind == "fs":
		fmt.Fprintf(stderr, "no snapshot of %s says whether it holds files or a dump. Restoring the newest, %s of %s\n",
			service, shortID(s.ID), s.Time.Format(time.RFC3339))
	case kind == "fs":
		s, _ = engine.Latest(snaps, func(k string) bool { return k != "" })
		fmt.Fprintf(stderr, "no snapshot of %s holds files. Restoring its newest dump, %s. To restore another one, name it with --snapshot. For %s the repository holds: %s\n",
			service, describe(s), service, holds)
	default:
		return "", fmt.Errorf("no snapshot of %s in the repository is tagged %s. For %s it holds: %s", service, kind, service, holds)
	}
	sayHost(stderr, d.Config.StateDir, service, snaps, s)
	return s.ID + path, nil
}

// otherServices ends a sentence that names the services whose snapshots are in the
// repository too, one that was renamed to service among them, and says how to
// restore those.
func otherServices(service string, others []string) string {
	return fmt.Sprintf("%s. To restore one of those, pass its ID with --snapshot. \"ballast snapshots %s\", with the same repository flags, lists them", discovery.QuoteList(others), service)
}

// describe names a snapshot and what it holds in a message.
func describe(s engine.Snapshot) string {
	return fmt.Sprintf("%s of %s (%s)", shortID(s.ID), s.Time.Format(time.RFC3339), cmp.Or(s.Kind(), "untagged"))
}

// sayHost says on stderr which host saved the snapshot s of service, when snaps,
// all of the service's, are from more than one, or s is not from this one. None is
// preferred: a host that was rebuilt has a new identity and needs its old data.
// Releases before 00.07.01 named no host. So a snapshot without one counts as
// another host's only when it is newer than one that has it.
func sayHost(stderr io.Writer, stateDir, service string, snaps []engine.Snapshot, s engine.Snapshot) {
	from := orchestrator.SnapshotHost(s)
	others, mixed := map[string][]engine.Snapshot{}, false
	for _, o := range snaps {
		if h := orchestrator.SnapshotHost(o); h != "" && h != from {
			others[h] = append(others[h], o)
			mixed = mixed || from != "" || s.Time.After(o.Time)
		}
	}
	this, err := hostid.Load(stateDir)
	if !mixed {
		if err == nil && from != "" && from != this {
			fmt.Fprintf(stderr, "this snapshot of %s, %s, is from host %s, and this host is %s\n", service, describe(s), from, this)
		}
		return
	}
	var rest []string
	for _, h := range slices.Sorted(maps.Keys(others)) {
		o, ok := engine.Latest(others[h], func(k string) bool { return k == s.Kind() })
		if !ok {
			o, _ = engine.Latest(others[h], func(string) bool { return true })
		}
		rest = append(rest, fmt.Sprintf("%s from %s", describe(o), hostName(h, this)))
	}
	host := hostName(from, this)
	if from == "" {
		host = "a host that it does not name"
	}
	fmt.Fprintf(stderr, "more than one host saved snapshots of %s in this repository. This one, %s, is from %s. There is also %s. To restore another one, pass its ID with --snapshot",
		service, describe(s), host, strings.Join(rest, ", "))
	if _, ok := others[this]; err == nil && from != this && !ok {
		fmt.Fprintf(stderr, ". This host is %s", this) // a rebuilt one, so none of them says so
	}
	fmt.Fprintln(stderr)
}

// hostName names the host with an identity, and says when it is this one.
func hostName(id, this string) string {
	if id == this {
		return "this host (" + id + ")"
	}
	return "host " + id
}
