// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

// Package guard holds repo-wide structural guards (Testing Standard, level 3).
package guard

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// missingSPDX returns every .go and .sh file under root whose first five lines
// carry no SPDX-License-Identifier. A directory named .git is skipped.
func missingSPDX(t *testing.T, root string) []string {
	t.Helper()
	var missing []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext != ".go" && ext != ".sh" {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		found := false
		for i := 0; i < 5 && sc.Scan(); i++ {
			if strings.Contains(sc.Text(), "SPDX-License-Identifier:") {
				found = true
				break
			}
		}
		if !found {
			rel, _ := filepath.Rel(root, path)
			missing = append(missing, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return missing
}

// TestEverySourceFileHasSPDXHeader walks the real repo.
func TestEverySourceFileHasSPDXHeader(t *testing.T) {
	if got := missingSPDX(t, "../.."); len(got) != 0 {
		t.Fatalf("source files without an SPDX header: %v", got)
	}
}

// TestSPDXGuardNegativeFixture proves the guard goes red on a header-less .go
// and .sh file and stays quiet on headed ones.
func TestSPDXGuardNegativeFixture(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("bad.go", "package x\n")
	write("bad.sh", "#!/usr/bin/env bash\necho hi\n")
	write("good.go", "// SPDX-License-Identifier: GPL-3.0-or-later\npackage x\n")
	write("good.sh", "#!/usr/bin/env bash\n# SPDX-License-Identifier: GPL-3.0-or-later\necho hi\n")
	got := missingSPDX(t, dir)
	if len(got) != 2 || got[0] != "bad.go" || got[1] != "bad.sh" {
		t.Fatalf("missingSPDX = %v, want [bad.go bad.sh]", got)
	}
}
