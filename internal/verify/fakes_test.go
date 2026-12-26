// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/core/runtime"
)

// fakeEngine is an in-memory backup engine: Snapshots returns a fixed list and
// Restore materializes a set of files (keyed by absolute path) under the
// restore target, so both files-mode and stream-restore mode can be exercised
// without a real repository.
type fakeEngine struct {
	snaps      []engine.Snapshot
	snapsErr   error                        // when set, Snapshots returns it (a repo open/list failure)
	files      map[string][]byte            // absolute source path -> content, laid down under Target
	snapFiles  map[string]map[string][]byte // the files of each snapshot by id, when they differ
	links      map[string]string            // symlinks in the snapshot, by their absolute path
	dirs       []string                     // empty folders Restore lays down beside files
	restoreErr error
	onRestore  func(engine.RestoreRequest) // runs once the files are there

	// List fault knobs (zero value injects nothing). listErr makes List fail;
	// listBlock makes it wait for its context to end and return that error, the
	// way a restic child killed by the verify timeout or a cancellation does;
	// onList runs on entry, so a test can cancel the parent context mid-listing.
	listErr   error
	listBlock bool
	onList    func()
	// listRaw, when set, is returned verbatim by List instead of the listing
	// derived from files, so a test can hand back nodes outside the directory.
	listRaw []engine.Node

	// Calls seen, so a test can assert what verify asked the engine for.
	listCalls int
	listDirs  []string
	restores  []engine.RestoreRequest
}

func (f *fakeEngine) Name() string { return "restic" }

func (f *fakeEngine) Version(context.Context) string { return "0.19.1" }

func (f *fakeEngine) Snapshots(context.Context, engine.Repo) ([]engine.Snapshot, error) {
	if f.snapsErr != nil {
		return nil, f.snapsErr
	}
	return f.snaps, nil
}

// List derives the directory listing from files: every file's ancestors are
// directories, and the entries directly under dir are returned.
func (f *fakeEngine) List(ctx context.Context, _ engine.Repo, _, dir string, each func(engine.Node)) error {
	f.listCalls++
	f.listDirs = append(f.listDirs, dir)
	if f.onList != nil {
		f.onList()
	}
	if f.listBlock {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.listErr != nil {
		return f.listErr
	}
	if f.listRaw != nil {
		for _, n := range f.listRaw {
			each(n)
		}
		return nil
	}
	seen := map[string]engine.Node{}
	for abs := range f.files {
		typ := "file"
		for p := abs; p != "/" && p != "."; p = path.Dir(p) {
			if path.Dir(p) == path.Clean(dir) {
				seen[p] = engine.Node{Name: path.Base(p), Type: typ, Path: p}
			}
			typ = "dir"
		}
	}
	var out []engine.Node
	for _, n := range seen {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	for _, n := range out {
		each(n)
	}
	return nil
}

// Restore lays down files under Target. With Include set it behaves like
// restic: a file is restored when any --include pattern matches it or one of
// its parent directories (path.Match, so an unescaped "[" is a pattern).
func (f *fakeEngine) Restore(_ context.Context, req engine.RestoreRequest) error {
	f.restores = append(f.restores, req)
	if f.restoreErr != nil {
		return f.restoreErr
	}
	files := f.files
	if f.snapFiles != nil {
		files = f.snapFiles[req.SnapshotID]
	}
	for abs, content := range files {
		if len(req.Include) > 0 && !includedBy(req.Include, abs) {
			continue
		}
		dst := filepath.Join(req.Target, abs)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			return err
		}
	}
	for _, dir := range f.dirs {
		if err := os.MkdirAll(filepath.Join(req.Target, dir), 0o755); err != nil {
			return err
		}
	}
	for abs, to := range f.links {
		dst := filepath.Join(req.Target, abs)
		if err := errors.Join(os.MkdirAll(filepath.Dir(dst), 0o755), os.Symlink(to, dst)); err != nil {
			return err
		}
	}
	if f.onRestore != nil {
		f.onRestore(req)
	}
	return nil
}

// includedBy reports whether any pattern matches abs or one of its ancestors.
func includedBy(patterns []string, abs string) bool {
	for p := abs; p != "/" && p != "."; p = path.Dir(p) {
		for _, pat := range patterns {
			if ok, err := path.Match(pat, p); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// execResult is a canned exec outcome the fake runtime returns for a command
// matched by substring.
type execResult struct {
	match  string
	stdout string
	exit   int
	hangs  bool // never ends, and is silent unless it has a stderr
	stderr string
}

// fakeRuntime satisfies runtime.Runtime, runtime.Provisioner, and
// runtime.NetworkInspector. Provisioning calls succeed and are recorded so a
// test can assert every created object was torn down. Exec dispatches on the
// command's content via the execs table.
type fakeRuntime struct {
	mu sync.Mutex

	container runtime.Container
	pullErr   error
	execs     []execResult

	// Provisioner fault knobs (zero value injects nothing), added for #680 so a
	// wiring test can force a create or a teardown-remove to fail and assert the
	// failure surfaces rather than being swallowed. A failed remove is NOT
	// recorded as removed, so leaked() reflects the object still being present.
	createNetErr, createVolErr, createContErr error
	removeNetErr, removeVolErr, removeContErr error

	// inspectPresent makes Inspect report a container still present (rather than
	// the default "no such container"), so the idempotent container teardown does
	// not treat a failed RemoveContainer as "already gone" and correctly surfaces
	// the removal failure.
	inspectPresent bool

	createdNets, createdVols, createdConts []string
	removedNets, removedVols, removedConts []string
	labels                                 map[string]map[string]string // of each container and network, by name

	onCreate func(name string)           // runs once a container or volume is there
	onExec   func(spec runtime.ExecSpec) // runs before a command
	stopped  bool                        // containers read "exited" and not "running"
	execErr  error                       // every Exec fails to start
	stdins   []string                    // what each command had on its stdin
	mounted  []string                    // where the newest container has its volumes
	noDrain  bool                        // commands end without reading their stdin
}

// List has the service's container and every throwaway that is there.
func (f *fakeRuntime) List(context.Context) ([]runtime.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := "running"
	if f.stopped {
		state = "exited"
	}
	out := []runtime.Container{f.container}
	for _, name := range f.createdConts {
		if !slices.Contains(f.removedConts, name) {
			out = append(out, runtime.Container{ID: name, Name: name, State: state, Labels: f.labels[name]})
		}
	}
	return out, nil
}

// label keeps the labels of an object that was created. f.mu is held.
func (f *fakeRuntime) label(name string, labels map[string]string) {
	if f.labels == nil {
		f.labels = map[string]map[string]string{}
	}
	f.labels[name] = labels
}
func (f *fakeRuntime) Inspect(_ context.Context, id string) (runtime.Container, error) {
	// Used by the idempotent container teardown when a remove errors: a "gone"
	// answer lets it treat the container as already removed. inspectPresent makes
	// it report the container as still present, so a genuine RemoveContainer
	// failure is not mistaken for an already-gone container and surfaces.
	f.mu.Lock()
	present := f.inspectPresent
	f.mu.Unlock()
	if present {
		return runtime.Container{ID: id, Name: id}, nil
	}
	return runtime.Container{}, fmt.Errorf("no such container %s", id)
}
func (f *fakeRuntime) Watch(context.Context) (<-chan runtime.Event, <-chan error) { return nil, nil }
func (f *fakeRuntime) Stop(context.Context, string, int) error                    { return nil }
func (f *fakeRuntime) Start(context.Context, string) error                        { return nil }
func (f *fakeRuntime) Kill(context.Context, string, string) error                 { return nil }
func (f *fakeRuntime) Restart(context.Context, string) error                      { return nil }
func (f *fakeRuntime) Close() error                                               { return nil }

func (f *fakeRuntime) Exec(_ context.Context, _ string, spec runtime.ExecSpec) (*runtime.ExecHandle, error) {
	if f.onExec != nil {
		f.onExec(spec)
	}
	if f.execErr != nil {
		return nil, f.execErr
	}
	// Drain any stdin (a dump import) to mimic the real adapter closing the
	// write side after copying. As there, a read error stays in here.
	if spec.Stdin != nil && !f.noDrain {
		in, _ := io.ReadAll(spec.Stdin)
		f.mu.Lock()
		f.stdins = append(f.stdins, string(in))
		f.mu.Unlock()
	}
	cmd := ""
	if len(spec.Cmd) > 0 {
		cmd = spec.Cmd[len(spec.Cmd)-1]
	}
	stdout, exit := "", 0
	for _, e := range f.execs {
		if e.match != "" && bytesContains(cmd, e.match) && e.hangs {
			return hangingHandle(e.stderr), nil
		}
		if e.match != "" && bytesContains(cmd, e.match) {
			stdout, exit = e.stdout, e.exit
			break
		}
	}
	return handleFor(stdout, exit), nil
}

func handleFor(stdout string, exit int) *runtime.ExecHandle {
	return &runtime.ExecHandle{
		Stdout: bytes.NewReader([]byte(stdout)),
		Wait: func() (int, error) {
			if exit != 0 {
				return exit, fmt.Errorf("exited %d", exit)
			}
			return 0, nil
		},
	}
}

// hangingHandle is a command that never ends by itself. As with the real
// runtime, closing the output of a silent one ends the read and not the Wait. One
// with a stderr writes to its stdout all the time. Closing that ends it, and its
// Wait then quotes the stderr.
func hangingHandle(stderr string) *runtime.ExecHandle {
	pr, pw := io.Pipe()
	if stderr == "" {
		return &runtime.ExecHandle{Stdout: pr, Wait: func() (int, error) { select {} }}
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			if _, err := pw.Write([]byte("row\n")); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return &runtime.ExecHandle{Stdout: pr, Wait: func() (int, error) {
		<-ended
		return 1, fmt.Errorf("exited 1: %s", stderr)
	}}
}

func bytesContains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

// Provisioner.

func (f *fakeRuntime) PullImage(context.Context, string) error { return f.pullErr }

func (f *fakeRuntime) CreateNetwork(_ context.Context, spec runtime.NetworkSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createNetErr != nil {
		return "", f.createNetErr
	}
	f.createdNets = append(f.createdNets, spec.Name)
	f.label(spec.Name, spec.Labels)
	return spec.Name, nil
}
func (f *fakeRuntime) RemoveNetwork(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeNetErr != nil {
		return f.removeNetErr
	}
	f.removedNets = append(f.removedNets, id)
	return nil
}
func (f *fakeRuntime) CreateVolume(_ context.Context, spec runtime.VolumeSpec) (string, error) {
	if f.onCreate != nil {
		defer f.onCreate(spec.Name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createVolErr != nil {
		return "", f.createVolErr
	}
	f.createdVols = append(f.createdVols, spec.Name)
	return spec.Name, nil
}
func (f *fakeRuntime) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeVolErr != nil {
		return f.removeVolErr
	}
	f.removedVols = append(f.removedVols, name)
	return nil
}
func (f *fakeRuntime) CreateContainer(_ context.Context, spec runtime.ContainerSpec) (string, error) {
	if f.onCreate != nil {
		defer f.onCreate(spec.Name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createContErr != nil {
		return "", f.createContErr
	}
	id := spec.Name
	f.createdConts = append(f.createdConts, id)
	f.label(id, spec.Labels)
	f.mounted = nil
	for _, m := range spec.Mounts {
		f.mounted = append(f.mounted, m.Destination)
	}
	return id, nil
}
func (f *fakeRuntime) RemoveContainer(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeContErr != nil {
		return f.removeContErr
	}
	f.removedConts = append(f.removedConts, id)
	return nil
}

// NetworkInspector.

func (f *fakeRuntime) ListNetworks(context.Context) ([]runtime.Network, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var nets []runtime.Network
	for _, n := range f.createdNets {
		if !slices.Contains(f.removedNets, n) {
			nets = append(nets, runtime.Network{Name: n, ID: n, Internal: true, Labels: f.labels[n]})
		}
	}
	return nets, nil
}

// leaked reports whether any created throwaway object was not later removed,
// the leak check every scenario asserts.
func (f *fakeRuntime) leaked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var leaks []string
	count := func(kind string, created, removed []string) {
		rem := map[string]int{}
		for _, r := range removed {
			rem[r]++
		}
		for _, c := range created {
			if rem[c] == 0 {
				leaks = append(leaks, kind+":"+c)
				continue
			}
			rem[c]--
		}
	}
	count("network", f.createdNets, f.removedNets)
	count("volume", f.createdVols, f.removedVols)
	count("container", f.createdConts, f.removedConts)
	return leaks
}

// fixedClock returns a clock that advances by step on each call, so durations
// come out deterministic and non-zero.
func fixedClock(start time.Time, step time.Duration) func() time.Time {
	cur := start
	return func() time.Time {
		t := cur
		cur = cur.Add(step)
		return t
	}
}
