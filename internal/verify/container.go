// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/core/runtime"
)

// runContainer implements container mode: restore the service's volume data
// into fresh scratch volumes (never the real ones), boot a throwaway copy of the
// image with those volumes attached on an isolated network, and run the probe
// inside it.
//
// A fresh named volume cannot be written to from the ballast host through the
// runtime interface, so the restored bytes are streamed into each volume via a
// short-lived populator container (the image's own shell running tar -x), which
// is torn down before the real container boots on the now-populated volumes.
func (r *run) runContainer() {
	vspec := r.spec.Verify

	prov, ok := r.d.Runtime.(runtime.Provisioner)
	if !ok {
		r.inconclusive("runtime_unavailable", "runtime does not support provisioning throwaway containers")
		return
	}
	image := firstNonEmpty(vspec.Image, r.spec.Image)
	if image == "" {
		r.inconclusive("other", "no throwaway image: set verify.image or ensure the service image is discoverable")
		return
	}
	vols := sortedVolumeMounts(r.container)
	if len(vols) == 0 {
		r.inconclusive("other", "container mode needs at least one named-volume mount to restore into")
		return
	}

	name := r.throwawayName()
	netName := name + "-net"
	imgCopy := image
	netCopy := netName
	r.v.Image = &imgCopy
	r.v.Environment = record.Environment{
		Kind:            "throwaway-container",
		Location:        name,
		Image:           &imgCopy,
		Network:         &netCopy,
		NetworkIsolated: true,
	}
	dests, empty := []string{}, []string{}
	for _, m := range vols {
		if r.leftOut(m) {
			empty = append(empty, m.Destination)
		} else {
			dests = append(dests, m.Destination)
		}
	}
	r.v.Restored = record.Restored{Kind: "volumes", Items: dests}
	r.v.Dataset = fmt.Sprintf("%s (volumes: %s)", r.spec.Service, cmp.Or(strings.Join(dests, ", "), "none"))
	if len(empty) > 0 {
		r.v.Dataset = strings.TrimSuffix(r.v.Dataset, ")") + "; left out of the backup on purpose, empty in this test: " + strings.Join(empty, ", ") + ")"
	}

	snap, ok := r.resolveSnapshot(r.v.SnapshotRequested)
	if !ok {
		return
	}
	if len(dests) == 0 {
		r.inconclusive("other", "ballast.volumes.exclude and discover_exclude leave every volume of the container out of the backup, so there is nothing to restore")
		return
	}
	saved, ok := r.savedPaths(vols, snap)
	if !ok {
		return
	}

	if err := prov.PullImage(r.vctx, image); err != nil {
		code := r.ctxReasonCode(err, "other", "image_unavailable")
		r.inconclusive(code, fmt.Sprintf("pull %s: %s", image, r.because(err)))
		return
	}

	if err := r.makeScratchDir(); err != nil {
		r.inconclusive("scratch_unavailable", fmt.Sprintf("create scratch directory: %v", err))
		return
	}

	restoreStart := r.d.Now()
	err := r.d.Engine.Restore(r.vctx, engine.RestoreRequest{
		Repo:       r.d.Repo,
		SnapshotID: snap.ID,
		Target:     r.scratchDir,
	})
	r.v.RestoreDurationMs = durMs(r.d.Now().Sub(restoreStart))
	if err != nil {
		code := r.ctxReasonCode(err, "restore_timeout", "restore_failed")
		r.inconclusive(code, fmt.Sprintf("restore snapshot %s: %s", snap.ID, r.because(err)))
		return
	}
	r.v.Checked["files"] = 0

	// A volume that did not come back would boot empty, and a probe that does not
	// look at the data would pass on nothing.
	for i, m := range vols {
		if saved[i] == "" {
			continue
		}
		if err := isRestoredDir(r.scratchDir, saved[i]); err != nil {
			r.inconclusive("other", fmt.Sprintf("volume %s for %s is not in snapshot %s: %v", volumeName(m), m.Destination, snap.ID, err))
			return
		}
	}

	netID, err := prov.CreateNetwork(r.vctx, runtime.NetworkSpec{Name: netName, Labels: r.labels()})
	if err != nil {
		code := r.ctxReasonCode(err, "other", "scratch_unavailable")
		r.inconclusive(code, "create isolated network: "+r.because(err))
		return
	}
	r.addNetworkTeardown(prov, netID)
	if !r.confirmIsolated(netName) {
		return
	}

	// Create one fresh scratch volume per service volume, mounted at the same
	// destination the real service uses. One that is leftOut stays empty.
	mounts := make([]runtime.VolumeMount, 0, len(vols))
	for i, m := range vols {
		volName := fmt.Sprintf("%s-vol%d", name, i)
		created, verr := prov.CreateVolume(r.vctx, runtime.VolumeSpec{Name: volName, Labels: r.labels()})
		if verr != nil {
			code := r.ctxReasonCode(verr, "other", "scratch_unavailable")
			r.inconclusive(code, fmt.Sprintf("create scratch volume for %s: %s", m.Destination, r.because(verr)))
			return
		}
		r.addVolumeTeardown(prov, created)
		mounts = append(mounts, runtime.VolumeMount{Volume: created, Destination: m.Destination})
	}

	// Populator: the image's shell, kept alive, with the scratch volumes
	// mounted, so restored bytes can be streamed into each volume via tar.
	popID, err := prov.CreateContainer(r.vctx, runtime.ContainerSpec{
		Name:       name + "-pop",
		Image:      image,
		Entrypoint: []string{"/bin/sh", "-c"},
		Cmd:        []string{"sleep 3600"},
		Labels:     r.labels(),
		Network:    netName,
		Mounts:     mounts,
		Start:      true,
	})
	if popID != "" {
		r.addContainerTeardown(prov, popID)
	}
	if err != nil {
		code := r.ctxReasonCode(err, "other", "other")
		r.inconclusive(code, "create/start populator container: "+r.because(err))
		return
	}

	for i, m := range vols {
		if saved[i] == "" {
			continue
		}
		files, err := r.tarInto(popID, filepath.Join(r.scratchDir, saved[i]), m.Destination, vspec.User)
		if err != nil {
			code := r.ctxReasonCode(err, "restore_timeout", "restore_failed")
			r.inconclusive(code, r.notFinished("the copy into the scratch volume for "+m.Destination, err))
			return
		}
		r.v.Checked["files"] += files
	}

	// The populator must be gone before the real container boots on the same
	// volumes; the idempotent teardown tolerates this early removal.
	if err := prov.RemoveContainer(r.vctx, popID, true); err != nil {
		r.log.Warn("verify: could not remove populator before boot", "service", r.spec.Service, "error", err)
	}

	contID, err := prov.CreateContainer(r.vctx, runtime.ContainerSpec{
		Name:    name,
		Image:   image,
		Env:     envSlice(vspec.Env),
		Labels:  r.labels(),
		Network: netName,
		Mounts:  mounts,
		Start:   true,
	})
	if contID != "" {
		r.addContainerTeardown(prov, contID)
	}
	if err != nil {
		code := r.ctxReasonCode(err, "other", "other")
		r.inconclusive(code, "create/start throwaway container: "+r.because(err))
		return
	}

	if err := waitReady(r.vctx, r.d.Runtime, contID, vspec.Ready, vspec.User); err != nil {
		code := r.ctxReasonCode(err, "other", "other")
		r.inconclusive(code, r.notFinished("the wait for the throwaway container to be ready", err))
		return
	}

	r.assertContainerProbe(contID)
}

// leftOut reports whether the operator left the volume out of the backup on
// purpose. The service would get it empty after a real restore too, so the
// throwaway container does.
func (r *run) leftOut(m runtime.Mount) bool {
	return r.spec.NotSaved[m.Destination].OnPurpose && !slices.Contains(r.spec.Sources, m.Source)
}

// savedPaths returns the path snap has the data of each volume under, and "" for
// one that is leftOut. It is the one the backup used, after host_roots and any
// symlink, and not the source the engine names.
func (r *run) savedPaths(vols []runtime.Mount, snap engine.Snapshot) (paths []string, ok bool) {
	spec := r.specAsSaved(snap, r.linkedManifest(snap.ID))
	for _, m := range vols {
		if r.leftOut(m) {
			paths = append(paths, "")
			continue
		}
		i := slices.Index(spec.Sources, m.Source)
		if i < 0 {
			why := cmp.Or(r.spec.NotSaved[m.Destination].Why, "ballast did not see it when it read the labels")
			r.inconclusive("other", fmt.Sprintf("volume %s for %s is not backed up: %s", volumeName(m), m.Destination, why))
			return nil, false
		}
		paths = append(paths, spec.Paths[i])
	}
	return paths, true
}

func volumeName(m runtime.Mount) string { return firstNonEmpty(m.Name, m.Source) }

// isRestoredDir returns an error when the restore into scratch brought back no
// folder for path. A symlink is none: earlier releases saved the link alone, and
// what it leads to here is the live data.
func isRestoredDir(scratch, path string) error {
	root, err := os.OpenRoot(scratch)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(strings.Trim(path, "/"))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("it has nothing at %s", path)
	}
	if err != nil {
		return fmt.Errorf("%s cannot be followed inside the restored files: %w", path, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("it has a symlink at %s and not the data behind it", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("what it has at %s is not a folder", path)
	}
	return nil
}

// tarInto streams a tar of srcDir's contents into the container and extracts it
// at dest via the image's own tar, populating a scratch volume with restored
// data. It returns how many regular files that were, and nil only when all of
// srcDir was read and tar took all of it. The runtime keeps an error of the
// reader it is given to itself, and tar extracts the start of an archive without
// a complaint, so neither can vouch for that. The container image must provide
// tar (the common database images do).
func (r *run) tarInto(containerID, srcDir, dest, user string) (files uint64, err error) {
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		n, err := writeTar(pw, srcDir)
		files = n
		_ = pw.CloseWithError(err)
		written <- err
	}()

	exit, _, transportErr := execCapture(r.vctx, r.d.Runtime, containerID,
		fmt.Sprintf("tar -x -C %s", shellQuote(dest)), user, pr)
	_ = pr.Close() // ends a writer that nobody reads from any more
	readErr := <-written
	switch {
	case readErr != nil && !errors.Is(readErr, io.ErrClosedPipe):
		return 0, fmt.Errorf("read the restored files: %w", readErr)
	case transportErr != nil:
		return 0, transportErr
	case exit != 0:
		return 0, fmt.Errorf("tar extract exited %d", exit)
	case readErr != nil:
		return 0, errors.New("tar ended before it had all of the restored files")
	}
	return files, nil
}
