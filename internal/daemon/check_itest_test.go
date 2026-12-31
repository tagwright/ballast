// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/record"
)

// The daemon with real restic and two repositories, one of them with a wrong byte
// in a pack. The check of the structure passes on both. The one that reads the data
// finds the byte and sends an alert. It needs restic and no Docker socket, see
// run-restic.sh.
func TestRealResticScheduledChecks(t *testing.T) {
	enabled := map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw"}
	for _, tc := range []struct {
		name, method, damaged string
		set                   func(*config.Config)
	}{
		{"structure", record.CheckMethodMetadata, "pass", func(c *config.Config) { c.CheckSchedule = "@every 1s" }},
		{"data", record.CheckMethodReadData, "fail", func(c *config.Config) { c.CheckReadDataSchedule = "@every 1s" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, stateDir := t.TempDir(), t.TempDir()
			t.Setenv("RESTIC_CACHE_DIR", filepath.Join(dir, "cache"))
			eng := engine.NewRestic("")
			data := filepath.Join(dir, "data")
			// Random, so that it stays the largest pack once restic has compressed it.
			random := make([]byte, 1<<20)
			_, _ = rand.Read(random)
			if err := os.WriteFile(data, random, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, service := range []string{"good", "damaged"} {
				repo := engine.Repo{URL: filepath.Join(dir, "repos", service), Password: func() (string, error) { return "synthetic", nil }}
				if err := eng.EnsureRepo(context.Background(), repo); err != nil {
					t.Fatal(err)
				}
				if _, err := eng.Backup(context.Background(), engine.BackupRequest{Repo: repo, Host: service, Paths: []string{data}}); err != nil {
					t.Fatal(err)
				}
			}
			packs, _ := filepath.Glob(filepath.Join(dir, "repos/damaged/data/*/*"))
			// The plain check does read the packs with folders in them, and those are small.
			var pack string
			var body []byte
			for _, file := range packs {
				if b, err := os.ReadFile(file); err != nil {
					t.Fatal(err)
				} else if len(b) > len(body) {
					pack, body = file, b
				}
			}
			if len(body) < len(random) {
				t.Fatalf("no pack of %d holds the data", len(packs))
			}
			body[len(body)/2] ^= 0xff
			if err := os.Chmod(pack, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pack, body, 0o600); err != nil {
				t.Fatal(err)
			}

			notifier, sent := captureNotifier(t)
			cfg := volumeConfig(stateDir, "@every 900h")
			cfg.Destinations = map[string]config.Destination{"local": {URL: filepath.Join(dir, "repos")}}
			cfg.PruneSchedule, cfg.CheckSchedule = "@every 900h", "@every 900h"
			tc.set(cfg)
			stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("good", enabled), volumeContainer("damaged", enabled)),
				Engine: eng, Notifier: notifier, Logger: discardLog(), Config: cfg, Resolver: func(string) (string, error) { return "synthetic", nil }})
			first := map[string]record.Check{}
			waitUntil(t, time.Minute, func() bool {
				for _, service := range []string{"good", "damaged"} {
					files, _ := filepath.Glob(filepath.Join(stateDir, "checks", service, "*.json"))
					var c record.Check
					if len(files) > 0 {
						if body, err := os.ReadFile(files[0]); err == nil && json.Unmarshal(body, &c) == nil {
							first[service] = c
						}
					}
				}
				return len(first) == 2 && (tc.damaged == "pass" || len(sent.alerts()) > 0)
			}, "no record of a check for each repository, or no alert")
			if err := stop(); err != nil {
				t.Error(err)
			}

			for service, want := range map[string]string{"good": "pass", "damaged": tc.damaged} {
				if c := first[service]; c.Result != want || c.Method != tc.method || c.RepoID != "local:"+service {
					t.Errorf("record of %s: %s with method %s of %s, want %s with %s", service, c.Result, c.Method, c.RepoID, want, tc.method)
				}
			}
			if tc.damaged == "pass" {
				checkAlerts(t, sent)
			} else if n := sent.alerts()[0]; n.Level != courier.LevelError || n.Title != "Ballast: integrity check failed" ||
				!strings.HasPrefix(n.Body, "Scheduled check of damaged: fail (check_errors): restic reported errors: ") {
				t.Errorf("alert %+v, want an Error for the damaged repository", n)
			}
		})
	}
}

// onBackup calls around with each backup of a real engine.
type onBackup struct {
	engine.Engine
	around func(backup func())
}

func (e onBackup) Backup(ctx context.Context, req engine.BackupRequest) (res engine.BackupResult, err error) {
	e.around(func() { res, err = e.Engine.Backup(ctx, req) })
	return res, err
}

// logHook calls f for each line of the log.
type logHook func(line string)

func (f logHook) Write(p []byte) (int, error) { f(string(p)); return len(p), nil }

// A missed backup is made up for in the daytime, when the container is at work. This
// one writes the whole time: it adds to a log, makes new files and replaces others.
// The backup is a good one, the repository is sound, and what lay still in the volume
// comes back as it was.
func TestRealResticCatchUpOfABusyContainer(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	t.Setenv("RESTIC_CACHE_DIR", filepath.Join(dir, "cache"))
	volume := filepath.Join(dir, "volumes", "app-data", "_data")
	if err := os.MkdirAll(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	still := map[string][]byte{}
	for i := range 64 {
		body := make([]byte, 1<<20)
		_, _ = rand.Read(body)
		name := fmt.Sprintf("still-%02d", i)
		still[name] = body
		if err := os.WriteFile(filepath.Join(volume, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var writes atomic.Int64
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		log, err := os.OpenFile(filepath.Join(volume, "app.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer log.Close()
		for n := 0; ; n++ {
			select {
			case <-quit:
				return
			default:
			}
			line := []byte(fmt.Sprintf("line %d\n", n))
			next := filepath.Join(dir, "next")
			_, err := log.Write(line)
			err = errors.Join(err, os.WriteFile(next, line, 0o600), os.Rename(next, filepath.Join(volume, fmt.Sprintf("replaced-%d", n%8))))
			if n%50 == 0 {
				err = errors.Join(err, os.WriteFile(filepath.Join(volume, fmt.Sprintf("new-%d", n)), line, 0o600))
			}
			if err != nil {
				t.Error(err)
				return
			}
			writes.Add(1)
		}
	}()
	defer func() { close(quit); <-done }()

	// It failed, or ballast would look for the repository it had made.
	if _, err := record.Write(stateDir, &record.Run{RunID: "last", HostID: "h_0000000000000000", Service: "app", Exit: 1,
		StartedAt: time.Now().Add(-25 * time.Hour).UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	cfg := volumeConfig(stateDir, "@every 24h")
	cfg.HostRoots = map[string]string{"/var/lib/docker/volumes": filepath.Join(dir, "volumes")}
	cfg.Destinations = map[string]config.Destination{"local": {URL: filepath.Join(dir, "repos")}}
	cfg.PruneSchedule, cfg.CheckSchedule = "@every 900h", "@every 900h"
	real := engine.NewRestic("")
	var during atomic.Int64
	eng := onBackup{real, func(backup func()) {
		before := writes.Load()
		backup()
		during.Store(writes.Load() - before)
	}}
	var step atomic.Int64 // the clock goes on by eleven minutes once the backup is known to be missed
	logs := logHook(func(line string) {
		if strings.Contains(line, "a backup was missed, it is made up for") {
			step.Store(int64(11 * time.Minute))
		}
	})
	stop := startDeps(Deps{Runtime: newScriptedRuntime(volumeContainer("app", map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw"})),
		Engine: eng, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Config: cfg,
		Clock:    func() time.Time { return time.Now().Add(time.Duration(step.Load())) },
		Resolver: func(string) (string, error) { return "synthetic", nil }})
	defer func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}()

	var run record.Run
	waitUntil(t, time.Minute, func() bool {
		files, _ := filepath.Glob(filepath.Join(stateDir, "runs", "app", "*.json"))
		for _, file := range files {
			if body, err := os.ReadFile(file); err == nil && filepath.Base(file) != "last.json" && json.Unmarshal(body, &run) == nil {
				return true
			}
		}
		return false
	}, "the missed backup was not made up for")
	if run.Exit != 0 || run.SnapshotID == nil {
		t.Fatalf("the backup failed: %v", *run.Error)
	}
	if during.Load() < 10 {
		t.Fatalf("the container wrote %d times during the backup, which is not busy", during.Load())
	}
	t.Logf("%d writes during the backup", during.Load())
	repo := engine.Repo{URL: filepath.Join(dir, "repos", "app"), Password: func() (string, error) { return "synthetic", nil }}
	if err := real.Check(context.Background(), repo, true); err != nil {
		t.Errorf("the repository is not sound: %v", err)
	}
	back := filepath.Join(dir, "back")
	if err := real.Restore(context.Background(), engine.RestoreRequest{Repo: repo, SnapshotID: *run.SnapshotID, Target: back}); err != nil {
		t.Fatal(err)
	}
	for name, body := range still {
		if got, err := os.ReadFile(filepath.Join(back, volume, name)); err != nil || !bytes.Equal(got, body) {
			t.Errorf("%s did not come back as it was: %v", name, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(back, volume, "app.log")); err != nil || !bytes.HasPrefix(got, []byte("line 0\nline 1\n")) {
		t.Errorf("the log did not come back: %v", err)
	}
}
