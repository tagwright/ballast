// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"os"
	"strings"
	"testing"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/core/runtime"
)

// TestDiscoverDefaultHostRootsResolvesNamedVolume proves the "add one label
// and it starts getting backed up" promise: with an otherwise-empty config
// (no config file, no host_roots set), a named volume mounted the standard
// Docker way still resolves to a backupable path, because config.Load seeds
// HostRoots with the standard Docker volumes root by default.
func TestDiscoverDefaultHostRootsResolvesNamedVolume(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load(\"\"): %v", err)
	}

	c := runtime.Container{
		ID:     "c1",
		Name:   "silverbullet",
		Labels: map[string]string{"ballast.enable": "true"},
		Mounts: []runtime.Mount{
			{
				Type:        runtime.MountVolume,
				Name:        "sb-data",
				Source:      "/var/lib/docker/volumes/sb-data/_data",
				Destination: "/space",
			},
		},
	}

	spec, warnings, err := Discover(c, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("Discover: unexpected warnings: %v", warnings)
	}
	if spec == nil {
		t.Fatal("Discover: spec is nil, want an enabled service's spec")
	}

	want := "/var/lib/docker/volumes/sb-data/_data"
	if len(spec.Paths) != 1 || spec.Paths[0] != want {
		t.Fatalf("spec.Paths = %v, want [%q]", spec.Paths, want)
	}
}

// TestDiscoverUserHostRootsMergeWithDefault proves a user's host_roots entry
// (set via a config file, exercised here through config.Load reading a temp
// YAML file) merges with, rather than replaces, the standard Docker volumes
// root config.Load seeds automatically: a bind-mount root the user adds
// resolves alongside a named volume with no host_roots entry of its own.
func TestDiscoverUserHostRootsMergeWithDefault(t *testing.T) {
	path := writeTempConfig(t, "host_roots:\n  /srv/binds: /srv/binds\n")

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load(%q): %v", path, err)
	}

	c := runtime.Container{
		ID:     "c2",
		Name:   "app",
		Labels: map[string]string{"ballast.enable": "true"},
		Mounts: []runtime.Mount{
			{
				Type:        runtime.MountVolume,
				Name:        "app-data",
				Source:      "/var/lib/docker/volumes/app-data/_data",
				Destination: "/data",
			},
			{
				Type:        runtime.MountBind,
				Source:      "/srv/binds/app-config",
				Destination: "/config",
			},
		},
	}

	spec, warnings, err := Discover(c, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("Discover: unexpected warnings: %v", warnings)
	}

	got := map[string]bool{}
	for _, p := range spec.Paths {
		got[p] = true
	}
	for _, want := range []string{
		"/var/lib/docker/volumes/app-data/_data",
		"/srv/binds/app-config",
	} {
		if !got[want] {
			t.Errorf("spec.Paths = %v, want to contain %q", spec.Paths, want)
		}
	}
}

// writeTempConfig writes contents to a ballast.yml under t.TempDir and
// returns its path.
func writeTempConfig(t *testing.T, contents string) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/ballast.yml"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

// TestDiscoverVolumesTokenMatchingNothingWarns: a ballast.volumes token that
// selects no mount silently produced zero paths. It must warn, naming the
// container and the token.
func TestDiscoverVolumesTokenMatchingNothingWarns(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	c := runtime.Container{
		ID:     "c1",
		Name:   "app",
		Labels: map[string]string{"ballast.enable": "true", "ballast.volumes": "dta,/nope"},
		Mounts: []runtime.Mount{{
			Type: runtime.MountVolume, Name: "data",
			Source: "/var/lib/docker/volumes/data/_data", Destination: "/data",
		}},
	}
	spec, warnings, _ := Discover(c, cfg)
	if spec == nil || len(spec.Paths) != 0 {
		t.Fatalf("want a spec with no paths, got %+v", spec)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"app", `"dta"`, `"/nope"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, `"data"`) {
		t.Errorf("warned about a token that matched: %q", joined)
	}
}

// TestDiscoverRejectsUnsafePathLabels: ballast.name and ballast.password-secret
// are single names and ballast.repo.path is a sub-path. Each is joined into a
// filesystem path or repository URL, so a ".." segment (or a "/" in a single
// name) is rejected at discovery.
func TestDiscoverRejectsUnsafePathLabels(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cases := []struct {
		label, value string
		reject       bool
	}{
		{"ballast.name", "../../etc", true},
		{"ballast.name", "a/b", true},
		{"ballast.name", "..", true},
		{"ballast.name", "photos-db", false},
		{"ballast.repo.path", "../other", true},
		{"ballast.repo.path", "a/../../b", true},
		{"ballast.repo.path", "team/photos", false},
		{"ballast.password-secret", "../../etc/passwd", true},
		{"ballast.password-secret", "a/b", true},
		{"ballast.password-secret", "photos-pw", false},
	}
	for _, tc := range cases {
		c := runtime.Container{ID: "c1", Name: "app", Labels: map[string]string{"ballast.enable": "true", tc.label: tc.value}}
		_, _, err := Discover(c, cfg)
		if tc.reject && err == nil {
			t.Errorf("%s=%q accepted, want rejected", tc.label, tc.value)
		}
		if !tc.reject && err != nil {
			t.Errorf("%s=%q rejected: %v", tc.label, tc.value, err)
		}
	}
}

// TestDiscoverRootHostRoot mounts the whole host, the way host_roots says it.
func TestDiscoverRootHostRoot(t *testing.T) {
	hostRoots := map[string]string{"/": "/host", "/srv/binds": "/binds"}
	for source, want := range map[string]string{
		"/srv/x":       "/host/srv/x",
		"/":            "/host",
		"/srv/binds/x": "/binds/x", // the longest prefix still wins
		"/srv/bindsx":  "/host/srv/bindsx",
	} {
		c := runtime.Container{
			ID: "c1", Name: "app",
			Labels: map[string]string{"ballast.enable": "true"},
			Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: source, Destination: "/data"}},
		}
		spec, warnings, err := Discover(c, &config.Config{HostRoots: hostRoots})
		if err != nil || len(warnings) != 0 {
			t.Errorf("%s: error %v and warnings %q, want none", source, err, warnings)
			continue
		}
		if len(spec.Paths) != 1 || spec.Paths[0] != want {
			t.Errorf("%s is backed up as %v, want %s", source, spec.Paths, want)
		}
	}
}

// TestDiscoverConfiguredRootBeatsBuiltIn sets the Docker volumes root in
// host_roots with a trailing slash. It is the same root as the built-in one, and
// the configured entry is used, every time.
func TestDiscoverConfiguredRootBeatsBuiltIn(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"/var/lib/docker/volumes/=/mnt/volumes", "/mnt/volumes/db/_data"},
		{"/var/lib/docker/volumes=/mnt/volumes", "/mnt/volumes/db/_data"},
		{"/var/lib/docker/volumes/=/slash,/var/lib/docker/volumes=/plain,/var/lib/docker//volumes=/double", "/plain/db/_data"},
		{"/srv=/host/srv", "/var/lib/docker/volumes/db/_data"},
	} {
		t.Setenv("BALLAST_HOST_ROOTS", tc.env)
		got := map[string]int{}
		for range 200 {
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			spec, _, err := Discover(runtime.Container{
				ID: "c1", Name: "db",
				Labels: map[string]string{"ballast.enable": "true"},
				Mounts: []runtime.Mount{{Type: runtime.MountVolume, Name: "db", Source: "/var/lib/docker/volumes/db/_data", Destination: "/data"}},
			}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got[strings.Join(spec.Paths, " ")]++
		}
		if got[tc.want] != 200 {
			t.Errorf("BALLAST_HOST_ROOTS=%s: 200 lookups gave %v, want %s each time", tc.env, got, tc.want)
		}
	}
}
