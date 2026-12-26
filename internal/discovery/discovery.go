// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package discovery turns a container's Ballast labels into a validated
// per-service BackupSpec: the label reader and the volume/service discovery
// logic the orchestrator drives everything else from.
//
// It recognizes two label prefixes, "ballast." (primary) and
// "tagwright.backup." (org-namespaced alias), holding one internal grammar
// with two accepted spellings on the outside. Discover reads no state, executes
// no commands, and touches no repository: it is pure translation from a
// runtime.Container plus a config.Config into a BackupSpec (or a reason the
// service was skipped). ResolveLinks, which runs right before a backup or a
// verify, is the one part that looks at the disk. See the Ballast Label Grammar
// for the full contract this package implements.
package discovery

import (
	"fmt"
	"strings"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/safename"
	"github.com/tagwright/core/runtime"
)

// Discover reads c's labels against cfg and returns the service's
// BackupSpec.
//
// A nil spec with a nil error means the container is not opted in
// (ballast.enable absent or "false"): this is the normal, silent case, not a
// failure. The exception is a container with no ballast.enable value that has
// ballast labels Discover does not know. That is how a mistyped enable label
// looks, so it is an error, with a nil spec. Known labels without
// ballast.enable stay silent, since a template can set them for containers that
// never opt in. A non-nil error means the service was skipped for a validation
// reason (a prefix conflict, a malformed label value, an incompatible
// combination such as stop+streams, or a primitive used without its global
// gate) and should be surfaced to the caller so it can alert. Warnings are
// non-fatal notices, most commonly a bind or volume mount whose host source
// does not resolve under any configured BALLAST_HOST_ROOTS entry; they are
// returned even alongside a validation error so the caller has as much
// context as possible.
func Discover(c runtime.Container, cfg *config.Config) (*BackupSpec, []string, error) {
	norm, err := normalizeLabels(c.Labels)
	if err != nil {
		// norm could not be built at all, so none of the usual label-derived
		// fields (in particular ballast.name) are available. Still resolve a
		// best-effort service identity from what does not depend on norm
		// (resolveServiceName's compose-service and container-name
		// fallbacks both work fine against a nil map), and return it
		// alongside the error rather than a nil spec: every caller that
		// matches a container by BackupSpec.Service before checking the
		// error (internal/cli's backup.go and deps.go's discoverService)
		// needs a non-nil spec to find this container at all, exactly like
		// the validate() error path below.
		return &BackupSpec{
			Service:       resolveServiceName(c, nil),
			ContainerID:   c.ID,
			ContainerName: c.Name,
		}, nil, err
	}

	enabled, err := parseBool(norm, "enable", false)
	if err != nil {
		return nil, nil, err
	}
	if !enabled {
		if unknown := unknownSuffixes(norm); norm["enable"] == "" && len(unknown) > 0 {
			return nil, nil, fmt.Errorf("discovery: ballast.enable is not set, and ballast does not know these labels: %s. Set ballast.enable to \"true\" to back the container up, or to \"false\" to stop this alert", QuoteList(unknown))
		}
		return nil, nil, nil
	}

	service := resolveServiceName(c, norm)

	spec := &BackupSpec{
		Service:        service,
		Project:        c.Project,
		ContainerID:    c.ID,
		ContainerName:  c.Name,
		Image:          c.Image,
		Destination:    firstNonEmpty(norm["repo"], cfg.DefaultDestination),
		RepoPath:       firstNonEmpty(norm["repo.path"], service),
		PasswordSecret: norm["password-secret"],
		Schedule:       norm["schedule"],
	}

	if spec.Retention, spec.RetentionHeld, err = parseRetention(norm); err != nil {
		return nil, nil, err
	}
	labelExcludes, err := parseExcludes(norm)
	if err != nil {
		return nil, nil, err
	}
	spec.Excludes = mergeExcludes(cfg.Exclude, labelExcludes)
	if spec.ExcludeCaches, err = parseBool(norm, "exclude-caches", true); err != nil {
		return nil, nil, err
	}
	spec.Tags = splitCSV(norm["tags"])

	if spec.Verify, err = parseVerify(norm); err != nil {
		return nil, nil, err
	}
	spec.VerifyConfigured = spec.Verify.Configured

	// Record any unrecognized suffix under the namespace (a typo, or a label
	// from a newer ballast). This never stops discovery: the service still
	// backs up under its recognized labels. The daemon raises a loud alert so
	// the operator hears that a label they set was not applied, rather than the
	// old behavior of silently ignoring it.
	spec.UnknownSuffixes = unknownSuffixes(norm)

	if spec.NotifySuppress, err = parseBool(norm, "notify.suppress", false); err != nil {
		return nil, nil, err
	}
	if spec.NotifyOnSuccess, err = parseBool(norm, "notify.on-success", false); err != nil {
		return nil, nil, err
	}

	if spec.Stop, err = parseBool(norm, "stop", false); err != nil {
		return nil, nil, err
	}
	if spec.Streams, err = parseStreams(norm); err != nil {
		return nil, nil, err
	}
	spec.RetentionHeld = append(spec.RetentionHeld, sharedFilenames(spec.Streams)...)
	if spec.ExecPre, err = parseHook(norm, "pre"); err != nil {
		return nil, nil, err
	}
	if spec.ExecPost, err = parseHook(norm, "post"); err != nil {
		return nil, nil, err
	}

	backed, volWarnings := resolveMounts(c, norm, cfg)
	spec.Paths, spec.Sources = hostPaths(backed)
	spec.NotSaved = notSaved(c.Mounts, backed, norm, cfg)
	if spec.Verify.Include != "" || spec.Verify.IncludeNewest != "" {
		if w := mapInclude(&spec.Verify, backed); w != "" {
			volWarnings = append(volWarnings, w)
		}
	}

	var warnings []string
	for _, w := range volWarnings {
		warnings = append(warnings, fmt.Sprintf("%s: %s", service, w))
	}

	if err := validate(spec, cfg); err != nil {
		return spec, warnings, err
	}

	return spec, warnings, nil
}

// resolveServiceName applies the service-identity precedence: ballast.name,
// then the compose service label, then the container name with any leading
// "/" stripped (the runtime adapters already strip it, but discovery does
// not depend on that).
func resolveServiceName(c runtime.Container, norm map[string]string) string {
	if v := norm["name"]; v != "" {
		return v
	}
	if c.Service != "" {
		return c.Service
	}
	return strings.TrimPrefix(c.Name, "/")
}

// firstNonEmpty returns a if it is non-empty, else b.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// mergeExcludes combines cfg's global glob-exclude list with a service's own
// ballast.exclude/ballast.exclude.<n> patterns. Per config.Config.Exclude's
// doc comment the global list is additive, not a fallback default: it always
// applies alongside whatever the service labels add, unlike retention (Fork
// 2), which replaces wholesale. Returns nil, not an empty slice, when both
// are empty, matching every other optional spec field's zero value.
func mergeExcludes(global, perService []string) []string {
	if len(global) == 0 {
		return perService
	}
	if len(perService) == 0 {
		return global
	}
	out := make([]string, 0, len(global)+len(perService))
	out = append(out, global...)
	out = append(out, perService...)
	return out
}

// validate enforces the grammar's cross-field rules that discovery, not the
// orchestrator, is responsible for rejecting up front.
func validate(spec *BackupSpec, cfg *config.Config) error {
	// Label values that are joined into paths: the service name and the
	// password-secret name are single names (no "/" and no ".."), and
	// repo.path is a sub-path that may hold "/" but no ".." segment.
	if err := safename.Name(spec.Service); err != nil {
		return fmt.Errorf("discovery: service %q: invalid service name (ballast.name): %w", spec.Service, err)
	}
	if err := safename.RelPath(spec.RepoPath); err != nil {
		return fmt.Errorf("discovery: service %q: invalid ballast.repo.path: %w", spec.Service, err)
	}
	if spec.PasswordSecret != "" {
		if err := safename.Name(spec.PasswordSecret); err != nil {
			return fmt.Errorf("discovery: service %q: invalid ballast.password-secret: %w", spec.Service, err)
		}
	}
	if spec.Stop && len(spec.Streams) > 0 {
		return fmt.Errorf("discovery: service %q: stop=true is incompatible with stream backups", spec.Service)
	}
	if (len(spec.Streams) > 0 || spec.ExecPre != nil || spec.ExecPost != nil) && !cfg.EnableExec {
		return fmt.Errorf("discovery: service %q: exec hooks and stream backups require BALLAST_ENABLE_EXEC=true", spec.Service)
	}
	if spec.Stop && !cfg.EnableStop {
		return fmt.Errorf("discovery: service %q: stop=true requires BALLAST_ENABLE_STOP=true", spec.Service)
	}
	return nil
}
