// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var endClause = regexp.MustCompile(`timestamp<"([^"]+)"`)

// windowLogs honours the filter's end bound the way Cloud Logging does,
// so a cursor that does not move the window is visible as a repeat.
type windowLogs struct{ entries []*loggingpb.LogEntry }

func (f *windowLogs) ListLogEntries(_ context.Context, req *loggingpb.ListLogEntriesRequest) ([]*loggingpb.LogEntry, string, error) {
	m := endClause.FindStringSubmatch(req.GetFilter())
	if m == nil {
		return nil, "", fmt.Errorf("filter has no end bound: %s", req.GetFilter())
	}
	end, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return nil, "", err
	}
	var in []*loggingpb.LogEntry
	for _, e := range f.entries {
		if e.GetTimestamp().AsTime().Before(end) {
			in = append(in, e)
		}
	}
	return (&fakeLogs{entries: in}).ListLogEntries(context.Background(), req)
}

func TestLogs_EntriesWithoutInsertIDAtTheBoundaryNeitherRepeatNorLoop(t *testing.T) {
	boundary := t0.Add(-time.Second)
	var entries []*loggingpb.LogEntry
	for i := range 5 {
		entries = append(entries, entry("", boundary.Add(-time.Duration(i)*time.Microsecond), fmt.Sprintf("burst %d", i)))
	}
	for i := range 3 {
		entries = append(entries, entry(fmt.Sprintf("old%d", i), boundary.Add(-time.Duration(i+1)*time.Second), "older"))
	}
	fake := &windowLogs{entries: entries}
	q := logQuery()
	q.Limit = 2

	seen := map[string]int{}
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatalf("pagination did not terminate; seen = %v", seen)
		}
		page, err := newTestProvider(fake, nil, nil).Logs(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Events {
			seen[e.ID+"|"+e.Message]++
		}
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
	}
	if len(seen) != len(entries) {
		t.Fatalf("delivered %d distinct events, want %d: %v", len(seen), len(entries), seen)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("event %q delivered %d times", k, n)
		}
	}
}

func TestEntryID_SynthesizedIsDeterministicAndDistinct(t *testing.T) {
	a := entry("", t0, "same text")
	b := entry("", t0.Add(time.Nanosecond), "same text")
	if entryID(a) == "" || entryID(a) != entryID(entry("", t0, "same text")) {
		t.Fatalf("synthesized id must be non-empty and stable: %q", entryID(a))
	}
	if entryID(a) == entryID(b) {
		t.Fatal("entries a nanosecond apart need distinct ids")
	}
	if entryID(entry("real", t0, "x")) != "real" {
		t.Fatal("an insertId must be used as is")
	}
}

func TestLogs_LimitReachedOnTheLastEntryOfTheWindowHasNoCursor(t *testing.T) {
	var entries []*loggingpb.LogEntry
	for i := range 5 {
		entries = append(entries, entry(fmt.Sprintf("e%d", i), t0.Add(-time.Duration(i+1)*time.Second), "x"))
	}
	q := logQuery()
	q.Limit = 5
	page, err := newTestProvider(&fakeLogs{entries: entries}, nil, nil).Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 5 {
		t.Fatalf("events = %d", len(page.Events))
	}
	if page.NextCursor != "" {
		t.Fatal("the window is exhausted; a cursor invites a load-more that returns nothing")
	}

	q.Limit = 4
	page, err = newTestProvider(&fakeLogs{entries: entries}, nil, nil).Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if page.NextCursor == "" {
		t.Fatal("an entry is left in the window; the page needs a cursor")
	}
}

func TestToEvent_TruncatesOnARuneBoundary(t *testing.T) {
	e := &loggingpb.LogEntry{
		InsertId:  "u",
		Timestamp: timestamppb.New(t0),
		Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: strings.Repeat("é", 10)},
	}
	ev := toEvent(e, "src", 5)
	if !ev.Truncated || !utf8.ValidString(ev.Message) || ev.Message != "éé" {
		t.Fatalf("message = %q truncated=%v", ev.Message, ev.Truncated)
	}
}
