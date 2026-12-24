// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/core/runtime"
)

// Level 3 guard (Testing Standard): every accepted label suffix is consulted
// somewhere in the code, and the accepted set equals what docs/LABELS.md
// lists. "Consulted" is checked by behavior, not by grepping for a string
// literal: setting the suffix on a container must change what Discover returns
// (the spec, or an error), so a suffix that is accepted and then ignored, or
// consulted only through a composed key a grep would miss, is judged by its
// effect.

// probe says how to exercise one suffix: base labels set in both runs, then
// the suffix set to value in the second run.
type probe struct {
	base  map[string]string
	value string
}

// suffixProbes holds one probe per accepted suffix, with family members
// written as a concrete instance. A new suffix with no entry here fails the
// guard, so adding a label forces its probe to be written.
var suffixProbes = map[string]probe{
	"enable":          {value: "false"},
	"name":            {value: "renamed"},
	"repo":            {value: "other"},
	"repo.path":       {value: "sub"},
	"password-secret": {value: "pw"},
	"volumes":         {value: "none"},
	"volumes.exclude": {value: "data"},
	"exclude":         {value: "*.tmp"},
	"exclude.0":       {value: "*.tmp"},
	"exclude-caches":  {value: "false"},

	"retention.last":      {value: "3"},
	"retention.hourly":    {value: "3"},
	"retention.daily":     {value: "3"},
	"retention.weekly":    {value: "3"},
	"retention.monthly":   {value: "3"},
	"retention.yearly":    {value: "3"},
	"retention.within":    {value: "30d"},
	"retention.keep-tags": {value: "keep"},

	"exec.pre":          {value: "true"},
	"exec.pre.timeout":  {base: map[string]string{"exec.pre": "true"}, value: "7m"},
	"exec.pre.user":     {base: map[string]string{"exec.pre": "true"}, value: "root"},
	"exec.post":         {value: "true"},
	"exec.post.timeout": {base: map[string]string{"exec.post": "true"}, value: "7m"},
	"exec.post.user":    {base: map[string]string{"exec.post": "true"}, value: "root"},

	"stop":     {value: "true"},
	"schedule": {value: "@hourly"},
	"tags":     {value: "a,b"},

	"notify.suppress":   {value: "true"},
	"notify.on-success": {value: "true"},

	"stream.db.command":  {value: "pg_dump"},
	"stream.db.filename": {base: map[string]string{"stream.db.command": "pg_dump"}, value: "db.sql"},
	"stream.db.user":     {base: map[string]string{"stream.db.command": "pg_dump"}, value: "postgres"},
	"stream.db.timeout":  {base: map[string]string{"stream.db.command": "pg_dump"}, value: "3m"},

	"verify":             {value: "true"},
	"verify.mode":        {base: map[string]string{"verify": "true"}, value: "container"},
	"verify.probe":       {base: map[string]string{"verify": "true"}, value: "true"},
	"verify.expect":      {base: map[string]string{"verify": "true"}, value: "ok"},
	"verify.timeout":     {base: map[string]string{"verify": "true"}, value: "3m"},
	"verify.image":       {base: map[string]string{"verify": "true"}, value: "img"},
	"verify.restore":     {base: map[string]string{"verify": "true"}, value: "psql"},
	"verify.ready":       {base: map[string]string{"verify": "true"}, value: "ready"},
	"verify.user":        {base: map[string]string{"verify": "true"}, value: "u"},
	"verify.data-engine": {base: map[string]string{"verify": "true"}, value: "postgres"},
	"verify.schedule":    {base: map[string]string{"verify": "true"}, value: "@daily"},
	"verify.env.FOO":     {base: map[string]string{"verify": "true"}, value: "bar"},

	"verify.include":        {base: map[string]string{"verify": "true"}, value: "/data/sub"},
	"verify.include-newest": {base: map[string]string{"verify": "true"}, value: "/data/20??-??-??"},
}

func guardConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.EnableExec = true
	cfg.EnableStop = true
	cfg.DefaultDestination = "local"
	return cfg
}

func guardContainer(labels map[string]string) runtime.Container {
	l := map[string]string{"ballast.enable": "true"}
	for k, v := range labels {
		l["ballast."+k] = v
	}
	return runtime.Container{
		ID: "c1", Name: "app", Labels: l,
		Mounts: []runtime.Mount{{
			Type: runtime.MountVolume, Name: "data",
			Source: "/var/lib/docker/volumes/data/_data", Destination: "/data",
		}},
	}
}

// discoverFn is Discover's shape, so the negative fixtures can swap in a
// discoverer that ignores a suffix.
type discoverFn func(runtime.Container, *config.Config) (*BackupSpec, []string, error)

func outcome(d discoverFn, cfg *config.Config, labels map[string]string) string {
	spec, _, err := d(guardContainer(labels), cfg)
	return fmt.Sprintf("%#v|%v", spec, err)
}

// docSuffixes reads the first column of the docs/LABELS.md table and returns
// the documented suffixes with the family placeholders made concrete.
func docSuffixes(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("../../docs/LABELS.md")
	if err != nil {
		t.Fatalf("read docs/LABELS.md: %v", err)
	}
	row := regexp.MustCompile("(?m)^\\| `([^`]+)` \\|")
	var out []string
	for _, m := range row.FindAllStringSubmatch(string(data), -1) {
		s := m[1]
		s = strings.Replace(s, "exclude.<n>", "exclude.0", 1)
		s = strings.Replace(s, "stream.<id>.", "stream.db.", 1)
		s = strings.Replace(s, "verify.env.<KEY>", "verify.env.FOO", 1)
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// acceptedSuffixes is the code's accepted set: the exact whitelist plus one
// concrete member of each family (stream.<id>.<field> expanded to the fields
// parseStreams accepts).
func acceptedSuffixes() []string {
	var out []string
	for s := range knownSuffixes {
		out = append(out, s)
	}
	out = append(out, "exclude.0", "verify.env.FOO")
	for _, f := range []string{"command", "filename", "user", "timeout"} {
		out = append(out, "stream.db."+f)
	}
	sort.Strings(out)
	return out
}

// suffixProblems is the guard itself. It returns one line per violation:
// accepted but undocumented, documented but not accepted, accepted without a
// probe, or accepted yet not consulted (setting it changes nothing).
func suffixProblems(accepted, documented []string, probes map[string]probe, d discoverFn, cfg *config.Config) []string {
	var problems []string
	acc, doc := map[string]bool{}, map[string]bool{}
	for _, s := range accepted {
		acc[s] = true
	}
	for _, s := range documented {
		doc[s] = true
	}
	for _, s := range accepted {
		if !doc[s] {
			problems = append(problems, "accepted but not in docs/LABELS.md: "+s)
		}
	}
	for _, s := range documented {
		if !acc[s] {
			problems = append(problems, "in docs/LABELS.md but not accepted: "+s)
		}
	}
	for _, s := range accepted {
		p, ok := probes[s]
		if !ok {
			problems = append(problems, "no probe for accepted suffix: "+s)
			continue
		}
		with := map[string]string{s: p.value}
		for k, v := range p.base {
			with[k] = v
		}
		if outcome(d, cfg, p.base) == outcome(d, cfg, with) {
			problems = append(problems, "accepted but never consulted: "+s)
		}
	}
	return problems
}

func TestLabelSuffixGuard(t *testing.T) {
	problems := suffixProblems(acceptedSuffixes(), docSuffixes(t), suffixProbes, Discover, guardConfig(t))
	for _, p := range problems {
		t.Error(p)
	}
}

// TestLabelSuffixGuardFamiliesClosed pins the open-ended families: only the
// documented shapes are accepted, so a typo inside a family is still flagged.
func TestLabelSuffixGuardFamiliesClosed(t *testing.T) {
	for _, s := range []string{"exclude.0", "exclude.12", "verify.env.FOO", "stream.db.command"} {
		if !recognizedFamily(s) {
			t.Errorf("recognizedFamily(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"exclude.foo", "exclude.", "verify.env.", "verifyenv.X", "streams.db.command", "retenton.last"} {
		if recognizedFamily(s) || knownSuffixes[s] {
			t.Errorf("%q accepted, want unknown", s)
		}
	}
}

// Negative fixtures: the guard must go red on each realistic bug.

func TestLabelSuffixGuardNegative_AcceptedButIgnored(t *testing.T) {
	// A suffix added to the whitelist and docs but never read by the code.
	knownSuffixes["phantom"] = true
	t.Cleanup(func() { delete(knownSuffixes, "phantom") })
	accepted := acceptedSuffixes()
	documented := append(docSuffixes(t), "phantom")
	probes := map[string]probe{"phantom": {value: "x"}}
	for k, v := range suffixProbes {
		probes[k] = v
	}
	got := suffixProblems(accepted, documented, probes, Discover, guardConfig(t))
	if !contains(got, "accepted but never consulted: phantom") {
		t.Fatalf("guard did not flag an ignored suffix; problems: %v", got)
	}
}

func TestLabelSuffixGuardNegative_ConsultDropped(t *testing.T) {
	// The code stops reading retention.last: wrap Discover so the suffix is
	// stripped before discovery sees it.
	d := func(c runtime.Container, cfg *config.Config) (*BackupSpec, []string, error) {
		delete(c.Labels, "ballast.retention.last")
		return Discover(c, cfg)
	}
	got := suffixProblems(acceptedSuffixes(), docSuffixes(t), suffixProbes, d, guardConfig(t))
	if !contains(got, "accepted but never consulted: retention.last") {
		t.Fatalf("guard did not flag a dropped consult; problems: %v", got)
	}
}

// TestLabelSuffixGuardNegative_IncludeSuffixes: for each partial-restore
// suffix, a discoverer that stops reading it is flagged, and a docs table
// without its row is flagged.
func TestLabelSuffixGuardNegative_IncludeSuffixes(t *testing.T) {
	cfg := guardConfig(t)
	for _, suffix := range []string{"verify.include", "verify.include-newest"} {
		d := func(c runtime.Container, cfg *config.Config) (*BackupSpec, []string, error) {
			delete(c.Labels, "ballast."+suffix)
			return Discover(c, cfg)
		}
		got := suffixProblems(acceptedSuffixes(), docSuffixes(t), suffixProbes, d, cfg)
		if !contains(got, "accepted but never consulted: "+suffix) {
			t.Errorf("%s: guard did not flag a dropped consult; problems: %v", suffix, got)
		}

		var docs []string
		for _, s := range docSuffixes(t) {
			if s != suffix {
				docs = append(docs, s)
			}
		}
		got = suffixProblems(acceptedSuffixes(), docs, suffixProbes, Discover, cfg)
		if !contains(got, "accepted but not in docs/LABELS.md: "+suffix) {
			t.Errorf("%s: guard did not flag a missing docs row; problems: %v", suffix, got)
		}

		probes := map[string]probe{}
		for k, v := range suffixProbes {
			if k != suffix {
				probes[k] = v
			}
		}
		got = suffixProblems(acceptedSuffixes(), docSuffixes(t), probes, Discover, cfg)
		if !contains(got, "no probe for accepted suffix: "+suffix) {
			t.Errorf("%s: guard did not flag a missing probe; problems: %v", suffix, got)
		}

		// Documented but dropped from the whitelist.
		knownSuffixes[suffix] = false
		delete(knownSuffixes, suffix)
		got = suffixProblems(acceptedSuffixes(), docSuffixes(t), suffixProbes, Discover, cfg)
		knownSuffixes[suffix] = true
		if !contains(got, "in docs/LABELS.md but not accepted: "+suffix) {
			t.Errorf("%s: guard did not flag a dropped whitelist entry; problems: %v", suffix, got)
		}
	}
}

func TestLabelSuffixGuardNegative_DocsDrift(t *testing.T) {
	cfg := guardConfig(t)
	// Accepted but undocumented.
	got := suffixProblems(acceptedSuffixes(), append(docSuffixes(t), "nope")[:len(docSuffixes(t))-1], suffixProbes, Discover, cfg)
	if len(got) == 0 {
		t.Fatal("guard did not flag a suffix missing from the docs")
	}
	// Documented but not accepted.
	got = suffixProblems(acceptedSuffixes(), append(docSuffixes(t), "ghost"), suffixProbes, Discover, cfg)
	if !contains(got, "in docs/LABELS.md but not accepted: ghost") {
		t.Fatalf("guard did not flag a documented-but-unaccepted suffix; problems: %v", got)
	}
}

func TestLabelSuffixGuardNegative_MissingProbe(t *testing.T) {
	probes := map[string]probe{}
	for k, v := range suffixProbes {
		if k != "tags" {
			probes[k] = v
		}
	}
	got := suffixProblems(acceptedSuffixes(), docSuffixes(t), probes, Discover, guardConfig(t))
	if !contains(got, "no probe for accepted suffix: tags") {
		t.Fatalf("guard did not flag a missing probe; problems: %v", got)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
