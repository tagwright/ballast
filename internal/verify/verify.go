// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// DESIGN GUARDRAIL (patent): do not add a shared library or cache of common
// base images with automatic select-the-closest-match ("most similar
// template") behavior as a verify-time speed optimization. That specific
// mechanism (counting how often container types recur, gating on a
// popularity threshold, consulting a persistent shared central repository of
// pre-built restore-container templates, and substituting the closest match
// when the popular template is missing) is claim 1 of an active patent,
// US10678656B2 (Kyndryl, expires 2033-06-01). ballast verify does none of
// that today: every mode restores the ACTUAL backed-up artifact into a fresh
// throwaway container and probes it, which is the safe design and must stay
// that way. If restore drills ever feel slow, treat a template cache as a
// legal question before an engineering one. The full write-up lives in the
// wiki page billet/Patent and Competitor Follow-up.

// Package verify implements `ballast verify`: it restores a snapshot to a
// throwaway location, runs the service's probe, and proves the backup is
// restorable, then emits a ballast.verify.v1 record. It is the GPL heart of the
// Billet product.
//
// It handles a COPY of production data and spawns throwaway containers, so it
// is the most sensitive path in ballast and is built defensively:
//
//   - The live service and its real volumes are never touched. Every restored
//     byte lands in fresh scratch (a scratch directory or fresh named volumes)
//     that this package created.
//   - A throwaway container is ALWAYS placed on core's isolated (internal)
//     network, so a restored copy has no route to production or the internet.
//   - Teardown is reliable on every exit path (success, probe failure, restore
//     failure, timeout, cancellation, or panic): the throwaway container, its
//     scratch volumes, the isolated network, and the scratch directory are all
//     removed, and the record reports whether they were. A leaked scratch copy
//     of production data is recorded as such.
//   - Every throwaway object is labelled so an orphan sweep can find and remove
//     leftovers from a crashed prior run.
//
// The code is engine agnostic: probe, image, restore command, and data_engine
// are free strings supplied by the operator, and mode is the only closed enum.
// Nothing here special-cases a database engine.
package verify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/ulid"
	"github.com/tagwright/core/runtime"
)

// cleanupTimeout bounds the detached teardown that runs after the verify
// finishes, times out, or is cancelled, so cleanup never hangs forever.
const cleanupTimeout = 90 * time.Second

// Engine is the subset of the backup engine verify drives: it restores a
// snapshot, lists snapshots to resolve one, and lists a directory in a snapshot
// to select a partial restore. Kept small so a fake satisfies
// it in tests. An engine that also reports a version (via a Version method) has
// it recorded as provenance.
type Engine interface {
	Restore(ctx context.Context, req engine.RestoreRequest) error
	List(ctx context.Context, repo engine.Repo, snapshotID, dir string, each func(engine.Node)) error
	Snapshots(ctx context.Context, repo engine.Repo) ([]engine.Snapshot, error)
	Name() string
}

// Deps are the collaborators Run needs.
type Deps struct {
	Runtime runtime.Runtime
	Engine  Engine
	Repo    engine.Repo

	Logger   *slog.Logger
	StateDir string // where the verify record is written; empty disables the write
	HostID   string
	Version  string

	// HostRoots is the host_roots of the config. A mount that is a symlink is
	// looked up through it when nothing says where its data was at the backup.
	HostRoots map[string]string

	RuntimeName string  // "docker" or "podman", for the record's runtime discriminator
	Trigger     string  // schedule, manual, event, remote
	RequestedBy *string // remote requester identity, nil otherwise

	// TimeoutOverride, when non-nil, replaces spec.Verify.Timeout as the
	// wall-clock bound for this one invocation (and the timeout_ms the record
	// reports). Nil leaves the label value (or its 10m default) in force, so an
	// unset override is byte-for-byte the prior behavior.
	TimeoutOverride *time.Duration

	// NamePrefix prefixes every throwaway object name. Defaults to
	// "ballast-verify". Integration tests set it to "ballast-verify-itest" so
	// their objects are unmistakable and never collide with a real verify.
	NamePrefix string

	// Now is the clock, overridable in tests. Defaults to time.Now.
	Now func() time.Time

	// JSON emits the verify record on Stdout in addition to writing it under
	// StateDir. Stdout defaults to os.Stdout.
	JSON   bool
	Stdout io.Writer
}

func (d Deps) withDefaults() Deps {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.RuntimeName == "" {
		d.RuntimeName = "docker"
	}
	if d.Trigger == "" {
		d.Trigger = "manual"
	}
	if d.NamePrefix == "" {
		d.NamePrefix = "ballast-verify"
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	return d
}

// teardown accumulates cleanup actions and runs them last-in-first-out, so a
// container is always removed before the volumes and network it holds.
type teardown struct {
	actions []func(context.Context) error
}

func (t *teardown) add(f func(context.Context) error) { t.actions = append(t.actions, f) }

func (t *teardown) run(ctx context.Context) error {
	var errs []error
	for i := len(t.actions) - 1; i >= 0; i-- {
		if err := t.actions[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// run holds the state of a single verify invocation.
type run struct {
	d         Deps
	spec      *discovery.BackupSpec
	container runtime.Container
	log       *slog.Logger

	v  *record.Verify
	td *teardown

	parentCtx context.Context
	vctx      context.Context // parentCtx bounded by verify.timeout

	timeout    time.Duration // effective wall clock: the label value, or Deps.TimeoutOverride when set
	scratchDir string
	lock       *os.File // held while anything of this verify exists, see takeLock
}

// Run verifies snapshotReq (an id or "latest") of spec's repository per spec's
// verify configuration, and returns the ballast.verify.v1 record it produced.
// The returned error is non-nil only for a failure to build or persist the
// record itself; the verify's own verdict (pass, fail, inconclusive) lives in
// the record's Result, which the caller maps to an exit status. The container
// argument supplies the service's volume mounts for container mode.
func Run(ctx context.Context, spec *discovery.BackupSpec, container runtime.Container, snapshotReq string, d Deps) (*record.Verify, error) {
	d = d.withDefaults()
	started := d.Now()

	r := &run{
		d:         d,
		spec:      spec,
		container: container,
		log:       d.Logger,
		td:        &teardown{},
		parentCtx: ctx,
	}
	r.timeout = spec.Verify.Timeout
	if d.TimeoutOverride != nil {
		r.timeout = *d.TimeoutOverride
	}
	r.v = r.baseRecord(snapshotReq, started)

	// Sweep leftovers from any crashed prior run before creating our own.
	r.sweepOrphans(ctx)

	vctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	r.vctx = vctx

	func() {
		defer r.teardownAll()
		defer r.recoverPanic()
		r.dispatch()
	}()

	r.finalize(started)
	err := r.persist()
	return r.v, err
}

// dispatch runs the mechanism spec.Verify.Mode selects.
func (r *run) dispatch() {
	switch r.spec.Verify.Mode {
	case discovery.VerifyModeFiles:
		r.runFiles()
	case discovery.VerifyModeContainer:
		r.runContainer()
	case discovery.VerifyModeStreamRestore:
		r.runStreamRestore()
	default:
		r.inconclusive("other", fmt.Sprintf("unknown verify mode %q", r.spec.Verify.Mode))
	}
}

// recoverPanic converts a panic anywhere in a mode into an inconclusive result
// so a verify never crashes the daemon and its record is still emitted. It is
// deferred before teardownAll, so cleanup still runs after it recovers.
func (r *run) recoverPanic() {
	if p := recover(); p != nil {
		r.log.Error("verify: panic during verify", "service", r.spec.Service, "panic", p)
		r.inconclusive("other", fmt.Sprintf("internal error: %v", p))
	}
}

// teardownAll runs every registered cleanup action on a context detached from
// the verify's own, so cleanup happens even after a timeout or cancellation,
// and records whether the scratch was fully destroyed. The lock goes last.
func (r *run) teardownAll() {
	defer func() { r.releaseLock(r.v.ScratchDestroyed) }()
	if len(r.td.actions) == 0 {
		r.v.ScratchDestroyed = true
		r.v.ScratchDestroyErr = nil
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.parentCtx), cleanupTimeout)
	defer cancel()
	if err := r.td.run(ctx); err != nil {
		r.log.Error("verify: scratch teardown incomplete; a copy of restored data may have leaked",
			"service", r.spec.Service, "verify_id", r.v.VerifyID, "error", err)
		r.v.ScratchDestroyed = false
		s := err.Error()
		r.v.ScratchDestroyErr = &s
		return
	}
	r.v.ScratchDestroyed = true
	r.v.ScratchDestroyErr = nil
}

// finalize stamps the finishing time and the total duration.
func (r *run) finalize(started time.Time) {
	finished := r.d.Now()
	r.v.FinishedAt = rfc3339(finished)
	r.v.TotalDurationMs = durMs(finished.Sub(started))
}

// persist writes the record under StateDir (when set) and to Stdout (when
// JSON). A write failure is returned so the caller knows the evidence did not
// land, but the record itself is still valid and returned.
func (r *run) persist() error {
	var writeErr error
	if r.d.StateDir != "" {
		if _, err := record.WriteVerify(r.d.StateDir, r.v); err != nil {
			r.log.Warn("verify: write record failed", "service", r.spec.Service, "verify_id", r.v.VerifyID, "error", err)
			writeErr = err
		}
	}
	if r.d.JSON {
		data, err := record.MarshalVerify(r.v)
		if err != nil {
			return errors.Join(writeErr, err)
		}
		if _, err := r.d.Stdout.Write(data); err != nil {
			return errors.Join(writeErr, err)
		}
	}
	return writeErr
}

// baseRecord assembles the static fields common to every mode, with the result
// preset to inconclusive/other so a mode that never sets an outcome (an
// impossible path) still yields a schema-valid non-pass record rather than a
// bare pass.
func (r *run) baseRecord(snapshotReq string, started time.Time) *record.Verify {
	vspec := r.spec.Verify
	v := &record.Verify{
		Record:            record.VerifyRecordType,
		VerifyID:          newULID(),
		HostID:            r.d.HostID,
		Runtime:           r.d.RuntimeName,
		RuntimeRef:        runtimeRef(r.spec),
		Service:           r.spec.Service,
		RepoID:            repoID(r.spec),
		Trigger:           r.d.Trigger,
		RequestedBy:       r.d.RequestedBy,
		SnapshotRequested: firstNonEmpty(snapshotReq, "latest"),
		SnapshotID:        nil,
		SnapshotTime:      nil,
		Mode:              string(vspec.Mode),
		DataEngine:        strptr(vspec.DataEngine),
		Probe:             strptr(vspec.Probe),
		Expect:            strptr(vspec.Expect),
		Assertion:         assertionFor(vspec.Probe, vspec.Expect),
		TimeoutMs:         durMs(r.timeout),
		StartedAt:         rfc3339(started),
		Result:            "inconclusive",
		Reason:            strptr("verify did not run"),
		ReasonCode:        strptr("other"),
		Checked:           map[string]uint64{},
		Dataset:           defaultDataset(r.spec.Service, vspec),
		Restored:          record.Restored{Kind: kindForMode(vspec.Mode), Items: []string{}},
		BallastVersion:    firstNonEmpty(r.d.Version, "unknown"),
		Engine:            record.Engine{Name: r.d.Engine.Name(), Version: engine.VersionOf(r.d.Engine)},
	}
	// A partial verify says so from the start, with the label value standing in
	// for the path until a selection is made.
	if _, value, partial := partialLabel(vspec); partial && vspec.Mode == discovery.VerifyModeFiles {
		v.Dataset = partialDataset(r.spec.Service, value)
	}
	// image (top level) and environment name the environment this mode plans
	// to use, so a verify that ends before it exists still says which one.
	// The container modes overwrite them with the same values once they run.
	v.Image = nil
	v.Environment = record.Environment{
		Kind:            "scratch-dir",
		Location:        r.plannedScratchDir(v.VerifyID),
		Image:           nil,
		Network:         nil,
		NetworkIsolated: true,
	}
	if vspec.Mode == discovery.VerifyModeContainer || vspec.Mode == discovery.VerifyModeStreamRestore {
		name := r.throwawayNameFor(v.VerifyID)
		v.Environment = record.Environment{
			Kind:            "throwaway-container",
			Location:        name,
			NetworkIsolated: true,
		}
		if image := firstNonEmpty(vspec.Image, r.spec.Image); image != "" {
			netName := name + "-net"
			v.Image = &image
			v.Environment.Image = &image
			v.Environment.Network = &netName
		}
	}
	return v
}

// --- outcome setters -------------------------------------------------------

func (r *run) pass() {
	r.v.Result = "pass"
	r.v.Reason = nil
	r.v.ReasonCode = nil
}

func (r *run) fail(code, reason string) {
	r.v.Result = "fail"
	r.v.Reason = &reason
	r.v.ReasonCode = &code
}

func (r *run) inconclusive(code, reason string) {
	r.v.Result = "inconclusive"
	r.v.Reason = &reason
	r.v.ReasonCode = &code
}

// ctxReasonCode classifies a context-derived failure during a phase: a parent
// cancellation is always "cancelled"; a verify-timeout expiry maps to the
// phase's timeout code; anything else falls back to fallback.
func (r *run) ctxReasonCode(err error, timeoutCode, fallback string) string {
	if r.parentCtx.Err() != nil && !errors.Is(r.parentCtx.Err(), context.DeadlineExceeded) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) || r.vctx.Err() != nil {
		return timeoutCode
	}
	return fallback
}

// cutOff says in plain words what ended the verify before err came about, or ""
// when nothing did.
func (r *run) cutOff(err error) string {
	switch r.ctxReasonCode(err, "timeout", "") {
	case "cancelled":
		return "the verify was cancelled"
	case "timeout":
		return fmt.Sprintf("the verify ran out of time after %s", r.timeout)
	}
	return ""
}

// notFinished says why a command of the verify did not get to its end, for the
// reason next to the code ctxReasonCode gives.
func (r *run) notFinished(what string, err error) string {
	if cause := r.cutOff(err); cause != "" {
		return what + " was cut off: " + cause
	}
	return fmt.Sprintf("%s could not be run to its end: %v", what, err)
}

// because is err as a reason gives it: the cause in plain words first, where one
// is known.
func (r *run) because(err error) string {
	if cause := cmp.Or(r.cutOff(err), engine.Cause(err)); cause != "" {
		return cause + ": " + err.Error()
	}
	return err.Error()
}

// --- teardown registration helpers ----------------------------------------

// scratchDirPrefix names every verify's scratch directory, followed by the
// verify id, so the orphan sweep can correlate a leftover scratch with the
// throwaway objects that carry the same id.
const scratchDirPrefix = "ballast-verify-"

// scratchRoot is the parent directory every verify's scratch dir lives under. It
// is deterministic and tied to the state dir so a crashed run's scratch (a copy
// of restored production data) can be found and removed by a later run's orphan
// sweep, rather than lingering under a random OS temp path no sweep knows to
// look at. It falls back to the OS temp dir only when no state dir is configured
// (the degenerate case where the record write is disabled too).
func (r *run) scratchRoot() string {
	if r.d.StateDir != "" {
		return filepath.Join(r.d.StateDir, "verify-scratch")
	}
	return os.TempDir()
}

// plannedScratchDir is the path makeScratchDir creates for a verify id. The
// record names it from the start, so a verify that ends before anything is made
// still carries the non-empty environment.location the schema requires.
func (r *run) plannedScratchDir(verifyID string) string {
	return filepath.Join(r.scratchRoot(), scratchDirPrefix+verifyID)
}

// lockPath is the lock file of a verify, beside its scratch directory.
func (r *run) lockPath(verifyID string) string {
	return r.plannedScratchDir(verifyID) + ".lock"
}

// takeLock makes the lock file of this verify and locks it, which tells the
// sweep of every other verify with the same state dir that this one is still
// running. The kernel frees the lock when the process ends, however it ends. The
// file gets its name only once it is locked, so no sweep finds it free before.
func (r *run) takeLock() error {
	f, err := os.CreateTemp(r.scratchRoot(), ".lock-*")
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		err = os.Rename(f.Name(), r.lockPath(r.v.VerifyID))
	}
	if err != nil {
		_ = os.Remove(f.Name())
		_ = f.Close()
		return fmt.Errorf("lock %s: %w", r.lockPath(r.v.VerifyID), err)
	}
	r.lock = f
	return nil
}

// releaseLock frees the lock, and removes its file when nothing of the verify is
// left. A file that stays, and is free, has the next sweep take up what is left.
func (r *run) releaseLock(clean bool) {
	if r.lock == nil {
		return
	}
	if clean {
		if err := os.Remove(r.lockPath(r.v.VerifyID)); err != nil {
			r.log.Warn("verify: remove the lock file", "service", r.spec.Service, "verify_id", r.v.VerifyID, "error", err)
		}
	}
	_ = r.lock.Close()
}

// makeScratchDir makes the first object of every mode, so it takes the lock.
func (r *run) makeScratchDir() error {
	root := r.scratchRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := r.takeLock(); err != nil {
		return err
	}
	dir := r.plannedScratchDir(r.v.VerifyID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	r.scratchDir = dir
	r.td.add(func(context.Context) error {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove scratch dir %s: %w", dir, err)
		}
		return nil
	})
	return nil
}

// orphanAge is how old a verify without a lock file has to be before its objects
// count as left behind.
const orphanAge = 24 * time.Hour

// remains is what the sweep finds of one verify.
type remains struct {
	containers []runtime.Container
	networks   []runtime.Network
	dir        bool
}

// sweepOrphans removes what crashed verifies left behind: containers, networks
// and scratch directories, which hold a copy of production data. It goes by the
// verify id each of them carries, and leaves alone what has no such id. Named
// scratch volumes cannot be enumerated through the runtime interface, so a hard
// crash (SIGKILL) can leak one. The per-run teardown removes them on every softer
// exit path.
func (r *run) sweepOrphans(ctx context.Context) {
	prov, ok := r.d.Runtime.(runtime.Provisioner)
	if !ok {
		return
	}
	found := map[string]*remains{}
	of := func(id string) *remains {
		if found[id] == nil {
			found[id] = &remains{}
		}
		return found[id]
	}
	conts, err := r.d.Runtime.List(ctx)
	if err != nil {
		return // nothing says what is still running
	}
	for _, c := range conts {
		if id, tagged := c.Labels[labelKey]; tagged {
			of(id).containers = append(of(id).containers, c)
		}
	}
	if insp, ok := r.d.Runtime.(runtime.NetworkInspector); ok {
		nets, _ := insp.ListNetworks(ctx) // one that is missed holds no data, and goes once it is orphanAge old
		for _, n := range nets {
			if id, tagged := n.Labels[labelKey]; tagged {
				of(id).networks = append(of(id).networks, n)
			}
		}
	}
	entries, _ := os.ReadDir(r.scratchRoot()) // there is none before the first verify
	for _, e := range entries {
		id, ours := strings.CutPrefix(e.Name(), scratchDirPrefix)
		if !ours {
			continue
		}
		if e.IsDir() {
			of(id).dir = true
		} else if id, ours = strings.CutSuffix(id, ".lock"); ours {
			of(id)
		}
	}
	for id, left := range found {
		if began, ok := ulid.Time(id); ok {
			r.sweepOrphan(ctx, prov, id, began, left)
		}
	}
}

// sweepOrphan removes what is left of the verify id, unless it can still be
// running. One that holds its lock is. One whose lock is free has ended, and
// everything it left goes, a container that still runs included.
//
// Without a lock file it was a verify of a release that had none, or it belongs
// to a ballast with another state dir, and could be running right now. It counts
// as ended when it began long ago and none of its containers runs. One that does
// is named in the log, because it can be a database with a copy of the live data
// that nothing else would ever mention.
func (r *run) sweepOrphan(ctx context.Context, prov runtime.Provisioner, id string, began time.Time, left *remains) {
	var running []string
	for _, c := range left.containers {
		if c.State == "running" {
			running = append(running, firstNonEmpty(c.Name, c.ID))
		}
	}
	lock, err := os.OpenFile(r.lockPath(id), os.O_RDWR, 0)
	switch {
	case err == nil:
		defer lock.Close()
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return
		}
	case !errors.Is(err, fs.ErrNotExist):
		return
	case time.Since(began) < orphanAge:
		return
	case len(running) > 0:
		r.log.Warn("verify: a container of an old verify still runs. It is left alone, because another ballast may use it. If none does, remove it by hand",
			"containers", running, "verify_id", id, "began", rfc3339(began))
		return
	}

	var errs []error
	for _, c := range left.containers {
		errs = append(errs, prov.RemoveContainer(ctx, c.ID, true))
	}
	for _, n := range left.networks {
		errs = append(errs, prov.RemoveNetwork(ctx, n.ID))
	}
	if left.dir {
		errs = append(errs, os.RemoveAll(r.plannedScratchDir(id)))
	}
	if err := errors.Join(errs...); err != nil {
		r.log.Warn("verify: could not remove everything a crashed verify left behind, the next verify tries again", "verify_id", id, "error", err)
		return // and its lock file stays, as the proof that it has ended
	}
	if lock != nil {
		_ = os.Remove(lock.Name())
	}
}

// --- snapshot resolution ---------------------------------------------------

// resolveSnapshot lists the repository's snapshots and picks the one
// snapshotReq names: the most recent of the service when "latest", or the one
// whose id has snapshotReq as a prefix. A backup saves the files of a service and
// each of its streams on their own, so the most recent is the most recent of the
// kind the mode restores. Only when no snapshot of the service says its kind is it
// the most recent of them all. A service that backs up no files, only a dump, has
// that dump tested by the probe of files mode, see onlyDump. It records the
// resolved id and time on the record. A listing failure is a
// backup-engine/repository error (the repository could not be listed or opened),
// classified "other" -- deliberately NOT "runtime_unavailable", which names only a
// missing container-runtime provisioning capability. On no match it returns
// snapshot_missing. ok is true only when a snapshot was resolved.
func (r *run) resolveSnapshot(snapshotReq string) (engine.Snapshot, bool) {
	snaps, err := r.d.Engine.Snapshots(r.vctx, r.d.Repo)
	if err != nil {
		code := r.ctxReasonCode(err, "other", "other")
		r.inconclusive(code, "list snapshots: "+r.because(err))
		return engine.Snapshot{}, false
	}
	if len(snaps) == 0 {
		r.inconclusive("snapshot_missing", "the repository has no snapshots to verify")
		return engine.Snapshot{}, false
	}

	var chosen engine.Snapshot
	found := false
	if snapshotReq == "" || snapshotReq == "latest" {
		is, holds := func(kind string) bool { return kind == "fs" }, "its files"
		if r.spec.Verify.Mode == discovery.VerifyModeStreamRestore {
			is, holds = func(kind string) bool { return strings.HasPrefix(kind, "stream=") }, "a stream"
		} else if r.spec.Verify.Mode == discovery.VerifyModeFiles && len(r.spec.Paths) == 0 && len(r.spec.Streams) > 0 {
			id, problem := r.onlyDump()
			if problem != "" {
				r.inconclusive("snapshot_missing", problem)
				return engine.Snapshot{}, false
			}
			is, holds = func(kind string) bool { return kind == "stream="+id }, fmt.Sprintf("a dump of its stream %q", id)
		}
		own, others := engine.SavedFor(snaps, r.spec.Service)
		if len(own) == 0 {
			r.inconclusive("snapshot_missing", fmt.Sprintf("no snapshot in the repository was saved for service %q, only for %s", r.spec.Service, discovery.QuoteList(others)))
			return engine.Snapshot{}, false
		}
		chosen, found = engine.Latest(own, is)
		if !found {
			r.inconclusive("snapshot_missing", fmt.Sprintf("no snapshot of the service in the repository holds %s, which mode %s restores", holds, r.spec.Verify.Mode))
			return engine.Snapshot{}, false
		}
	} else {
		for _, s := range snaps {
			if len(s.ID) >= len(snapshotReq) && s.ID[:len(snapshotReq)] == snapshotReq {
				chosen, found = s, true
				break
			}
		}
	}
	if !found {
		r.inconclusive("snapshot_missing", fmt.Sprintf("no snapshot matches %q", snapshotReq))
		return engine.Snapshot{}, false
	}

	id := chosen.ID
	st := rfc3339(chosen.Time)
	r.v.SnapshotID = &id
	r.v.SnapshotTime = &st
	return chosen, true
}

// onlyDump returns the stream whose dump files mode tests for a service that backs
// up no files, or what keeps it from testing one. A service whose files are left
// out by mistake must not pass by its dump. Of several streams, the newest
// snapshot is from the dump that ended last, so the probe would get another file
// from one night to the next.
func (r *run) onlyDump() (id, problem string) {
	switch {
	case r.spec.NoPaths != "":
		return "", "the service should back up files and backs up none: " + r.spec.NoPaths + ". Fix that, or set ballast.volumes=none to save only the dump"
	case len(r.spec.Streams) > 1:
		return "", fmt.Sprintf("the service backs up no files and has %d streams, and mode files cannot tell which of their dumps the probe is for. Set ballast.verify.mode=stream-restore, or name the snapshot with --snapshot", len(r.spec.Streams))
	case r.spec.Verify.Probe == "":
		return "", "the service backs up no files, only a dump, and mode files has nothing to compare a dump with. Set ballast.verify.probe to a command that tests it, or ballast.verify.mode=stream-restore"
	}
	return r.spec.Streams[0].ID, ""
}

// --- small pure helpers ----------------------------------------------------

// defaultDataset is the provisional human dataset text a record carries from
// the moment it is created, so an early inconclusive (before the restore has
// resolved what exactly it restored) still carries a non-empty dataset. A mode
// refines it once it knows the concrete dump or volume set.
func defaultDataset(service string, v discovery.VerifySpec) string {
	var kind string
	switch v.Mode {
	case discovery.VerifyModeStreamRestore:
		kind = "stream restore"
	case discovery.VerifyModeContainer:
		kind = "container restore"
	default:
		kind = "files"
	}
	if v.DataEngine != "" {
		return fmt.Sprintf("%s (%s %s)", service, v.DataEngine, kind)
	}
	return fmt.Sprintf("%s (%s)", service, kind)
}

func kindForMode(m discovery.VerifyMode) string {
	switch m {
	case discovery.VerifyModeStreamRestore:
		return "stream"
	case discovery.VerifyModeContainer:
		return "volumes"
	default:
		return "paths"
	}
}

// assertionFor names what decides the outcome, consistent with the schema's
// rule that a null probe forces the "manifest" assertion.
func assertionFor(probe, expect string) string {
	if probe == "" {
		return "manifest"
	}
	if expect != "" {
		return "probe_expect"
	}
	return "probe"
}

func runtimeRef(spec *discovery.BackupSpec) map[string]string {
	ref := map[string]string{
		"container_name": spec.ContainerName,
		"container_id":   spec.ContainerID,
	}
	if spec.Project != "" {
		ref["compose_project"] = spec.Project
	}
	return ref
}

func repoID(spec *discovery.BackupSpec) string {
	path := spec.RepoPath
	if path == "" {
		path = spec.Service
	}
	return spec.Destination + ":" + path
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func rfc3339(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// durMs renders a duration as whole non-negative milliseconds for the record.
func durMs(d time.Duration) uint64 {
	if d < 0 {
		return 0
	}
	return uint64(d.Milliseconds())
}

// sortedVolumeMounts returns the container's volume mounts in a deterministic
// order (by destination), so restored items and dataset text are stable.
func sortedVolumeMounts(c runtime.Container) []runtime.Mount {
	var vols []runtime.Mount
	for _, m := range c.Mounts {
		if m.Type == runtime.MountVolume && m.Destination != "" {
			vols = append(vols, m)
		}
	}
	sort.Slice(vols, func(i, j int) bool { return vols[i].Destination < vols[j].Destination })
	return vols
}
