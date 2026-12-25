// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/hostid"
)

// defaultRetentionSpec is the sane global default applied when a service's
// spec.Retention is unset (the zero value) and Config.Retention is also
// empty.
const defaultRetentionSpec = "daily=7,weekly=4,monthly=6"

// isZeroRetention reports whether p is the zero value of
// engine.RetentionPolicy.
func isZeroRetention(p engine.RetentionPolicy) bool {
	return !hasKeepRule(p) && len(p.KeepTags) == 0
}

// hasKeepRule reports whether p keeps any snapshot for its age or its place in
// the series. A policy that does not, and only names tags, has restic delete
// every snapshot without such a tag, the newest included.
func hasKeepRule(p engine.RetentionPolicy) bool {
	return p.Last != 0 || p.Hourly != 0 || p.Daily != 0 || p.Weekly != 0 ||
		p.Monthly != 0 || p.Yearly != 0 || p.Within != ""
}

// retentionPolicy is the policy a service is run with. Its labels replace the
// global one wholesale when they hold a rule. Tags alone are no rule, so they
// add to the global one.
func retentionPolicy(labels engine.RetentionPolicy, global string) (engine.RetentionPolicy, error) {
	if hasKeepRule(labels) {
		return labels, nil
	}
	policy, err := defaultRetentionPolicy(global)
	if err != nil {
		return engine.RetentionPolicy{}, err
	}
	policy.KeepTags = slices.Concat(labels.KeepTags, policy.KeepTags)
	return policy, nil
}

// defaultRetentionPolicy parses spec (Config.Retention) into a
// RetentionPolicy, falling back to defaultRetentionSpec if spec is blank. A spec
// of tags alone adds them to that default.
func defaultRetentionPolicy(spec string) (engine.RetentionPolicy, error) {
	if strings.TrimSpace(spec) == "" {
		spec = defaultRetentionSpec
	}
	policy, err := ParseRetentionPolicy(spec)
	if err != nil || hasKeepRule(policy) || len(policy.KeepTags) == 0 {
		return policy, err
	}
	tags := policy.KeepTags
	policy, err = ParseRetentionPolicy(defaultRetentionSpec)
	policy.KeepTags = tags
	return policy, err
}

// hostTag starts the tag that says which host a snapshot is from.
const hostTag = "host_id="

// snapshotHost returns the identity in a snapshot's host tag, or "" when it has
// none. A tag of the user's own that has no valid identity in it does not count.
func snapshotHost(s engine.Snapshot) string {
	for _, tag := range s.Tags {
		if id, ok := strings.CutPrefix(tag, hostTag); ok && hostid.Valid(id) {
			return id
		}
	}
	return ""
}

// checkHosts looks for snapshots of another host in the repository, right before
// retention. restic takes two hosts that back up one service for one series, and
// a policy that keeps one snapshot a day would delete one host's every night.
//
// It returns nothing when no other host is seen, or when all of the others'
// snapshots are older than all of this host's, which is what a host that was
// rebuilt finds from its second run on. Otherwise no old snapshot may be
// deleted. held then says why, and err is set instead when another host has
// written since this one's last run, which means two hosts are at it now.
//
// A list that fails does not show that this host is alone, so it is an error
// too. Snapshots without a host tag, from before there was one, count for
// nobody, and a run without a host identity checks nothing.
func checkHosts(ctx context.Context, repo engine.Repo, d Deps, out *runOutcome) (held string, err error) {
	if d.HostID == "" {
		return "", nil
	}
	snapshots, err := d.Engine.Snapshots(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("no old snapshots deleted, because ballast could not check whether another host backs up to this repository: %w", err)
	}

	var other engine.Snapshot // the newest of any other host
	var first, last time.Time // of this host, before this run
	for _, s := range snapshots {
		switch id := snapshotHost(s); {
		case id == "" || out.made(s.ID):
		case id != d.HostID:
			if other.ID == "" || s.Time.After(other.Time) {
				other = s
			}
		default:
			if first.IsZero() || s.Time.Before(first) {
				first = s.Time
			}
			if s.Time.After(last) {
				last = s.Time
			}
		}
	}
	if other.ID == "" {
		return "", nil
	}

	id, at := snapshotHost(other), rfc3339(other.Time)
	switch {
	case first.IsZero():
		return fmt.Sprintf("Host %s has snapshots in this repository, and this host, %s, had none. That is expected once, after a host was rebuilt. If %s still runs, give each host its own destination path.",
			id, d.HostID, id), nil
	case !other.Time.Before(last):
		return "", fmt.Errorf("no old snapshots deleted, because another host backs up to this repository: %s saved a snapshot at %s, after the last run of this host, %s. Both hosts' snapshots are kept. Give each host its own destination path",
			id, at, d.HostID)
	case !other.Time.Before(first):
		return fmt.Sprintf("Host %s saved a snapshot in this repository at %s, between those of this host, %s. Give each host its own destination path. If %s no longer uses this repository, remove the tag %s%s from its snapshots.",
			id, at, d.HostID, id, hostTag, id), nil
	}
	return "", nil
}

// ParseRetentionPolicy parses the compact "key=value,key=value" retention
// form Config.Retention (and, for symmetry, a service's global-default
// fallback) uses, e.g. "daily=7,weekly=4,monthly=6". Recognized keys are the
// lowercased RetentionPolicy field names: last, hourly, daily, weekly,
// monthly, yearly (integers), within (a raw restic duration string, e.g.
// "7d"), and keep-tags (a comma-separated... list, itself separated from
// its peers by the outer comma, so keep-tags is best kept to a single tag
// per policy string, or set via a service's own ballast.retention.keep-tags
// label instead).
func ParseRetentionPolicy(spec string) (engine.RetentionPolicy, error) {
	var policy engine.RetentionPolicy

	for _, term := range strings.Split(spec, ",") {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}

		key, value, ok := strings.Cut(term, "=")
		if !ok {
			return engine.RetentionPolicy{}, fmt.Errorf("orchestrator: invalid retention term %q, want key=value", term)
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)

		switch key {
		case "within":
			policy.Within = value
			continue
		case "keep-tags":
			policy.KeepTags = append(policy.KeepTags, value)
			continue
		}

		n, err := strconv.Atoi(value)
		if err != nil {
			return engine.RetentionPolicy{}, fmt.Errorf("orchestrator: retention %q: invalid value %q: %w", key, value, err)
		}
		if n < 0 {
			return engine.RetentionPolicy{}, fmt.Errorf("orchestrator: retention %q: invalid value %q, want 0 or more", key, value)
		}
		switch key {
		case "last":
			policy.Last = n
		case "hourly":
			policy.Hourly = n
		case "daily":
			policy.Daily = n
		case "weekly":
			policy.Weekly = n
		case "monthly":
			policy.Monthly = n
		case "yearly":
			policy.Yearly = n
		default:
			return engine.RetentionPolicy{}, fmt.Errorf("orchestrator: unknown retention key %q", key)
		}
	}

	return policy, nil
}
