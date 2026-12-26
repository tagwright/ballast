// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

//go:build integration

// Live end-to-end verify tests. Excluded from the normal "go test ./..." run
// (the //go:build integration tag). They require a real Docker socket, a real
// restic binary on PATH, and outbound network to pull postgres and nginx
// images, so they are run only by test/integration and skip cleanly when the
// socket or restic is absent. The TestRealRestic* tests need restic alone, no
// socket or network.
//
// Every throwaway object these tests create is prefixed "ballast-verify-itest"
// and torn down by the verify code under test; nothing here ever touches a
// container, volume, or network outside that prefix, so a running stack is
// never disturbed.
package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/manifest"
	"github.com/tagwright/ballast/internal/orchestrator"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/secret"
	"github.com/tagwright/core/runtime"
)

const itestSocket = "/var/run/docker.sock"

func requireSocket(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(itestSocket); err != nil {
		t.Skipf("no Docker socket at %s: %v", itestSocket, err)
	}
}

func requireRestic(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not on PATH")
	}
}

func requireLive(t *testing.T) {
	t.Helper()
	requireSocket(t)
	requireRestic(t)
}

// seedRepo initializes a throwaway restic repository in a temp dir and returns
// the engine and repo bound to it.
func seedRepo(t *testing.T) (*engine.Restic, engine.Repo) {
	t.Helper()
	dir := t.TempDir()
	pw := "ballast-verify-itest-password"
	repo := engine.Repo{URL: dir, Password: func() (string, error) { return pw, nil }}
	eng := engine.NewRestic("")
	if err := eng.EnsureRepo(context.Background(), repo); err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	return eng, repo
}

func itestDeps(eng verifyEngine, rt runtime.Runtime, repo engine.Repo) Deps {
	return Deps{
		Runtime:     rt,
		Engine:      eng,
		Repo:        repo,
		StateDir:    "",
		HostID:      "h_9c1a2b7e8d4c5f00",
		Version:     "00.01.00b1",
		RuntimeName: "docker",
		Trigger:     "manual",
		NamePrefix:  "ballast-verify-itest",
	}
}

// verifyEngine is the local alias for the engine capability verify needs, so
// the concrete *engine.Restic can be handed in.
type verifyEngine = Engine

// TestLiveStreamRestorePostgres backs up a tiny SQL dump as a stream snapshot,
// then verifies it restores into a throwaway postgres and a row-count probe
// passes.
func TestLiveStreamRestorePostgres(t *testing.T) {
	requireLive(t)
	eng, repo := seedRepo(t)

	dump := "CREATE TABLE users (id int);\nINSERT INTO users VALUES (1),(2),(3);\n"
	if _, err := eng.Backup(context.Background(), engine.BackupRequest{
		Repo:          repo,
		Host:          "app-db",
		Tags:          []string{"ballast", "stream=db"},
		Stdin:         strings.NewReader(dump),
		StdinFilename: "db.sql",
	}); err != nil {
		t.Fatalf("seed stream backup: %v", err)
	}

	rt := runtime.NewDocker(itestSocket)
	defer rt.Close()

	spec := &discovery.BackupSpec{
		Service: "app-db", ContainerID: "n/a", ContainerName: "app-db",
		Destination: "local", RepoPath: "app-db",
		Verify: discovery.VerifySpec{
			Configured: true,
			Mode:       discovery.VerifyModeStreamRestore,
			Image:      "postgres:16-alpine",
			DataEngine: "postgres",
			Restore:    "psql -v ON_ERROR_STOP=1 -U postgres",
			Ready:      "pg_isready -U postgres",
			Probe:      "psql -U postgres -tAc 'select count(*) from users'",
			Expect:     "re:^[1-9][0-9]*$",
			User:       "postgres",
			Env: map[string]string{
				"POSTGRES_PASSWORD":         "verify",
				"POSTGRES_HOST_AUTH_METHOD": "trust",
			},
			Timeout: 5 * time.Minute,
		},
	}

	v, err := Run(context.Background(), spec, runtime.Container{}, "latest", itestDeps(eng, rt, repo))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Logf("stream-restore result=%s reason=%v rows=%d id=%s", v.Result, v.Reason, v.Checked["rows"], v.VerifyID)
	if v.Result != "pass" {
		t.Fatalf("stream-restore did not pass: result=%s reason=%v", v.Result, deref(v.Reason))
	}
	if v.Checked["rows"] != 3 {
		t.Errorf("checked.rows = %d, want 3", v.Checked["rows"])
	}
	if !v.ScratchDestroyed {
		t.Errorf("scratch not destroyed: %v", deref(v.ScratchDestroyErr))
	}
	if !v.Environment.NetworkIsolated {
		t.Errorf("throwaway network was not recorded isolated")
	}
	assertNoItestLeftovers(t, rt)
}

// TestLiveContainerModeNginx backs up a directory of static files, then
// verifies it restores into a fresh scratch volume mounted into a throwaway
// nginx, and a probe inside the container reads the restored file.
func TestLiveContainerModeNginx(t *testing.T) {
	requireLive(t)
	eng, repo := seedRepo(t)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "marker"), []byte("hello-verify"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Backup(context.Background(), engine.BackupRequest{
		Repo: repo, Host: "web", Tags: []string{"ballast", "fs"}, Paths: []string{src},
	}); err != nil {
		t.Fatalf("seed fs backup: %v", err)
	}

	rt := runtime.NewDocker(itestSocket)
	defer rt.Close()

	container := runtime.Container{
		ID: "web", Name: "web",
		Mounts: []runtime.Mount{
			{Type: runtime.MountVolume, Name: "webdata", Source: src, Destination: "/usr/share/nginx/html"},
		},
	}
	spec := &discovery.BackupSpec{
		Service: "web", ContainerID: "web", ContainerName: "web",
		Destination: "local", RepoPath: "web",
		Paths: []string{src}, Sources: []string{src},
		Verify: discovery.VerifySpec{
			Configured: true,
			Mode:       discovery.VerifyModeContainer,
			Image:      "nginx:alpine",
			DataEngine: "files",
			Ready:      "test -f /usr/share/nginx/html/marker",
			Probe:      "cat /usr/share/nginx/html/marker",
			Expect:     "hello-verify",
			Timeout:    5 * time.Minute,
		},
	}

	v, err := Run(context.Background(), spec, container, "latest", itestDeps(eng, rt, repo))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Logf("container result=%s reason=%v id=%s", v.Result, v.Reason, v.VerifyID)
	if v.Result != "pass" {
		t.Fatalf("container mode did not pass: result=%s reason=%v", v.Result, deref(v.Reason))
	}
	if !v.ScratchDestroyed {
		t.Errorf("scratch not destroyed: %v", deref(v.ScratchDestroyErr))
	}
	assertNoItestLeftovers(t, rt)
}

// TestLiveDiscoverBackupThenVerifySameRepo is the end-to-end guard against a
// verify that looks in another repository than the one the backup wrote. It drives
// a real restic backup and a real restic verify off discovery of the SAME labelled
// container, and asserts the verify targets the repository
// the backup wrote (equal repo_id) and finds the snapshot the backup produced
// (equal, non-null snapshot_id). The other verify itests hand-seed the
// repository and hand-build the BackupSpec, so they never exercise discovery ->
// repoID -> BuildRepo on both sides and cannot catch a verify against a service
// that was never backed up -- the bug this caught, where verify listed a
// repo that the backup never created and mislabelled the resulting restic error.
//
// Files mode is used so no image is pulled: a files-mode verify never execs into
// the source container, and a files-mode backup with no stop or hooks never
// touches the runtime, so the source container needs no live instance -- its
// labels and single bind mount are read exactly as the CLI's per-container
// discovery loop reads each container rt.List returns.
func TestLiveDiscoverBackupThenVerifySameRepo(t *testing.T) {
	requireLive(t)

	stateDir := t.TempDir()
	repoDir := t.TempDir()

	// A real host directory of data to back up. HostRoots maps it to itself: the
	// test process runs on the host (not inside a mount namespace), so discovery
	// resolves the container's bind mount straight to this real path.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "marker"), []byte("verify-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	const master = "synthetic-itest-master-for-hkdf-derivation-0001" // >= 32 bytes, non-secret
	resolver := func(name string) (string, error) {
		if name == secret.MasterSecretName {
			return master, nil
		}
		return "", fmt.Errorf("no such secret %q", name)
	}

	cfg := &config.Config{
		DefaultDestination: "local",
		Destinations:       map[string]config.Destination{"local": {URL: repoDir}},
		HostRoots:          map[string]string{srcDir: srcDir},
		StateDir:           stateDir,
		Retention:          "last=10", // keep the fresh snapshot; never prune it out from under verify
	}

	container := runtime.Container{
		ID:   "itest-src",
		Name: "itest-src",
		Labels: map[string]string{
			"ballast.enable":      "true",
			"ballast.name":        "e2e-files",
			"ballast.verify.mode": "files",
		},
		Mounts: []runtime.Mount{
			{Type: runtime.MountBind, Source: srcDir, Destination: "/data"},
		},
	}

	// Discover independently for the backup and for the verify, the way the two
	// commands each run their own discovery pass. A regression that resolves the
	// same container to different services or repo paths on the two sides surfaces
	// here as a repo_id or snapshot_id mismatch.
	backupSpec := discoverOne(t, container, cfg)
	verifySpec := discoverOne(t, container, cfg)

	rt := runtime.NewDocker(itestSocket)
	defer rt.Close()
	eng := engine.NewRestic("")

	if err := orchestrator.RunBackup(context.Background(), backupSpec, orchestrator.Deps{
		Runtime:  rt,
		Engine:   eng,
		Config:   cfg,
		Resolver: resolver,
		StateDir: stateDir,
		HostID:   "h_9c1a2b7e8d4c5f00",
		Version:  "00.01.00b1",
		Trigger:  "manual",
	}); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}

	runRec := readLatestRunRecord(t, stateDir, backupSpec.Service)
	if runRec.SnapshotID == nil || *runRec.SnapshotID == "" {
		t.Fatalf("backup wrote no snapshot_id in its run record")
	}

	repo, err := orchestrator.BuildRepo(verifySpec, cfg, resolver)
	if err != nil {
		t.Fatalf("BuildRepo for verify: %v", err)
	}
	v, err := Run(context.Background(), verifySpec, container, "latest", Deps{
		Runtime:     rt,
		Engine:      eng,
		Repo:        repo,
		StateDir:    stateDir,
		HostID:      "h_9c1a2b7e8d4c5f00",
		Version:     "00.01.00b1",
		RuntimeName: "docker",
		Trigger:     "manual",
		NamePrefix:  "ballast-verify-itest",
	})
	if err != nil {
		t.Fatalf("verify Run: %v", err)
	}
	t.Logf("verify result=%s reason=%v repo_id=%s snapshot_id=%v", v.Result, deref(v.Reason), v.RepoID, v.SnapshotID)

	// The core of it: verify must target the repository the backup wrote and find
	// its snapshot. A service-resolution mismatch (verify pointed at a repo that
	// was never backed up) breaks one or both of these.
	if v.RepoID != runRec.RepoID {
		t.Errorf("verify repo_id %q != backup repo_id %q: verify targeted a different repository than the backup wrote", v.RepoID, runRec.RepoID)
	}
	if v.SnapshotID == nil {
		t.Fatalf("verify resolved no snapshot: result=%s reason=%v -- what a verify of a service that was never backed up looks like", v.Result, deref(v.Reason))
	}
	if *v.SnapshotID != *runRec.SnapshotID {
		t.Errorf("verify snapshot_id %q != backup snapshot_id %q", *v.SnapshotID, *runRec.SnapshotID)
	}
	// With both sides agreeing on repo and snapshot, the files-mode manifest
	// comparison should pass too; a non-pass here is a real regression.
	if v.Result != "pass" {
		t.Errorf("verify did not pass: result=%s reason=%v", v.Result, deref(v.Reason))
	}
}

// discoverOne resolves the single BackupSpec for c under cfg, the same
// translation the CLI's per-container discovery loop applies to each container
// rt.List returns.
func discoverOne(t *testing.T, c runtime.Container, cfg *config.Config) *discovery.BackupSpec {
	t.Helper()
	spec, _, err := discovery.Discover(c, cfg)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if spec == nil {
		t.Fatal("container was not discovered (ballast.enable missing?)")
	}
	return spec
}

// readLatestRunRecord loads the run record the orchestrator wrote for service
// under stateDir. The itest produces exactly one.
func readLatestRunRecord(t *testing.T, stateDir, service string) *record.Run {
	t.Helper()
	dir := filepath.Join(stateDir, "runs", service)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read run records dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatalf("read run record: %v", rerr)
		}
		var rr record.Run
		if err := json.Unmarshal(data, &rr); err != nil {
			t.Fatalf("unmarshal run record: %v", err)
		}
		return &rr
	}
	t.Fatalf("no run record written under %s", dir)
	return nil
}

// assertNoItestLeftovers fails if any ballast-verify-itest container or network
// survived the teardown, the leak check that a copy of restored data was not
// left behind. It queries the runtime directly rather than shelling out.
func assertNoItestLeftovers(t *testing.T, rt runtime.Runtime) {
	t.Helper()
	ctx := context.Background()
	if conts, err := rt.List(ctx); err == nil {
		for _, c := range conts {
			if strings.Contains(c.Name, "ballast-verify-itest") {
				t.Errorf("leftover throwaway container: %s (%s)", c.Name, c.State)
			}
		}
	} else {
		t.Logf("container leftover check: %v", err)
	}
	if insp, ok := rt.(runtime.NetworkInspector); ok {
		if nets, err := insp.ListNetworks(ctx); err == nil {
			for _, n := range nets {
				if strings.Contains(n.Name, "ballast-verify-itest") {
					t.Errorf("leftover throwaway network: %s", n.Name)
				}
			}
		}
	}
}

// --- partial restore against real restic (restic only, no Docker socket) ------

// resticPSC backs up a psc-shaped tree with real restic and links a manifest of
// it to the snapshot, as a backup of /backups does. The tree: three dated
// nights (the newest with two files), a pull.log, and a folder whose name holds
// every character restic reads as pattern syntax.
type resticPSC struct {
	eng      *engine.Restic
	repo     engine.Repo
	root     string
	stateDir string
	snapID   string
}

const resticOddName = "2026-12-26 [a]*?"

func newResticPSC(t *testing.T) *resticPSC {
	t.Helper()
	requireRestic(t)
	eng, repo := seedRepo(t)
	root := filepath.Join(t.TempDir(), "backups")
	for rel, content := range map[string]string{
		"2026-12-22/psc-db.dump":       "dump 22",
		"2026-12-23/psc-db.dump":       "dump 23",
		"2026-12-24/psc-db.dump":       "dump 24",
		"2026-12-24/summary.txt":       "summary 24",
		"pull.log":                     "pulled",
		resticOddName + "/psc-db.dump": "odd dump",
		resticOddName + "/notes.txt":   "odd notes",
		"2026-12-2/other.txt":          "a prefix sibling",
	} {
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := eng.Backup(context.Background(), engine.BackupRequest{Repo: repo, Host: "psc", Tags: []string{"ballast"}, Paths: []string{root}})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	stateDir := t.TempDir()
	h, err := manifest.Build(context.Background(), manifest.Backup{Roots: []string{root}}, filepath.Join(stateDir, "manifests", "psc", "run1.json"))
	if err != nil {
		t.Fatalf("manifest.Build: %v", err)
	}
	snap := res.SnapshotID
	if _, err := record.Write(stateDir, &record.Run{
		Record: record.RecordType, RunID: "run1", Service: "psc", SnapshotID: &snap,
		Manifest: &record.Manifest{Entries: h.Entries, Bytes: h.Bytes, Digest: h.Digest, Location: h.Location},
	}); err != nil {
		t.Fatalf("record.Write: %v", err)
	}
	return &resticPSC{eng: eng, repo: repo, root: root, stateDir: stateDir, snapID: snap}
}

func (p *resticPSC) verify(t *testing.T, v discovery.VerifySpec) *record.Verify {
	t.Helper()
	v.Mode, v.Configured, v.Timeout = discovery.VerifyModeFiles, true, 2*time.Minute
	spec := &discovery.BackupSpec{
		Service: "psc", ContainerID: "n/a", ContainerName: "psc", Destination: "local", RepoPath: "psc",
		Paths: []string{p.root}, Verify: v,
	}
	rt := &fakeRuntime{container: runtime.Container{ID: "n/a", Name: "psc"}}
	d := itestDeps(p.eng, rt, p.repo)
	d.StateDir = p.stateDir
	out, err := Run(context.Background(), spec, rt.container, "latest", d)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return out
}

// TestRealResticPartialNewest restores only the newest night with real restic:
// the pass counts that night's two files, restored.items is the one snapshot
// path, and extra is 0, so nothing else reached scratch.
func TestRealResticPartialNewest(t *testing.T) {
	p := newResticPSC(t)
	v := p.verify(t, discovery.VerifySpec{
		IncludeNewest: "/backups", IncludeNewestPattern: "20??-??-??", IncludeSnapshotPath: p.root,
	})
	if v.Result != "pass" {
		t.Fatalf("Result=%q code=%q reason=%q", v.Result, deref(v.ReasonCode), deref(v.Reason))
	}
	want := filepath.Join(p.root, "2026-12-24")
	if !reflect.DeepEqual(v.Restored.Items, []string{want}) {
		t.Errorf("restored.items = %v, want [%s]", v.Restored.Items, want)
	}
	mc := v.ManifestCompare
	if mc == nil || mc.Extra != 0 || mc.EntriesExpected != 2 || mc.EntriesMatched != 2 || v.Checked["files"] != 2 {
		t.Errorf("manifest_compare=%+v checked=%v, want 2 matched and extra 0", mc, v.Checked)
	}
	if v.Dataset != "psc (files: partial, /backups/2026-12-24)" {
		t.Errorf("dataset = %q", v.Dataset)
	}
}

// TestRealResticPartialBracketFolder is criterion 4 with real restic: a folder
// whose name holds *, ?, [ and a space restores literally through the escaped
// include, and only it is restored.
func TestRealResticPartialBracketFolder(t *testing.T) {
	p := newResticPSC(t)
	v := p.verify(t, discovery.VerifySpec{
		Include: "/backups/" + resticOddName, IncludeSnapshotPath: filepath.Join(p.root, resticOddName),
	})
	if v.Result != "pass" {
		t.Fatalf("Result=%q code=%q reason=%q", v.Result, deref(v.ReasonCode), deref(v.Reason))
	}
	mc := v.ManifestCompare
	if mc == nil || mc.Extra != 0 || mc.EntriesExpected != 2 || mc.EntriesMatched != 2 {
		t.Errorf("manifest_compare=%+v, want the odd folder's 2 files and extra 0", mc)
	}
	if want := []string{filepath.Join(p.root, resticOddName)}; !reflect.DeepEqual(v.Restored.Items, want) {
		t.Errorf("restored.items = %v, want %v", v.Restored.Items, want)
	}
}

// TestRealResticPartialNoMatch: a pattern that matches nothing in the real
// snapshot is inconclusive other, with no scratch dir made.
func TestRealResticPartialNoMatch(t *testing.T) {
	p := newResticPSC(t)
	v := p.verify(t, discovery.VerifySpec{
		IncludeNewest: "/backups", IncludeNewestPattern: "19??-??-??", IncludeSnapshotPath: p.root,
	})
	if v.Result != "inconclusive" || deref(v.ReasonCode) != "other" || len(v.Restored.Items) != 0 {
		t.Errorf("Result=%q code=%q items=%v reason=%q", v.Result, deref(v.ReasonCode), v.Restored.Items, deref(v.Reason))
	}
	if _, err := os.Stat(filepath.Join(p.stateDir, "verify-scratch")); !os.IsNotExist(err) {
		t.Errorf("a scratch dir was made for a verify that selected nothing (stat err=%v)", err)
	}
}
