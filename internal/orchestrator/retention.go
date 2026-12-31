// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/hostid"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/safename"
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
//
// Two things the policy would delete stay: a snapshot of this run, and what can be
// of another host that may still run. That is each snapshot with that host's tag,
// and each one with no host tag. Those are from before there was one, so right
// after an upgrade they are all of the other host's history. That host can have no
// tag at all yet, when it has not run since its upgrade or was not upgraded. For
// these the rule is one sentence:
//
// A snapshot without a host tag is this host's own when a run record of this host
// accounts for it, and any other stays while a host that can have made it may still
// run.
//
// So each one is judged by itself. That this host saved the newest of them says
// nothing about the rest, since two hosts can save different things, at any time.
func applyRetention(ctx context.Context, spec *discovery.BackupSpec, repo engine.Repo, d Deps, log *slog.Logger, out *runOutcome) error {
	policy, err := retentionPolicy(spec.Retention, d.Config.Retention)
	if err != nil {
		return fmt.Errorf("parse retention: %w", err)
	}
	manifests := manifestRuns(d, spec.Service, log) // before the snapshots are listed, see deleteManifests
	plan, err := d.Engine.PlanForget(ctx, repo, policy)
	if err != nil {
		return fmt.Errorf("no old snapshots deleted, because ballast could not find out which ones the retention policy keeps: %w", err)
	}
	listed := slices.Concat(plan.Keep, plan.Remove)
	for _, id := range out.made() {
		if !slices.ContainsFunc(listed, func(s engine.Snapshot) bool { return isSnapshot(s.ID, id) }) {
			return fmt.Errorf("no old snapshots deleted, because restic's list of snapshots is not complete: snapshot %s, which this run has just saved, is not on it. Another run of the same service may have removed it", id)
		}
	}

	var hosts map[string]history // nil without an identity, and then no host is told from another
	var others []string          // those of them that may still run, this one left out
	var nameless history         // of the snapshots that have no host tag and are not own
	own, unread := map[string]bool{}, 0
	var now time.Time
	if d.HostID != "" {
		// The records are read only when their answer matters.
		if slices.ContainsFunc(plan.Remove, func(s engine.Snapshot) bool { return SnapshotHost(s) != d.HostID }) {
			own, unread = accountedFor(d, listed)
		}
		notOwn := slices.DeleteFunc(slices.Clone(listed), func(s engine.Snapshot) bool { return own[s.ID] })
		hosts, nameless, now = histories(notOwn, out.made())
		for _, id := range slices.Sorted(maps.Keys(hosts)) {
			if id != d.HostID && hosts[id].mayRun(now) {
				others = append(others, id)
			}
		}
		held, err := checkHosts(hosts, d.HostID, now)
		if err != nil {
			return err
		}
		if held != "" {
			out.held = append(out.held, held)
		}
	}
	out.held = append(out.held, spec.RetentionHeld...)
	if len(out.held) > 0 {
		log.Warn("orchestrator: no old snapshots deleted", "service", spec.Service, "reason", strings.Join(out.held, " "))
		return nil
	}

	var ids, untagged []string
	spared := map[string][]string{}
	for _, s := range plan.Remove {
		host := SnapshotHost(s)
		switch {
		case isOneOf(s, out.made()):
			why := overtaken(s, listed, out.made())
			log.Warn("orchestrator: the new snapshot is kept, though the retention policy does not keep it", "service", spec.Service, "snapshot", s.ID, "reason", why)
			out.overtaken = append(out.overtaken, why)
		case slices.Contains(others, host):
			spared[host] = append(spared[host], s.ID)
		case d.HostID != "" && host == "" && !own[s.ID] && (len(others) > 0 || nameless.mayRun(now)):
			untagged = append(untagged, s.ID)
		default:
			ids = append(ids, s.ID)
		}
	}
	for host, kept := range spared {
		log.Info("orchestrator: old snapshots of another host kept, because that host may still run", "service", spec.Service, "host", host, "last_backup", rfc3339(hosts[host].last), "snapshots", kept)
	}
	if len(untagged) > 0 {
		attrs := []any{"service", spec.Service, "snapshots", untagged, "unreadable_run_records", unread}
		if len(others) > 0 {
			attrs = append(attrs, "hosts", others)
		} else {
			attrs = append(attrs, "last_backup", rfc3339(nameless.last), "until", rfc3339(nameless.overdue()))
		}
		log.Info("orchestrator: old snapshots without a host tag kept, because no run record of this host accounts for them, and a host that can have saved them may still run", attrs...)
	}
	if len(ids) > 0 {
		err = d.Engine.DeleteSnapshots(ctx, repo, ids...)
	}
	out.retention = &retentionOutcome{applied: err == nil, err: err}
	if err != nil {
		return fmt.Errorf("forget: %w", err)
	}
	left := slices.DeleteFunc(listed, func(s engine.Snapshot) bool { return slices.Contains(ids, s.ID) })
	deleteManifests(ctx, spec, d, log, manifests, left)
	return nil
}

// manifestDir is the folder of the backup-time manifests of service. Each has the id
// of its run for a name.
func (d Deps) manifestDir(service string) string {
	return filepath.Join(d.StateDir, "manifests", service)
}

// manifestRuns lists the runs of service that have a manifest. What is not a plain
// file is none of ballast's.
func manifestRuns(d Deps, service string, log *slog.Logger) (runIDs []string) {
	if d.StateDir == "" || safename.Name(service) != nil {
		return nil
	}
	files, err := os.ReadDir(d.manifestDir(service))
	if err != nil && !os.IsNotExist(err) {
		log.Warn("orchestrator: the folder of the manifests cannot be read, so the ones of deleted snapshots may stay", "service", service, "error", err)
	}
	for _, f := range files {
		if id, ok := strings.CutSuffix(f.Name(), ".json"); ok && f.Type().IsRegular() {
			runIDs = append(runIDs, id)
		}
	}
	return runIDs
}

// deleteManifests deletes the manifests of the runs whose snapshot is no longer in
// the repository. left is every snapshot that is.
//
// Nothing can use a manifest without its snapshot, but nothing brings one back
// either, so any doubt keeps it. The run record keeps its count, bytes and digest.
//
// The runs were read from the folder before restic listed the snapshots. A manifest
// is written after its snapshot was saved, so the list has the snapshot of each of
// them that is still there, also when another ballast on this state folder is in the
// middle of a run.
//
// A failure is no reason to fail a run whose backup is good. The next one tries
// again.
func deleteManifests(ctx context.Context, spec *discovery.BackupSpec, d Deps, log *slog.Logger, runIDs []string, left []engine.Snapshot) {
	deleted, failed := 0, 0
	var failure error
	for _, id := range runIDs {
		if ctx.Err() != nil {
			break
		}
		run, err := record.Read(d.StateDir, spec.Service, id)
		if err != nil || run.RunID != id || !snapshotIsGone(run, spec, d, left) {
			continue
		}
		switch err := os.Remove(filepath.Join(d.manifestDir(spec.Service), id+".json")); {
		case err == nil:
			deleted++
		case !os.IsNotExist(err):
			failed, failure = failed+1, err
		}
	}
	if deleted > 0 {
		log.Info("orchestrator: manifests deleted, because their snapshots are no longer in the repository", "service", spec.Service, "manifests", deleted)
	}
	if failed > 0 {
		log.Warn("orchestrator: manifests of deleted snapshots could not be deleted", "service", spec.Service, "manifests", failed, "error", failure)
	}
}

// snapshotIsGone reports whether the snapshot of a run that has a manifest is no
// longer in the repository. That can be told only when the run is this host's and
// saved into the repository of spec, of which left is every snapshot.
//
// A destination can be pointed at another server under its old name. When the kind
// of server changed with it, the record shows it.
func snapshotIsGone(run *record.Run, spec *discovery.BackupSpec, d Deps, left []engine.Snapshot) bool {
	backend, now := run.RepoProperties.Backend, repoProperties(d.Config, spec.Destination).Backend
	start, end, ok := runTime(run)
	if !ok || run.HostID != d.HostID || run.RepoID != repoID(spec) ||
		backend != nil && now != nil && *backend != *now ||
		run.Manifest == nil || filepath.Base(run.Manifest.Location) != run.RunID+".json" ||
		run.SnapshotID == nil || *run.SnapshotID == "" {
		return false
	}
	return !slices.ContainsFunc(left, func(s engine.Snapshot) bool {
		if isSnapshot(s.ID, *run.SnapshotID) {
			return true
		}
		// "restic tag", "restic rewrite" and "restic copy" give a snapshot a new id
		// and leave its time. So this run's files are also what this host saved for
		// the service while the run went on.
		host := SnapshotHost(s)
		return s.Host == spec.Service && (host == "" || host == run.HostID) && !strings.HasPrefix(s.Kind(), "stream=") &&
			!s.Time.Before(start) && s.Time.Before(end)
	})
}

// hostTag starts the tag that says which host a snapshot is from.
const hostTag = "host_id="

// taggedSince is the first release that adds the host tag. Versions have two digits
// in each place, so they compare as text. A build without one is "unknown", which
// counts as later.
const taggedSince = "00.07.01"

// SnapshotHost returns the identity in a snapshot's host tag, or "" when it has
// none. A tag of the user's own that has no valid identity in it does not count.
// The user's tags come before ballast's, so the last one that fits counts.
func SnapshotHost(s engine.Snapshot) string {
	for _, tag := range slices.Backward(s.Tags) {
		if id, ok := strings.CutPrefix(tag, hostTag); ok && hostid.Valid(id) {
			return id
		}
	}
	return ""
}

// accountedFor returns the ids of the snapshots without a host tag that the run
// records of this host account for, and how many records could not be read.
func accountedFor(d Deps, listed []engine.Snapshot) (own map[string]bool, unread int) {
	own = map[string]bool{}
	untagged := slices.DeleteFunc(slices.Clone(listed), func(s engine.Snapshot) bool { return SnapshotHost(s) != "" })
	_, services := engine.SavedFor(untagged, "") // several of this host's can share the repository
	for _, service := range services {
		runs, n := record.RunsOf(d.StateDir, service, d.HostID)
		unread += n
		for _, run := range runs {
			for _, id := range savedBy(run, untagged) {
				own[id] = true
			}
		}
	}
	return own, unread
}

// savedBy lists those of the snapshots without a host tag that a run record
// accounts for. It names one by its id: the files, or the last dump of a run that
// saved no files. Of any other dump it has the stream, the size and the time of the
// run. The one snapshot that fits all three is that dump. When two do, neither
// counts.
//
// A run of a release that tags its host saved none of them. A dump that fits its
// record is from another host, on an earlier release, that ran at the same time.
func savedBy(run record.Run, untagged []engine.Snapshot) []string {
	if run.BallastVersion >= taggedSince {
		return nil
	}
	var ids []string
	if run.SnapshotID != nil && slices.ContainsFunc(untagged, func(s engine.Snapshot) bool { return s.ID == *run.SnapshotID }) {
		ids = append(ids, *run.SnapshotID)
	}
	dumps := slices.DeleteFunc(slices.Clone(run.Streams), func(s record.Stream) bool { return s.Exit != 0 || s.Error != nil })
	if len(run.Paths) == 0 && len(dumps) > 0 {
		dumps = dumps[:len(dumps)-1] // the one with the id
	}
	start, end, ok := runTime(&run)
	if !ok {
		return ids
	}
	for _, dump := range dumps {
		var fits []string
		for _, s := range untagged {
			if !s.Time.Before(start) && s.Time.Before(end) && s.Host == run.Service && s.Kind() == "stream="+dump.ID && s.Bytes == dump.Bytes {
				fits = append(fits, s.ID)
			}
		}
		if len(fits) == 1 {
			ids = append(ids, fits[0])
		}
	}
	return ids
}

// runTime is when a run began, and a time it was over by, when its record says.
func runTime(run *record.Run) (start, end time.Time, ok bool) {
	start, startErr := time.Parse(time.RFC3339, run.StartedAt)
	end, endErr := time.Parse(time.RFC3339, run.FinishedAt)
	return start, end.Add(time.Second), startErr == nil && endErr == nil // a record leaves out the fraction
}

// history is what the snapshots of one host in the repository say about when it
// backed up. A run with dumps saves several snapshots, so runs are told apart by
// the snapshots of one kind.
type history struct {
	first, last time.Time
	before      time.Time     // the last run but one, zero when there was only one
	every       time.Duration // the longest time between two of its latest runs
}

// latestGaps is how many of the times between runs history.every looks at. The
// last one alone can be minutes, after a run by hand. Five see the weekend of a
// host that backs up on weekdays.
const latestGaps = 5

// histories reads the runs of each host from the snapshots in the repository, those
// left out that this host saved before there was a host tag. Those of this run are
// left out too, and now is when it saved the last of them.
//
// Snapshots without a host tag are no host's runs, and untagged is what they say
// together. But the first host with a tag most likely made them, so its
// history.every looks at the times between them too. Without that, a host that runs
// once a week would pass for a nightly one until it has two runs with a tag.
func histories(listed []engine.Snapshot, made []string) (hosts map[string]history, untagged history, now time.Time) {
	kinds := map[[2]string][]time.Time{}
	for _, s := range listed {
		if isOneOf(s, made) {
			if s.Time.After(now) {
				now = s.Time
			}
		} else {
			k := [2]string{SnapshotHost(s), s.Kind()}
			kinds[k] = append(kinds[k], s.Time)
		}
	}
	first := map[string]time.Time{} // of each kind, the first snapshot with a tag
	for k, times := range kinds {
		slices.SortFunc(times, time.Time.Compare)
		if f, ok := first[k[1]]; k[0] != "" && (!ok || times[0].Before(f)) {
			first[k[1]] = times[0]
		}
	}

	hosts = map[string]history{}
	for k, times := range kinds {
		h, n := hosts[k[0]], len(times)
		if h.first.IsZero() || times[0].Before(h.first) {
			h.first = times[0]
		}
		if times[n-1].After(h.last) {
			h.last = times[n-1]
		}
		if n > 1 && times[n-2].After(h.before) {
			h.before = times[n-2]
		}
		all := times
		if times[0].Equal(first[k[1]]) {
			before := slices.Clone(kinds[[2]string{"", k[1]}])
			all = append(slices.DeleteFunc(before, func(t time.Time) bool { return !t.Before(times[0]) }), times...)
		}
		// A run that is not there says nothing, so the time since it counts as
		// a day, the usual schedule.
		for i := len(all) - 1; i >= len(all)-latestGaps; i-- {
			gap := 24 * time.Hour
			if i > 0 {
				gap = all[i].Sub(all[i-1])
			}
			h.every = max(h.every, gap)
		}
		hosts[k[0]] = h
	}
	untagged = hosts[""]
	delete(hosts, "")
	return hosts, untagged, now
}

// mayBeOff is how much longer than usual a host may be silent before ballast gives up
// on it. Too long costs the space of some old snapshots. Too short deletes those of a
// host that is only off for some days. A week also reaches the next run of a weekly
// host that has a single snapshot, for which h.every is a day.
const mayBeOff = 7 * 24 * time.Hour

// overdue is when a host with this history is given up on: h.every after its last
// run, and then mayBeOff or half of h.every more, whichever is longer. So the old
// identity of a rebuilt host is given up on too.
func (h history) overdue() time.Time { return h.last.Add(h.every + max(mayBeOff, h.every/2)) }

// mayRun reports whether the host may still be backing up here at now.
func (h history) mayRun(now time.Time) bool { return !now.After(h.overdue()) }

// checkHosts looks for runs of another host among those in the repository, right
// before retention. restic takes two hosts that back up one service for one
// series, and a policy that keeps one snapshot a day would delete one host's
// every night.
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
// A host that is set up beside one that is alive, and runs again before that one
// does, finds the same as a rebuilt host. So nothing here speaks against a delete,
// and applyRetention leaves out what can be of a host that mayRun.
func checkHosts(hosts map[string]history, hostID string, now time.Time) (held string, err error) {
	var id string // the other host with the newest snapshot
	for _, h := range slices.Sorted(maps.Keys(hosts)) {
		if h != hostID && (id == "" || hosts[h].last.After(hosts[id].last)) {
			id = h
		}
	}
	if id == "" {
		return "", nil
	}
	other, own := hosts[id].last, hosts[hostID]
	before, once := own.before, own.before.IsZero()
	if once {
		before = own.last
	}

	at := rfc3339(other)
	switch {
	case own.first.IsZero():
		return fmt.Sprintf("Host %s has snapshots in this repository, and this host, %s, had none. That is expected after a host was rebuilt. If %s still runs, give each host its own destination path.",
			id, hostID, id), nil
	case !other.Before(before):
		return "", fmt.Errorf("no old snapshots deleted, because another host backs up to this repository too. Host %s saved a snapshot at %s, after this host, %s, had saved one at %s. Both hosts' snapshots are kept. Give each host its own destination path",
			id, at, hostID, rfc3339(before))
	case !other.Before(own.first):
		return fmt.Sprintf("Host %s saved a snapshot in this repository at %s, between those of this host, %s. Give each host its own destination path. If %s no longer uses this repository, remove the tag %s%s from its snapshots.",
			id, at, hostID, id, hostTag, id), nil
	case once && now.Sub(own.last) > 2*own.last.Sub(other):
		return fmt.Sprintf("Host %s saved a snapshot in this repository at %s, shortly before the first one of this host, %s. That is expected for one more run after a host was rebuilt. If %s still runs, give each host its own destination path.",
			id, at, hostID, id), nil
	}
	return "", nil
}

// overtaken says why the policy would delete s, a snapshot this run has just
// saved. A policy always keeps the newest of a series, and restic takes snapshots
// with the same paths for one, so another of those has a later time.
func overtaken(s engine.Snapshot, listed []engine.Snapshot, made []string) string {
	paths := slices.Sorted(slices.Values(s.Paths))
	var later engine.Snapshot
	for _, o := range listed {
		if o.Time.After(later.Time) && !isOneOf(o, made) && slices.Equal(slices.Sorted(slices.Values(o.Paths)), paths) {
			later = o
		}
	}
	return fmt.Sprintf("The retention policy would have deleted the new snapshot, and ballast kept it. The reason is snapshot %s, whose time, %s, is later than that of the new one, %s. "+
		"The clock may have been ahead when it was saved, or another backup of this service ran at the same time. If that time is wrong, delete the snapshot with restic forget. Until then, the policy can delete good snapshots and keep that one.",
		later.ID, rfc3339(later.Time), rfc3339(s.Time))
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
