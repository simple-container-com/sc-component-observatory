// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/simple-container-com/sc-component-observatory/service/internal/notify"
	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

type recordingNotifier struct{ events []notify.Event }

func (r *recordingNotifier) Publish(_ context.Context, ev notify.Event) error {
	r.events = append(r.events, ev)
	return nil
}
func (r *recordingNotifier) Enabled() bool { return true }

type fixedProber struct{ status string }

func (f fixedProber) Probe(context.Context, string) registry.HealthResult {
	return registry.HealthResult{Status: f.status, HTTPStatus: 500}
}

// TestTick_PublishesOnlyTheDownEdge: the first failing sweep pages once,
// the second (still down) is silent, and the recovery announces once.
func TestTick_PublishesOnlyTheDownEdge(t *testing.T) {
	store := registry.NewInMemoryStore()
	if err := store.Put(context.Background(), registry.ServiceRecord{Stack: "app--staging", EndpointURL: "http://app.invalid"}); err != nil {
		t.Fatal(err)
	}
	n := &recordingNotifier{}
	cfg := &HealthConfig{Registry: store, Notifier: n}

	tick := func(status string) {
		cfg.Prober = fixedProber{status}
		rec := httptest.NewRecorder()
		cfg.Tick(rec, tickReq())
		if rec.Code != 200 {
			t.Fatalf("tick: %d %s", rec.Code, rec.Body.String())
		}
	}

	tick(registry.HealthDown)
	if len(n.events) != 1 || n.events[0].Kind != notify.KindServiceDown {
		t.Fatalf("first down sweep: %+v", n.events)
	}
	tick(registry.HealthDown)
	if len(n.events) != 1 {
		t.Fatalf("a still-down service must not re-page: %+v", n.events)
	}
	tick(registry.HealthUp)
	if len(n.events) != 2 || n.events[1].Kind != notify.KindServiceRecovered {
		t.Fatalf("recovery: %+v", n.events)
	}
}
