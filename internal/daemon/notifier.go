// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/tagwright/courier"

	"github.com/tagwright/ballast/internal/config"
	"github.com/tagwright/ballast/internal/engine"
	"github.com/tagwright/ballast/internal/secret"
)

// BuildNotifier maps cfg's notification channels and telemetry sinks onto
// beacon's own config types and builds a Beacon. If cfg configures no
// notification channel at all, beacon's built-in "log" backend is added as
// the always-on floor, so a run's outcome is never silently unreported.
//
// This is the single shared wiring path: the daemon uses it to build the
// notifier a scheduled run reports through, and the CLI's "ballast backup"
// uses it (via commonDeps.withNotifier) so an ad hoc run reports through
// exactly the same channels.
func BuildNotifier(cfg *config.Config, resolver secret.Resolver) (*courier.Beacon, error) {
	channels := make([]courier.ChannelConfig, 0, len(cfg.Notifications))
	for i, c := range cfg.Notifications {
		level, err := parseLevel(c.MinLevel)
		if err != nil {
			return nil, fmt.Errorf("daemon: notification channel %d (%s): %w", i, c.Type, err)
		}
		channels = append(channels, courier.ChannelConfig{
			Type:     c.Type,
			MinLevel: level,
			Settings: c.Settings,
		})
	}
	if len(channels) == 0 {
		channels = append(channels, courier.ChannelConfig{Type: "log"})
	}

	telemetry := make([]courier.TelemetryConfig, 0, len(cfg.Telemetry))
	for _, t := range cfg.Telemetry {
		telemetry = append(telemetry, courier.TelemetryConfig{
			Type:     t.Type,
			Settings: t.Settings,
		})
	}

	// The channels as configured come first, for an error that names the user's own
	// type and the place in the config.
	beaconCfg := courier.Config{Channels: channels, Telemetry: telemetry}
	if _, err := courier.New(beaconCfg, courier.SecretResolver(resolver)); err != nil {
		return nil, err
	}
	for i, c := range channels {
		settings := map[string]string{}
		maps.Copy(settings, c.Settings)
		settings[realType] = c.Type
		channels[i].Type, channels[i].Settings = cutChannel, settings
	}
	return courier.New(beaconCfg, courier.SecretResolver(resolver))
}

// parseLevel maps a config.ChannelConfig.MinLevel string onto a
// courier.Level. An empty value means "receive everything" (LevelInfo).
func parseLevel(s string) (courier.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return courier.LevelInfo, nil
	case "warn", "warning":
		return courier.LevelWarning, nil
	case "error":
		return courier.LevelError, nil
	default:
		return 0, fmt.Errorf("unknown notification level %q", s)
	}
}

// notifyTimeout bounds one notification, all its channels together.
const notifyTimeout = 30 * time.Second

// notifyDrain is how long a stopping daemon goes on delivering the
// notifications still queued.
const notifyDrain = 10 * time.Second

// maxNotifyBody bounds the text of a notification, in bytes, without cutLine. A chat
// channel refuses a message past its own limit, a few thousand characters, and
// restic's errors can be longer than that.
const maxNotifyBody = 1500

// maxPushover is Pushover's own limit, in characters. The line that says the text
// was cut counts.
const maxPushover = 1024

const cutLine = "... (cut short, the log has the rest)"

// cutChannel is the type of every channel BuildNotifier makes. It cuts the text and
// hands it to a channel of the type that its setting realType names. An alert of a
// backup does not come through notify, so this is the one place all of them pass.
const (
	cutChannel = "ballast-cut"
	realType   = "ballast-type"
)

func init() {
	courier.RegisterBackend(cutChannel, func(settings map[string]string, resolve courier.SecretResolver) (courier.Backend, error) {
		kind := settings[realType]
		to, err := courier.New(courier.Config{Channels: []courier.ChannelConfig{{Type: kind, Settings: settings}}}, resolve)
		return cutter{kind, to}, err
	})
}

type cutter struct {
	kind string
	to   *courier.Beacon
}

func (c cutter) Name() string { return c.kind }

func (c cutter) Send(ctx context.Context, n courier.Notification) error {
	if len(n.Body) > maxNotifyBody {
		n.Body = strings.ToValidUTF8(n.Body[:maxNotifyBody], "") + cutLine
	}
	if text := []rune(n.Body); c.kind == "pushover" && len(text) > maxPushover {
		n.Body = string(text[:maxPushover-len(cutLine)]) + cutLine
	}
	err := c.to.Notify(ctx, n)
	if all, ok := err.(interface{ Unwrap() []error }); ok {
		return errors.Unwrap(all.Unwrap()[0]) // the one channel's own error, since the name is added again
	}
	return err
}

// sender is what notify needs: the notifier itself, which delivers before it
// returns, or the outbox in front of it, which does not.
type sender interface {
	Notify(context.Context, courier.Notification) error
}

// notify sends a notification to every configured channel. It does nothing
// without a notifier, since not every deployment configures alerting, and logs
// a delivery that fails. Credentials in a URL are left out of the text.
func notify(log *slog.Logger, to sender, level courier.Level, title, body string) {
	if b, ok := to.(*courier.Beacon); to == nil || ok && b == nil {
		return
	}
	body = engine.HideURLCredentials(body)
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	if err := to.Notify(ctx, courier.Notification{Title: title, Body: body, Level: level}); err != nil {
		log.Warn("daemon: notify failed", "title", title, "error", err)
	}
}

// outbox delivers notifications one at a time from a goroutine of its own, so
// that a slow channel does not hold up whoever sends them. The event watch and
// the scheduler send through it.
type outbox struct {
	beacon *courier.Beacon
	log    *slog.Logger

	mu    sync.Mutex
	queue []courier.Notification // the first one is being delivered

	wake chan struct{}
	stop chan struct{} // closed when nothing more will be queued
	done chan struct{} // closed when the queue has been worked off after that
}

func newOutbox(beacon *courier.Beacon, log *slog.Logger) *outbox {
	o := &outbox{
		beacon: beacon,
		log:    log,
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go o.deliver()
	return o
}

// Notify queues n and returns at once.
func (o *outbox) Notify(_ context.Context, n courier.Notification) error {
	if o.beacon == nil {
		return nil
	}
	o.mu.Lock()
	o.queue = append(o.queue, n)
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return nil
}

func (o *outbox) deliver() {
	defer close(o.done)
	for {
		if n, ok := o.first(); ok {
			ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
			if err := o.beacon.Notify(ctx, n); err != nil {
				o.log.Warn("daemon: notify failed", "title", n.Title, "error", err)
			}
			cancel()
			o.mu.Lock()
			o.queue = o.queue[1:]
			o.mu.Unlock()
			continue
		}
		select {
		case <-o.wake:
		case <-o.stop:
			if _, more := o.first(); !more {
				return
			}
		}
	}
}

func (o *outbox) first() (n courier.Notification, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queue) == 0 {
		return n, false
	}
	return o.queue[0], true
}

// close waits up to notifyDrain for the queue to be delivered and logs what was
// not. Nothing may be queued after it.
func (o *outbox) close() {
	close(o.stop)
	select {
	case <-o.done:
		return
	case <-time.After(notifyDrain):
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, n := range o.queue {
		o.log.Error("daemon: stopped before this notification was delivered", "title", n.Title, "body", n.Body)
	}
}
