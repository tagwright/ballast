// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/record"
)

// "ballast check" prints the reason of its record, which opens with the cause,
// and only a pass exits 0.
func TestCheckPrintsTheReason(t *testing.T) {
	for _, tc := range []struct {
		name, script, result, opens string
		limit                       time.Duration
	}{
		{name: "pass", script: "exit 0", result: "pass"},
		{name: "errors", script: "echo 'Fatal: repository contains errors' >&2; exit 1", result: "fail", opens: "restic reported errors: "},
		{name: "no repository", script: "exit 10", result: "inconclusive", opens: "there is no repository at this location: "},
		{name: "locked", script: "exit 11", result: "inconclusive", opens: "the repository is locked by another process, and stayed locked for 2m: "},
		{name: "wrong password", script: "exit 12", result: "inconclusive", opens: "the repository refused the password: "},
		{name: "killed", script: "kill -9 $$", result: "inconclusive", opens: "restic was killed before it finished: "},
		{name: "cancelled", script: ": > under-way; exec sleep 60", result: "inconclusive", opens: "the check was cancelled before it finished: "},
		{name: "out of time", script: "exec sleep 60", result: "inconclusive", opens: "the check ran out of time after ", limit: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in check) " + strings.Replace(tc.script, "under-way", filepath.Join(dir, "under-way"), 1) + ";; esac\n"
			config := "destinations:\n  local: {url: /repos}\ndefault_destination: local\nstate_dir: " + filepath.Join(dir, "state") + "\n"
			for name, body := range map[string]string{"bin/restic": script, "ballast.yml": config} {
				err := errors.Join(os.MkdirAll(filepath.Join(dir, "bin"), 0o755), os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755))
				if err != nil {
					t.Fatal(err)
				}
			}
			commandHost(t, dir, &fakeEngineAPI{labels: `{"ballast.enable":"true","ballast.password-secret":"pw"}`})

			for _, asJSON := range []bool{false, true} {
				ctx, cancel := context.WithCancel(context.Background())
				if tc.limit > 0 {
					ctx, cancel = context.WithTimeout(context.Background(), tc.limit)
				}
				defer cancel()
				go func() {
					for ctx.Err() == nil {
						if os.Remove(filepath.Join(dir, "under-way")) == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
				args := []string{"check", "app", "--config", filepath.Join(dir, "ballast.yml")}
				if asJSON {
					args = append(args, "--json")
				}
				var out bytes.Buffer
				cmd := newRootCmd("test")
				cmd.SetArgs(args)
				cmd.SetOut(&out)
				cmd.SetErr(io.Discard)
				if err := cmd.ExecuteContext(ctx); (err == nil) != (tc.result == "pass") {
					t.Errorf("%q ended with %v, and only a pass is exit 0:\n%s", args, err, out.String())
				}
				want := "): " + tc.result + " in "
				if asJSON {
					var c record.Check
					if err := json.Unmarshal(out.Bytes(), &c); err != nil {
						t.Fatalf("%v:\n%s", err, out.String())
					}
					if c.Result != tc.result || (c.Reason == nil) != (tc.opens == "") || c.Reason != nil && !strings.HasPrefix(*c.Reason, tc.opens) {
						t.Errorf("%s, want %s with a reason that opens with %q", out.String(), tc.result, tc.opens)
					}
				} else if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "ms"+strings.TrimSuffix(": "+tc.opens, ": ")) {
					t.Errorf("printed %q, want %q and %q", out.String(), want, tc.opens)
				}
			}
		})
	}
}
