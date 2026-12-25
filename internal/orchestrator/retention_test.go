// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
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

// repoEngine is one repository in memory, which several hosts can share. Each
// snapshot is an hour after the one before. Forget is only counted.
type repoEngine struct {
	okEngine
	snaps   []engine.Snapshot
	listErr error
	lists   int
	backups []engine.BackupRequest
	forgets []engine.RetentionPolicy
}

func (e *repoEngine) add(host string, tags, paths []string) string {
	id := fmt.Sprintf("%064x", len(e.snaps)+1)
	at := time.Date(2026, 1, 1, len(e.snaps), 0, 0, 0, time.UTC)
	e.snaps = append(e.snaps, engine.Snapshot{ID: id, Time: at, Host: host, Tags: tags, Paths: paths})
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

func (e *repoEngine) Forget(_ context.Context, _ engine.Repo, p engine.RetentionPolicy) error {
	e.forgets = append(e.forgets, p)
	return nil
}

func (e *repoEngine) Snapshots(context.Context, engine.Repo) ([]engine.Snapshot, error) {
	e.lists++
	return e.snaps, e.listErr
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
// a new series beside the old one. The host's tag is the one addition.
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
			"forget) printf '%s\\n' \"$*\" >> '" + argv + "';;\nsnapshots) echo '[]';;\nesac\n"
		if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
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
		{name: "the label beside a rule stays a full policy", global: "last=3", labels: map[string]string{"ballast.retention.keep-tags": "pinned", "ballast.retention.within": "7d"},
			want: engine.RetentionPolicy{Within: "7d", KeepTags: []string{"pinned"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &repoEngine{}
			spec, d := labeledRun(t, eng, tc.labels)
			d.Config.Retention = tc.global
			if err := RunBackup(context.Background(), spec, d); err != nil {
				t.Fatalf("RunBackup: %v", err)
			}
			if len(eng.forgets) != 1 || !reflect.DeepEqual(eng.forgets[0], tc.want) {
				t.Errorf("forget policies = %+v, want one: %+v", eng.forgets, tc.want)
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
		{"one file name on two streams", streams("app.filename", "dump.sql", "wiki.filename", "dump.sql"), []string{`"app" and "wiki"`, `"dump.sql"`}},
		{"a file name that is the other stream's id", streams("app.filename", "wiki"), []string{`"app" and "wiki"`}},
		{"two spellings of one file name", streams("app.filename", "dump.sql", "wiki.filename", "/./dump.sql"), []string{`"app" and "wiki"`}},
		{"two file names", streams("app.filename", "app.sql", "wiki.filename", "wiki.sql"), nil},
		{"one file name in two folders", streams("app.filename", "app/dump.sql", "wiki.filename", "wiki/dump.sql"), nil},
		{"a zero", map[string]string{"ballast.retention.daily": "0"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &repoEngine{}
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
			if held := len(tc.held) > 0; held != (len(eng.forgets) == 0) || held != (rec.Retention == nil) {
				t.Errorf("%d forgets and retention %v in the record, want retention held: %v", len(eng.forgets), rec.Retention, held)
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
	eng := &repoEngine{}
	spec, d := labeledRun(t, eng, nil)
	d.Config.Retention = "last=3,daily=-1"
	err := RunBackup(context.Background(), spec, d)
	if err == nil || !strings.Contains(err.Error(), `retention "daily"`) {
		t.Errorf("RunBackup = %v, want an error that names daily", err)
	}
	if len(eng.snaps) != 1 || len(eng.forgets) != 0 {
		t.Errorf("%d snapshots and %d forgets, want the snapshot and no forget", len(eng.snaps), len(eng.forgets))
	}
}

// hostRuns plays seq against one repository and returns how each run ended. A
// letter is a run of the host with that name. The outcomes are f, the old
// snapshots were deleted by the policy, h, they were all kept and the run
// passed, and F, they were all kept and the run failed. A dash in seq is a
// snapshot from before snapshots named their host, and stays a dash.
func hostRuns(t *testing.T, seq string, labels map[string]string) (outcomes string, last error) {
	t.Helper()
	eng := &repoEngine{}
	for _, who := range seq {
		if who == '-' {
			eng.add("app", []string{"ballast", "service=app", "fs"}, []string{volumesRoot + "/app-data/_data"})
			outcomes += "-"
			continue
		}
		spec, d := labeledRun(t, eng, labels)
		d.HostID, d.Logger = "h_"+strings.Repeat(string(who), 8), slog.New(slog.DiscardHandler)
		before := len(eng.forgets)
		last = RunBackup(context.Background(), spec, d)
		switch forgot := len(eng.forgets) > before; {
		case forgot && last == nil:
			outcomes += "f"
		case !forgot && last == nil:
			outcomes += "h"
		case !forgot:
			outcomes += "F"
		default:
			outcomes += "!"
		}
	}
	return outcomes, last
}

// TestHostsOnOneRepository plays hosts a and b on one repository in the order
// given.
func TestHostsOnOneRepository(t *testing.T) {
	dumps := map[string]string{"ballast.stream.db.command": "dump", "ballast.stream.log.command": "dump"}
	for _, tc := range []struct{ name, seq, want string }{
		{"one host", "aaaa", "ffff"},
		{"one host, with snapshots from before the tag", "---aa", "---ff"},
		{"two hosts, every night", "ababababab", "fhFFFFFFFF"},
		{"two hosts, with snapshots from before the tag", "--abab", "--fhFF"},
		{"a rebuilt host", "aaabbb", "fffhff"},
		{"a host rebuilt twice", "aabbcc", "ffhfhf"},
		{"a host that comes back", "aabba", "ffhfF"},
		// b's snapshots lie between a's, so a policy would delete them, whether
		// b has run since a's last run or not.
		{"one host runs more often than the other", "aabaaabaa", "ffhFhhFFh"},
		{"a second run by hand after a failed one", "ababbaa", "fhFFhFh"},
	} {
		for _, labels := range []map[string]string{nil, dumps} {
			t.Run(fmt.Sprintf("%s, %d dumps", tc.name, len(labels)), func(t *testing.T) {
				if got, _ := hostRuns(t, tc.seq, labels); got != tc.want {
					t.Errorf("%s ended %s, want %s", tc.seq, got, tc.want)
				}
			})
		}
	}
}

// TestNoHostDeletesAnothersSnapshots goes through every order of six runs by
// three hosts. A run may delete old snapshots only when each other host's last
// one is older than all of this host's, which is what a rebuilt host looks like.
func TestNoHostDeletesAnothersSnapshots(t *testing.T) {
	const runs, hosts = 6, "abc"
	for n := 0; n < 729; n++ {
		seq := make([]byte, runs)
		for i, rest := 0, n; i < runs; i, rest = i+1, rest/3 {
			seq[i] = hosts[rest%3]
		}
		got, _ := hostRuns(t, string(seq), nil)
		for i, who := range seq {
			first, last := strings.IndexByte(string(seq[:i]), who), strings.LastIndexByte(string(seq[:i]), who)
			other := -1
			for j, w := range seq[:i] {
				if w != who {
					other = j
				}
			}
			var want byte
			switch {
			case other < 0 || first >= 0 && other < first:
				want = 'f'
			case last >= 0 && other > last:
				want = 'F'
			default:
				want = 'h'
			}
			if got[i] != want {
				t.Errorf("%s ended %s, want %c for run %d", seq, got, want, i+1)
			}
		}
	}
}

// What is said about another host names it, in the notification of a run that
// passes and in the error of one that fails.
func TestAnotherHostIsNamed(t *testing.T) {
	eng := &repoEngine{}
	spec, d := labeledRun(t, eng, nil)
	d.HostID = "h_aaaa1111"
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatal(err)
	}
	notifier, sent := captureNotifier(t)
	d.HostID, d.Notifier = "h_bbbb2222", notifier
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatalf("the first run of a rebuilt host: %v", err)
	}
	checkOutcome(t, sent, "h_aaaa1111")

	d.HostID, d.Notifier = "h_aaaa1111", nil
	err := RunBackup(context.Background(), spec, d)
	if err == nil || !strings.Contains(err.Error(), "h_bbbb2222") || !strings.Contains(err.Error(), "destination") {
		t.Errorf("RunBackup = %v, want an error that names the other host and says what to do", err)
	}
}

// A list that fails does not say that this host is alone. The run keeps its
// snapshot, deletes nothing and fails.
func TestSnapshotListThatFails(t *testing.T) {
	eng := &repoEngine{listErr: errors.New("list broke")}
	spec, d := labeledRun(t, eng, nil)
	d.StateDir = t.TempDir()
	if err := RunBackup(context.Background(), spec, d); err == nil {
		t.Error("RunBackup reported success")
	}
	if len(eng.forgets) != 0 {
		t.Errorf("%d forgets, want none", len(eng.forgets))
	}
	rec := readRunRecord(t, d.StateDir, "app")
	if rec.Exit != 1 || rec.SnapshotID == nil || rec.Retention != nil {
		t.Errorf("record = %+v, want exit 1 with a snapshot and no retention", rec)
	}
	if rec.Error == nil || !strings.Contains(*rec.Error, "list broke") || !strings.Contains(*rec.Error, "no old snapshots deleted") {
		t.Errorf("record error = %v, want it to say what failed and what that held", rec.Error)
	}
}

// A user's own tag that only looks like a host's is not a second host.
func TestTagThatIsNoHost(t *testing.T) {
	if got, err := hostRuns(t, "aaa", map[string]string{"ballast.tags": "host_id=nas,host_id="}); got != "fff" {
		t.Errorf("the runs ended %s (%v), want fff", got, err)
	}
}

// Without a host identity nothing can be told apart, so the run is what it was
// before snapshots named their host.
func TestNoHostIdentity(t *testing.T) {
	eng := &repoEngine{listErr: errors.New("list broke")}
	eng.add("app", []string{"host_id=h_aaaa1111"}, nil)
	spec, d := labeledRun(t, eng, nil)
	d.HostID = ""
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	if len(eng.forgets) != 1 || eng.lists != 0 {
		t.Errorf("%d forgets and %d lists, want 1 and 0", len(eng.forgets), eng.lists)
	}
	for _, tag := range eng.backups[0].Tags {
		if strings.HasPrefix(tag, "host_id=") {
			t.Errorf("the snapshot has the tag %q", tag)
		}
	}
}
