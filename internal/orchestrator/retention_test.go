// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// ParseRetentionPolicy is Level-1 pure arithmetic that decides which backups
// survive a forget pass. A wrong parse is silent data loss on the
// day a restore matters, so these test the parse by invariant over the input
// space, not a single happy example: every recognized key, the string keys
// (within, keep-tags), and every malformed-input path failing closed rather than
// producing a wrong-but-plausible policy.

// TestParseRetentionAllIntegerKeys proves each recognized integer key lands in
// its own RetentionPolicy field, and only that field.
func TestParseRetentionAllIntegerKeys(t *testing.T) {
	got, err := ParseRetentionPolicy("last=1,hourly=2,daily=3,weekly=4,monthly=5,yearly=6")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	want := engine.RetentionPolicy{Last: 1, Hourly: 2, Daily: 3, Weekly: 4, Monthly: 5, Yearly: 6}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("policy = %+v, want %+v", got, want)
	}
}

// TestParseRetentionWithinAndKeepTags proves the two string-valued keys are
// carried through raw: within as a restic duration string, keep-tags accumulated
// into the slice.
func TestParseRetentionWithinAndKeepTags(t *testing.T) {
	got, err := ParseRetentionPolicy("within=7d,keep-tags=critical")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if got.Within != "7d" {
		t.Errorf("Within = %q, want %q", got.Within, "7d")
	}
	if len(got.KeepTags) != 1 || got.KeepTags[0] != "critical" {
		t.Errorf("KeepTags = %v, want [critical]", got.KeepTags)
	}
}

// TestParseRetentionKeepTagsAccumulate proves repeated keep-tags terms append
// rather than overwrite, so multiple protected tags all survive.
func TestParseRetentionKeepTagsAccumulate(t *testing.T) {
	got, err := ParseRetentionPolicy("keep-tags=a,keep-tags=b")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if len(got.KeepTags) != 2 || got.KeepTags[0] != "a" || got.KeepTags[1] != "b" {
		t.Errorf("KeepTags = %v, want [a b]", got.KeepTags)
	}
}

// TestParseRetentionDuplicateIntegerKeyLastWins pins the documented behavior for
// a repeated integer key: the later term overwrites the earlier one. This is an
// observed property worth locking, not an accident: a policy string that names
// daily twice resolves to the last value deterministically.
func TestParseRetentionDuplicateIntegerKeyLastWins(t *testing.T) {
	got, err := ParseRetentionPolicy("daily=7,daily=3")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if got.Daily != 3 {
		t.Errorf("Daily = %d, want 3 (last term wins)", got.Daily)
	}
}

// TestParseRetentionNormalizesKeysAndTrims proves keys are lowercased and terms
// are trimmed, so whitespace and case in a hand-written policy string do not
// silently drop a dimension.
func TestParseRetentionNormalizesKeysAndTrims(t *testing.T) {
	got, err := ParseRetentionPolicy("  DAILY = 7 , Weekly=4 ")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if got.Daily != 7 {
		t.Errorf("Daily = %d, want 7 (key should be case-insensitive, value trimmed)", got.Daily)
	}
	if got.Weekly != 4 {
		t.Errorf("Weekly = %d, want 4", got.Weekly)
	}
}

// TestParseRetentionSkipsBlankTerms proves empty terms (from trailing or doubled
// commas) are skipped rather than treated as malformed.
func TestParseRetentionSkipsBlankTerms(t *testing.T) {
	got, err := ParseRetentionPolicy("daily=7,,weekly=4,")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if got.Daily != 7 || got.Weekly != 4 {
		t.Errorf("policy = %+v, want Daily=7 Weekly=4", got)
	}
}

// TestParseRetentionEmptyString proves a fully blank spec parses to the zero
// policy with no error (the caller layers its own default over the zero value).
func TestParseRetentionEmptyString(t *testing.T) {
	got, err := ParseRetentionPolicy("   ")
	if err != nil {
		t.Fatalf("ParseRetentionPolicy: %v", err)
	}
	if !reflect.DeepEqual(got, engine.RetentionPolicy{}) {
		t.Errorf("blank spec = %+v, want the zero policy", got)
	}
}

// TestParseRetentionRejectsMalformed proves every malformed-input path fails
// closed with an error naming the offending term, rather than producing a
// wrong-but-plausible policy. A bad value must never be silently coerced to zero,
// which would delete every backup in that dimension.
func TestParseRetentionRejectsMalformed(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		wantSub string // substring the error should mention
	}{
		{"missing equals", "daily", "daily"},
		{"non-integer value", "daily=lots", "lots"},
		{"negative-looking non-int", "weekly=4.5", "4.5"},
		{"empty integer value", "daily=", "daily"},
		{"negative value", "last=3,daily=-1", "-1"},
		{"unknown key", "fortnightly=2", "fortnightly"},
		{"unknown key among valid", "daily=7,bogus=1", "bogus"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRetentionPolicy(tc.spec)
			if err == nil {
				t.Fatalf("ParseRetentionPolicy(%q) accepted malformed input", tc.spec)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error %q does not mention %q", err, tc.wantSub)
			}
		})
	}
}

// TestDefaultRetentionPolicyFallback proves the Config-facing wrapper falls back
// to the sane global default when handed a blank spec, and passes a real spec
// straight through.
func TestDefaultRetentionPolicyFallback(t *testing.T) {
	got, err := defaultRetentionPolicy("")
	if err != nil {
		t.Fatalf("defaultRetentionPolicy(\"\"): %v", err)
	}
	want, err := ParseRetentionPolicy(defaultRetentionSpec)
	if err != nil {
		t.Fatalf("parsing the default spec: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("blank fallback = %+v, want the default %+v", got, want)
	}

	custom, err := defaultRetentionPolicy("daily=1")
	if err != nil {
		t.Fatalf("defaultRetentionPolicy(\"daily=1\"): %v", err)
	}
	if custom.Daily != 1 || custom.Weekly != 0 {
		t.Errorf("a provided spec should pass through wholesale, got %+v", custom)
	}
}

// repoEngine is one repository in memory, which several hosts can share. A
// policy keeps the newest snapshots of a series, one or as many as last says, a
// series being those with the same host name and paths, as in restic. One without
// paths belongs to every series. What is deleted is only written down, unless
// deletes is set, so a snapshot that should not have gone still counts for the next
// run.
type repoEngine struct {
	okEngine
	snaps   []engine.Snapshot
	made    int // snapshots so far
	last    int
	deletes bool
	next    time.Time     // when the next snapshot is made
	step    time.Duration // and how long after it the one after that is
	plans   []engine.RetentionPolicy
	planErr error
	hide    string // the id of a snapshot the plan leaves out
	planned func() // runs once a plan is made
	backups []engine.BackupRequest
	deleted []string
}

// usedRepo is a repository with one snapshot from before snapshots named their
// host, a day old. A run could delete it, when the host has a record of it.
func usedRepo() *repoEngine {
	e := &repoEngine{next: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), step: time.Hour}
	e.add("app", []string{"ballast", "service=app", "fs"}, nil)
	e.next = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return e
}

// leftRepo is usedRepo with that snapshot so old that no host that may still run
// can have made it, so any run deletes it.
func leftRepo() *repoEngine {
	e := usedRepo()
	e.snaps[0].Time = e.snaps[0].Time.AddDate(0, 0, -8)
	return e
}

func (e *repoEngine) add(host string, tags, paths []string, size ...uint64) string {
	e.made++
	id := fmt.Sprintf("%064x", e.made)
	e.snaps = append(e.snaps, engine.Snapshot{ID: id, Time: e.next, Host: host, Tags: tags, Paths: paths, Bytes: append(size, 0)[0]})
	e.next = e.next.Add(e.step)
	return id
}

func (e *repoEngine) Backup(_ context.Context, req engine.BackupRequest) (engine.BackupResult, error) {
	e.backups = append(e.backups, req)
	paths, size := req.Paths, int64(0)
	if req.Stdin != nil {
		var err error
		if size, err = io.Copy(io.Discard, req.Stdin); err != nil {
			return engine.BackupResult{}, err
		}
		paths = []string{"/" + req.StdinFilename}
	}
	return engine.BackupResult{SnapshotID: e.add(req.Host, req.Tags, paths, uint64(size))}, nil
}

func (e *repoEngine) PlanForget(_ context.Context, _ engine.Repo, p engine.RetentionPolicy) (engine.ForgetPlan, error) {
	e.plans = append(e.plans, p)
	var plan engine.ForgetPlan
	for _, s := range e.snaps {
		later := 0
		for _, o := range e.snaps {
			if o.Time.After(s.Time) && o.Host == s.Host && (o.Paths == nil || s.Paths == nil || slices.Equal(o.Paths, s.Paths)) {
				later++
			}
		}
		switch {
		case s.ID == e.hide:
		case later < max(1, e.last):
			plan.Keep = append(plan.Keep, s)
		default:
			plan.Remove = append(plan.Remove, s)
		}
	}
	if e.planned != nil {
		e.planned()
	}
	return plan, e.planErr
}

func (e *repoEngine) DeleteSnapshots(_ context.Context, _ engine.Repo, ids ...string) error {
	e.deleted = append(e.deleted, ids...)
	if e.deletes {
		e.snaps = slices.DeleteFunc(e.snaps, func(s engine.Snapshot) bool { return slices.Contains(ids, s.ID) })
	}
	return nil
}

const volumesRoot = "/var/lib/docker/volumes"

// labeledRun is what a service with one volume and the given labels is backed
// up with: its spec, as discovery reads it, and the collaborators.
func labeledRun(t *testing.T, eng engine.Engine, labels map[string]string) (*discovery.BackupSpec, Deps) {
	t.Helper()
	d := Deps{
		Runtime: runtimetest.New(),
		Engine:  eng,
		Config: &config.Config{
			Destinations:       map[string]config.Destination{"local": {URL: "/repos"}},
			DefaultDestination: "local",
			HostRoots:          map[string]string{volumesRoot: volumesRoot},
			EnableExec:         true,
		},
		Resolver: func(string) (string, error) { return "synthetic-password", nil },
		HostID:   "h_0123456789ab",
	}
	all := map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw"}
	for k, v := range labels {
		all[k] = v
	}
	spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "app", State: "running", Labels: all,
		Mounts: []runtime.Mount{{Type: runtime.MountVolume, Name: "app-data", Source: volumesRoot + "/app-data/_data", Destination: "/data"}},
	}, d.Config)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	return spec, d
}

// TestArgvOfAnUnchangedService compares the backup and forget commands of
// services with nothing unusual about them with those the last release ran. A
// different forget deletes different snapshots, and a different backup can start
// a new series beside the old one. The additions are the host's tag, and the dry
// run ahead of a delete by id.
func TestArgvOfAnUnchangedService(t *testing.T) {
	stream := map[string]string{"ballast.volumes": "none", "ballast.stream.db.command": "dump"}
	var got, hostless strings.Builder
	for _, tc := range []struct {
		name, global string
		labels       map[string]string
	}{
		{name: "no retention set anywhere"},
		{name: "a global policy", global: "last=3,daily=7,within=30d"},
		{name: "a global policy with tags", global: "daily=7,keep-tags=a,keep-tags=b"},
		{name: "one label", global: "daily=7", labels: map[string]string{"ballast.retention.last": "3"}},
		{name: "every label", labels: map[string]string{
			"ballast.retention.last": "1", "ballast.retention.hourly": "2", "ballast.retention.daily": "3",
			"ballast.retention.weekly": "4", "ballast.retention.monthly": "5", "ballast.retention.yearly": "6",
			"ballast.retention.within": "30d", "ballast.retention.keep-tags": "a,b"}},
		{name: "the alias prefix", labels: map[string]string{"tagwright.backup.retention.weekly": "2"}},
		{name: "a zero beside a rule", labels: map[string]string{"ballast.retention.daily": "0", "ballast.retention.within": "7d"}},
		{name: "a policy of nothing", global: "daily=0"},
		{name: "tags and excludes", labels: map[string]string{"ballast.tags": "a,b", "ballast.exclude": "*.log"}},
		{name: "a dump", labels: stream},
		{name: "a dump beside a volume", labels: map[string]string{
			"ballast.stream.db.command": "dump", "ballast.stream.db.filename": "db.sql", "ballast.stream.log.command": "dump"}},
	} {
		dir := t.TempDir()
		argv := filepath.Join(dir, "argv")
		script := "#!/bin/sh\ncase \"$1\" in\nbackup) printf '%s\\n' \"$*\" >> '" + argv + "'; cat >/dev/null; echo '{\"message_type\":\"summary\",\"snapshot_id\":\"" + testSnapshotID + "\"}';;\n" +
			"forget) printf '%s\\n' \"$*\" >> '" + argv + "'; echo '[{\"keep\":[{\"id\":\"" + testSnapshotID + "\",\"time\":\"2026-01-19T00:00:00Z\"}],\"remove\":[{\"id\":\"0ld1\",\"time\":\"2026-01-01T00:00:00Z\"},{\"id\":\"0ld2\",\"time\":\"2026-01-02T00:00:00Z\"}]}]';;\nesac\n"
		testscript.Write(t, filepath.Join(dir, "restic"), script)
		spec, d := labeledRun(t, engine.NewRestic(filepath.Join(dir, "restic")), tc.labels)
		d.Config.Retention = tc.global
		if err := RunBackup(context.Background(), spec, d); err != nil {
			t.Fatalf("%s: RunBackup: %v", tc.name, err)
		}
		b, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&got, "# %s\n%s", tc.name, b)
		for _, line := range strings.SplitAfter(string(b), "\n") {
			if strings.HasPrefix(line, "backup ") && strings.Count(line, " --tag host_id=h_0123456789ab ") != 1 {
				hostless.WriteString(line)
			}
		}
	}
	if hostless.Len() > 0 {
		t.Errorf("backups without this host's tag:\n%s", hostless.String())
	}

	want, err := os.ReadFile("testdata/argv.golden")
	if err != nil {
		t.Fatal(err)
	}
	untagged := regexp.MustCompile(` --tag host_id=h_0123456789ab`).ReplaceAllString(got.String(), "")
	// The forget of the last release is asked for its list now, with the same
	// policy, and what is on it is deleted by id.
	const dryRun, deletes = "forget --dry-run --no-lock --json", "forget 0ld1 0ld2\n"
	services := strings.Count(untagged, "# ")
	if n, m := strings.Count(untagged, dryRun), strings.Count(untagged, deletes); n != services || m != services {
		t.Errorf("%d dry runs and %d deletes by id for %d services\n%s", n, m, services, untagged)
	}
	untagged = strings.NewReplacer(dryRun, "forget --json", deletes, "").Replace(untagged)
	if untagged != string(want) {
		t.Errorf("the commands are not those of the last release\n--- got\n%s--- want\n%s", untagged, want)
	}
}

// TestKeepTagsAloneKeepsTheGlobalRules: a policy of tags alone has restic delete
// every snapshot without the tag, so it is never sent. The label adds its tags
// to the global policy, and a global policy of tags adds them to the default.
func TestKeepTagsAloneKeepsTheGlobalRules(t *testing.T) {
	for _, tc := range []struct {
		name, global string
		labels       map[string]string
		want         engine.RetentionPolicy
	}{
		{name: "the label, over the built-in default", labels: map[string]string{"ballast.retention.keep-tags": "pinned"},
			want: engine.RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 6, KeepTags: []string{"pinned"}}},
		{name: "the label, over a global policy", global: "last=3,keep-tags=yearly", labels: map[string]string{"ballast.retention.keep-tags": "pinned"},
			want: engine.RetentionPolicy{Last: 3, KeepTags: []string{"pinned", "yearly"}}},
		{name: "the label beside a zero", global: "last=3", labels: map[string]string{"ballast.retention.keep-tags": "pinned", "ballast.retention.daily": "0"},
			want: engine.RetentionPolicy{Last: 3, KeepTags: []string{"pinned"}}},
		{name: "the global policy", global: "keep-tags=pinned",
			want: engine.RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 6, KeepTags: []string{"pinned"}}},
		{name: "the label and the global policy", global: "keep-tags=yearly", labels: map[string]string{"ballast.retention.keep-tags": "pinned"},
			want: engine.RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 6, KeepTags: []string{"pinned", "yearly"}}},
		{name: "the label, over a global policy that keeps nothing", global: "daily=0", labels: map[string]string{"ballast.retention.keep-tags": "pinned"},
			want: engine.RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 6, KeepTags: []string{"pinned"}}},
		{name: "a global policy that keeps nothing but tags", global: "last=0,keep-tags=pinned",
			want: engine.RetentionPolicy{Daily: 7, Weekly: 4, Monthly: 6, KeepTags: []string{"pinned"}}},
		// restic refuses this one, and the run fails.
		{name: "a policy with no rule and no tag stays one", global: "daily=0", want: engine.RetentionPolicy{}},
		{name: "the label beside a rule stays a full policy", global: "last=3", labels: map[string]string{"ballast.retention.keep-tags": "pinned", "ballast.retention.within": "7d"},
			want: engine.RetentionPolicy{Within: "7d", KeepTags: []string{"pinned"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := usedRepo()
			spec, d := labeledRun(t, eng, tc.labels)
			d.Config.Retention = tc.global
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if len(eng.plans) != 1 || !reflect.DeepEqual(eng.plans[0], tc.want) {
				t.Errorf("forget policies = %+v, want one: %+v", eng.plans, tc.want)
			}
		})
	}
}

// TestLabelsThatHoldRetention: a service whose labels put its old snapshots at
// risk is backed up, and nothing of it is deleted. The run passes, with no
// retention in its record, and the notification says why.
func TestLabelsThatHoldRetention(t *testing.T) {
	streams := func(field ...string) map[string]string {
		labels := map[string]string{"ballast.stream.app.command": "dump", "ballast.stream.wiki.command": "dump"}
		for i := 0; i < len(field); i += 2 {
			labels["ballast.stream."+field[i]] = field[i+1]
		}
		return labels
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		held   []string // what the notification has to say, nothing when retention runs
	}{
		{"a negative value", map[string]string{"ballast.retention.daily": "-1"}, []string{`ballast.retention.daily is "-1"`}},
		{"a negative value beside a good one", map[string]string{"ballast.retention.daily": "-1", "ballast.retention.last": "3"}, []string{`ballast.retention.daily is "-1"`}},
		{"a negative value under the alias", map[string]string{"tagwright.backup.retention.yearly": "-20"}, []string{`retention.yearly is "-20"`}},
		{"two negative values", map[string]string{"ballast.retention.hourly": "-1", "ballast.retention.weekly": "-2"}, []string{"retention.hourly", "retention.weekly"}},
		{"one file name on two streams", streams("app.filename", "dump.sql", "wiki.filename", "dump.sql"), []string{`"app" and "wiki"`, `"dump.sql"`, "copy the dumps you still need"}},
		{"a file name that is the other stream's id", streams("app.filename", "wiki"), []string{`"app" and "wiki"`}},
		{"two spellings of one file name", streams("app.filename", "dump.sql", "wiki.filename", "/./dump.sql"), []string{`"app" and "wiki"`}},
		{"two file names", streams("app.filename", "app.sql", "wiki.filename", "wiki.sql"), nil},
		{"one file name in two folders", streams("app.filename", "app/dump.sql", "wiki.filename", "wiki/dump.sql"), nil},
		{"a zero", map[string]string{"ballast.retention.daily": "0"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := leftRepo()
			spec, d := labeledRun(t, eng, tc.labels)
			d.StateDir = t.TempDir()
			notifier, sent := captureNotifier(t)
			d.Notifier = notifier
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if want := 1 + len(spec.Streams); len(eng.backups) != want {
				t.Errorf("%d backups, want %d", len(eng.backups), want)
			}
			rec := readRunRecord(t, d.StateDir, "app")
			if rec.Exit != 0 || rec.Error != nil || rec.SnapshotID == nil {
				t.Errorf("record = %+v, want a pass with a snapshot", rec)
			}
			if held := len(tc.held) > 0; held != (len(eng.deleted) == 0) || held != (rec.Retention == nil) {
				t.Errorf("deleted %v and retention %v in the record, want retention held: %v", eng.deleted, rec.Retention, held)
			}
			checkOutcome(t, sent, tc.held...)
		})
	}
}

// checkOutcome checks the one notification of a run that passed: Info when it
// deleted old snapshots as usual, a Warning that holds texts when it did not.
func checkOutcome(t *testing.T, sent *captureBackend, texts ...string) {
	t.Helper()
	if len(sent.sent) != 1 {
		t.Fatalf("%d notifications, want 1", len(sent.sent))
	}
	n, level, title := sent.sent[0], courier.LevelInfo, "Backup OK: app"
	if len(texts) > 0 {
		level, title = courier.LevelWarning, "Backup OK, no old snapshots deleted: app"
	}
	if n.Level != level || n.Title != title {
		t.Errorf("notification is %q at %v, want %q at %v", n.Title, n.Level, title, level)
	}
	for _, text := range texts {
		if !strings.Contains(n.Body, text) {
			t.Errorf("notification %q does not say %q", n.Body, text)
		}
	}
}

// A negative number in the global policy fails the run after its snapshot, as
// any other value it cannot read does.
func TestNegativeGlobalPolicyFailsTheRun(t *testing.T) {
	eng := leftRepo()
	spec, d := labeledRun(t, eng, nil)
	d.Config.Retention = "last=3,daily=-1"
	err := RunBackup(context.Background(), spec, d)
	if err == nil || !strings.Contains(err.Error(), `retention "daily"`) {
		t.Errorf("RunBackup = %v, want an error that names daily", err)
	}
	if len(eng.backups) != 1 || len(eng.deleted) != 0 {
		t.Errorf("%d backups, and deleted %v, want the backup and no delete", len(eng.backups), eng.deleted)
	}
}

// hostRun is one backup run of a host, at its time. A capital letter is the host
// on the last release, whose snapshots do not name it.
type hostRun struct {
	host string
	at   time.Duration // since midnight before the first night
}

// hourly reads a run an hour, a letter each for the host.
func hourly(seq string) (runs []hostRun) {
	for i, host := range seq {
		runs = append(runs, hostRun{string(host), time.Duration(i) * time.Hour})
	}
	return runs
}

// nightly reads runs like "b2+9s": host b, 9 seconds after midnight of night 2.
// They are in the order in which they save their snapshot and look at the
// others. The time is when a run begins, so two runs whose backups overlap can
// stand in the order opposite to their times.
func nightly(t *testing.T, seq string) (runs []hostRun) {
	t.Helper()
	for _, f := range strings.Fields(seq) {
		night, later, _ := strings.Cut(f[1:], "+")
		n, err := strconv.Atoi(night)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Duration(n-1) * 24 * time.Hour
		if later != "" {
			d, err := time.ParseDuration(later)
			if err != nil {
				t.Fatal(err)
			}
			at += d
		}
		runs = append(runs, hostRun{f[:1], at})
	}
	return runs
}

// lastRecord is a run record as the last release wrote it. It is read once.
var lastRecord = sync.OnceValues(func() (run record.Run, err error) {
	text, err := os.ReadFile("testdata/run-00.07.00.json")
	if err == nil {
		err = json.Unmarshal(text, &run)
	}
	return run, err
})

// recorded leaves in stateDir what the last release wrote about a run of the host
// that saved the snapshot id and began at a time. The rest is as one of its runs
// wrote it, in five seconds and against real restic, unless edit changes it: a
// volume, whose snapshot has the id, and two dumps, db of 7 bytes and log of 8.
func recorded(t *testing.T, stateDir, hostID, id string, at time.Time, edit ...func(*record.Run)) {
	t.Helper()
	run, err := lastRecord()
	if err != nil {
		t.Fatal(err)
	}
	run.Streams = slices.Clone(run.Streams)
	start := rfc3339(at)
	run.RunID, run.HostID, run.SnapshotID, run.SnapshotTime = fmt.Sprintf("01%024X", at.UnixNano()), hostID, &id, &start
	run.StartedAt, run.FinishedAt = start, rfc3339(at.Add(5*time.Second))
	for _, change := range edit {
		change(&run)
	}
	if _, err := record.Write(stateDir, &run); err != nil {
		t.Fatal(err)
	}
}

// hostRuns plays runs against one repository and returns how each one ended. The
// outcomes are f, the old snapshots were deleted by the policy, k, the same but the
// ones without a host tag were all kept, o, the same but the ones without a host tag
// were kept when another host made them, h, they were all kept and the run passed,
// and F, they were all kept and the run failed. A run of the last release is -, and
// deletes nothing here. The repository always has one snapshot without a host tag
// that the policy does not keep, from the host that runs first. When snapshots with
// the tag of another host were among those deleted, its letter follows, as in f(a).
func hostRuns(t *testing.T, runs []hostRun, labels map[string]string) (outcomes []string, last error) {
	t.Helper()
	eng := usedRepo()
	midnight := eng.next
	eng.step = time.Second
	states := t.TempDir()
	made := map[string]string{} // which host made a snapshot without a tag, by its id
	sizes := map[string]uint64{"db": 7, "log": 8}
	for i, run := range runs {
		host := strings.ToLower(run.host)
		hostID, stateDir := "h_"+strings.Repeat(host, 8), filepath.Join(states, host)
		if i == 0 {
			made[eng.snaps[0].ID] = host
			recorded(t, stateDir, hostID, eng.snaps[0].ID, eng.snaps[0].Time)
		}
		eng.next = midnight.Add(run.at)
		if run.host != host {
			id := eng.add("app", []string{"ballast", "service=app", "fs"}, nil)
			made[id] = host
			recorded(t, stateDir, hostID, id, midnight.Add(run.at))
			for _, label := range slices.Sorted(maps.Keys(labels)) {
				stream := strings.Split(label, ".")[2]
				made[eng.add("app", []string{"ballast", "service=app", "stream=" + stream}, nil, sizes[stream])] = host
			}
			outcomes = append(outcomes, "-")
			continue
		}
		spec, d := labeledRun(t, eng, labels)
		d.HostID, d.StateDir, d.Logger = hostID, stateDir, slog.New(slog.DiscardHandler)
		eng.deleted = nil
		last = RunBackup(context.Background(), spec, d)
		var others []string
		untagged, gone, theirs, theirsGone := 0, 0, 0, 0
		for _, s := range eng.snaps {
			id, deleted := SnapshotHost(s), slices.Contains(eng.deleted, s.ID)
			if id == "" && made[s.ID] != host {
				theirs++
				if deleted {
					theirsGone++
				}
			}
			switch {
			case id == "" && deleted:
				untagged, gone = untagged+1, gone+1
			case id == "":
				untagged++
			case id != d.HostID && deleted:
				others = append(others, id[2:3])
			}
		}
		slices.Sort(others)
		applied := "f"
		if gone == 0 {
			applied = "k"
		} else if theirsGone == 0 && gone == untagged-theirs && theirs > 0 {
			applied = "o"
		} else if gone < untagged {
			applied = "?"
		}
		if len(others) > 0 {
			applied += "(" + strings.Join(slices.Compact(others), "") + ")"
		}
		switch deleted := len(eng.deleted) > 0; {
		case deleted && last == nil:
			outcomes = append(outcomes, applied)
		case !deleted && last == nil:
			outcomes = append(outcomes, "h")
		case !deleted:
			outcomes = append(outcomes, "F")
		default:
			outcomes = append(outcomes, "!")
		}
	}
	return outcomes, last
}

// TestHostsOnOneRepository says how each run of two or three hosts on one
// repository ends. See hostRuns for the letters.
func TestHostsOnOneRepository(t *testing.T) {
	dumps := map[string]string{"ballast.stream.db.command": "dump", "ballast.stream.log.command": "dump"}
	for _, tc := range []struct{ name, seq, want string }{
		{"one host", "a1 a2 a3 a4", "ffff"},
		{"one host, with a second run by hand", "a1 a1+1m a2", "fff"},

		{"two hosts, one after the other", "a1 b1+1m a2 b2+1m a3 b3+1m", "fhFFFF"},
		// b's backup begins later and ends first, so b sees a's snapshot of the
		// night before and not the one of this night.
		{"two backups that overlap", "b1+5s a1 b2+5s a2 b3+5s a3 b4+5s a4", "fhhFFFFF"},
		{"two backups that overlap, the other way", "b1 a1+5s b2 a2+5s b3 a3+5s", "fhFFFF"},
		// On night 2, b sees a snapshot of a that is older than its own first one.
		{"the order swaps", "a1 b1+9s b2 a2+9s a3 b3+9s b4 a4+9s", "fhhFFFFF"},
		{"the order swaps on night 3", "a1 b1+9s a2 b2+9s b3 a3+9s", "fhFFFF"},
		{"three hosts", "a1 b1+9s c1+18s a2 b2+9s c2+18s a3 b3+9s c3+18s", "fhhFFFFFF"},
		{"three hosts, and their order turns round", "a1 b1+9s c1+18s c2 b2+9s a2+18s a3 c3+9s b3+18s", "fhhhFFFFF"},

		{"a run by hand after a failed one", "a1 b1+9s a2 b2+9s b2+1h a3", "fhFFFF"},
		{"a run by hand on the second host's first night", "a1 b1+9s b1+1m a2 b2+9s", "fhhFF"},
		{"one host runs every hour, the other every night", "a1 a1+1h b1+90m a1+2h a1+3h a1+4h a1+5h b2+90m", "ffhFFhhF"},

		// The old host's snapshots go once it has been silent for a week more than usual.
		{"a rebuilt host, a day after the old one's last run", "a1 a2 b3 b4 b5 b11", "ffhkkf(a)"},
		{"a rebuilt host, a week after", "a1 a2 b9 b10 b11", "ffhkf(a)"},
		{"a rebuilt host, two hours after", "a1 a2 b2+2h b3 b4 b11", "ffhhkf(a)"},
		{"a rebuilt host, ten hours after", "a1 a2 b2+10h b3+10h b4+10h b10+10h", "ffhhkf(a)"},
		{"a rebuilt host, twenty hours after", "a1 a2 b2+20h b3+20h b4+20h b10+20h", "ffhkkf(a)"},
		{"a rebuilt host that is off for three nights", "a1 a2 b3 b7 b8 b11", "ffhhkf(a)"},
		{"a host rebuilt twice", "a1 a2 b3 b4 b11 c12 c13 c26", "ffhkf(a)hk(a)f(ab)"},
		{"a rebuilt host that ran every hour", "a1 a1+1h a1+2h a1+3h a1+4h a1+5h b1+5h40m b1+6h40m b1+7h40m b3 b9", "ffffffhkkkf(a)"},
		{"a rebuilt host that runs every hour, the old one every night", "a1 a2 a3 b3+12h b3+13h b3+20h b4+11h b4+12h b4+13h b11+1h", "fffhkkkkkf(a)"},
		// a's last snapshot lies between b's, so a policy would delete it.
		{"a dead host that ran once beside the new one", "a1 b1+9s a2 b3 b4 b5 b6", "fhFFFhh"},
		{"a host that comes back once", "a1 a2 b3 b4 b11 a12 b13", "ffhkf(a)FF"},

		// The second host runs again before the first one does, and deletes no
		// snapshot of it. That the first is alive shows in how often it ran.
		{"a second host that runs twice in a moment on its first night", "a1 b1+9s b1+20s a2 b2+9s", "fhkFF"},
		{"a second host that runs more often from the start", "a1 b1+1h b1+2h a2", "fhkF"},
		{"a second host at noon", "a1 a2 a3 a4 b4+12h b4+12h30m a5 b5+12h", "ffffhkFF"},
		{"a second host at noon that runs every hour", "a1 a2 a3 a4 b4+12h b4+13h b4+14h b4+23h a5 b5+1h", "ffffhkkkFF"},
		{"a second host, the first ran by hand a moment after its last run", "a1 a2 a3 a4 a4+5m b4+12h b4+13h", "fffffhk"},
		{"a second host, the first ran by hand four times", "a1 a2 a3 a4 a4+1m a4+2m a4+3m a4+4m b4+12h b4+13h", "ffffffffhk"},
		{"a second host, the first is new and ran twice in a row", "a1 a1+5m b1+1h b1+2h", "ffhk"},
		{"a second host at noon on a Saturday, the first runs on weekdays", "a2 a5 a6 a7 a8 a9 b10+12h b10+13h b11+12h a12", "ffffffhkkF"},
		{"three hosts, one dead, one alive and one new", "c1 a9+1h a10 a11 b11+12h b11+13h", "fhf(c)f(c)hk(c)"},
		{"three hosts, two alive and one new", "a1 c1+9s a2 c2+9s b2+12h b2+13h", "fhFFhk"},

		// The first run with a host tag is the first one after an upgrade. What is
		// older has none, and is all of the first host's.
		{"one host, after an upgrade", "A1 A2 A3 a4 a4+1m a5 a6", "---ffff"},
		{"a second host at noon, after an upgrade", "A1 A2 A3 a4 b4+12h b4+12h30m b4+13h a5 b5+12h a6 b6+12h", "---fhkkFFFF"},
		{"a second host at noon that runs every hour, two nights after an upgrade", "A1 A2 A3 a4 a5 b5+12h b5+13h b5+14h b5+23h a6 b6+1h a7", "---ffhkkkFFF"},
		{"two hosts that shared it before the upgrade", "A1 B1+9s A2 B2+9s a3 b3+9s a4 b4+9s a5 b5+9s", "----ohFFFF"},
		{"a second host beside a weekly one, after an upgrade", "A1 A8 A15 a22 b24 b25 b26 b27 b28 a29 b30", "---fhkkkkFF"},
		{"a second host beside a weekly one, after two runs with a tag", "A1 A8 a15 a22 b24 b25 b26 b27 b28 a29 b30", "--ffhkkkkFF"},
		{"a rebuilt host, a day after an upgrade", "A1 A2 A3 a4 b5 b6 b7 b13", "---fhkkf(a)"},
		{"a rebuilt host, two hours after an upgrade", "A1 A2 A3 a4 b4+2h b5 b6 b7 b13", "---fhhkkf(a)"},
		{"a rebuilt host that ran every week, after an upgrade", "A1 A8 A15 a22 b24 b25 b32 b37", "---fhkkf(a)"},
		{"two hosts that shared it before the upgrade, and the second one runs by hand", "B1 A1+9s B2 A2+9s b3 a3+12h a3+13h a3+20h", "----ohoo"},

		// The first host has not run since its upgrade, or it was not upgraded, so
		// no snapshot has a host tag when the second one runs.
		{"a second host that runs before the first has run since the upgrade", "A1 A2 A3 b3+12h a4 b4+12h", "---hhF"},
		{"a second host that runs twice before the first has run since the upgrade", "A1 A2 A3 b3+12h b3+13h a4 b4+12h", "---hkhF"},
		{"a second host beside one that stays on the last release", "A1 A2 A3 b3+12h A4 b4+12h A5 b5+12h b5+13h", "---h-k-kk"},
		{"a second host beside a weekly one that stays on the last release", "A1 A8 A15 b17 b18 b21 A22 b23 b30", "---hkk-kk"},
		{"two hosts that shared it before the upgrade, and one stays on the last release", "A1 B1+9s A2 B2+9s a3 B3+9s a4 B4+9s a5", "----o-o-o"},
		{"three hosts, one dead, one on the last release and one new", "c1 A10 A11 A12 b12+12h b12+13h A13 b13+12h", "f---hk(c)-k(c)"},
		{"a rebuilt host that never ran with a host tag", "A1 A2 A3 b3+12h b4+13h b11+1h", "---hkf"},
		{"a rebuilt host that ran every week and never with a host tag", "A1 A8 A15 b17 b20 b25 b30", "---hkkf"},
		{"the first host stays on the last release and is given up", "A1 A2 A3 b3+12h A4 b4+12h b12+1h", "---h-kf"},

		{"a second host while the first is off for two nights", "a1 a2 a3 b4+12h b4+13h a6", "fffhkF"},
		{"a second host while the first is off for a week", "a1 a2 a3 b10+12h b10+13h a11", "fffhkF"},
		{"a rebuilt host that ran once a month", "a1 a31 a61 b63 b64 b105 b107", "fffhkkf(a)"},
		// This one loses snapshots of a host that is alive.
		{"a second host while the first is off for nine nights", "a1 a2 a3 b12+12h b12+13h a13", "fffhf(a)F"},
	} {
		for _, labels := range []map[string]string{nil, dumps} {
			t.Run(fmt.Sprintf("%s, %d dumps", tc.name, len(labels)), func(t *testing.T) {
				if got, _ := hostRuns(t, nightly(t, tc.seq), labels); strings.Join(got, "") != tc.want {
					t.Errorf("%s ended %s, want %s", tc.seq, strings.Join(got, ""), tc.want)
				}
			})
		}
	}

}

// A second host runs at any mix of times beside one on the last release, which
// goes on or is upgraded meanwhile. It deletes no snapshot of that host. Once the
// first host is overdue, it deletes them.
func TestSecondHostBesideOneWithoutATag(t *testing.T) {
	const slots = 7 // of the second host, over two periods of the first
	for _, tc := range []struct {
		period time.Duration
		before int // runs of the first host
	}{{time.Hour, 8}, {24 * time.Hour, 3}, {7 * 24 * time.Hour, 3}} {
		for _, first := range []string{"A", "a"} { // from its next run on
			for mask := 1; mask < 1<<slots; mask++ {
				var runs []hostRun
				for n := range tc.before {
					runs = append(runs, hostRun{"A", time.Duration(n) * tc.period})
				}
				last := time.Duration(tc.before-1) * tc.period
				for slot := range slots {
					at := last + time.Duration(slot+1)*tc.period/4 + time.Minute
					if slot == 3 {
						runs = append(runs, hostRun{first, last + tc.period})
					}
					if mask&(1<<slot) != 0 {
						runs = append(runs, hostRun{"b", at})
					}
				}
				got, _ := hostRuns(t, runs, nil)
				for i, run := range runs {
					if run.host == "b" && strings.ContainsAny(got[i], "f?(!") {
						t.Fatalf("period %v: %v ended %v, and run %d deleted snapshots of the first host", tc.period, runs, got, i+1)
					}
				}
				if first == "a" {
					continue
				}
				got, _ = hostRuns(t, append(runs, hostRun{"b", last + tc.period + waitFor(tc.period) + time.Minute}), nil)
				if end := got[len(got)-1]; end != "f" {
					t.Fatalf("period %v: %v, and one run of b when the first host is overdue, ended %v, want f for that run", tc.period, runs, got)
				}
			}
		}
	}
}

// A snapshot without a host tag is deleted at once when a run record of this host
// accounts for it. Any other stays until a host that made it would be overdue, the
// run passes, and the log says why and until when. The repository has the files and
// a dump of three nights, and state fills the state folder.
func TestSnapshotsWithoutATagNeedARecord(t *testing.T) {
	const host, other = "h_0123456789ab", "h_aaaaaaaa"
	const nights, day = 3, 24 * time.Hour // of the last release
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ulid := func(n int) string { return fmt.Sprintf("01MARNKTT4CPNY5F7NSGFD5V%02d.json", n) }
	// saved are the snapshots, by a name like files2. rec writes the record of a night,
	// by the host, and every one of each night, the last with an edit.
	type folder struct {
		dir, runs string
		saved     map[string]string
		rec       func(night int, edit ...func(*record.Run))
	}
	every := func(edit ...func(*record.Run)) func(*testing.T, folder) {
		return func(_ *testing.T, f folder) { f.rec(0); f.rec(1); f.rec(2, edit...) }
	}
	const all = "files0 dump0 files1 dump1 files2 dump2"
	for _, tc := range []struct {
		name   string
		state  func(t *testing.T, f folder)
		twin   bool // another host saved a dump in the last run too, of the same stream and size
		stay   string
		gap    time.Duration // the longest between those that stay, a day when it is 0
		unread int
	}{
		{name: "a record of every run", state: every()},
		{name: "a record of the last run alone", stay: "files0 dump0 files1 dump1", state: func(_ *testing.T, f folder) { f.rec(2) }},
		{name: "a good record beside one that is cut short", stay: "files0 dump0 files1 dump1", unread: 1, state: func(t *testing.T, f folder) {
			f.rec(2)
			write(t, filepath.Join(f.runs, ulid(1)), "{\"record\":")
		}},
		{name: "a record of every run but the first", stay: "files0 dump0", state: func(_ *testing.T, f folder) { f.rec(1); f.rec(2) }},
		{name: "a last run that failed and saved nothing of its own", state: func(_ *testing.T, f folder) {
			every()(nil, f)
			f.rec(2, func(run *record.Run) {
				run.RunID, run.SnapshotID, run.Streams, run.Exit = "01MARNKTT4CPNY5F7NSGFD5V99", nil, nil, 1
			})
		}},

		{name: "a last run that could not read every file, so its record names the dump", stay: "files2", state: func(_ *testing.T, f folder) {
			dump := f.saved["dump2"]
			every(func(run *record.Run) { run.SnapshotID, run.Exit = &dump, 1 })(nil, f)
		}},
		{name: "a last run that was killed", stay: "files2 dump2", state: func(_ *testing.T, f folder) { f.rec(0); f.rec(1) }},
		{name: "a record of the run in the middle", stay: "files0 dump0 files2 dump2", gap: 2 * day, state: func(_ *testing.T, f folder) { f.rec(1) }},

		// The record of a dump has the stream, the size and the time of the run.
		{name: "files, and a dump of another host", stay: "dump2", state: every(func(run *record.Run) { run.Streams = nil })},
		{name: "files and a dump, and that of another host has another name", stay: "dump2", state: every(func(run *record.Run) { run.Streams[0].ID = "db2" })},
		{name: "files and a dump, and that of another host has another size", stay: "dump2", state: every(func(run *record.Run) { run.Streams[0].Bytes = 6 })},
		{name: "files and a dump that failed", stay: "dump2", state: every(func(run *record.Run) { run.Streams[0].Exit = 1 })},
		{name: "files and a dump that the engine failed on", stay: "dump2", state: every(func(run *record.Run) { run.Streams[0].Error = new(string) })},
		{name: "a dump of another host, right before the run", stay: "dump2", state: every(func(run *record.Run) { run.StartedAt = rfc3339(start.Add(2*day + 2*time.Second)) })},
		{name: "a dump of another host, right after the run", stay: "dump2", state: every(func(run *record.Run) { run.FinishedAt = rfc3339(start.Add(2 * day)) })},
		{name: "a dump in the last fraction of a second", state: every(func(run *record.Run) { run.FinishedAt = rfc3339(start.Add(2*day + time.Second)) })},
		{name: "a dump of another host that looks like the one of the run", twin: true, stay: "dump2 twin", state: every()},
		{name: "a record with no time", stay: "dump2", state: every(func(run *record.Run) { run.StartedAt = "" })},
		{name: "a record with no end", stay: "dump2", state: every(func(run *record.Run) { run.FinishedAt = "" })},
		{name: "a run of dumps alone, whose own dump is gone", stay: "files2 dump2", state: every(func(run *record.Run) {
			gone := strings.Repeat("0", 64)
			run.Paths, run.Streams, run.SnapshotID = nil, run.Streams[:1], &gone
		})},

		// Its own dump has a tag, so one without is not its own, whatever fits.
		{name: "a dump of another host during a run of this release", stay: "files2 dump2", state: every(func(run *record.Run) { run.BallastVersion = "00.07.01" })},
		{name: "a dump of another host during a run of a build without a version", stay: "files2 dump2", state: every(func(run *record.Run) { run.BallastVersion = "unknown" })},

		{name: "no folder", stay: all, state: func(*testing.T, folder) {}},
		{name: "the records of another host, in a copied folder", stay: all, state: func(_ *testing.T, f folder) {
			for n := range nights {
				f.rec(n, func(run *record.Run) { run.HostID = other })
			}
		}},
		{name: "a record that is cut short after the snapshot", stay: all, unread: 1, state: func(t *testing.T, f folder) {
			f.rec(2)
			files, _ := filepath.Glob(filepath.Join(f.runs, "*.json"))
			text, err := os.ReadFile(files[0])
			end := strings.Index(string(text), f.saved["files2"]) + len(f.saved["files2"]) + 2
			if err := errors.Join(err, os.Truncate(files[0], int64(end))); err != nil || end < 100 {
				t.Fatal(err, end)
			}
		}},
		{name: "records that are empty, zeros, no object, or name no snapshot", stay: all, unread: 4, state: func(t *testing.T, f folder) {
			id := f.saved["files2"]
			for n, text := range []string{"", strings.Repeat("\x00", 900), `["` + id + `"]`, `{"host_id":"` + host + `","snapshot_id":["` + id + `"]}`,
				`{"host_id":"` + host + `","snapshot_id":null}`, `{"host_id":"` + host + `","snapshot_id":""}`, `{"host_id":"` + host + `","snapshot_id":"` + id[:8] + `"}`} {
				write(t, filepath.Join(f.runs, ulid(n)), text)
			}
		}},
		{name: "a record that cannot be read", stay: all, unread: 1, state: func(t *testing.T, f folder) {
			if err := errors.Join(os.MkdirAll(f.runs, 0o755), os.Symlink("gone", filepath.Join(f.runs, ulid(1)))); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a folder that cannot be listed", stay: all, unread: 1, state: func(t *testing.T, f folder) { write(t, f.runs, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &repoEngine{step: time.Second}
			f := folder{dir: t.TempDir(), saved: map[string]string{}}
			f.runs = filepath.Join(f.dir, "runs", "app")
			f.rec = func(n int, edit ...func(*record.Run)) {
				// The record has a dump called log too, which is not in the repository.
				recorded(t, f.dir, host, f.saved[fmt.Sprint("files", n)], start.Add(time.Duration(n)*day), edit...)
			}
			for n := range nights {
				at := start.Add(time.Duration(n) * day)
				eng.next = at
				f.saved[fmt.Sprint("files", n)] = eng.add("app", []string{"ballast", "service=app", "fs"}, nil)
				eng.next = at.Add(3 * time.Second / 2)
				f.saved[fmt.Sprint("dump", n)] = eng.add("app", []string{"ballast", "service=app", "stream=db"}, nil, 7)
			}
			if tc.twin {
				f.saved["twin"] = eng.add("app", []string{"ballast", "service=app", "stream=db"}, nil, 7)
			}
			old := slices.Clone(eng.snaps)
			tc.state(t, f)
			var stay []string
			var last time.Time
			for _, name := range strings.Fields(tc.stay) {
				stay = append(stay, f.saved[name])
				for _, s := range old {
					if s.ID == f.saved[name] {
						last = s.Time
					}
				}
			}

			// The next night, the last moment at which such a host may still run, and
			// right after that.
			due := last.Add(waitFor(max(tc.gap, day)))
			type nightRun struct {
				at   time.Time
				stay []string
			}
			runs := []nightRun{{start.Add(nights * day), stay}}
			if stay != nil {
				runs = append(runs, nightRun{due, stay}, nightRun{due.Add(time.Second), nil})
			}
			for _, run := range runs {
				eng.next, eng.deleted = run.at, nil
				spec, d := labeledRun(t, eng, nil)
				var log bytes.Buffer
				d.StateDir, d.HostID, d.Logger = f.dir, host, slog.New(slog.NewJSONHandler(&log, nil))
				if err := RunBackup(context.Background(), spec, d); err != nil {
					t.Fatalf("the run at %v failed: %v", run.at, err)
				}
				var left []string
				for _, s := range old {
					if !slices.Contains(eng.deleted, s.ID) {
						left = append(left, s.ID)
					}
				}
				if !slices.Equal(left, run.stay) {
					t.Errorf("the run at %v left %v of the snapshots without a tag, want %v (%s)", run.at, short(left), short(run.stay), tc.stay)
				}
				var kept struct {
					Msg        string
					Service    string
					LastBackup string `json:"last_backup"`
					Until      string
					Unreadable int `json:"unreadable_run_records"`
					Snapshots  []string
				}
				for _, line := range strings.Split(log.String(), "\n") {
					if strings.Contains(line, "without a host tag") {
						if err := json.Unmarshal([]byte(line), &kept); err != nil {
							t.Fatal(err)
						}
					}
				}
				if run.stay == nil {
					if kept.Msg != "" {
						t.Errorf("the run at %v deleted them and logged %+v", run.at, kept)
					}
					continue
				}
				if !strings.Contains(kept.Msg, "no run record of this host accounts for them, and a host") || kept.Service != "app" || kept.LastBackup != rfc3339(last) ||
					kept.Until != rfc3339(due) || kept.Unreadable != tc.unread || !slices.Equal(kept.Snapshots, run.stay) {
					t.Errorf("the run at %v logged %+v, want the reason, the last backup, %s, the end, %s, %d unreadable records and %v", run.at, kept, rfc3339(last), rfc3339(due), tc.unread, short(run.stay))
				}
			}
		})
	}
}

// short cuts the zeros from the ids of a repoEngine.
func short(ids []string) (cut []string) {
	for _, id := range ids {
		cut = append(cut, strings.TrimLeft(id, "0"))
	}
	return cut
}

// write makes a file with its folder.
func write(t *testing.T, path, text string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		t.Fatal(err)
	}
}

// A simHost is one host of a simulated repository. It runs at first, and then every
// so often, runs times.
type simHost struct {
	id          string // a letter
	service     string // app when it is ""
	files, dump bool
	bytes       int           // of its dump. When it is 0, no other host has a dump of that size
	last        int           // how many snapshots of each series its policy keeps, that of the case when it is 0
	first       time.Duration // since midnight of the first day
	every       time.Duration
	runs        int
	upgrade     int            // the number of its first run on this release
	awayBefore  int            // the number of the run it was away before
	away        time.Duration  // how much later that run and all after it come
	odd         map[int]string // what goes wrong in a run, by its number
}

func (h simHost) String() string {
	return fmt.Sprintf("%s: files %v, dump %v of %d bytes, keeps %d, first at %v, every %v, %d runs, away for %v before run %d, upgraded before run %d, odd %v", h.id+h.service, h.files, h.dump, h.size(), h.last, h.first, h.every, h.runs, h.away, h.awayBefore, h.upgrade, h.odd)
}

func (h simHost) at(run int) time.Duration {
	at := h.first + time.Duration(run)*h.every
	if run >= h.awayBefore {
		at += h.away
	}
	return at
}

// waitFor is how long after its last backup a host may still be in use, when the
// longest time between its latest ones is gap: a week more than that, or half of it
// more when that is longer.
func waitFor(gap time.Duration) time.Duration { return gap + max(gap/2, 7*24*time.Hour) }

// What can go wrong in a run of a simHost. In the last one, all its run records are
// gone when it starts.
const (
	oddFails   = "saves nothing"
	oddPartial = "cannot read every file"
	oddKilled  = "is killed after the files"
	oddNoState = "has no records"
)

// A simRun is what one run of this release did to the repository.
type simRun struct {
	host   simHost
	run    int
	now    time.Time
	err    error
	before []engine.Snapshot
	gone   []engine.Snapshot // of those before
}

// simulation plays the runs of hosts against one repository, where the policy of
// each keeps the last snapshots of each series. A run lasts ten seconds. It saves its
// files as it starts and its dump two seconds later, so that other hosts can save
// theirs in between. A run of the last release does what that release did: it applies
// the policy to all that is there, and writes its record. One of this release is a
// RunBackup, and its record gets the times of the simulation. made says which host
// saved a snapshot.
type simulation struct {
	t     *testing.T
	eng   *repoEngine
	dir   string
	made  map[string]simHost
	all   []engine.Snapshot
	specs map[string]*discovery.BackupSpec
	deps  map[string]Deps
}

const (
	simDump = 2 * time.Second  // when a run saves its dump
	simEnds = 10 * time.Second // when it applies the policy
)

func simulate(t *testing.T, dir string, last int, hosts []simHost, after func(*simulation, simRun)) *simulation {
	t.Helper()
	sim := &simulation{t: t, eng: &repoEngine{last: last, deletes: true, step: simDump}, dir: dir,
		made: map[string]simHost{}, specs: map[string]*discovery.BackupSpec{}, deps: map[string]Deps{}}
	type event struct {
		at   time.Duration
		host simHost
		do   func(simHost, int, time.Time)
		run  int
	}
	var events []event
	for _, h := range hosts {
		if h.service == "" {
			h.service = "app"
		}
		for run := range h.runs {
			at := h.at(run)
			if run >= h.upgrade && (h.odd[run] == "" || h.odd[run] == oddNoState) {
				events = append(events, event{at + simEnds, h, func(h simHost, run int, at time.Time) { after(sim, sim.newRun(h, run, at)) }, run})
				continue
			}
			if h.files && h.odd[run] != oddFails {
				events = append(events, event{at, h, func(h simHost, _ int, at time.Time) { sim.save(h, run >= h.upgrade, "fs", at) }, run})
			}
			if h.dump && h.odd[run] != oddFails && h.odd[run] != oddKilled {
				events = append(events, event{at + simDump, h, func(h simHost, _ int, at time.Time) { sim.save(h, run >= h.upgrade, "stream=db", at.Add(simDump)) }, run})
			}
			if h.odd[run] != oddKilled {
				events = append(events, event{at + simEnds, h, sim.runEnds, run})
			}
		}
	}
	slices.SortStableFunc(events, func(a, b event) int { return int(a.at - b.at) })
	for _, e := range events {
		if sim.eng.last = e.host.last; e.host.last == 0 {
			sim.eng.last = last
		}
		e.do(e.host, e.run, simStart.Add(e.host.at(e.run)))
	}
	return sim
}

// thisVersion is the version of this release, as its runs write it in their records.
var thisVersion = sync.OnceValues(func() (string, error) {
	text, err := os.ReadFile("../../VERSION")
	return strings.TrimSpace(string(text)), err
})

var simStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (sim *simulation) hostID(h simHost) string { return "h_" + strings.Repeat(h.id, 8) }

// size is that of the host's dumps.
func (h simHost) size() int {
	if h.bytes > 0 {
		return h.bytes
	}
	return 10 + int(h.id[0]-'a')
}

// save adds a snapshot of the host, as a run that began at a time makes it.
func (sim *simulation) save(h simHost, tagged bool, kind string, at time.Time) {
	tags, paths, size := []string{"ballast", "service=" + h.service, kind}, []string{volumesRoot + "/app-data/_data"}, uint64(1000)
	if tagged {
		tags = append(tags, "host_id="+sim.hostID(h))
	}
	if kind != "fs" {
		paths, size = []string{"/db"}, uint64(h.size())
	}
	sim.eng.next = at
	sim.eng.add(h.service, tags, paths, size)
	sim.note(h)
}

// note writes down whose the newest snapshot is.
func (sim *simulation) note(h simHost) {
	s := sim.eng.snaps[len(sim.eng.snaps)-1]
	sim.made[s.ID] = h
	sim.all = append(sim.all, s)
}

// runEnds is the end of a run of the last release, or of one of this release that
// went wrong: the policy, unless the run failed, and the record.
func (sim *simulation) runEnds(h simHost, run int, at time.Time) {
	var files, dump string
	for _, s := range sim.eng.snaps {
		if sim.made[s.ID].id == h.id && s.Host == h.service && !s.Time.Before(at) {
			if s.Kind() == "fs" {
				files = s.ID
			} else {
				dump = s.ID
			}
		}
	}
	version, err := thisVersion()
	if err != nil {
		sim.t.Fatal(err)
	}
	odd := h.odd[run]
	if odd == "" || odd == oddNoState {
		plan, _ := sim.eng.PlanForget(context.Background(), engine.Repo{}, engine.RetentionPolicy{})
		for _, s := range plan.Remove {
			_ = sim.eng.DeleteSnapshots(context.Background(), engine.Repo{}, s.ID)
		}
	}
	recorded(sim.t, filepath.Join(sim.dir, h.id), sim.hostID(h), files, at, func(r *record.Run) {
		r.Service, r.FinishedAt = h.service, rfc3339(at.Add(simEnds))
		if run >= h.upgrade {
			r.BallastVersion = version
		}
		if !h.files {
			r.Paths = []string{}
		}
		r.Streams = []record.Stream{}
		if dump != "" {
			r.Streams = append(r.Streams, record.Stream{ID: "db", Filename: "db", Bytes: uint64(h.size())})
		}
		if odd != "" && odd != oddNoState {
			r.Exit = 1
		}
		if files == "" || odd == oddPartial {
			r.SnapshotID = &dump
		}
		if *r.SnapshotID == "" {
			r.SnapshotID = nil
		}
	})
}

// newRun is a run of this release.
func (sim *simulation) newRun(h simHost, run int, at time.Time) simRun {
	key := h.id + h.service
	spec := sim.specs[key]
	if spec == nil {
		labels := map[string]string{"ballast.name": h.service}
		if !h.files {
			labels["ballast.volumes"] = "none"
		}
		if h.dump {
			labels["ballast.stream.db.command"] = "dump"
		}
		var d Deps
		spec, d = labeledRun(sim.t, sim.eng, labels)
		d.HostID, d.StateDir, d.Logger = sim.hostID(h), filepath.Join(sim.dir, h.id), slog.New(slog.DiscardHandler)
		var err error
		if d.Version, err = thisVersion(); err != nil {
			sim.t.Fatal(err)
		}
		sim.specs[key], sim.deps[key] = spec, d
	}
	d := sim.deps[key]
	rt := runtimetest.New()
	rt.ExecResults = append(rt.ExecResults, runtimetest.ExecResult{Match: "dump", Stdout: strings.Repeat("x", h.size())})
	d.Runtime = rt
	if h.odd[run] == oddNoState {
		if err := os.RemoveAll(filepath.Join(d.StateDir, "runs")); err != nil {
			sim.t.Fatal(err)
		}
	}
	r := simRun{host: h, run: run, before: slices.Clone(sim.eng.snaps)}
	seen := sim.eng.made
	sim.eng.next = at
	var wrote bytes.Buffer
	d.JSON, d.Stdout = true, &wrote
	r.err = RunBackup(context.Background(), spec, d)
	var rec record.Run
	if err := json.Unmarshal(wrote.Bytes(), &rec); err != nil {
		sim.t.Fatal(err)
	}
	rec.StartedAt, rec.FinishedAt = rfc3339(at), rfc3339(at.Add(simEnds))
	if _, err := record.Write(d.StateDir, &rec); err != nil { // over the one with the real times
		sim.t.Fatal(err)
	}
	for _, s := range sim.eng.snaps[len(sim.eng.snaps)-(sim.eng.made-seen):] {
		sim.made[s.ID], r.now = h, s.Time
		sim.all = append(sim.all, s)
	}
	for _, s := range r.before {
		if !slices.ContainsFunc(sim.eng.snaps, func(o engine.Snapshot) bool { return o.ID == s.ID }) {
			r.gone = append(r.gone, s)
		}
	}
	return r
}

// mayRun reports whether a host that saved some of the snapshots before a run may
// still be alive, as ballast can tell. It is, and it has not been silent for longer
// than waitFor says for what lies between its runs. When the repository has no two in
// a row of what it saved last, nothing says how much that is, and a day counts.
func (r simRun) mayRun(h simHost, made map[string]simHost) bool {
	if r.now.After(simStart.Add(h.at(h.runs - 1))) {
		return false // it has had its last run
	}
	var last engine.Snapshot
	for _, s := range r.before {
		if made[s.ID].id == h.id && s.Time.After(last.Time) {
			last = s
		}
	}
	gap := min(h.every, 24*time.Hour)
	if slices.ContainsFunc(r.before, func(s engine.Snapshot) bool {
		return made[s.ID].id == h.id && s.Kind() == last.Kind() && last.Time.Sub(s.Time) == h.every
	}) {
		gap = h.every
	}
	return !r.now.After(last.Time.Add(waitFor(gap)))
}

// looksOwn reports whether nothing can tell s, a dump of another host, from one that
// this host saved on the last release. The record of such a run names its files, and
// has only the size and the time of its dump. s has that size, it is from the time of
// the run, and the run's own dump is gone, so s is the one dump that fits. A dump with
// a tag, or from a run of this release, is never one of these.
func (r simRun) looksOwn(s engine.Snapshot, sim *simulation) bool {
	h := r.host
	if !h.files || s.Kind() == "fs" || SnapshotHost(s) != "" || s.Bytes != uint64(h.size()) {
		return false
	}
	for run := range min(h.upgrade, h.runs) {
		start := simStart.Add(h.at(run))
		ownDump := func(o engine.Snapshot) bool {
			return sim.made[o.ID].id == h.id && o.Kind() == s.Kind() && o.Time.Equal(start.Add(simDump))
		}
		if !s.Time.Before(start) && !s.Time.After(start.Add(simEnds)) &&
			slices.ContainsFunc(sim.all, ownDump) && !slices.ContainsFunc(r.before, ownDump) {
			return true
		}
	}
	return false
}

// looksMoreOften reports whether h, which is still on the last release, seems to run
// more often than it does. Snapshots without a tag or a record do not say how many
// hosts they are from. So one of this host's own, from a run on the last release that
// left no record of it, cuts the time between the last two of h in two.
func (r simRun) looksMoreOften(h simHost, sim *simulation) bool {
	var times []time.Time
	for _, s := range r.before {
		if sim.made[s.ID].id == h.id {
			if SnapshotHost(s) != "" {
				return false
			}
			times = append(times, s.Time)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	return len(times) > 1 && slices.ContainsFunc(r.before, func(s engine.Snapshot) bool {
		run := int(s.Time.Sub(simStart.Add(r.host.first)) / r.host.every)
		return sim.made[s.ID].id == r.host.id && SnapshotHost(s) == "" &&
			(r.host.odd[run] == oddPartial || r.host.odd[run] == oddKilled) &&
			s.Time.After(times[len(times)-2]) && s.Time.Before(times[len(times)-1])
	})
}

// A simCase is the hosts of one repository, and how many snapshots of each series
// every policy keeps. The fields are exported so that a failure prints the hosts.
type simCase struct {
	Last  int
	Hosts []simHost
}

// simCases runs a check for each case, side by side, and says how many there were.
// check gets a folder of its own, and returns what is wrong.
func simCases(t *testing.T, cases []simCase, check func(t *testing.T, dir string, c simCase) string) {
	t.Helper()
	const parts = 8
	root := t.TempDir()
	var mu sync.Mutex
	wrong := 0
	t.Run("cases", func(t *testing.T) {
		for part := range parts {
			t.Run(strconv.Itoa(part), func(t *testing.T) {
				t.Parallel()
				for i := part; i < len(cases); i += parts {
					dir := filepath.Join(root, strconv.Itoa(i))
					text := check(t, dir, cases[i])
					if err := os.RemoveAll(dir); err != nil {
						t.Fatal(err)
					}
					if text == "" {
						continue
					}
					mu.Lock()
					wrong++
					if wrong <= 5 {
						t.Errorf("%v: %s", cases[i], text)
					}
					mu.Unlock()
				}
			})
		}
	})
	t.Logf("%d of %d cases are wrong", wrong, len(cases))
	if wrong > 0 {
		t.Fail()
	}
}

// No run of a host deletes a snapshot that another one saved while that one may
// still run, whatever they save, however often, and whichever of them is upgraded
// when, also when their dumps have one size and their policies differ, and also when
// that one is off for up to a week. Runs of the last release did, and do. There are two exceptions, looksOwn and looksMoreOften, and
// both need a snapshot from before the upgrade.
func TestNoMixOfHostsLosesASnapshot(t *testing.T) {
	const hour, day, never = time.Hour, 24 * time.Hour, 1000
	kinds := []struct{ files, dump bool }{{true, false}, {false, true}, {true, true}}
	var cases []simCase
	lasts, n := []int{1, 2, 8}, 0 // in turn
	// add takes each mix twice: with one policy and dumps of a size of their own, and
	// with a policy per host and dumps of one size.
	policies := [][3]int{{1, 8, 2}, {8, 1, 8}, {1, 2, 8}, {2, 8, 1}}
	add := func(last int, hosts ...simHost) {
		cases = append(cases, simCase{last, hosts})
		same := slices.Clone(hosts)
		for i := range same {
			same[i].bytes, same[i].last = 7, policies[len(cases)/2%len(policies)][i]
		}
		cases = append(cases, simCase{last, same})
	}

	// Two hosts. Host a is upgraded in the middle, and host b in one of five ways.
	for _, every := range [][2]time.Duration{{day, day}, {day, 3 * day}, {3 * day, day}, {8 * hour, day}, {day, 8 * hour}} {
		slow := max(every[0], every[1])
		runsA, runsB := int(6*slow/every[0]), int(6*slow/every[1])
		oddities := []struct{ a, b map[int]string }{{}}
		for _, odd := range []string{oddFails, oddPartial, oddKilled} {
			oddities = append(oddities, []struct{ a, b map[int]string }{
				{a: map[int]string{runsA/2 - 1: odd}}, {a: map[int]string{runsA/2 - 2: odd}},
				{b: map[int]string{runsB/2 - 1: odd}}, {b: map[int]string{runsB / 2: odd}}}...)
		}
		oddities = append(oddities, struct{ a, b map[int]string }{a: map[int]string{runsA / 2: oddNoState}})
		offsets := []time.Duration{-time.Second, every[0] / 2}
		if every[0] == every[1] {
			offsets = append(offsets, time.Second, 5*time.Second, every[1]-hour)
		}
		for _, offset := range offsets {
			for _, a := range kinds {
				for _, b := range kinds {
					for _, odd := range oddities {
						n++
						last := lasts[n%len(lasts)]
						host := simHost{id: "a", files: a.files, dump: a.dump, first: day, every: every[0], runs: runsA, upgrade: runsA / 2, odd: odd.a}
						other := simHost{id: "b", files: b.files, dump: b.dump, first: day + offset, every: every[1], runs: runsB, odd: odd.b}
						for _, upgrade := range []int{never, runsB / 2, runsB/2 + 1} {
							other.upgrade = upgrade
							add(last, host, other)
						}
						// A new host beside one that is upgraded, or is not.
						other.first, other.runs, other.upgrade = other.first+3*slow, runsB/2, 0
						add(last, host, other)
						host.upgrade = never
						add(last, host, other)
					}
				}
			}
		}
	}

	// Three hosts that run every night, each upgraded before its third or fourth run,
	// or never. They go through every mix of what they save and when they are upgraded,
	// and take turns at three orders of the night.
	offsets := [][3]time.Duration{{0, time.Second, 5 * time.Second}, {time.Second, 0, 12 * hour}, {0, 12 * hour, 12*hour + time.Second}}
	for i := range 27 * 27 {
		var hosts []simHost
		turn, rest := 0, i
		for _, id := range []string{"a", "b", "c"} {
			kind, upgrade := kinds[rest%3], []int{2, 3, never}[rest/3%3]
			turn, rest = turn+rest%9, rest/9
			hosts = append(hosts, simHost{id: id, files: kind.files, dump: kind.dump, every: day, runs: 6, upgrade: upgrade})
		}
		for n := range hosts {
			hosts[n].first = day + offsets[turn%3][n]
		}
		add(1+i%2, hosts...)
	}

	// A host that is not there for a while: one that runs every night and is off for 1
	// to 7 of them, and one that runs once a week. Before that it has run once, or
	// three times. A new host runs every night from the moment the other one is gone,
	// until after it is back.
	for _, a := range kinds {
		for _, b := range kinds {
			for nights := range 8 {
				for _, runs := range []int{1, 3} {
					for _, upgrade := range []int{0, runs - 1, never} {
						for _, offset := range []time.Duration{time.Second, 12 * hour} {
							gone := simHost{id: "b", files: b.files, dump: b.dump, first: day, every: day, runs: runs + 2, upgrade: upgrade,
								awayBefore: runs, away: time.Duration(nights) * day}
							if nights == 0 {
								gone.every = 7 * day
							}
							from := gone.at(runs-1) + offset
							add(1, simHost{id: "a", files: a.files, dump: a.dump, first: from, every: day, runs: int((gone.at(runs)-from)/day) + 3}, gone)
						}
					}
				}
			}
		}
	}

	simCases(t, cases, func(t *testing.T, dir string, c simCase) (wrong string) {
		simulate(t, dir, c.Last, c.Hosts, func(sim *simulation, r simRun) {
			for _, s := range r.gone {
				owner := sim.made[s.ID]
				if owner.id != r.host.id && r.mayRun(owner, sim.made) && wrong == "" && !r.looksOwn(s, sim) && !r.looksMoreOften(owner, sim) {
					wrong = fmt.Sprintf("run %d of host %s, at %v, deleted a snapshot (%s) that host %s had saved at %v", r.run, r.host.id, r.now.Sub(simStart), s.Kind(), owner.id, s.Time.Sub(simStart))
				}
			}
		})
		return wrong
	})
}

// policyLeaves lists the ids of the snapshots a policy keeps of all that were ever
// saved.
func policyLeaves(last int, all []engine.Snapshot) []string {
	plan, _ := (&repoEngine{last: last, snaps: all}).PlanForget(context.Background(), engine.Repo{}, engine.RetentionPolicy{})
	return simIDs(plan.Keep)
}

func simIDs(snaps []engine.Snapshot) (ids []string) {
	for _, s := range snaps {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	return ids
}

// One host alone has after each run just what the policy keeps, from its first run
// on this release on, with one service or two in the repository. A snapshot that no
// run record accounts for can stay longer. That is one of a run that was killed or
// could not read every file, or any when the records are gone. In the end it goes.
func TestOneHostCleansUpAsBefore(t *testing.T) {
	const hour, day = time.Hour, 24 * time.Hour
	var cases []simCase
	for _, every := range []time.Duration{hour, day, 7 * day} {
		for _, kind := range []struct{ files, dump bool }{{true, false}, {false, true}, {true, true}} {
			for _, second := range []time.Duration{0, time.Second, hour / 2} { // when the second service runs, 0 for none
				for upgrade := range 6 {
					for _, odd := range []string{"", oddFails, oddPartial, oddKilled, oddNoState} {
						runs := upgrade + 6
						for _, at := range []int{upgrade - 3, upgrade - 1, upgrade} { // the run that goes wrong
							if at < 0 || (odd == "" || odd == oddNoState) && at != upgrade {
								continue
							}
							for _, last := range []int{1, 3} {
								host := simHost{id: "a", files: kind.files, dump: kind.dump, every: every, runs: runs, upgrade: upgrade}
								if odd != "" {
									host.odd = map[int]string{at: odd}
								}
								if odd != "" && odd != oddFails { // the last run comes eight days later
									host.awayBefore, host.away = runs-1, 8*day
								}
								c := simCase{last, []simHost{host}}
								if second > 0 {
									web := host
									web.service, web.first, web.odd = "web", second, nil
									c.Hosts = append(c.Hosts, web)
								}
								cases = append(cases, c)
							}
						}
					}
				}
			}
		}
	}
	simCases(t, cases, func(t *testing.T, dir string, c simCase) (wrong string) {
		odd := map[string]bool{} // the snapshots without a record
		simulate(t, dir, c.Last, c.Hosts, func(sim *simulation, r simRun) {
			got, want := simIDs(sim.eng.snaps), policyLeaves(c.Last, sim.all)
			first := c.Hosts[0]
			for _, s := range sim.all {
				run := int(s.Time.Sub(simStart) / first.every)
				switch what := first.odd[run]; {
				case SnapshotHost(s) != "":
				case first.odd[first.upgrade] == oddNoState,
					s.Host == "app" && what == oddKilled,
					s.Host == "app" && what == oddPartial && s.Kind() == "fs":
					odd[s.ID] = true
				}
			}
			end := r.run == r.host.runs-1
			if !end {
				got = slices.DeleteFunc(got, func(id string) bool { return odd[id] && !slices.Contains(want, id) })
			}
			if (r.err != nil || !slices.Equal(got, want)) && wrong == "" {
				wrong = fmt.Sprintf("run %d of %s ended with %v and left %v, and the policy keeps %v", r.run, r.host.service, r.err, short(got), short(want))
			}
		})
		return wrong
	})
}

// A rebuilt host has a new identity and no run records. Whatever the old one saved,
// and whether or not it was ever upgraded, the policy is caught up with in the end.
func TestRebuiltHostCleansUpInTheEnd(t *testing.T) {
	const hour, day, never = time.Hour, 24 * time.Hour, 1000
	var cases []simCase
	for _, every := range []time.Duration{hour, day, 7 * day} {
		for _, kind := range []struct{ files, dump bool }{{true, false}, {false, true}, {true, true}} {
			for _, upgrade := range []int{0, 3, 4, 5, never} { // of the old host's five runs
				for _, off := range []time.Duration{every / 10, every / 2, every, 3 * every} {
					for _, odd := range []map[int]string{nil, {4: oddFails}, {4: oddPartial}, {4: oddKilled}, {2: oddPartial}, {3: oddKilled}} {
						for _, last := range []int{1, 3} {
							old := simHost{id: "a", files: kind.files, dump: kind.dump, every: every, runs: 5, upgrade: upgrade, odd: odd}
							fresh := old
							fresh.id, fresh.first, fresh.runs, fresh.upgrade, fresh.odd = "b", 4*every+off, 12, 0, nil
							fresh.awayBefore, fresh.away = fresh.runs-2, 8*day // until the old one has been silent for long enough
							cases = append(cases, simCase{last, []simHost{old, fresh}})
						}
					}
				}
			}
		}
	}
	simCases(t, cases, func(t *testing.T, dir string, c simCase) string {
		sim := simulate(t, dir, c.Last, c.Hosts, func(*simulation, simRun) {})
		if got, want := simIDs(sim.eng.snaps), policyLeaves(c.Last, sim.all); !slices.Equal(got, want) {
			return fmt.Sprintf("%v are left in the end, and the policy keeps %v", short(got), short(want))
		}
		return ""
	})
}

// TestNoHostDeletesAnothersSnapshots goes through every way in which up to three
// hosts can run in three nights, each at most once a night and in any order. A
// run may delete old snapshots only when each other host's last one is from
// before this host's first, which is what a rebuilt host looks like. With one
// earlier run of this host, it has to be from a night before. Another host's
// snapshots are among those it deletes only when that host was silent for more than
// eight days, which it is when it missed a night of those eight days apart.
func TestNoHostDeletesAnothersSnapshots(t *testing.T) {
	var orders []string // of one night
	for _, hosts := range []string{"", "a", "b", "c", "ab", "ba", "ac", "ca", "bc", "cb", "abc", "acb", "bac", "bca", "cab", "cba"} {
		orders = append(orders, hosts)
	}
	n := len(orders)
	const parts = 8
	for part := range parts {
		t.Run(strconv.Itoa(part), func(t *testing.T) {
			t.Parallel()
			for i := part; i < 2*n*n*n; i += parts {
				apart := []time.Duration{24 * time.Hour, 8 * 24 * time.Hour}[i%2] // two nights in a row
				i := i / 2
				var runs []hostRun
				var nights []int
				for night, order := range []string{orders[i/n/n], orders[i/n%n], orders[i%n]} {
					for k, host := range order {
						runs = append(runs, hostRun{string(host), time.Duration(night)*apart + time.Duration(k)*time.Second})
						nights = append(nights, night)
					}
				}
				got, _ := hostRuns(t, runs, nil)
				for i, run := range runs {
					var own []int // this host's runs before this one
					other := -1   // the last run of any other
					ran := map[string]int{}
					for j, r := range runs[:i] {
						if r.host == run.host {
							own = append(own, j)
						} else {
							other = j
							ran[r.host] = nights[j]
						}
					}
					gone := ""
					for _, host := range slices.Sorted(maps.Keys(ran)) {
						if time.Duration(nights[i]-ran[host])*apart > 9*24*time.Hour {
							gone += host
						}
					}
					want := "f"
					switch {
					case other < 0:
					case len(own) == 0:
						want = "h"
					case other > own[max(0, len(own)-2)]:
						want = "F"
					case len(own) == 1 && nights[other] == nights[own[0]]:
						want = "h"
					case gone != "":
						want = "f(" + gone + ")"
					case run.host != runs[0].host:
						want = "k" // the oldest snapshot has no tag, and is not its own
					}
					if got[i] != want {
						t.Errorf("%v ended %v, want %s for run %d", runs, got, want, i+1)
					}
				}
			}
		})
	}
}

// What is said about another host names it, in the notification of a run that
// passes and in the error of one that fails. Each reason has its own words.
func TestAnotherHostIsNamed(t *testing.T) {
	const a, b = "h_aaaaaaaa", "h_bbbbbbbb"
	for _, tc := range []struct {
		name, before string
		run          string
		want         []string
		fails        bool
	}{
		{name: "none of its own", before: "a1", run: "b2", want: []string{a, b, "had none", "own destination path"}},
		{name: "right before its first", before: "a1 b1+9s", run: "b2", want: []string{a, b, "2026-01-01T00:00:00Z", "shortly before the first", "one more run", "own destination path"}},
		{name: "between its own", before: "a1 b2 a3 a4", run: "a5", want: []string{b, a, "2026-01-02T00:00:00Z", "between", "host_id=" + b}},
		{name: "since its last", before: "a1 b1+9s", run: "a2", want: []string{b, a, "2026-01-01T00:00:09Z", "had saved one at 2026-01-01T00:00:00Z", "own destination path"}, fails: true},
		{name: "since its last but one", before: "b1+9s a1 b2+9s a2", run: "b3+9s", want: []string{a, b, "2026-01-02T00:00:00Z", "had saved one at 2026-01-01T00:00:09Z", "own destination path"}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := usedRepo()
			midnight := eng.next
			for _, r := range nightly(t, tc.before) {
				eng.next = midnight.Add(r.at)
				eng.add("app", []string{"fs", "host_id=h_" + strings.Repeat(r.host, 8)}, nil)
			}
			run := nightly(t, tc.run)[0]
			eng.next = midnight.Add(run.at)
			spec, d := labeledRun(t, eng, nil)
			notifier, sent := captureNotifier(t)
			d.HostID, d.Notifier = "h_"+strings.Repeat(run.host, 8), notifier
			err := RunBackup(context.Background(), spec, d)
			if (err != nil) != tc.fails {
				t.Fatalf("RunBackup = %v, want an error: %v", err, tc.fails)
			}
			if !tc.fails {
				checkOutcome(t, sent, tc.want...)
				return
			}
			for _, text := range tc.want {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("the error %q does not say %q", err, text)
				}
			}
		})
	}
}

// The list that is decided on is the list that is deleted from. A backup of
// another host that ends in between is not on it, and it stays.
func TestOnlyListedSnapshotsAreDeleted(t *testing.T) {
	eng := leftRepo()
	eng.add("app", []string{"fs"}, nil)
	eng.snaps[1].Time = eng.snaps[0].Time
	want := []string{eng.snaps[0].ID, eng.snaps[1].ID}
	eng.planned = func() { eng.add("app", []string{"fs", "host_id=h_bbbb2222"}, nil) }
	spec, d := labeledRun(t, eng, nil)
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(eng.deleted, want) {
		t.Errorf("deleted %v, want %v", eng.deleted, want)
	}
}

// A list that fails, or that is short of a snapshot this run has just saved, does
// not say what is in the repository. The run keeps its snapshots, deletes nothing
// and fails.
func TestSnapshotListThatCannotBeTrusted(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(e *repoEngine)
		want string
	}{
		{"no list", func(e *repoEngine) { e.planErr = errors.New("list broke") }, "list broke"},
		{"without this run's files", func(e *repoEngine) { e.hide = fmt.Sprintf("%064x", 2) }, "is not on it. Another run of the same service may have removed it"},
		{"without this run's dump", func(e *repoEngine) { e.hide = fmt.Sprintf("%064x", 3) }, "is not on it. Another run of the same service may have removed it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := leftRepo()
			tc.set(eng)
			spec, d := labeledRun(t, eng, map[string]string{"ballast.stream.db.command": "dump"})
			d.StateDir = t.TempDir()
			if err := RunBackup(context.Background(), spec, d); err == nil {
				t.Error("RunBackup reported success")
			}
			if len(eng.deleted) != 0 {
				t.Errorf("deleted %v, want nothing", eng.deleted)
			}
			rec := readRunRecord(t, d.StateDir, "app")
			if rec.Exit != 1 || rec.SnapshotID == nil || rec.Retention != nil {
				t.Errorf("record = %+v, want exit 1 with a snapshot and no retention", rec)
			}
			if rec.Error == nil || !strings.Contains(*rec.Error, tc.want) || !strings.Contains(*rec.Error, "no old snapshots deleted") {
				t.Errorf("record error = %v, want it to say what failed and what that held", rec.Error)
			}
		})
	}
}

// A clock that was ahead once leaves a snapshot from the future, and a policy can
// keep that one and not the one this run has just saved. The run keeps its own
// all the same, deletes the rest as planned, passes, and names the later one.
func TestOwnSnapshotIsNeverDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths []string // what the snapshot from the future holds
		want  bool     // it is of a series of this run's
	}{
		{"the files", []string{volumesRoot + "/app-data/_data"}, true},
		{"the dump", []string{"/db"}, true},
		{"what this service no longer saves", []string{"/before"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := leftRepo()
			today := eng.next
			old := eng.add("app", []string{"fs", "host_id=h_0123456789ab"}, nil)
			eng.next = today.Add(48 * time.Hour)
			later := eng.add("app", []string{"host_id=h_0123456789ab"}, tc.paths)
			eng.next = today.Add(72 * time.Hour)
			eng.add("app", []string{"host_id=h_0123456789ab"}, []string{"/another"}) // later still, and of no series of this run's
			eng.next = today.Add(time.Hour)

			spec, d := labeledRun(t, eng, map[string]string{"ballast.stream.db.command": "dump"})
			d.StateDir = t.TempDir()
			notifier, sent := captureNotifier(t)
			d.Notifier = notifier
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if want := []string{eng.snaps[0].ID, old}; !slices.Equal(eng.deleted, want) {
				t.Errorf("deleted %v, want the old ones, %v", eng.deleted, want)
			}
			if rec := readRunRecord(t, d.StateDir, "app"); rec.Exit != 0 || rec.Retention == nil || !rec.Retention.Applied {
				t.Errorf("record = %+v, want a pass with retention applied", rec)
			}
			if len(sent.sent) != 1 {
				t.Fatalf("%d notifications, want 1", len(sent.sent))
			}
			n, level, title := sent.sent[0], courier.LevelInfo, "Backup OK: app"
			if tc.want {
				level, title = courier.LevelWarning, "Backup OK, another snapshot has a later time: app"
			}
			if n.Level != level || n.Title != title {
				t.Errorf("notification is %q at %v, want %q at %v", n.Title, n.Level, title, level)
			}
			if got := strings.Contains(n.Body, later) && strings.Contains(n.Body, "2026-01-03T00:00:00Z"); got != tc.want {
				t.Errorf("notification %q names the later snapshot %s: %v, want %v", n.Body, later, got, tc.want)
			}
		})
	}
}

// A user's own tag that looks like a host's is not a second host, not even when
// it holds a valid identity.
func TestTagThatIsNoHost(t *testing.T) {
	for _, tags := range []string{"host_id=nas,host_id=", "host_id=h_cccc3333"} {
		if got, err := hostRuns(t, hourly("aaa"), map[string]string{"ballast.tags": tags}); strings.Join(got, "") != "fff" {
			t.Errorf("with the tags %s the runs ended %s (%v), want fff", tags, got, err)
		}
	}
	// Two hosts that both have the tag are still two hosts.
	if got, err := hostRuns(t, hourly("ababab"), map[string]string{"ballast.tags": "host_id=h_cccc3333"}); strings.Join(got, "") != "fhFFFF" {
		t.Errorf("the runs of two hosts ended %s (%v), want fhFFFF", got, err)
	}
}

// Without a host identity nothing can be told apart, so the run is what it was
// before snapshots named their host.
func TestNoHostIdentity(t *testing.T) {
	eng := usedRepo()
	eng.next = eng.next.Add(24 * time.Hour)
	eng.add("app", []string{"host_id=h_aaaa1111"}, nil)
	eng.next = eng.next.Add(-24 * time.Hour)
	spec, d := labeledRun(t, eng, nil)
	d.HostID = ""
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	if len(eng.deleted) == 0 {
		t.Error("no old snapshots deleted")
	}
	for _, tag := range eng.backups[0].Tags {
		if strings.HasPrefix(tag, "host_id=") {
			t.Errorf("the snapshot has the tag %q", tag)
		}
	}
}

// manifestWorld is a host whose service has backed up before, and a neighbour that
// shares its repository and state folder. Of the runs of the service, "gone" saved a
// snapshot that was deleted a while ago, "old" one that the next run deletes, and
// "kept" one that the policy keeps.
type manifestWorld struct {
	*testing.T
	spec *discovery.BackupSpec
	d    Deps
	eng  *repoEngine
	logs bytes.Buffer
	runs map[string][2]string // the service and the id of a run, by the name of the run
}

// ran is when the run i nights before the next one began.
func ran(i int) time.Time { return time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC).AddDate(0, 0, -i) }

func newManifestWorld(t *testing.T, service string) *manifestWorld {
	t.Helper()
	w := &manifestWorld{T: t, eng: &repoEngine{last: 2, deletes: true, step: time.Second}, runs: map[string][2]string{}}
	w.spec, w.d = labeledRun(t, w.eng, map[string]string{"ballast.name": service})
	w.d.StateDir, w.d.Logger = t.TempDir(), slog.New(slog.NewTextHandler(&w.logs, nil))
	w.ran("gone", 9, strings.Repeat("f", 64))
	w.ran("old", 2, w.saved(2, w.d.HostID, "fs", nil))
	w.ran("kept", 1, w.saved(1, w.d.HostID, "fs", nil))
	for _, neighbour := range []string{service + "2", service + "*", service[:len(service)-1]} {
		w.ran("of "+neighbour, 9, strings.Repeat("f", 64), func(run *record.Run) { run.Service, run.RepoID = neighbour, w.spec.Destination+":"+neighbour })
	}
	w.eng.next = ran(0)
	return w
}

// saved puts a snapshot of the service into the repository. One with paths of its own
// is alone in its series, so the policy keeps it.
func (w *manifestWorld) saved(night int, hostID, kind string, paths []string) string {
	w.eng.next = ran(night).Add(time.Second)
	if paths == nil {
		paths = w.spec.Paths
	}
	tags := []string{"ballast", "service=" + w.spec.Service, kind}
	if hostID != "" {
		tags = append(tags, "host_id="+hostID)
	}
	return w.eng.add(w.spec.Service, tags, paths)
}

// ran leaves the manifest and the record of a run that saved the snapshot id.
func (w *manifestWorld) ran(name string, night int, id string, edit ...func(*record.Run)) {
	w.Helper()
	recorded(w.T, w.d.StateDir, w.d.HostID, id, ran(night), append([]func(*record.Run){func(run *record.Run) {
		run.Service, run.RepoID, run.BallastVersion = w.spec.Service, w.spec.Destination+":"+w.spec.Service, "00.08.00"
		run.Manifest = &record.Manifest{Entries: 1, Bytes: 1, Digest: "sha256:0"}
	}}, append(edit, func(run *record.Run) {
		if run.Manifest != nil && run.Manifest.Location == "" {
			run.Manifest.Location = filepath.Join(w.d.StateDir, "manifests", run.Service, run.RunID+".json")
		}
		w.runs[name] = [2]string{run.Service, run.RunID}
	})...)...)
	w.file(w.manifest(name), "{}")
}

func (w *manifestWorld) manifest(name string) string {
	return filepath.Join(w.d.StateDir, "manifests", w.runs[name][0], w.runs[name][1]+".json")
}

func (w *manifestWorld) record(name string) string {
	return filepath.Join(w.d.StateDir, "runs", w.runs[name][0], w.runs[name][1]+".json")
}

func (w *manifestWorld) file(path, text string) {
	w.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		w.Fatal(err)
	}
}

// left names the runs of the service whose manifest is there, and fails the test
// when one of a neighbour or a run record is gone.
func (w *manifestWorld) left() []string {
	w.Helper()
	left := []string{}
	for name, run := range w.runs {
		_, err := os.Lstat(w.manifest(name))
		switch neighbour := run[0] != w.spec.Service; {
		case neighbour && err != nil:
			w.Errorf("the manifest of the neighbour %q: %v", name, err)
		case !neighbour && err == nil:
			left = append(left, name)
		}
		if _, err := os.Stat(w.record(name)); err != nil && name != "x" {
			w.Errorf("the record of %q: %v", name, err)
		}
	}
	slices.Sort(left)
	return left
}

// A run deletes the manifests of the snapshots it deletes, and of those that were
// deleted before, and no others. x is one more run, whose snapshot is not in the
// repository unless the case puts it there. Its manifest stays when there is any
// doubt about that.
func TestManifestsGoWithTheirSnapshot(t *testing.T) {
	gone := strings.Repeat("e", 64)
	edited := func(edit func(*record.Run)) func(w *manifestWorld) {
		return func(w *manifestWorld) { w.ran("x", 5, gone, edit) }
	}
	// beside is x with a snapshot of its own time that has another id.
	beside := func(hostID, kind string, edit func(s *engine.Snapshot)) func(w *manifestWorld) {
		return func(w *manifestWorld) {
			w.saved(5, hostID, kind, []string{"/x"})
			edit(&w.eng.snaps[len(w.eng.snaps)-1])
			w.ran("x", 5, gone)
		}
	}
	const host, other = "h_0123456789ab", "h_ba9876543210"
	as := func(*engine.Snapshot) {}
	for _, tc := range []struct {
		name string
		x    func(w *manifestWorld)
		kept bool
	}{
		{name: "nothing special about it", x: edited(func(*record.Run) {})},
		{name: "a run that failed after its files were saved", x: edited(func(run *record.Run) { run.Exit = 1 })},
		{name: "a destination of a kind nobody knew", x: edited(func(run *record.Run) { run.RepoProperties.Backend = nil })},
		{name: "a state folder that lay elsewhere", x: edited(func(run *record.Run) { run.Manifest.Location = "/old/state/manifests/app/" + run.RunID + ".json" })},

		// The rule for the repository.
		{name: "another destination", kept: true, x: edited(func(run *record.Run) { run.RepoID = "offsite:" + run.Service })},
		{name: "another path", kept: true, x: edited(func(run *record.Run) { run.RepoID += "-2" })},
		{name: "no repository", kept: true, x: edited(func(run *record.Run) { run.RepoID = "" })},
		{name: "a destination that became another kind of server", kept: true, x: edited(func(run *record.Run) { s3 := "s3"; run.RepoProperties.Backend = &s3 })},

		// A record that does not say enough.
		{name: "no record", kept: true, x: func(w *manifestWorld) { w.ran("x", 5, gone); _ = os.Remove(w.record("x")) }},
		{name: "a record that is cut short", kept: true, x: func(w *manifestWorld) {
			w.ran("x", 5, gone)
			b, err := os.ReadFile(w.record("x"))
			if err != nil {
				w.Fatal(err)
			}
			w.file(w.record("x"), string(b[:len(b)-2]))
		}},
		{name: "an empty record", kept: true, x: func(w *manifestWorld) { w.ran("x", 5, gone); w.file(w.record("x"), "") }},
		{name: "a record of nothing", kept: true, x: func(w *manifestWorld) { w.ran("x", 5, gone); w.file(w.record("x"), "{}") }},
		{name: "a folder for a record", kept: true, x: func(w *manifestWorld) {
			w.ran("x", 5, gone)
			if err := errors.Join(os.Remove(w.record("x")), os.Mkdir(w.record("x"), 0o755)); err != nil {
				w.Fatal(err)
			}
		}},
		{name: "a record of another run", kept: true, x: func(w *manifestWorld) {
			w.ran("x", 5, gone)
			b, err := os.ReadFile(w.record("gone"))
			if err != nil {
				w.Fatal(err)
			}
			w.file(w.record("x"), string(b))
		}},
		{name: "a record without a manifest", kept: true, x: edited(func(run *record.Run) { run.Manifest = nil })},
		{name: "a record of another manifest", kept: true, x: edited(func(run *record.Run) { run.Manifest.Location = "../../../etc/passwd" })},
		{name: "a record without a snapshot", kept: true, x: edited(func(run *record.Run) { run.SnapshotID = nil })},
		{name: "a record with an empty snapshot", kept: true, x: edited(func(run *record.Run) { empty := ""; run.SnapshotID = &empty })},
		{name: "a record without a time", kept: true, x: edited(func(run *record.Run) { run.FinishedAt = "" })},
		{name: "a record of another host", kept: true, x: edited(func(run *record.Run) { run.HostID = other })},

		// The snapshot is there under another id, or only seems to be.
		{name: "the short form of an id", kept: true, x: func(w *manifestWorld) {
			w.saved(5, host, "fs", []string{"/x"})
			w.eng.snaps[len(w.eng.snaps)-1].ID, w.eng.snaps[len(w.eng.snaps)-1].Time = strings.Repeat("c", 64), ran(4)
			w.ran("x", 5, "cccccccc")
		}},
		{name: "a snapshot that got a tag, and a new id with it", kept: true, x: beside(host, "fs", as)},
		{name: "a snapshot that lost its tags", kept: true, x: beside(host, "fs", func(s *engine.Snapshot) { s.Tags = nil })},
		{name: "a dump of the run is left", x: beside(host, "stream=db", as)},
		{name: "a snapshot another host saved at the same time", x: beside(other, "fs", as)},
		{name: "a snapshot of another service from the same time", x: beside(host, "fs", func(s *engine.Snapshot) { s.Host = "other" })},
		{name: "a snapshot from the night before", x: beside(host, "fs", func(s *engine.Snapshot) { s.Time = ran(6) })},
		{name: "a snapshot from the night after", x: beside(host, "fs", func(s *engine.Snapshot) { s.Time = ran(4) })},

		// What is not a manifest.
		{name: "a link", kept: true, x: func(w *manifestWorld) {
			w.ran("x", 5, gone)
			file := w.manifest("x")
			if err := errors.Join(os.Remove(file), os.Symlink(w.record("x"), file)); err != nil {
				w.Fatal(err)
			}
		}},
		{name: "an empty folder", kept: true, x: func(w *manifestWorld) {
			w.ran("x", 5, gone)
			file := w.manifest("x")
			if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o755)); err != nil {
				w.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newManifestWorld(t, "app")
			tc.x(w)
			w.eng.next = ran(0)
			if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
				t.Fatalf("RunBackup: %v\n%s", err, w.logs.String())
			}
			want := []string{"kept"}
			if tc.kept {
				want = append(want, "x")
			}
			if got := w.left(); !slices.Equal(got, want) {
				t.Errorf("manifests left of %v, want %v\n%s", got, want, w.logs.String())
			}
		})
	}
}

// lossyEngine fails to delete, or answers with a list of nothing.
type lossyEngine struct {
	*repoEngine
	deleteErr error
	forgets   bool
}

func (e lossyEngine) PlanForget(ctx context.Context, repo engine.Repo, p engine.RetentionPolicy) (engine.ForgetPlan, error) {
	plan, err := e.repoEngine.PlanForget(ctx, repo, p)
	if e.forgets {
		plan = engine.ForgetPlan{}
	}
	return plan, err
}

func (e lossyEngine) DeleteSnapshots(ctx context.Context, repo engine.Repo, ids ...string) error {
	if e.deleteErr != nil {
		return e.deleteErr
	}
	return e.repoEngine.DeleteSnapshots(ctx, repo, ids...)
}

// A run that did not delete snapshots by a list it can trust deletes no manifest,
// and the next good run catches up.
func TestManifestsStayWithoutAListToGoBy(t *testing.T) {
	everything := []string{"gone", "kept", "old"}
	for _, tc := range []struct {
		name  string
		set   func(w *manifestWorld)
		fails bool
		want  []string
	}{
		{name: "a good run", set: func(*manifestWorld) {}, want: []string{"kept"}},
		{name: "retention is held", set: func(w *manifestWorld) { w.spec.RetentionHeld = []string{"A label is wrong."} }, want: everything},
		{name: "no list", set: func(w *manifestWorld) { w.eng.planErr = errors.New("no answer") }, fails: true, want: everything},
		{name: "an empty list", set: func(w *manifestWorld) { w.d.Engine = lossyEngine{repoEngine: w.eng, forgets: true} }, fails: true, want: everything},
		{name: "a list without the new snapshot", set: func(w *manifestWorld) { w.eng.hide = fmt.Sprintf("%064x", w.eng.made+1) }, fails: true, want: everything},
		{name: "a forget that fails", set: func(w *manifestWorld) {
			w.d.Engine = lossyEngine{repoEngine: w.eng, deleteErr: errors.New("locked")}
		}, fails: true, want: everything},
		{name: "a backup that fails", set: func(w *manifestWorld) {
			w.spec.Streams = []discovery.StreamSpec{{ID: "db", Filename: "db", Command: "dump"}}
			w.d.Runtime.(*runtimetest.Runtime).ExecResults = []runtimetest.ExecResult{{Match: "dump", Exit: 1}}
		}, fails: true, want: everything},
		{name: "a retention that cannot be read", set: func(w *manifestWorld) { w.d.Config.Retention = "daily=x" }, fails: true, want: everything},
		{name: "no identity", set: func(w *manifestWorld) { w.d.HostID = "" }, want: everything},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newManifestWorld(t, "app")
			good, cfg := *w.spec, *w.d.Config
			d := w.d
			tc.set(w)
			err := RunBackup(context.Background(), w.spec, w.d)
			if (err != nil) != tc.fails {
				t.Fatalf("RunBackup = %v, want a failure: %v", err, tc.fails)
			}
			if got := w.left(); !slices.Equal(got, tc.want) {
				t.Errorf("manifests left of %v, want %v\n%s", got, tc.want, w.logs.String())
			}

			w.eng.planErr, w.eng.hide, w.eng.last = nil, "", len(w.eng.snaps)+1 // it deletes no snapshot
			w.eng.next, d.Config = ran(-1), &cfg
			if err := RunBackup(context.Background(), &good, d); err != nil {
				t.Fatal(err)
			}
			if got := w.left(); slices.Contains(got, "gone") || !slices.Contains(got, "kept") {
				t.Errorf("manifests left of %v after the next good run, want no gone and kept\n%s", got, w.logs.String())
			}
		})
	}
}

// Another ballast on the same state folder saves a snapshot after this run had its
// list. The list does not have it, and its manifest stays all the same. So does the
// one of a run that is not over and has no record yet.
func TestManifestOfARunInTheMiddleStays(t *testing.T) {
	w := newManifestWorld(t, "app")
	w.eng.planned = func() {
		w.eng.planned = nil
		w.ran("x", -1, w.saved(-1, w.d.HostID, "fs", nil))
	}
	w.file(filepath.Join(w.d.StateDir, "manifests", "app", "01UNDERWAY.json"), "{}")
	if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
		t.Fatal(err)
	}
	if got, want := w.left(), []string{"kept", "x"}; !slices.Equal(got, want) {
		t.Errorf("manifests left of %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(w.d.StateDir, "manifests", "app", "01UNDERWAY.json")); err != nil {
		t.Errorf("the manifest of a run that is not over: %v", err)
	}
}

// The name of a service is a name and no pattern.
func TestManifestsOfAnOddlyNamedService(t *testing.T) {
	for _, service := range []string{"we*rd é [a-z]?", "-rf", "..ab", "x.json"} {
		w := newManifestWorld(t, service)
		if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
			t.Fatal(err)
		}
		if got, want := w.left(), []string{"kept"}; !slices.Equal(got, want) {
			t.Errorf("%s: manifests left of %v, want %v\n%s", service, got, want, w.logs.String())
		}
	}
}

// A state folder that cannot be written to costs a line in the log and not the run.
// It is one line, however many manifests there are.
func TestManifestsThatCannotBeDeleted(t *testing.T) {
	w := newManifestWorld(t, "app")
	dir := filepath.Join(w.d.StateDir, "manifests", "app")
	if err := errors.Join(os.Chmod(filepath.Dir(w.d.StateDir), 0o755), os.Chmod(dir, 0o555)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	asNobody(t)
	if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
		t.Errorf("RunBackup = %v, want a good run", err)
	}
	if got, want := w.left(), []string{"gone", "kept", "old"}; !slices.Equal(got, want) {
		t.Errorf("manifests left of %v, want %v", got, want)
	}
	if got := strings.Count(w.logs.String(), "level=WARN msg=\"orchestrator: manifests of deleted snapshots could not be deleted\" service=app manifests=2"); got != 1 {
		t.Errorf("%d warnings, want 1:\n%s", got, w.logs.String())
	}
}

// A ballast that is stopped while it deletes leaves the rest to the next run.
func TestManifestsAfterAStopInTheMiddle(t *testing.T) {
	w := newManifestWorld(t, "app")
	ctx, stop := context.WithCancel(context.Background())
	w.d.Engine = stoppingEngine{w.eng, stop}
	if err := RunBackup(ctx, w.spec, w.d); err != nil {
		t.Fatal(err)
	}
	if got, want := w.left(), []string{"gone", "kept", "old"}; !slices.Equal(got, want) {
		t.Errorf("manifests left of %v, want %v", got, want)
	}
	w.d.Engine, w.eng.last = w.eng, 3
	if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
		t.Fatal(err)
	}
	if got, want := w.left(), []string{"kept"}; !slices.Equal(got, want) {
		t.Errorf("manifests left of %v after the next run, want %v", got, want)
	}
}

// stoppingEngine is ballast being told to stop as soon as the snapshots are deleted.
type stoppingEngine struct {
	*repoEngine
	stop func()
}

func (e stoppingEngine) DeleteSnapshots(ctx context.Context, repo engine.Repo, ids ...string) error {
	defer e.stop()
	return e.repoEngine.DeleteSnapshots(ctx, repo, ids...)
}

// The first run after the update has the manifests of years to go through.
func TestManifestsOfTenThousandRuns(t *testing.T) {
	w := newManifestWorld(t, "app")
	const nights = 10_000
	for i := range nights {
		w.ran("gone", 10+i, strings.Repeat("d", 64))
	}
	var before, after goruntime.MemStats
	goruntime.ReadMemStats(&before)
	start := time.Now()
	if err := RunBackup(context.Background(), w.spec, w.d); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	goruntime.ReadMemStats(&after)
	t.Logf("%d manifests in %v, %d MiB allocated in all", nights, took, (after.TotalAlloc-before.TotalAlloc)>>20)
	files, err := os.ReadDir(filepath.Join(w.d.StateDir, "manifests", "app"))
	if err != nil || len(files) != 1 || took > time.Minute {
		t.Errorf("%d manifests left after %v, %v, want 1 within a minute", len(files), took, err)
	}
}

// asNobody has the rest of the test meet file permissions as any user does. Root,
// which the tests run as in a container, does not. Only the thread of this test is
// changed.
func asNobody(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		return
	}
	goruntime.LockOSThread() // and never unlocked, so that no other test gets the thread
	if err := syscall.Setfsuid(65534); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Setfsuid(0) })
}
