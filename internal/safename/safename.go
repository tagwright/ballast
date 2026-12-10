// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package safename checks label-supplied values before they are joined into a
// filesystem path or repository URL. A value that reaches a path join must not
// be able to climb out of the directory it is joined under.
package safename

import (
	"fmt"
	"strings"
)

// Name checks a value that is a single name by design (a service name, a
// secret name): non-empty, no path separator, not "." or "..", no NUL.
func Name(v string) error {
	switch {
	case v == "":
		return fmt.Errorf("must not be empty")
	case v == "." || v == "..":
		return fmt.Errorf("%q is not a valid name", v)
	case strings.ContainsAny(v, "/\\\x00"):
		return fmt.Errorf("%q must be a single name with no path separator", v)
	}
	return nil
}

// RelPath checks a value that is a path by design (a repository sub-path).
// "/" is allowed inside it, but no ".." segment (split on "/" or "\") and no
// NUL, so the joined result cannot leave the root it is joined under.
func RelPath(v string) error {
	if strings.ContainsRune(v, 0) {
		return fmt.Errorf("%q contains a NUL byte", v)
	}
	for _, seg := range strings.FieldsFunc(v, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("%q must not contain a \"..\" segment", v)
		}
	}
	return nil
}
