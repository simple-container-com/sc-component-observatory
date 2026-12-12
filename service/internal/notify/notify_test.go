// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

func TestFromEnv_ExplicitWinsOverUses(t *testing.T) {
	env := map[string]string{"NOTIFY_URL": "http://a", "NOTIFY_TOKEN": "ta", "SC_NOTIFY_URL": "http://b", "SC_NOTIFY_TOKEN": "tb"}
	u, tok := FromEnv(func(k string) string { return env[k] })
	if u != "http://a" || tok != "ta" {
		t.Errorf("got %q %q, want the explicit pair", u, tok)
	}
	delete(env, "NOTIFY_URL")
	delete(env, "NOTIFY_TOKEN")
	u, tok = FromEnv(func(k string) string { return env[k] })
	if u != "http://b" || tok != "tb" {
		t.Errorf("got %q %q, want the uses: pair", u, tok)
	}
}

func TestNew_Outcomes(t *testing.T) {
	if p, err := New(Config{}); err != nil || p.Enabled() {
		t.Errorf("empty config: want Disabled, got %v %v", p, err)
	}
	for name, cfg := range map[string]Config{
		"token without url": {Token: "t"},
		"url without token": {BaseURL: "http://n"},
		"placeholder url":   {BaseURL: "${resource:n.url}", Token: "t"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPublish_PostsEventWithBearer(t *testing.T) {
	var gotAuth, gotPath string
	var got Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	p, err := New(Config{BaseURL: srv.URL + "/", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(context.Background(), Event{ID: "x", Kind: KindServiceDown, Severity: SeverityError}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" || gotPath != "/api/v1/events" || got.ID != "x" || got.At.IsZero() {
		t.Errorf("auth=%q path=%q event=%+v", gotAuth, gotPath, got)
	}
}

func TestPublish_RefusedTokenIsNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer srv.Close()
	p, _ := New(Config{BaseURL: srv.URL, Token: "t"})
	err := p.Publish(context.Background(), Event{ID: "x"})
	if err == nil || !strings.Contains(err.Error(), "refused the event token") {
		t.Errorf("err = %v", err)
	}
}

func res(stack, status string, at time.Time) registry.HealthResult {
	return registry.HealthResult{Stack: stack, Status: status, At: at}
}

func TestTransitions_OnlyEdges(t *testing.T) {
	at := time.Unix(1700000000, 0)
	cases := []struct {
		name   string
		prev   string
		now    string
		wantK  string
		wantNo bool
	}{
		{"up to down pages", registry.HealthUp, registry.HealthDown, KindServiceDown, false},
		{"first probe failing pages", "", registry.HealthDown, KindServiceDown, false},
		{"unknown to down pages", registry.HealthUnknown, registry.HealthDown, KindServiceDown, false},
		{"still down is silent", registry.HealthDown, registry.HealthDown, "", true},
		{"down to up recovers", registry.HealthDown, registry.HealthUp, KindServiceRecovered, false},
		{"still up is silent", registry.HealthUp, registry.HealthUp, "", true},
		{"first probe up is silent", "", registry.HealthUp, "", true},
		{"unknown to up is silent", registry.HealthUnknown, registry.HealthUp, "", true},
		{"down to unknown is silent", registry.HealthDown, registry.HealthUnknown, "", true},
	}
	for _, c := range cases {
		evs := Transitions(map[string]string{"app--staging": c.prev}, []registry.HealthResult{res("app--staging", c.now, at)})
		if c.wantNo {
			if len(evs) != 0 {
				t.Errorf("%s: got %+v, want none", c.name, evs)
			}
			continue
		}
		if len(evs) != 1 || evs[0].Kind != c.wantK {
			t.Errorf("%s: got %+v, want one %s", c.name, evs, c.wantK)
		}
	}
}

func TestTransitions_DownIsActionableAndWorstWinsAcrossRegions(t *testing.T) {
	at := time.Unix(1700000000, 0)
	evs := Transitions(nil, []registry.HealthResult{
		{Stack: "s", Region: "a", Status: registry.HealthUp, At: at},
		{Stack: "s", Region: "b", Status: registry.HealthDown, At: at, Error: "boom"},
	})
	if len(evs) != 1 {
		t.Fatalf("got %+v", evs)
	}
	ev := evs[0]
	// Below warning, every default channel drops the event.
	if ev.Severity != SeverityError {
		t.Errorf("severity = %q, a down edge must be actionable", ev.Severity)
	}
	if !strings.Contains(ev.Body, "region: b") || !strings.Contains(ev.Body, "boom") || strings.Contains(ev.Body, "region: a") {
		t.Errorf("body should describe the failing region only: %q", ev.Body)
	}
	again := Transitions(nil, []registry.HealthResult{{Stack: "s", Region: "b", Status: registry.HealthDown, At: at}, {Stack: "s", Region: "a", Status: registry.HealthUp, At: at}})
	if again[0].ID != ev.ID {
		t.Errorf("event id must not depend on region order or the clock: %q vs %q", again[0].ID, ev.ID)
	}
}
