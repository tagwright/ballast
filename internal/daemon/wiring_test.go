// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/secret"
)

// These cover the daemon's config-to-collaborator translation wiring: the small
// pure resolvers that map a loaded Config and the environment onto the concrete
// values Run threads into the scheduler, the runtime adapters, and the notifier.
// They are Level-2 wiring in miniature (config in, wired value out), and the
// bugs they guard against are the quiet ones: a window string parsed wrong, an
// env socket override ignored, a bad notification level swallowed instead of
// refused.

// TestSchedulerConfig_ParsesWindow proves a "HH:MM-HH:MM" window is split into
// the two clock-time bounds schedule.Config wants, and that splay and
// concurrency carry through unchanged.
func TestSchedulerConfig_ParsesWindow(t *testing.T) {
	splayOff := false
	cfg := &config.Config{
		Window:      "01:30-05:45",
		Concurrency: 3,
		Splay:       &splayOff,
	}
	got, err := schedulerConfig(cfg)
	if err != nil {
		t.Fatalf("schedulerConfig with a valid window returned an error: %v", err)
	}
	if got.WindowStart != "01:30" || got.WindowEnd != "05:45" {
		t.Fatalf("window not split into its bounds: got start %q end %q, want 01:30 / 05:45", got.WindowStart, got.WindowEnd)
	}
	if got.Concurrency != 3 {
		t.Errorf("concurrency did not carry through: got %d, want 3", got.Concurrency)
	}
	if got.Splay == nil || *got.Splay {
		t.Errorf("splay did not carry through: got %v, want a pointer to false", got.Splay)
	}
}

// TestSchedulerConfig_RejectsMalformedWindow proves a window that is not a
// two-part "start-end" string surfaces as an error rather than being silently
// dropped or half-applied.
func TestSchedulerConfig_RejectsMalformedWindow(t *testing.T) {
	cfg := &config.Config{Window: "0130"}
	_, err := schedulerConfig(cfg)
	if err == nil {
		t.Fatal("a malformed window was accepted: schedulerConfig returned no error")
	}
	if !strings.Contains(err.Error(), "window") {
		t.Fatalf("window error does not name the offending field: %v", err)
	}
}

// TestSchedulerConfig_EmptyWindowLeavesBoundsUnset proves the no-window case
// leaves both bounds empty (a 24h window) rather than tripping the parse.
func TestSchedulerConfig_EmptyWindowLeavesBoundsUnset(t *testing.T) {
	got, err := schedulerConfig(&config.Config{})
	if err != nil {
		t.Fatalf("an empty window returned an error: %v", err)
	}
	if got.WindowStart != "" || got.WindowEnd != "" {
		t.Fatalf("an empty window set bounds: got start %q end %q, want both empty", got.WindowStart, got.WindowEnd)
	}
}

// TestDockerSocket_Resolution proves the Docker socket path precedence:
// cfg.Socket wins, then DOCKER_HOST with any unix:// scheme stripped, then the
// conventional default.
func TestDockerSocket_Resolution(t *testing.T) {
	t.Run("cfg.Socket wins", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "unix:///env/should/lose.sock")
		if got := dockerSocket(&config.Config{Socket: "/cfg/wins.sock"}); got != "/cfg/wins.sock" {
			t.Fatalf("cfg.Socket did not win: got %q", got)
		}
	})
	t.Run("DOCKER_HOST with scheme stripped", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "unix:///env/docker.sock")
		if got := dockerSocket(&config.Config{}); got != "/env/docker.sock" {
			t.Fatalf("DOCKER_HOST not resolved with its unix:// scheme stripped: got %q", got)
		}
	})
	t.Run("falls back to the conventional default", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "")
		if got := dockerSocket(&config.Config{}); got != defaultDockerSocket {
			t.Fatalf("no cfg.Socket and no DOCKER_HOST did not fall back to the default: got %q, want %q", got, defaultDockerSocket)
		}
	})
}

// TestPodmanSocket_Resolution proves the Podman socket precedence: cfg.Socket,
// then CONTAINER_HOST with its scheme stripped, then empty (which defers to
// runtime.NewPodman's own rootless/rootful default).
func TestPodmanSocket_Resolution(t *testing.T) {
	t.Run("cfg.Socket wins", func(t *testing.T) {
		t.Setenv("CONTAINER_HOST", "unix:///env/should/lose.sock")
		if got := podmanSocket(&config.Config{Socket: "/cfg/wins.sock"}); got != "/cfg/wins.sock" {
			t.Fatalf("cfg.Socket did not win: got %q", got)
		}
	})
	t.Run("CONTAINER_HOST with scheme stripped", func(t *testing.T) {
		t.Setenv("CONTAINER_HOST", "unix:///run/podman.sock")
		if got := podmanSocket(&config.Config{}); got != "/run/podman.sock" {
			t.Fatalf("CONTAINER_HOST not resolved with its unix:// scheme stripped: got %q", got)
		}
	})
	t.Run("empty defers to the adapter default", func(t *testing.T) {
		t.Setenv("CONTAINER_HOST", "")
		if got := podmanSocket(&config.Config{}); got != "" {
			t.Fatalf("no cfg.Socket and no CONTAINER_HOST should yield empty (adapter default), got %q", got)
		}
	})
}

// TestParseLevel proves each accepted severity string maps to its courier.Level,
// that an empty value means "everything" (Info), and that an unknown level is
// refused rather than silently defaulted.
func TestParseLevel(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want courier.Level
	}{
		{"", courier.LevelInfo},
		{"info", courier.LevelInfo},
		{"INFO", courier.LevelInfo},
		{"warn", courier.LevelWarning},
		{" warning ", courier.LevelWarning},
		{"error", courier.LevelError},
	} {
		lvl, err := parseLevel(tc.in)
		if err != nil {
			t.Fatalf("parseLevel(%q) errored on a valid level: %v", tc.in, err)
		}
		if lvl != tc.want {
			t.Errorf("parseLevel(%q) = %v, want %v", tc.in, lvl, tc.want)
		}
	}

	if _, err := parseLevel("bogus"); err == nil {
		t.Fatal("parseLevel accepted an unknown level: it must refuse, not silently default")
	}
}

// TestBuildNotifier_AddsLogFloorWhenNoChannels proves that a config declaring no
// notification channel still gets beacon's always-on "log" backend, so a run's
// outcome is never silently unreported.
func TestBuildNotifier_AddsLogFloorWhenNoChannels(t *testing.T) {
	resolver := secret.FileEnvResolver(t.TempDir())
	b, err := BuildNotifier(&config.Config{}, resolver)
	if err != nil {
		t.Fatalf("BuildNotifier with no channels errored: %v", err)
	}
	if b == nil {
		t.Fatal("BuildNotifier returned a nil beacon with no error")
	}
}

// TestBuildNotifier_RejectsBadChannelLevel proves a notification channel with an
// unparseable MinLevel fails the whole notifier build loudly, naming the channel,
// rather than wiring up a beacon that quietly drops that channel.
func TestBuildNotifier_RejectsBadChannelLevel(t *testing.T) {
	resolver := secret.FileEnvResolver(t.TempDir())
	cfg := &config.Config{
		Notifications: []config.ChannelConfig{
			{Type: "log", MinLevel: "bogus"},
		},
	}
	_, err := BuildNotifier(cfg, resolver)
	if err == nil {
		t.Fatal("a channel with an invalid MinLevel was accepted: BuildNotifier returned no error")
	}
	if !strings.Contains(err.Error(), "notification channel") {
		t.Fatalf("BuildNotifier error does not identify the offending channel: %v", err)
	}
}

// TestNoChannelGetsMoreThanItTakes sends an alert of the daemon and one of a backup
// to two channels. A text over 1,500 bytes is cut there, never inside a character,
// and says so. A message to Pushover has 1,024 characters at most, whatever their
// size in bytes, and the line that says it was cut counts.
func TestNoChannelGetsMoreThanItTakes(t *testing.T) {
	const cut = "... (cut short, the log has the rest)"
	var pushover, ntfy string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pushover" {
			pushover = r.FormValue("message")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		ntfy = string(body)
	}))
	defer server.Close()
	b, err := BuildNotifier(&config.Config{Notifications: []config.ChannelConfig{
		{Type: "pushover", Settings: map[string]string{"endpoint": server.URL + "/pushover", "token_secret": "token", "user_secret": "user"}},
		{Type: "ntfy", Settings: map[string]string{"server": server.URL, "topic": "ntfy"}},
	}}, func(name string) (string, error) { return name, nil })
	if err != nil {
		t.Fatal(err)
	}

	send := map[string]func(string){
		"the daemon": func(body string) { notify(discardLog(), b, courier.LevelError, "title", body) },
		"a backup": func(body string) {
			if err := b.Notify(context.Background(), courier.Notification{Title: "title", Body: body, Level: courier.LevelError}); err != nil {
				t.Error(err)
			}
		},
	}
	for from, send := range send {
		for _, char := range []string{"a", "\u00e4", "\u6f22", "\U0001f40b"} {
			for _, n := range []int{1, 375, 376, 987, 988, 1023, 1024, 1025, 1500, 1501, 5000} {
				body := strings.Repeat(char, n)
				pushover, ntfy = "", ""
				send(body)

				rest := body
				if len(body) > 1500 {
					rest = strings.Repeat(char, 1500/len(char)) + cut
				}
				if ntfy != rest {
					t.Errorf("%s, %d of %q: ntfy got %d bytes, want %d", from, n, char, len(ntfy), len(rest))
				}
				if utf8.RuneCountInString(rest) > 1024 {
					rest = strings.Repeat(char, 1024-len(cut)) + cut
				}
				if pushover != rest {
					t.Errorf("%s, %d of %q: pushover got %d characters, want %d", from, n, char, utf8.RuneCountInString(pushover), utf8.RuneCountInString(rest))
				}
			}
		}
	}
}

// TestBuildNotifier_LongResticError sends the alert of a failed backup, with an error
// of restic that is as long as ballast keeps one, to Discord, which refuses more than
// 4,096 characters. The cut falls inside a file name, on each byte of a character. A
// refusal names the channel once.
func TestBuildNotifier_LongResticError(t *testing.T) {
	const cut = "... (cut short, the log has the rest)"
	var got string
	status := http.StatusNoContent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message struct {
			Embeds []struct{ Description string }
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil || len(message.Embeds) != 1 {
			t.Errorf("discord got %+v, %v", message, err)
			return
		}
		got = message.Embeds[0].Description
		w.WriteHeader(status)
	}))
	defer server.Close()
	b, err := BuildNotifier(&config.Config{Notifications: []config.ChannelConfig{
		{Type: "discord", Settings: map[string]string{"webhook_secret": "webhook"}},
	}}, func(string) (string, error) { return server.URL, nil })
	if err != nil {
		t.Fatal(err)
	}
	for pad := range 4 {
		body := "Backup for app failed after 3s: " + strings.Repeat("x", pad) + strings.Repeat("error: open /srv/\U0001f40b\u6f22\u00e4/f: permission denied\n", 80)
		if err := b.Notify(context.Background(), courier.Notification{Title: "Backup FAILED: app", Body: body, Level: courier.LevelError}); err != nil {
			t.Error(err)
		}
		text, ok := strings.CutSuffix(got, cut)
		if !ok || !strings.HasPrefix(body, text) || len(text) > 1500 || len(text) < 1497 || !utf8.ValidString(text) {
			t.Errorf("pad %d: of %d bytes discord got %d, want the first 1,500 at most, whole characters only, and the line that says so: ...%q", pad, len(body), len(got), got[max(0, len(got)-60):])
		}
	}

	status = http.StatusBadRequest
	err = b.Notify(context.Background(), courier.Notification{Title: "title", Body: "body", Level: courier.LevelError})
	if err == nil || strings.Count(err.Error(), "beacon: discord: ") != 1 || !strings.Contains(err.Error(), "400") {
		t.Errorf("a refusal reads %v, want the channel once and the status", err)
	}
}

// TestBuildNotifier_UnknownType: the error has the type and the place in the config.
func TestBuildNotifier_UnknownType(t *testing.T) {
	_, err := BuildNotifier(&config.Config{Notifications: []config.ChannelConfig{{Type: "log"}, {Type: "pigeon"}}}, secret.FileEnvResolver(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "channel 1") || strings.Contains(err.Error(), "channel 0") || !strings.Contains(err.Error(), `"pigeon"`) {
		t.Errorf("BuildNotifier = %v, want an error about pigeon in channel 1", err)
	}
}

// TestBuildNotifier_PushoverWithoutASecret: a channel that lacks a setting stops the
// start, and the error names the channel by its place in the config.
func TestBuildNotifier_PushoverWithoutASecret(t *testing.T) {
	_, err := BuildNotifier(&config.Config{Notifications: []config.ChannelConfig{
		{Type: "log"}, {Type: "pushover", Settings: map[string]string{"token_secret": "token"}},
	}}, secret.FileEnvResolver(t.TempDir()))
	if err == nil || !strings.Contains(err.Error(), "channel 1") || strings.Contains(err.Error(), "channel 0") || !strings.Contains(err.Error(), "user_secret") {
		t.Errorf("BuildNotifier = %v, want an error about user_secret of channel 1", err)
	}
}
