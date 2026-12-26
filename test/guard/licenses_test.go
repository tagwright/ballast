// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package guard

import (
	"archive/zip"
	"debug/buildinfo"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const licenseText = "Redistribution and use in source and binary forms, with or without modification, are permitted.\n"

// licenses runs scripts/licenses.sh and returns what it prints, and its stderr
// when it fails.
func licenses(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("../../scripts/licenses.sh", args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		err = fmt.Errorf("%w: %s", err, exit.Stderr)
	}
	return string(out), err
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func goBuild(t *testing.T, dir string, env []string, out, pkg string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-buildvcs=false", "-ldflags", "-s -w", "-o", out, pkg)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, msg)
	}
}

// The notice made from the real ballast binary has a license for every module that
// Go's own reader finds in that binary, and the check that the harness runs on the
// image passes with it. Take any part away, and the check fails and names it.
func TestLicensesOfTheBallastBinary(t *testing.T) {
	image := t.TempDir()
	bin, doc := filepath.Join(image, "usr/local/bin"), filepath.Join(image, "usr/share/doc/ballast")
	ballast := filepath.Join(bin, "ballast")
	goBuild(t, "../..", []string{"CGO_ENABLED=0"}, ballast, "./cmd/ballast")
	// The image has the real restic here. Any Go binary does for this test.
	if err := os.Link(ballast, filepath.Join(bin, "restic")); err != nil {
		t.Fatal(err)
	}

	notice, err := licenses(t, nil, "notice", ballast)
	if err != nil {
		t.Fatal(err)
	}
	info, err := buildinfo.ReadFile(ballast)
	if err != nil || len(info.Deps) < 20 {
		t.Fatalf("ballast has %d modules, %v", len(info.Deps), err)
	}
	for _, mod := range info.Deps {
		if !strings.Contains(notice, "\n==== "+mod.Path+" "+mod.Version+", LICENSE") {
			t.Errorf("the notice has no license of %s %s", mod.Path, mod.Version)
		}
	}

	dockerfile, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^ARG RESTIC_VERSION=(.+)$`).FindSubmatch(dockerfile)
	if version == nil {
		t.Fatal("no RESTIC_VERSION in the Dockerfile")
	}
	own, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat(licenseText, 3)
	restic := "\n==== github.com/restic/restic v" + string(version[1]) + ", LICENSE\n\n" + long
	cobra := regexp.MustCompile(`(?s)\n==== github.com/spf13/cobra [^\n]*\n.*?\n====`)
	if !cobra.MatchString(notice) {
		t.Fatal("the notice has no part for cobra")
	}

	good := map[string]string{"LICENSE": string(own), "LICENSE.restic": restic, "NOTICE": notice}
	for name, tc := range map[string]struct{ file, body, want string }{
		"all there":                    {},
		"no license of ballast":        {"LICENSE", "", "ballast's license"},
		"no license of restic":         {"LICENSE.restic", "", "license of restic"},
		"the license of an old restic": {"LICENSE.restic", strings.Replace(restic, " v", " v0.", 1), "license of restic"},
		"no notice":                    {"NOTICE", "", "license of Go"},
		"no license of Go":             {"NOTICE", strings.Replace(notice, "\n==== Go, LICENSE", "\n==== Go, OTHER", 1), "license of Go"},
		"a module is missing":          {"NOTICE", cobra.ReplaceAllString(notice, "\n===="), "github.com/spf13/cobra"},
		"a heading with no license":    {"NOTICE", cobra.ReplaceAllString(notice, "\n==== github.com/spf13/cobra v1.10.2, LICENSE.txt\n\n===="), "github.com/spf13/cobra"},
	} {
		t.Run(name, func(t *testing.T) {
			for file, body := range good {
				if file == tc.file {
					body = tc.body
				}
				_ = os.Remove(filepath.Join(doc, file))
				if body != "" {
					write(t, filepath.Join(doc, file), body)
				}
			}
			out, err := licenses(t, nil, "check", image)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("the check failed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the check printed %q and ended with %v, want an error about %q", out, err, tc.want)
			}
		})
	}
}

// A module with no license file stops the image build, by name, and a replaced
// module is listed as the one that took its place.
func TestLicensesOfOtherModules(t *testing.T) {
	proxy, main := t.TempDir(), t.TempDir()
	module := func(name string, files map[string]string) {
		path := "example.invalid/" + name
		dir := filepath.Join(proxy, path, "@v")
		mod := "module " + path + "\n\ngo 1.26\n"
		write(t, filepath.Join(dir, "v1.0.0.info"), `{"Version":"v1.0.0"}`)
		write(t, filepath.Join(dir, "v1.0.0.mod"), mod)
		f, err := os.Create(filepath.Join(dir, "v1.0.0.zip"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		z := zip.NewWriter(f)
		files["go.mod"], files["p.go"] = mod, "package p\n\nvar X = \""+name+"\"\n"
		for file, body := range files {
			w, err := z.Create(path + "@v1.0.0/" + file)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(body))
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
	}
	module("fork", map[string]string{"COPYING": "fork text", "NOTICE.txt": "fork notice", "sub/LICENSE": "sub text"})
	module("bare", map[string]string{"license.go": "package p\n", "sub/LICENSE": "sub text"})
	env := []string{"GOPROXY=file://" + proxy, "GOSUMDB=off", "GOPRIVATE=", "GOFLAGS=-mod=mod -modcacherw", "GOMODCACHE=" + t.TempDir()}
	build := func(name, gomod string) string {
		dir := filepath.Join(main, name)
		write(t, filepath.Join(dir, "go.mod"), "module example.invalid/main\n\ngo 1.26\n\n"+gomod)
		write(t, filepath.Join(dir, "main.go"), "package main\n\nimport p \"example.invalid/"+name+"\"\n\nfunc main() { println(p.X) }\n")
		goBuild(t, dir, env, filepath.Join(dir, "bin"), ".")
		return filepath.Join(dir, "bin")
	}

	replaced := build("old", "require example.invalid/old v0.1.0\n\nreplace example.invalid/old => example.invalid/fork v1.0.0\n")
	out, err := licenses(t, env, "notice", replaced)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"==== example.invalid/fork v1.0.0, COPYING\n\nfork text\n",
		"==== example.invalid/fork v1.0.0, NOTICE.txt\n\nfork notice\n",
		"==== example.invalid/fork v1.0.0, sub/LICENSE\n\nsub text\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the notice has no %q", want)
		}
	}
	if strings.Contains(out, "example.invalid/old") {
		t.Error("the notice names the module that was replaced")
	}

	bare := build("bare", "require example.invalid/bare v1.0.0\n")
	for _, args := range [][]string{{"notice", replaced, bare}, {"notice", bare, replaced}, {"module", "example.invalid/bare", "v1.0.0"}} {
		if _, err := licenses(t, env, args...); err == nil || !strings.Contains(err.Error(), "example.invalid/bare v1.0.0 has no license file") {
			t.Errorf("licenses.sh %s ended with %v, want it to name the module with no license", args[0], err)
		}
	}
	if _, err := licenses(t, env, "module", "example.invalid/gone", "v1.0.0"); err == nil {
		t.Error("a module that cannot be downloaded is no error")
	}
	script := filepath.Join(main, "script")
	write(t, script, "#!/bin/sh\n")
	if _, err := licenses(t, env, "notice", replaced, script); err == nil {
		t.Error("a file that is no Go binary is no error")
	}
}
