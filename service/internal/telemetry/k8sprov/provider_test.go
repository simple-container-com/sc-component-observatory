// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package k8sprov

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

type fakeAPI struct {
	pods    []pod
	logs    map[string]string
	metrics []podMetrics
	mErr    error
	deps    []deployment
	err     error
	tails   []int
}

func (f *fakeAPI) ListPods(context.Context, string, string) ([]pod, error) { return f.pods, f.err }
func (f *fakeAPI) PodLog(_ context.Context, _, name, c string, _ time.Time, tail int) (string, error) {
	f.tails = append(f.tails, tail)
	return f.logs[name+"/"+c], f.err
}
func (f *fakeAPI) PodMetrics(context.Context, string, string) ([]podMetrics, error) {
	return f.metrics, f.mErr
}
func (f *fakeAPI) ListDeployments(context.Context, string, string) ([]deployment, error) {
	return f.deps, f.err
}

func mkPod(name string, restarts int, containers ...string) pod {
	var p pod
	p.Metadata.Name = name
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, struct {
			Name string `json:"name"`
		}{c})
	}
	p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, struct {
		RestartCount int `json:"restartCount"`
	}{restarts})
	return p
}

func src(kind string) []registry.TelemetrySource {
	return []registry.TelemetrySource{{Kind: kind, Ref: "myapp", Dims: map[string]string{"selector": registry.K8sAppLabel + "=myapp"}}}
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func line(sec int, msg string) string {
	return t0.Add(time.Duration(sec)*time.Second).Format(time.RFC3339Nano) + " " + msg
}

func TestResolveTargetsRefusesForeignSelector(t *testing.T) {
	bad := []registry.TelemetrySource{
		{Kind: registry.KindK8sPodLogs, Ref: "myapp", Dims: map[string]string{"selector": "app=other"}},
		{Kind: registry.KindK8sPodLogs, Ref: "kube-system", Dims: map[string]string{"selector": registry.K8sAppLabel + "=myapp"}},
		{Kind: registry.KindK8sPodLogs, Ref: "My_App", Dims: map[string]string{"selector": registry.K8sAppLabel + "=My_App"}},
		{Kind: registry.KindK8sPodLogs, Ref: "myapp"},
	}
	ts, warns := resolveTargets(bad, registry.KindK8sPodLogs)
	if len(ts) != 0 || len(warns) != 4 {
		t.Fatalf("targets=%v warns=%v", ts, warns)
	}
	ts, _ = resolveTargets(append(src(registry.KindK8sPodLogs), src(registry.KindK8sPodLogs)...), registry.KindK8sPodLogs)
	if len(ts) != 1 {
		t.Fatalf("duplicates not collapsed: %v", ts)
	}
}

func TestLogsNewestFirstAndPaging(t *testing.T) {
	f := &fakeAPI{
		pods: []pod{mkPod("a", 0, "app"), mkPod("b", 0, "app")},
		logs: map[string]string{
			"a/app": line(1, "a1") + "\n" + line(3, "a3") + "\n" + line(5, "a5") + "\n",
			"b/app": line(2, "b2") + "\n" + line(4, "b4") + "\nnot a timestamp\n",
		},
	}
	p := &Provider{api: f, now: func() time.Time { return t0 }}
	q := telemetry.LogQuery{Sources: src(registry.KindK8sPodLogs), Start: t0, End: t0.Add(time.Minute), Limit: 3}
	pg, err := p.Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range pg.Events {
		got = append(got, e.Message)
	}
	if strings.Join(got, ",") != "a5,b4,a3" {
		t.Fatalf("events = %v", got)
	}
	if pg.NextCursor == "" {
		t.Fatal("limit cut the page but there is no cursor")
	}
	q.Cursor = pg.NextCursor
	pg2, err := p.Logs(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, e := range pg2.Events {
		got = append(got, e.Message)
	}
	if strings.Join(got, ",") != "b2,a1" {
		t.Fatalf("page 2 = %v", got)
	}
	if pg2.NextCursor != "" {
		t.Fatalf("exhausted window still has a cursor")
	}
}

func TestLogsNoPodsAndEmptyAreDistinct(t *testing.T) {
	p := &Provider{api: &fakeAPI{}, now: time.Now}
	pg, err := p.Logs(context.Background(), telemetry.LogQuery{Sources: src(registry.KindK8sPodLogs), Start: t0, End: t0.Add(time.Minute)})
	if err != nil || len(pg.Warnings) == 0 || pg.Events == nil {
		t.Fatalf("pg=%+v err=%v", pg, err)
	}
	_, err = p.Logs(context.Background(), telemetry.LogQuery{Start: t0, End: t0.Add(time.Minute)})
	var u *telemetry.UnavailableError
	if !errors.As(err, &u) {
		t.Fatalf("no handles: %v", err)
	}
}

func TestForbiddenIsPermissionError(t *testing.T) {
	p := &Provider{api: &fakeAPI{err: &httpError{Status: 403, Path: "/x"}}, now: time.Now}
	_, err := p.Logs(context.Background(), telemetry.LogQuery{Sources: src(registry.KindK8sPodLogs), Start: t0, End: t0.Add(time.Minute)})
	var pe *telemetry.PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v", err)
	}
	if _, err := p.Workloads(context.Background(), telemetry.WorkloadQuery{Sources: src(registry.KindK8sMetrics)}); !errors.As(err, &pe) {
		t.Fatalf("workloads err = %v", err)
	}
}

func TestMetricsSumsAndFlagsAbsence(t *testing.T) {
	var m podMetrics
	m.Timestamp = t0
	for _, u := range []map[string]string{{"cpu": "250m", "memory": "64Mi"}, {"cpu": "750000000n", "memory": "1Gi"}} {
		m.Containers = append(m.Containers, struct {
			Name  string            `json:"name"`
			Usage map[string]string `json:"usage"`
		}{"c", u})
	}
	f := &fakeAPI{pods: []pod{mkPod("a", 2, "app")}, metrics: []podMetrics{m}}
	p := &Provider{api: f, now: func() time.Time { return t0 }}
	res, err := p.Metrics(context.Background(), telemetry.MetricQuery{Sources: src(registry.KindK8sMetrics), Start: t0, End: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Adjusted || len(res.Series) != 3 {
		t.Fatalf("res = %+v", res)
	}
	want := map[string]float64{"CPUCores": 1, "MemoryUsedBytes": 64<<20 + 1<<30, "RestartCount": 2}
	for _, s := range res.Series {
		if len(s.Points) != 1 || s.Points[0].Value != want[s.Name] {
			t.Errorf("%s = %+v, want %v", s.Name, s.Points, want[s.Name])
		}
	}

	f.metrics, f.mErr = nil, &httpError{Status: 503}
	res, err = p.Metrics(context.Background(), telemetry.MetricQuery{Sources: src(registry.KindK8sMetrics), Start: t0, End: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	absent := 0
	for _, s := range res.Series {
		if s.Absent {
			absent++
		}
	}
	if absent != 2 || len(res.Warnings) == 0 {
		t.Fatalf("absent=%d warnings=%v", absent, res.Warnings)
	}
}

func TestWorkloads(t *testing.T) {
	var d deployment
	d.Metadata.Name = "myapp"
	three := 3
	d.Spec.Replicas = &three
	d.Status.ReadyReplicas = 2
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, struct {
		Image     string `json:"image"`
		Resources struct {
			Limits map[string]string `json:"limits"`
		} `json:"resources"`
	}{Image: "img:1"})
	d.Spec.Template.Spec.Containers[0].Resources.Limits = map[string]string{"memory": "512Mi", "cpu": "500m"}
	p := &Provider{api: &fakeAPI{deps: []deployment{d}}, now: time.Now}
	ws, err := p.Workloads(context.Background(), telemetry.WorkloadQuery{Sources: src(registry.KindK8sPodLogs)})
	if err != nil || len(ws) != 1 {
		t.Fatalf("ws=%v err=%v", ws, err)
	}
	w := ws[0]
	if *w.Desired != 3 || *w.Running != 2 || *w.MemoryMB != 512 || w.CPU != "500m" || w.Extra["image"] != "img:1" || w.Name != "myapp/myapp" {
		t.Fatalf("workload = %s", fmt.Sprintf("%+v", w))
	}
}

func TestParseQuantity(t *testing.T) {
	for in, want := range map[string]float64{"": 0, "250m": 0.25, "1500000n": 0.0015, "64Mi": 64 << 20, "2": 2, "1k": 1000, "junk": 0} {
		if got := parseQuantity(in); (got-want) > 1e-9 || (want-got) > 1e-9 {
			t.Errorf("%q = %v, want %v", in, got, want)
		}
	}
}
