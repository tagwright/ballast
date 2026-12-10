// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package safename

import "testing"

func TestName(t *testing.T) {
	for _, bad := range []string{"..", ".", "a/b", "../x", "x/..", "/abs", `a\b`, "a\x00b", ""} {
		if err := Name(bad); err == nil {
			t.Errorf("Name(%q) accepted, want rejected", bad)
		}
	}
	for _, ok := range []string{"photos-db", "a.b", "svc_1", "..x", "x.."} {
		if err := Name(ok); err != nil {
			t.Errorf("Name(%q) = %v, want accepted", ok, err)
		}
	}
}

func TestRelPath(t *testing.T) {
	for _, bad := range []string{"..", "../x", "a/../../x", "a/..", "a/../b", `a\..\b`, "a\x00b"} {
		if err := RelPath(bad); err == nil {
			t.Errorf("RelPath(%q) accepted, want rejected", bad)
		}
	}
	for _, ok := range []string{"svc", "team/svc", "/team/svc", "a/b.c/d", "..x/y", "a//b"} {
		if err := RelPath(ok); err != nil {
			t.Errorf("RelPath(%q) = %v, want accepted", ok, err)
		}
	}
}
