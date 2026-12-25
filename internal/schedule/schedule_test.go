// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package schedule

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustWindow(t *testing.T, start, end string) Window {
	t.Helper()
	w, err := ParseWindow(start, end)
	if err != nil {
		t.Fatalf("ParseWindow(%q, %q): %v", start, end, err)
	}
	return w
}

func TestParseEmptyExpression(t *testing.T) {
	if _, err := Parse("svc", "", mustWindow(t, "01:00", "05:00"), true); err != ErrEmptySchedule {
		t.Fatalf("got err %v, want ErrEmptySchedule", err)
	}
	if _, err := Parse("svc", "   ", mustWindow(t, "01:00", "05:00"), true); err != ErrEmptySchedule {
		t.Fatalf("got err %v, want ErrEmptySchedule", err)
	}
}

func TestParseInvalidExpression(t *testing.T) {
	_, err := Parse("svc", "not a schedule", mustWindow(t, "01:00", "05:00"), true)
	if err == nil {
		t.Fatal("expected an error for an unparseable expression")
	}
}

func TestParseCronLiteral(t *testing.T) {
	next, err := Parse("svc", "0 3 * * *", mustWindow(t, "01:00", "05:00"), true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	after := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	got := next(after)
	want := time.Date(2026, 8, 26, 3, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

func TestParseEveryLiteral(t *testing.T) {
	next, err := Parse("svc", "@every 6h", mustWindow(t, "01:00", "05:00"), true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	after := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	got := next(after)
	want := after.Add(6 * time.Hour)
	if !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

func TestSplayIsStableAndDeterministic(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	next1, err := Parse("photo-lab", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	next2, err := Parse("photo-lab", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	got1 := next1(after)
	got2 := next2(after)
	if !got1.Equal(got2) {
		t.Fatalf("same job name produced different slots: %v vs %v", got1, got2)
	}
}

func TestHourlySplayWithinHourAndDistinctPerName(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 10, 30, 0, 0, time.UTC)

	nextA, err := Parse("service-a", "@hourly", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	nextB, err := Parse("service-b", "@hourly", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	gotA := nextA(after)
	gotB := nextB(after)

	if gotA.Equal(gotB) {
		t.Fatalf("expected distinct hourly slots for different job names, both got %v", gotA)
	}
	for _, got := range []time.Time{gotA, gotB} {
		if got.Second() != 0 || got.Nanosecond() != 0 {
			t.Fatalf("hourly fire must land on a whole minute, got %v", got)
		}
		if !got.After(after) {
			t.Fatalf("next fire %v must be after %v", got, after)
		}
		if got.Sub(after) > time.Hour {
			t.Fatalf("hourly fire %v is more than an hour after %v", got, after)
		}
	}
}

func TestDailySplayLandsInsideWindow(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	next, err := Parse("firefly-db", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(after)

	dayStart := time.Date(got.Year(), got.Month(), got.Day(), 0, 0, 0, 0, got.Location())
	offset := got.Sub(dayStart)
	if offset < window.Start || offset >= window.Start+window.Duration() {
		t.Fatalf("daily slot %v (offset %v) not inside window [%v, %v)", got, offset, window.Start, window.Start+window.Duration())
	}
}

// TestDailySplayDistinctAcrossThreeServices proves the fnv splay spreads a
// small fleet of services all set to the same period alias across
// different slots inside the window, not just two (the existing
// TestHourlySplayWithinHourAndDistinctPerName only proves pairwise
// distinctness for @hourly). This is the unit-level half of the itest
// suite's multi-service splay proof (test/integration/run-splay.sh), which
// demonstrates concurrency serialization with real @every firings instead
// of a real @daily wait, and leans on this test for the splay-slot
// distinctness claim.
func TestDailySplayDistinctAcrossThreeServices(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	names := []string{"ballast-itest-splay-a", "ballast-itest-splay-b", "ballast-itest-splay-c"}
	slots := make(map[string]time.Time, len(names))
	for _, name := range names {
		next, err := Parse(name, "@daily", window, true)
		if err != nil {
			t.Fatalf("Parse(%q): %v", name, err)
		}
		slots[name] = next(after)
	}

	for i, a := range names {
		for _, b := range names[i+1:] {
			if slots[a].Equal(slots[b]) {
				t.Fatalf("services %q and %q landed on the same @daily slot %v, want distinct slots", a, b, slots[a])
			}
		}
	}
}

func TestDailyDoesNotFireAtCanonicalMidnight(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	next, err := Parse("svc", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(after)
	if got.Hour() == 0 && got.Minute() == 0 {
		t.Fatalf("expected a splayed slot, got canonical midnight %v", got)
	}
}

func TestDailyAdvancesToNextDayOncePassed(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	next, err := Parse("svc", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	first := next(time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC))
	second := next(first)

	if !second.After(first) {
		t.Fatalf("second fire %v must be after first %v", second, first)
	}
	if second.Sub(first) != 24*time.Hour {
		t.Fatalf("expected consecutive daily fires 24h apart, got %v apart", second.Sub(first))
	}
}

func TestWeeklyAnchoredToMonday(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	next, err := Parse("svc", "@weekly", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)) // a Tuesday
	if got.Weekday() != time.Monday {
		t.Fatalf("expected weekly fire on Monday, got %v (%v)", got, got.Weekday())
	}
}

func TestMonthlyAnchoredToFirst(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	next, err := Parse("svc", "@monthly", window, true)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC))
	if got.Day() != 1 {
		t.Fatalf("expected monthly fire on the 1st, got day %d (%v)", got.Day(), got)
	}
	if got.Month() != time.September {
		t.Fatalf("expected next monthly fire in September, got %v", got.Month())
	}
}

// TestSplayFalseFiresAtCanonicalMidnight proves BALLAST_SPLAY=false (splay
// disabled) actually changes @daily's firing time, not just that the flag
// parses: with splay off, @daily must land on the canonical, unsplayed
// midnight boundary instead of the job-name-derived slot inside window,
// exercising the fix for the "documented but inert" BALLAST_SPLAY bug
// (config.Config.Splay was parsed and stored but never read by
// internal/schedule or internal/daemon).
func TestSplayFalseFiresAtCanonicalMidnight(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	next, err := Parse("svc", "@daily", window, false)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(after)
	if got.Hour() != 0 || got.Minute() != 0 {
		t.Fatalf("splay=false: expected @daily to fire at canonical midnight, got %v", got)
	}
	if !got.After(after) {
		t.Fatalf("next fire %v must be after %v", got, after)
	}
}

// TestSplayFalseHourlyFiresAtCanonicalTopOfHour is the @hourly analog of
// TestSplayFalseFiresAtCanonicalMidnight: with splay off, @hourly must fire
// on the hour, not at a job-name-derived minute within the hour.
func TestSplayFalseHourlyFiresAtCanonicalTopOfHour(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 10, 30, 0, 0, time.UTC)

	next, err := Parse("service-a", "@hourly", window, false)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := next(after)
	if got.Minute() != 0 || got.Second() != 0 {
		t.Fatalf("splay=false: expected @hourly to fire at the top of the hour, got %v", got)
	}
	want := time.Date(2026, 8, 25, 11, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestSplayFalseStillDistinctFromSplayTrue confirms splay=true and
// splay=false genuinely diverge for the same job name and schedule: the
// bug being fixed here is that the setting changed nothing at all.
func TestSplayFalseStillDistinctFromSplayTrue(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	after := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)

	splayed, err := Parse("photo-lab", "@daily", window, true)
	if err != nil {
		t.Fatalf("Parse (splay=true): %v", err)
	}
	unsplayed, err := Parse("photo-lab", "@daily", window, false)
	if err != nil {
		t.Fatalf("Parse (splay=false): %v", err)
	}

	if splayed(after).Equal(unsplayed(after)) {
		t.Fatalf("splay=true and splay=false produced the same firing time %v for the same job; BALLAST_SPLAY has no effect", splayed(after))
	}
}

func TestParseWindowWraparound(t *testing.T) {
	w, err := ParseWindow("22:00", "02:00")
	if err != nil {
		t.Fatalf("ParseWindow: %v", err)
	}
	if w.Duration() != 4*time.Hour {
		t.Fatalf("wraparound window duration = %v, want 4h", w.Duration())
	}
}

func TestParseWindowRejectsEqualBounds(t *testing.T) {
	if _, err := ParseWindow("01:00", "01:00"); err == nil {
		t.Fatal("expected an error when window start equals end")
	}
}

// TestNeverFiringScheduleIsRefused: an expression that is valid cron but names a
// day no month has is refused with ErrNeverFires, by Parse and by Add. The
// accepted half holds the neighbours that look alike and do fire. Refusing one
// of those would end a backup that works.
func TestNeverFiringScheduleIsRefused(t *testing.T) {
	window := mustWindow(t, "01:00", "05:00")
	for _, expr := range []string{
		"0 3 31 4 *",
		"0 3 31 2,4,6,9,11 *",
		"0 0 30 2 *",
		"CRON_TZ=America/New_York 0 3 31 6 *",
	} {
		if _, err := Parse("svc", expr, window, true); !errors.Is(err, ErrNeverFires) {
			t.Errorf("Parse(%q): err = %v, want ErrNeverFires", expr, err)
		}

		s, err := New(Config{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = s.Add(Job{Name: "svc", Schedule: expr})
		if !errors.Is(err, ErrNeverFires) {
			t.Errorf("Add(%q): err = %v, want ErrNeverFires", expr, err)
		} else if !strings.Contains(err.Error(), expr) {
			t.Errorf("Add(%q): error %q does not name the schedule", expr, err)
		}
		if len(s.entries) != 0 {
			t.Errorf("Add(%q) registered a job that never fires", expr)
		}
	}

	for _, expr := range []string{
		"0 3 29 2 *",   // leap years only
		"0 3 31 * *",   // the months that have a 31st
		"0 3 31 4 1",   // a day of the month or a Monday, so Mondays in April
		"0 3 31 4,5 *", // May 31
		"@yearly",
		"@every 1ms",
		"CRON_TZ=America/New_York 30 2 8 3 *", // the clock skips it in 2026, not in 2027
	} {
		if _, err := Parse("svc", expr, window, true); err != nil {
			t.Errorf("Parse(%q): %v, want it accepted", expr, err)
		}
	}
}

// splayZones are the zones the splay tests walk: no clock change, the two ways
// time.Date resolves a repeated hour (New York and Berlin differ), and the
// southern hemisphere.
var splayZones = []string{"UTC", "America/New_York", "America/Los_Angeles", "Europe/Berlin", "Australia/Sydney"}

// splayWindows are the default window, one that holds the first hour of the
// day, and one that runs past midnight.
var splayWindows = []string{"01:00-05:00", "00:00-04:00", "22:00-02:00"}

func splayWindow(t *testing.T, s string) Window {
	t.Helper()
	start, end, _ := strings.Cut(s, "-")
	return mustWindow(t, start, end)
}

func splayNames() []string {
	names := []string{"ballast:prune", "ballast:check", "photo-lab", "firefly-db"}
	for i := range 200 {
		names = append(names, fmt.Sprintf("service-%03d", i))
	}
	return names
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	return loc
}

func mustParse(t *testing.T, name, expr string, window Window) NextFunc {
	t.Helper()
	next, err := Parse(name, expr, window, true)
	if err != nil {
		t.Fatalf("Parse(%q, %q): %v", name, expr, err)
	}
	return next
}

// TestSplaySlotsNeverMove compares the slot of every name with
// testdata/slots.golden, which holds what v00.07.00 computed. Do not write that
// file again from newer code: a slot that differs from it moves the backup time
// of a running deployment.
//
// Each line is a name, its next @hourly run, then its next @daily, @weekly and
// @monthly run for each of splayWindows, all from noon on 2026-07-07 local
// time. No zone here changes its clock before the last of them.
func TestSplaySlotsNeverMove(t *testing.T) {
	golden, err := os.ReadFile("testdata/slots.golden")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(golden)), "\n")
	names := splayNames()
	if len(lines) != len(names) {
		t.Fatalf("slots.golden has %d lines, want one for each of %d names", len(lines), len(names))
	}
	for _, zone := range splayZones {
		loc := mustZone(t, zone)
		after := time.Date(2026, 7, 7, 12, 0, 0, 0, loc)
		for i, name := range names {
			got := []string{name, mustParse(t, name, "@hourly", Window{}).at(after)}
			for _, w := range splayWindows {
				for _, alias := range []string{"@daily", "@weekly", "@monthly"} {
					got = append(got, mustParse(t, name, alias, splayWindow(t, w)).at(after))
				}
			}
			if line := strings.Join(got, "\t"); line != lines[i] {
				t.Errorf("%s: slots moved\n got %s\nwant %s", zone, line, lines[i])
			}
		}
	}
}

// at is the next run after a time, as the local clock shows it.
func (f NextFunc) at(after time.Time) string {
	return f(after).Format("2006-01-02T15:04:05")
}

// date is t's local calendar date, as a time that can be subtracted.
func date(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// TestSplayedAliasesOverAYear walks every alias through 2026 in each zone, for
// every name and window, the way the scheduler does: each run is computed from
// the one before.
func TestSplayedAliasesOverAYear(t *testing.T) {
	for _, zone := range splayZones {
		t.Run(zone, func(t *testing.T) {
			t.Parallel()
			loc := mustZone(t, zone)
			start := time.Date(2025, 12, 30, 12, 0, 0, 0, loc)
			end := time.Date(2027, 1, 2, 0, 0, 0, 0, loc)

			// walk calls visit with each run and the one before it, and stops
			// at a run that is not later.
			walk := func(name, alias string, window Window, visit func(prev, run time.Time)) {
				next := mustParse(t, name, alias, window)
				prev := start
				for prev.Before(end) {
					run := next(prev)
					if !run.After(prev) {
						t.Errorf("%s %s: next(%v) = %v, want a later time", alias, name, prev, run)
						return
					}
					visit(prev, run)
					prev = run
				}
			}

			for _, name := range splayNames() {
				walk(name, "@hourly", Window{}, func(prev, run time.Time) {
					if gap := run.Sub(prev); gap > 61*time.Minute {
						t.Errorf("@hourly %s: %v from %v to %v, want at most 61m", name, gap, prev, run)
					}
				})
				for _, w := range splayWindows {
					window := splayWindow(t, w)
					slot := slotOffset(name, window)
					nextDay := int(slot / (24 * time.Hour)) // 1 when the slot is past midnight
					clock := time.Time{}.Add(slot).Format(time.TimeOnly)

					var runs [367]int // by day of the year
					offSlot := 0
					walk(name, "@daily", window, func(_, run time.Time) {
						if run.Year() == 2026 {
							runs[run.YearDay()]++
						}
						if run.Format(time.TimeOnly) != clock {
							offSlot++
						}
					})
					for day, n := range runs[1:366] {
						if n != 1 {
							t.Errorf("@daily %s, window %s: %d runs on day %d of the year, want 1", name, w, n, day+1)
						}
					}
					if offSlot > 1 { // only the spring day can lack the slot's clock time
						t.Errorf("@daily %s, window %s: %d runs away from the slot %s, want at most 1", name, w, offSlot, clock)
					}

					walk(name, "@weekly", window, func(prev, run time.Time) {
						if want := time.Monday + time.Weekday(nextDay); run.Weekday() != want {
							t.Errorf("@weekly %s, window %s: run on %v, want a %v", name, w, run, want)
						}
						if days := date(run).Sub(date(prev)).Hours() / 24; prev != start && days != 7 {
							t.Errorf("@weekly %s, window %s: %v days from %v to %v, want 7", name, w, days, prev, run)
						}
					})
					walk(name, "@monthly", window, func(prev, run time.Time) {
						if run.Day() != 1+nextDay {
							t.Errorf("@monthly %s, window %s: run on %v, want day %d", name, w, run, 1+nextDay)
						}
						if prev != start && run.Month() != prev.Month()%12+1 {
							t.Errorf("@monthly %s, window %s: %v follows %v, want the next month", name, w, run, prev)
						}
					})
				}
			}
		})
	}
}

// changeDay is one schedule followed across a clock change. The names are picked
// for the slot their hash gives them.
type changeDay struct {
	what, zone, name, expr, window string
	after                          string   // RFC 3339, so an hour that repeats is unambiguous
	want                           []string // the local clock at each run
}

func (c changeDay) check(t *testing.T) {
	t.Run(c.zone+" "+c.what, func(t *testing.T) {
		after, err := time.Parse(time.RFC3339, c.after)
		if err != nil {
			t.Fatal(err)
		}
		next := mustParse(t, c.name, c.expr, splayWindow(t, c.window))
		at := after.In(mustZone(t, c.zone))
		var got []string
		for range c.want {
			run := next(at)
			if !run.After(at) {
				t.Fatalf("next(%v) = %v, want a later time (runs so far %v)", at, run, got)
			}
			if c.expr == "@hourly" && run.Sub(at) > time.Hour {
				t.Errorf("%v from %v to %v, want at most an hour", run.Sub(at), at, run)
			}
			got = append(got, run.Format("01-02 15:04:05"))
			at = run
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("runs after %s:\n got %q\nwant %q", c.after, got, c.want)
		}
	})
}

// TestSpringChangeDay: on the day the clock jumps ahead, a daily job runs once.
// It keeps its slot, and a slot inside the missing hour runs an hour later.
func TestSpringChangeDay(t *testing.T) {
	for _, c := range []changeDay{
		{"daily slot in the missing hour", "America/New_York", "notes", "@daily", "01:00-05:00", "2026-03-07T12:00:00-05:00",
			[]string{"03-08 03:13:14", "03-09 02:13:14", "03-10 02:13:14"}},
		{"daily slot in the missing hour", "Europe/Berlin", "notes", "@daily", "01:00-05:00", "2026-03-28T12:00:00+01:00",
			[]string{"03-29 03:13:14", "03-30 02:13:14", "03-31 02:13:14"}},
		{"daily slot in the missing hour", "Australia/Sydney", "notes", "@daily", "01:00-05:00", "2026-10-03T12:00:00+10:00",
			[]string{"10-04 03:13:14", "10-05 02:13:14", "10-06 02:13:14"}},
		{"daily slot after the change", "America/New_York", "web", "@daily", "01:00-05:00", "2026-03-07T12:00:00-05:00",
			[]string{"03-08 04:32:01", "03-09 04:32:01", "03-10 04:32:01"}},
		{"daily slot past midnight", "America/New_York", "files", "@daily", "22:00-02:00", "2026-03-06T12:00:00-05:00",
			[]string{"03-07 00:19:28", "03-08 00:19:28", "03-09 00:19:28"}},
		{"daily slot at a midnight that is skipped", "America/Havana", "mail", "@daily", "00:00-04:00", "2026-03-07T12:00:00-05:00",
			[]string{"03-08 01:35:58", "03-09 00:35:58", "03-10 00:35:58"}},
		{"hourly", "America/New_York", "gitea", "@hourly", "01:00-05:00", "2026-03-08T00:30:00-05:00",
			[]string{"03-08 01:13:00", "03-08 03:13:00", "03-08 04:13:00"}},
		{"hourly", "Europe/Berlin", "gitea", "@hourly", "01:00-05:00", "2026-03-29T00:30:00+01:00",
			[]string{"03-29 01:13:00", "03-29 03:13:00", "03-29 04:13:00"}},
	} {
		c.check(t)
	}
}

// TestAutumnChangeDay: on the day an hour repeats, a daily job runs once, in one
// of the two, and once on the day after. An hourly job runs in both.
func TestAutumnChangeDay(t *testing.T) {
	for _, c := range []changeDay{
		{"daily slot in the repeated hour", "America/New_York", "mail", "@daily", "01:00-05:00", "2026-10-31T12:00:00-04:00",
			[]string{"11-01 01:35:58", "11-02 01:35:58", "11-03 01:35:58"}},
		{"daily slot in the repeated hour", "Europe/Berlin", "notes", "@daily", "01:00-05:00", "2026-10-24T12:00:00+02:00",
			[]string{"10-25 02:13:14", "10-26 02:13:14", "10-27 02:13:14"}},
		{"daily slot in the repeated hour", "Australia/Sydney", "notes", "@daily", "01:00-05:00", "2026-04-04T12:00:00+11:00",
			[]string{"04-05 02:13:14", "04-06 02:13:14", "04-07 02:13:14"}},
		{"daily slot after the change", "America/New_York", "web", "@daily", "01:00-05:00", "2026-10-31T12:00:00-04:00",
			[]string{"11-01 04:32:01", "11-02 04:32:01", "11-03 04:32:01"}},
		{"daily slot in the first hour of the day", "America/New_York", "mail", "@daily", "00:00-04:00", "2026-10-31T12:00:00-04:00",
			[]string{"11-01 00:35:58", "11-02 00:35:58", "11-03 00:35:58"}},
		{"daily slot past midnight", "America/New_York", "files", "@daily", "22:00-02:00", "2026-10-30T12:00:00-04:00",
			[]string{"10-31 00:19:28", "11-01 00:19:28", "11-02 00:19:28", "11-03 00:19:28"}},
		{"daily slot at a midnight that repeats", "America/Havana", "mail", "@daily", "00:00-04:00", "2026-10-31T12:00:00-04:00",
			[]string{"11-01 00:35:58", "11-02 00:35:58", "11-03 00:35:58"}},
		{"monthly on the change day", "America/New_York", "web", "@monthly", "01:00-05:00", "2026-10-15T12:00:00-04:00",
			[]string{"11-01 04:32:01", "12-01 04:32:01"}},
		{"hourly", "America/New_York", "gitea", "@hourly", "01:00-05:00", "2026-11-01T00:30:00-04:00",
			[]string{"11-01 01:13:00", "11-01 01:13:00", "11-01 02:13:00", "11-01 03:13:00"}},
		{"hourly", "Europe/Berlin", "gitea", "@hourly", "01:00-05:00", "2026-10-25T01:30:00+02:00",
			[]string{"10-25 02:13:00", "10-25 02:13:00", "10-25 03:13:00", "10-25 04:13:00"}},
		{"hourly, started inside the first of the two", "Europe/Berlin", "gitea", "@hourly", "01:00-05:00", "2026-10-25T02:05:00+02:00",
			[]string{"10-25 02:13:00", "10-25 02:13:00", "10-25 03:13:00"}},
	} {
		c.check(t)
	}
}

// TestDailyRunSurvivesARestart: the next daily run is the same one from every
// moment before it, so a daemon restarted between midnight and a slot past
// midnight still runs that night. It covers an ordinary day and the days around
// both clock changes.
func TestDailyRunSurvivesARestart(t *testing.T) {
	for _, zone := range splayZones {
		loc := mustZone(t, zone)
		for _, noon := range []time.Time{
			time.Date(2026, 7, 7, 12, 0, 0, 0, loc),
			time.Date(2026, 3, 7, 12, 0, 0, 0, loc), time.Date(2026, 3, 28, 12, 0, 0, 0, loc), time.Date(2026, 10, 3, 12, 0, 0, 0, loc),
			time.Date(2026, 4, 4, 12, 0, 0, 0, loc), time.Date(2026, 10, 24, 12, 0, 0, 0, loc), time.Date(2026, 10, 31, 12, 0, 0, 0, loc),
		} {
			for _, w := range splayWindows {
				for _, name := range splayNames() {
					next := mustParse(t, name, "@daily", splayWindow(t, w))
					run := next(noon)
					for at := noon; at.Before(run); at = at.Add(29 * time.Minute) {
						if got := next(at); !got.Equal(run) {
							t.Errorf("%s, window %s: started at %v the next run is %v, want %v", name, w, at, got, run)
							break
						}
					}
				}
			}
		}
	}
}

// TestNextIsLaterFromAnyTime asks for the next run from every seventh minute
// around each clock change, since a daemon can start at any of them. It covers
// literal schedules too: the scheduler drops a job whose next run is not later,
// so none that fires may ever give such an answer. The added zones change by
// half an hour or at midnight.
func TestNextIsLaterFromAnyTime(t *testing.T) {
	exprs := []string{
		"@hourly", "@daily", "@weekly", "@monthly", "@every 6h",
		"* * * * *", "*/15 * * * *", "0 * * * *", "30 1 * * *", "30 2 * * *", "0 0 * * *", "0 3 1 * *", "0 3 * * 0",
	}
	for _, zone := range append([]string{"America/Havana", "America/Santiago", "Australia/Lord_Howe"}, splayZones...) {
		loc := mustZone(t, zone)
		for _, expr := range exprs {
			for _, splay := range []bool{true, false} {
				next, err := Parse("mail", expr, mustWindow(t, "00:00", "04:00"), splay)
				if err != nil {
					t.Fatalf("Parse(%q): %v", expr, err)
				}
				longest := map[string]time.Duration{"@hourly": time.Hour, "@daily": 25 * time.Hour}[expr]
				for day := time.Date(2026, 1, 1, 0, 0, 0, 0, loc); day.Year() == 2026; day = day.AddDate(0, 0, 1) {
					_, before := day.Zone()
					if _, after := day.AddDate(0, 0, 1).Zone(); before == after {
						continue
					}
					for at := day.Add(-time.Hour); at.Before(day.Add(27 * time.Hour)); at = at.Add(7 * time.Minute) {
						run := next(at)
						if !run.After(at) {
							t.Errorf("%s %q (splay %v): next(%v) = %v, want a later time", zone, expr, splay, at, run)
						}
						if splay && longest > 0 && run.Sub(at) > longest {
							t.Errorf("%s %q: next(%v) = %v, more than %v away", zone, expr, at, run, longest)
						}
					}
				}
			}
		}
	}
}
