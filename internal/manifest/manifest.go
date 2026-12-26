// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package manifest records a backup-time manifest of a filesystem tree: one
// entry per regular file with its path, size, and SHA-256. A files-mode
// verify later restores the snapshot and diffs the restored tree against this
// manifest, so the manifest is the ground truth a restore is checked against.
//
// Building a manifest costs a full hash pass over the backed-up bytes. It is
// therefore opt-in: the orchestrator builds one only for a service that has
// verify configured, never as a matter of course. When a service has no
// verify configuration the run record's manifest handle is null and no hash
// pass runs at all.
//
// The on-disk manifest format here is Ballast's own and is not one of the
// frozen contracts. Only the handle the run record embeds (entries, bytes,
// digest, location) is contractual, via ballast.run.v1.
package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Record identifies the on-disk manifest format version.
const Record = "ballast.manifest.v1"

// Handle is the compact summary of a written manifest. The run record embeds
// all of it but LeftOut, in ballast.run.v1's manifest object.
type Handle struct {
	Entries  uint64
	Bytes    uint64
	Digest   string // "sha256:" plus 64 lowercase hex over the manifest file bytes
	Location string
	LeftOut  uint64 // excluded files the manifest does not have, because the snapshot does not
}

// Entry is one file in the manifest.
type Entry struct {
	Path   string `json:"path"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256"` // "sha256:" plus 64 lowercase hex over the file contents

	// PathBytes is the path of a file whose name is not valid UTF-8. JSON text
	// cannot hold such a path, so "path" is only close to it. Load puts the
	// right one in Path.
	PathBytes []byte `json:"path_base64,omitempty"`
}

// Manifest is the document written to Handle.Location.
type Manifest struct {
	Record string `json:"record"`

	// Links has the paths that lay behind a symlink when the backup ran: where
	// the snapshot holds the data, by the path the mount gives it. The link can
	// have moved since.
	Links map[string]string `json:"links,omitempty"`

	Entries []Entry `json:"entries"`
}

// Backup is what Build has to know about the backup the manifest is for.
type Backup struct {
	Roots []string
	Links map[string]string // see Manifest.Links

	// Excludes and ExcludeCaches are what the engine was told to leave out.
	Excludes      []string
	ExcludeCaches bool

	// Saved calls each with every path in the snapshot. Build asks only when an
	// exclude covers one of the files. A path that is not valid UTF-8 has U+FFFD
	// for each byte that is not, as in engine.Node.
	Saved func(ctx context.Context, each func(path string)) error
}

// Build walks each root of b, hashing every regular file it finds, writes the
// manifest as JSON to location (creating parent directories), and returns the
// handle the run record embeds.
//
// Entries are sorted by path, so the manifest bytes (and therefore the
// digest) are deterministic for a given tree regardless of directory
// iteration order. Symlinks and non-regular files are skipped: only regular
// file contents are what a restore reproduces and a files-mode verify checks.
//
// A file is left out for one reason only: an exclude covers it and the snapshot
// does not have it. A file that is missing from the snapshot for any other
// reason is in the manifest, and so is one an exclude covers that was saved all
// the same. An excluded folder that cannot be read is skipped, as the engine
// never opened it either.
//
// Build stops with ctx's error when ctx ends, in the middle of a file too, and
// then writes no manifest.
func Build(ctx context.Context, b Backup, location string) (Handle, error) {
	var entries []Entry
	add := func(path string) error {
		sum, size, err := hashFile(ctx, path)
		if err != nil {
			return err
		}
		e := Entry{Path: path, Size: size, SHA256: "sha256:" + sum}
		if !utf8.ValidString(path) {
			e.PathBytes = []byte(path)
		}
		entries = append(entries, e)
		return nil
	}

	excludes := newExcluder(b.Excludes, b.ExcludeCaches)
	var excluded []string
	for _, root := range b.Roots {
		var under string // the excluded folder the walk is in, with a slash at its end
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			covered := under != "" && strings.HasPrefix(path, under)
			if !covered {
				under = ""
				// The engine saves a path it is given, whatever the excludes say of it.
				if covered = path != root && excludes.covers(path); covered && d.IsDir() {
					under = strings.TrimSuffix(path, "/") + "/"
				}
			}
			if covered && err != nil {
				return nil // gone, or a mount that does not answer, and not in the backup
			}
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if covered {
				excluded = append(excluded, path)
				return nil
			}
			return add(path)
		})
		if err != nil {
			return Handle{}, fmt.Errorf("manifest: walk %q: %w", root, err)
		}
	}

	var leftOut uint64
	if len(excluded) > 0 {
		saved, out, err := sortExcluded(ctx, excluded, entries, b.Saved)
		if err != nil {
			return Handle{}, fmt.Errorf("manifest: find the excluded files in the snapshot: %w", err)
		}
		leftOut = out
		for _, path := range saved {
			if err := add(path); err != nil {
				return Handle{}, fmt.Errorf("manifest: %w", err)
			}
		}
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	var totalBytes uint64
	for _, e := range entries {
		totalBytes += e.Size
	}

	body, err := json.Marshal(Manifest{Record: Record, Links: b.Links, Entries: entries})
	if err != nil {
		return Handle{}, fmt.Errorf("manifest: marshal: %w", err)
	}

	digest := sha256.Sum256(body)

	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		return Handle{}, fmt.Errorf("manifest: create dir for %q: %w", location, err)
	}
	if err := os.WriteFile(location, body, 0o644); err != nil {
		return Handle{}, fmt.Errorf("manifest: write %q: %w", location, err)
	}

	return Handle{
		Entries:  uint64(len(entries)),
		Bytes:    totalBytes,
		Digest:   "sha256:" + hex.EncodeToString(digest[:]),
		Location: location,
		LeftOut:  leftOut,
	}, nil
}

// sortExcluded splits the excluded files into those the snapshot has all the
// same and the number of those it does not have.
//
// The snapshot is listed in JSON text, so names that differ only in bytes that
// are not valid UTF-8 are one name in the listing. When it has some of them and
// not all, which ones cannot be told, and that is an error.
func sortExcluded(ctx context.Context, excluded []string, entries []Entry, list func(context.Context, func(string)) error) (saved []string, leftOut uint64, err error) {
	type name struct {
		files  map[string]bool // on disk, and whether an exclude covers it
		listed int
	}
	names := map[string]*name{}
	for _, path := range excluded {
		listed := string([]rune(path))
		if names[listed] == nil {
			names[listed] = &name{files: map[string]bool{}}
		}
		names[listed].files[path] = true
	}
	for _, e := range entries {
		// Also the way out for a file that another root reaches without an
		// exclude in the way. It is an entry already.
		if n := names[string([]rune(e.Path))]; n != nil {
			n.files[e.Path] = false
		}
	}

	err = list(ctx, func(path string) {
		if n := names[path]; n != nil {
			n.listed++
		}
	})
	if err != nil {
		return nil, 0, err
	}

	for listed, n := range names {
		if n.listed > 0 && n.listed < len(n.files) {
			return nil, 0, fmt.Errorf("the snapshot has %d of the %d files whose names both read %q", n.listed, len(n.files), listed)
		}
		for path, covered := range n.files {
			switch {
			case !covered:
			case n.listed == 0:
				leftOut++
			default:
				saved = append(saved, path)
			}
		}
	}
	return saved, leftOut, nil
}

// Load reads a manifest written by Build from location. It is what a files-mode
// verify calls to obtain the ground truth it diffs a restored tree against.
func Load(location string) (*Manifest, error) {
	data, err := os.ReadFile(location)
	if err != nil {
		return nil, fmt.Errorf("manifest: read %q: %w", location, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest: parse %q: %w", location, err)
	}
	for i, e := range m.Entries {
		if e.PathBytes != nil {
			m.Entries[i].Path = string(e.PathBytes)
		}
	}
	return &m, nil
}

// hashFile returns the lowercase hex SHA-256 of path's contents and its size
// in bytes.
func hashFile(ctx context.Context, path string) (string, uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, f})
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), uint64(n), nil
}

// ctxReader reads from r until ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
