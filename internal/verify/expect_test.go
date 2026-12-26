// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package verify

import "testing"

// TestExpectMatches pins a bug that was fixed: a bare expect is a LITERAL
// substring (never accidentally a regex), and regex is opt-in via "re:".
func TestExpectMatches(t *testing.T) {
	cases := []struct {
		name        string
		expect, out string
		want        bool
		cut         bool // out is only the start of the output
	}{
		// What once passed by mistake: a literal expect must NOT match a different
		// string just because it is also a valid regex.
		{"literal dot does not match any-char", "1.0", "1X0", false, false},
		{"bare dot does not match unrelated output", ".", "garbage-unrelated", false, false},
		// Literal positives: the substring is actually present.
		{"literal token present", "VERIFY_OK", "row\nVERIFY_OK\n", true, false},
		{"literal version present verbatim", "1.0", "version 1.0 ok", true, false},
		{"literal absent", "VERIFY_OK", "VERIFY_FAIL", false, false},
		// Regex opt-in via re:.
		{"re rowcount matches a positive integer", "re:^[1-9][0-9]*$", "79", true, false},
		{"re rowcount rejects zero", "re:^[1-9][0-9]*$", "0", false, false},
		{"re rowcount rejects empty", "re:^[1-9][0-9]*$", "", false, false},
		{"re anchored does not match a superset line", "re:^ok$", "not ok", false, false},
		// An explicit but invalid regex matches nothing (fail closed), never
		// falls back to a substring that could accidentally match.
		{"re invalid pattern fails closed", "re:[unterminated(", "[unterminated(", false, false},
		// Output that was cut: what matches has to be in the whole output, too,
		// whatever comes after the cut.
		{"cut, literal", "OK", "row OK", true, true},
		{"cut, literal absent", "OK", "row", false, true},
		{"cut, re before the end", "re:^row [0-9]+", "row 12\nrow 13\n", true, true},
		{"cut, re that takes all there is", "re:(?s)OK.*", "row OK, and more", true, true},
		{"cut, re end of a line", "re:(?m)OK$", "OK\nmore", true, true},
		{"cut, re end of the text", "re:OK$", "row OK", false, true},
		{"cut, re end of the text, space at the cut", "re:OK$", "row OK \n", false, true},
		{"cut, re word that may go on", `re:\bOK\b`, "row OK", false, true},
		{"cut, re count that may go on", "re:^[1-9][0-9]*$", "79", false, true},
		{"cut, re invalid pattern that a group would make valid", "re:a)(b", "abc", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := expectMatches(c.expect, c.out, c.cut); got != c.want {
				t.Errorf("expectMatches(%q, %q) = %v, want %v", c.expect, c.out, got, c.want)
			}
		})
	}
}
