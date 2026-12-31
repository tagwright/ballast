// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tagwright/core/runtime"

	"github.com/tagwright/ballast/internal/config"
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

// file makes the file at p, and gives its path.
func (h *linkedHost) file(p, body string) string {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(p), []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return h.path(p)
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
	d.Config.SecretsDir = h.path("own/secrets")
	d.Config.HostRoots = map[string]string{"/srv": h.path("srv"), "/mnt/disk": h.path("disk")}
	return h.discover(d, source)
}

// discover reads the spec of that service with d's host_roots.
func (h *linkedHost) discover(d Deps, source string) (*discovery.BackupSpec, Deps) {
	h.t.Helper()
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
		roots  map[string]string // more host_roots entries, by their folder on ballast's side
		set    func(h *linkedHost)
		want   string   // what is backed up, on ballast's side
		failed []string // what the run's error says, nothing for a run that passes
		left   bool     // the path of the mount is left out of the backup, as it is ballast's own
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

		// The engine has followed the links above an entry's folder when it
		// mounted that folder into ballast.
		{name: "a link above an entry, seen through a wider one", source: "/var/lib/docker/volumes/x/_data", want: "vols/x/_data",
			roots: map[string]string{"/": "host", "/var/lib/docker/volumes": "vols"},
			set: func(h *linkedHost) {
				h.file("vols/x/_data/f", "x")
				h.file("host/var/lib/f", "x")
				h.link("host/var/lib/docker", "/data/docker")
			}},
		{name: "an entry that is a link itself", source: "/data/app", want: "data/app",
			roots: map[string]string{"/": "host", "/data": "data"},
			set: func(h *linkedHost) {
				h.file("data/app/f", "x")
				h.file("host/f", "x")
				h.link("host/data", "/big/data")
			}},
		{name: "a link below an entry, to a path below another", source: "/var/lib/docker/volumes/x", want: "disk/photos",
			roots: map[string]string{"/": "host", "/var/lib/docker/volumes": "vols"},
			set: func(h *linkedHost) {
				h.file("vols/f", "x")
				h.file("host/var/lib/f", "x")
				h.file("host/mnt/f", "x")
				h.link("host/var/lib/docker", "/data/docker")
				h.link("vols/x", "/mnt/disk/photos")
			}},
		{name: "a link that climbs out of an entry below a link", source: "/var/lib/docker/volumes/x", want: "host/data/docker/other",
			roots: map[string]string{"/": "host", "/var/lib/docker/volumes": "vols"},
			set: func(h *linkedHost) {
				h.file("vols/f", "x")
				h.file("host/var/lib/f", "x")
				h.file("host/data/docker/volumes/f", "x")
				h.file("host/data/docker/other/f", "x")
				h.link("host/var/lib/docker", "/data/docker")
				h.link("vols/x", "../other")
			}},
		// Two entries, one mount: nothing has followed the link.
		{name: "an entry inside a wider entry's folder, below a link", source: "/var/lib/app", want: "host/data/lib/app",
			roots: map[string]string{"/": "host", "/var/lib": "host/var/lib"},
			set: func(h *linkedHost) {
				h.file("host/data/lib/app/f", "x")
				h.file("host/var/f", "x")
				h.link("host/var/lib", "/data/lib")
			}},
		{name: "the same, and the link names a path of ballast's own", source: "/var/lib/secrets", want: "host/var/lib/secrets",
			roots: map[string]string{"/": "host", "/var/lib": "host/var/lib"},
			left:  true, failed: []string{"/var/lib/secrets", "host_roots"},
			set: func(h *linkedHost) {
				h.file(own+"/key", "ballast's own")
				h.file("host/var/f", "x")
				h.link("host/var/lib", h.path("own"))
			}},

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
		{name: "a path of ballast's own", source: "/srv/app", want: "srv/app", left: true, failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) { h.file(own+"/key", "ballast's own"); h.link("srv/app", h.path(own)) }},
		{name: "ballast's own state folder", source: "/srv/app", want: "srv/app", left: true, failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) {
				h.file("own/state/host_id", "ballast's own")
				h.link("srv/app", h.path("own/state"))
			}},
		{name: "a climb out of the root to a path of ballast's own", source: "/srv/app", want: "srv/app", left: true, failed: []string{"/srv/app", "host_roots"},
			set: func(h *linkedHost) { h.file(own+"/key", "ballast's own"); h.link("srv/app", "../"+own) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkedHost(t)
			if tc.set != nil {
				tc.set(h)
			}
			eng := leftRepo()
			spec, d := h.run(eng, tc.source)
			for host, p := range tc.roots {
				if d.Config.HostRoots[host] = h.path(p); p == "" {
					delete(d.Config.HostRoots, host)
				}
			}
			spec, d = h.discover(d, tc.source)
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
			if tc.left {
				paths = paths[1:]
				if !strings.Contains(err.Error(), "Nothing of it was saved, because that path is ballast's own inside its container.") {
					t.Errorf("the error %q does not say that nothing of it was saved", err)
				}
			}
			if len(eng.backups) != 1 || !reflect.DeepEqual(eng.backups[0].Paths, paths) {
				t.Errorf("backed up %+v, want %v", eng.backups, paths)
			}
			if held := len(eng.deleted) == 0; held != (err != nil) {
				t.Errorf("deleted %v in a run that ended with %v", eng.deleted, err)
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
			m, err := manifest.Load(rec.Manifest.Location)
			if err != nil {
				t.Fatal(err)
			}
			entries := m.Entries
			if want := 2; len(tc.failed) == 0 && len(entries) != want {
				t.Errorf("manifest = %+v, want %d files", entries, want)
			}
			for _, e := range entries {
				if strings.Contains(e.Path, "/own/") || !slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(e.Path, p) }) {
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
	eng := leftRepo()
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

// A service whose only mount is a link to a path of ballast's own has nothing
// left to save. The run fails on the link, which is what the operator can fix,
// and not on a missing snapshot. The old snapshots stay.
func TestLeftOutPathAloneFailsOnTheLink(t *testing.T) {
	h := newLinkedHost(t)
	h.file("own/secrets/key", "ballast's own")
	h.link("srv/app", h.path("own/secrets"))
	eng := leftRepo()
	_, d := h.run(eng, "/srv/app")
	spec, _, err := discovery.Discover(runtime.Container{ID: "c1", Name: "app", State: "running",
		Labels: map[string]string{"ballast.enable": "true", "ballast.password-secret": "pw"},
		Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: "/srv/app", Destination: "/data"}}}, d.Config)
	if err != nil {
		t.Fatal(err)
	}

	err = RunBackup(context.Background(), spec, d)
	if err == nil || strings.Contains(err.Error(), errNoSnapshot.Error()) {
		t.Fatalf("RunBackup = %v, want the link as the reason", err)
	}
	for _, text := range []string{"/srv/app", "host_roots", "Nothing of it was saved"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("the error %q does not say %q", err, text)
		}
	}
	if len(eng.backups) != 0 || len(eng.deleted) != 0 {
		t.Errorf("backed up %+v and deleted %v, want neither", eng.backups, eng.deleted)
	}
	rec := readRunRecord(t, d.StateDir, "app")
	if rec.Error == nil || strings.Contains(*rec.Error, errNoSnapshot.Error()) || !strings.Contains(*rec.Error, "Nothing of it was saved") {
		t.Errorf("record error = %v, want the link as the reason", rec.Error)
	}
}

// mountTable is a mountinfo with a mount at each of the points, in the form a
// kernel writes it.
func mountTable(points ...string) string {
	var b strings.Builder
	for i, p := range points {
		fmt.Fprintf(&b, "%d 1 0:%d / %s rw,relatime shared:1 - ext4 /dev/sda1 rw\n", 20+i, 20+i, p)
	}
	return b.String()
}

// What ballast holds as its own is read from its settings: the folder of the
// config file and a local destination are left out like the secrets, a
// destination on a server is not, and the mount table decides the rest only for a
// ballast that runs in a container.
func TestLeftOutPathsAreBallastsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		to   string                       // what /srv/app leads to, by its path on ballast's side
		set  func(h *linkedHost, d *Deps) // the settings of the run
		left bool
	}{
		{name: "the folder of the config file", to: "own/conf", left: true,
			set: func(h *linkedHost, d *Deps) { d.Config.File = h.path("own/conf/ballast.yml") }},
		{name: "a file in the folder of the config file", to: "own/conf/ballast.yml", left: true,
			set: func(h *linkedHost, d *Deps) { d.Config.File = h.path("own/conf/ballast.yml") }},
		{name: "the config file, given with a path that is not clean", to: "own/conf", left: true,
			set: func(h *linkedHost, d *Deps) { d.Config.File = h.path("own/x/../conf/./ballast.yml") }},
		{name: "a config file at the top of the file system, which is not all of it ballast's own", to: "repos",
			set: func(h *linkedHost, d *Deps) { d.Config.File = "/ballast.yml" }},
		{name: "data beside the config file", to: "own/conf/photos",
			set: func(h *linkedHost, d *Deps) { d.Config.File = h.path("own/conf/ballast.yml") }},
		{name: "a relative config file", to: "own/conf", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.Config.File = "own/conf/ballast.yml" }},
		{name: "data beside a relative config file", to: "own/conf/photos",
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.path("own/conf")); d.Config.File = "ballast.yml" }},
		{name: "a relative secrets_dir", to: "own/sec", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.Config.SecretsDir = "own/sec" }},
		{name: "a folder in a relative secrets_dir that is not clean", to: "own/sec/photos", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.path("own/conf")); d.Config.SecretsDir = "./..//sec/" }},
		{name: "a folder that holds a relative secrets_dir", to: "own", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.Config.SecretsDir = "own/sec" }},
		{name: "a folder beside a relative secrets_dir", to: "own/conf",
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.Config.SecretsDir = "own/sec" }},
		{name: "a relative state_dir", to: "own/state", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.StateDir, d.Config.StateDir = "", "own/state" }},
		{name: "a relative state_dir of the run", to: "own/state", left: true,
			set: func(h *linkedHost, d *Deps) { h.t.Chdir(h.dir); d.StateDir, d.Config.StateDir = "own/state", "" }},
		{name: "folders nobody gave", to: "own/sec",
			set: func(h *linkedHost, d *Deps) {
				h.t.Chdir(h.path("own/sec"))
				d.StateDir, d.Config.StateDir, d.Config.SecretsDir, d.Config.File = "", "", "", ""
			}},
		{name: "a config file nobody gave", to: "own/conf",
			set: func(h *linkedHost, d *Deps) {}},
		{name: "a local destination", to: "repos", left: true,
			set: func(h *linkedHost, d *Deps) {
				d.Config.Destinations["local"] = config.Destination{URL: h.path("repos")}
			}},
		{name: "a local destination with local:", to: "repos", left: true,
			set: func(h *linkedHost, d *Deps) {
				d.Config.Destinations["local"] = config.Destination{URL: "local:" + h.path("repos")}
			}},
		{name: "a destination that is a server", to: "repos",
			set: func(h *linkedHost, d *Deps) {
				d.Config.Destinations["local"] = config.Destination{URL: "sftp:backup@" + h.path("repos")}
			}},
		{name: "the settings of the state in the config and not in the run", to: "own/state", left: true,
			set: func(h *linkedHost, d *Deps) { d.StateDir, d.Config.StateDir = "", h.path("own/state") }},

		// The image is ballast's own only in a container, and only when the table
		// can be read.
		{name: "the image, in a container", to: "img", left: true,
			set: func(h *linkedHost, d *Deps) {
				d.InContainer, d.MountInfo = true, h.file("mountinfo", mountTable("/", h.path("vol")))
			}},
		{name: "the image, not in a container", to: "img",
			set: func(h *linkedHost, d *Deps) { d.MountInfo = h.file("mountinfo", mountTable("/", h.path("vol"))) }},
		{name: "the image, in a container with no table to read", to: "img",
			set: func(h *linkedHost, d *Deps) { d.InContainer, d.MountInfo = true, h.path("no-such-table") }},
		{name: "a folder that is mounted at the same path", to: "vol",
			set: func(h *linkedHost, d *Deps) {
				d.InContainer, d.MountInfo = true, h.file("mountinfo", mountTable("/", h.path("vol")))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkedHost(t)
			h.file("own/conf/ballast.yml", "x")
			h.file("own/conf/photos/1.jpg", "x")
			h.file("own/sec/photos/BALLAST_REPO_PASSWORD", "x")
			h.file("own/state/f", "x")
			h.file("repos/config", "x")
			h.file("img/etc", "x")
			h.file("vol/data", "x")
			h.link("srv/app", h.path(tc.to))
			eng := leftRepo()
			_, d := h.run(eng, "/srv/app")
			tc.set(h, &d)
			spec, d := h.discover(d, "/srv/app")
			err := RunBackup(context.Background(), spec, d)
			if err == nil || !strings.Contains(err.Error(), "/srv/app") {
				t.Fatalf("RunBackup = %v, want a failure that names the link", err)
			}
			want := []string{h.path("srv/app"), h.path("srv/other")}
			if tc.left {
				want = want[1:]
			}
			if len(eng.backups) != 1 || !reflect.DeepEqual(eng.backups[0].Paths, want) {
				t.Errorf("backed up %+v, want %v", eng.backups, want)
			}
			if got := strings.Contains(err.Error(), "Nothing of it was saved"); got != tc.left {
				t.Errorf("the error %q says nothing was saved: %v, want %v", err, got, tc.left)
			}
			if len(eng.deleted) != 0 {
				t.Errorf("deleted %v in a run that failed", eng.deleted)
			}
		})
	}
}

func TestLocalPath(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]string{
		"/repos":              "/repos",
		"/repos/../backups/x": "/backups/x",
		"local:/repos":        "/repos",
		"repos/x":             filepath.Join(cwd, "repos/x"),
		"":                    "",
		"local:":              "",
		"local:x:y":           filepath.Join(cwd, "x:y"),
		"repos/x:y":           filepath.Join(cwd, "repos/x:y"),
		"s3:https://h/bucket": "",
		"sftp:u@h:/repos":     "",
		"rest:http://h:8000/": "",
		"rclone:remote:path":  "",
	} {
		if got, ok := localPath(url); got != want || ok != (want != "") {
			t.Errorf("localPath(%q) = %q, %v, want %q", url, got, ok, want)
		}
	}
}
