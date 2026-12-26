// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"slices"
	"strings"
	"testing"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/core/runtime"
)

// TestDiscoverNamesTheServiceBesideEveryError proves that whatever is wrong with
// the labels, the spec beside the error says which service and container it is
// about, and where its repository is. A command finds the service by that name.
func TestDiscoverNamesTheServiceBesideEveryError(t *testing.T) {
	for label, value := range map[string]string{
		"ballast.enable":              "ja",
		"ballast.retention.daily":     "seven",
		"ballast.exclude-caches":      "maybe",
		"ballast.verify.mode":         "magic",
		"ballast.notify.suppress":     "maybe",
		"ballast.notify.on-success":   "maybe",
		"ballast.stop":                "maybe",
		"ballast.stream.db.timeout":   "soon",
		"ballast.exec.pre":            "date", // the gate for it is off
		"ballast.exec.pre.timeout":    "soon",
		"ballast.exec.post.timeout":   "soon",
		"tagwright.backup.schedule":   "@weekly",
		"tagwright.backup.exclude":    "b",
		"ballast.stream.db.command":   "dump",
		"ballast.repo.path.not.there": "", // enable is missing, and this label is unknown
	} {
		labels := map[string]string{"ballast.enable": "true", "ballast.name": "app", "ballast.schedule": "@daily", "ballast.exclude": "a",
			"ballast.repo": "offsite", "ballast.repo.path": "teams/app", "ballast.password-secret": "app-pw"}
		if value == "" {
			delete(labels, "ballast.enable")
		}
		if hook, ok := strings.CutSuffix(label, ".timeout"); ok {
			labels[hook] = "date"
		}
		labels[label] = value
		spec, _, err := Discover(runtime.Container{ID: "c1", Name: "app-1", Labels: labels}, testConfig())
		if err == nil || spec == nil {
			t.Errorf("%s=%s: spec %v, error %v, want both", label, value, spec, err)
			continue
		}
		got := []string{spec.Service, spec.ContainerID, spec.ContainerName, spec.Destination, spec.RepoPath, spec.PasswordSecret}
		if want := []string{"app", "c1", "app-1", "offsite", "teams/app", "app-pw"}; !slices.Equal(got, want) {
			t.Errorf("%s=%s: the spec beside %q says %q, want %q", label, value, err, got, want)
		}
	}

	spec, _, err := Discover(runtime.Container{ID: "c1", Name: "app-1", Labels: map[string]string{"ballast.enable": "false", "ballast.stop": "maybe"}}, testConfig())
	if spec != nil || err != nil {
		t.Errorf("a container that is not opted in gave spec %v, error %v, want neither", spec, err)
	}
}

// TestDiscoverPrefixConflictReturnsSpecAlongsideError proves a
// ballast.*/tagwright.backup.* prefix conflict (the same suffix set to
// different values under each prefix) is surfaced as a non-nil spec plus a
// non-nil error, not a nil spec: every caller that matches a container by
// BackupSpec.Service before checking the error (internal/cli's deps.go) needs
// a spec with a resolved Service to find this container at all and report the
// real conflict, instead of a misleading "service not found".
func TestDiscoverPrefixConflictReturnsSpecAlongsideError(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load(\"\"): %v", err)
	}

	c := runtime.Container{
		ID:   "c1",
		Name: "conflicted",
		Labels: map[string]string{
			"ballast.enable":        "true",
			"ballast.repo":          "A",
			"tagwright.backup.repo": "B",
		},
	}

	spec, _, err := Discover(c, cfg)
	if err == nil {
		t.Fatal("Discover: expected a conflict error, got nil")
	}
	if spec == nil {
		t.Fatal("Discover: spec is nil, want a best-effort spec alongside the conflict error")
	}
	if spec.Service != "conflicted" {
		t.Errorf("spec.Service = %q, want %q (the container-name fallback)", spec.Service, "conflicted")
	}
	if spec.ContainerID != "c1" {
		t.Errorf("spec.ContainerID = %q, want %q", spec.ContainerID, "c1")
	}
	if spec.Destination != "" {
		t.Errorf("spec.Destination = %q, want none, since neither label counts", spec.Destination)
	}
}

// TestDiscoverGlobalExcludeMergesWithLabel proves config.Config.Exclude (the
// global glob-exclude list, documented as "additive to any per-service
// ballast.exclude labels") actually reaches BackupSpec.Excludes alongside
// the service's own ballast.exclude patterns, rather than being silently
// dropped.
func TestDiscoverGlobalExcludeMergesWithLabel(t *testing.T) {
	path := writeTempConfig(t, "exclude:\n  - \"*.tmp\"\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load(%q): %v", path, err)
	}

	c := runtime.Container{
		ID:   "c1",
		Name: "app",
		Labels: map[string]string{
			"ballast.enable":  "true",
			"ballast.exclude": "*.log",
		},
	}

	spec, _, err := Discover(c, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	got := map[string]bool{}
	for _, p := range spec.Excludes {
		got[p] = true
	}
	if !got["*.tmp"] {
		t.Errorf("spec.Excludes = %v, want to contain the global %q", spec.Excludes, "*.tmp")
	}
	if !got["*.log"] {
		t.Errorf("spec.Excludes = %v, want to contain the per-service %q", spec.Excludes, "*.log")
	}
	if len(spec.Excludes) != 2 {
		t.Errorf("spec.Excludes = %v, want exactly 2 entries", spec.Excludes)
	}
}

// TestDiscoverNoGlobalExcludeKeepsLabelOnly proves an empty global Exclude
// list leaves a service's own ballast.exclude untouched (no accidental nil
// entries or duplication from the merge).
func TestDiscoverNoGlobalExcludeKeepsLabelOnly(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load(\"\"): %v", err)
	}

	c := runtime.Container{
		ID:   "c1",
		Name: "app",
		Labels: map[string]string{
			"ballast.enable":  "true",
			"ballast.exclude": "*.log",
		},
	}

	spec, _, err := Discover(c, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(spec.Excludes) != 1 || spec.Excludes[0] != "*.log" {
		t.Fatalf("spec.Excludes = %v, want [\"*.log\"]", spec.Excludes)
	}
}
