// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package manifest

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The file that marks a folder as a cache, and how it has to begin.
const (
	cacheTag       = "CACHEDIR.TAG"
	cacheSignature = "Signature: 8a477f597d28d172789f06886806bc55"
)

// excluder tells which paths a backup was told to leave out, by the rules
// restic has for --exclude and --exclude-caches. It gives the reason for a file
// that is not in the snapshot, and only the snapshot says that it is not there.
type excluder struct {
	patterns []pattern
	caches   bool
	tagged   map[string]bool // the folders looked at so far
}

// pattern is one --exclude pattern: a glob for each part of a path. It matches
// from any folder on, or from the root when it is rooted, and "**" stands for
// any number of folders. A path below a match matches too.
type pattern struct {
	parts   []string
	rooted  bool
	negated bool // "!" takes back what the patterns before it matched
}

func newExcluder(patterns []string, caches bool) *excluder {
	x := &excluder{caches: caches, tagged: map[string]bool{}}
	for _, text := range patterns {
		text, negated := strings.CutPrefix(text, "!")
		if text == "" {
			continue
		}
		text, rooted := strings.CutPrefix(filepath.Clean(text), "/")
		p := pattern{rooted: rooted, negated: negated}
		if text != "" {
			p.parts = strings.Split(text, "/")
		}
		x.patterns = append(x.patterns, p)
	}
	return x
}

// covers reports whether path itself is excluded. A folder above it can be
// excluded without it, when a pattern is negated, so a walk asks for each folder
// on the way down and stops asking below one that is.
func (x *excluder) covers(path string) bool {
	names := strings.Split(strings.TrimPrefix(path, "/"), "/")
	covered := false
	for _, p := range x.patterns {
		if p.match(names) {
			covered = !p.negated
		}
	}
	return covered || x.caches && filepath.Base(path) != cacheTag && x.isCache(filepath.Dir(path))
}

func (p pattern) match(names []string) bool {
	if p.rooted {
		return matchParts(p.parts, names)
	}
	for i := range names {
		if matchParts(p.parts, names[i:]) {
			return true
		}
	}
	return false
}

func matchParts(parts, names []string) bool {
	if len(parts) == 0 {
		return true
	}
	if parts[0] == "**" {
		for i := range len(names) + 1 {
			if matchParts(parts[1:], names[i:]) {
				return true
			}
		}
		return false
	}
	if len(names) == 0 {
		return false
	}
	ok, err := filepath.Match(parts[0], names[0])
	return ok && err == nil && matchParts(parts[1:], names[1:])
}

// isCache reports whether dir has a valid tag file. The tag file itself is
// backed up, everything beside it is not.
func (x *excluder) isCache(dir string) bool {
	is, known := x.tagged[dir]
	if !known {
		is = hasCacheSignature(filepath.Join(dir, cacheTag))
		x.tagged[dir] = is
	}
	return is
}

func hasCacheSignature(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, len(cacheSignature))
	_, err = io.ReadFull(f, start)
	return err == nil && string(start) == cacheSignature
}
