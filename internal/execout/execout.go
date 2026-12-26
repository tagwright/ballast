// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package execout reads the output of a command running in a container to its
// end, within a context.
//
// The runtime binds the context to the start of an exec only. After that a
// command that hangs holds its reader, and a command nobody reads from holds
// its Wait. This package is the one place that ends both when the context
// ends, and the one place that says whether a command really came to its end.
package execout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/tagwright/core/runtime"
)

// waitGrace is how long Finish waits for the runtime to report the command's
// exit once its output is closed. Closing the output ends a command that keeps
// writing. A silent one gives the runtime nothing to notice, so its Wait can
// block until the command ends by itself, and Finish does not wait for that.
const waitGrace = 5 * time.Second

// ErrUnfinished marks a command that was given up on before it ended. Its exit
// is unknown and its output is cut off. The error that carries it also wraps
// the reason: the context's error, the read error, or io.ErrClosedPipe when
// the caller closed the output.
var ErrUnfinished = errors.New("gave up on the command before it ended")

// Output is the stdout of one exec. When its context ends it closes the
// output, which ends a blocked Read. It is safe to call Close and Finish while
// another goroutine is still in Read.
type Output struct {
	ctx       context.Context
	wait      func() (int, error)
	stdout    io.ReadCloser
	stopWatch func() bool

	closeOnce sync.Once
	closed    chan struct{}
	ctxErr    error // the context's error when the output was closed

	mu      sync.Mutex
	bytes   uint64
	eof     bool
	readErr error

	finishOnce sync.Once
	code       int
	err        error
}

// New takes over h, whose Stdout and Wait must not be used directly any more.
func New(ctx context.Context, h *runtime.ExecHandle) *Output {
	o := &Output{ctx: ctx, wait: h.Wait, closed: make(chan struct{})}
	if rc, ok := h.Stdout.(io.ReadCloser); ok {
		o.stdout = rc
	} else {
		// A plain reader cannot be closed. Put a pipe in front of it that can,
		// and once that is closed read the rest away in the background, so the
		// command is not held up by output nobody takes.
		pr, pw := io.Pipe()
		go func() {
			_, err := io.Copy(pw, h.Stdout)
			_ = pw.CloseWithError(err)
			_, _ = io.Copy(io.Discard, h.Stdout)
		}()
		o.stdout = pr
	}
	o.stopWatch = context.AfterFunc(ctx, func() { _ = o.Close() })
	return o
}

// Copy reads h's output into w until the command ends or ctx does, and returns
// what Finish returns.
func Copy(ctx context.Context, w io.Writer, h *runtime.ExecHandle) (int, error) {
	o := New(ctx, h)
	_, _ = io.Copy(w, o)
	return o.Finish()
}

// Read reports io.EOF only for a command that ended cleanly. At the end of the
// output it waits for the command's exit, and returns the failure instead when
// there is one.
func (o *Output) Read(p []byte) (int, error) {
	n, err := o.stdout.Read(p)

	o.mu.Lock()
	o.bytes += uint64(n)
	if err == io.EOF {
		o.eof = true
	} else if err != nil && o.readErr == nil {
		o.readErr = err
	}
	o.mu.Unlock()

	if err == io.EOF {
		if _, ferr := o.Finish(); ferr != nil {
			return n, ferr
		}
		return n, io.EOF
	}
	if err != nil && o.ctx.Err() != nil {
		return n, o.ctx.Err()
	}
	return n, err
}

// Close stops reading. A Read in progress returns, and a command that is still
// writing gets a broken output. It does nothing to a command that has ended.
func (o *Output) Close() error {
	o.closeOnce.Do(func() {
		o.ctxErr = o.ctx.Err()
		_ = o.stdout.Close()
		close(o.closed)
	})
	return nil
}

// Finish waits for the command's exit and returns its code. The error is nil
// only when the output was read to its end and the command exited 0. It wraps
// ErrUnfinished when the command was given up on. A command whose output was
// not read to its end is closed first, so Finish returns at most waitGrace
// after the output is closed. Later calls return the first result.
func (o *Output) Finish() (int, error) {
	o.finishOnce.Do(func() {
		defer o.stopWatch()

		o.mu.Lock()
		eof := o.eof
		o.mu.Unlock()
		if !eof {
			_ = o.Close()
		}

		type exit struct {
			code int
			err  error
		}
		ch := make(chan exit, 1)
		go func() {
			code, err := o.wait()
			ch <- exit{code, err}
		}()

		var e exit
		ended := true
		select {
		case e = <-ch:
		case <-o.closed:
			grace := time.NewTimer(waitGrace)
			defer grace.Stop()
			select {
			case e = <-ch:
			case <-grace.C:
				ended = false
			}
		}
		o.code = e.code

		switch {
		case !eof:
			// Whatever Wait says now comes from the closed output: a runtime
			// can report exit 0 for a command that is still running.
			o.err = unfinished(o.cutCause())
			if e.code != 0 && e.err != nil {
				o.err = &cutOff{cause: o.err, exit: e.err}
			}
		case !ended:
			o.err = unfinished(o.cutCause())
		case e.code != 0 && e.err == nil:
			o.err = fmt.Errorf("exit status %d", e.code)
		case e.code == 0 && e.err != nil && o.ctx.Err() != nil:
			// The exit could not be read because the context ended.
			o.err = unfinished(o.ctx.Err())
		default:
			o.err = e.err
		}
	})
	return o.code, o.err
}

// Bytes is how much output has been read.
func (o *Output) Bytes() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.bytes
}

// cutCause says why the output was closed before its end.
func (o *Output) cutCause() error {
	if o.ctxErr != nil {
		return o.ctxErr
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.readErr != nil {
		return o.readErr
	}
	return io.ErrClosedPipe
}

// cutOff is the error of a command that was given up on and whose exit the
// runtime reported all the same.
type cutOff struct{ cause, exit error }

func (e *cutOff) Error() string   { return fmt.Sprintf("%v (%v)", e.cause, e.exit) }
func (e *cutOff) Unwrap() []error { return []error{e.cause, e.exit} }

// Cause returns err without what the runtime reported about a command after it
// was given up on. That quotes the command's stderr, which can hold data of the
// service.
func Cause(err error) error {
	if cut, ok := errors.AsType[*cutOff](err); ok {
		return cut.cause
	}
	return err
}

func unfinished(cause error) error {
	return fmt.Errorf("%w (it may still be running in the container): %w", ErrUnfinished, cause)
}
