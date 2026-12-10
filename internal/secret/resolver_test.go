// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package secret

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFileEnvResolverRejectsTraversal: a secret name is joined under the
// secrets dir, so one that climbs out of it must be refused, never read.
func TestFileEnvResolverRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "secrets")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside"), []byte("leaked"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := FileEnvResolver(dir)
	for _, name := range []string{"../outside", "a/../../outside", "sub/x", ".."} {
		v, err := r(name)
		if err == nil || v != "" {
			t.Errorf("resolver(%q) = %q, %v; want refused", name, v, err)
		}
	}
}
