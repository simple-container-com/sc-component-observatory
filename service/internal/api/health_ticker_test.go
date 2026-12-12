// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestTickIntervalFromEnv(t *testing.T) {
	get := func(v string) func(string) string {
		return func(k string) string {
			if k != "OBSERVATORY_TICK_INTERVAL" {
				t.Fatalf("read unexpected env %q", k)
			}
			return v
		}
	}
	for _, off := range []string{"", " ", "0"} {
		if d, err := TickIntervalFromEnv(get(off)); err != nil || d != 0 {
			t.Errorf("%q: got (%v, %v), want off", off, d, err)
		}
	}
	if d, err := TickIntervalFromEnv(get("5m")); err != nil || d != 5*time.Minute {
		t.Errorf("5m: got (%v, %v)", d, err)
	}
	for _, bad := range []string{"soon", "10ms", "-1m"} {
		if _, err := TickIntervalFromEnv(get(bad)); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestRunHealthTickerCallsHandlerAsScheduler(t *testing.T) {
	var calls atomic.Int32
	seen := make(chan *Claims, 4)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/scheduler/healthcheck/tick" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		calls.Add(1)
		select {
		case seen <- ClaimsFromContext(r.Context()):
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { RunHealthTicker(ctx, 10*time.Millisecond, h); close(done) }()
	select {
	case c := <-seen:
		if c == nil || c.Op != OpScheduler {
			t.Fatalf("claims = %#v, want scheduler", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ticker never fired")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ticker did not stop on ctx cancel")
	}
	_ = calls.Load()
}
