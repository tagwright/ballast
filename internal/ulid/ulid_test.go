// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package ulid

import (
	"regexp"
	"testing"
	"time"
)

// frozen is the ulid pattern from schema/ballast/common.v1.json.
var frozen = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)

func TestNewMatchesFrozenPattern(t *testing.T) {
	for i := 0; i < 1000; i++ {
		id, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if !frozen.MatchString(id) {
			t.Fatalf("id %q does not match frozen ulid pattern", id)
		}
	}
}

func TestTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	id, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := Time(id); !ok || got.Before(before) || got.After(time.Now()) {
		t.Errorf("Time(%q) = %v, %v, want now", id, got, ok)
	}
	if got, ok := Time("01ARZ3NDEKTSV4RRFFQ69G5FAV"); !ok || got.UnixMilli() != 1469922850259 {
		t.Errorf("Time of the example in the ULID spec = %d, %v, want 1469922850259", got.UnixMilli(), ok)
	}
	for _, id := range []string{"", "true", "81ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAU", "../../../../../../../etc/x", "01ARZ3NDEKTSV4RRFFQ69G5FA\u00c9"} {
		if _, ok := Time(id); ok {
			t.Errorf("Time took %q for a ULID", id)
		}
	}
}

func TestNewUnique(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 10000; i++ {
		id, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if seen[id] {
			t.Fatalf("duplicate ulid %q", id)
		}
		seen[id] = true
	}
}

func TestEncodeLength(t *testing.T) {
	var b [16]byte
	if got := len(encode(b)); got != 26 {
		t.Fatalf("encode length = %d, want 26", got)
	}
	// All-zero input encodes to all-zero Crockford characters.
	if got := encode(b); got != "00000000000000000000000000" {
		t.Fatalf("zero encode = %q", got)
	}
}
