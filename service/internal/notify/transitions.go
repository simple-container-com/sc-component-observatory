// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notify

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

// Summarize reduces per-region results to one status, worst-wins: a
// service that is down in any region is down. Unknown results alone give
// unknown.
func Summarize(results []registry.HealthResult) string {
	status, known := registry.HealthUp, false
	for _, r := range results {
		switch r.Status {
		case registry.HealthDown:
			return registry.HealthDown
		case registry.HealthUp:
			known = true
		}
	}
	if !known {
		return registry.HealthUnknown
	}
	return status
}

// Transitions turns a sweep into events, one per stack whose summarized
// status crossed the down line since `prev`.
//
// Only EDGES are announced: a service that stays down is not re-announced
// every tick. `prev` is the summary before the sweep, keyed by stack; a
// stack absent from it (or unknown) counts as not down, so a service whose
// first ever probe fails still pages. A recovery is announced only after a
// known down, never from unknown.
//
// Event IDs are keyed on the stack and the probe time of the edge, so a
// re-fired tick that re-observes the same result cannot double-send.
func Transitions(prev map[string]string, results []registry.HealthResult) []Event {
	byStack := map[string][]registry.HealthResult{}
	for _, r := range results {
		byStack[r.Stack] = append(byStack[r.Stack], r)
	}
	stacks := make([]string, 0, len(byStack))
	for s := range byStack {
		stacks = append(stacks, s)
	}
	sort.Strings(stacks)

	var out []Event
	for _, stack := range stacks {
		rs := byStack[stack]
		now := Summarize(rs)
		before := prev[stack]
		switch {
		case now == registry.HealthDown && before != registry.HealthDown:
			at := latest(rs)
			out = append(out, Event{
				ID:       fmt.Sprintf("observatory:%s:%s:%d", KindServiceDown, stack, at.Unix()),
				Source:   "observatory",
				Kind:     KindServiceDown,
				Severity: SeverityError,
				Subject:  stack,
				Title:    "Service down: " + stack,
				Body:     body(rs, registry.HealthDown),
				At:       at,
				Labels:   map[string]string{"stack": stack},
			})
		case now == registry.HealthUp && before == registry.HealthDown:
			at := latest(rs)
			out = append(out, Event{
				ID:       fmt.Sprintf("observatory:%s:%s:%d", KindServiceRecovered, stack, at.Unix()),
				Source:   "observatory",
				Kind:     KindServiceRecovered,
				Severity: SeverityInfo,
				Subject:  stack,
				Title:    "Service recovered: " + stack,
				Body:     body(rs, registry.HealthUp),
				At:       at,
				Labels:   map[string]string{"stack": stack},
			})
		}
	}
	return out
}

func latest(rs []registry.HealthResult) time.Time {
	var at time.Time
	for _, r := range rs {
		if r.At.After(at) {
			at = r.At
		}
	}
	return at.UTC()
}

func body(rs []registry.HealthResult, want string) string {
	var b strings.Builder
	for _, r := range rs {
		if r.Status != want {
			continue
		}
		if r.Region != "" {
			fmt.Fprintf(&b, "region: %s\n", r.Region)
		}
		if r.HTTPStatus != 0 {
			fmt.Fprintf(&b, "http status: %d\n", r.HTTPStatus)
		}
		if r.LatencyMS != 0 {
			fmt.Fprintf(&b, "latency: %dms\n", r.LatencyMS)
		}
		if r.Error != "" {
			fmt.Fprintf(&b, "error: %s\n", r.Error)
		}
	}
	return b.String()
}
