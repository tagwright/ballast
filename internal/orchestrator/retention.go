// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/hostid"
)

// defaultRetentionSpec is the sane global default applied when a service's
// spec.Retention is unset (the zero value) and Config.Retention is also
// empty.
const defaultRetentionSpec = "daily=7,weekly=4,monthly=6"

// hasKeepRule reports whether p keeps any snapshot for its age or its place in
// the series. A policy that does not, and only names tags, has restic delete
// every snapshot without such a tag, the newest included.
func hasKeepRule(p engine.RetentionPolicy) bool {
	return p.Last != 0 || p.Hourly != 0 || p.Daily != 0 || p.Weekly != 0 ||
		p.Monthly != 0 || p.Yearly != 0 || p.Within != ""
}

// retentionPolicy is the policy a service is run with. Its labels replace the
// global one wholesale when they hold a rule. Tags alone are no rule, so they
// add to the global one, and when that has no rule either, to the built-in
// default. A policy with neither rules nor tags stays as it is, and restic
// refuses it.
func retentionPolicy(labels engine.RetentionPolicy, global string) (engine.RetentionPolicy, error) {
	if hasKeepRule(labels) {
		return labels, nil
	}
	policy, err := defaultRetentionPolicy(global)
	if err != nil {
		return engine.RetentionPolicy{}, err
	}
	tags := slices.Concat(labels.KeepTags, policy.KeepTags)
	if len(tags) > 0 && !hasKeepRule(policy) {
		if policy, err = ParseRetentionPolicy(defaultRetentionSpec); err != nil {
			return engine.RetentionPolicy{}, err
		}
	}
	policy.KeepTags = tags
	return policy, nil
}

// defaultRetentionPolicy parses spec (Config.Retention) into a
// RetentionPolicy, falling back to defaultRetentionSpec if spec is blank.
func defaultRetentionPolicy(spec string) (engine.RetentionPolicy, error) {
	if strings.TrimSpace(spec) == "" {
		spec = defaultRetentionSpec
	}
	return ParseRetentionPolicy(spec)
}

// applyRetention deletes the old snapshots the policy does not keep, unless
// something speaks against it.
//
// It asks restic for the list first, decides on that list, and then deletes from
// it by id. A "restic forget" with the policy would pick what to delete itself,
// and only once it has the repository's lock. By then a backup of another host
// that held the lock has saved a snapshot nobody checked, and it would go.
func applyRetention(ctx context.Context, spec *discovery.BackupSpec, repo engine.Repo, d Deps, log *slog.Logger, out *runOutcome) error {
	policy, err := retentionPolicy(spec.Retention, d.Config.Retention)
	if err != nil {
		return fmt.Errorf("parse retention: %w", err)
	}
	plan, err := d.Engine.PlanForget(ctx, repo, policy)
	if err != nil {
		return fmt.Errorf("no old snapshots deleted, because ballast could not find out which ones the retention policy keeps: %w", err)
	}
	listed := slices.Concat(plan.Keep, plan.Remove)
	for _, id := range out.made() {
		if !slices.ContainsFunc(listed, func(s engine.Snapshot) bool { return isSnapshot(s.ID, id) }) {
			return fmt.Errorf("no old snapshots deleted, because restic's list of snapshots is not complete: snapshot %s, which this run has just saved, is not on it", id)
		}
	}

	held, err := checkHosts(listed, d.HostID, out.made())
	if err != nil {
		return err
	}
	if held != "" {
		out.held = append(out.held, held)
	}
	out.held = append(out.held, spec.RetentionHeld...)
	if len(out.held) > 0 {
		log.Warn("orchestrator: no old snapshots deleted", "service", spec.Service, "reason", strings.Join(out.held, " "))
		return nil
	}

	if len(plan.Remove) > 0 {
		ids := make([]string, len(plan.Remove))
		for i, s := range plan.Remove {
			ids[i] = s.ID
		}
		err = d.Engine.DeleteSnapshots(ctx, repo, ids...)
	}
	out.retention = &retentionOutcome{applied: err == nil, err: err}
	if err != nil {
		return fmt.Errorf("forget: %w", err)
	}
	return nil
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

// snapshotKind returns the tag that says what a snapshot holds: the files of the
// service, or which of its dumps. A run makes at most one of each kind. The tags
// of the user's own come before ballast's, so the last one that fits counts.
func snapshotKind(s engine.Snapshot) string {
	for _, tag := range slices.Backward(s.Tags) {
		if tag == "fs" || strings.HasPrefix(tag, "stream=") {
			return tag
		}
	}
	return ""
}

// checkHosts looks for snapshots of another host among all those listed in the
// repository, right before retention. restic takes two hosts that back up one
// service for one series, and a policy that keeps one snapshot a day would
// delete one host's every night. made is what this run has saved.
//
// While another host is at it too, no old snapshot may be deleted. The times say
// whether it is, by its newest snapshot (of any other host, when there are more):
//
//   - It is newer than this host's last run but one, or than its last when there
//     was only one. Two hosts back up now, so err is set and the run fails. Why
//     the last but one: of two backups that overlap every night, the one that
//     ends first never sees the other's of the same night, only the one before.
//   - It is older than that, but not than all of this host's. held is set. A host
//     that saved a snapshot here once looks like this, and so does one that runs
//     less often.
//   - It is older than all of this host's, which is what a rebuilt host finds from
//     its second run on. So does one of two hosts on their second night, when it
//     ran last on the first and runs first now. Its one earlier run came right
//     after the other host's. So with one earlier run, held is set when the time
//     since that run is more than twice the time between the two.
//   - This host has none from before. held is set, for a rebuilt host's first run.
//
// Snapshots without a host tag, from before there was one, count for nobody, and
// a run without a host identity checks nothing.
func checkHosts(listed []engine.Snapshot, hostID string, made []string) (held string, err error) {
	if hostID == "" {
		return "", nil
	}

	var other engine.Snapshot // the newest of any other host
	var now time.Time         // this run
	earlier := map[string][]time.Time{}
	for _, s := range listed {
		switch id := snapshotHost(s); {
		case slices.ContainsFunc(made, func(m string) bool { return isSnapshot(s.ID, m) }):
			if s.Time.After(now) {
				now = s.Time
			}
		case id == "":
		case id != hostID:
			if other.ID == "" || s.Time.After(other.Time) {
				other = s
			}
		default:
			earlier[snapshotKind(s)] = append(earlier[snapshotKind(s)], s.Time)
		}
	}
	if other.ID == "" {
		return "", nil
	}

	// The runs of this host before this one: its first, its last and the last but
	// one. A run with dumps has saved several snapshots, so the last but one is
	// told by the snapshots of one kind.
	var first, last, before time.Time
	for _, times := range earlier {
		slices.SortFunc(times, time.Time.Compare)
		n := len(times)
		if first.IsZero() || times[0].Before(first) {
			first = times[0]
		}
		if times[n-1].After(last) {
			last = times[n-1]
		}
		if n > 1 && times[n-2].After(before) {
			before = times[n-2]
		}
	}
	once := before.IsZero()
	if once {
		before = last
	}

	id, at := snapshotHost(other), rfc3339(other.Time)
	switch {
	case first.IsZero():
		return fmt.Sprintf("Host %s has snapshots in this repository, and this host, %s, had none. That is expected after a host was rebuilt. If %s still runs, give each host its own destination path.",
			id, hostID, id), nil
	case !other.Time.Before(before):
		return "", fmt.Errorf("no old snapshots deleted, because another host backs up to this repository too. Host %s saved a snapshot at %s, after this host, %s, had saved one at %s. Both hosts' snapshots are kept. Give each host its own destination path",
			id, at, hostID, rfc3339(before))
	case !other.Time.Before(first):
		return fmt.Sprintf("Host %s saved a snapshot in this repository at %s, between those of this host, %s. Give each host its own destination path. If %s no longer uses this repository, remove the tag %s%s from its snapshots.",
			id, at, hostID, id, hostTag, id), nil
	case once && now.Sub(last) > 2*last.Sub(other.Time):
		return fmt.Sprintf("Host %s saved a snapshot in this repository at %s, shortly before the first one of this host, %s. That is expected for one more run after a host was rebuilt. If %s still runs, give each host its own destination path.",
			id, at, hostID, id), nil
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
