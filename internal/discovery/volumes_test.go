// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// resolveOwnHost is a host whose /srv ballast sees under dir/srv, with a link at
// /srv/app that leads to a path inside ballast and to no host_roots entry. The
// folders of ballast's own are beside it.
type resolveOwnHost struct {
	t     *testing.T
	dir   string // where ballast sees everything, with its links resolved
	roots map[string]string
}

func newResolveOwnHost(t *testing.T) *resolveOwnHost {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &resolveOwnHost{t: t, dir: dir, roots: map[string]string{"/srv": filepath.Join(dir, "srv")}}
	for _, d := range []string{"srv/other", "own/secrets/sub", "own/state", "own/conf", "own/x", "repos", "data", "database", "img/etc", "vol/x", "my vol/x"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h *resolveOwnHost) path(p ...string) string {
	return filepath.Join(append([]string{h.dir}, p...)...)
}

// link puts a link at name, below the dir, that says to.
func (h *resolveOwnHost) link(name, to string) {
	h.t.Helper()
	if err := os.Symlink(to, h.path(name)); err != nil {
		h.t.Fatal(err)
	}
}

// resolve is ResolveLinks for the service that has /srv/app and /srv/other.
func (h *resolveOwnHost) resolve(own Own) (*BackupSpec, error) {
	spec := &BackupSpec{
		Sources: []string{"/srv/app", "/srv/other"},
		Paths:   []string{h.path("srv/app"), h.path("srv/other")},
	}
	return ResolveLinks(spec, h.roots, own)
}

// mountTable is a mountinfo with the mounts of the points, in that order, each
// in the form a kernel writes it.
func mountTable(points ...string) string {
	var b strings.Builder
	for i, p := range points {
		fmt.Fprintf(&b, "%d 1 0:%d / %s rw,relatime shared:1 - ext4 /dev/sda1 rw\n", 20+i, 20+i, p)
	}
	return b.String()
}

// A link that cannot be followed is left out when it leads to ballast's own, and
// is kept, as before, when it does not.
func TestResolveLinksLeavesOutWhatIsBallastsOwn(t *testing.T) {
	const saved = "Nothing of it was saved"
	for _, tc := range []struct {
		name string
		to   func(h *resolveOwnHost) string // what the link at /srv/app says
		own  func(h *resolveOwnHost) Own
		left bool
	}{
		{name: "to exactly the secrets", to: func(h *resolveOwnHost) string { return h.path("own/secrets") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets")}} }},
		{name: "to a place in the secrets", to: func(h *resolveOwnHost) string { return h.path("own/secrets/sub") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets")}} }},
		{name: "to a folder that holds the secrets", to: func(h *resolveOwnHost) string { return h.path("own") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets")}} }},
		{name: "to the state", to: func(h *resolveOwnHost) string { return h.path("own/state") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets"), h.path("own/state")}} }},
		{name: "to the folder of the config file", to: func(h *resolveOwnHost) string { return h.path("own/conf") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/conf")}} }},
		{name: "to a local destination", to: func(h *resolveOwnHost) string { return h.path("repos") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("repos")}} }},
		{name: "with .. in the link", to: func(h *resolveOwnHost) string { return "../own/x/../secrets" },
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets")}} }, left: true},
		{name: "with .. in the folder", to: func(h *resolveOwnHost) string { return h.path("own/secrets") }, left: true,
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/x/../secrets")}} }},
		{name: "a state folder that is a link", left: true,
			to: func(h *resolveOwnHost) string { h.link("statelink", h.path("own/state")); return h.path("own/state") },
			own: func(h *resolveOwnHost) Own {
				return Own{Dirs: []string{h.path("statelink")}}
			}},
		{name: "through a link in a link", left: true,
			to: func(h *resolveOwnHost) string { h.link("srv/b", h.path("own/secrets")); return h.path("srv/b") },
			own: func(h *resolveOwnHost) Own {
				return Own{Dirs: []string{h.path("own/secrets")}}
			}},
		{name: "a folder that only starts like the secrets", to: func(h *resolveOwnHost) string { return h.path("database") },
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("data")}} }},
		{name: "a folder that only starts like the secrets, the other way", to: func(h *resolveOwnHost) string { return h.path("data") },
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("database")}} }},
		{name: "nobody's own", to: func(h *resolveOwnHost) string { return h.path("data") },
			own: func(h *resolveOwnHost) Own {
				return Own{Dirs: []string{h.path("own/secrets"), h.path("own/state"), "", "relative"}}
			}},
		{name: "to nothing, in the secrets", to: func(h *resolveOwnHost) string { return h.path("own/secrets/gone") },
			own: func(h *resolveOwnHost) Own { return Own{Dirs: []string{h.path("own/secrets")}} }},
		{name: "the zero Own", to: func(h *resolveOwnHost) string { return h.path("own/secrets") }, own: func(h *resolveOwnHost) Own { return Own{} }},

		// In a container, what the mount of / covers is ballast's image.
		{name: "to a path of the image", left: true, to: func(h *resolveOwnHost) string { return h.path("img/etc") },
			own: func(h *resolveOwnHost) Own { return Own{InContainer: true, MountInfo: mountTable("/")} }},
		{name: "to a path of the image, not in a container", to: func(h *resolveOwnHost) string { return h.path("img/etc") },
			own: func(h *resolveOwnHost) Own { return Own{MountInfo: mountTable("/")} }},
		{name: "to a path of the image, and no table", to: func(h *resolveOwnHost) string { return h.path("img/etc") },
			own: func(h *resolveOwnHost) Own { return Own{InContainer: true} }},
		{name: "to a path of the image, and a table that is no table", to: func(h *resolveOwnHost) string { return h.path("img/etc") },
			own: func(h *resolveOwnHost) Own { return Own{InContainer: true, MountInfo: "nonsense\n\n1 2 3\n"} }},
		{name: "to a folder that is mounted at the same path", to: func(h *resolveOwnHost) string { return h.path("vol/x") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", h.path("vol"))}
			}},
		{name: "to a mount point itself", to: func(h *resolveOwnHost) string { return h.path("vol") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", h.path("vol"))}
			}},
		{name: "to a mount with a space in its name", to: func(h *resolveOwnHost) string { return h.path("my vol/x") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", strings.ReplaceAll(h.path("my vol"), " ", `\040`))}
			}},
		{name: "to a mount, stacked on one path", to: func(h *resolveOwnHost) string { return h.path("vol/x") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", h.path("vol"), h.path("vol"))}
			}},
		{name: "to the image, with a mount stacked on /", left: true, to: func(h *resolveOwnHost) string { return h.path("img/etc") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", "/", h.path("vol"))}
			}},
		{name: "to a folder beside a mount with the same start", left: true, to: func(h *resolveOwnHost) string { return h.path("database") },
			own: func(h *resolveOwnHost) Own { return Own{InContainer: true, MountInfo: mountTable("/", h.path("data"))} }},
		{name: "to a mount, and the secrets in it", left: true, to: func(h *resolveOwnHost) string { return h.path("vol/x") },
			own: func(h *resolveOwnHost) Own {
				return Own{InContainer: true, MountInfo: mountTable("/", h.path("vol")), Dirs: []string{h.path("vol")}}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newResolveOwnHost(t)
			h.link("srv/app", tc.to(h))
			spec, err := h.resolve(tc.own(h))
			if err == nil || !strings.Contains(err.Error(), "/srv/app") {
				t.Fatalf("ResolveLinks error = %v, want the link named", err)
			}
			if got := strings.Contains(err.Error(), saved); got != tc.left {
				t.Errorf("error = %q, says nothing was saved: %v, want %v", err, got, tc.left)
			}
			wantPaths, wantSources := []string{h.path("srv/app"), h.path("srv/other")}, []string{"/srv/app", "/srv/other"}
			if tc.left {
				wantPaths, wantSources = wantPaths[1:], wantSources[1:]
			}
			if !reflect.DeepEqual(spec.Paths, wantPaths) || !reflect.DeepEqual(spec.Sources, wantSources) {
				t.Errorf("paths = %v and sources = %v, want %v and %v", spec.Paths, spec.Sources, wantPaths, wantSources)
			}
		})
	}
}

// A path that leads to the data is never left out, whatever is in it and whatever
// ballast holds as its own. Nor does a caller that asks for nothing to be left out
// lose a path.
func TestResolveLinksLeavesOutNothingThatResolves(t *testing.T) {
	h := newResolveOwnHost(t)
	h.link("srv/app", "other")
	own := Own{InContainer: true, MountInfo: mountTable("/"), Dirs: []string{h.path("srv"), h.path("srv/other"), h.path("own/secrets"), "/"}}
	spec, err := h.resolve(own)
	if err != nil {
		t.Fatalf("ResolveLinks = %v, want none", err)
	}
	if want := []string{h.path("srv/other"), h.path("srv/other")}; !reflect.DeepEqual(spec.Paths, want) {
		t.Errorf("paths = %v, want the data of the link, and the other path", spec.Paths)
	}

	// The same service with a link that fails: the zero Own keeps both paths, and
	// the order.
	h2 := newResolveOwnHost(t)
	h2.link("srv/app", h2.path("own/secrets"))
	spec, err = h2.resolve(Own{})
	if err == nil || strings.Contains(err.Error(), "Nothing of it was saved") {
		t.Errorf("error = %v, want the link, and no word of what was left out", err)
	}
	if want := []string{h2.path("srv/app"), h2.path("srv/other")}; !reflect.DeepEqual(spec.Paths, want) || len(spec.Sources) != 2 {
		t.Errorf("paths = %v, want %v", spec.Paths, want)
	}
}

// inImage reads the mount that covers a path as mountinfo writes it.
func TestOwnInImage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		table string
		path  string
		want  bool
	}{
		{"the root covers it", mountTable("/"), "/etc/x", true},
		{"a mount of its own", mountTable("/", "/mnt/data"), "/mnt/data/x", false},
		{"a mount of its own, the path is the mount", mountTable("/", "/mnt/data"), "/mnt/data", false},
		{"a path beside a mount that starts the same", mountTable("/", "/mnt/data"), "/mnt/database/x", true},
		{"a space in the mount point", mountTable("/", `/mnt/my\040data`), "/mnt/my data/x", false},
		{"a tab, a newline and a backslash in the mount point", mountTable("/", `/m\011\012\134x`), "/m\t\n\\x/y", false},
		{"a stack on one point", mountTable("/", "/mnt/data", "/mnt/data"), "/mnt/data/x", false},
		{"a mount below a mount", mountTable("/", "/mnt", "/mnt/data"), "/mnt/data/x", false},
		{"a mount below a mount, the path in the upper", mountTable("/", "/mnt", "/mnt/data"), "/mnt/other", false},
		{"proc", mountTable("/", "/proc"), "/proc/1/environ", true},
		{"sys", mountTable("/", "/mnt", "/sys"), "/sys/kernel", true},
		{"dev", mountTable("/", "/dev"), "/dev/null", true},
		{"a mount below dev", mountTable("/", "/dev", "/dev/shm"), "/dev/shm/x", true},
		{"a folder that starts like proc", mountTable("/", "/proc", "/procs"), "/procs/x", false},
		{"no table", "", "/etc/x", false},
		{"no root in it", mountTable("/mnt/data"), "/etc/x", false},
		{"a line too short", "1 2 3 4\n", "/etc/x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Own{InContainer: true, MountInfo: tc.table}).inImage(tc.path); got != tc.want {
				t.Errorf("inImage(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
