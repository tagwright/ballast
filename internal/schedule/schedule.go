// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package schedule turns a service's ballast.schedule label into concrete
// firing times, and runs a fleet of jobs against those times with bounded
// concurrency.
//
// Two schedule families exist per the label grammar's Fork 6. Raw 5-field
// cron expressions and "@every <dur>" are literal: they fire exactly when
// robfig/cron says they do, no adjustment. The four period aliases,
// @hourly, @daily, @weekly, and @monthly, are splayed instead of firing at
// their canonical boundary: each job gets a deterministic per-name offset
// so a fleet of services all set to (say) @daily does not all wake up and
// hit the disk or uplink in the same instant.
//
// The splay offset for @daily/@weekly/@monthly lands somewhere inside a
// configured local-time window (default 01:00-05:00); for @hourly it lands
// somewhere inside the hour. Either way the offset is derived from a stable
// hash of the job name, so a given service always gets the same slot,
// including across restarts, without any state needing to be persisted.
package schedule

import (
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"
)

// NextFunc computes the next firing time strictly after "after". Every
// implementation here guarantees a result strictly later than "after", so
// repeated calls (each fed the previous result) never stall or loop.
type NextFunc func(after time.Time) time.Time

// ErrEmptySchedule is returned by Parse when given a blank expression.
var ErrEmptySchedule = errors.New("schedule: expression is empty")

// ErrNeverFires is returned by Parse for an expression that is valid cron but
// matches no date, such as "0 3 31 4 *" (April has 30 days).
var ErrNeverFires = errors.New("schedule: expression never fires")

// Window is the local time-of-day range that @daily/@weekly/@monthly slots
// are splayed across. Start and End are offsets from local midnight. End
// may be numerically less than or equal to Start to express a window that
// wraps past midnight (e.g. 22:00 to 02:00); Duration handles that.
type Window struct {
	Start time.Duration
	End   time.Duration
}

// ParseWindow parses two "HH:MM" clock times into a Window.
func ParseWindow(start, end string) (Window, error) {
	s, err := parseClockTime(start)
	if err != nil {
		return Window{}, err
	}
	e, err := parseClockTime(end)
	if err != nil {
		return Window{}, err
	}
	if s == e {
		return Window{}, fmt.Errorf("schedule: window start %q and end %q must differ", start, end)
	}
	return Window{Start: s, End: e}, nil
}

// Duration is the length of the window, handling wraparound past midnight.
func (w Window) Duration() time.Duration {
	d := w.End - w.Start
	if d <= 0 {
		d += 24 * time.Hour
	}
	return d
}

// parseClockTime parses an "HH:MM" string into a duration since local
// midnight.
func parseClockTime(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("schedule: invalid window time %q: %w", s, err)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// Parse turns a ballast.schedule expression into a NextFunc. name seeds the
// deterministic splay applied to the four period aliases; window bounds
// where @daily/@weekly/@monthly land. Raw 5-field cron and "@every <dur>"
// are always parsed literally via robfig/cron and never splayed, regardless
// of splay.
//
// splay is config.Config.Splay (or schedule.Config.Splay), resolved to a
// concrete bool by the caller: true (the default) splays the four period
// aliases as described above; false parses them the same way parseCron
// would parse any other expression, which for these particular strings
// means robfig/cron's own descriptor support (its Parser includes the
// Descriptor option), landing each alias on its canonical, unsplayed
// boundary (top of the hour, midnight, Sunday midnight, the 1st at
// midnight) instead.
//
// A literal expression that matches no date is refused with ErrNeverFires.
func Parse(name, expr string, window Window, splay bool) (NextFunc, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, ErrEmptySchedule
	}

	if splay {
		switch expr {
		case "@hourly":
			return nextHourly(name), nil
		case "@daily":
			return nextDaily(name, window), nil
		case "@weekly":
			return nextWeekly(name, window), nil
		case "@monthly":
			return nextMonthly(name, window), nil
		}
	}

	return parseCron(expr)
}

// splayOffset derives a deterministic offset in [0, mod) from name, using
// fnv-1a so the value is stable across process restarts and Go versions.
func splayOffset(name string, mod int64) int64 {
	if mod <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return int64(h.Sum64() % uint64(mod))
}

// nextHourly splays across the hour: the firing minute is
// hash(name) mod 60, stable per job.
//
// It counts elapsed time from the start of the current hour instead of
// building a clock time, because the hour a clock change repeats has two
// instants for each clock time and time.Date does not say which it returns.
// So the result is never more than an hour away.
func nextHourly(name string) NextFunc {
	minute := time.Duration(splayOffset(name, 60)) * time.Minute
	return func(after time.Time) time.Time {
		after = after.Round(0) // the slot is a wall clock time, so drop any monotonic reading
		intoHour := time.Duration(after.Minute())*time.Minute +
			time.Duration(after.Second())*time.Second +
			time.Duration(after.Nanosecond())
		candidate := after.Add(minute - intoHour)
		if !candidate.After(after) {
			candidate = candidate.Add(time.Hour)
		}
		return candidate
	}
}

// slotOffset is the splayed time-of-day offset from local midnight for a
// @daily/@weekly/@monthly job: the window start plus hash(name) mod the
// window's duration.
func slotOffset(name string, window Window) time.Duration {
	off := time.Duration(splayOffset(name, int64(window.Duration()/time.Second))) * time.Second
	return window.Start + off
}

// slotOn is the instant the local clock reads midnight plus slot on the given
// date. The date normalizes as in time.Date, so day 32 is the next month. A
// slot of 24 hours or more falls on the following day.
//
// On the day the clock skips that time, time.Date returns an instant on either
// side of the gap, depending on the zone. slotOn always takes the later one, as
// far past the gap as the slot was into it, so the slot stays on its own date
// even in a zone that skips midnight.
func slotOn(year int, month time.Month, day int, slot time.Duration, loc *time.Location) time.Time {
	seconds := int(slot / time.Second)
	want := time.Date(year, month, day, 0, 0, seconds, 0, time.UTC)
	t := time.Date(year, month, day, 0, 0, seconds, 0, loc)
	got := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	if got.Before(want) {
		t = t.Add(want.Sub(got))
	}
	return t
}

// nextDaily fires once per date at the job's splayed slot.
//
// It looks from the date before: in a window that runs past midnight that
// date's slot can be still to come, and a daemon that starts just after
// midnight must not skip it.
func nextDaily(name string, window Window) NextFunc {
	slot := slotOffset(name, window)
	return func(after time.Time) time.Time {
		for n := -1; ; n++ {
			candidate := slotOn(after.Year(), after.Month(), after.Day()+n, slot, after.Location())
			if candidate.After(after) {
				return candidate
			}
		}
	}
}

// nextWeekly fires once per week, anchored to Monday, at the job's splayed
// slot. The canonical boundary (which weekday) is not splayed, only the
// time of day within it.
func nextWeekly(name string, window Window) NextFunc {
	slot := slotOffset(name, window)
	return func(after time.Time) time.Time {
		monday := after.Day() - (int(after.Weekday())+6)%7
		for n := 0; ; n++ {
			candidate := slotOn(after.Year(), after.Month(), monday+7*n, slot, after.Location())
			if candidate.After(after) {
				return candidate
			}
		}
	}
}

// nextMonthly fires once per month, anchored to the 1st, at the job's
// splayed slot. The canonical boundary (the 1st) is not splayed, only the
// time of day within it.
func nextMonthly(name string, window Window) NextFunc {
	slot := slotOffset(name, window)
	return func(after time.Time) time.Time {
		for n := 0; ; n++ {
			candidate := slotOn(after.Year(), after.Month()+time.Month(n), 1, slot, after.Location())
			if candidate.After(after) {
				return candidate
			}
		}
	}
}
