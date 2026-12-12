// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package notify is observatory's publisher half of sc-component-notifier:
// it turns a service health transition into one POST to the notifier's
// ingest route and does nothing else. Routing, channel selection,
// severity gating, retries, deduplication and cooldown all live in the
// notifier.
//
// There is no goroutine, retry loop or queue here: the POST is made inline
// on the caller's goroutine or not at all. A second retry layer would
// duplicate the notifier's durable delivery queue, and on Lambda a
// background goroutine is frozen the moment the handler returns.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	eventsPath     = "/api/v1/events"
	publishTimeout = 15 * time.Second
	userAgent      = "sc-component-observatory/notify (+https://github.com/simple-container-com/sc-component-observatory)"
)

// Severity levels, matching the notifier's ordinal gate. Anything an
// operator must act on is warning or above: a channel's default minimum is
// warning, so an `info` event is dropped unless a channel opts in.
const (
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityError   = "error"
)

// Event kinds this component publishes.
const (
	KindServiceDown      = "service.down"
	KindServiceRecovered = "service.recovered"
)

// unresolvedMarkers are SC placeholder prefixes that must never appear in
// a configured URL; SC leaves an unresolved placeholder in place verbatim.
var unresolvedMarkers = []string{"${secret:", "${resource:", "$sc:", "${auth:"}

// Event is the wire shape of POST /api/v1/events.
type Event struct {
	ID       string            `json:"id"`
	Source   string            `json:"source"`
	Kind     string            `json:"kind"`
	Severity string            `json:"severity"`
	Subject  string            `json:"subject"`
	Title    string            `json:"title"`
	Body     string            `json:"body,omitempty"`
	URL      string            `json:"url,omitempty"`
	At       time.Time         `json:"at"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// Publisher is the seam the health tick depends on.
type Publisher interface {
	Publish(ctx context.Context, ev Event) error
	Enabled() bool
}

// Disabled is the no-op publisher used when no notifier is configured.
type Disabled struct{}

func (Disabled) Publish(context.Context, Event) error { return nil }
func (Disabled) Enabled() bool                        { return false }

// Config is the notify wiring, read from env.
type Config struct {
	// BaseURL is the notifier's base URL. Empty means notifications are
	// off, which is a legitimate configuration.
	BaseURL string
	// Token is this tenant's notifier-minted `op:"event"` JWT.
	Token      string
	HTTPClient *http.Client
	Log        *slog.Logger
}

// FromEnv reads the wiring: the explicit NOTIFY_URL/NOTIFY_TOKEN win,
// then the SC_NOTIFY_URL/SC_NOTIFY_TOKEN SC injects into a component that
// declares `uses: [<notifier>]`.
func FromEnv(getenv func(string) string) (url, token string) {
	pick := func(a, b string) string {
		if v := strings.TrimSpace(getenv(a)); v != "" {
			return v
		}
		return strings.TrimSpace(getenv(b))
	}
	return pick("NOTIFY_URL", "SC_NOTIFY_URL"), pick("NOTIFY_TOKEN", "SC_NOTIFY_TOKEN")
}

// Emitter publishes events to a notifier service.
type Emitter struct {
	baseURL string
	token   string
	http    *http.Client
	log     *slog.Logger
}

// New builds the publisher. No BaseURL gives Disabled. A half-wired
// config (token without URL, URL without token, an unresolved placeholder)
// is an error, so it fails the deploy instead of the first incident.
func New(cfg Config) (Publisher, error) {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	token := strings.TrimSpace(cfg.Token)

	if base == "" {
		if token != "" {
			return nil, fmt.Errorf("notify token is set but the notifier URL is empty — the notifier wiring is half-done")
		}
		log.Info("notifications off: no notifier URL configured")
		return Disabled{}, nil
	}
	for _, m := range unresolvedMarkers {
		if strings.Contains(base, m) {
			return nil, fmt.Errorf("notifier URL holds an unresolved SC placeholder (%q)", base)
		}
	}
	if token == "" {
		return nil, fmt.Errorf("notifier URL is set to %s but the token is empty — every event would be refused with a 401", base)
	}
	c := cfg.HTTPClient
	if c == nil {
		c = &http.Client{Timeout: publishTimeout}
	}
	log.Info("notifications on", "notifyUrl", base)
	return &Emitter{baseURL: base, token: token, http: c, log: log}, nil
}

func (e *Emitter) Enabled() bool { return true }

// Publish POSTs one event, inline, once.
func (e *Emitter) Publish(ctx context.Context, ev Event) error {
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	url := e.baseURL + eventsPath
	e.log.Info("publishing event", "kind", ev.Kind, "severity", ev.Severity, "subject", ev.Subject, "eventId", ev.ID, "url", url)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build event request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := e.http.Do(req)
	if err != nil {
		return fmt.Errorf("post event to %s: %w", url, err)
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("notifier refused the event token (HTTP %d): the token was not minted by this notifier's signingKey: %s",
			resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("notifier returned HTTP %d for %s: %s", resp.StatusCode, ev.Kind, strings.TrimSpace(string(snippet)))
	}
	return nil
}
