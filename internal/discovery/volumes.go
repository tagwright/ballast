// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package discovery

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/core/runtime"
)

// localtimeClassPaths are the noise binds auto-discovery filters out even
// without a BALLAST_DISCOVER_EXCLUDE entry: the classic
// "-v /etc/localtime:/etc/localtime:ro" pattern that carries no backupable
// service data.
var localtimeClassPaths = []string{"/etc/localtime", "/etc/timezone"}

// isSocketMount reports whether m looks like a Unix domain socket bind
// (the Docker-socket-into-container pattern, among others), which is never
// something Ballast should try to read as file data.
func isSocketMount(m runtime.Mount) bool {
	return strings.HasSuffix(m.Source, ".sock") || strings.HasSuffix(m.Destination, ".sock")
}

// isLocaltimeClass reports whether m is one of the well-known timezone
// bind-mount patterns.
func isLocaltimeClass(m runtime.Mount) bool {
	for _, p := range localtimeClassPaths {
		if m.Source == p || m.Destination == p {
			return true
		}
	}
	return false
}

// matchesAnyGlob reports whether any candidate (skipping empty ones) matches
// any pattern, tried both against the full candidate and against its base
// name so a pattern like "*.log" can match a destination path.
func matchesAnyGlob(patterns []string, candidates ...string) bool {
	for _, pat := range patterns {
		for _, c := range candidates {
			if c == "" {
				continue
			}
			if ok, err := filepath.Match(pat, c); err == nil && ok {
				return true
			}
			if ok, err := filepath.Match(pat, filepath.Base(c)); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// isEligibleMount reports whether m is a candidate for filesystem
// auto-discovery at all: named volumes and bind mounts are eligible, tmpfs,
// sockets, localtime-class binds, and anything matching discoverExclude are
// not. Read-only mounts are still eligible; per Fork 1 the read/write bit
// does not affect whether Ballast can read the data.
func isEligibleMount(m runtime.Mount, discoverExclude []string) bool {
	if m.Type == runtime.MountTmpfs {
		return false
	}
	if isSocketMount(m) || isLocaltimeClass(m) {
		return false
	}
	return !matchesAnyGlob(discoverExclude, m.Name, m.Source, m.Destination)
}

// matchesToken reports whether a ballast.volumes / ballast.volumes.exclude
// token selects m. A bare word matches a named volume's Name, a token with a
// leading "/" matches the container-side Destination.
func matchesToken(token string, m runtime.Mount) bool {
	if strings.HasPrefix(token, "/") {
		return m.Destination == token
	}
	return m.Name != "" && m.Name == token
}

// selectByTokens narrows mounts to those matching at least one token.
func selectByTokens(mounts []runtime.Mount, tokens []string) []runtime.Mount {
	out := make([]runtime.Mount, 0, len(mounts))
	for _, m := range mounts {
		for _, t := range tokens {
			if matchesToken(t, m) {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// excludeByTokens drops mounts matching any token from mounts.
func excludeByTokens(mounts []runtime.Mount, tokens []string) []runtime.Mount {
	if len(tokens) == 0 {
		return mounts
	}
	out := make([]runtime.Mount, 0, len(mounts))
	for _, m := range mounts {
		excluded := false
		for _, t := range tokens {
			if matchesToken(t, m) {
				excluded = true
				break
			}
		}
		if !excluded {
			out = append(out, m)
		}
	}
	return out
}

// translateHostPath maps a mount's host-side Source to the path Ballast can
// actually read, via the longest matching prefix in hostRoots. It reports
// false if source resolves under none of them.
func translateHostPath(source string, hostRoots map[string]string) (string, bool) {
	prefix, target, ok := hostRoot(source, hostRoots)
	if !ok {
		return "", false
	}
	rel := strings.TrimPrefix(filepath.Clean(source), prefix)
	return filepath.Join(target, rel), true
}

// hostRoot is the entry of hostRoots that covers source, the one with the
// longest prefix when there are several.
func hostRoot(source string, hostRoots map[string]string) (bestPrefix, bestTarget string, ok bool) {
	if source == "" {
		return "", "", false
	}
	clean := filepath.Clean(source)
	for prefix, target := range hostRoots {
		cp := filepath.Clean(prefix)
		// The root prefix already ends in the separator.
		if clean != cp && !strings.HasPrefix(clean, strings.TrimSuffix(cp, "/")+"/") {
			continue
		}
		if len(cp) > len(bestPrefix) {
			bestPrefix, bestTarget = cp, target
		}
	}
	return bestPrefix, bestTarget, bestPrefix != ""
}

// mountLabel names a mount for a warning message: its volume name if it has
// one, otherwise its container-side destination.
func mountLabel(m runtime.Mount) string {
	if m.Name != "" {
		return m.Name
	}
	return m.Destination
}

// hostPaths lists the host-visible path of each backed-up mount, and what the
// host itself calls it. It returns nil for no mounts at all (volumes=none) and
// empty non-nil slices otherwise.
func hostPaths(backed []backedMount) (paths, sources []string) {
	if backed == nil {
		return nil, nil
	}
	paths, sources = make([]string, 0, len(backed)), make([]string, 0, len(backed))
	for _, b := range backed {
		paths, sources = append(paths, b.Host), append(sources, b.Source)
	}
	return paths, sources
}

// backedMount is one mount that is backed up: its container-side destination,
// its source as the host names it, and the ballast-visible host path that
// translates to.
type backedMount struct {
	Dest   string
	Source string
	Host   string
}

// maxLinks is how many symlinks one path may lead through, the kernel's limit.
const maxLinks = 40

// ResolveLinks returns spec with every path that is, or lies behind, a symlink
// replaced by the path of the data itself. restic saves a symlink it is given as
// a link, without the files behind it.
//
// A link is the host's, so its target is a path of the host too. It is followed
// one step at a time through hostRoots and never as it stands, since inside
// ballast the same path can be a folder of ballast's own, its secrets included.
// A path that cannot be followed stays what it was, and the error names the link
// and the host_roots entry it needs. A path that needs no change keeps its exact
// spelling, because restic counts another path as another series of snapshots.
func ResolveLinks(spec *BackupSpec, hostRoots map[string]string) (*BackupSpec, error) {
	links := map[string]string{}
	var problems []error
	for i, source := range spec.Sources {
		data, err := followLinks(source, spec.Paths[i], hostRoots)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if data != spec.Paths[i] {
			links[spec.Paths[i]] = data
		}
	}
	return FollowLinks(spec, links), errors.Join(problems...)
}

// FollowLinks returns spec with links in place: each of its paths that links has
// is replaced by what links has for it. The path verify is to include moves
// along, because it names something in the snapshot.
func FollowLinks(spec *BackupSpec, links map[string]string) *BackupSpec {
	out := *spec
	if len(links) == 0 {
		return &out
	}
	out.Links = links
	out.Paths = slices.Clone(spec.Paths)
	for i, p := range spec.Paths {
		if data, ok := links[p]; ok {
			out.Paths[i] = data
		}
	}
	if spec.Verify.IncludeSnapshotPath != "" {
		moved := make([]backedMount, len(spec.Paths))
		for i, p := range spec.Paths {
			moved[i] = backedMount{Dest: p, Host: out.Paths[i]}
		}
		if p, ok := mapContainerPath(spec.Verify.IncludeSnapshotPath, moved); ok {
			out.Verify.IncludeSnapshotPath = p
		}
	}
	return &out
}

// followLinks returns the ballast-visible path of the data at source, a path of
// the host that ballast sees as seen.
//
// It looks for links below the host_roots entry that covers source. The engine
// followed the ones above it when it mounted the entry's folder into ballast,
// and through a wider entry they can lead to a place ballast does not see.
func followLinks(source, seen string, hostRoots map[string]string) (string, error) {
	var (
		host  = "/" // how far the path is resolved
		rest  = strings.Split(source, "/")
		link  string // the first one met
		links int
	)
	// An entry can also name a folder inside the mount of a wider one, and then
	// the links above it are still there, in the path ballast sees it under.
	root := "/"
	if prefix, target, ok := hostRoot(source, hostRoots); ok {
		if real, err := filepath.EvalSymlinks(target); err == nil && real == filepath.Clean(target) {
			root, host = prefix, prefix
			rest = strings.Split(strings.TrimPrefix(filepath.Clean(source), prefix), "/")
		}
	}
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if host == root && root != "/" {
				// Out of the entry, to the folder above it on the host. The links
				// not looked at so far decide which one that is.
				rest = slices.Concat(strings.Split(root, "/"), []string{".."}, rest)
				host, root = "/", "/"
				continue
			}
			host = filepath.Dir(host)
			continue
		}
		at := filepath.Join(host, name)
		local, ok := translateHostPath(at, hostRoots)
		if !ok {
			// Above every host root, or outside them all. Ballast cannot look,
			// and the end of the path decides whether that matters.
			host = at
			continue
		}
		info, err := os.Lstat(local)
		if err != nil {
			if links == 0 {
				return seen, nil // no link in the way, restic says what is wrong
			}
			return "", fmt.Errorf("mount source %s: the symlink %s leads to %s, which ballast cannot read (%w). Check that the host_roots entry for it points at the folder that holds it",
				source, link, filepath.Join(at, filepath.Join(rest...)), err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			host = at
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("mount source %s leads through more than %d symlinks", source, maxLinks)
		}
		if link == "" {
			link = at
		}
		target, err := os.Readlink(local)
		if err != nil {
			return "", fmt.Errorf("mount source %s: read the symlink %s: %w", source, link, err)
		}
		if filepath.IsAbs(target) {
			host = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	if links == 0 {
		return seen, nil
	}

	data, ok := translateHostPath(host, hostRoots)
	if !ok {
		return "", fmt.Errorf("mount source %s: the symlink %s leads to %s, which no host_roots entry covers. Mount %s into the ballast container and add it to host_roots",
			source, link, host, host)
	}
	// Links above the mount that already lead ballast to the data, as relative
	// ones do, need nothing. Lstat, so a mount that is a link itself is never
	// the same as the data.
	before, _ := os.Lstat(seen)
	after, _ := os.Lstat(data)
	if os.SameFile(before, after) {
		return seen, nil
	}
	return data, nil
}

// resolveMounts turns a container's mounts into the backed-up mounts Ballast
// backs up, applying eligibility filtering, the ballast.volumes /
// ballast.volumes.exclude narrowing, and the config.HostRoots translation. Each
// keeps its container-side destination next to its translated host path. Mounts
// that cannot be translated are skipped with a warning rather than failing
// discovery outright, matching the grammar's WARN-and-continue contract.
func resolveMounts(c runtime.Container, norm map[string]string, cfg *config.Config) (backed []backedMount, warnings []string) {
	volumesLabel, hasVolumes := norm["volumes"]
	if hasVolumes && strings.TrimSpace(volumesLabel) == "none" {
		return nil, nil
	}

	eligible := make([]runtime.Mount, 0, len(c.Mounts))
	for _, m := range c.Mounts {
		if isEligibleMount(m, cfg.DiscoverExclude) {
			eligible = append(eligible, m)
		}
	}

	selected := eligible
	if hasVolumes && strings.TrimSpace(volumesLabel) != "" {
		tokens := splitCSV(volumesLabel)
		selected = selectByTokens(eligible, tokens)
		for _, t := range tokens {
			if len(selectByTokens(eligible, []string{t})) == 0 {
				warnings = append(warnings, fmt.Sprintf(
					"ballast.volumes token %q on container %q matches no eligible mount",
					t, c.Name))
			}
		}
	}
	selected = excludeByTokens(selected, splitCSV(norm["volumes.exclude"]))

	backed = make([]backedMount, 0, len(selected))
	for _, m := range selected {
		target, ok := translateHostPath(m.Source, cfg.HostRoots)
		if !ok {
			warnings = append(warnings, fmt.Sprintf(
				"mount %s (host source %q) does not resolve under any BALLAST_HOST_ROOTS entry, skipped",
				mountLabel(m), m.Source))
			continue
		}
		backed = append(backed, backedMount{Dest: m.Destination, Source: m.Source, Host: target})
	}
	return backed, warnings
}

// notSaved says of each mount that is not in backed why it is not.
func notSaved(mounts []runtime.Mount, backed []backedMount, norm map[string]string, cfg *config.Config) map[string]NotSaved {
	const label, exclude = "volumes", "volumes.exclude"
	named := func(m runtime.Mount, by string) bool {
		return len(selectByTokens([]runtime.Mount{m}, splitCSV(norm[by]))) > 0
	}
	out := map[string]NotSaved{}
	for _, m := range mounts {
		if slices.ContainsFunc(backed, func(b backedMount) bool { return b.Dest == m.Destination }) {
			continue
		}
		var why NotSaved
		_, covered := translateHostPath(m.Source, cfg.HostRoots)
		switch {
		case named(m, exclude):
			why.OnPurpose = true
		case matchesAnyGlob(cfg.DiscoverExclude, m.Name, m.Source, m.Destination):
			if why.OnPurpose = !named(m, label); !why.OnPurpose {
				why.Why = "ballast.volumes names it, but discover_exclude leaves it out"
			}
		case strings.TrimSpace(norm[label]) != "" && !named(m, label):
			why.Why = "ballast.volumes does not name it. If that is on purpose, name it in ballast.volumes.exclude"
		case !covered:
			why.Why = fmt.Sprintf("no host_roots entry covers its folder on the host, %q", m.Source)
		default:
			why.Why = "ballast backs up no tmpfs, socket or time zone file"
		}
		out[m.Destination] = why
	}
	return out
}

// mapContainerPath maps an absolute container-side path to the ballast-visible
// path it is backed up under: the backed-up mount whose destination equals p
// or is its longest prefix on a "/" boundary, with the remainder appended to
// that mount's translated host path. It reports false when no backed-up mount
// holds p. "/backupsX/y" is not under a "/backups" mount.
func mapContainerPath(p string, backed []backedMount) (string, bool) {
	best, bestLen := -1, -1
	for i, b := range backed {
		d := strings.TrimSuffix(b.Dest, "/")
		if p != d && !strings.HasPrefix(p, d+"/") {
			continue
		}
		if len(d) > bestLen {
			best, bestLen = i, len(d)
		}
	}
	if best < 0 {
		return "", false
	}
	rem := strings.TrimPrefix(p, strings.TrimSuffix(backed[best].Dest, "/"))
	return filepath.Join(backed[best].Host, rem), true
}
