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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// ParseRetentionPolicy is Level-1 pure arithmetic that decides which backups
// survive a forget pass (task #620). A wrong parse is silent data loss on the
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
// policy keeps the newest snapshot of a series alone, a series being those with
// the same paths, as in restic. One without paths belongs to every series. What is
// deleted is only written down, so a snapshot that should not have gone still
// counts for the next run.
type repoEngine struct {
	okEngine
	snaps   []engine.Snapshot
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
	e.snaps[0].Time = e.snaps[0].Time.AddDate(0, 0, -7)
	return e
}

func (e *repoEngine) add(host string, tags, paths []string) string {
	id := fmt.Sprintf("%064x", len(e.snaps)+1)
	e.snaps = append(e.snaps, engine.Snapshot{ID: id, Time: e.next, Host: host, Tags: tags, Paths: paths})
	e.next = e.next.Add(e.step)
	return id
}

func (e *repoEngine) Backup(_ context.Context, req engine.BackupRequest) (engine.BackupResult, error) {
	e.backups = append(e.backups, req)
	paths := req.Paths
	if req.Stdin != nil {
		if _, err := io.Copy(io.Discard, req.Stdin); err != nil {
			return engine.BackupResult{}, err
		}
		paths = []string{"/" + req.StdinFilename}
	}
	return engine.BackupResult{SnapshotID: e.add(req.Host, req.Tags, paths)}, nil
}

func (e *repoEngine) PlanForget(_ context.Context, _ engine.Repo, p engine.RetentionPolicy) (engine.ForgetPlan, error) {
	e.plans = append(e.plans, p)
	var plan engine.ForgetPlan
	for _, s := range e.snaps {
		later := func(o engine.Snapshot) bool {
			return o.Time.After(s.Time) && (o.Paths == nil || s.Paths == nil || slices.Equal(o.Paths, s.Paths))
		}
		switch {
		case s.ID == e.hide:
		case !slices.ContainsFunc(e.snaps, later):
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
			"forget) printf '%s\\n' \"$*\" >> '" + argv + "'; echo '[{\"keep\":[{\"id\":\"" + testSnapshotID + "\",\"time\":\"2026-01-09T00:00:00Z\"}],\"remove\":[{\"id\":\"0ld1\",\"time\":\"2026-01-01T00:00:00Z\"},{\"id\":\"0ld2\",\"time\":\"2026-01-02T00:00:00Z\"}]}]';;\nesac\n"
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

// recorded leaves in stateDir what the last release wrote about a run of the host
// that saved the snapshot id. The rest is as one of its runs wrote it, with a
// volume and two dumps, against real restic.
func recorded(t *testing.T, stateDir, hostID, id string) {
	t.Helper()
	rec, err := os.ReadFile("testdata/run-00.07.00.json")
	if err != nil {
		t.Fatal(err)
	}
	runID := "01" + strings.ToUpper(id[len(id)-24:])
	text := strings.NewReplacer("01MARNKTT4CPNY5F7NSGFD5VAD", runID, "h_891a69487289c606", hostID,
		"d269df31339a3b901f3ec482c0d26c1bbf90282bf75f21d361cd5b260aeba855", id).Replace(string(rec))
	runs := filepath.Join(stateDir, "runs", "app")
	if err := errors.Join(os.MkdirAll(runs, 0o755), os.WriteFile(filepath.Join(runs, runID+".json"), []byte(text), 0o644)); err != nil {
		t.Fatal(err)
	}
}

// hostRuns plays runs against one repository and returns how each one ended. The
// outcomes are f, the old snapshots were deleted by the policy, k, the same but the
// ones without a host tag were all kept, h, they were all kept and the run passed,
// and F, they were all kept and the run failed. A run of the last release is -, and
// deletes nothing here. The repository always has one snapshot without a host tag
// that the policy does not keep, from the host that runs first. When snapshots of other hosts
// were among those deleted, their letters follow, as in f(a).
func hostRuns(t *testing.T, runs []hostRun, labels map[string]string) (outcomes []string, last error) {
	t.Helper()
	eng := usedRepo()
	midnight := eng.next
	eng.step = time.Second
	states := t.TempDir()
	for i, run := range runs {
		host := strings.ToLower(run.host)
		hostID, stateDir := "h_"+strings.Repeat(host, 8), filepath.Join(states, host)
		if i == 0 {
			recorded(t, stateDir, hostID, eng.snaps[0].ID)
		}
		eng.next = midnight.Add(run.at)
		if run.host != host {
			recorded(t, stateDir, hostID, eng.add("app", []string{"ballast", "service=app", "fs"}, nil))
			for _, id := range slices.Sorted(maps.Keys(labels)) {
				eng.add("app", []string{"ballast", "service=app", "stream=" + strings.Split(id, ".")[2]}, nil)
			}
			outcomes = append(outcomes, "-")
			continue
		}
		spec, d := labeledRun(t, eng, labels)
		d.HostID, d.StateDir, d.Logger = hostID, stateDir, slog.New(slog.DiscardHandler)
		eng.deleted = nil
		last = RunBackup(context.Background(), spec, d)
		var others []string
		untagged, gone := 0, 0
		for _, s := range eng.snaps {
			id, deleted := snapshotHost(s), slices.Contains(eng.deleted, s.ID)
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

		// The old host's snapshots go once it has missed a run.
		{"a rebuilt host, a day after the old one's last run", "a1 a2 b3 b4 b5", "ffhf(a)f(a)"},
		{"a rebuilt host, a week after", "a1 a2 b9 b10 b11", "ffhf(a)f(a)"},
		{"a rebuilt host, two hours after", "a1 a2 b2+2h b3 b4", "ffhhf(a)"},
		{"a rebuilt host, ten hours after", "a1 a2 b2+10h b3+10h b4+10h", "ffhhf(a)"},
		{"a rebuilt host, twenty hours after", "a1 a2 b2+20h b3+20h b4+20h", "ffhf(a)f(a)"},
		{"a rebuilt host that is off for three nights", "a1 a2 b3 b7 b8", "ffhhf(a)"},
		{"a host rebuilt twice", "a1 a2 b3 b4 c5 c6 c7", "ffhf(a)hf(ab)f(ab)"},
		{"a rebuilt host that ran every hour", "a1 a1+1h a1+2h a1+3h a1+4h a1+5h b1+5h40m b1+6h40m b1+7h40m b3", "ffffffhk(a)k(a)f(a)"},
		{"a rebuilt host that runs every hour, the old one every night", "a1 a2 a3 b3+12h b3+13h b3+20h b4+11h b4+12h b4+13h", "fffhkkkkf(a)"},
		// a's last snapshot lies between b's, so a policy would delete it.
		{"a dead host that ran once beside the new one", "a1 b1+9s a2 b3 b4 b5 b6", "fhFFFhh"},
		{"a host that comes back once", "a1 a2 b3 b4 a5 b6", "ffhf(a)FF"},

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
		{"three hosts, one dead, one alive and one new", "c1 a3 a4 a5 b5+12h b5+13h", "fhf(c)f(c)hk(c)"},
		{"three hosts, two alive and one new", "a1 c1+9s a2 c2+9s b2+12h b2+13h", "fhFFhk"},

		// The first run with a host tag is the first one after an upgrade. What is
		// older has none, and is all of the first host's.
		{"one host, after an upgrade", "A1 A2 A3 a4 a4+1m a5 a6", "---ffff"},
		{"a second host at noon, after an upgrade", "A1 A2 A3 a4 b4+12h b4+12h30m b4+13h a5 b5+12h a6 b6+12h", "---fhkkFFFF"},
		{"a second host at noon that runs every hour, two nights after an upgrade", "A1 A2 A3 a4 a5 b5+12h b5+13h b5+14h b5+23h a6 b6+1h a7", "---ffhkkkFFF"},
		{"two hosts that shared it before the upgrade", "A1 B1+9s A2 B2+9s a3 b3+9s a4 b4+9s a5 b5+9s", "----hhFFFF"},
		{"a second host beside a weekly one, after an upgrade", "A1 A8 A15 a22 b24 b25 b26 b27 b28 a29 b30", "---fhkkkkFF"},
		{"a second host beside a weekly one, after two runs with a tag", "A1 A8 a15 a22 b24 b25 b26 b27 b28 a29 b30", "--ffhkkkkFF"},
		{"a rebuilt host, a day after an upgrade", "A1 A2 A3 a4 b5 b6 b7", "---fhf(a)f(a)"},
		{"a rebuilt host, two hours after an upgrade", "A1 A2 A3 a4 b4+2h b5 b6 b7", "---fhhf(a)f(a)"},
		{"a rebuilt host that ran every week, after an upgrade", "A1 A8 A15 a22 b24 b25 b32 b33", "---fhkkf(a)"},

		// The first host has not run since its upgrade, or it was not upgraded, so
		// no snapshot has a host tag when the second one runs.
		{"a second host that runs before the first has run since the upgrade", "A1 A2 A3 b3+12h a4 b4+12h", "---hhF"},
		{"a second host that runs twice before the first has run since the upgrade", "A1 A2 A3 b3+12h b3+13h a4 b4+12h", "---hkhF"},
		{"a second host beside one that stays on the last release", "A1 A2 A3 b3+12h A4 b4+12h A5 b5+12h b5+13h", "---h-k-kk"},
		{"a second host beside a weekly one that stays on the last release", "A1 A8 A15 b17 b18 b21 A22 b23 b30", "---hkk-kk"},
		{"two hosts that shared it before the upgrade, and one stays on the last release", "A1 B1+9s A2 B2+9s a3 B3+9s a4 B4+9s a5", "----h-k-k"},
		{"three hosts, one dead, one on the last release and one new", "c1 A2 A3 A4 b4+12h b4+13h A5 b5+12h", "f---hk(c)-k(c)"},
		{"a rebuilt host that never ran with a host tag", "A1 A2 A3 b3+12h b4+13h b5+12h", "---hff"},
		{"a rebuilt host that ran every week and never with a host tag", "A1 A8 A15 b17 b20 b25 b26", "---hkkf"},
		{"the first host stays on the last release and is given up", "A1 A2 A3 b3+12h A4 b4+12h b5+13h", "---h-kf"},

		// This one loses snapshots of a host that is alive.
		{"a second host while the first is off for two nights", "a1 a2 a3 b4+12h b4+13h a6", "fffhf(a)F"},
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
				got, _ = hostRuns(t, append(runs, hostRun{"b", last + tc.period + tc.period*3/2 + time.Minute}), nil)
				if end := got[len(got)-1]; end != "f" {
					t.Fatalf("period %v: %v, and one run of b when the first host is overdue, ended %v, want f for that run", tc.period, runs, got)
				}
			}
		}
	}
}

// Snapshots without a host tag are deleted at once when a run record says that the
// last of them is this host's. Whatever else is in the state folder, they stay
// until a host that made them would be overdue, the run passes, and the log says
// why and until when.
func TestSnapshotsWithoutATagNeedARecord(t *testing.T) {
	const host, other = "h_0123456789ab", "h_aaaaaaaa"
	const night, day = 3, 24 * time.Hour // the last run of the last release
	ulid := func(n int) string { return fmt.Sprintf("01MARNKTT4CPNY5F7NSGFD5V%02d.json", n) }
	for _, tc := range []struct {
		name string
		// state fills the state folder. files and dumps are the snapshots of the
		// last release, one of each a night.
		state  func(t *testing.T, dir, runs string, files, dumps []string)
		own    bool
		unread int
	}{
		{"a record of every run", func(t *testing.T, dir, _ string, files, _ []string) {
			for _, id := range files {
				recorded(t, dir, host, id)
			}
		}, true, 0},
		{"a record of the last run alone", func(t *testing.T, dir, _ string, files, _ []string) { recorded(t, dir, host, files[2]) }, true, 0},
		{"a record that names the dump, because the files failed", func(t *testing.T, dir, _ string, _, dumps []string) { recorded(t, dir, host, dumps[2]) }, true, 0},
		{"a good record beside one that is cut short", func(t *testing.T, dir, runs string, files, _ []string) {
			recorded(t, dir, host, files[2])
			write(t, filepath.Join(runs, ulid(1)), "{\"record\":")
		}, true, 0},

		{"no folder", func(*testing.T, string, string, []string, []string) {}, false, 0},
		{"a record of the last run but one", func(t *testing.T, dir, _ string, files, _ []string) { recorded(t, dir, host, files[1]) }, false, 0},
		{"the records of another host, in a copied folder", func(t *testing.T, dir, _ string, files, _ []string) {
			for _, id := range files {
				recorded(t, dir, other, id)
			}
		}, false, 0},
		{"a record that is cut short after the snapshot", func(t *testing.T, dir, runs string, files, _ []string) {
			recorded(t, dir, host, files[2])
			all, _ := filepath.Glob(filepath.Join(runs, "*.json"))
			text, err := os.ReadFile(all[0])
			end := strings.Index(string(text), files[2]) + len(files[2]) + 2
			if err := errors.Join(err, os.Truncate(all[0], int64(end))); err != nil || end < 100 {
				t.Fatal(err, end)
			}
		}, false, 1},
		{"records that are empty, zeros, no object, or name no snapshot", func(t *testing.T, _, runs string, files, _ []string) {
			for n, text := range []string{"", strings.Repeat("\x00", 900), `["` + files[2] + `"]`, `{"host_id":"` + host + `","snapshot_id":["` + files[2] + `"]}`,
				`{"host_id":"` + host + `","snapshot_id":null}`, `{"host_id":"` + host + `","snapshot_id":""}`, `{"host_id":"` + host + `","snapshot_id":"` + files[2][:8] + `"}`} {
				write(t, filepath.Join(runs, ulid(n)), text)
			}
		}, false, 4},
		{"a record that cannot be read", func(t *testing.T, _, runs string, _, _ []string) {
			if err := errors.Join(os.MkdirAll(runs, 0o755), os.Symlink("gone", filepath.Join(runs, ulid(1)))); err != nil {
				t.Fatal(err)
			}
		}, false, 1},
		{"a folder that cannot be listed", func(t *testing.T, _, runs string, _, _ []string) { write(t, runs, "") }, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := usedRepo()
			start := eng.next
			var files, dumps, old []string
			for n := range night {
				eng.next = start.Add(time.Duration(n) * day)
				files = append(files, eng.add("app", []string{"ballast", "service=app", "fs"}, nil))
				dumps = append(dumps, eng.add("app", []string{"ballast", "service=app", "stream=db"}, nil))
			}
			for _, s := range eng.snaps {
				old = append(old, s.ID)
			}
			last := start.Add((night - 1) * day)
			dir := t.TempDir()
			tc.state(t, dir, filepath.Join(dir, "runs", "app"), files, dumps)

			// The next night, the last moment at which such a host may still run, and
			// right after that. The dump of the last night is an hour after midnight.
			due := last.Add(time.Hour + day*3/2)
			for _, run := range []struct {
				at      time.Time
				deletes bool
			}{{last.Add(day), tc.own}, {due, tc.own}, {due.Add(time.Second), true}} {
				eng.next, eng.deleted = run.at, nil
				spec, d := labeledRun(t, eng, nil)
				var log bytes.Buffer
				d.StateDir, d.HostID, d.Logger = dir, host, slog.New(slog.NewJSONHandler(&log, nil))
				if err := RunBackup(context.Background(), spec, d); err != nil {
					t.Fatalf("the run at %v failed: %v", run.at, err)
				}
				var gone []string
				for _, id := range old {
					if slices.Contains(eng.deleted, id) {
						gone = append(gone, id)
					}
				}
				if want := map[bool][]string{true: old}[run.deletes]; !slices.Equal(gone, want) {
					t.Errorf("the run at %v deleted %d of the %d snapshots without a tag, want %d", run.at, len(gone), len(old), len(want))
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
				if run.deletes {
					if kept.Msg != "" {
						t.Errorf("the run at %v deleted them and logged %+v", run.at, kept)
					}
					continue
				}
				if !strings.Contains(kept.Msg, "no run record of the newest one") || kept.Service != "app" || kept.LastBackup != rfc3339(last.Add(time.Hour)) ||
					kept.Until != rfc3339(due) || kept.Unreadable != tc.unread || !slices.Equal(kept.Snapshots, old) {
					t.Errorf("the run at %v logged %+v, want the reason, the last backup, %s, the end, %s, %d unreadable records and %v", run.at, kept, rfc3339(last.Add(time.Hour)), rfc3339(due), tc.unread, old)
				}
			}
		})
	}
}

// write makes a file with its folder.
func write(t *testing.T, path, text string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		t.Fatal(err)
	}
}

// TestNoHostDeletesAnothersSnapshots goes through every way in which up to three
// hosts can run in three nights, each at most once a night and in any order. A
// run may delete old snapshots only when each other host's last one is from
// before this host's first, which is what a rebuilt host looks like. With one
// earlier run of this host, it has to be from a night before. Another host's
// snapshots are among those it deletes only when that host missed a night.
func TestNoHostDeletesAnothersSnapshots(t *testing.T) {
	var orders []string // of one night
	for _, hosts := range []string{"", "a", "b", "c", "ab", "ba", "ac", "ca", "bc", "cb", "abc", "acb", "bac", "bca", "cab", "cba"} {
		orders = append(orders, hosts)
	}
	n := len(orders)
	for i := range n * n * n {
		var runs []hostRun
		var nights []int
		for night, order := range []string{orders[i/n/n], orders[i/n%n], orders[i%n]} {
			for k, host := range order {
				runs = append(runs, hostRun{string(host), time.Duration(night)*24*time.Hour + time.Duration(k)*time.Second})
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
				if nights[i]-ran[host] > 1 {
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
			}
			if got[i] != want {
				t.Errorf("%v ended %v, want %s for run %d", runs, got, want, i+1)
			}
		}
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
