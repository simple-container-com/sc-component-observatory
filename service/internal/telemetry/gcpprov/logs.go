// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

const (
	defaultMaxCalls         = 10
	defaultMaxEventsScanned = 20000
	defaultMaxBytes         = 2 << 20
	defaultMaxMessageBytes  = 16 << 10
	maxPageSize             = 1000
	minCallsPerTarget       = 2
)

func applyBudgetDefaults(b telemetry.Budget) telemetry.Budget {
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
	return b
}

func logRequest(project, filter string, size int, token string) *loggingpb.ListLogEntriesRequest {
	return &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{"projects/" + project},
		Filter:        filter,
		OrderBy:       "timestamp desc",
		PageSize:      int32(size),
		PageToken:     token,
	}
}

// logFilter renders one handle plus the window and the caller's own
// Logging-query-language filter.
func logFilter(t target, start, end time.Time, userFilter string) string {
	clauses := []string{"resource.type=" + quote(t.resource)}
	for _, k := range sortedKeys(t.labels) {
		if t.prefix {
			clauses = append(clauses, "resource.labels."+k+"=~"+quote("^"+regexp.QuoteMeta(t.labels[k])))
		} else {
			clauses = append(clauses, "resource.labels."+k+"="+quote(t.labels[k]))
		}
	}
	if t.region != "" {
		clauses = append(clauses, "resource.labels.location="+quote(t.region))
	}
	clauses = append(clauses,
		"timestamp>="+quote(start.UTC().Format(time.RFC3339Nano)),
		"timestamp<"+quote(end.UTC().Format(time.RFC3339Nano)))
	if f := strings.TrimSpace(userFilter); f != "" {
		clauses = append(clauses, "("+f+")")
	}
	return strings.Join(clauses, " AND ")
}

// Logs reads one page newest-first. Cloud Logging orders by timestamp
// natively, so unlike CloudWatch there is no backward chunk walk: the
// first page of a "timestamp desc" query IS the newest events.
func (p *Provider) Logs(ctx context.Context, q telemetry.LogQuery) (telemetry.LogPage, error) {
	page := telemetry.LogPage{Events: []telemetry.LogEvent{}, Queried: []string{}, Warnings: []string{}}
	budget := applyBudgetDefaults(q.Budget)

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
		if b := c.Before().Add(time.Millisecond); b.Before(end) {
			end = b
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

	targets, warns := p.resolveTargets(q.Sources, registry.KindGCPLogging)
	page.Warnings = append(page.Warnings, warns...)
	if len(targets) == 0 {
		return page, &telemetry.UnavailableError{Reason: "this service has no Cloud Logging handles recorded"}
	}
	api, err := p.logsClient(ctx)
	if err != nil {
		return page, err
	}

	perTarget := budget
	if n := len(targets); n > 1 {
		perTarget.MaxCalls = max(budget.MaxCalls/n, minCallsPerTarget)
		perTarget.MaxEventsScanned = max(budget.MaxEventsScanned/n, 1)
	}

	var (
		merged  []telemetry.LogEvent
		failed  int
		lastErr error
		full    bool
	)
	for _, t := range targets {
		page.Queried = append(page.Queried, t.desc)
		res, err := scanLogs(ctx, api, t, logFilter(t, start, end, q.Filter), limit, perTarget, exclude)
		page.Scanned += res.scanned
		page.Calls += res.calls
		if err != nil {
			if isPermissionDenied(err) {
				return page, classify(err, "Cloud Logging", RoleLogging)
			}
			failed++
			lastErr = err
			page.Warnings = append(page.Warnings, fmt.Sprintf("%s: %v", t.desc, err))
			continue
		}
		if res.capped {
			page.Capped = true
			page.CapReason = res.capReason
			full = true
		}
		if res.more {
			full = true
		}
		merged = append(merged, res.events...)
	}
	if failed == len(targets) {
		return page, fmt.Errorf("every Cloud Logging source failed to read: %w", lastErr)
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
	if trimmed, dropped := trimToBytes(merged, budget.MaxBytes); dropped > 0 {
		merged = trimmed
		full = true
		page.Capped = true
		page.CapReason = fmt.Sprintf("the page was trimmed to its newest %d events: %d older events did not fit the %d KiB response cap; page back with the cursor", len(merged), dropped, budget.MaxBytes/1024)
	}
	if merged != nil {
		page.Events = merged
	}
	if full && len(merged) > 0 {
		page.NextCursor = telemetry.CursorAfter(q.Cursor, merged)
	}
	return page, nil
}

type scanResult struct {
	events    []telemetry.LogEvent
	scanned   int
	calls     int
	capped    bool
	capReason string
	// more is set when the scan stopped at the limit with entries possibly
	// left in the window.
	more bool
}

func scanLogs(ctx context.Context, api logsAPI, t target, filter string, limit int, budget telemetry.Budget, exclude map[string]bool) (scanResult, error) {
	var res scanResult
	token := ""
	for {
		if res.calls >= budget.MaxCalls {
			res.capped = true
			res.capReason = fmt.Sprintf("the Cloud Logging call budget (%d) ran out before the window was exhausted; these are the newest events read, page back with the cursor", budget.MaxCalls)
			return res, nil
		}
		size := min(limit-len(res.events)+len(exclude), maxPageSize)
		entries, next, err := api.ListLogEntries(ctx, logRequest(t.project, filter, max(size, 1), token))
		res.calls++
		if err != nil {
			return res, err
		}
		for i, e := range entries {
			res.scanned++
			if exclude[entryID(e)] {
				continue
			}
			res.events = append(res.events, toEvent(e, t.desc, budget.MaxMessageBytes))
			if len(res.events) >= limit {
				res.more = i < len(entries)-1 || next != ""
				return res, nil
			}
		}
		if next == "" {
			return res, nil
		}
		if res.scanned >= budget.MaxEventsScanned {
			res.capped = true
			res.capReason = fmt.Sprintf("the scan cap (%d entries) was reached before the window was exhausted; page back with the cursor or narrow the filter", budget.MaxEventsScanned)
			return res, nil
		}
		token = next
	}
}

func toEvent(e *loggingpb.LogEntry, source string, maxMessage int) telemetry.LogEvent {
	msg := entryMessage(e)
	if sev := e.GetSeverity(); sev != ltype.LogSeverity_DEFAULT {
		msg = sev.String() + " " + msg
	}
	ev := telemetry.LogEvent{
		At:      e.GetTimestamp().AsTime().UTC(),
		Message: msg,
		Source:  source,
		ID:      entryID(e),
		Stream:  entryStream(e),
	}
	if len(ev.Message) > maxMessage {
		ev.Message = truncateUTF8(ev.Message, maxMessage)
		ev.Truncated = true
	}
	return ev
}

// entryID is the insertId, or a deterministic stand-in when the entry has
// none, so the cursor can exclude it at the boundary millisecond.
func entryID(e *loggingpb.LogEntry) string {
	if id := e.GetInsertId(); id != "" {
		return id
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
	if err != nil {
		b = []byte(fmt.Sprintf("%d|%s", e.GetTimestamp().AsTime().UnixNano(), entryMessage(e)))
	}
	sum := sha256.Sum256(b)
	return "syn-" + hex.EncodeToString(sum[:12])
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func entryMessage(e *loggingpb.LogEntry) string {
	if s := e.GetTextPayload(); s != "" {
		return s
	}
	if js := e.GetJsonPayload(); js != nil {
		if m := js.GetFields()["message"].GetStringValue(); m != "" {
			return m
		}
		if b, err := protojson.Marshal(js); err == nil {
			return string(b)
		}
	}
	if hr := e.GetHttpRequest(); hr != nil {
		lat := ""
		if d := hr.GetLatency(); d != nil {
			lat = " " + d.AsDuration().Round(time.Millisecond).String()
		}
		return fmt.Sprintf("%s %s %d%s", hr.GetRequestMethod(), hr.GetRequestUrl(), hr.GetStatus(), lat)
	}
	if pp := e.GetProtoPayload(); pp != nil {
		return pp.GetTypeUrl()
	}
	return ""
}

func entryStream(e *loggingpb.LogEntry) string {
	if id := e.GetLabels()["instanceId"]; id != "" {
		return id
	}
	rl := e.GetResource().GetLabels()
	for _, k := range []string{"pod_name", "revision_name"} {
		if v := rl[k]; v != "" {
			return v
		}
	}
	return ""
}

// trimToBytes drops events from the old end until the page fits; at
// least one event always survives.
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
