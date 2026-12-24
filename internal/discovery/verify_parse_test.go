// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"path"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/core/runtime"
)

// TestParseVerifyDefaults proves an unconfigured service still reads back the
// documented defaults (files mode, 10m timeout) with Configured false, and a
// bare verify label opts in without changing the mode.
func TestParseVerifyDefaults(t *testing.T) {
	v, err := parseVerify(map[string]string{})
	if err != nil {
		t.Fatalf("parseVerify: %v", err)
	}
	if v.Configured {
		t.Errorf("Configured = true, want false for no verify labels")
	}
	if v.Mode != VerifyModeFiles {
		t.Errorf("Mode = %q, want files", v.Mode)
	}
	if v.Timeout != 10*time.Minute {
		t.Errorf("Timeout = %v, want 10m", v.Timeout)
	}

	v, err = parseVerify(map[string]string{"verify": "true"})
	if err != nil {
		t.Fatalf("parseVerify bare: %v", err)
	}
	if !v.Configured {
		t.Errorf("Configured = false, want true for bare verify label")
	}
	if v.Mode != VerifyModeFiles {
		t.Errorf("Mode = %q, want files default", v.Mode)
	}
}

// TestParseVerifyFull exercises every field and the env map.
func TestParseVerifyFull(t *testing.T) {
	v, err := parseVerify(map[string]string{
		"verify.mode":                  "stream-restore",
		"verify.probe":                 "psql -U app -tAc 'select count(*) from users'",
		"verify.expect":                "^[1-9][0-9]*$",
		"verify.timeout":               "8m",
		"verify.image":                 "postgres:16",
		"verify.schedule":              "@daily",
		"verify.data-engine":           "postgres",
		"verify.restore":               "psql -U app -d app",
		"verify.ready":                 "pg_isready -U app",
		"verify.user":                  "postgres",
		"verify.env.POSTGRES_USER":     "app",
		"verify.env.POSTGRES_DB":       "app",
		"verify.env.POSTGRES_PASSWORD": "boot",
	})
	if err != nil {
		t.Fatalf("parseVerify: %v", err)
	}
	if v.Mode != VerifyModeStreamRestore {
		t.Errorf("Mode = %q", v.Mode)
	}
	if v.Timeout != 8*time.Minute {
		t.Errorf("Timeout = %v", v.Timeout)
	}
	if v.Image != "postgres:16" || v.DataEngine != "postgres" || v.Restore != "psql -U app -d app" {
		t.Errorf("string fields not parsed: %+v", v)
	}
	if v.Ready != "pg_isready -U app" || v.User != "postgres" {
		t.Errorf("ready/user not parsed: %+v", v)
	}
	if len(v.Env) != 3 || v.Env["POSTGRES_USER"] != "app" || v.Env["POSTGRES_PASSWORD"] != "boot" {
		t.Errorf("Env = %v, want 3 entries", v.Env)
	}
}

// TestParseVerifyErrors covers the two rejections: an unknown mode and a
// stream-restore with no dump-ingest command.
func TestParseVerifyErrors(t *testing.T) {
	if _, err := parseVerify(map[string]string{"verify.mode": "bogus"}); err == nil {
		t.Error("expected error for unknown mode")
	}
	if _, err := parseVerify(map[string]string{"verify.mode": "stream-restore"}); err == nil {
		t.Error("expected error for stream-restore with no verify.restore")
	}
	if _, err := parseVerify(map[string]string{"verify.timeout": "notaduration"}); err == nil {
		t.Error("expected error for bad timeout")
	}
}

// TestDiscoverPopulatesVerifyAndImage proves Discover threads the container
// image and the parsed verify config onto the spec.
func TestDiscoverPopulatesVerifyAndImage(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	spec, _, err := Discover(runtime.Container{
		ID:    "c1",
		Name:  "app-db",
		Image: "postgres:16",
		Labels: map[string]string{
			"ballast.enable":       "true",
			"ballast.verify.mode":  "files",
			"ballast.verify.probe": "test -f /scratch/marker",
		},
	}, cfg)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if spec.Image != "postgres:16" {
		t.Errorf("spec.Image = %q, want postgres:16", spec.Image)
	}
	if !spec.Verify.Configured || spec.Verify.Mode != VerifyModeFiles {
		t.Errorf("Verify not populated: %+v", spec.Verify)
	}
	if spec.Verify.Probe != "test -f /scratch/marker" {
		t.Errorf("Verify.Probe = %q", spec.Verify.Probe)
	}
	if !spec.VerifyConfigured {
		t.Error("VerifyConfigured should mirror Verify.Configured")
	}
}

// includeContainer is a container with a /backups volume, a nested /backups/db
// bind, and a /backupsX sibling, for the mount mapping tests.
func includeContainer(labels map[string]string) runtime.Container {
	c := guardContainer(labels)
	c.Mounts = []runtime.Mount{
		{Type: runtime.MountBind, Source: "/srv/backups", Destination: "/backups"},
		{Type: runtime.MountBind, Source: "/srv/db", Destination: "/backups/db"},
		{Type: runtime.MountBind, Source: "/srv/other", Destination: "/backupsX"},
	}
	return c
}

func includeConfig(t *testing.T) *config.Config {
	cfg := guardConfig(t)
	cfg.HostRoots = map[string]string{"/srv": "/host/srv"}
	return cfg
}

func TestParseVerifyIncludeValid(t *testing.T) {
	v, err := parseVerify(map[string]string{"verify.include": "/backups/2026-12-24"})
	if err != nil {
		t.Fatalf("include: %v", err)
	}
	if v.Include != "/backups/2026-12-24" || v.IncludeNewest != "" {
		t.Errorf("include fields = %q %q", v.Include, v.IncludeNewest)
	}
	v, err = parseVerify(map[string]string{"verify.include-newest": "/backups/20??-??-??"})
	if err != nil {
		t.Fatalf("include-newest: %v", err)
	}
	if v.IncludeNewest != "/backups" || v.IncludeNewestPattern != "20??-??-??" || v.Include != "" {
		t.Errorf("newest fields = %q %q %q", v.Include, v.IncludeNewest, v.IncludeNewestPattern)
	}
	if !v.Configured {
		t.Error("an include label must opt the service into verify")
	}
}

func TestParseVerifyIncludeErrors(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"both", map[string]string{"verify.include": "/a", "verify.include-newest": "/a/b*"}, "mutually exclusive"},
		{"include container", map[string]string{"verify.include": "/a", "verify.mode": "container", "verify.probe": "true"}, "verify.include"},
		{"newest container", map[string]string{"verify.include-newest": "/a/b*", "verify.mode": "container", "verify.probe": "true"}, "verify.include-newest"},
		{"include stream", map[string]string{"verify.include": "/a", "verify.mode": "stream-restore", "verify.restore": "x", "verify.probe": "true"}, "verify.include"},
		{"newest stream", map[string]string{"verify.include-newest": "/a/b*", "verify.mode": "stream-restore", "verify.restore": "x", "verify.probe": "true"}, "verify.include-newest"},
		{"include empty", map[string]string{"verify.include": ""}, "empty"},
		{"newest empty", map[string]string{"verify.include-newest": ""}, "empty"},
		{"include relative", map[string]string{"verify.include": "backups/x"}, "absolute"},
		{"newest relative", map[string]string{"verify.include-newest": "backups/x*"}, "absolute"},
		{"include trailing slash", map[string]string{"verify.include": "/backups/"}, "clean"},
		{"include dot", map[string]string{"verify.include": "/backups/./x"}, "clean"},
		{"include dotdot", map[string]string{"verify.include": "/backups/../x"}, "clean"},
		{"newest trailing slash", map[string]string{"verify.include-newest": "/backups/"}, "clean"},
		{"newest dotdot", map[string]string{"verify.include-newest": "/backups/../x*"}, "clean"},
		{"newest bad pattern", map[string]string{"verify.include-newest": "/backups/["}, "bad pattern"},
		{"newest bad pattern late", map[string]string{"verify.include-newest": "/backups/a[b"}, "bad pattern"},
		{"newest root", map[string]string{"verify.include-newest": "/"}, "pattern"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseVerify(tc.labels)
			if err == nil {
				t.Fatal("want a discovery error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

// TestDiscoverIncludeErrorSkipsService proves the error reaches Discover.
func TestDiscoverIncludeError(t *testing.T) {
	_, _, err := Discover(includeContainer(map[string]string{"verify.include": "/backups/"}), includeConfig(t))
	if err == nil {
		t.Fatal("Discover accepted an unclean include path")
	}
}

func TestDiscoverIncludeMapping(t *testing.T) {
	cases := []struct {
		name     string
		labels   map[string]string
		wantSnap string
		unmapped bool
	}{
		{"include under /backups", map[string]string{"verify.include": "/backups/2026-12-24"}, "/host/srv/backups/2026-12-24", false},
		{"include is the mount", map[string]string{"verify.include": "/backups"}, "/host/srv/backups", false},
		{"longest mount wins", map[string]string{"verify.include": "/backups/db/x.dump"}, "/host/srv/db/x.dump", false},
		{"newest maps its parent", map[string]string{"verify.include-newest": "/backups/20??-??-??"}, "/host/srv/backups", false},
		{"newest parent is nested mount", map[string]string{"verify.include-newest": "/backups/db/20*"}, "/host/srv/db", false},
		{"boundary: /backupsX/y uses /backupsX", map[string]string{"verify.include": "/backupsX/y"}, "/host/srv/other/y", false},
		{"boundary: /backupsY/y maps nowhere", map[string]string{"verify.include": "/backupsY/y"}, "", true},
		{"under no mount", map[string]string{"verify.include": "/etc/x"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, warns, err := Discover(includeContainer(tc.labels), includeConfig(t))
			if err != nil {
				t.Fatalf("Discover: %v", err)
			}
			if spec.Verify.IncludeSnapshotPath != tc.wantSnap || spec.Verify.IncludeUnmapped != tc.unmapped {
				t.Errorf("snapshot path %q unmapped %v, want %q %v", spec.Verify.IncludeSnapshotPath, spec.Verify.IncludeUnmapped, tc.wantSnap, tc.unmapped)
			}
			hasWarn := false
			for _, w := range warns {
				if strings.Contains(w, "no backed-up mount") {
					hasWarn = true
				}
			}
			if hasWarn != tc.unmapped {
				t.Errorf("warning present %v, want %v (warnings %v)", hasWarn, tc.unmapped, warns)
			}
		})
	}
}

// TestDiscoverIncludeMountNotBackedUp: a mount excluded from the backup is not
// a mapping target.
func TestDiscoverIncludeMountNotBackedUp(t *testing.T) {
	spec, _, err := Discover(includeContainer(map[string]string{
		"verify.include": "/backupsX/y", "volumes.exclude": "/backupsX",
	}), includeConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Verify.IncludeUnmapped {
		t.Errorf("path under an excluded mount mapped to %q", spec.Verify.IncludeSnapshotPath)
	}
}

func TestMapContainerPathBoundary(t *testing.T) {
	backed := []backedMount{{Dest: "/backups", Host: "/h/b"}, {Dest: "/", Host: "/h/root"}}
	if got, ok := mapContainerPath("/backupsX/y", backed[:1]); ok {
		t.Errorf("/backupsX/y mapped through /backups to %q", got)
	}
	if got, ok := mapContainerPath("/backupsX/y", backed); !ok || got != "/h/root/backupsX/y" {
		t.Errorf("root mount: got %q %v", got, ok)
	}
}

// FuzzMapContainerPath: a mapped result always lies under the host path of a
// mount whose destination holds p on a "/" boundary, and a path that no
// destination holds on that boundary never maps.
func FuzzMapContainerPath(f *testing.F) {
	for _, s := range []string{"/backups", "/backups/x", "/backupsX/y", "/", "/a/b/c", "/backups/db/z"} {
		f.Add(s)
	}
	backed := []backedMount{{Dest: "/backups", Host: "/h/b"}, {Dest: "/backups/db", Host: "/h/db"}, {Dest: "/a", Host: "/h/a"}}
	f.Fuzz(func(t *testing.T, p string) {
		if !path.IsAbs(p) || path.Clean(p) != p {
			return
		}
		got, ok := mapContainerPath(p, backed)
		holds := false
		for _, b := range backed {
			if p == b.Dest || strings.HasPrefix(p, b.Dest+"/") {
				holds = true
			}
		}
		if ok != holds {
			t.Fatalf("p=%q mapped=%v want %v", p, ok, holds)
		}
		if !ok {
			return
		}
		longest := ""
		for _, b := range backed {
			if (p == b.Dest || strings.HasPrefix(p, b.Dest+"/")) && len(b.Dest) > len(longest) {
				longest = b.Dest
			}
		}
		var host string
		for _, b := range backed {
			if b.Dest == longest {
				host = b.Host
			}
		}
		if want := path.Join(host, strings.TrimPrefix(p, longest)); got != want {
			t.Fatalf("p=%q got %q want %q", p, got, want)
		}
	})
}

// FuzzParseVerifyInclude: any accepted include value is absolute and clean,
// and any accepted include-newest value splits into a clean parent and a
// pattern path.Match accepts.
func FuzzParseVerifyInclude(f *testing.F) {
	for _, s := range []string{"/backups/20??-??-??", "/backups/", "/", "", "backups", "/a/[", "/a/../b", "/a/*"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, val string) {
		if v, err := parseVerify(map[string]string{"verify.include": val}); err == nil {
			if !path.IsAbs(val) || path.Clean(val) != val || v.Include != val {
				t.Fatalf("include accepted %q", val)
			}
		}
		if v, err := parseVerify(map[string]string{"verify.include-newest": val}); err == nil {
			if !path.IsAbs(val) || path.Clean(val) != val || val == "/" {
				t.Fatalf("include-newest accepted %q", val)
			}
			if _, merr := path.Match(v.IncludeNewestPattern, ""); merr != nil {
				t.Fatalf("accepted bad pattern %q", v.IncludeNewestPattern)
			}
			if path.Join(v.IncludeNewest, v.IncludeNewestPattern) != val {
				t.Fatalf("split of %q lost data: %q + %q", val, v.IncludeNewest, v.IncludeNewestPattern)
			}
		}
	})
}
