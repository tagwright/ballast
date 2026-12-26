// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package execout

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/core/runtime"
)

func handle(stdout io.Reader, code int, err error) *runtime.ExecHandle {
	return &runtime.ExecHandle{Stdout: stdout, Wait: func() (int, error) { return code, err }}
}

// Copy returns nil only for a command whose output was read to its end and
// that exited 0, and keeps the exit code of one that failed.
func TestCopyVerdict(t *testing.T) {
	broken := errors.New("connection reset")
	failed := errors.New("command exited 7: no such table")
	cases := map[string]struct {
		h          *runtime.ExecHandle
		code       int
		wraps      error
		unfinished bool
		clean      bool
	}{
		"clean":                         {h: handle(strings.NewReader("out"), 0, nil), clean: true},
		"exit 7":                        {h: handle(strings.NewReader("out"), 7, failed), code: 7, wraps: failed},
		"exit 7 with no error":          {h: handle(strings.NewReader("out"), 7, nil), code: 7},
		"exit could not be read":        {h: handle(strings.NewReader("out"), 0, broken), wraps: broken},
		"read error, exit reported 0":   {h: handle(io.MultiReader(strings.NewReader("out"), errReader{broken}), 0, nil), wraps: broken, unfinished: true},
		"read error on a closed reader": {h: handle(io.NopCloser(errReader{broken}), 0, nil), wraps: broken, unfinished: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			code, err := Copy(context.Background(), &out, tc.h)
			if code != tc.code || (err == nil) != tc.clean {
				t.Errorf("Copy = %d, %v, want code %d and a nil error: %v", code, err, tc.code, tc.clean)
			}
			if tc.wraps != nil && !errors.Is(err, tc.wraps) {
				t.Errorf("error %v does not wrap %v", err, tc.wraps)
			}
			if errors.Is(err, ErrUnfinished) != tc.unfinished {
				t.Errorf("error %v is ErrUnfinished: %v, want %v", err, !tc.unfinished, tc.unfinished)
			}
			if tc.clean && out.String() != "out" {
				t.Errorf("read %q, want %q", out.String(), "out")
			}
		})
	}
}

// The error of a command that was given up on has the runtime's words about its
// exit, which quote its stderr, and Cause leaves them out. It changes no other
// error.
func TestCauseLeavesOutTheStderr(t *testing.T) {
	broken := errors.New("connection reset")
	exited := errors.New("command exited 1: near jane@example.invalid")
	_, err := Copy(context.Background(), io.Discard, handle(errReader{broken}, 1, exited))
	if !errors.Is(err, ErrUnfinished) || !errors.Is(err, broken) || !errors.Is(err, exited) || !strings.Contains(err.Error(), "jane") {
		t.Errorf("Copy = %v, want the read error and the exit", err)
	}
	if cause := Cause(err); !errors.Is(cause, ErrUnfinished) || !errors.Is(cause, broken) || strings.Contains(cause.Error(), "jane") {
		t.Errorf("Cause = %v, want the read error alone", cause)
	}
	for _, other := range []error{nil, broken, unfinished(broken)} {
		if Cause(other) != other {
			t.Errorf("Cause changed %v", other)
		}
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// An ended context ends the wait for a command, whatever its output and its
// Wait do, and the error wraps the context's.
func TestCopyEndsWithItsContext(t *testing.T) {
	never := func() (int, error) { select {} }
	silent, _ := io.Pipe()
	cases := map[string]*runtime.ExecHandle{
		"silent output that can be closed":       {Stdout: silent, Wait: never},
		"silent output that cannot be closed":    {Stdout: struct{ io.Reader }{mustPipe()}, Wait: never},
		"endless output that cannot be closed":   {Stdout: endless{}, Wait: never},
		"output at its end, exit never reported": {Stdout: strings.NewReader("out"), Wait: never},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			done := make(chan error, 1)
			go func() {
				_, err := Copy(ctx, io.Discard, h)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrUnfinished) {
					t.Errorf("error = %v, want ErrUnfinished wrapping context.DeadlineExceeded", err)
				}
			case <-time.After(waitGrace + 5*time.Second):
				t.Fatal("Copy had not returned long after its context ended")
			}
			if d := time.Since(start); d < 300*time.Millisecond {
				t.Errorf("Copy returned after %v, before its context ended", d)
			}
		})
	}
}

func mustPipe() io.Reader { r, _ := io.Pipe(); return r }

type endless struct{}

func (endless) Read(p []byte) (int, error) { time.Sleep(time.Millisecond); return len(p), nil }

// Output that nobody takes any more is read away when it cannot be closed, so
// the command behind it can go on to its end.
func TestCloseDrainsAPlainReader(t *testing.T) {
	pr, pw := io.Pipe()
	o := New(context.Background(), handle(struct{ io.Reader }{pr}, 0, nil))
	_ = o.Close()
	wrote := make(chan error, 1)
	go func() {
		_, err := pw.Write(make([]byte, 1<<20))
		wrote <- err
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Errorf("the command's write failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command is still blocked on output nobody reads")
	}
	if _, err := o.Finish(); !errors.Is(err, ErrUnfinished) || !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("Finish error = %v, want ErrUnfinished wrapping io.ErrClosedPipe", err)
	}
}
