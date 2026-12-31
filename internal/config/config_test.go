// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadDefaultsSplayOnWhenUnset proves the config-layer half of the
// BALLAST_SPLAY fix: Config.Splay is a *bool specifically so a config file
// (or environment) that never mentions splay at all still resolves to
// "splay on" after Load, not to the bool zero value (false), which would
// silently disable the anti-stampede splay by default.
func TestLoadDefaultsSplayOnWhenUnset(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Splay == nil {
		t.Fatal("Splay is nil after Load, want a non-nil default")
	}
	if !*cfg.Splay {
		t.Fatal("Splay = false after Load with no config or env, want true (splay defaults on)")
	}
}

// TestLoadHonorsBallastSplayFalse proves BALLAST_SPLAY=false actually
// reaches Config.Splay as an explicit false, not the zero-value ambiguity
// this pass fixed.
func TestLoadHonorsBallastSplayFalse(t *testing.T) {
	t.Setenv("BALLAST_SPLAY", "false")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Splay == nil || *cfg.Splay {
		t.Fatalf("Splay = %v, want explicit false from BALLAST_SPLAY=false", cfg.Splay)
	}
}

// TestLoadHonorsBallastSplayTrue proves an explicit BALLAST_SPLAY=true is
// indistinguishable in outcome from the default, but still goes through the
// same explicit-override path (not the nil-defaulting path).
func TestLoadHonorsBallastSplayTrue(t *testing.T) {
	t.Setenv("BALLAST_SPLAY", "true")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Splay == nil || !*cfg.Splay {
		t.Fatalf("Splay = %v, want explicit true from BALLAST_SPLAY=true", cfg.Splay)
	}
}

// TestLoadRejectsInvalidBallastSplay proves a malformed BALLAST_SPLAY value
// is rejected rather than silently ignored.
func TestLoadRejectsInvalidBallastSplay(t *testing.T) {
	t.Setenv("BALLAST_SPLAY", "not-a-bool")

	if _, err := Load(""); err == nil {
		t.Fatal("expected an error for an invalid BALLAST_SPLAY value")
	}
}

// TestLoadFileSplayFalseSurvivesNoEnvOverride proves a "splay: false" in
// the config file itself resolves to an explicit false when no
// BALLAST_SPLAY env var overrides it.
func TestLoadFileSplayFalseSurvivesNoEnvOverride(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/ballast.yml"
	if err := os.WriteFile(path, []byte("splay: false\n"), 0o644); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Splay == nil || *cfg.Splay {
		t.Fatalf("Splay = %v, want explicit false from the config file", cfg.Splay)
	}
}

// TestLoadLogFormatDefault proves log.format defaults to "text".
func TestLoadLogFormatDefault(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Format != "text" {
		t.Fatalf("Log.Format = %q, want text", cfg.Log.Format)
	}
}

// TestLoadLogFormatEnvOverride proves BALLAST_LOG_FORMAT overrides the file
// and default, and that an unknown value is rejected.
func TestLoadLogFormatEnvOverride(t *testing.T) {
	t.Setenv("BALLAST_LOG_FORMAT", "json")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Format != "json" {
		t.Fatalf("Log.Format = %q, want json", cfg.Log.Format)
	}

	t.Setenv("BALLAST_LOG_FORMAT", "yaml")
	if _, err := Load(""); err == nil {
		t.Fatal("Load: expected error on invalid log.format, got nil")
	}
}

// TestLoadWarnsAboutUnknownKeys proves a key that ballast does not know is
// named, wherever it is, and that the rest of the file still counts. The value of a
// key never shows, also when a missing space has made it part of the key. A key at
// the top that starts with "x-" is where anchors live, and is no mistake.
func TestLoadWarnsAboutUnknownKeys(t *testing.T) {
	path := t.TempDir() + "/ballast.yml"
	body := "x-common: &common {env: {}}\ndestinations:\n  local:\n    <<: *common\n    url: /repos\n    urls: s3cret-value\n" +
		"  off: {url: /x, x-old:s3cret-value, url2:rest:http://me:s3cret-value@h/}\nretentions: daily=365\nschedule: \"@hourly\"\n" +
		"notifications:\n  - type: ntfy\n    min_levle: warn\n    settings: {anything: goes}\nwarnings: [x]\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Schedule != "@hourly" || cfg.Destinations["local"].URL != "/repos" {
		t.Errorf("the known keys are lost: %+v", cfg)
	}
	want := []string{"line 6: ", `"urls"`, "line 7: ", `"x-old"`, "line 7: ", `"url2"`, "line 8: ", `"retentions"`, "line 12: ", `"min_levle"`, "line 14: ", `"warnings"`}
	if len(cfg.Warnings) != len(want)/2 {
		t.Fatalf("Warnings = %q, want one for each unknown key", cfg.Warnings)
	}
	for i, w := range cfg.Warnings {
		if !strings.HasPrefix(w, path+": "+want[2*i]) || !strings.Contains(w, want[2*i+1]) || strings.Contains(w, "s3cret-value") {
			t.Errorf("warning %d is %q, want it to name %s%s, and no value", i, w, want[2*i], want[2*i+1])
		}
	}
}

// TestLoadErrorShowsNoValue proves that the error about a value ballast cannot
// read names the line and the key, and nothing of the value: a password in the
// wrong place must not reach the log.
func TestLoadErrorShowsNoValue(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"text for a number", "schedule: \"@daily\"\nconcurrency: s3cret\n",
			`line 2: the value of "concurrency" must be a whole number`},
		{"a long text for a switch", "enable_stop: s3cret-and-more\n",
			`line 1: the value of "enable_stop" must be true or false`},
		{"text for a list", "exclude: s3cret\n",
			`line 1: the value of "exclude" must be a list`},
		{"text for a destination", "destinations:\n  local:\n    s3cret\n",
			`line 3: the value of "local" must be a set of keys`},
		{"a list for a secret name", "destinations:\n  r2:\n    url: /repos\n    env:\n      AWS_KEY: [s3cret]\n",
			`line 5: the value of "AWS_KEY" must be text`},
		{"a key and its value for an item of a list", "exclude:\n  - ok\n  - password: s3cret\n",
			`line 3: an item of "exclude" must be text`},
		{"text for a channel", "notifications: [s3cret]\n",
			`line 1: an item of "notifications" must be a set of keys`},
		{"a tag of its own", "concurrency: !s3cret s3cret\n",
			`line 1: the value of "concurrency" must be a whole number`},
		{"two on one line", "log: {format: [s3cret]}\nnotifications: [{type: ntfy, settings: s3cret}]\n",
			`line 1: the value of "format" must be text; line 2: the value of "settings" must be a set of keys`},
		{"text for the whole file", "s3cret\n",
			`line 1: this must be a set of keys`},
		{"a list of lists for the whole file", "- - s3cret\n",
			`line 1: this must be a set of keys`},
		{"a key that is there twice", "destinations:\n  r2: {url:s3cret, url:s3cret}\n",
			`line 2: the key "url" is already on line 2`},
		{"a value that starts with a star", "destinations:\n  r2:\n    url: /repos\n    env: *s3cret\n",
			`line 4: a value starts with *, which refers to an anchor the file does not have. Put quotes around it if it is text`},
		{"text with the tag of a number", "concurrency: !!int s3cret\n",
			`yaml: cannot decode !!str`},
		{"a mistake in the syntax", "schedule: \"@daily\"\nexclude: [a, b\nwindow: s3cret\n",
			`did not find expected ',' or ']'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/ballast.yml"
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatal("Load took the file")
			}
			if strings.Contains(err.Error(), "s3c") {
				t.Errorf("the error shows the value: %v", err)
			}
			if !strings.HasPrefix(err.Error(), "config: parse "+path+": ") || !strings.HasSuffix(err.Error(), tc.want) {
				t.Errorf("Load: %v\nwant it to end in: %s", err, tc.want)
			}
		})
	}
}

// TestLoadWithoutWarnings proves the files ballast documents, an empty file and
// no file at all load without a warning.
func TestLoadWithoutWarnings(t *testing.T) {
	empty := t.TempDir() + "/ballast.yml"
	if err := os.WriteFile(empty, []byte("# nothing yet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", empty, "../../ballast.example.yml"} {
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", path, err)
		}
		if len(cfg.Warnings) > 0 {
			t.Errorf("Load(%q) warns: %q", path, cfg.Warnings)
		}
	}
}

// TestLoadWarnsAboutAMissingFile proves a config file that is named and not
// there is a warning and no error.
func TestLoadWarnsAboutAMissingFile(t *testing.T) {
	path := t.TempDir() + "/ballast.yaml"
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], path+" does not exist") {
		t.Errorf("Warnings = %q, want one that names the file", cfg.Warnings)
	}
}

// The check that reads the data has no schedule by default, and the environment
// counts for more than the file.
func TestLoadCheckReadDataSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ballast.yml")
	if err := os.WriteFile(path, []byte("check_read_data_schedule: \"@monthly\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(path, want string) {
		t.Helper()
		if cfg, err := Load(path); err != nil || cfg.CheckReadDataSchedule != want || len(cfg.Warnings) > 0 {
			t.Errorf("Load(%q) = %+v, %v, want the schedule %q", path, cfg, err, want)
		}
	}
	load("", "")
	load(path, "@monthly")
	t.Setenv("BALLAST_CHECK_READ_DATA_SCHEDULE", "0 8 1 * *")
	load(path, "0 8 1 * *")
}

// Config.File is the path the config came from, as it was given, and nothing for
// a config of no file. A file that is not there is still the one that was asked
// for.
func TestLoadKeepsTheConfigFilePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ballast.yml")
	if err := os.WriteFile(path, []byte("splay: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path string }{
		{"a file", path},
		{"a file that is not there", path + ".gone"},
		{"none", ""},
	} {
		cfg, err := Load(tc.path)
		if err != nil {
			t.Fatalf("%s: Load: %v", tc.name, err)
		}
		if cfg.File != tc.path {
			t.Errorf("%s: File = %q, want %q", tc.name, cfg.File, tc.path)
		}
	}
}
