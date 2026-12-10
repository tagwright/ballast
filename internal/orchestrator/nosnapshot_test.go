// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/tagwright/core/runtime/runtimetest"
	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
)

type captureBackend struct {
	mu   sync.Mutex
	sent []courier.Notification
}

func (c *captureBackend) Name() string { return "orch-capture" }
func (c *captureBackend) Send(_ context.Context, n courier.Notification) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, n)
	return nil
}

var (
	captureMu  sync.Mutex
	captureMap = map[string]*captureBackend{}
)

func init() {
	courier.RegisterBackend("orch-capture", func(settings map[string]string, _ courier.SecretResolver) (courier.Backend, error) {
		captureMu.Lock()
		defer captureMu.Unlock()
		return captureMap[settings["id"]], nil
	})
}

func captureNotifier(t *testing.T) (*courier.Beacon, *captureBackend) {
	t.Helper()
	c := &captureBackend{}
	captureMu.Lock()
	captureMap[t.Name()] = c
	captureMu.Unlock()
	b, err := courier.New(courier.Config{Channels: []courier.ChannelConfig{{
		Type: "orch-capture", MinLevel: courier.LevelInfo, Settings: map[string]string{"id": t.Name()},
	}}}, nil)
	if err != nil {
		t.Fatalf("courier.New: %v", err)
	}
	return b, c
}

// TestRunBackup_NoPathsNoStreamsIsAFailure: a service with nothing to back up
// produced no snapshot. The run must return an error and notify at error
// level, in agreement with the run record (exit 1), not report "Backup OK".
func TestRunBackup_NoPathsNoStreamsIsAFailure(t *testing.T) {
	notifier, cap := captureNotifier(t)
	d := Deps{
		Runtime:  runtimetest.New(),
		Engine:   okEngine{},
		Config:   &config.Config{Runtime: "docker", Retention: "daily=7", Destinations: map[string]config.Destination{"local": {URL: "/repos"}}},
		Resolver: noopResolver,
		Notifier: notifier,
	}
	spec := &discovery.BackupSpec{Service: "empty", ContainerID: "c1", Destination: "local"}

	err := RunBackup(context.Background(), spec, d)
	if err == nil {
		t.Fatal("RunBackup returned nil for a run that produced no snapshot")
	}
	if !strings.Contains(err.Error(), "no snapshot") {
		t.Fatalf("error does not name the missing snapshot: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.sent) != 1 {
		t.Fatalf("want 1 notification, got %d", len(cap.sent))
	}
	if n := cap.sent[0]; n.Level != courier.LevelError || !strings.HasPrefix(n.Title, "Backup FAILED") {
		t.Fatalf("notification = level %v title %q, want error-level Backup FAILED", n.Level, n.Title)
	}
}

// TestRunBackup_WithPathsStillSucceeds guards the fix against over-firing.
func TestRunBackup_WithPathsStillSucceeds(t *testing.T) {
	d := Deps{
		Runtime:  runtimetest.New(),
		Engine:   okEngine{},
		Config:   &config.Config{Runtime: "docker", Retention: "daily=7", Destinations: map[string]config.Destination{"local": {URL: "/repos"}}},
		Resolver: noopResolver,
	}
	spec := &discovery.BackupSpec{Service: "full", ContainerID: "c1", Destination: "local", Paths: []string{"/data"}}
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
}
