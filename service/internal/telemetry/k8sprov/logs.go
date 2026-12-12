// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package k8sprov

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

const (
	defaultMaxCalls         = 40
	defaultMaxEventsScanned = 20000
	defaultMaxBytes         = 2 << 20
	defaultMaxMessageBytes  = 16 << 10
)

// Logs reads one page newest-first. The kubelet serves a container's log
// oldest-first with a tail option, so each container is asked for its newest N
// lines since the window start and the lines are filtered to the cursor
// boundary and merged here. A container that returned exactly N lines may hold
// more, which is what makes the page continuable.
//
// Only containers that are still present are readable: a pod the cluster has
// already deleted has no log to read, so the window can reach back further
// than the data does.
func (p *Provider) Logs(ctx context.Context, q telemetry.LogQuery) (telemetry.LogPage, error) {
	page := telemetry.LogPage{Events: []telemetry.LogEvent{}, Queried: []string{}, Warnings: []string{}}
	b := q.Budget
	if b.MaxCalls <= 0 {
		b.MaxCalls = defaultMaxCalls
	}
	if b.MaxEventsScanned <= 0 {
		b.MaxEventsScanned = defaultMaxEventsScanned
	}
	if b.MaxBytes <= 0 {
		b.MaxBytes = defaultMaxBytes
	}
	if b.MaxMessageBytes <= 0 {
		b.MaxMessageBytes = defaultMaxMessageBytes
	}

	start, end := q.Start, q.End
	if start.IsZero() || end.IsZero() || !start.Before(end) {
		return page, &telemetry.UnavailableError{Reason: "the log query carries no usable time window"}
	}
	exclude := map[string]bool{}
	if q.Cursor != "" {
		c, err := telemetry.DecodeCursor(q.Cursor)
		if err != nil {
			return page, fmt.Errorf("bad cursor: %w", err)
		}
		if bd := c.Before().Add(time.Millisecond); bd.Before(end) {
			end = bd
		}
		for _, id := range c.ExcludeIDs {
			exclude[id] = true
		}
		if !start.Before(end) {
			return page, nil
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}

	targets, warns := resolveTargets(q.Sources, registry.KindK8sPodLogs)
	page.Warnings = append(page.Warnings, warns...)
	if len(targets) == 0 {
		return page, &telemetry.UnavailableError{Reason: "this service has no Kubernetes pod-log handles recorded"}
	}

	type unit struct{ ns, pod, container, source string }
	var units []unit
	for _, t := range targets {
		page.Queried = append(page.Queried, t.desc())
		pods, err := p.api.ListPods(ctx, t.ns, t.selector)
		page.Calls++
		if err != nil {
			return page, classify(err, "pods")
		}
		for _, po := range pods {
			for _, c := range po.Spec.Containers {
				units = append(units, unit{t.ns, po.Metadata.Name, c.Name, t.desc()})
			}
		}
	}
	if len(units) == 0 {
		page.Warnings = append(page.Warnings, "no pods match the selector right now; logs of deleted pods are gone")
		return page, nil
	}
	multi := false
	for _, u := range units[1:] {
		multi = multi || u.container != units[0].container
	}

	// The kubelet can only tail the NEWEST lines, so a page older than the
	// first has to read past everything newer and drop it here. The first page
	// needs limit lines per container; a continuation reads as deep as the scan
	// cap allows, and says so when that was not deep enough to reach the cursor.
	per := max(b.MaxEventsScanned/len(units), 1)
	tail := min(limit+len(exclude)+1, per)
	if q.Cursor != "" {
		tail = per
	}

	var (
		merged  []telemetry.LogEvent
		failed  int
		lastErr error
		full    bool
	)
	for _, u := range units {
		if page.Calls >= b.MaxCalls {
			page.Capped = true
			page.CapReason = fmt.Sprintf("the call budget (%d) ran out before every container was read", b.MaxCalls)
			full = true
			break
		}
		raw, err := p.api.PodLog(ctx, u.ns, u.pod, u.container, start, tail)
		page.Calls++
		if err != nil {
			if pe := classify(err, "pods/log"); pe != err {
				return page, pe
			}
			failed++
			lastErr = err
			page.Warnings = append(page.Warnings, fmt.Sprintf("%s/%s: %v", u.pod, u.container, err))
			continue
		}
		stream := u.pod
		if multi {
			stream += "/" + u.container
		}
		lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
		if raw == "" {
			lines = nil
		}
		page.Scanned += len(lines)
		if len(lines) >= tail {
			full = true // the container may hold older lines inside the window
			if q.Cursor != "" || tail == per {
				page.Capped = true
				page.CapReason = fmt.Sprintf("the scan cap (%d lines over %d containers) was reached before the window was exhausted; narrow the window or filter", b.MaxEventsScanned, len(units))
			}
		}
		for _, ln := range lines {
			ev, ok := parseLine(ln, stream, u.source, b.MaxMessageBytes)
			if !ok || !ev.At.Before(end) || exclude[ev.ID] {
				continue
			}
			merged = append(merged, ev)
		}
	}
	if failed == len(units) {
		return page, fmt.Errorf("every pod log failed to read: %w", lastErr)
	}

	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].At.Equal(merged[j].At) {
			return merged[i].ID > merged[j].ID
		}
		return merged[i].At.After(merged[j].At)
	})
	if len(merged) > limit {
		full = true
		merged = merged[:limit]
	}
	if trimmed, dropped := trimToBytes(merged, b.MaxBytes); dropped > 0 {
		merged = trimmed
		full = true
		page.Capped = true
		page.CapReason = fmt.Sprintf("the page was trimmed to its newest %d events: %d older events did not fit the %d KiB response cap; page back with the cursor", len(merged), dropped, b.MaxBytes/1024)
	}
	if merged != nil {
		page.Events = merged
	}
	if full && len(merged) > 0 {
		page.NextCursor = telemetry.CursorAfter(q.Cursor, merged)
	}
	return page, nil
}

// parseLine splits "<RFC3339Nano> <message>". An unparseable line is dropped:
// without a timestamp it cannot be placed in the window or the cursor.
func parseLine(line, stream, source string, maxMessage int) (telemetry.LogEvent, bool) {
	ts, msg, ok := strings.Cut(line, " ")
	if !ok {
		ts, msg = line, ""
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return telemetry.LogEvent{}, false
	}
	sum := sha256.Sum256([]byte(stream + "|" + line))
	ev := telemetry.LogEvent{At: at.UTC(), Message: msg, Stream: stream, Source: source, ID: hex.EncodeToString(sum[:10])}
	if len(ev.Message) > maxMessage {
		ev.Message = truncate(ev.Message, maxMessage)
		ev.Truncated = true
	}
	return ev, true
}

// trimToBytes drops events from the old end until the page fits; at least one
// event always survives.
func trimToBytes(events []telemetry.LogEvent, maxBytes int) ([]telemetry.LogEvent, int) {
	if maxBytes <= 0 {
		return events, 0
	}
	total := 0
	for i, e := range events {
		total += len(e.Message) + len(e.Stream) + len(e.Source) + len(e.ID) + 64
		if total > maxBytes && i > 0 {
			return events[:i], len(events) - i
		}
	}
	return events, 0
}
