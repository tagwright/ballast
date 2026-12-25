// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tagwright/core/runtime"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/manifest"
)

// These tests back up a service whose mount is, or lies behind, a symlink. The
// engine reads such a mount as the link and not as the data behind it.

// linkedHost is a host's folders as ballast sees them: the host's /srv and
// /mnt/disk are mounted at other places, and nothing else of the host is.
type linkedHost struct {
	t   *testing.T
	dir string // ballast's own side
}

func newLinkedHost(t *testing.T) *linkedHost {
	t.Helper()
	h := &linkedHost{t: t, dir: t.TempDir()}
	h.file("srv/other/kept", "other")
	h.file("disk/photos/a.jpg", "photo")
	return h
}

func (h *linkedHost) path(p string) string { return filepath.Join(h.dir, p) }

func (h *linkedHost) file(p, body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(p), []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// link puts a symlink at p that says target, as the host reads it.
func (h *linkedHost) link(p, target string) {
	h.t.Helper()
	if err := os.Symlink(target, h.path(p)); err != nil {
		h.t.Fatal(err)
	}
}

// run is a service with the host's folder source, and with /srv/other beside
// it.
func (h *linkedHost) run(eng engine.Engine, source string) (*discovery.BackupSpec, Deps) {
	h.t.Helper()
	_, d := labeledRun(h.t, eng, nil)
	d.StateDir = h.path("own/state")
	d.Config.HostRoots = map[string]string{"/srv": h.path("srv"), "/mnt/disk": h.path("disk")}
	labels := map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw", "ballast.verify": "true"}
	spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "app", State: "running", Labels: labels, Mounts: []runtime.Mount{
		{Type: runtime.MountBind, Source: source, Destination: "/data"},
		{Type: runtime.MountBind, Source: "/srv/other", Destination: "/other"},
	}}, d.Config)
	if err != nil {
		h.t.Fatal(err)
	}
	return spec, d
}

func TestSymlinkedMount(t *testing.T) {
	const own = "own/secrets" // a folder of ballast's, which the host does not have
	for _, tc := range []struct {
		name   string
		source string
		set    func(h *linkedHost)
		want   string   // what is backed up, on ballast's side
		failed []string // what the run's error says, nothing for a run that passes
	}{
		{name: "no link", source: "/srv/app", want: "srv/app",
			set: func(h *linkedHost) { h.file("srv/app/f", "x") }},
		{name: "no link, and a link inside", source: "/srv/app", want: "srv/app",
			set: func(h *linkedHost) { h.file("srv/app/f", "x"); h.link("srv/app/l", "/mnt/disk/photos") }},
		{name: "no such folder", source: "/srv/gone", want: "srv/gone"},
		{name: "absolute, to another root", source: "/srv/app", want: "disk/photos",
			set: func(h *linkedHost) { h.link("srv/app", "/mnt/disk/photos") }},
		{name: "relative, in one folder", source: "/srv/app", want: "srv/v2",
			set: func(h *linkedHost) { h.file("srv/v2/f", "x"); h.link("srv/app", "v2") }},
		{name: "relative, to another root", source: "/srv/app", want: "disk/photos",
			set: func(h *linkedHost) { h.link("srv/app", "../mnt/disk/photos") }},
		{name: "to a file", source: "/srv/app.yml", want: "disk/photos/a.jpg",
			set: func(h *linkedHost) { h.link("srv/app.yml", "/mnt/disk/photos/a.jpg") }},
		{name: "a link to a link", source: "/srv/app", want: "disk/photos",
			set: func(h *linkedHost) {
				h.link("srv/app", "b")
				h.link("srv/b", "/mnt/disk/c")
				h.link("disk/c", "photos/.")
			}},
		{name: "through a linked folder", source: "/srv/app", want: "disk/photos",
			set: func(h *linkedHost) { h.link("srv/app", "/srv/all/photos"); h.link("srv/all", "/mnt/disk") }},
		{name: "forty links", source: "/srv/l40", want: "disk/photos",
			set: func(h *linkedHost) { h.chain(40) }},
		{name: "a relative link above the mount works as it did", source: "/srv/current/data", want: "srv/current/data",
			set: func(h *linkedHost) { h.file("srv/v2/data/f", "x"); h.link("srv/current", "v2") }},
		{name: "an absolute link above the mount", source: "/srv/all/photos", want: "disk/photos",
			set: func(h *linkedHost) { h.link("srv/all", "/mnt/disk") }},

		{name: "forty-one links", source: "/srv/l41", want: "srv/l41", failed: []string{"/srv/l41", "40 symlinks"},
			set: func(h *linkedHost) { h.chain(41) }},
		{name: "a loop", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "40 symlinks"},
			set: func(h *linkedHost) { h.link("srv/app", "b"); h.link("srv/b", "app") }},
		{name: "outside host_roots", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "/opt/photos", "host_roots"},
			set: func(h *linkedHost) { h.link("srv/app", "/opt/photos") }},
		{name: "beside a root with the same start", source: "/srv/app", want: "srv/app", failed: []string{"/mnt/disk2/photos", "host_roots"},
			set: func(h *linkedHost) { h.file("disk2/photos/f", "x"); h.link("srv/app", "/mnt/disk2/photos") }},
		{name: "to nothing", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "/mnt/disk/gone", "host_roots"},
			set: func(h *linkedHost) { h.link("srv/app", "/mnt/disk/gone") }},
		{name: "a path of ballast's own", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) { h.file(own+"/key", "ballast's own"); h.link("srv/app", h.path(own)) }},
		{name: "ballast's own state folder", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) {
				h.file("own/state/host_id", "ballast's own")
				h.link("srv/app", h.path("own/state"))
			}},
		{name: "a climb out of the root to a path of ballast's own", source: "/srv/app", want: "srv/app", failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) { h.file(own+"/key", "ballast's own"); h.link("srv/app", "../"+own) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkedHost(t)
			if tc.set != nil {
				tc.set(h)
			}
			eng := &repoEngine{}
			spec, d := h.run(eng, tc.source)
			err := RunBackup(context.Background(), spec, d)
			if (err != nil) != (len(tc.failed) > 0) {
				t.Fatalf("RunBackup = %v, want an error: %v", err, len(tc.failed) > 0)
			}
			for _, text := range tc.failed {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("the error %q does not say %q", err, text)
				}
			}

			paths := []string{h.path(tc.want), h.path("srv/other")}
			if len(eng.backups) != 1 || !reflect.DeepEqual(eng.backups[0].Paths, paths) {
				t.Errorf("backed up %+v, want %v", eng.backups, paths)
			}
			if held := len(eng.forgets) == 0; held != (err != nil) {
				t.Errorf("%d forgets after a run that ended with %v", len(eng.forgets), err)
			}
			rec := readRunRecord(t, d.StateDir, "app")
			if !reflect.DeepEqual(rec.Paths, paths) || rec.SnapshotID == nil || (rec.Retention == nil) != (err != nil) {
				t.Errorf("record = %+v, want the paths %v, a snapshot, and retention only for a pass", rec, paths)
			}

			// A manifest holds what a verify expects to come back, so it has to
			// be of the same files.
			if tc.name == "no such folder" {
				return
			}
			if rec.Manifest == nil {
				t.Fatal("no manifest")
			}
			entries, err := manifest.Load(rec.Manifest.Location)
			if err != nil {
				t.Fatal(err)
			}
			if want := 2; len(tc.failed) == 0 && len(entries) != want {
				t.Errorf("manifest = %+v, want %d files", entries, want)
			}
			for _, e := range entries {
				if strings.Contains(e.Path, "/own/") || !strings.HasPrefix(e.Path, paths[0]) && !strings.HasPrefix(e.Path, paths[1]) {
					t.Errorf("the manifest holds %s, which is not of the service", e.Path)
				}
			}
		})
	}
}

// chain makes /srv/l1 to /srv/l<n>, each one link further from the photos.
func (h *linkedHost) chain(n int) {
	h.link("srv/l1", "/mnt/disk/photos")
	for i := 2; i <= n; i++ {
		h.link(fmt.Sprintf("srv/l%d", i), fmt.Sprintf("l%d", i-1))
	}
}

// One mount over the whole host is the setup in which every target is covered,
// and in which an absolute one, followed as it stands, is always wrong.
func TestSymlinkedMountUnderTheWholeHost(t *testing.T) {
	h := newLinkedHost(t)
	h.file("host/opt/photos/f", "x")
	h.file("host/srv/f", "x")
	h.link("host/srv/app", "/opt/photos")
	eng := &repoEngine{}
	_, d := h.run(eng, "/srv/app")
	d.Config.HostRoots = map[string]string{"/": h.path("host")}
	spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "app", Labels: map[string]string{"ballast.enable": "true"},
		Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/app", Destination: "/data"}}}, d.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunBackup(context.Background(), spec, d); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	if want := []string{h.path("host/opt/photos")}; !reflect.DeepEqual(eng.backups[0].Paths, want) {
		t.Errorf("backed up %v, want %v", eng.backups[0].Paths, want)
	}
}
