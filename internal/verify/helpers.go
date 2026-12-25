// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tagwright/ballast/internal/execout"
	"github.com/tagwright/core/runtime"
)

// labelKey is stamped on every throwaway object (container, volume, network)
// a verify creates, with the verify_id as its value, so an orphan sweep can
// find and remove leftovers a crashed prior run left behind.
const labelKey = "ballast-verify"

// maxExcerpt bounds the probe stdout excerpt stored in the record, matching the
// contract's command_output.stdout_excerpt maxLength.
const maxExcerpt = 4096

// maxMatched bounds the probe stdout that verify.expect is matched against.
const maxMatched = 1 << 20

// captureWriter hashes and counts an unbounded stdout stream while keeping only
// its first maxMatched bytes, which verify.expect is matched against and the
// record's excerpt is cut from. It is the sink a command's stdout is copied into.
type captureWriter struct {
	h    hash.Hash
	n    uint64
	kept []byte
	held bool // a process the command left behind kept stdout open, so it was closed before its end
}

func newCapture() *captureWriter { return &captureWriter{h: sha256.New()} }

func (w *captureWriter) Write(p []byte) (int, error) {
	w.h.Write(p)
	w.n += uint64(len(p))
	w.kept = append(w.kept, p[:min(len(p), maxMatched-len(w.kept))]...)
	return len(p), nil
}

// sha returns the "sha256:" prefixed hex digest of everything written.
func (w *captureWriter) sha() string {
	return "sha256:" + hex.EncodeToString(w.h.Sum(nil))
}

// excerpt returns the start of the output, for the record.
func (w *captureWriter) excerpt() string {
	return string(w.kept[:min(len(w.kept), maxExcerpt)])
}

// unread says why kept is not the whole output, or "" when it is.
func (w *captureWriter) unread() string {
	switch {
	case w.n > uint64(len(w.kept)):
		return fmt.Sprintf("the probe printed more than the %d bytes that are searched", maxMatched)
	case w.held:
		return "a process the probe left running kept its output open"
	}
	return ""
}

// execCapture runs shellCmd through "sh -c" inside container id, streaming the
// command's stdout into a captureWriter, then waits for its exit.
//
// A returned transportErr means the exec could not be run, attached, or
// inspected, or that ctx ended before the command did (an inconclusive
// condition, and the error then wraps the context's); a command that simply
// exited non-zero returns that exit code with a nil transportErr, because a
// non-zero probe is a verdict, not a harness failure.
func execCapture(ctx context.Context, rt runtime.Runtime, id, shellCmd, user string, stdin io.Reader) (exit int, cap *captureWriter, transportErr error) {
	hd, err := rt.Exec(ctx, id, runtime.ExecSpec{
		Cmd:   []string{"sh", "-c", shellCmd},
		User:  user,
		Stdin: stdin,
	})
	if err != nil {
		return 0, nil, err
	}
	cw := newCapture()
	code, err := execout.Copy(ctx, cw, hd)
	// A normal non-zero exit comes back as an error together with its code (the
	// message carries the command's stderr); that is a verdict, not a transport
	// failure. A command that was given up on, or whose exit could not be read,
	// gave no verdict.
	if errors.Is(err, execout.ErrUnfinished) || (err != nil && code == 0) {
		return code, cw, err
	}
	return code, cw, nil
}

// waitReady polls readyCmd inside container id until it exits zero, the context
// is done, or maxWait elapses. A blank readyCmd means "no readiness gate": it
// returns nil immediately. It returns the context error on cancellation or
// deadline so the caller can classify a timeout.
func waitReady(ctx context.Context, rt runtime.Runtime, id, readyCmd, user string, maxWait time.Duration) error {
	if readyCmd == "" {
		return nil
	}
	deadline := time.Now().Add(maxWait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		exit, _, transportErr := execCapture(ctx, rt, id, readyCmd, user, nil)
		if transportErr == nil && exit == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("readiness command did not succeed within %s", maxWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyPollInterval):
		}
	}
}

// readyPollInterval is how often waitReady retries the readiness command.
const readyPollInterval = 500 * time.Millisecond

// remainingTimeout returns how long is left on ctx's deadline, or a small
// default when ctx has none, so a readiness wait never outlives the verify's
// own timeout.
func remainingTimeout(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 {
			return d
		}
		return 0
	}
	return 30 * time.Second
}

// expectMatches reports whether the probe's (trimmed) stdout satisfies expect.
// A bare expect is a literal substring. An expect with the "re:" prefix is a
// regular expression (e.g. "re:^[1-9][0-9]*$"); one that does not compile
// matches nothing.
//
// With cut set, stdout is only the start of the output. A literal in it is in the
// whole output too. An expression has to match before the last character of it,
// or it could be the cut that satisfies a "$" or a "\b".
func expectMatches(expect, stdout string, cut bool) bool {
	s := strings.TrimSpace(stdout)
	// #519: regex is opt-in via a "re:" prefix; a bare expect is a LITERAL
	// substring. The old "try to compile expect as a regex, else substring"
	// silently gave regex meaning to any expect that happened to be a valid
	// regex (almost all strings are), so a literal-intended expect like "1.0"
	// matched "1X0" (. = any char) and a verify that should FAIL was attested
	// PASS. Defaulting to literal removes that false-pass; an explicit re:
	// that does not compile matches nothing (fail closed) rather than falling
	// back to a substring that could accidentally match.
	if pattern, ok := strings.CutPrefix(expect, "re:"); ok {
		re, err := regexp.Compile(pattern)
		if err == nil && cut {
			re, err = regexp.Compile("(?:" + pattern + ")(?s:.)")
		}
		return err == nil && re.MatchString(s)
	}
	return strings.Contains(s, expect)
}

// parseRows returns the probe stdout as a row count when it is a bare
// non-negative integer (the count-query idiom), and ok=false otherwise, so the
// record's checked.rows is populated only when it is genuinely a count.
func parseRows(stdout string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(stdout), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// sanitizeName turns a service name (which may contain / . _ -) into a
// docker-safe name fragment: lowercase, with any character outside [a-z0-9] to
// a hyphen, bounded in length.
func sanitizeName(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "svc"
	}
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	return out
}

// shortID returns the lowercased tail of a ULID, used as the unique suffix on
// throwaway object names (matching the golden fixtures' naming).
func shortID(verifyID string) string {
	s := strings.ToLower(verifyID)
	if len(s) > 8 {
		return s[len(s)-8:]
	}
	return s
}

// strptr returns a pointer to s, or nil when s is empty, for the record's
// nullable string fields.
func strptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
