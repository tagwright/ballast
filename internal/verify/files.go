// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/tagwright/ballast/internal/discovery"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/manifest"
	"github.com/tagwright/ballast/internal/record"
)

// runFiles implements files mode: restore the snapshot to a fresh scratch
// directory and diff the restored tree against the backup-time manifest, filling
// manifest_compare. No container is ever created. If a probe is declared it runs
// against the scratch directory and decides the outcome; otherwise the manifest
// diff decides it. When verify.include or verify.include-newest is set, only the
// selected path is restored and compared.
func (r *run) runFiles() {
	vspec := r.spec.Verify

	snap, ok := r.resolveSnapshot(r.v.SnapshotRequested)
	if !ok {
		return
	}

	// The snapshot has the paths the backup used, which a symlink that moved
	// since no longer names.
	m := r.linkedManifest(snap.ID)
	r.spec = r.specAsSaved(snap, m)

	// A partial verify selects its path from the snapshot before anything is
	// restored, so a selection that finds nothing leaves no scratch behind.
	var sel *selection
	var include []string
	if label, value, partial := partialLabel(vspec); partial {
		s, ok := r.selectPartial(label, value, snap.ID)
		if !ok {
			return
		}
		sel = &s
		include = []string{escapeInclude(s.snapshotPath)}
	}

	if err := r.makeScratchDir(); err != nil {
		r.inconclusive("scratch_unavailable", fmt.Sprintf("create scratch directory: %v", err))
		return
	}
	if sel != nil {
		r.v.Restored = record.Restored{Kind: "paths", Items: []string{sel.snapshotPath}}
		r.v.Dataset = partialDataset(r.spec.Service, sel.containerPath)
	} else {
		// What came back is what the snapshot has. restic sorts its paths, so the
		// order of the mounts is kept when they are the same ones.
		paths := r.spec.Paths
		if len(snap.Paths) > 0 && !slices.Equal(slices.Sorted(slices.Values(paths)), slices.Sorted(slices.Values(snap.Paths))) {
			paths = snap.Paths
		}
		r.v.Restored = record.Restored{Kind: "paths", Items: nonEmptyStrings(paths)}
		r.v.Dataset = fmt.Sprintf("%s (files: %d paths)", r.spec.Service, len(r.v.Restored.Items))
		if dump := dumpIn(snap); dump != "" {
			r.v.Dataset = streamDataset(r.spec.Service, vspec.DataEngine, dump)
		}
	}

	restoreStart := r.d.Now()
	err := r.d.Engine.Restore(r.vctx, engine.RestoreRequest{
		Repo:       r.d.Repo,
		SnapshotID: snap.ID,
		Target:     r.scratchDir,
		Include:    include,
	})
	r.v.RestoreDurationMs = durMs(r.d.Now().Sub(restoreStart))
	if err != nil {
		code := r.ctxReasonCode(err, "restore_timeout", "restore_failed")
		r.inconclusive(code, fmt.Sprintf("restore snapshot %s: %s", snap.ID, r.because(err)))
		return
	}

	var mc *record.ManifestCompare
	if m != nil {
		entries := m.Entries
		if sel != nil {
			entries = filterEntries(entries, sel.snapshotPath)
		}
		mc = r.compareManifest(entries)
		r.v.ManifestCompare = mc
		r.v.Checked["files"] = mc.EntriesExpected
		var bytes uint64
		for _, e := range entries {
			bytes += e.Size
		}
		r.v.Checked["bytes"] = bytes
	}

	if vspec.Probe != "" {
		r.assertHostProbe()
		return
	}

	// Manifest-only assertion.
	if mc == nil {
		hint := ""
		if dumpIn(snap) != "" {
			hint = ". It holds a dump, which only a probe can test in mode files, see ballast.verify.probe"
		}
		r.inconclusive("other", fmt.Sprintf("no backup-time manifest recorded for snapshot %s; nothing to assert against%s", snap.ID, hint))
		return
	}
	if mc.EntriesExpected == 0 {
		where := ""
		if sel != nil {
			where = " under " + sel.snapshotPath
		}
		r.inconclusive("other", fmt.Sprintf("the backup-time manifest for snapshot %s has no entry%s; nothing to assert against", snap.ID, where))
		return
	}
	if mc.Missing > 0 || mc.Mismatched > 0 {
		r.fail("manifest_mismatch", fmt.Sprintf("restored tree diverges from the backup-time manifest: %d missing, %d mismatched of %d files",
			mc.Missing, mc.Mismatched, mc.EntriesExpected))
		return
	}
	r.pass()
}

// dumpIn returns the name of the file in a snapshot of a stream, and "" for a
// snapshot that holds anything else.
func dumpIn(snap engine.Snapshot) string {
	if !strings.HasPrefix(snap.Kind(), "stream=") || len(snap.Paths) != 1 {
		return ""
	}
	return path.Base(snap.Paths[0])
}

// probeWaitDelay is how long a probe's output is still read after the probe has
// ended or was killed. A process it left behind can hold the output open.
const probeWaitDelay = 5 * time.Second

// assertHostProbe runs the declared probe against the scratch directory on the
// ballast host (its working directory is the scratch dir) and decides the
// outcome. This executes an operator-declared shell command on the host, so it
// is only ever the operator's own verify.probe, run against a copy of their own
// data.
//
// The probe gets a process group of its own, so that whatever it started ends
// with it when its time is up.
func (r *run) assertHostProbe() {
	start := r.d.Now()

	cmd := exec.CommandContext(r.vctx, "sh", "-c", r.spec.Verify.Probe)
	cmd.Dir = r.scratchDir
	cw := newCapture()
	cmd.Stdout = cw
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = probeWaitDelay
	killGroup := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = killGroup

	runErr := cmd.Run()
	if cmd.Process != nil {
		_ = killGroup() // what the probe left running reads a copy that is about to go
	}
	r.v.ProbeDurationMs = durMs(r.d.Now().Sub(start))

	// The context first: a probe that was killed has an exit code too, and it
	// says nothing about the backup.
	if err := r.vctx.Err(); err != nil && runErr != nil {
		if cmd.Process != nil {
			r.v.ProbeOutput = probeOutput(nil, cw)
		}
		r.inconclusive(r.ctxReasonCode(err, "probe_timeout", "other"), r.notFinished("the probe", err))
		return
	}

	exit := 0
	var exitErr *exec.ExitError
	switch {
	case errors.Is(runErr, exec.ErrWaitDelay):
		cw.held = true // and the probe itself ended well
	case errors.As(runErr, &exitErr):
		exit = clamp255(exitErr.ExitCode())
	case runErr != nil:
		r.inconclusive("other", fmt.Sprintf("probe could not run: %v", runErr))
		return
	}
	r.v.ProbeOutput = probeOutput(&exit, cw)
	r.decideProbe(exit, cw)
}

// compareManifest diffs the restored scratch tree against entries, the
// backup-time manifest linked to the snapshot (already narrowed to the selection
// for a partial verify).
func (r *run) compareManifest(entries []manifest.Entry) *record.ManifestCompare {
	expected := make(map[string]struct{}, len(entries))
	var matched, mismatched, missing uint64
	for _, e := range entries {
		restored := filepath.Join(r.scratchDir, e.Path)
		expected[restored] = struct{}{}
		info, statErr := os.Stat(restored)
		if statErr != nil {
			missing++
			continue
		}
		if uint64(info.Size()) != e.Size {
			mismatched++
			continue
		}
		sum, herr := hashFileHex(restored)
		if herr != nil || "sha256:"+sum != e.SHA256 {
			mismatched++
			continue
		}
		matched++
	}

	var extra uint64
	_ = filepath.WalkDir(r.scratchDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, ok := expected[path]; !ok {
			extra++
		}
		return nil
	})

	return &record.ManifestCompare{
		EntriesExpected: uint64(len(entries)),
		EntriesMatched:  matched,
		Mismatched:      mismatched,
		Missing:         missing,
		Extra:           extra,
	}
}

// linkedManifest finds the backup-time manifest linked to snapshotID by scanning
// the service's run records for one whose snapshot_id matches and that recorded a
// manifest, then loads that manifest. nil means no manifest is linked or it could
// not be read.
func (r *run) linkedManifest(snapshotID string) *manifest.Manifest {
	if r.d.StateDir == "" {
		return nil
	}
	dir := filepath.Join(r.d.StateDir, "runs", r.spec.Service)
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, f := range files {
		if f.IsDir() || filepath.Ext(f.Name()) != ".json" {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, f.Name()))
		if rerr != nil {
			continue
		}
		var rr record.Run
		if json.Unmarshal(data, &rr) != nil {
			continue
		}
		if rr.Manifest == nil || rr.SnapshotID == nil || *rr.SnapshotID != snapshotID {
			continue
		}
		m, err := manifest.Load(rr.Manifest.Location)
		if err != nil {
			r.log.Warn("verify: the backup-time manifest could not be read", "service", r.spec.Service, "snapshot", snapshotID, "error", err)
			return nil
		}
		return m
	}
	return nil
}

// specAsSaved returns the spec with the paths snap has for its mounts. They
// differ for a mount that is, or lies behind, a symlink. The manifest says where
// the link led when the backup ran.
//
// A snapshot can be without a manifest that says it, and one from a release that
// saved the link itself is. A path that is in the snapshot is then taken as it
// is. The link as it is now is asked only for a path that is not, and believed
// only when the snapshot has what it leads to, or does not say what it has.
func (r *run) specAsSaved(snap engine.Snapshot, m *manifest.Manifest) *discovery.BackupSpec {
	links := map[string]string{}
	now, _ := discovery.ResolveLinks(r.spec, r.d.HostRoots, discovery.Own{})
	for i, p := range r.spec.Paths {
		if m != nil && m.Links[p] != "" {
			links[p] = m.Links[p]
			continue
		}
		data := now.Paths[i]
		if data != p && (len(snap.Paths) == 0 || !slices.Contains(snap.Paths, p) && slices.Contains(snap.Paths, data)) {
			links[p] = data
		}
	}
	return discovery.FollowLinks(r.spec, links)
}

// hashFileHex returns the lowercase hex SHA-256 of a file's contents.
func hashFileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// nonEmptyStrings returns s with empty entries dropped, and an empty (non-nil)
// slice when nothing remains, so the record's items array is never null and
// never carries an empty string (which the schema forbids).
func nonEmptyStrings(s []string) []string {
	out := make([]string, 0, len(s))
	for _, v := range s {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// selection is the one path a partial verify restores: the path inside the
// snapshot (ballast-visible host coordinates) and the same path as the label
// author wrote it (container coordinates).
type selection struct {
	snapshotPath  string
	containerPath string
}

// partialLabel reports which include label the spec sets and its value as the
// label author wrote it. For verify.include-newest the value is the parent and
// pattern joined back together.
func partialLabel(v discovery.VerifySpec) (label, value string, partial bool) {
	switch {
	case v.Include != "":
		return "verify.include", v.Include, true
	case v.IncludeNewest != "":
		return "verify.include-newest", path.Join(v.IncludeNewest, v.IncludeNewestPattern), true
	}
	return "", "", false
}

func partialDataset(service, p string) string {
	return fmt.Sprintf("%s (files: partial, %s)", service, p)
}

// selectPartial resolves the include label against snapshotID's tree. A path
// under no backed-up mount, a failed listing, and a listing with no match each
// leave the record non-pass and return ok false, with nothing restored.
func (r *run) selectPartial(label, value, snapshotID string) (selection, bool) {
	vspec := r.spec.Verify
	if vspec.IncludeUnmapped || vspec.IncludeSnapshotPath == "" {
		r.inconclusive("other", fmt.Sprintf("%s %q lies under no backed-up mount, so snapshot %s holds nothing to restore", label, value, snapshotID))
		return selection{}, false
	}

	dir, name := vspec.IncludeSnapshotPath, ""
	if vspec.Include != "" {
		dir, name = path.Dir(vspec.IncludeSnapshotPath), path.Base(vspec.IncludeSnapshotPath)
	}
	var nodes []engine.Node
	err := r.d.Engine.List(r.vctx, r.d.Repo, snapshotID, dir, func(n engine.Node) { nodes = append(nodes, n) })
	if err != nil {
		code := r.ctxReasonCode(err, "restore_timeout", "other")
		r.inconclusive(code, fmt.Sprintf("list %s in snapshot %s for %s %q: %s", dir, snapshotID, label, value, r.because(err)))
		return selection{}, false
	}

	var names []string
	for _, n := range directChildren(dir, nodes) {
		names = append(names, n.Name)
	}
	var picked string
	var found bool
	if vspec.Include != "" {
		picked, found = exactName(name, names)
	} else {
		picked, found = newestMatch(vspec.IncludeNewestPattern, names)
	}
	if !found {
		r.inconclusive("other", fmt.Sprintf("%s %q matched nothing in snapshot %s", label, value, snapshotID))
		return selection{}, false
	}
	if vspec.Include != "" {
		return selection{snapshotPath: vspec.IncludeSnapshotPath, containerPath: vspec.Include}, true
	}
	return selection{
		snapshotPath:  path.Join(vspec.IncludeSnapshotPath, picked),
		containerPath: path.Join(vspec.IncludeNewest, picked),
	}, true
}

// exactName reports whether want is among names.
func exactName(want string, names []string) (string, bool) {
	for _, n := range names {
		if n == want {
			return n, true
		}
	}
	return "", false
}

// newestMatch returns the highest name by byte order among those the path.Match
// pattern accepts. "Newest" is a name rule, so names must sort in time order as
// text (ISO dates, zero-padded counters).
func newestMatch(pattern string, names []string) (string, bool) {
	best, found := "", false
	for _, n := range names {
		if ok, err := path.Match(pattern, n); err != nil || !ok {
			continue
		}
		if !found || n > best {
			best, found = n, true
		}
	}
	return best, found
}

// escapeInclude escapes the characters restic reads as pattern syntax in an
// --include value, so the selected path matches itself and nothing else.
func escapeInclude(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '*', '?', '[', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// filterEntries keeps the entries whose path is selected or lies under it,
// matched on a "/" boundary so "/backups/2026-12-2" does not take in
// "/backups/2026-12-24/x".
func filterEntries(entries []manifest.Entry, selected string) []manifest.Entry {
	prefix := strings.TrimSuffix(selected, "/") + "/"
	out := []manifest.Entry{}
	for _, e := range entries {
		if e.Path == selected || strings.HasPrefix(e.Path, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// directChildren keeps the nodes whose path's parent is dir, so an engine's
// listing of dir (which may include dir itself, or deeper nodes) reduces to dir's
// own entries.
func directChildren(dir string, nodes []engine.Node) []engine.Node {
	dir = path.Clean(dir)
	var out []engine.Node
	for _, n := range nodes {
		if n.Path != "" && path.Clean(n.Path) != dir && path.Dir(n.Path) == dir {
			out = append(out, n)
		}
	}
	return out
}
