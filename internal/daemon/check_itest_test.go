// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
