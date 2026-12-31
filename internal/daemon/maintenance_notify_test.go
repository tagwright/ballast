// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tagwright/core/runtime"
	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// A scheduled prune or integrity check runs in the scheduler goroutine
// with no exit code, so beacon is the ONLY operator-facing surface for its
// failure. maintenance.go used to route those failures to log.Error alone,
// which meant an operator watching beacon alerts never heard that a scheduled
// prune failed or that a scheduled integrity check (repository-corruption
// detection) failed. That is a silent failure, and a failure must be loud. These
// tests lock in that each maintenance failure branch now also reaches the notifier at Error level.

// maintCapture records every notification a beacon channel delivers to it, so
// a test can assert a maintenance failure reached the operator-facing notifier.
type maintCapture struct {
	mu   sync.Mutex
	sent []courier.Notification
	hold chan struct{} // when set, a send waits until it is closed or given up on
}

func (c *maintCapture) Name() string { return "ballast-maint-capture" }

func (c *maintCapture) Send(ctx context.Context, n courier.Notification) error {
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, n)
	return nil
}

func (c *maintCapture) notifications() []courier.Notification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]courier.Notification(nil), c.sent...)
}

// alerts returns what the daemon itself raised, without the outcome reports of
// the backups.
func (c *maintCapture) alerts() []courier.Notification {
	var out []courier.Notification
	for _, n := range c.notifications() {
		if strings.HasPrefix(n.Title, "Ballast:") {
			out = append(out, n)
		}
	}
	return out
}

// alert is one expected notification: its level, and text its title or body has
// to hold.
type alert struct {
	level courier.Level
	texts []string
}

// checkAlerts compares every alert so far with want, in order.
func checkAlerts(t *testing.T, c *maintCapture, want ...alert) {
	t.Helper()
	got := c.alerts()
	if len(got) != len(want) {
		t.Errorf("%d alerts, want %d: %+v", len(got), len(want), got)
		return
	}
	for i, w := range want {
		if got[i].Level != w.level {
			t.Errorf("alert %d is at level %v, want %v: %+v", i, got[i].Level, w.level, got[i])
		}
		for _, text := range w.texts {
			if !strings.Contains(got[i].Title+"\n"+got[i].Body, text) {
				t.Errorf("alert %d does not say %q: %+v", i, text, got[i])
			}
		}
	}
}

// maintCaptures lets the globally registered backend factory hand the right
// capture instance back to the test that created it, keyed by an id passed
// through the channel Settings. RegisterBackend is process-global and panics on
// a double register, so the type is registered exactly once from init.
var (
	maintCaptureMu sync.Mutex
	maintCaptures  = map[string]*maintCapture{}
)

func init() {
	courier.RegisterBackend("ballast-maint-capture", func(settings map[string]string, _ courier.SecretResolver) (courier.Backend, error) {
		maintCaptureMu.Lock()
		defer maintCaptureMu.Unlock()
		c := maintCaptures[settings["id"]]
		if c == nil {
			c = &maintCapture{}
			maintCaptures[settings["id"]] = c
		}
		return c, nil
	})
}

// captureNotifier has BuildNotifier make a notifier whose single channel is a
// capture backend registered under this test's unique name, and returns it with the
// capture.
func captureNotifier(t *testing.T) (*courier.Beacon, *maintCapture) {
	t.Helper()
	id := t.Name()
	c := &maintCapture{}
	maintCaptureMu.Lock()
	maintCaptures[id] = c
	maintCaptureMu.Unlock()

	b, err := BuildNotifier(&config.Config{Notifications: []config.ChannelConfig{
		{Type: "ballast-maint-capture", Settings: map[string]string{"id": id}},
	}}, nil)
	if err != nil {
		t.Fatalf("BuildNotifier: %v", err)
	}
	return b, c
}

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func seedReg(specs ...*discovery.BackupSpec) *registry {
	reg := newRegistry()
	for _, s := range specs {
		reg.byService[s.Service] = s
	}
	return reg
}

// TestScheduledPruneFailure_SurfacesToNotifier proves a scheduled prune whose
// engine operation fails reaches the operator-facing notifier at Error level,
// not only the daemon log.
func TestScheduledPruneFailure_SurfacesToNotifier(t *testing.T) {
	notifier, cap := captureNotifier(t)

	cfg := &config.Config{
		Destinations: map[string]config.Destination{"local": {URL: "/repos"}},
	}
	deps := orchestrator.Deps{
		Config:   cfg,
		Notifier: notifier,
	}
	reg := seedReg(&discovery.BackupSpec{Service: "svc", Destination: "local", RepoPath: "svc"})

	// BuildRepo succeeds (a valid destination, master-derived password, no
	// secret env), so the failure lands on the engine op itself.
	failPrune := func(context.Context, engine.Repo) error { return errors.New("prune boom") }
	runMaintenance(context.Background(), "prune", reg, deps, discardLog(), notifier, failPrune)

	notes := cap.notifications()
	if len(notes) != 1 {
		t.Fatalf("a failed scheduled prune fired %d notifications, want exactly 1 (it must reach the operator, not only the log)", len(notes))
	}
	n := notes[0]
	if n.Level != courier.LevelError {
		t.Errorf("prune-failure notification level = %v, want LevelError", n.Level)
	}
	if !strings.Contains(n.Body, "prune boom") {
		t.Errorf("prune-failure notification body = %q, want it to carry the engine error", n.Body)
	}
	if !strings.Contains(strings.ToLower(n.Body+n.Title), "prune") {
		t.Errorf("prune-failure notification (%q / %q) should name the failed action", n.Title, n.Body)
	}
}

// TestScheduledCheckFailure_SurfacesToNotifier proves a scheduled integrity
// check that cannot even build its repo (the BuildRepo failure branch) reaches
// the notifier at Error level. This is the corruption-detection job, so a
// silent failure here is the worst of them.
func TestScheduledCheckFailure_SurfacesToNotifier(t *testing.T) {
	notifier, cap := captureNotifier(t)

	// A configured destination exists, but the spec names a different one, so
	// BuildRepo returns an "unknown destination" error before any engine call.
	cfg := &config.Config{
		Destinations: map[string]config.Destination{"local": {URL: "/repos"}},
	}
	deps := orchestrator.Deps{
		Config:   cfg,
		Notifier: notifier,
	}
	spec := &discovery.BackupSpec{Service: "svc", Destination: "gone", RepoPath: "svc"}

	runCheckOne(context.Background(), newRegistry(), spec, deps, discardLog(), notifier, false)

	notes := cap.notifications()
	if len(notes) != 1 {
		t.Fatalf("a failed scheduled check fired %d notifications, want exactly 1", len(notes))
	}
	n := notes[0]
	if n.Level != courier.LevelError {
		t.Errorf("check-failure notification level = %v, want LevelError", n.Level)
	}
	if !strings.Contains(strings.ToLower(n.Title+n.Body), "check") {
		t.Errorf("check-failure notification (%q / %q) should name the check action", n.Title, n.Body)
	}
}

// ranBefore puts the record of a run of service that ended with exit under stateDir.
func ranBefore(t *testing.T, stateDir, service string, exit int) {
	t.Helper()
	if _, err := record.Write(stateDir, &record.Run{RunID: "01JGFJJZ000000000000000000", Service: service, Exit: exit}); err != nil {
		t.Fatal(err)
	}
}

// Before the first backup there is no repository, and in one that services share no
// snapshot of a new one. Prune, the check and the restore test then have nothing to
// work on, which is no Error. It is one as soon as a good run says that there was a
// backup, and also when that cannot be told. What goes wrong in another way is one
// at any time. The records say the same in every case.
func TestRun_NoBackupYet(t *testing.T) {
	gone := fmt.Errorf("exit 10: %w", engine.ErrNoRepository)
	jobs := map[string]struct{ title, reason string }{
		"prune":  {"Ballast: maintenance failed", ""},
		"check":  {"Ballast: integrity check did not finish", "repo_unreachable"},
		"verify": {"Ballast: restore test inconclusive", "other"},
	}
	saved := func(services ...string) func() ([]engine.Snapshot, error) {
		return func() (snaps []engine.Snapshot, err error) {
			for _, service := range services {
				snaps = append(snaps, engine.Snapshot{ID: "0123abcd", Host: service, Time: time.Now()})
			}
			return snaps, nil
		}
	}
	for _, tc := range []struct {
		name      string
		before    func(t *testing.T, stateDir string)
		err       error                             // what restic says, that there is no repository without it
		snapshots func() ([]engine.Snapshot, error) // for the restore test alone
		noState   bool
		shared    bool // with the service web, which else has a repository of its own
		alerts    bool
	}{
		{name: "no run"},
		{name: "a run that failed", before: func(t *testing.T, dir string) { ranBefore(t, dir, "app", 1) }},
		{name: "a good run", before: func(t *testing.T, dir string) { ranBefore(t, dir, "app", 0) }, alerts: true},
		{name: "a good run of another service", before: func(t *testing.T, dir string) { ranBefore(t, dir, "web", 0) }},
		{name: "a good run of another service in the repository", shared: true, before: func(t *testing.T, dir string) { ranBefore(t, dir, "web", 0) }, alerts: true},
		{name: "no run of two services in the repository", shared: true},
		{name: "a record that is cut short", before: func(t *testing.T, dir string) {
			ranBefore(t, dir, "app", 1)
			if err := os.WriteFile(filepath.Join(dir, "runs", "app", "01JGFJJZ000000000000000001.json"), []byte(`{"exit": 0, "serv`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, alerts: true},
		{name: "records that cannot be listed", before: func(t *testing.T, dir string) {
			if err := errors.Join(os.Mkdir(filepath.Join(dir, "runs"), 0o700), os.WriteFile(filepath.Join(dir, "runs", "app"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
		}, alerts: true},
		{name: "no state_dir", noState: true, alerts: true},
		{name: "a storage that refuses, and no run", err: errors.New("403 Forbidden"), alerts: true},
		{name: "a wrong password, and no run", err: fmt.Errorf("exit 12: %w", engine.ErrWrongPassword), alerts: true},
		{name: "an empty repository, and no run", snapshots: saved()},
		{name: "an empty repository, and a good run", snapshots: saved(), before: func(t *testing.T, dir string) { ranBefore(t, dir, "app", 0) }, alerts: true},
		{name: "an empty repository, and a good run of another service in it", snapshots: saved(), shared: true,
			before: func(t *testing.T, dir string) { ranBefore(t, dir, "web", 0) }, alerts: true},
		{name: "snapshots of another service alone, and no run", snapshots: saved("web"), shared: true, before: func(t *testing.T, dir string) { ranBefore(t, dir, "web", 0) }},
		{name: "snapshots of another service alone, and a good run", snapshots: saved("web"), shared: true, before: func(t *testing.T, dir string) { ranBefore(t, dir, "app", 0) }, alerts: true},
	} {
		for job, is := range jobs {
			if tc.snapshots != nil && job != "verify" {
				continue
			}
			t.Run(tc.name+", "+job, func(t *testing.T) {
				stateDir := t.TempDir()
				if tc.before != nil {
					tc.before(t, stateDir)
				}
				notifier, sent := captureNotifier(t)
				var logs syncBuffer
				synctest.Test(t, func(t *testing.T) {
					cfg := volumeConfig(stateDir, "@every 900h")
					cfg.PruneSchedule, cfg.CheckSchedule = "@every 900h", "@every 900h"
					labels := map[string]string{"ballast.enable": "true", "ballast.repo.path": "app"}
					switch job {
					case "prune":
						cfg.PruneSchedule = "@every 1h"
					case "check":
						cfg.CheckSchedule = "@every 1h"
					case "verify":
						labels["ballast.verify.probe"], labels["ballast.verify.schedule"] = "true", "@every 1h"
					}
					web := map[string]string{"ballast.enable": "true"}
					if tc.shared {
						web["ballast.repo.path"] = "/app"
					}
					if tc.noState {
						cfg.StateDir = ""
					}
					err := cmp.Or(tc.err, gone)
					eng := &backupEngine{maintain: func(_ context.Context, repo string) error {
						if repo != "app" {
							return nil
						}
						return err
					},
						snapshots: func() ([]engine.Snapshot, error) { return nil, err }}
					if tc.snapshots != nil {
						eng.snapshots = tc.snapshots
					}
					stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", labels), volumeContainer("web", web)), Engine: eng, Notifier: notifier,
						Logger: slog.New(slog.NewTextHandler(&logs, nil)), Config: cfg})
					after(time.Hour + time.Minute)
					if err := stop(); err != nil {
						t.Error(err)
					}
				})
				if tc.alerts {
					checkAlerts(t, sent, alert{courier.LevelError, []string{is.title}})
				} else {
					checkAlerts(t, sent)
				}
				if said := strings.Contains(logs.String(), `level=INFO msg="daemon: there is no backup yet" action=`+job); said == tc.alerts {
					t.Errorf("the log says that there is no backup yet: %v, want %v:\n%s", said, !tc.alerts, logs.String())
				}
				if job == "prune" || tc.noState {
					return // without a record
				}
				var kept struct {
					Result string `json:"result"`
					Code   string `json:"reason_code"`
				}
				service := "app"
				if tc.shared {
					service = "*" // the check takes one of the two
				}
				files, _ := filepath.Glob(filepath.Join(stateDir, map[string]string{"check": "checks", "verify": "verifies"}[job], service, "*.json"))
				if len(files) != 1 {
					t.Fatalf("%d records, want 1", len(files))
				}
				want := is.reason
				if tc.snapshots != nil {
					want = "snapshot_missing"
				} else if job == "check" && tc.err != nil && !errors.Is(tc.err, engine.ErrWrongPassword) {
					want = "other"
				}
				data, err := os.ReadFile(files[0])
				if err := errors.Join(err, json.Unmarshal(data, &kept)); err != nil || kept.Result != "inconclusive" || kept.Code != want {
					t.Errorf("the record says %+v, want inconclusive with %s (%v)", kept, want, err)
				}
			})
		}
	}
}

// TestRun_ScheduledCheckAlerts runs a scheduled check through the daemon, over a
// real child process, for the ways it can end. Anything but a pass is an Error
// with the reason the record has, and only errors in the repository are called a
// failed check.
func TestRun_ScheduledCheckAlerts(t *testing.T) {
	const failed, unfinished = "Ballast: integrity check failed", "Ballast: integrity check did not finish"
	for _, tc := range []struct {
		name, script, title, opens string
	}{
		{"errors in the repository", "echo 'Fatal: repository contains errors' >&2; exit 1", failed, "fail (check_errors): restic reported errors: "},
		{"no repository", "echo 'Fatal: repository does not exist' >&2; exit 10", unfinished, "inconclusive (repo_unreachable): there is no repository at this location: "},
		{"a backend that refuses", "echo 'Fatal: unable to open config file: 403 Forbidden' >&2; exit 1", unfinished,
			"inconclusive (repo_unreachable): restic could not open the repository: "},
		{"locked", "echo 'repository is already locked' >&2; exit 11", unfinished,
			"inconclusive (other): the repository is locked by another process, and stayed locked for 2m: "},
		{"wrong password", "echo 'Fatal: wrong password or no key found' >&2; exit 12", unfinished, "inconclusive (repo_unreachable): the repository refused the password: "},
		{"killed", "kill -9 $$", unfinished, "inconclusive (other): restic was killed before it finished: "},
		{"pass", "exit 0", "", ""},
		{"no repository, before the first backup", "echo 'Fatal: repository does not exist' >&2; exit 10", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			if tc.name == "no repository" {
				ranBefore(t, stateDir, "app", 0)
			}
			bin := filepath.Join(t.TempDir(), "restic")
			testscript.Write(t, bin, "#!/bin/sh\ncase \"$1\" in check) "+tc.script+";; version) echo 'restic 0.20.0 compiled with go1.26 on linux/amd64';; esac\n")
			notifier, sent := captureNotifier(t)
			cfg := volumeConfig(stateDir, "@every 900h")
			cfg.PruneSchedule, cfg.CheckSchedule = "@every 900h", "@every 1s"
			stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw"})),
				Engine: engine.NewRestic(bin), Notifier: notifier, Logger: discardLog(), Config: cfg,
				Resolver: func(string) (string, error) { return "synthetic", nil }})
			var records []string
			waitUntil(t, 20*time.Second, func() bool {
				records, _ = filepath.Glob(filepath.Join(stateDir, "checks", "app", "*.json"))
				return len(records) > 0 && (tc.title == "" || len(sent.alerts()) > 0)
			}, "no check record, or no alert")
			if err := stop(); err != nil {
				t.Error(err)
			}
			if tc.title == "" {
				checkAlerts(t, sent)
				return
			}
			data, err := os.ReadFile(records[0])
			var c record.Check
			if err := errors.Join(err, json.Unmarshal(data, &c)); err != nil || c.Reason == nil {
				t.Fatalf("no record with a reason: %v\n%s", err, data)
			}
			if n := sent.alerts()[0]; n.Level != courier.LevelError || n.Title != tc.title ||
				c.Engine.Version != "0.20.0" || !strings.HasPrefix(n.Body, "Scheduled check of app: "+tc.opens) || !strings.HasSuffix(n.Body, *c.Reason) {
				t.Errorf("alert %+v, want an Error %q with %q and the reason of the record, %q, and restic's version in it, not %q", n, tc.title, tc.opens, *c.Reason, c.Engine.Version)
			}
		})
	}
}

// Which checks run, for a month with two services. Without a schedule for the check
// that reads the data there is none, and when it comes due together with the other
// one, each repository is read once and not checked twice.
func TestRun_CheckThatReadsTheData(t *testing.T) {
	for _, tc := range []struct {
		name        string
		check, read string
		splay       bool
		want        []string
	}{
		{"no schedule of either", "", "", false, []string{"metadata"}},
		{"only the check of the structure", "0 4 * * 0", "", false, []string{"metadata", "metadata", "metadata", "metadata", "metadata"}},
		{"at the same minute", "0 4 9 * *", "0 4 9 * *", false, []string{"read-data"}},
		{"each week, and once a month the data", "0 4 * * 0", "0 4 9 * *", false, []string{"metadata", "read-data", "metadata", "metadata", "metadata"}},
		{"at another minute", "0 4 9 * *", "5 4 9 * *", false, []string{"metadata", "read-data"}},
		{"the same alias", "", "@monthly", true, []string{"read-data", "read-data"}},
		{"two aliases that meet", "@daily", "@monthly", true,
			append(append([]string{"read-data"}, slices.Repeat([]string{"metadata"}, 30)...), "read-data")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, "@every 900h")
				cfg.PruneSchedule, cfg.CheckSchedule, cfg.CheckReadDataSchedule, cfg.Splay = "@every 900h", tc.check, tc.read, &tc.splay
				enabled := map[string]string{"ballast.enable": "true"}
				eng := &backupEngine{}
				stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", enabled), volumeContainer("web", enabled)),
					Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				time.Sleep(31*24*time.Hour + 12*time.Hour) // from Saturday January 1, midnight
				if err := stop(); err != nil {
					t.Error(err)
				}
				for _, service := range []string{"app", "web"} {
					if !slices.Equal(eng.methods[service], tc.want) {
						t.Errorf("checks of %s: %v, want %v", service, eng.methods[service], tc.want)
					}
					var recorded []string
					files, _ := filepath.Glob(filepath.Join(stateDir, "checks", service, "*.json"))
					for _, file := range files { // by check_id, which begins with the time
						var c record.Check
						if data, err := os.ReadFile(file); err != nil || json.Unmarshal(data, &c) != nil || c.Result != "pass" || c.Trigger != "schedule" {
							t.Errorf("record %s: %v\n%s", file, err, data)
						}
						recorded = append(recorded, c.Method)
					}
					if !slices.Equal(recorded, tc.want) {
						t.Errorf("records of %s: %v, want %v", service, recorded, tc.want)
					}
				}
				checkAlerts(t, sent)
			})
		})
	}
}

// Reading a repository takes hours, 30 here. Nothing of the daemon's own runs into
// the lock that restic holds for so long: the backup of that repository waits, and
// those of the others run on time. So do prune, a verify and the other check, one
// way or the other, and none of them is lost.
func TestRun_BackupsDuringALongCheck(t *testing.T) {
	stateDir := t.TempDir()
	notifier, sent := captureNotifier(t)
	synctest.Test(t, func(t *testing.T) {
		const long = 30 * time.Hour
		cfg := volumeConfig(stateDir, "0 2 * * *")
		cfg.CheckReadDataSchedule, cfg.CheckSchedule, cfg.PruneSchedule = "0 1 2 * *", "0 3 2 * *", "0 4 2 * *"
		var mu sync.Mutex
		busy, clash := map[string]string{}, []string{}
		from := map[string]time.Time{}
		use := func(service, what string, took time.Duration) error {
			mu.Lock()
			if with := busy[service]; with != "" {
				clash = append(clash, what+" during "+with+" of "+service)
			}
			busy[service] = what
			mu.Unlock()
			time.Sleep(took)
			mu.Lock()
			busy[service] = ""
			mu.Unlock()
			return nil
		}
		eng := &backupEngine{
			during:   func(service string) { _ = use(service, "a backup", time.Minute) },
			maintain: func(_ context.Context, service string) error { return use(service, "a prune or a check", time.Minute) },
			restore:  func(context.Context) error { return use("app", "a verify", time.Minute) },
			reading: func(ctx context.Context, service string) error {
				from[service] = time.Now()
				if err := use(service, "reading", long); ctx.Err() != nil {
					return ctx.Err()
				} else {
					return err
				}
			},
		}
		enabled := map[string]string{"ballast.enable": "true"}
		verified := map[string]string{"ballast.enable": "true", "ballast.verify.probe": "true", "ballast.verify.schedule": "0 5 * * *"}
		start := time.Now()
		stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", verified), volumeContainer("web", enabled)),
			Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
		time.Sleep(7 * 24 * time.Hour)
		if err := stop(); err != nil {
			t.Error(err)
		}

		if len(clash) > 0 {
			t.Errorf("restic would have been locked out: %v", clash)
		}
		for service, other := range map[string]string{"app": "web", "web": "app"} {
			if got := eng.methods[service]; !slices.Equal(slices.Sorted(slices.Values(got)), []string{"metadata", "read-data"}) {
				t.Errorf("checks of %s: %v, want one of each", service, got)
			}
			if d := from[service].Sub(from[other]); d > 0 && d < long {
				t.Errorf("%s is read %v after %s, want them one after the other", service, d, other)
			}
			for day := range 7 {
				due := start.Add(time.Duration(day)*24*time.Hour + 2*time.Hour)
				if read := from[service]; !due.Before(read) && due.Before(read.Add(long)) {
					due = read.Add(long) // it waits, and a second one that comes due meanwhile is left out
				}
				if !slices.ContainsFunc(eng.began[service], func(at time.Time) bool { return at.Sub(due) >= 0 && at.Sub(due) < 10*time.Minute }) {
					t.Errorf("%s has no backup at %v, only %v", service, due.Sub(start), eng.minutes(service, start))
				}
			}
		}
		if eng.prunes != 2 {
			t.Errorf("%d prunes, want both repositories once", eng.prunes)
		}
		// Each of these waited for more than a day, and says so once.
		first := "app"
		if from["web"].Before(from["app"]) {
			first = "web"
		}
		late := []string{"The scheduled backup of " + first, "The scheduled integrity check", "The scheduled prune"}
		if first == "app" {
			late = append(late, "The scheduled verify of app")
		}
		var said []string
		for _, n := range sent.alerts() {
			job, _, _ := strings.Cut(n.Body, " has waited for a day for the scheduled check that reads the backed-up data")
			said = append(said, job)
		}
		if slices.Sort(said); !slices.Equal(said, late) {
			t.Errorf("alerts of %q, want %q: %+v", said, late, sent.alerts())
		}
	})
}

// A check that reads the data and never ends holds up a backup for good, and a
// backup that never ends holds up the check. One alert says so, a day after the
// wait began, however many runs are left out by then. A wait that ends in time is
// none.
func TestRun_AWaitThatDoesNotEnd(t *testing.T) {
	// A backup that was missed is made up for after the restart, and one of a service
	// that is stopped for its backup is not, so the text has both.
	const restartText = "restart ballast. A backup that was missed is then made up for, unless its service has ballast.stop, and the other jobs run at their next scheduled time."
	const check, backup = "he scheduled check that reads the backed-up data", "he scheduled backup of app"
	for _, tc := range []struct {
		name, backup, read string // with "prune" for read, a prune is the other job
		muted              bool
		reading, saving    time.Duration // how long the two take, 0 for a moment
		want               []string      // the text of the alert
		at                 time.Duration
	}{
		{"the check hangs", "0 2 * * *", "0 1 1 * *", false, 1000 * time.Hour, 0,
			[]string{"T" + backup + " has waited for a day for t" + check + ", which is at the repository local:app.", restartText}, 26 * time.Hour},
		{"the check hangs, and the service is muted", "0 2 * * *", "0 1 1 * *", true, 1000 * time.Hour, 0, nil, 0},
		{"the backup hangs", "0 2 * * *", "0 3 * * *", false, 0, 1000 * time.Hour,
			[]string{"T" + check + " has waited for a day for t" + backup + ".", restartText}, 27 * time.Hour},
		{"the backup hangs, and the service is muted", "0 2 * * *", "0 3 * * *", true, 0, 1000 * time.Hour,
			[]string{"T" + check}, 27 * time.Hour},
		{"the prune hangs", "0 2 * * *", "prune", false, 1000 * time.Hour, 0,
			[]string{"T" + backup + " has waited for a day for the scheduled prune.", restartText}, 26 * time.Hour},
		{"the check takes 23 hours", "0 2 * * *", "0 1 1 * *", false, 23 * time.Hour, 0, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, tc.backup)
				cfg.CheckReadDataSchedule, cfg.CheckSchedule, cfg.PruneSchedule = tc.read, "@every 900h", "@every 900h"
				if tc.read == "prune" {
					cfg.CheckReadDataSchedule, cfg.PruneSchedule, cfg.Concurrency = "", "0 1 1 * *", 2
				}
				end := make(chan struct{})
				take := func(d time.Duration) {
					select {
					case <-time.After(d):
					case <-end:
					}
				}
				eng := &backupEngine{during: func(string) { take(tc.saving) },
					reading: func(context.Context, string) error { take(tc.reading); return nil }}
				eng.maintain = eng.reading
				labels := map[string]string{"ballast.enable": "true", "ballast.notify.suppress": fmt.Sprint(tc.muted)}
				stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", labels)),
					Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				if tc.want != nil {
					time.Sleep(tc.at - time.Minute)
					checkAlerts(t, sent)
					time.Sleep(2 * time.Minute)
					checkAlerts(t, sent, alert{courier.LevelError, tc.want})
				}
				time.Sleep(10 * 24 * time.Hour)
				close(end)
				if err := stop(); err != nil {
					t.Error(err)
				}
				if tc.want == nil {
					checkAlerts(t, sent)
				} else {
					checkAlerts(t, sent, alert{courier.LevelError, tc.want})
				}
			})
		})
	}
}

// A container is made anew while the backup of its service waits for a long read,
// and its verify too. Both run on the container there is now. When the read takes so
// long that the job of the new container waits as well, the two backups do not run at
// once, since each stops the container and starts it again.
func TestRun_RecreatedWhileItsBackupWaits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reading  time.Duration
		verifies int
	}{
		{"for hours", 6 * time.Hour, 1},
		{"for more than a day", 30 * time.Hour, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, "0 2 * * *")
				cfg.CheckReadDataSchedule, cfg.CheckSchedule, cfg.PruneSchedule = "0 1 1 * *", "@every 900h", "@every 900h"
				cfg.Concurrency = 4
				eng := &backupEngine{during: func(string) { time.Sleep(10 * time.Minute) },
					reading: func(ctx context.Context, _ string) error {
						select {
						case <-time.After(tc.reading):
						case <-ctx.Done():
						}
						return ctx.Err()
					}}
				app := volumeContainer("app", map[string]string{"ballast.enable": "true", "ballast.stop": "true",
					"ballast.verify.probe": "true", "ballast.verify.schedule": "0 3 * * *"})
				rt := newScriptedRuntime(app)
				start := time.Now()
				stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				time.Sleep(4 * time.Hour)
				rt.remove(app.ID)
				app.ID = "c-app-new"
				rt.start(app)
				time.Sleep(tc.reading + 2*time.Hour)
				if err := stop(); err != nil {
					t.Error(err)
				}
				if tests, _ := filepath.Glob(filepath.Join(stateDir, "verifies", "app", "*.json")); len(tests) != tc.verifies {
					t.Errorf("%d records of a verify, want %d", len(tests), tc.verifies)
				}
				if n := eng.count("app"); n != 1 {
					t.Errorf("%d backups of app, want 1 when the read has ended, got %v", n, eng.minutes("app", start))
				}
				for _, n := range sent.notifications() {
					if n.Level == courier.LevelError && !strings.Contains(n.Title, "has waited for a day") {
						t.Errorf("%s: %s", n.Title, n.Body)
					}
				}
			})
		})
	}
}

// The read comes due while a backup, and later a prune, is at the repository. It
// waits for both. A stop of the daemon ends every wait at once, on either side.
func TestRun_TheReadWaitsToo(t *testing.T) {
	for name, prune := range map[string]bool{"backup": false, "prune": true} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, "0 2 1 * *")
				cfg.CheckReadDataSchedule, cfg.CheckSchedule, cfg.PruneSchedule = "0 3 * * *", "@every 900h", "@every 900h"
				if prune {
					cfg.Schedule, cfg.PruneSchedule = "@every 900h", "0 2 1 * *"
				}
				var read time.Duration
				start := time.Now()
				long := func() { time.Sleep(3 * time.Hour) }
				eng := &backupEngine{during: func(string) { long() }, maintain: func(context.Context, string) error { long(); return nil },
					reading: func(ctx context.Context, _ string) error { read = time.Since(start); <-ctx.Done(); return ctx.Err() }}
				stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", map[string]string{"ballast.enable": "true"})),
					Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				time.Sleep(12 * time.Hour)
				if err := stop(); err != nil {
					t.Error(err)
				}
				if read != 5*time.Hour {
					t.Errorf("the read began after %v, want 5h, when the %s had ended", read, name)
				}
				checkAlerts(t, sent)
			})
		})
	}
}

// span is one piece of work at a repository, in hours since midnight.
type span struct {
	what, repo string
	from, to   float64
}

// spans notes the work that an engine does, each piece for as long as took says.
type spans struct {
	mu    sync.Mutex
	start time.Time
	took  func(what, repo string) time.Duration
	all   []span
}

func (s *spans) work(ctx context.Context, what, repo string) error {
	from := time.Since(s.start)
	select {
	case <-time.After(s.took(what, repo)):
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, span{what, repo, from.Hours(), time.Since(s.start).Hours()})
	return ctx.Err()
}

func (s *spans) engine() *backupEngine {
	return &backupEngine{
		during:   func(repo string) { _ = s.work(context.Background(), "backup", repo) },
		maintain: func(ctx context.Context, repo string) error { return s.work(ctx, "maintenance", repo) },
		restore:  func(ctx context.Context) error { return s.work(ctx, "verify", "app") },
	}
}

// check compares when each piece of work began with want, by "what repo", and
// has no two of them at one repository at the same time.
func (s *spans) check(t *testing.T, want map[string][]float64) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	got := map[string][]float64{}
	for i, a := range s.all {
		if a.what+" "+a.repo == "maintenance web" {
			continue // before or after the one at app, as it comes
		}
		got[a.what+" "+a.repo] = append(got[a.what+" "+a.repo], a.from)
		for _, b := range s.all[:i] {
			if a.repo == b.repo && a.from < b.to && b.from < a.to {
				t.Errorf("two jobs are at the repository %s at once: %+v and %+v", a.repo, a, b)
			}
		}
	}
	for _, at := range got {
		slices.Sort(at)
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("the work began at %v, want %v", got, want)
	}
}

// restic lets nothing else use a repository while it prunes or checks it. So of the
// daemon's own jobs one at a time is at a repository, and the next one waits for it,
// with as many workers as there are. A job at another repository does not wait.
func TestRun_OneJobAtATimeAtARepository(t *testing.T) {
	const never = "@every 900h"
	labels := func(schedule string, more ...string) map[string]string {
		l := map[string]string{"ballast.enable": "true", "ballast.schedule": schedule}
		for i := 0; i < len(more); i += 2 {
			l[more[i]] = more[i+1]
		}
		return l
	}
	for _, tc := range []struct {
		name         string
		workers      int
		services     map[string]map[string]string
		prune, check string
		long         string // the work that takes 3 hours, and the rest takes none, or "" for an hour of each
		want         map[string][]float64
		waits        []string // jobs that wait, and for what
	}{
		{name: "a backup during a prune, and one of another repository", workers: 2, prune: "0 1 * * *", check: never, long: "maintenance app",
			services: map[string]map[string]string{"app": labels("0 2 * * *", "ballast.stop", "true"), "web": labels("30 1 * * *")},
			want:     map[string][]float64{"maintenance app": {1}, "backup app": {4}, "backup web": {1.5}},
			waits:    []string{"app", "the scheduled prune"}},
		{name: "a backup during a check", workers: 2, prune: never, check: "0 1 * * *", long: "maintenance app",
			services: map[string]map[string]string{"app": labels("0 2 * * *")},
			want:     map[string][]float64{"maintenance app": {1}, "backup app": {4}},
			waits:    []string{"app", "the scheduled integrity check"}},
		{name: "a backup during a verify", workers: 2, prune: never, check: never, long: "verify app",
			services: map[string]map[string]string{"app": labels("0 2 * * *", "ballast.verify.probe", "true", "ballast.verify.timeout", "4h", "ballast.verify.schedule", "0 1 * * *")},
			want:     map[string][]float64{"verify app": {1}, "backup app": {4}},
			waits:    []string{"app", "the scheduled verify of app"}},
		{name: "a prune, a check and a verify during a backup", workers: 5, prune: "0 2 * * *", check: "0 2 * * *", long: "backup app",
			services: map[string]map[string]string{"app": labels("0 1 * * *", "ballast.verify.probe", "true", "ballast.verify.timeout", "4h", "ballast.verify.schedule", "0 2 * * *")},
			want:     map[string][]float64{"backup app": {1}, "maintenance app": {4, 4}, "verify app": {4}},
			waits:    []string{"ballast:prune", "the scheduled backup of app"}},
		{name: "two spellings of one repository", workers: 2, prune: "0 9 * * *", check: never,
			services: map[string]map[string]string{"one": labels("0 1 * * *", "ballast.repo.path", "shared"), "two": labels("0 1 * * *", "ballast.repo.path", "/./shared")},
			want:     map[string][]float64{"backup shared": {1, 2}, "maintenance shared": {9}}},
		{name: "all at one moment with one worker", workers: 1, prune: "0 1 * * *", check: "0 1 * * *",
			services: map[string]map[string]string{"app": labels("0 1 * * *", "ballast.stop", "true", "ballast.repo.path", "app"), "web": labels("0 1 * * *", "ballast.repo.path", "app")},
			want:     map[string][]float64{"backup app": {1, 2, 3, 4}, "maintenance app": {}}},
		{name: "all at one moment with five workers", workers: 5, prune: "0 1 * * *", check: "0 1 * * *",
			services: map[string]map[string]string{"app": labels("0 1 * * *", "ballast.stop", "true", "ballast.repo.path", "app"), "web": labels("0 1 * * *", "ballast.repo.path", "app")},
			want:     map[string][]float64{"backup app": {1, 2, 3, 4}, "maintenance app": {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			var logs syncBuffer
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, never)
				cfg.PruneSchedule, cfg.CheckSchedule, cfg.Concurrency = tc.prune, tc.check, tc.workers
				var containers []runtime.Container
				for name, l := range tc.services {
					containers = append(containers, volumeContainer(name, l))
				}
				work := &spans{start: time.Now(), took: func(what, repo string) time.Duration {
					switch tc.long {
					case "":
						return time.Hour
					case what + " " + repo:
						return 3 * time.Hour
					}
					return 0
				}}
				rt := newScriptedRuntime(containers...)
				stop := startDeps(Deps{Runtime: rt, Engine: work.engine(), Notifier: notifier,
					Logger: slog.New(slog.NewTextHandler(&logs, nil)), Config: cfg})
				if strings.HasPrefix(tc.name, "a backup during a prune") {
					time.Sleep(3 * time.Hour)
					if stops, _ := rt.stopsAndStarts(); stops != 0 {
						t.Error("the container is down while its backup waits")
					}
				}
				time.Sleep(23*time.Hour - time.Since(work.start))
				if err := stop(); err != nil {
					t.Error(err)
				}
				if strings.HasPrefix(tc.name, "all at one moment") { // in any order, so what counts is that each one ran
					for i := range work.all {
						if work.all[i].what = "backup"; work.all[i].repo != "app" {
							t.Errorf("%+v is at another repository", work.all[i])
						}
					}
					delete(tc.want, "maintenance app")
				}
				work.check(t, tc.want)
				checkAlerts(t, sent)
				for _, n := range sent.notifications() {
					if n.Level == courier.LevelError {
						t.Errorf("%s: %s", n.Title, n.Body)
					}
				}
			})
			if tc.waits != nil && !strings.Contains(logs.String(), fmt.Sprintf(`a job waits for its turn at a repository" job=%s for=%q`, tc.waits[0], tc.waits[1])) {
				t.Errorf("the log does not say that %s waits for %s:\n%s", tc.waits[0], tc.waits[1], logs.String())
			}
			if tc.workers == 1 && strings.Contains(logs.String(), "waits for its turn") {
				t.Errorf("a job waited with one worker:\n%s", logs.String())
			}
		})
	}
}

// However the work at a repository ends, the next job gets its turn, and nothing is
// kept about a repository at which no job is.
func TestTurns_NothingIsLeftBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := seedReg(&discovery.BackupSpec{Service: "one", Destination: "local", RepoPath: "shared"},
			&discovery.BackupSpec{Service: "two", Destination: "local", RepoPath: "shared/"},
			&discovery.BackupSpec{Service: "web", Destination: "local", RepoPath: "web"})
		deps := orchestrator.Deps{Config: baseConfig("")}
		empty := func(after string) {
			t.Helper()
			if len(reg.turns.busy)+len(reg.turns.jobs)+len(reg.saving) > 0 {
				t.Errorf("%s: left are %q, %q and %v", after, reg.turns.busy, reg.turns.jobs, reg.saving)
			}
		}
		for name, tc := range map[string]struct {
			do    func() error
			times int
		}{
			"a prune":               {func() error { return nil }, 2},
			"a prune that fails":    {func() error { return errors.New("no space left on device") }, 2},
			"a prune that panics":   {func() error { panic("out of range") }, 1},
			"a prune that is ended": {func() error { goruntime.Goexit(); return nil }, 1},
		} {
			times, done := 0, make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				defer reg.before(pruneJob, everyRepo, discardLog(), nil)(t.Context())()
				runMaintenance(t.Context(), "prune", reg, deps, discardLog(), nil, func(context.Context, engine.Repo) error { times++; return tc.do() })
			}()
			<-done
			if times != tc.times {
				t.Errorf("%s: at %d repositories, want %d", name, times, tc.times)
			}
			empty(name)
		}

		// Many jobs at three repositories. The race detector sees two at one.
		n := make([]int, 3)
		var all sync.WaitGroup
		for i := range 300 {
			all.Go(func() {
				reg.turns.alone(t.Context(), fmt.Sprint(i), fmt.Sprint(i%3), discardLog(), nil, func() {
					n[i%3]++
					time.Sleep(time.Second)
				})
			})
		}
		all.Wait()
		if !slices.Equal(n, []int{100, 100, 100}) {
			t.Errorf("%v pieces of work were done, want 100 at each repository", n)
		}
		empty("many jobs")

		// A wait that a stop ends does no work and leaves the turn with its holder.
		ctx, stop := context.WithCancel(t.Context())
		all.Go(func() {
			reg.turns.alone(t.Context(), "one", "shared", discardLog(), nil, func() { time.Sleep(time.Hour) })
		})
		synctest.Wait()
		all.Go(func() {
			reg.turns.alone(ctx, "two", "shared", discardLog(), nil, func() { t.Error("work was done after the stop") })
		})
		synctest.Wait()
		stop()
		synctest.Wait()
		if with := reg.turns.worker("shared"); with != inSentence("one") {
			t.Errorf("the turn is with %q, want one", with)
		}
		all.Wait()
		reg.turns.alone(ctx, "two", "shared", discardLog(), nil, func() { t.Error("work was done after the stop, with the turn free") })
		empty("a stop")
	})
}

// What can happen to a container while its backup waits for a prune that takes 30
// hours. Its service is saved once when the prune ends, and from the container that
// is there then. One that is made anew in another repository does not wait. A
// container that is gone cannot be stopped, so with ballast.stop its backup fails.
func TestRun_ChangesWhileTheBackupWaits(t *testing.T) {
	for _, stop := range []string{"false", "true"} {
		next := func(repo string) runtime.Container {
			return volumeContainer("next", map[string]string{"ballast.enable": "true", "ballast.name": "app", "ballast.repo.path": repo, "ballast.stop": stop})
		}
		for _, tc := range []struct {
			name  string
			drive func(rt *scriptedRuntime)
			gone  bool    // the container that the waiting backup is of
			other float64 // when a backup to the other repository began
			reads string
		}{
			{"nothing", func(*scriptedRuntime) {}, false, 0, "app"},
			{"it is gone", func(rt *scriptedRuntime) { rt.remove("c-app") }, true, 0, "app"},
			{"it is made anew", func(rt *scriptedRuntime) { rt.remove("c-app"); rt.start(next("app")) }, false, 0, "next"},
			{"another one takes its name", func(rt *scriptedRuntime) { rt.start(next("app")); after(time.Minute); rt.die("c-app") }, false, 0, "next"},
			{"it is made anew in another repository", func(rt *scriptedRuntime) { rt.remove("c-app"); rt.start(next("other")) }, true, 26, "app"},
		} {
			t.Run(tc.name+", ballast.stop "+stop, func(t *testing.T) {
				stateDir := t.TempDir()
				notifier, sent := captureNotifier(t)
				synctest.Test(t, func(t *testing.T) {
					cfg := volumeConfig(stateDir, "0 2 * * *")
					cfg.PruneSchedule, cfg.CheckSchedule, cfg.Concurrency = "0 1 1 * *", "@every 900h", 4
					work := &spans{start: time.Now(), took: func(what, _ string) time.Duration {
						if what == "maintenance" {
							return 30 * time.Hour
						}
						return 0
					}}
					rt := newScriptedRuntime(volumeContainer("app", map[string]string{"ballast.enable": "true", "ballast.stop": stop}))
					eng := work.engine()
					halt := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
					after(3 * time.Hour)
					tc.drive(rt)
					after(45*time.Hour - time.Since(work.start))
					if err := halt(); err != nil {
						t.Error(err)
					}
					want, fails := map[string][]float64{"maintenance app": {1}, "backup app": {31}}, tc.gone && stop == "true"
					if fails {
						delete(want, "backup app")
					}
					if tc.other != 0 {
						want["backup other"] = []float64{tc.other}
						if stop == "false" { // the slot at hour 2 went by without a backup there
							want["backup other"] = []float64{3 + 1.0/6, tc.other}
						}
					}
					work.check(t, want)
					if got, want := eng.read("app"), "/var/lib/docker/volumes/"+tc.reads+"-data/_data"; !fails && !slices.Equal(got, []string{want}) {
						t.Errorf("the backup read %v, want %s", got, want)
					}
					failed := slices.ContainsFunc(sent.notifications(), func(n courier.Notification) bool { return n.Title == "Backup FAILED: app" })
					if failed != fails {
						t.Errorf("a failed backup is told of: %v, want %v: %+v", failed, fails, sent.notifications())
					}
				})
			})
		}
	}
}

// A stop of the daemon ends the wait of a backup for a prune, and of a prune for a
// backup. What waited does not start any more.
func TestRun_StopEndsAWaitForARepository(t *testing.T) {
	for _, first := range []string{"maintenance", "backup"} {
		t.Run(first, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, "0 2 * * *")
				cfg.PruneSchedule, cfg.CheckSchedule, cfg.Concurrency = "0 1 * * *", "@every 900h", 2
				if first == "backup" {
					cfg.Schedule, cfg.PruneSchedule = cfg.PruneSchedule, cfg.Schedule
				}
				work := &spans{start: time.Now(), took: func(string, string) time.Duration { return 3 * time.Hour }}
				stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", optedIn)), Engine: work.engine(),
					Notifier: notifier, Logger: discardLog(), Config: cfg})
				after(3 * time.Hour)
				if err := stop(); err != nil {
					t.Error(err)
				}
				work.check(t, map[string][]float64{first + " app": {1}})
				checkAlerts(t, sent)
			})
		})
	}
}

// TestRun_StopDuringMaintenance stops the daemon while a prune or a check is on
// the third of five repositories, with a channel that never answers. It starts on
// no further one and is gone within the time its alerts get. What the stop cut
// short is no alert. What had failed before it is one, also when the stop came
// before the command ended.
func TestRun_StopDuringMaintenance(t *testing.T) {
	cutShort := func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("signal: terminated: %w", ctx.Err())
	}
	for _, tc := range []struct {
		name   string
		check  bool // or a prune
		first  error
		third  func(context.Context) error
		alerts int
	}{
		{"prune", false, nil, cutShort, 0},
		{"check", true, nil, cutShort, 0},
		{"prune, the first one failed", false, errors.New("no space left on device"), cutShort, 1},
		{"check that reads the data", true, nil, func(ctx context.Context) error {
			if _, limited := ctx.Deadline(); limited {
				return errors.New("the check has a time limit")
			}
			return cutShort(ctx)
		}, 0},
		{"check, the first one failed", true, fmt.Errorf("a pack is gone: %w", engine.ErrCheckErrors), cutShort, 1},
		{"check, with errors found before the stop", true, nil, func(ctx context.Context) error {
			return fmt.Errorf("a pack is gone: %w: %w", engine.ErrCheckErrors, cutShort(ctx))
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				hold := make(chan struct{})
				sent.hold = hold
				cfg := volumeConfig(stateDir, "@every 900h")
				cfg.PruneSchedule, cfg.CheckSchedule = "@every 1h", "@every 900h"
				if tc.check {
					cfg.PruneSchedule, cfg.CheckSchedule = cfg.CheckSchedule, cfg.PruneSchedule
				}
				if tc.name == "check that reads the data" {
					cfg.CheckReadDataSchedule, cfg.CheckSchedule = cfg.CheckSchedule, "@every 900h"
				}
				var containers []runtime.Container
				for _, name := range []string{"one", "two", "three", "four", "five"} {
					containers = append(containers, volumeContainer(name, map[string]string{"ballast.enable": "true"}))
				}
				begun := 0
				eng := &backupEngine{maintain: func(ctx context.Context, _ string) error {
					switch begun++; begun {
					case 1:
						return tc.first
					case 3:
						return tc.third(ctx)
					}
					return ctx.Err()
				}}
				var logs syncBuffer
				stop := startDeps(Deps{Runtime: newScriptedRuntime(containers...), Engine: eng, Notifier: notifier,
					Logger: slog.New(slog.NewTextHandler(&logs, nil)), Config: cfg})
				time.Sleep(time.Hour + time.Second)
				synctest.Wait()

				start := time.Now()
				if err := stop(); err != nil {
					t.Error(err)
				}
				if took := time.Since(start); took > notifyDrain {
					t.Errorf("the daemon took %v to stop, want at most %v", took, notifyDrain)
				}
				if begun != 3 {
					t.Errorf("%d repositories were started on, want 3", begun)
				}
				if n := strings.Count(logs.String(), "before this notification was delivered"); n != tc.alerts {
					t.Errorf("%d alerts were on their way, want %d:\n%s", n, tc.alerts, logs.String())
				}
				close(hold)
				time.Sleep(2 * notifyGiveUp) // the last send ends, so the bubble can
			})
		})
	}
}

// TestRun_BadScheduleFallsBack drives the daemon with each schedule that can be
// wrong. The work it belongs to goes on, on the fallback, and one Error names
// the value and the fallback. A bad verify schedule has no fallback.
func TestRun_BadScheduleFallsBack(t *testing.T) {
	enabled := map[string]string{"ballast.enable": "true"}
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		set     func(*config.Config)
		run     time.Duration
		backups int
		prunes  int
		checks  int
		want    []alert
	}{
		{
			name:   "a mistyped label",
			labels: map[string]string{"ballast.enable": "true", "ballast.schedule": "@dialy"},
			run:    time.Hour, backups: 6,
			want: []alert{{courier.LevelError, []string{"service app", `"@dialy" is not a valid schedule`, `"@every 10m"`}}},
		},
		{
			name:   "a label that matches no date",
			labels: map[string]string{"ballast.enable": "true", "ballast.schedule": "0 3 31 4 *"},
			run:    time.Hour, backups: 6,
			want: []alert{{courier.LevelError, []string{"service app", `"0 3 31 4 *" matches no date`, `"@every 10m"`}}},
		},
		{
			name:   "a global schedule with the quotes left in",
			labels: enabled,
			set:    func(c *config.Config) { c.Schedule = `"@hourly"` },
			run:    25 * time.Hour, backups: 1, prunes: 1,
			want: []alert{{courier.LevelError, []string{`"\"@hourly\"" is not a valid schedule`, `"@daily"`, "BALLAST_SCHEDULE"}}},
		},
		{
			name:   "both the label and the global schedule",
			labels: map[string]string{"ballast.enable": "true", "ballast.schedule": "@dialy"},
			set:    func(c *config.Config) { c.Schedule = "0 0 30 2 *" },
			run:    25 * time.Hour, backups: 1, prunes: 1,
			want: []alert{
				{courier.LevelError, []string{`"0 0 30 2 *" matches no date`, `"@daily"`}},
				{courier.LevelError, []string{"service app", `"@dialy"`, `"@daily"`}},
			},
		},
		{
			name:   "prune",
			labels: enabled,
			set:    func(c *config.Config) { c.Schedule = "@every 900h"; c.PruneSchedule = "weekly" },
			run:    8 * 24 * time.Hour, prunes: 2, // Sundays, from Saturday January 1
			want: []alert{{courier.LevelError, []string{`"weekly" is not a valid schedule`, `"@weekly"`, "BALLAST_PRUNE_SCHEDULE"}}},
		},
		{
			name:   "check",
			labels: enabled,
			set:    func(c *config.Config) { c.Schedule = "@every 900h"; c.CheckSchedule = "monthly" },
			run:    32 * 24 * time.Hour, prunes: 5, checks: 1,
			want: []alert{{courier.LevelError, []string{`"monthly" is not a valid schedule`, `"@monthly"`, "BALLAST_CHECK_SCHEDULE"}}},
		},
		{
			name:   "check that reads the data",
			labels: enabled,
			set:    func(c *config.Config) { c.Schedule = "@every 900h"; c.CheckReadDataSchedule = "daily" },
			run:    32 * 24 * time.Hour, prunes: 5, checks: 1,
			want: []alert{{courier.LevelError, []string{`check_read_data_schedule "daily" is not a valid schedule. No check reads the backed-up data until it is fixed`, "BALLAST_CHECK_READ_DATA_SCHEDULE"}}},
		},
		{
			name: "verify",
			labels: map[string]string{"ballast.enable": "true", "ballast.verify.probe": "true",
				"ballast.verify.schedule": "@nightly"},
			run: time.Hour, backups: 6,
			want: []alert{{courier.LevelError, []string{"service app", `ballast.verify.schedule "@nightly" is not a valid schedule`, "No scheduled verify runs"}}},
		},
		{
			name:   "nothing wrong",
			labels: map[string]string{"ballast.enable": "true", "ballast.schedule": "@every 20m"},
			run:    time.Hour, backups: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				cfg := volumeConfig(stateDir, "@every 10m")
				if tc.set != nil {
					tc.set(cfg)
				}
				rt := runtimetest.New()
				// The second service has no schedule of its own.
				rt.Containers = []runtime.Container{volumeContainer("app", tc.labels), volumeContainer("plain", enabled)}
				eng := &backupEngine{}
				stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				time.Sleep(tc.run + time.Second)
				synctest.Wait()

				if n := eng.count("app"); n != tc.backups {
					t.Errorf("app was backed up %d times, want %d", n, tc.backups)
				}
				// Both services, so two repositories, each time.
				if _, prunes, checks := eng.totals(); prunes != 2*tc.prunes || checks != 2*tc.checks {
					t.Errorf("%d prunes and %d checks, want %d and %d", prunes, checks, 2*tc.prunes, 2*tc.checks)
				}
				checkAlerts(t, sent, tc.want...)
				if err := stop(); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestRun_ScheduledVerifyAlerts runs a scheduled verify through the daemon for
// every way it can end. Anything but a pass is one Error with the result, the
// reason code and the reason, or with what kept it from running.
func TestRun_ScheduledVerifyAlerts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string // over a probe that fails
		eng    *backupEngine
		before func(t *testing.T, rt *scriptedRuntime, stateDir string)
		run    time.Duration
		want   []alert
		never  string // text no notification may hold
		output bool   // never is what the probe printed, so the log may not hold it either
		record string // text the verify record has to hold
	}{
		{
			name: "fail",
			want: []alert{{courier.LevelError, []string{"restore test failed", "app", "fail", "probe_failed", "probe exited 1"}}},
		},
		{
			name: "inconclusive",
			eng:  &backupEngine{snapshots: func() ([]engine.Snapshot, error) { return nil, nil }},
			before: func(t *testing.T, _ *scriptedRuntime, stateDir string) {
				ranBefore(t, stateDir, "app", 0)
			},
			want: []alert{{courier.LevelError, []string{"restore test inconclusive", "app", "snapshot_missing", "no snapshots"}}},
		},
		{
			name: "an engine error with credentials in it",
			eng: &backupEngine{snapshots: func() ([]engine.Snapshot, error) {
				return nil, errors.New(`Fatal: parsing repository location failed: parse "https://backup:hun/ter2@rest.example.invalid:8000/": invalid port ":hun" after host`)
			}},
			want:  []alert{{courier.LevelError, []string{"Scheduled verify of app", "inconclusive", "other", "list snapshots", "URL is not valid", "Percent-encode"}}},
			never: "hun",
		},
		{
			name:   "output that does not match",
			labels: map[string]string{"ballast.verify.probe": "echo ada''@example.invalid", "ballast.verify.expect": "417 rows"},
			want:   []alert{{courier.LevelError, []string{"restore test failed", "app", "fail", "expect_mismatch", "did not match", `"417 rows"`, "The verify record "}}},
			never:  "ada@", output: true, record: "ada@example.invalid",
		},
		{
			name:   "output that does not match, and no record",
			labels: map[string]string{"ballast.verify.probe": "echo ada''@example.invalid", "ballast.verify.expect": "417 rows"},
			before: func(t *testing.T, _ *scriptedRuntime, stateDir string) {
				if err := os.WriteFile(filepath.Join(stateDir, "verifies"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want:  []alert{{courier.LevelError, []string{"app", "expect_mismatch", "record could not be written"}}},
			never: "ada@", output: true,
		},
		{
			name: "a reason longer than a channel takes",
			eng: &backupEngine{snapshots: func() ([]engine.Snapshot, error) {
				return nil, errors.New("start " + strings.Repeat("é", 4000) + " END")
			}},
			want:  []alert{{courier.LevelError, []string{"inconclusive", "start", "cut short"}}},
			never: "END",
		},
		{
			name:   "its own timeout",
			labels: map[string]string{"ballast.verify.timeout": "5m"},
			eng:    &backupEngine{restore: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
			run:    10 * time.Minute,
			want:   []alert{{courier.LevelError, []string{"inconclusive", "restore_timeout", "deadline exceeded"}}},
		},
		{
			name: "no container to look at",
			before: func(t *testing.T, rt *scriptedRuntime, _ string) {
				rt.inspect = func(string) error { return errors.New("engine is away") }
			},
			want: []alert{{courier.LevelError, []string{"did not run", "app", "engine is away"}}},
		},
		{
			name:   "no repository to read",
			labels: map[string]string{"ballast.repo": "gone"},
			want:   []alert{{courier.LevelError, []string{"did not run", "app", `unknown destination "gone"`}}},
		},
		{
			name:   "a record that cannot be written",
			labels: map[string]string{"ballast.verify.probe": "true"},
			before: func(t *testing.T, _ *scriptedRuntime, stateDir string) {
				if err := os.WriteFile(filepath.Join(stateDir, "verifies"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: []alert{{courier.LevelError, []string{"app", "pass", "record could not be written", "not a directory"}}},
		},
		{name: "pass", labels: map[string]string{"ballast.verify.probe": "true"}},
		{name: "muted", labels: map[string]string{"ballast.notify.suppress": "true"}},
		{
			name: "the daemon stops in the middle of it",
			eng:  &backupEngine{restore: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				labels := map[string]string{"ballast.enable": "true", "ballast.schedule": "@every 900h",
					"ballast.verify.probe": "exit 1", "ballast.verify.schedule": "@every 1h"}
				maps.Copy(labels, tc.labels)
				rt := newScriptedRuntime(volumeContainer("app", labels))
				if tc.before != nil {
					tc.before(t, rt, stateDir)
				}
				eng := tc.eng
				if eng == nil {
					eng = &backupEngine{}
				}
				var logs syncBuffer
				stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
					Config: volumeConfig(stateDir, "@daily")})
				time.Sleep(time.Hour + time.Second + tc.run)
				synctest.Wait()
				if err := stop(); err != nil {
					t.Error(err)
				}
				checkAlerts(t, sent, tc.want...)
				if tc.never != "" && strings.Contains(fmt.Sprint(sent.notifications()), tc.never) {
					t.Errorf("a notification holds %q: %+v", tc.never, sent.notifications())
				}
				if text := logs.String(); tc.output && (strings.Contains(text, tc.never) || !strings.Contains(text, "expect_mismatch")) {
					t.Errorf("the log has to name the mismatch and not hold %q: %s", tc.never, text)
				}
				records, _ := filepath.Glob(filepath.Join(stateDir, "verifies", "app", "*.json"))
				if (tc.want == nil || tc.record != "") && len(records) != 1 {
					t.Fatalf("%d verify records, want 1: no alert proves nothing if no verify ran", len(records))
				}
				if tc.record != "" {
					if kept, err := os.ReadFile(records[0]); err != nil || strings.Count(string(kept), tc.record) != 2 {
						t.Errorf("the record does not hold %q in its reason and in the probe's output: %s (%v)", tc.record, kept, err)
					}
				}
			})
		})
	}
}

// dumpEngine restores a snapshot of one dump.
type dumpEngine struct{ backupEngine }

func (*dumpEngine) Restore(_ context.Context, req engine.RestoreRequest) error {
	return os.WriteFile(filepath.Join(req.Target, "db.sql"), []byte("dump"), 0o600)
}

// slowRemoval holds the removal of a container until it is told to go on.
type slowRemoval struct {
	*scriptedRuntime
	began, goOn chan struct{}
}

func (r *slowRemoval) RemoveContainer(ctx context.Context, id string, force bool) error {
	close(r.began)
	<-r.goOn
	return r.scriptedRuntime.RemoveContainer(ctx, id, force)
}

// TestRun_StopDuringTheTeardown stops the daemon after a scheduled verify has
// its verdict and before it has cleaned up. The stop did not make the verdict, so
// a verdict that is bad is still an Error. A channel that never answers does not
// hold up the stop for longer than the alerts get, and the log then has the Error.
func TestRun_StopDuringTheTeardown(t *testing.T) {
	for name, tc := range map[string]struct {
		exit  int
		hangs bool // the channel
		want  []alert
	}{
		"fail":                                {exit: 1, want: []alert{{courier.LevelError, []string{"restore test failed", "app", "probe_failed", "probe exited 1"}}}},
		"pass":                                {},
		"fail, and the channel never answers": {exit: 1, hangs: true},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				rt := &slowRemoval{scriptedRuntime: newScriptedRuntime(volumeContainer("app", map[string]string{
					"ballast.enable": "true", "ballast.schedule": "@every 900h", "ballast.verify.schedule": "@every 1h",
					"ballast.verify.mode": "stream-restore", "ballast.verify.restore": "import", "ballast.verify.probe": "count"})),
					began: make(chan struct{}), goOn: make(chan struct{})}
				rt.ExecResults = []runtimetest.ExecResult{{Match: "count", Exit: tc.exit}}
				hold := make(chan struct{})
				if tc.hangs {
					sent.hold = hold
				}
				var logs syncBuffer
				stop := startDeps(Deps{Runtime: rt, Engine: &dumpEngine{}, Notifier: notifier, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
					Config: volumeConfig(stateDir, "@daily")})
				<-rt.began
				start := time.Now()
				stopped := make(chan error)
				go func() { stopped <- stop() }()
				synctest.Wait()
				close(rt.goOn)
				if err := <-stopped; err != nil {
					t.Error(err)
				}
				if took := time.Since(start); took > notifyDrain {
					t.Errorf("the daemon took %v to stop, want at most %v", took, notifyDrain)
				}
				checkAlerts(t, sent, tc.want...)
				if undelivered := strings.Contains(logs.String(), "before this notification was delivered") && strings.Contains(logs.String(), "Scheduled verify of app: fail (probe_failed)"); undelivered != tc.hangs {
					t.Errorf("the log has the alert that did not get out: %v, want %v:\n%s", undelivered, tc.hangs, logs.String())
				}
				close(hold)
				time.Sleep(2 * notifyGiveUp) // the last send ends, so the bubble can
				if records, _ := filepath.Glob(filepath.Join(stateDir, "verifies", "app", "*.json")); len(records) != 1 {
					t.Errorf("%d verify records, want 1", len(records))
				}
			})
		})
	}
}

// TestRun_NoHostIdentity runs the daemon for a day without a host identity. No
// scheduled verify can run then, for want of a record, and one Error says so.
func TestRun_NoHostIdentity(t *testing.T) {
	stateDir := t.TempDir()
	notifier, sent := captureNotifier(t)
	synctest.Test(t, func(t *testing.T) {
		labels := func() map[string]string {
			return map[string]string{"ballast.enable": "true", "ballast.verify.probe": "true", "ballast.verify.schedule": "@every 1h"}
		}
		eng := &backupEngine{}
		ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
		defer cancel()
		if err := run(ctx, Deps{Runtime: newScriptedRuntime(volumeContainer("one", labels()), volumeContainer("two", labels())),
			Engine: eng, Notifier: notifier, Logger: discardLog(), Config: volumeConfig(stateDir, "@every 7h"),
			Clock: time.Now, Version: "test"}); err != nil {
			t.Error(err)
		}
		if n := eng.count("one"); n != 3 {
			t.Errorf("one was backed up %d times, want 3", n)
		}
		checkAlerts(t, sent, alert{courier.LevelError, []string{"no scheduled restore tests", stateDir, "no scheduled verify runs", "Backups go on"}})
	})
}

// TestRun_ConfigWarnings starts the daemon on a config file that ballast does not
// take in full, and on one that is not there. Every backup goes on, and one
// Warning at the start names all that is wrong.
func TestRun_ConfigWarnings(t *testing.T) {
	enabled := map[string]string{"ballast.enable": "true"}
	for _, tc := range []struct {
		name string
		more string // lines of the config file, "-" for no file
		want []alert
	}{
		{name: "nothing wrong"},
		{"unknown keys", "retentions: \"daily=365\"\nenable_execs: true\n",
			[]alert{{courier.LevelWarning, []string{"config", "has started", "ballast.yml", "\"retentions\"", "\"enable_execs\""}}}},
		{"no such file", "-", []alert{{courier.LevelWarning, []string{"config", "ballast.yml does not exist", "no destinations"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ballast.yml")
			if tc.more != "-" {
				if err := os.WriteFile(path, []byte("destinations:\n  local: {url: /repos}\n"+tc.more), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("BALLAST_STATE_DIR", dir)
			t.Setenv("BALLAST_SCHEDULE", "@every 10m")
			t.Setenv("BALLAST_DEFAULT_DESTINATION", "local")
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			// What was in the file that is not there.
			cfg.Destinations = map[string]config.Destination{"local": {URL: "/repos"}}

			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				rt := runtimetest.New()
				rt.Containers = []runtime.Container{volumeContainer("app", enabled), volumeContainer("web", enabled)}
				eng := &backupEngine{}
				var logs syncBuffer
				stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: slog.New(slog.NewJSONHandler(&logs, nil)), Config: cfg})
				time.Sleep(time.Hour + time.Second)
				synctest.Wait()
				if a, w := eng.count("app"), eng.count("web"); a != 6 || w != 6 {
					t.Errorf("app and web were backed up %d and %d times, want 6 each", a, w)
				}
				checkAlerts(t, sent, tc.want...)
				if warned := strings.Contains(logs.String(), `"level":"WARN","msg":"daemon: config: `); warned != (tc.want != nil) {
					t.Errorf("a warning about the config in the log: %v, want %v:\n%s", warned, tc.want != nil, logs.String())
				}
				if err := stop(); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestRun_LabelAlerts starts the daemon over one container for each thing that
// can be wrong with its labels and mounts. Each is told once, at Error when the
// service is not backed up and at Warning when it is.
func TestRun_LabelAlerts(t *testing.T) {
	outside := volumeContainer("app", map[string]string{"ballast.enable": "true"})
	outside.Mounts = append(outside.Mounts, runtime.Mount{Type: runtime.MountBind, Source: "/srv/media", Destination: "/media"})

	for _, tc := range []struct {
		name   string
		c      runtime.Container
		labels map[string]string
		backed bool
		want   []alert
	}{
		{
			name:   "enable is mistyped",
			labels: map[string]string{"ballast.enabled": "true", "ballast.stop": "true"},
			want:   []alert{{courier.LevelError, []string{"container app is not backed up", "ballast.enable is not set", `"enabled"`}}},
		},
		{
			name:   "enable is empty beside an unknown label",
			labels: map[string]string{"tagwright.backup.enable": "", "tagwright.backup.retenton.last": "7"},
			want:   []alert{{courier.LevelError, []string{"container app is not backed up", `"retenton.last"`}}},
		},
		{name: "enable is false beside an unknown label", labels: map[string]string{"ballast.enable": "false", "ballast.enabled": "true"}},
		{name: "known labels without enable", labels: map[string]string{"ballast.repo": "local", "ballast.stream.db.command": "dump"}},
		{name: "no ballast label", labels: map[string]string{"backup.enable": "true"}},
		{
			name:   "a value that does not parse",
			labels: map[string]string{"ballast.enable": "true", "ballast.stop": "sometimes"},
			want:   []alert{{courier.LevelError, []string{"container app is not backed up", `"stop"`, `"sometimes"`}}},
		},
		{
			name: "a mount outside host_roots", c: outside, backed: true,
			want: []alert{{courier.LevelWarning, []string{"app is backed up", "/media", "/srv/media", "skipped"}}},
		},
		{
			name:   "a volumes token that matches nothing",
			labels: map[string]string{"ballast.enable": "true", "ballast.volumes": "app-data,app-dta"}, backed: true,
			want: []alert{{courier.LevelWarning, []string{"app is backed up", `"app-dta"`, "matches no eligible mount"}}},
		},
		{
			name:   "an unknown label",
			labels: map[string]string{"ballast.enable": "true", "ballast.retenton.last": "7"}, backed: true,
			want: []alert{{courier.LevelWarning, []string{"service app", `"retenton.last"`, "still being backed up"}}},
		},
		{
			name:   "a negative retention value",
			labels: map[string]string{"ballast.enable": "true", "ballast.retention.last": "3", "ballast.retention.daily": "-1"}, backed: true,
			want: []alert{{courier.LevelError, []string{"service app is backed up", "no old snapshots", `ballast.retention.daily is "-1"`}}},
		},
		{
			name: "one file name on two streams",
			labels: map[string]string{"ballast.enable": "true", "ballast.stream.db.command": "dump", "ballast.stream.db.filename": "dump.sql",
				"ballast.stream.wiki.command": "dump", "ballast.stream.wiki.filename": "dump.sql"}, backed: true,
			want: []alert{{courier.LevelError, []string{"service app is backed up", "no old snapshots", `"db" and "wiki"`, "copy the dumps you still need", "ballast.stream.wiki.filename"}}},
		},
		{name: "nothing wrong", labels: map[string]string{"ballast.enable": "true"}, backed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				if tc.c.ID == "" {
					tc.c = volumeContainer("app", tc.labels)
				}
				rt := newScriptedRuntime(tc.c)
				eng := &backupEngine{}
				cfg := volumeConfig(stateDir, "@every 1m")
				cfg.EnableExec = true
				stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg})
				time.Sleep(time.Minute + time.Second)
				synctest.Wait()
				if got := eng.count("app") > 0; got != tc.backed {
					t.Errorf("backed up: %v, want %v", got, tc.backed)
				}
				if err := stop(); err != nil {
					t.Error(err)
				}
				checkAlerts(t, sent, tc.want...)
			})
		})
	}
}

// TestRun_ScheduleWithNoNextRun lets a schedule run dry: the February 29 after
// the one in 2096 is in 2104, further ahead than cron looks. The scheduler drops
// the job, and somebody has to hear of it.
func TestRun_ScheduleWithNoNextRun(t *testing.T) {
	stateDir := t.TempDir()
	notifier, sent := captureNotifier(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		rt := newScriptedRuntime(volumeContainer("app", map[string]string{
			"ballast.enable": "true", "ballast.schedule": "0 0 29 2 *"}))
		eng := &backupEngine{}
		stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(),
			Config: volumeConfig(stateDir, "@daily"),
			Clock: func() time.Time {
				return time.Date(2096, 2, 28, 12, 0, 0, 0, time.UTC).Add(time.Since(start))
			}})
		time.Sleep(11 * time.Hour)
		synctest.Wait()
		checkAlerts(t, sent)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if n := eng.count("app"); n != 1 {
			t.Errorf("app was backed up %d times, want the one on February 29", n)
		}
		checkAlerts(t, sent, alert{courier.LevelError, []string{"scheduled backup of app no longer runs", `"0 0 29 2 *"`}})
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
}

// TestRun_SlowChannelDoesNotHoldTheWatch has a channel that does not answer. The
// daemon still starts, and still backs up a container that starts later.
func TestRun_SlowChannelDoesNotHoldTheWatch(t *testing.T) {
	stateDir := t.TempDir()
	notifier, sent := captureNotifier(t)
	synctest.Test(t, func(t *testing.T) {
		sent.hold = make(chan struct{})
		typo := map[string]string{"ballast.enable": "true", "ballast.stop": "sometimes"}
		rt := newScriptedRuntime(volumeContainer("one", typo), volumeContainer("two", typo))
		eng := &backupEngine{}
		stop := startDeps(Deps{Runtime: rt, Engine: eng, Notifier: notifier, Logger: discardLog(),
			Config: volumeConfig(stateDir, "@every 5s")})
		time.Sleep(time.Second)
		rt.start(volumeContainer("three", typo))
		rt.start(volumeContainer("app", map[string]string{"ballast.enable": "true"}))
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if eng.count("app") == 0 {
			t.Error("a notification that was not delivered yet kept a new container from its backup")
		}
		close(sent.hold)
		synctest.Wait()
		checkAlerts(t, sent, alert{courier.LevelError, []string{"container one"}},
			alert{courier.LevelError, []string{"container two"}}, alert{courier.LevelError, []string{"container three"}})
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
}

// TestRun_StopWithAlertsStillQueued stops the daemon before its alerts are out.
// It delivers what it can in a few seconds, and logs the rest.
func TestRun_StopWithAlertsStillQueued(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frees time.Duration // after the stop, 0 for never
		sent  int
	}{
		{"the channel answers in time", 5 * time.Second, 2},
		{"the channel never answers", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			notifier, sent := captureNotifier(t)
			synctest.Test(t, func(t *testing.T) {
				hold := make(chan struct{})
				sent.hold = hold
				typo := map[string]string{"ballast.enable": "true", "ballast.stop": "sometimes"}
				var logs syncBuffer
				stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("one", typo), volumeContainer("two", typo)),
					Engine: &backupEngine{}, Notifier: notifier, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
					Config: volumeConfig(stateDir, "@daily")})
				synctest.Wait()

				stopped := make(chan error, 1)
				go func() { stopped <- stop() }()
				release := time.AfterFunc(max(tc.frees, time.Nanosecond), func() { close(hold) })
				if tc.frees == 0 {
					release.Stop()
				}
				select {
				case err := <-stopped:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(20 * time.Second):
					t.Error("the daemon does not stop while a channel does not answer")
					close(hold)
					<-stopped
				}
				if n := len(sent.alerts()); n != tc.sent {
					t.Errorf("%d alerts delivered, want %d", n, tc.sent)
				}
				undelivered := strings.Count(logs.String(), "before this notification was delivered")
				if undelivered != 2-tc.sent {
					t.Errorf("the log names %d undelivered alerts, want %d:\n%s", undelivered, 2-tc.sent, logs.String())
				}
				time.Sleep(2 * notifyGiveUp) // the last send gives up, so the bubble can end
			})
		})
	}
}

// notifyGiveUp is the longest one send may take.
const notifyGiveUp = 30 * time.Second
