// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
)

// TickIntervalFromEnv reads OBSERVATORY_TICK_INTERVAL, the period of the
// in-process healthcheck ticker. Unset, empty or "0" means off: on Lambda the
// runtime freezes background goroutines between invocations, and on Cloud Run
// Cloud Scheduler drives the tick, so only a long-lived pod (the Kubernetes
// templates) turns it on.
func TickIntervalFromEnv(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv("OBSERVATORY_TICK_INTERVAL"))
	if raw == "" || raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%q is not a Go duration (e.g. \"5m\"): %w", raw, err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is below the 1s minimum", raw)
	}
	return d, nil
}

// RunHealthTicker calls the healthcheck tick handler every interval until ctx
// ends, as the scheduler principal: the same replication tick and sweep as an
// external POST /api/v1/scheduler/healthcheck/tick, so there is one code path.
func RunHealthTicker(ctx context.Context, every time.Duration, tick http.Handler) {
	slog.Info("health ticker started", "interval", every.String())
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			runHealthTickOnce(ctx, tick)
		}
	}
}

func runHealthTickOnce(ctx context.Context, tick http.Handler) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/healthcheck/tick", strings.NewReader("{}"))
	req = req.WithContext(context.WithValue(ctx, claimsKey{}, &Claims{Op: OpScheduler}))
	rec := httptest.NewRecorder()
	tick.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		body := rec.Body.String()
		if len(body) > 300 {
			body = body[:300] + "...(truncated)"
		}
		slog.Warn("health ticker: tick failed", "status", rec.Code, "body", body)
	}
}
