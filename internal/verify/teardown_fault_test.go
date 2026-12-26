// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/core/runtime"
)

// containerModeFixture builds a passing container-mode verify: one named-volume
// mount to restore, an engine that materializes one restored file, and exec
// results that make the tar populate, the readiness poll, and the probe all
// succeed. A test then sets a fault knob on the returned runtime and asserts the
// failure surfaces. It is the shared setup for the #680 restore-sandbox
// provisioner fault tests.
func containerModeFixture(t *testing.T) (*discovery.BackupSpec, *fakeRuntime, *fakeEngine, string) {
	t.Helper()
	stateDir := t.TempDir()
	const dataDir = "/var/lib/docker/volumes/appdata/_data"

	eng := &fakeEngine{
		snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "app-db", Time: baseTime.Add(-time.Hour)}},
		files: map[string][]byte{dataDir + "/PG_VERSION": []byte("16\n")},
	}
	c := runtime.Container{
		ID:   "abc123def456",
		Name: "app-db",
		Mounts: []runtime.Mount{
			{Type: runtime.MountVolume, Name: "appdata", Source: dataDir, Destination: "/var/lib/postgresql/data"},
		},
	}
	rt := &fakeRuntime{
		container: c,
		execs: []execResult{
			{match: "tar -x", stdout: "", exit: 0},
			{match: "isready", stdout: "", exit: 0},
			{match: "count(*)", stdout: "5", exit: 0},
		},
	}
	spec := baseSpec("app-db", discovery.VerifySpec{
		Mode:       discovery.VerifyModeContainer,
		Image:      "postgres:16",
		DataEngine: "postgres",
		Ready:      "pg_isready -U app",
		Probe:      "psql -tAc 'select count(*) from users'",
		Expect:     "re:^[1-9][0-9]*$",
		Env:        map[string]string{"POSTGRES_PASSWORD": "boot"},
	})
	spec.Paths, spec.Sources = []string{dataDir}, []string{dataDir}
	return spec, rt, eng, stateDir
}

// --- teardown-remove faults: a failed removal of a scratch object must be
// recorded as a possible leak of restored data, never a silent success --------

// TestContainerMode_ScratchVolumeRemovalFailureSurfaces (#680): when the scratch
// volume holding a copy of restored production data cannot be removed, the
// verify record must report scratch_destroyed=false with the failure, so the
// leak is loud even though the probe itself passed.
func TestContainerMode_ScratchVolumeRemovalFailureSurfaces(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.removeVolErr = errors.New("volume busy")

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.Result != "pass" {
		t.Fatalf("probe should still pass; Result=%q reason=%q", v.Result, deref(v.Reason))
	}
	if v.ScratchDestroyed {
		t.Fatal("#680: a failed scratch-volume removal was recorded as fully destroyed (silent leak)")
	}
	if v.ScratchDestroyErr == nil || !strings.Contains(*v.ScratchDestroyErr, "volume") {
		t.Fatalf("#680: scratch_destroy_err does not name the volume removal failure: %v", deref(v.ScratchDestroyErr))
	}
}

// TestContainerMode_ScratchNetworkRemovalFailureSurfaces (#680): a failed
// removal of the isolated throwaway network is likewise recorded, not swallowed.
func TestContainerMode_ScratchNetworkRemovalFailureSurfaces(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.removeNetErr = errors.New("network in use")

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.ScratchDestroyed {
		t.Fatal("#680: a failed throwaway-network removal was recorded as fully destroyed (silent)")
	}
	if v.ScratchDestroyErr == nil || !strings.Contains(*v.ScratchDestroyErr, "network") {
		t.Fatalf("#680: scratch_destroy_err does not name the network removal failure: %v", deref(v.ScratchDestroyErr))
	}
}

// TestContainerMode_ThrowawayContainerRemovalFailureSurfaces (#680): a failed
// removal of the throwaway container surfaces when the container is still
// present. This exercises the idempotent teardown's "is it already gone?"
// branch: a genuine removal failure (container still present) must be surfaced,
// not mistaken for an already-removed container and swallowed.
func TestContainerMode_ThrowawayContainerRemovalFailureSurfaces(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.removeContErr = errors.New("container still running")
	rt.inspectPresent = true // the container is genuinely still there

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.ScratchDestroyed {
		t.Fatal("#680: a failed throwaway-container removal (container still present) was recorded as destroyed (silent leak)")
	}
	if v.ScratchDestroyErr == nil || !strings.Contains(*v.ScratchDestroyErr, "container") {
		t.Fatalf("#680: scratch_destroy_err does not name the container removal failure: %v", deref(v.ScratchDestroyErr))
	}
}

// --- create faults: a failed create of a sandbox object must surface as a
// non-pass verdict AND must not leak whatever was already created -------------

// TestContainerMode_CreateNetworkFailureSurfaces (#680): a failed isolated
// network create aborts the verify as inconclusive (never a silent pass) and
// leaks nothing, since nothing was created before it.
func TestContainerMode_CreateNetworkFailureSurfaces(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.createNetErr = errors.New("no address space")

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.Result != "inconclusive" {
		t.Fatalf("#680: a failed network create did not surface; Result=%q (want inconclusive)", v.Result)
	}
	if v.Reason == nil || !strings.Contains(*v.Reason, "network") {
		t.Fatalf("#680: reason does not name the network create failure: %v", deref(v.Reason))
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Fatalf("#680: leaked throwaway objects after a create-network failure: %v", leaks)
	}
}

// TestContainerMode_CreateVolumeFailureTearsDownNetwork (#680): a failed scratch
// volume create aborts as inconclusive, and the isolated network created just
// before it must still be torn down. This is the partial-create case where a
// silent leak would be easiest, so it is asserted directly: leaked() must be
// empty.
func TestContainerMode_CreateVolumeFailureTearsDownNetwork(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.createVolErr = errors.New("disk full")

	v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))

	if v.Result != "inconclusive" {
		t.Fatalf("#680: a failed volume create did not surface; Result=%q (want inconclusive)", v.Result)
	}
	if leaks := rt.leaked(); len(leaks) != 0 {
		t.Fatalf("#680: the network created before the volume-create failure leaked: %v", leaks)
	}
	if !v.ScratchDestroyed {
		t.Fatalf("#680: teardown of the already-created network did not complete: %v", deref(v.ScratchDestroyErr))
	}
}

// --- the sweep: what a crashed verify left goes, and nothing else ------------

// leftBehind plants a scratch directory, a container and a network that carry id,
// and the lock file of a verify that has ended when locked is set.
func leftBehind(t *testing.T, rt *fakeRuntime, stateDir, id string, locked bool) (dir string) {
	t.Helper()
	dir = filepath.Join(stateDir, "verify-scratch", "ballast-verify-"+id)
	if err := os.MkdirAll(filepath.Join(dir, "srv"), 0o700); err != nil {
		t.Fatal(err)
	}
	if locked {
		if err := os.WriteFile(dir+".lock", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.createdConts = append(rt.createdConts, "c-"+id)
	rt.createdNets = append(rt.createdNets, "n-"+id)
	rt.label("c-"+id, map[string]string{"ballast-verify": id})
	rt.label("n-"+id, map[string]string{"ballast-verify": id})
	return dir
}

// scratchNames is what lies beside the scratch directories, by name.
func scratchNames(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(stateDir, "verify-scratch"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A verify that starts while another one runs, at any point of it, takes nothing
// of it away, and still removes what a crashed one left.
func TestVerifyBesideARunningOne(t *testing.T) {
	for _, mode := range []discovery.VerifyMode{discovery.VerifyModeFiles, discovery.VerifyModeContainer} {
		for _, at := range []string{"restore", "volume", "populator", "tar", "container", "ready", "probe"} {
			if mode == discovery.VerifyModeFiles && at != "restore" {
				continue
			}
			t.Run(string(mode)+", at its "+at, func(t *testing.T) {
				spec, rt, eng, stateDir := containerModeFixture(t)
				rt.stopped = true // as a container is before its start, or once it has crashed
				if mode == discovery.VerifyModeFiles {
					file := filepath.Join(t.TempDir(), "srv", "a")
					eng.files = map[string][]byte{file: []byte("a")}
					stageManifest(t, stateDir, "app-db", "6ddbafdc", eng.files)
					spec = baseSpec("app-db", discovery.VerifySpec{Mode: mode})
					spec.Paths = []string{filepath.Dir(file)}
				}
				ran := false
				other := func() {
					if ran {
						return
					}
					ran = true
					before := slices.Concat(rt.removedConts, rt.removedNets)
					id := newULID()
					leftBehind(t, rt, stateDir, id, true)
					otherSpec, d := filesFixture(t, discovery.VerifySpec{Probe: "true"})
					d.Runtime, d.StateDir = rt, stateDir
					if v := mustRun(t, otherSpec, runtime.Container{}, d); v.Result != "pass" {
						t.Errorf("the other verify: %s %s", v.Result, deref(v.Reason))
					}
					got := slices.DeleteFunc(slices.Concat(rt.removedConts, rt.removedNets), func(name string) bool { return slices.Contains(before, name) })
					if !slices.Equal(got, []string{"c-" + id, "n-" + id}) {
						t.Errorf("the other verify removed %v, want what the crashed one left and nothing else", got)
					}
					for _, name := range scratchNames(t, stateDir) {
						if strings.Contains(name, id) {
							t.Errorf("%s of the crashed verify is still there", name)
						}
					}
				}
				if at == "restore" {
					eng.onRestore = func(engine.RestoreRequest) { other() }
				}
				rt.onCreate = func(name string) {
					if at == "volume" && strings.Contains(name, "-vol") || at == "populator" && strings.HasSuffix(name, "-pop") ||
						at == "container" && !strings.HasSuffix(name, "-pop") && !strings.Contains(name, "-vol") {
						other()
					}
				}
				rt.onExec = func(spec runtime.ExecSpec) {
					cmd := spec.Cmd[len(spec.Cmd)-1]
					if at == "tar" && strings.Contains(cmd, "tar -x") || at == "ready" && strings.Contains(cmd, "isready") || at == "probe" && strings.Contains(cmd, "count(*)") {
						other()
					}
				}

				v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
				if !ran {
					t.Fatal("the other verify never ran")
				}
				if v.Result != "pass" || !v.ScratchDestroyed {
					t.Errorf("the first verify: %s %s, scratch %v", v.Result, deref(v.Reason), deref(v.ScratchDestroyErr))
				}
				if left := scratchNames(t, stateDir); len(left) != 0 {
					t.Errorf("left in the scratch folder: %v", left)
				}
				if leaks := rt.leaked(); len(leaks) != 0 {
					t.Errorf("leaked: %v", leaks)
				}
			})
		}
	}
}

// What the sweep takes for left behind.
func TestSweepOfOneVerify(t *testing.T) {
	const long = "01ARZ3NDEKTSV4RRFFQ69G5FAV" // of 2016
	for _, tc := range []struct {
		name    string
		id      string // a verify that began a moment ago when empty
		lock    string // held, free, or none
		stopped bool
		fault   func(*fakeRuntime)
		gone    bool
		locked  bool // whether its lock file is there afterwards
		warns   bool // whether the log names its container
	}{
		{name: "it is running", lock: "held", stopped: true, locked: true},
		{name: "it is running since long ago", id: long, lock: "held", stopped: true, locked: true},
		{name: "it crashed", lock: "free", stopped: true, gone: true},
		{name: "it crashed, and its container goes on", lock: "free", gone: true},
		{name: "a release without lock files left it", id: long, lock: "none", stopped: true, gone: true},
		{name: "no lock file, and its container runs", id: long, lock: "none", warns: true},
		{name: "no lock file, and it began a moment ago", lock: "none", stopped: true},
		{name: "no lock file, it began a moment ago, and its container runs", lock: "none"},
		{name: "it is running since long ago, and so is its container", id: long, lock: "held", locked: true},
		{name: "not a verify id", id: "true", lock: "free", stopped: true, locked: true},
		{name: "an id that leads elsewhere", id: "../../elsewhere", lock: "none", stopped: true},
		{name: "a container cannot be removed", lock: "free", stopped: true, fault: func(rt *fakeRuntime) { rt.removeContErr = errors.New("busy") }, locked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, d := filesFixture(t, discovery.VerifySpec{})
			rt := d.Runtime.(*fakeRuntime)
			rt.stopped = tc.stopped
			var logs bytes.Buffer
			d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			if tc.id == "" {
				tc.id = newULID()
			}
			dir := leftBehind(t, rt, d.StateDir, tc.id, tc.lock != "none")
			if tc.lock == "held" {
				f, err := os.Open(dir + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fault != nil {
				tc.fault(rt)
			}
			if v := mustRun(t, spec, runtime.Container{}, d); v.Result != "pass" {
				t.Errorf("the verify that swept: %s %s", v.Result, deref(v.Reason))
			}
			_, err := os.Stat(dir)
			if got := []bool{os.IsNotExist(err), len(rt.removedConts) == 1, len(rt.removedNets) == 1}; tc.fault == nil && !slices.Equal(got, []bool{tc.gone, tc.gone, tc.gone}) {
				t.Errorf("folder, container and network gone: %v, want %v", got, tc.gone)
			}
			if _, err := os.Stat(dir + ".lock"); (err == nil) != tc.locked {
				t.Errorf("its lock file: %v, want it there: %v", err, tc.locked)
			}
			if named := strings.Contains(logs.String(), "level=WARN") && strings.Contains(logs.String(), "c-"+tc.id) && strings.Contains(logs.String(), "2016-"); tc.fault == nil && (named != tc.warns || !tc.warns && logs.Len() > 0) {
				t.Errorf("the log names the container and when it began: %v, want %v, and nothing else: %s", named, tc.warns, logs.String())
			}
		})
	}
}

// What a verify could not tear down is taken up by the next one, though it is
// young and its container still runs.
func TestFailedTeardownIsFinishedByTheNextVerify(t *testing.T) {
	spec, rt, eng, stateDir := containerModeFixture(t)
	rt.removeContErr, rt.inspectPresent = errors.New("the engine does not answer"), true
	if v := mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir)); v.ScratchDestroyed || len(scratchNames(t, stateDir)) != 1 {
		t.Fatalf("scratch destroyed: %v, left in the scratch folder: %v, want the lock file alone", v.ScratchDestroyed, scratchNames(t, stateDir))
	}
	rt.removeContErr, rt.inspectPresent = nil, false
	mustRun(t, spec, rt.container, baseDeps(eng, rt, stateDir))
	if leaks, left := rt.leaked(), scratchNames(t, stateDir); len(leaks) != 0 || len(left) != 0 {
		t.Errorf("leaked %v, and %v in the scratch folder", leaks, left)
	}
}

// A verify whose process is killed holds its lock no longer, though a command it
// had started goes on. The next verify removes its copy of the data.
func TestKilledVerifyIsSwept(t *testing.T) {
	const env = "BALLAST_TEST_KILLED_VERIFY"
	if stateDir := os.Getenv(env); stateDir != "" { // the process that gets killed
		file := filepath.Join(stateDir, "srv", "a")
		eng := &fakeEngine{snaps: []engine.Snapshot{{ID: "6ddbafdc", Host: "svc", Time: baseTime}}, files: map[string][]byte{file: []byte("a")}}
		spec := baseSpec("svc", discovery.VerifySpec{Mode: discovery.VerifyModeFiles, Probe: "echo $$ >'" + stateDir + "/began'; exec sleep 60"})
		_, _ = Run(context.Background(), spec, runtime.Container{}, "latest", baseDeps(eng, &fakeRuntime{}, stateDir))
		return
	}

	spec, d := filesFixture(t, discovery.VerifySpec{})
	killed := exec.Command(os.Args[0], "-test.run=^TestKilledVerifyIsSwept$")
	killed.Env = append(os.Environ(), env+"="+d.StateDir)
	if err := killed.Start(); err != nil {
		t.Fatal(err)
	}
	var pid []byte
	for end := time.Now().Add(30 * time.Second); len(pid) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		pid, _ = os.ReadFile(filepath.Join(d.StateDir, "began"))
	}
	defer func() { _ = exec.Command("kill", "-9", strings.TrimSpace(string(pid))).Run() }()

	mustRun(t, spec, runtime.Container{}, d)
	if left := scratchNames(t, d.StateDir); len(left) != 2 {
		t.Errorf("in the scratch folder while the first verify runs: %v, want its folder and its lock file", left)
	}
	_ = killed.Process.Kill()
	_ = killed.Wait()
	if err := exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run(); err != nil {
		t.Fatalf("precondition: the probe of the killed verify has ended too: %v", err)
	}
	if v := mustRun(t, spec, runtime.Container{}, d); v.Result != "pass" {
		t.Errorf("the next verify: %s %s", v.Result, deref(v.Reason))
	}
	if left := scratchNames(t, d.StateDir); len(left) != 0 {
		t.Errorf("left in the scratch folder: %v", left)
	}
}
