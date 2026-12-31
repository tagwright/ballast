// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package cli

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tagwright/ballast/internal/record"
	"github.com/tagwright/ballast/internal/secret"
	"github.com/tagwright/ballast/internal/testdata/testscript"
)

// testMaster is the master key of the hosts in these tests.
const testMaster = "synthetic-test-master-for-hkdf-golden-vectors-01"

// host runs the real ballast binary against a stand-in engine socket and a
// stand-in restic.
type host struct {
	t        *testing.T
	dir      string
	env      []string
	sock     string
	testArgs []string // go before the arguments of every command
}

// result is what one command did.
type result struct {
	stdout, stderr string
	exit           int
	restic         []string // one line per restic call but "version": "<repository> <password> <arguments>"
}

func (r result) String() string {
	return "stdout: " + r.stdout + "\nstderr: " + r.stderr + "\nrestic: " + strings.Join(r.restic, "\nrestic: ")
}

// ran reports whether restic was called with a line that ends in args, against
// repo, with the password pw. An empty pw is any password.
func (r result) ran(repo, pw, args string) bool {
	for _, line := range r.restic {
		f := strings.SplitN(line, " ", 3)
		if f[0] == repo && (pw == "" || f[1] == pw) && f[2] == args {
			return true
		}
	}
	return false
}

// ctr is a container in the listing of the stand-in socket.
func ctr(name, service, state string, labels map[string]string) map[string]any {
	all := map[string]string{"com.docker.compose.service": service, "ballast.enable": "true"}
	for k, v := range labels {
		if all[k] = v; v == "" {
			delete(all, k)
		}
	}
	return map[string]any{"Id": "id-" + name, "Names": []string{"/" + name}, "Image": "x", "State": state, "Labels": all,
		"Mounts": []map[string]any{{"Type": "volume", "Name": name, "Source": "/var/lib/docker/volumes/" + name + "/_data", "Destination": "/data", "RW": true}}}
}

func newHost(t *testing.T, containers ...map[string]any) *host {
	t.Helper()
	h := &host{t: t, dir: t.TempDir()}
	testscript.Write(t, filepath.Join(h.dir, "bin/restic"), `#!/bin/sh
[ "$1" = version ] && exit
echo "$RESTIC_REPOSITORY $(cat "$RESTIC_PASSWORD_FILE") $*" >>'`+h.dir+`/restic.log'
list='`+h.dir+`/snapshots'"$RESTIC_REPOSITORY"
[ -d "$list" ] && list="$list.root"
case "$1" in
backup) echo '{"message_type":"summary","snapshot_id":"abcdef0123456789"}' ;;
forget) echo '[{"keep":[{"id":"abcdef0123456789"}]}]' ;;
snapshots) if [ -f "$list" ]; then cat "$list"; else echo "Fatal: repository does not exist" >&2; exit 10; fi ;;
esac
`)
	h.write("secrets/repo-master-key", testMaster, 0o600)
	h.write("secrets/app-pw", "the-real-password", 0o600)
	h.write("ballast.yml", "destinations:\n  local: {url: /repos}\n  offsite: {url: /offsite}\ndefault_destination: local\n"+
		"secrets_dir: "+h.dir+"/secrets\nstate_dir: "+h.dir+"/state\n", 0o644)

	list, err := json.Marshal(append([]map[string]any{}, containers...))
	if err != nil {
		t.Fatal(err)
	}
	h.sock = serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write(list)
		default:
			http.Error(w, `{"message":"not faked"}`, http.StatusNotFound)
		}
	}))
	buildBallast(t, h.dir)
	return h
}

func (h *host) write(name, body string, mode os.FileMode) {
	h.t.Helper()
	p := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		h.t.Fatal(err)
	}
}

// saved puts snapshots of service into the repository at url, oldest first, each
// given by its tags, and by "@" and a name when it is of another service. The ID
// of the first is 11111111aaaa, of the second 22222222aaaa.
func (h *host) saved(url, service string, snapshots ...string) {
	h.t.Helper()
	snaps := []map[string]any{}
	for i, s := range snapshots {
		t, name, other := strings.Cut(s, "@")
		if !other {
			name = service
		}
		snaps = append(snaps, map[string]any{"id": strings.Repeat(string(rune('1'+i)), 8) + "aaaa",
			"time": time.Date(2026, 1, 1+i, 3, 0, 0, 0, time.UTC), "hostname": name, "tags": strings.Split(t, ","), "paths": []string{"/data"}})
	}
	b, err := json.Marshal(snaps)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write("snapshots"+url, string(b), 0o644)
}

func (h *host) run(args ...string) result {
	h.t.Helper()
	log := filepath.Join(h.dir, "restic.log")
	_ = os.Remove(log)
	var out, errs lockedBuffer
	cmd := exec.Command(filepath.Join(h.dir, "ballast"), append(h.testArgs, args...)...)
	cmd.Env = append(append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
		"BALLAST_SOCKET="+h.sock, "BALLAST_CONFIG="+filepath.Join(h.dir, "ballast.yml")), h.env...)
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		h.t.Fatal(err)
	}
	r := result{stdout: out.String(), stderr: errs.String(), exit: cmd.ProcessState.ExitCode()}
	if b, err := os.ReadFile(log); err == nil {
		r.restic = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return r
}

// derived is the password ballast makes for service from the master key.
func derived(t *testing.T, service string) string {
	t.Helper()
	pw, err := secret.DeriveRepoPassword([]byte(testMaster), service)
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

// says fails the test when text lacks one of the words.
func says(t *testing.T, where, text string, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(text, w) {
			t.Errorf("%s does not say %q:\n%s", where, w, text)
		}
	}
}

// Every command that takes a service name picks the same container.
func TestOneContainerForAName(t *testing.T) {
	for _, tc := range []struct {
		name       string
		containers []map[string]any
		repo       string   // the one that is used, "" for an error
		says       []string // the error, or the warning, nil for none
	}{
		{"a stopped one is listed first", []map[string]any{
			ctr("blog-db", "db", "exited", map[string]string{"ballast.repo.path": "blog"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"a one-off is listed first", []map[string]any{
			ctr("shop-db-run-1", "db", "running", map[string]string{"ballast.repo.path": "wrong", "com.docker.compose.oneoff": "True"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"the only one is stopped", []map[string]any{
			ctr("shop-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"two run", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.repo.path": "blog"}),
			ctr("shop-db", "db", "paused", map[string]string{"ballast.repo.path": "shop"}),
			ctr("old-db", "db", "exited", nil),
		}, "", []string{`2 containers have the service name "db": blog-db (running), shop-db (paused).`}},
		{"two are stopped", []map[string]any{
			ctr("blog-db", "db", "exited", nil), ctr("shop-db", "db", "created", nil),
		}, "", []string{"blog-db (exited), shop-db (created)"}},
		{"another runs that never asked for a backup", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.group": "x"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"another runs that never asked for a backup, and the service is stopped", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.group": "x"}),
			ctr("shop-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", []string{"level=WARN", "stopped=shop-db", "blog-db (running)", "group"}},
		{"the one that runs has a mistyped enable label", []map[string]any{
			ctr("old-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.enabled": "true"}),
		}, "/repos/shop", []string{"stopped=old-db", "shop-db (running)", "enabled"}},
		{"two are stopped, and one has a mistyped enable label", []map[string]any{
			ctr("old-db", "db", "exited", map[string]string{"ballast.enable": "", "ballast.enabled": "true"}),
			ctr("shop-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"another never asked for a backup, and its labels conflict", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.repo": "local", "tagwright.backup.repo": "offsite"}),
			ctr("shop-db", "db", "exited", map[string]string{"ballast.enable": "", "tagwright.backup.enable": "true", "ballast.repo.path": "shop"}),
		}, "/repos/shop", []string{"stopped=shop-db", "blog-db (running)"}},
		{"another runs with a label that does not work", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.stop": "maybe"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.repo.path": "shop"}),
		}, "/repos/shop", nil},
		{"the one that runs has a label that does not work", []map[string]any{
			ctr("old-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}),
			ctr("shop-db", "db", "running", map[string]string{"ballast.stop": "maybe"}),
		}, "", []string{"container shop-db", "its labels do not work", "maybe"}},
		{"two run and work, beside one that does not", []map[string]any{
			ctr("bad-db", "db", "running", map[string]string{"ballast.stop": "maybe"}),
			ctr("blog-db", "db", "running", nil), ctr("shop-db", "db", "running", nil),
		}, "", []string{"2 containers", "blog-db (running), shop-db (running)."}},
		{"only one that never asked for a backup", []map[string]any{
			ctr("blog-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.enabled": "true"}),
		}, "", []string{"container blog-db", "ballast.enable is not set", `"enabled"`}},
		{"only a one-off", []map[string]any{
			ctr("shop-db-run-1", "db", "running", map[string]string{"com.docker.compose.oneoff": "True"}),
		}, "", []string{`service "db" not found`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t, tc.containers...)
			for _, repo := range []string{"/repos/db", "/repos/blog", "/repos/shop", "/repos/wrong"} {
				h.saved(repo, "db", "fs")
			}
			for _, args := range [][]string{{"backup", "db"}, {"check", "db"}, {"verify", "db"}, {"snapshots", "db"}, {"restore", "db", "--target", h.dir + "/out"}} {
				r := h.run(args...)
				if tc.repo == "" {
					if r.exit != 1 || len(r.restic) > 0 {
						t.Errorf("%s: exit %d, want 1 before restic runs\n%v", args[0], r.exit, r)
					}
					says(t, args[0]+": stderr", r.stderr, tc.says...)
					continue
				}
				if len(r.restic) == 0 {
					t.Errorf("%s: restic did not run\n%v", args[0], r)
				}
				says(t, args[0]+": stderr", r.stderr, tc.says...)
				if warned := strings.Contains(r.stderr, "using a stopped container"); warned != (tc.says != nil) {
					t.Errorf("%s: a warning about a stopped container: %v, want %v\n%v", args[0], warned, tc.says != nil, r)
				}
				for _, call := range r.restic {
					if !strings.HasPrefix(call, tc.repo+" ") {
						t.Errorf("%s: restic was called with %q, want repository %s", args[0], call, tc.repo)
					}
				}
			}
		})
	}
}

// A command names the label that does not work, and never says that there is no
// such service.
func TestBadLabelIsNamed(t *testing.T) {
	for _, tc := range []struct{ name, label, value string }{
		{"retention", "ballast.retention.daily", "seven"},
		{"enable", "ballast.enable", "ja"},
		{"stream", "ballast.stream.db.timeout", "soon"},
		{"conflict", "tagwright.backup.repo", "offsite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t,
				ctr("app-1", "", "running", map[string]string{"ballast.name": "app", "ballast.repo": "local", tc.label: tc.value}),
				ctr("web-1", "web", "running", nil))
			for _, cmd := range []string{"backup", "verify", "check", "snapshots"} {
				r := h.run(cmd, "app")
				if r.exit != 1 || len(r.restic) > 0 {
					t.Errorf("%s: exit %d, want 1 before restic runs\n%v", cmd, r.exit, r)
				}
				says(t, cmd+": stderr", r.stderr, strings.TrimPrefix(strings.TrimPrefix(tc.label, "tagwright.backup."), "ballast."), tc.value, "app-1")
			}

			h.saved("/repos/web", "web", "fs")
			for cmd, exit := range map[string]int{"inventory": 0, "snapshots": 1} {
				r := h.run(cmd)
				if r.exit != exit || !strings.Contains(r.stdout, "web") || strings.Contains(r.stdout, "app") {
					t.Errorf("%s: exit %d, want %d and web alone on stdout\n%v", cmd, r.exit, exit, r)
				}
				says(t, cmd+": stderr", r.stderr, `skipped service "app" (container app-1)`, tc.value)
			}
		})
	}
}

// A container that never asked for a backup does not hide the service whose name it
// has, and is named as skipped.
func TestSkippedContainerDoesNotHideTheService(t *testing.T) {
	h := newHost(t, ctr("blog-db", "db", "running", map[string]string{"ballast.enable": "", "ballast.group": "x"}),
		ctr("shop-db", "db", "exited", map[string]string{"ballast.repo.path": "shop"}))
	h.saved("/repos/shop", "db", "fs")
	for cmd, want := range map[string]struct {
		exit   int
		stdout string
	}{"inventory": {0, "shop"}, "snapshots": {1, "11111111"}} {
		r := h.run(cmd)
		if r.exit != want.exit || !strings.Contains(r.stdout, want.stdout) {
			t.Errorf("%s: exit %d, want %d and %q on stdout\n%v", cmd, r.exit, want.exit, want.stdout, r)
		}
		says(t, cmd+": stderr", r.stderr, `skipped service "db" (container blog-db)`, `"group"`)
	}
}

// A stopped leftover beside the service that runs is no service that is missing,
// whatever its labels say. The daemon never looks at it.
func TestStoppedLeftoverIsNotAService(t *testing.T) {
	for _, enable := range []map[string]string{nil, {"ballast.enable": "", "ballast.enabled": "true"}, {"ballast.stop": "maybe"}} {
		h := newHost(t, ctr("old", "app", "exited", enable), ctr("app-1", "app", "running", nil))
		h.saved("/repos/app", "app", "fs")
		for _, cmd := range []string{"snapshots", "inventory"} {
			if r := h.run(cmd); r.exit != 0 || r.stderr != "" || strings.Count(r.stdout, "app") == 0 {
				t.Errorf("labels %v, %s: exit %d, want 0 and nothing on stderr\n%v", enable, cmd, r.exit, r)
			}
		}
	}
}

// The document of "inventory --json" is all that goes to stdout.
func TestInventoryOfASharedName(t *testing.T) {
	h := newHost(t, ctr("blog-db", "db", "running", nil), ctr("shop-db", "db", "running", nil), ctr("old-db", "db", "exited", nil),
		ctr("bad", "bad", "running", map[string]string{"ballast.stop": "maybe"}))
	r := h.run("inventory", "--json")
	var inv inventoryRecord
	if err := json.Unmarshal([]byte(r.stdout), &inv); err != nil || r.exit != 0 {
		t.Fatalf("exit %d, %v\n%v", r.exit, err, r)
	}
	if len(inv.Services) != 2 {
		t.Errorf("%d services, want the two containers of db that run\n%v", len(inv.Services), r)
	}
	says(t, "stderr", r.stderr, `2 containers have the service name "db"`, "blog-db (running), shop-db (running)", `skipped service "bad"`)
}

// restore and snapshots use the repository the flags name, and say so.
func TestFlagsNameTheRepository(t *testing.T) {
	labels := map[string]string{"ballast.repo.path": "teams/app"}
	withSecret := map[string]string{"ballast.password-secret": "app-pw"}
	badLabel := map[string]string{"ballast.password-secret": "app-pw", "ballast.repo.path": "teams/app", "ballast.retention.daily": "seven"}
	const real = "the-real-password"
	pw := derived(t, "app")

	for _, tc := range []struct {
		name     string
		labels   map[string]string // of container app-1, nil for no container
		flags    []string
		repo, pw string
		says     []string // nil for an empty stderr
	}{
		{"no flag", labels, nil, "/repos/teams/app", pw, nil},
		{"both", labels, []string{"--destination", "offsite", "--repo-path", "old/app"}, "/offsite/old/app", pw,
			[]string{"using repository offsite:old/app", "not local:teams/app from the labels of container app-1"}},
		{"destination", labels, []string{"--destination", "offsite"}, "/offsite/teams/app", pw,
			[]string{"using repository offsite:teams/app", "not local:teams/app"}},
		{"repo path", labels, []string{"--repo-path", "old/app"}, "/repos/old/app", pw,
			[]string{"using repository local:old/app", "not local:teams/app"}},
		{"the same as the labels", labels, []string{"--destination", "local", "--repo-path", "teams/app"}, "/repos/teams/app", pw, nil},
		{"the labels' repository in another spelling", labels, []string{"--repo-path", "/teams/app/"}, "/repos/teams/app", pw, nil},
		{"another repository in another spelling", labels, []string{"--repo-path", "/old/app/"}, "/repos/old/app", pw,
			[]string{"using repository local:old/app", "not local:teams/app"}},
		{"no container, another spelling", nil, []string{"--destination", "offsite", "--repo-path", "/old/app/"}, "/offsite/old/app", pw, nil},
		{"the label's password secret stays", withSecret, []string{"--destination", "offsite"}, "/offsite/app", real,
			[]string{"using repository offsite:app"}},
		{"password secret beside a container without one", labels, []string{"--password-secret", "app-pw"}, "/repos/teams/app", real,
			[]string{`using the password in secret "app-pw"`, "container app-1"}},

		{"labels that do not work", badLabel, []string{"--destination", "offsite"}, "/offsite/teams/app", real,
			[]string{"retention.daily", "seven", "using repository offsite:teams/app"}},
		{"no container, the destination itself", nil, []string{"--destination", "offsite", "--repo-path", "/"}, "/offsite/", pw, nil},
		{"no container", nil, []string{"--destination", "offsite"}, "/offsite/app", pw, nil},
		{"no container, password secret", nil, []string{"--destination", "offsite", "--repo-path", "old/app", "--password-secret", "app-pw"}, "/offsite/old/app", real, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cs []map[string]any
			if tc.labels != nil {
				cs = append(cs, ctr("app-1", "app", "running", tc.labels))
			}
			h := newHost(t, cs...)
			for _, repo := range []string{"/repos/app", "/repos/teams/app", "/repos/old/app", "/offsite/app", "/offsite/teams/app", "/offsite/old/app", "/offsite/.root"} {
				h.saved(repo, "app", "fs")
			}
			for _, cmd := range [][]string{{"snapshots", "app"}, {"restore", "app", "--target", h.dir + "/out"}, {"check", "app", "--json"}} {
				r := h.run(append(cmd, tc.flags...)...)
				want := map[string]string{"snapshots": "snapshots --json", "restore": "restore 11111111aaaa --target " + h.dir + "/out", "check": "check"}[cmd[0]]
				if cmd[0] == "check" {
					// One line of records before the app went and after.
					id := strings.Replace(strings.Replace(tc.repo, "/repos/", "local:", 1), "/offsite/", "offsite:", 1)
					if strings.HasSuffix(id, ":") {
						id += "/"
					}
					ref := map[string]string{}
					if tc.labels != nil {
						ref = map[string]string{"container_id": "id-app-1", "container_name": "app-1"}
					}
					var c record.Check
					if err := json.Unmarshal([]byte(r.stdout), &c); err != nil || c.Service != "app" || c.RepoID != id || c.Result != "pass" || c.RuntimeRef == nil || !maps.Equal(c.RuntimeRef, ref) {
						t.Errorf("record of the check: %v, service=%q repo_id=%q result=%q runtime_ref=%v, want app, %s, pass, %v", err, c.Service, c.RepoID, c.Result, c.RuntimeRef, id, ref)
					}
				}
				if r.exit != 0 || !r.ran(tc.repo, tc.pw, want) {
					t.Errorf("%s: exit %d, want restic to run %q on %s with password %q\n%v", cmd[0], r.exit, want, tc.repo, tc.pw, r)
				}
				for _, call := range r.restic {
					if !strings.HasPrefix(call, tc.repo+" ") {
						t.Errorf("%s: restic was called with %q, want repository %s only", cmd[0], call, tc.repo)
					}
				}
				if tc.says == nil && r.stderr != "" {
					t.Errorf("%s: stderr is %q, want nothing", cmd[0], r.stderr)
				}
				says(t, cmd[0]+": stderr", r.stderr, tc.says...)
				if strings.Contains(r.stdout+r.stderr, real) {
					t.Errorf("%s printed the password\n%v", cmd[0], r)
				}
			}
		})
	}
}

// With --destination a restore needs no container, so it also runs when it is not
// sure which container is meant, and when no engine answers.
func TestDestinationWorksWithoutTheLabels(t *testing.T) {
	two := []map[string]any{ctr("blog-db", "db", "running", nil), ctr("shop-db", "db", "running", nil)}
	for _, tc := range []struct {
		name string
		h    *host
		sock string
		says string
	}{
		{"two containers", newHost(t, two...), "", "blog-db (running), shop-db (running)"},
		{"no socket", newHost(t), "/nonexistent/d.sock", "list containers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.h.saved("/offsite/db", "db", "fs")
			if tc.sock != "" {
				tc.h.sock = tc.sock
			}
			args := []string{"restore", "db", "--target", tc.h.dir + "/out"}
			if r := tc.h.run(args...); r.exit != 1 || len(r.restic) > 0 {
				t.Errorf("without --destination: exit %d, want 1 before restic runs\n%v", r.exit, r)
			} else {
				says(t, "stderr", r.stderr, tc.says, "--destination")
			}
			r := tc.h.run(append(args, "--destination", "offsite")...)
			if r.exit != 0 || !r.ran("/offsite/db", derived(t, "db"), "restore 11111111aaaa --target "+tc.h.dir+"/out") {
				t.Errorf("with --destination: exit %d, want a restore from /offsite/db\n%v", r.exit, r)
			}
			says(t, "stderr", r.stderr, "warning: ", tc.says, "using repository offsite:db", "--password-secret")
		})
	}
}

// A flag without a value, or one that cannot take effect, is an error and never a
// restore from somewhere else.
func TestFlagsThatCannotTakeEffect(t *testing.T) {
	h := newHost(t, ctr("app-1", "app", "running", nil))
	h.saved("/repos/app", "app", "fs")
	restore := []string{"restore", "app", "--target", h.dir + "/out"}
	for _, tc := range []struct {
		args []string
		says string
	}{
		{append(restore, "--destination", ""), "--destination is empty"},
		{append(restore, "--repo-path", ""), "--repo-path is empty"},
		{append(restore, "--password-secret", ""), "--password-secret is empty"},
		{append(restore, "--snapshot", ""), "--snapshot is empty"},
		{[]string{"snapshots", "app", "--destination", ""}, "--destination is empty"},
		{[]string{"snapshots", "--destination", "offsite"}, "need the name of a service"},
		{append(restore, "--destination", "nowhere"), `unknown destination "nowhere"`},
		{[]string{"check", "app", "--destination", ""}, "--destination is empty"},
		{[]string{"check", "app", "--destination", "nowhere"}, `unknown destination "nowhere"`},
		{[]string{"check", "gone"}, "pass --destination"},
		{[]string{"check", "../gone", "--destination", "local"}, "invalid service name"},
	} {
		r := h.run(tc.args...)
		if r.exit != 1 || len(r.restic) > 0 {
			t.Errorf("%q: exit %d, want 1 before restic runs\n%v", tc.args, r.exit, r)
		}
		says(t, "stderr", r.stderr, tc.says)
	}
}

// A password given where the name of its secret belongs is not repeated.
func TestPasswordSecretIsNotRepeated(t *testing.T) {
	h := newHost(t)
	for _, value := range []string{"hunter2", "hunter2/with/slashes"} {
		for _, args := range [][]string{{"snapshots", "app"}, {"restore", "app", "--target", h.dir + "/out"}} {
			r := h.run(append(args, "--destination", "offsite", "--password-secret", value)...)
			if r.exit != 1 || len(r.restic) > 0 {
				t.Errorf("exit %d, want 1 before restic runs\n%v", r.exit, r)
			}
			if strings.Contains(r.stdout+r.stderr, "hunter2") {
				t.Errorf("the value is in the output\n%v", r)
			}
			says(t, "stderr", r.stderr, "--password-secret", h.dir+"/secrets", "name of a secret")
		}
	}
}

// "latest" is the newest snapshot of the service's files. Whatever else the
// repository holds that the person could have meant is on stderr, and nothing of
// another service is ever restored for it.
func TestRestoreChoosesTheSnapshot(t *testing.T) {
	const a, b = ",host_id=h_aaaa", ",host_id=h_bbbb"
	for _, tc := range []struct {
		name     string
		saved    []string
		snapshot string   // --snapshot, "" for none
		want     string   // what restic restores, "" for an error
		says     []string // nil for an empty stderr
	}{
		{"files only", []string{"fs", "fs"}, "", "22222222aaaa", nil},
		{"a dump is newer", []string{"fs", "fs", "stream=log", "stream=db"}, "", "22222222aaaa", []string{"restoring the files of app, 22222222 of 2026-01-02T03:00:00Z",
			"also holds: stream=db, stream=log.", "newest of those is 44444444 of 2026-01-04T03:00:00Z (stream=db)", "--snapshot stream=db\n"}},
		{"a dump is newer, by name", []string{"fs", "fs", "stream=db"}, "latest", "22222222aaaa", []string{"--snapshot stream=db\n"}},
		{"a dump is older", []string{"stream=db", "fs"}, "", "22222222aaaa", []string{"22222222 of 2026-01-02", "11111111 of 2026-01-01T03:00:00Z (stream=db)"}},
		{"a folder of the latest", []string{"fs", "stream=db"}, "latest:/data/a:b", "11111111aaaa:/data/a:b", []string{"--snapshot stream=db\n"}},
		{"a tag of the user's own", []string{"fs", "fs,stream=db"}, "", "11111111aaaa", []string{"--snapshot stream=db\n"}},
		{"a newer one that does not say its kind", []string{"fs", "mine"}, "", "11111111aaaa", []string{"also holds: untagged.", "--snapshot 22222222\n"}},
		{"a named stream", []string{"stream=db", "stream=db2", "fs"}, "stream=db", "11111111aaaa", nil},
		{"dumps only", []string{"stream=log", "stream=db"}, "", "22222222aaaa",
			[]string{"holds files", "newest dump, 22222222 of 2026-01-02T03:00:00Z (stream=db)", "stream=db, stream=log", "--snapshot"}},
		{"no snapshot says its kind", []string{"mine", "yours"}, "", "22222222aaaa", []string{"22222222 of 2026-01-02"}},

		{"a stream that is not there", []string{"fs", "stream=db2"}, "stream=db", "", []string{"stream=db.", "fs, stream=db2"}},
		{"a stream, and no snapshot says its kind", []string{"mine"}, "stream=db", "", []string{"stream=db", "untagged"}},
		{"an empty repository", nil, "", "", []string{"no snapshots"}},

		{"an id", []string{"fs", "stream=db"}, "22222222", "22222222", nil},

		{"another service is newer", []string{"fs", "stream=db@web", "fs@web"}, "", "11111111aaaa", nil},
		{"a dump of another service is newer", []string{"stream=db", "stream=db@web"}, "stream=db", "11111111aaaa", nil},
		{"a dump that only another service has", []string{"fs", "stream=db@web"}, "stream=db", "", []string{"no snapshot of app", "stream=db", "holds: fs"}},
		{"a renamed service, and a dump that is there under the old name", []string{"stream=db@shop", "fs"}, "stream=db", "",
			[]string{"no snapshot of app in the repository is tagged stream=db. For app it holds: fs. It also holds snapshots saved for \"shop\".", "--snapshot", `"ballast snapshots app"`}},
		{"a renamed service, and files that are there under the old name", []string{"fs@shop", "stream=db"}, "", "22222222aaaa",
			[]string{"no snapshot of app holds files", "For app the repository holds: stream=db. It also holds snapshots saved for \"shop\".", `"ballast snapshots app"`}},
		{"only other services", []string{"fs@web", "stream=db@db", "fs@web"}, "", "",
			[]string{`saved for service "app", only for "db", "web"`, "--snapshot", `"ballast snapshots app"`}},
		{"only another service, by name", []string{"fs@web"}, "latest:/data", "", []string{`only for "web"`}},
		{"only another service, a dump", []string{"stream=db@web"}, "stream=db", "", []string{`only for "web"`}},
		{"only another tool", []string{"mine@nas"}, "", "", []string{`only for "nas"`}},
		{"an id of another service", []string{"fs", "fs@web"}, "22222222", "22222222", nil},
		{"tags of another service do not count", []string{"mine", "fs@web"}, "", "11111111aaaa", []string{"11111111 of 2026-01-01"}},

		{"this host", []string{"fs" + a, "fs" + a}, "", "22222222aaaa", nil},
		{"another host is newer", []string{"fs" + a, "fs" + b, "stream=db" + a}, "", "22222222aaaa",
			[]string{"more than one host", "22222222 of 2026-01-02T03:00:00Z (fs), is from host h_bbbb", "11111111 of 2026-01-01T03:00:00Z (fs) from this host (h_aaaa).", "--snapshot"}},
		{"a dump of another host is newer", []string{"stream=db" + a, "stream=db" + b}, "stream=db", "22222222aaaa", []string{"from host h_bbbb"}},
		{"dumps only, of two hosts", []string{"stream=db" + b, "stream=log" + a}, "", "22222222aaaa", []string{"holds files", "is from this host (h_aaaa).", "11111111 of 2026-01-01T03:00:00Z (stream=db) from host h_bbbb"}},
		{"another host is newer, with another kind", []string{"stream=db" + a, "fs" + b}, "stream=db", "11111111aaaa", []string{"is from this host (h_aaaa).", "22222222 of 2026-01-02T03:00:00Z (fs) from host h_bbbb"}},
		{"only another host", []string{"fs" + b}, "", "11111111aaaa", []string{"from host h_bbbb", "this host is h_aaaa"}},
		{"a host of another service", []string{"fs" + a, "fs" + b + "@web"}, "", "11111111aaaa", nil},
		{"from before snapshots named their host", []string{"fs", "fs"}, "", "22222222aaaa", nil},
		{"the first run of this release", []string{"fs", "fs" + a}, "", "22222222aaaa", nil},
		{"a host of an earlier release is newer", []string{"fs" + a, "fs"}, "", "22222222aaaa",
			[]string{"is from a host that it does not name", "11111111 of 2026-01-01T03:00:00Z (fs) from this host (h_aaaa)."}},
		{"two hosts, and this one has a new identity", []string{"fs,host_id=h_cccc", "fs" + b}, "", "22222222aaaa",
			[]string{"is from host h_bbbb", "from host h_cccc", "--snapshot. This host is h_aaaa\n"}},
		{"a dump that ended with the earlier release", []string{"stream=db", "fs" + a}, "stream=db", "11111111aaaa", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t, ctr("app-1", "app", "running", nil))
			h.saved("/repos/app", "app", tc.saved...)
			h.write("state/host_id", "h_aaaa\n", 0o644)
			args := []string{"restore", "app", "--target", h.dir + "/out"}
			if tc.snapshot != "" {
				args = append(args, "--snapshot", tc.snapshot)
			}
			r := h.run(args...)
			restored := ""
			for _, call := range r.restic {
				if f := strings.Fields(call); f[2] == "restore" {
					restored += f[3]
				}
			}
			if restored != tc.want || (r.exit == 0) != (tc.want != "") {
				t.Errorf("exit %d, restored %q, want %q\n%v", r.exit, restored, tc.want, r)
			}
			if tc.says == nil && r.stderr != "" {
				t.Errorf("stderr is %q, want nothing", r.stderr)
			}
			says(t, "stderr", r.stderr, tc.says...)
			if strings.Contains(r.stderr, "This host is") != strings.Contains(strings.Join(tc.says, ""), "This host is") {
				t.Errorf("stderr is %q, and the message names this host once or not at all", r.stderr)
			}
			if tc.want != "" {
				says(t, "stdout", r.stdout, "restored app (snapshot "+tc.want+")")
			}
		})
	}
}

// One repository that cannot be listed does not hide the others.
func TestSnapshotsListsWhatItCan(t *testing.T) {
	h := newHost(t,
		ctr("a", "a", "running", nil),
		ctr("b", "b", "running", map[string]string{"ballast.repo": "nowhere"}),
		ctr("c", "c", "running", nil),
		ctr("d", "d", "running", nil))
	h.saved("/repos/a", "a", "fs")
	h.saved("/repos/d", "d", "fs")
	r := h.run("snapshots")
	if r.exit != 1 || strings.Count(r.stdout, "11111111") != 2 {
		t.Errorf("exit %d, want 1 and the snapshots of a and d\n%v", r.exit, r)
	}
	says(t, "stderr", r.stderr, `"b" in nowhere:b`, `"c" in local:c`, "repository does not exist", "2 of 4 services are missing")

	h = newHost(t, ctr("a", "a", "running", nil), ctr("d", "d", "running", nil))
	h.saved("/repos/a", "a", "fs")
	h.saved("/repos/d", "d", "fs")
	if r := h.run("snapshots"); r.exit != 0 || r.stderr != "" || strings.Count(r.stdout, "11111111") != 2 {
		t.Errorf("exit %d, want 0 and two snapshots\n%v", r.exit, r)
	}
}

// key prints the derived password, with or without an engine, and says it when
// that is not the one the repository has.
func TestKeyWarnsAboutAPasswordSecret(t *testing.T) {
	want := derived(t, "app") + "\n"
	withSecret := map[string]string{"ballast.password-secret": "app-pw"}
	for _, tc := range []struct {
		name string
		h    *host
		says []string // nil for an empty stderr
	}{
		{"password secret", newHost(t, ctr("app-1", "app", "running", withSecret)), []string{"warning", "app-1", `"app-pw"`}},
		{"password secret, stopped", newHost(t, ctr("app-1", "app", "exited", withSecret)), []string{"app-1", `"app-pw"`}},
		{"password secret beside a label that does not work", newHost(t, ctr("app-1", "app", "running",
			map[string]string{"ballast.password-secret": "app-pw", "ballast.stop": "maybe"})), []string{"app-1", `"app-pw"`}},
		{"no password secret", newHost(t, ctr("app-1", "app", "running", nil), ctr("web-1", "web", "running", withSecret)), nil},
		{"no socket", newHost(t), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "no socket" {
				tc.h.sock = "/nonexistent/d.sock"
			}
			r := tc.h.run("key", "app")
			if r.stdout != want || r.exit != 0 {
				t.Errorf("exit %d, stdout %q, want 0 and the derived password alone", r.exit, r.stdout)
			}
			if tc.says == nil && r.stderr != "" {
				t.Errorf("stderr is %q, want nothing", r.stderr)
			}
			says(t, "stderr", r.stderr, tc.says...)
			if strings.Contains(r.stderr, "the-real-password") {
				t.Errorf("key printed the value of the secret\n%v", r)
			}
		})
	}
}

// A socket that takes the connection and never answers holds key up for a moment
// only, and the password is out before that.
func TestKeyWithAnEngineThatHangs(t *testing.T) {
	h := newHost(t)
	release := make(chan struct{})
	h.sock = serveUnix(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer close(release)
	start := time.Now()
	r := h.run("key", "app")
	if r.exit != 0 || r.stdout != derived(t, "app")+"\n" {
		t.Errorf("exit %d, want 0 and the derived password\n%v", r.exit, r)
	}
	if took := time.Since(start); took > 25*time.Second {
		t.Errorf("key took %v", took)
	}
}

// What ballast does not know in its config, and a config that is not there, is a
// warning, and the command goes on.
func TestConfigWarningsOnTheCommandLine(t *testing.T) {
	h := newHost(t, ctr("app-1", "app", "running", nil))
	cfg, err := os.ReadFile(filepath.Join(h.dir, "ballast.yml"))
	if err != nil {
		t.Fatal(err)
	}
	h.write("ballast.yml", string(cfg)+"retentions: \"daily=365\"\n", 0o644)
	r := h.run("backup", "app")
	if r.exit != 0 || !strings.Contains(r.stdout, "backup complete: app") {
		t.Errorf("exit %d, want a backup\n%v", r.exit, r)
	}
	says(t, "stderr", r.stderr, "level=WARN", "retentions")

	h.env = []string{"BALLAST_SECRETS_DIR=" + h.dir + "/secrets", "BALLAST_STATE_DIR=" + h.dir + "/state"}
	h.testArgs = []string{"--config", h.dir + "/ballast.yaml"}
	for _, args := range [][]string{{"key", "app"}, {"identity"}, {"inventory"}} {
		r := h.run(args...)
		if r.exit != 0 {
			t.Errorf("%s: exit %d, want 0\n%v", args[0], r.exit, r)
		}
		says(t, args[0]+": stderr", r.stderr, "level=WARN", h.dir+"/ballast.yaml does not exist")
	}
}

// Every command reads its config once, so one that comes through a pipe counts. The
// second read of a pipe finds nothing, and the command would go on with defaults.
func TestConfigFromAPipe(t *testing.T) {
	h := newHost(t, ctr("app-1", "app", "running", nil))
	h.saved("/repos/app", "app", "fs")
	h.write("state/host_id", "h_aaaa\n", 0o644)
	cfg, err := os.ReadFile(filepath.Join(h.dir, "ballast.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args        []string
		stdout, log string
	}{
		{[]string{"key", "app"}, derived(t, "app") + "\n", `"msg":"config: `},
		{[]string{"identity"}, "h_aaaa\n", `"msg":"config: `},
		{[]string{"restore", "app", "--target", h.dir + "/out"}, "restored app", `"msg":"config: `},
		{[]string{"backup", "app"}, "backup complete: app", `"msg":"config: `},
		{[]string{"daemon"}, "", `"msg":"daemon: config: `},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			var out, errs lockedBuffer
			cmd := exec.Command(filepath.Join(h.dir, "ballast"), append(tc.args, "--config", "/dev/stdin")...)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"), "BALLAST_SOCKET="+h.sock)
			cmd.Stdin = strings.NewReader("log: {format: json}\nretentions: daily=365\n" + string(cfg))
			cmd.Stdout, cmd.Stderr = &out, &errs
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if tc.args[0] == "daemon" { // it runs until it is told to stop
				for deadline := time.Now().Add(10 * time.Second); !strings.Contains(errs.String(), tc.log) && time.Now().Before(deadline); {
					time.Sleep(20 * time.Millisecond)
				}
				_ = cmd.Process.Signal(os.Interrupt)
			}
			if err := cmd.Wait(); err != nil || !strings.HasPrefix(out.String(), tc.stdout) {
				t.Errorf("%v, want %q\nstdout: %s", err, tc.stdout, out.String())
			}
			says(t, "stderr", errs.String(), tc.log, "retentions")
		})
	}
}

// imageEnv is what the ENV lines of the image we ship set, read from the last
// stage of the Dockerfile.
func imageEnv(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	stages := strings.Split(string(b), "\nFROM ")
	var env []string
	for _, line := range strings.Split(stages[len(stages)-1], "\n") {
		if pairs, ok := strings.CutPrefix(line, "ENV "); ok {
			env = append(env, strings.Fields(pairs)...)
		}
	}
	return env
}

// A link that leads to a path of ballast's image is left out of the backup, by
// every command that makes one. The image itself tells ballast that it is one, so
// the name in the Dockerfile has to be the one ballast reads. Without it, as on a
// host, the path is the real data. /etc is on the root file system in both.
func TestImageSaysThatBallastRunsInAContainer(t *testing.T) {
	for _, command := range [][]string{{"backup", "app"}, {"daemon"}} {
		for _, tc := range []struct {
			name string
			env  []string
			left bool
		}{
			{"in the image", imageEnv(t), true},
			{"on a host", nil, false},
		} {
			t.Run(command[0]+" "+tc.name, func(t *testing.T) {
				app := ctr("app-1", "app", "running", map[string]string{"ballast.schedule": "@every 1s"})
				app["Mounts"] = []map[string]any{{"Type": "bind", "Source": "/srv/app", "Destination": "/data", "RW": true}}
				h := newHost(t, app)
				link := filepath.Join(h.dir, "srv/app")
				h.write("srv/x", "", 0o644)
				if err := os.Symlink("/etc", link); err != nil {
					t.Fatal(err)
				}
				h.write("ballast.yml", "destinations:\n  local: {url: /repos}\ndefault_destination: local\nhost_roots: {/srv: "+h.dir+"/srv}\n"+
					"secrets_dir: "+h.dir+"/secrets\nstate_dir: "+h.dir+"/state\n", 0o644)

				var out lockedBuffer
				cmd := exec.Command(filepath.Join(h.dir, "ballast"), command...)
				cmd.Env = append(append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
					"BALLAST_SOCKET="+h.sock, "BALLAST_CONFIG="+filepath.Join(h.dir, "ballast.yml")), tc.env...)
				cmd.Stdout, cmd.Stderr = &out, &out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				if command[0] == "daemon" { // it runs until it is told to stop
					for deadline := time.Now().Add(20 * time.Second); !strings.Contains(out.String(), "/srv/app") && time.Now().Before(deadline); {
						time.Sleep(20 * time.Millisecond)
					}
					_ = cmd.Process.Signal(os.Interrupt)
				}
				_ = cmd.Wait()

				says(t, "the output", out.String(), "/srv/app", "host_roots")
				if got := strings.Contains(out.String(), "Nothing of it was saved"); got != tc.left {
					t.Errorf("says that nothing was saved: %v, want %v\n%s", got, tc.left, out.String())
				}
				calls, err := os.ReadFile(filepath.Join(h.dir, "restic.log"))
				if err != nil {
					t.Fatal(err)
				}
				if got := !strings.Contains(string(calls), link); got != tc.left {
					t.Errorf("left out of the backup: %v, want %v\nrestic: %s", got, tc.left, calls)
				}
			})
		}
	}
}
