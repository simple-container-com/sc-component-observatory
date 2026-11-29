// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

var denied = status.Error(codes.PermissionDenied, "Permission 'logging.logEntries.list' denied")

// fakeLogs serves entries newest-first in pages and refuses a page token
// it did not mint, so a loop that re-requests page one cannot pass.
type fakeLogs struct {
	entries  []*loggingpb.LogEntry
	pageSize int
	err      error
	reqs     []*loggingpb.ListLogEntriesRequest
	issued   map[string]int
}

func (f *fakeLogs) ListLogEntries(_ context.Context, req *loggingpb.ListLogEntriesRequest) ([]*loggingpb.LogEntry, string, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return nil, "", f.err
	}
	off := 0
	if req.GetPageToken() != "" {
		o, ok := f.issued[req.GetPageToken()]
		if !ok {
			return nil, "", fmt.Errorf("unknown page token %q", req.GetPageToken())
		}
		off = o
	}
	size := int(req.GetPageSize())
	if f.pageSize > 0 && f.pageSize < size {
		size = f.pageSize
	}
	end := min(off+size, len(f.entries))
	next := ""
	if end < len(f.entries) {
		if f.issued == nil {
			f.issued = map[string]int{}
		}
		next = fmt.Sprintf("tok-%d", end)
		f.issued[next] = end
	}
	return f.entries[off:end], next, nil
}

func entry(id string, at time.Time, text string) *loggingpb.LogEntry {
	return &loggingpb.LogEntry{
		InsertId:  id,
		Timestamp: timestamppb.New(at),
		Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: text},
		Resource:  &monitoredres.MonitoredResource{Type: "cloud_run_revision", Labels: map[string]string{"revision_name": "svc-00001-abc"}},
		Labels:    map[string]string{"instanceId": "inst-1"},
	}
}

func runSources() []registry.TelemetrySource {
	return registry.DeriveSources("svc--staging", "cloudrun", "")
}

func newTestProvider(l logsAPI, m metricsAPI, r runAPI) *Provider {
	p, _ := New(Config{ProjectID: "proj", DefaultRegion: "europe-west1", Now: func() time.Time { return t0 }})
	p.newLogs = func(context.Context) (logsAPI, error) { return l, nil }
	p.newMetrics = func(context.Context) (metricsAPI, error) { return m, nil }
	p.newRun = func(context.Context) (runAPI, error) { return r, nil }
	return p
}

func logQuery() telemetry.LogQuery {
	return telemetry.LogQuery{Sources: runSources(), Start: t0.Add(-time.Hour), End: t0, Limit: 10}
}

func TestNew_RequiresProject(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("a provider without a project would read nothing; New must refuse")
	}
}

func TestLogs_ReadsNewestFirstWithTheRightFilter(t *testing.T) {
	js, _ := structpb.NewStruct(map[string]any{"message": "structured line", "level": "info"})
	fake := &fakeLogs{entries: []*loggingpb.LogEntry{
		entry("c", t0.Add(-1*time.Minute), "newest"),
		{InsertId: "b", Timestamp: timestamppb.New(t0.Add(-2 * time.Minute)), Payload: &loggingpb.LogEntry_JsonPayload{JsonPayload: js}, Severity: ltype.LogSeverity_ERROR},
		{InsertId: "a", Timestamp: timestamppb.New(t0.Add(-3 * time.Minute)), HttpRequest: &ltype.HttpRequest{RequestMethod: "GET", RequestUrl: "/healthz", Status: 200}},
	}}
	page, err := newTestProvider(fake, nil, nil).Logs(context.Background(), logQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 3 || page.Events[0].ID != "c" || page.Events[2].ID != "a" {
		t.Fatalf("events = %+v", page.Events)
	}
	if page.Events[0].Message != "newest" || page.Events[0].Stream != "inst-1" {
		t.Errorf("text entry = %+v", page.Events[0])
	}
	if page.Events[1].Message != "ERROR structured line" {
		t.Errorf("json entry message = %q", page.Events[1].Message)
	}
	if page.Events[2].Message != "GET /healthz 200" {
		t.Errorf("request entry message = %q", page.Events[2].Message)
	}
	if page.NextCursor != "" {
		t.Error("a short page exhausted the window; a cursor would invite an endless load-more")
	}
	req := fake.reqs[0]
	if req.GetOrderBy() != "timestamp desc" || req.GetResourceNames()[0] != "projects/proj" {
		t.Errorf("request = %+v", req)
	}
	for _, want := range []string{
		`resource.type="cloud_run_revision"`,
		`resource.labels.service_name=~"^svc--staging"`,
		`timestamp>="2026-11-29T11:00:00Z"`,
		`timestamp<"2026-11-29T12:00:00Z"`,
	} {
		if !strings.Contains(req.GetFilter(), want) {
			t.Errorf("filter %q lacks %q", req.GetFilter(), want)
		}
	}
}

func TestLogs_PermissionDeniedIsATypedErrorNotAnEmptyPage(t *testing.T) {
	_, err := newTestProvider(&fakeLogs{err: denied}, nil, nil).Logs(context.Background(), logQuery())
	var pe *telemetry.PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("want *telemetry.PermissionError, got %T %v", err, err)
	}
	if pe.Role != RoleLogging || !strings.Contains(err.Error(), "roles/logging.viewer") {
		t.Errorf("error must name the missing role: %v", err)
	}
	var unav *telemetry.UnavailableError
	if errors.As(err, &unav) {
		t.Error("a denied read must not render as a soft 'unavailable' reason")
	}
}

func TestLogs_NonexistentServiceIsEmptyNotAnError(t *testing.T) {
	page, err := newTestProvider(&fakeLogs{}, nil, nil).Logs(context.Background(), logQuery())
	if err != nil {
		t.Fatalf("no matching entries is an empty page, got %v", err)
	}
	if page.Events == nil || len(page.Events) != 0 || page.Capped || page.NextCursor != "" {
		t.Fatalf("page = %+v", page)
	}
}

func TestLogs_OtherErrorsAreErrorsToo(t *testing.T) {
	_, err := newTestProvider(&fakeLogs{err: status.Error(codes.Unavailable, "backend down")}, nil, nil).Logs(context.Background(), logQuery())
	var pe *telemetry.PermissionError
	if err == nil || errors.As(err, &pe) {
		t.Fatalf("a transport failure must be an error and not a permission error, got %v", err)
	}
}

func TestLogs_PagesWithTokensAndFillsTheLimit(t *testing.T) {
	var entries []*loggingpb.LogEntry
	for i := range 25 {
		entries = append(entries, entry(fmt.Sprintf("e%02d", 99-i), t0.Add(-time.Duration(i+1)*time.Second), "x"))
	}
	fake := &fakeLogs{entries: entries, pageSize: 4}
	q := logQuery()
	q.Limit = 10
	page, err := newTestProvider(fake, nil, nil).Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 10 || page.Calls != 3 || page.NextCursor == "" {
		t.Fatalf("events=%d calls=%d cursor=%q", len(page.Events), page.Calls, page.NextCursor)
	}
	if fake.reqs[1].GetPageToken() != "tok-4" {
		t.Errorf("second call must continue with the minted token, got %q", fake.reqs[1].GetPageToken())
	}

	// The cursor continues strictly older, without repeating the boundary.
	q.Cursor = page.NextCursor
	next, err := newTestProvider(&fakeLogs{entries: entries[9:], pageSize: 4}, nil, nil).Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Events) == 0 || next.Events[0].ID == page.Events[9].ID {
		t.Fatalf("cursor page repeated the boundary event: %+v", next.Events)
	}
}

func TestLogs_CallBudgetCapsLoudly(t *testing.T) {
	var entries []*loggingpb.LogEntry
	for i := range 50 {
		entries = append(entries, entry(fmt.Sprint(i), t0.Add(-time.Duration(i+1)*time.Second), "x"))
	}
	q := logQuery()
	q.Limit = 40
	q.Budget = telemetry.Budget{MaxCalls: 2}
	page, err := newTestProvider(&fakeLogs{entries: entries, pageSize: 5}, nil, nil).Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Capped || page.CapReason == "" || len(page.Events) != 10 || page.NextCursor == "" {
		t.Fatalf("capped=%v reason=%q events=%d cursor=%q", page.Capped, page.CapReason, len(page.Events), page.NextCursor)
	}
}

func TestLogs_NoHandlesIsUnavailable(t *testing.T) {
	q := logQuery()
	q.Sources = registry.DeriveSources("svc--staging", "lambda", "eu-central-1")
	_, err := newTestProvider(&fakeLogs{}, nil, nil).Logs(context.Background(), q)
	var unav *telemetry.UnavailableError
	if !errors.As(err, &unav) {
		t.Fatalf("want UnavailableError for handles of another cloud, got %v", err)
	}
}

func TestLogs_RefusesALabelKeyThatCouldInjectAFilter(t *testing.T) {
	q := logQuery()
	q.Sources = []registry.TelemetrySource{{Kind: registry.KindGCPLogging, Ref: "cloud_run_revision", Dims: map[string]string{`x" OR "1`: "y"}}}
	fake := &fakeLogs{}
	_, err := newTestProvider(fake, nil, nil).Logs(context.Background(), q)
	if err == nil || len(fake.reqs) != 0 {
		t.Fatalf("an invalid label key must be refused before any call, got err=%v calls=%d", err, len(fake.reqs))
	}
}

type fakeMetrics struct {
	series map[string][]*monitoringpb.TimeSeries
	err    error
	reqs   []*monitoringpb.ListTimeSeriesRequest
}

func (f *fakeMetrics) ListTimeSeries(_ context.Context, req *monitoringpb.ListTimeSeriesRequest) ([]*monitoringpb.TimeSeries, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return nil, f.err
	}
	for metric, s := range f.series {
		if strings.Contains(req.GetFilter(), `metric.type="`+metric+`"`) {
			return s, nil
		}
	}
	return nil, nil
}

func point(at time.Time, v float64) *monitoringpb.Point {
	return &monitoringpb.Point{
		Interval: &monitoringpb.TimeInterval{EndTime: timestamppb.New(at)},
		Value:    &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DoubleValue{DoubleValue: v}},
	}
}

func metricQuery(names ...string) telemetry.MetricQuery {
	return telemetry.MetricQuery{Sources: runSources(), Names: names, Start: t0.Add(-3 * time.Hour), End: t0}
}

func TestMetrics_SeriesAscendingScaledAndFiltered(t *testing.T) {
	fake := &fakeMetrics{series: map[string][]*monitoringpb.TimeSeries{
		"run.googleapis.com/container/cpu/utilizations": {{Points: []*monitoringpb.Point{point(t0.Add(-time.Minute), 0.5), point(t0.Add(-2*time.Minute), 0.25)}}},
	}}
	res, err := newTestProvider(nil, fake, nil).Metrics(context.Background(), metricQuery("CPUUtilizationP99", "RequestCount", "Bogus"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]telemetry.Series{}
	for _, s := range res.Series {
		byName[s.Name] = s
	}
	cpu := byName["CPUUtilizationP99"]
	if len(cpu.Points) != 2 || cpu.Points[0].Value != 25 || cpu.Points[1].Value != 50 || cpu.Unit != "Percent" {
		t.Fatalf("cpu series = %+v", cpu)
	}
	if rc := byName["RequestCount"]; len(rc.Points) != 0 || rc.Reason == "" || rc.Absent {
		t.Errorf("a metric with no data in the window keeps its series with a reason: %+v", rc)
	}
	if b := byName["Bogus"]; !b.Absent || b.Reason == "" {
		t.Errorf("an unknown metric must be Absent with a reason: %+v", b)
	}
	if len(fake.reqs) != 2 || res.PeriodSeconds != 300 {
		t.Fatalf("calls=%d period=%d", len(fake.reqs), res.PeriodSeconds)
	}
	var r *monitoringpb.ListTimeSeriesRequest
	for _, q := range fake.reqs {
		if strings.Contains(q.GetFilter(), "cpu/utilizations") {
			r = q
		}
	}
	if r == nil || !strings.Contains(r.GetFilter(), `resource.label.service_name=starts_with("svc--staging")`) ||
		r.GetAggregation().GetPerSeriesAligner() != monitoringpb.Aggregation_ALIGN_PERCENTILE_99 ||
		r.GetAggregation().GetCrossSeriesReducer() != monitoringpb.Aggregation_REDUCE_MAX ||
		r.GetName() != "projects/proj" {
		t.Errorf("request = %v", r)
	}
}

func TestMetrics_PermissionDeniedNamesMonitoringViewer(t *testing.T) {
	_, err := newTestProvider(nil, &fakeMetrics{err: denied}, nil).Metrics(context.Background(), metricQuery())
	var pe *telemetry.PermissionError
	if !errors.As(err, &pe) || pe.Role != RoleMonitoring {
		t.Fatalf("want PermissionError(%s), got %v", RoleMonitoring, err)
	}
}

func TestMetrics_EmptyForNonexistentServiceIsNotAnError(t *testing.T) {
	res, err := newTestProvider(nil, &fakeMetrics{}, nil).Metrics(context.Background(), metricQuery())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Series) != len(catalogue[registry.GCPResourceCloudRun]) {
		t.Fatalf("every catalogue metric must still appear, got %d", len(res.Series))
	}
	for _, s := range res.Series {
		if len(s.Points) != 0 || s.Reason == "" {
			t.Errorf("series %+v", s)
		}
	}
}

func TestMetrics_OldWindowIsAdjustedOrRefused(t *testing.T) {
	q := metricQuery("RequestCount")
	q.Start = t0.Add(-60 * 24 * time.Hour)
	res, err := newTestProvider(nil, &fakeMetrics{}, nil).Metrics(context.Background(), q)
	if err != nil || !res.Adjusted {
		t.Fatalf("adjusted=%v err=%v", res.Adjusted, err)
	}
	q.End = t0.Add(-50 * 24 * time.Hour)
	_, err = newTestProvider(nil, &fakeMetrics{}, nil).Metrics(context.Background(), q)
	var unav *telemetry.UnavailableError
	if !errors.As(err, &unav) {
		t.Fatalf("a window past retention is unavailable, got %v", err)
	}
}

type fakeRun struct {
	services  []*runpb.Service
	revisions map[string][]*runpb.Revision
	err       error
	parents   []string
}

func (f *fakeRun) ListServices(_ context.Context, parent string) ([]*runpb.Service, error) {
	f.parents = append(f.parents, parent)
	if f.err != nil {
		return nil, f.err
	}
	return f.services, nil
}

func (f *fakeRun) ListRevisions(_ context.Context, service string) ([]*runpb.Revision, error) {
	return f.revisions[service], nil
}

func TestWorkloads_CloudRunServicesAndRevisions(t *testing.T) {
	const name = "projects/proj/locations/europe-west1/services/svc--staging"
	fake := &fakeRun{
		services: []*runpb.Service{
			{
				Name: name, Uri: "https://svc.run.app", LatestReadyRevision: name + "/revisions/svc--staging-00002",
				Template: &runpb.RevisionTemplate{
					Scaling:                       &runpb.RevisionScaling{MaxInstanceCount: 1},
					MaxInstanceRequestConcurrency: 80,
					Containers:                    []*runpb.Container{{Resources: &runpb.ResourceRequirements{Limits: map[string]string{"cpu": "1", "memory": "512Mi"}}}},
				},
				TrafficStatuses: []*runpb.TrafficTargetStatus{{Revision: "svc--staging-00002", Percent: 100}},
			},
			{Name: "projects/proj/locations/europe-west1/services/other"},
		},
		revisions: map[string][]*runpb.Revision{name: {
			{Name: name + "/revisions/svc--staging-00002", Conditions: []*runpb.Condition{{Type: "Ready", State: runpb.Condition_CONDITION_SUCCEEDED}}},
			{Name: name + "/revisions/svc--staging-00001"},
		}},
	}
	ws, err := newTestProvider(nil, nil, fake).Workloads(context.Background(), telemetry.WorkloadQuery{Sources: runSources()})
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 3 || ws[0].Kind != "cloud-run-service" || ws[0].Name != "svc--staging" {
		t.Fatalf("workloads = %+v", ws)
	}
	if *ws[0].MemoryMB != 512 || *ws[0].ConcurrencyCap != 80 || ws[0].Extra["max_instances"] != "1" || ws[0].Extra["latest_ready_revision"] != "svc--staging-00002" {
		t.Errorf("service = %+v", ws[0])
	}
	if ws[1].Extra["traffic_percent"] != "100" || ws[1].Extra["ready"] != "succeeded" || ws[2].Extra["traffic_percent"] != "0" {
		t.Errorf("revisions = %+v / %+v", ws[1], ws[2])
	}
	if fake.parents[0] != "projects/proj/locations/europe-west1" {
		t.Errorf("parent = %q", fake.parents[0])
	}
}

func TestWorkloads_EmptyVersusDenied(t *testing.T) {
	ws, err := newTestProvider(nil, nil, &fakeRun{}).Workloads(context.Background(), telemetry.WorkloadQuery{Sources: runSources()})
	if err != nil || ws == nil || len(ws) != 0 {
		t.Fatalf("nonexistent service: ws=%v err=%v", ws, err)
	}
	_, err = newTestProvider(nil, nil, &fakeRun{err: status.Error(codes.PermissionDenied, "run.services.list denied")}).
		Workloads(context.Background(), telemetry.WorkloadQuery{Sources: runSources()})
	var pe *telemetry.PermissionError
	if !errors.As(err, &pe) || pe.Role != RoleRun {
		t.Fatalf("want PermissionError(%s), got %v", RoleRun, err)
	}
}

func TestHealth_PermissionDenied(t *testing.T) {
	err := newTestProvider(&fakeLogs{err: denied}, nil, nil).Health(context.Background())
	var pe *telemetry.PermissionError
	if !errors.As(err, &pe) || pe.Role != RoleLogging {
		t.Fatalf("got %v", err)
	}
	if err := newTestProvider(&fakeLogs{}, nil, nil).Health(context.Background()); err != nil {
		t.Fatalf("healthy: %v", err)
	}
}

type httpErr struct{ code int }

func (e httpErr) Error() string { return fmt.Sprintf("googleapi: Error %d", e.code) }
func (e httpErr) HTTPCode() int { return e.code }

func TestIsPermissionDenied_HTTP403(t *testing.T) {
	if !isPermissionDenied(fmt.Errorf("wrapped: %w", httpErr{403})) {
		t.Error("an HTTP 403 from a REST transport is a permission error")
	}
	if isPermissionDenied(httpErr{500}) || isPermissionDenied(nil) {
		t.Error("only 403 / PermissionDenied counts")
	}
}
