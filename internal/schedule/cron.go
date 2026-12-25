// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package schedule

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

// parseCron parses a literal (non-splayed) schedule expression: a standard
// 5-field cron expression, or "@every <dur>". Both are handled by
// robfig/cron's standard parser; nothing here hand-rolls cron syntax.
//
// robfig/cron accepts a day no month has and gives up after five years with the
// zero time, so such an expression is refused here. Cron names no year, so the
// date it is asked from does not matter, as long as a leap year is near. The
// clock would not do: around 2100, February 29 is more than five years away.
func parseCron(expr string) (NextFunc, error) {
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return nil, fmt.Errorf("schedule: invalid schedule %q: %w", expr, err)
	}
	if sched.Next(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return nil, fmt.Errorf("%w: %q matches no date", ErrNeverFires, expr)
	}
	return sched.Next, nil
}
