// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package hostid owns Ballast's stable host identity: the "h_" identifier
// generated once from a CSPRNG, persisted in the state directory, and loaded
// unchanged on every subsequent start.
//
// The identity is the fleet plane's join key (Billet's records key their host
// on it), so it must survive container recreation and must never silently
// change: a corrupt or unreadable host_id file is surfaced as an error rather
// than papered over with a fresh identity that would orphan every record
// already written under the old one.
//
// The format is frozen by the ballast.run.v1 contract: the ASCII string "h_"
// followed by 4 to 64 lowercase hex characters.
package hostid

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// FileName is the basename of the host-identity file inside the state
// directory.
const FileName = "host_id"

// generatedBytes is how many CSPRNG bytes a freshly generated identity draws.
// Eight bytes render as 16 lowercase hex characters, comfortably inside the
// frozen 4-to-64 range and matching the width the schema's examples use.
const generatedBytes = 8

// pattern is the frozen host_id shape from the ballast.run.v1 contract.
var pattern = regexp.MustCompile(`^h_[0-9a-f]{4,64}$`)

// Valid reports whether id matches the frozen host_id format.
func Valid(id string) bool {
	return pattern.MatchString(id)
}

// Generate returns a fresh host identity: "h_" followed by hex of
// generatedBytes CSPRNG bytes. It panics only if the system CSPRNG fails,
// which is the same unrecoverable condition crypto/rand.Read signals
// everywhere else it is used.
func Generate() (string, error) {
	buf := make([]byte, generatedBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("hostid: read CSPRNG: %w", err)
	}
	return "h_" + hex.EncodeToString(buf), nil
}

// Load returns the host identity stored in stateDir, and an error when there is
// none.
func Load(stateDir string) (string, error) {
	return readValid(filepath.Join(stateDir, FileName))
}

// LoadOrCreate returns the host identity stored in stateDir, generating and
// persisting one on first run only.
//
// An existing file is read and validated: a value that does not match the
// frozen format is an error, never a trigger to regenerate, so a truncated or
// tampered file is caught rather than silently replaced. Only an empty file is
// replaced. It never held an identity: ballast before 00.07.01 left one when the
// disk was full.
//
// On first run the directory is created if needed.
func LoadOrCreate(stateDir string) (string, error) {
	id, err := Load(stateDir)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errEmpty) {
		return "", err
	}

	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return "", fmt.Errorf("hostid: create state dir %q: %w", stateDir, err)
	}
	return create(stateDir, filepath.Join(stateDir, FileName))
}

// create claims path for a fresh identity and returns the identity that is
// stored there in the end, so a daemon and a CLI invocation racing on the same
// state directory converge on one.
//
// The file is written and synced under another name first and then linked into
// place, which fails when path exists. So path never holds half an identity, and
// a disk that is full leaves no file. The lock on the directory is what lets one
// process alone remove an empty file. It also keeps the others out on a file
// system without hard links, where the file is renamed into place.
func create(stateDir, path string) (string, error) {
	dir, err := os.Open(stateDir)
	if err != nil {
		return "", fmt.Errorf("hostid: open state dir %q: %w", stateDir, err)
	}
	defer func() { _ = dir.Close() }() // and with it the lock
	lockErr := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX)

	switch id, err := readValid(path); {
	case err == nil:
		return id, nil // another process was first
	case errors.Is(err, errEmpty):
		if lockErr != nil {
			return "", fmt.Errorf("%w, and ballast cannot lock %q to replace it: %w", err, stateDir, lockErr)
		}
		if err := os.Remove(path); err != nil {
			return "", fmt.Errorf("hostid: remove the empty file: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}

	fresh, err := Generate()
	if err != nil {
		return "", err
	}
	tmp, err := writeTemp(stateDir, fresh+"\n")
	if err != nil {
		return "", fmt.Errorf("hostid: write %q: %w", path, err)
	}
	defer func() { _ = os.Remove(tmp) }()

	err = os.Link(tmp, path)
	if err != nil && !errors.Is(err, os.ErrExist) && lockErr == nil {
		err = os.Rename(tmp, path)
	}
	if errors.Is(err, os.ErrExist) {
		return readValid(path)
	}
	if err != nil {
		return "", fmt.Errorf("hostid: create %q: %w", path, err)
	}
	_ = dir.Sync() // not every file system can sync a directory
	return fresh, nil
}

// writeTemp writes text to a new file in dir, synced, and returns its path. When
// it fails it leaves no file.
func writeTemp(dir, text string) (string, error) {
	f, err := os.CreateTemp(dir, "."+FileName+"-*")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(text)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// errEmpty is the error of readValid for a file with nothing in it.
var errEmpty = errors.New("the file is empty")

// readValid reads path, trims a single trailing newline, and validates the
// result against the frozen format. A missing file returns an error wrapping
// os.ErrNotExist so LoadOrCreate can tell "first run" from "unreadable", and an
// empty one an error wrapping errEmpty.
func readValid(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", fmt.Errorf("hostid: read %q: %w", path, errEmpty)
	}
	id := string(data)
	if len(id) > 0 && id[len(id)-1] == '\n' {
		id = id[:len(id)-1]
	}
	if !Valid(id) {
		return "", fmt.Errorf("hostid: stored identity in %q is not a valid host_id (%q); refusing to overwrite it", path, id)
	}
	return id, nil
}
