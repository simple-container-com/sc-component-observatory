// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package pgwatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/notify"
)

func fixture(t *testing.T) []Member {
	t.Helper()
	b, err := os.ReadFile("testdata/cluster.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseCluster(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseClusterLiveFixture(t *testing.T) {
	m := fixture(t)
	if len(m) != 3 {
		t.Fatalf("members = %d", len(m))
	}
	if m[1].Name != "bunker-postgres--staging-1" || !m[1].IsLeader() || m[1].State != "running" || m[1].Timeline != 12 {
		t.Fatalf("leader = %+v", m[1])
	}
	if m[0].LagBytes != 0 || m[1].LagBytes != -1 {
		t.Fatalf("lag replica=%d leader=%d", m[0].LagBytes, m[1].LagBytes)
	}
}

func TestParseClusterRejects(t *testing.T) {
	for _, body := range []string{"", "nope", `{"members": []}`, `{}`} {
		if _, err := ParseCluster([]byte(body)); err == nil {
			t.Errorf("accepted %q", body)
		}
	}
	m, err := ParseCluster([]byte(`{"members":[{"name":"a","role":"replica","state":"streaming","lag":"unknown"}]}`))
	if err != nil || m[0].LagBytes != -1 {
		t.Fatalf("unknown lag: %v %+v", err, m)
	}
}

func TestHTTPPatroniRefusesHostnames(t *testing.T) {
	if _, err := NewHTTPPatroni(time.Second).Cluster(context.Background(), "evil.example.com"); err == nil {
		t.Fatal("accepted a hostname")
	}
}

func TestParsePods(t *testing.T) {
	body := `{"items":[
	 {"metadata":{"name":"db-1","namespace":"ns","labels":{"cluster-name":"db"}},"status":{"podIP":"10.0.0.2","phase":"Running","conditions":[{"type":"Ready","status":"True"}]}},
	 {"metadata":{"name":"db-0","namespace":"ns","labels":{"cluster-name":"db"}},"status":{"podIP":"10.0.0.1","phase":"Running","conditions":[{"type":"Ready","status":"False"}]}},
	 {"metadata":{"name":"stray","namespace":"ns","labels":{}},"status":{}}]}`
	p, err := ParsePods([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != 2 || p[0].Name != "db-0" || p[0].Ready || !p[1].Ready || p[1].IP != "10.0.0.2" {
		t.Fatalf("pods = %+v", p)
	}
}

func pods(ready ...bool) []Pod {
	var out []Pod
	for i, r := range ready {
		out = append(out, Pod{Namespace: "ns", Name: "db-" + string(rune('0'+i)), Cluster: "db", IP: "10.0.0." + string(rune('1'+i)), Ready: r})
	}
	return out
}

func obs(members []Member, p []Pod) Observation {
	return Observation{Namespace: "ns", Cluster: "db", Pods: p, Members: members, Reachable: members != nil}
}

func healthy() []Member {
	return []Member{
		{Name: "db-0", Role: "replica", State: "streaming", Timeline: 3},
		{Name: "db-1", Role: "leader", State: "running", Timeline: 3, LagBytes: -1},
		{Name: "db-2", Role: "replica", State: "streaming", Timeline: 3},
	}
}

func kinds(ts []Transition) string {
	var k []string
	for _, t := range ts {
		k = append(k, t.Kind)
	}
	return strings.Join(k, ",")
}

func TestProblemsHealthyLiveFixture(t *testing.T) {
	if p := Problems(obs(fixture(t), pods(true, true, true)), DefaultMaxLagBytes); len(p) != 0 {
		t.Fatalf("problems = %+v", p)
	}
}

func TestProblems(t *testing.T) {
	m := healthy()
	m[0].State = "starting"
	p := Problems(obs(m, pods(true, true, true)), DefaultMaxLagBytes)
	if len(p) != 1 || p[0].Fatal {
		t.Fatalf("starting replica: %+v", p)
	}
	m = healthy()
	m[2].LagBytes = 100 << 20
	if p := Problems(obs(m, pods(true, true, true)), DefaultMaxLagBytes); len(p) != 1 || !strings.Contains(p[0].Detail, "lags 100 MiB") {
		t.Fatalf("lag: %+v", p)
	}
	m = healthy()
	m[1].Role = "replica"
	if p := Problems(obs(m, pods(true, true, true)), DefaultMaxLagBytes); len(p) == 0 || !p[0].Fatal {
		t.Fatalf("no leader: %+v", p)
	}
	if p := Problems(obs(healthy()[:2], pods(true, true, true)), DefaultMaxLagBytes); len(p) != 1 {
		t.Fatalf("missing member: %+v", p)
	}
	if p := Problems(obs(healthy(), pods(true, false, true)), DefaultMaxLagBytes); len(p) != 1 {
		t.Fatalf("unready pod: %+v", p)
	}
	if p := Problems(Observation{Namespace: "ns", Cluster: "db", Err: "boom"}, 0); len(p) != 1 || !p[0].Fatal {
		t.Fatalf("unreachable: %+v", p)
	}
}

func TestTrackerBaselineQuietAfterRestart(t *testing.T) {
	tr := NewTracker()
	// First ever sweep, already broken: no failover, and degraded needs 2 sweeps.
	m := healthy()
	m[0].State = "starting"
	if got := tr.Observe([]Observation{obs(m, pods(true, true, true))}); len(got) != 0 {
		t.Fatalf("first sweep: %s", kinds(got))
	}
	if got := tr.Observe([]Observation{obs(m, pods(true, true, true))}); kinds(got) != "degraded" {
		t.Fatalf("second sweep: %s", kinds(got))
	}
}

func TestTrackerDegradedConfirmedThenRecovered(t *testing.T) {
	tr := NewTracker()
	good := obs(healthy(), pods(true, true, true))
	tr.Observe([]Observation{good})
	bad := healthy()
	bad[2].State = "stopped"
	b := obs(bad, pods(true, true, false))
	if got := tr.Observe([]Observation{b}); len(got) != 0 {
		t.Fatalf("one bad sweep alerted: %s", kinds(got))
	}
	got := tr.Observe([]Observation{b})
	if kinds(got) != "degraded" || got[0].Fatal || len(got[0].Details) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got := tr.Observe([]Observation{b}); len(got) != 0 {
		t.Fatalf("repeat alert: %s", kinds(got))
	}
	if got := tr.Observe([]Observation{good}); kinds(got) != "recovered" {
		t.Fatalf("recovery: %s", kinds(got))
	}
	if got := tr.Observe([]Observation{good}); len(got) != 0 {
		t.Fatalf("repeat recovery: %s", kinds(got))
	}
}

func TestTrackerBlipDoesNotAlert(t *testing.T) {
	tr := NewTracker()
	good := obs(healthy(), pods(true, true, true))
	tr.Observe([]Observation{good})
	bad := healthy()
	bad[0].State = "starting"
	tr.Observe([]Observation{obs(bad, pods(true, true, true))})
	if got := tr.Observe([]Observation{good}); len(got) != 0 {
		t.Fatalf("blip produced %s", kinds(got))
	}
}

func TestTrackerFailover(t *testing.T) {
	tr := NewTracker()
	good := obs(healthy(), pods(true, true, true))
	tr.Observe([]Observation{good})
	m := []Member{
		{Name: "db-0", Role: "leader", State: "running", Timeline: 4, LagBytes: -1},
		{Name: "db-1", Role: "replica", State: "streaming", Timeline: 4},
		{Name: "db-2", Role: "replica", State: "streaming", Timeline: 4},
	}
	got := tr.Observe([]Observation{obs(m, pods(true, true, true))})
	if kinds(got) != "failover" || got[0].FromLeader != "db-1" || got[0].ToLeader != "db-0" || got[0].FromTL != 3 || got[0].ToTL != 4 {
		t.Fatalf("got %+v", got)
	}
	// Same leader, higher timeline (restart in place) is still a failover.
	m[0].Timeline = 5
	if got := tr.Observe([]Observation{obs(m, pods(true, true, true))}); kinds(got) != "failover" {
		t.Fatalf("timeline bump: %s", kinds(got))
	}
	if got := tr.Observe([]Observation{obs(m, pods(true, true, true))}); len(got) != 0 {
		t.Fatalf("steady: %s", kinds(got))
	}
}

func TestTrackerNoLeaderIsFatalAndUnreachableKeepsLeader(t *testing.T) {
	tr := NewTracker()
	tr.Observe([]Observation{obs(healthy(), pods(true, true, true))})
	down := Observation{Namespace: "ns", Cluster: "db", Pods: pods(false, false, false), Err: "timeout"}
	tr.Observe([]Observation{down})
	got := tr.Observe([]Observation{down})
	if kinds(got) != "degraded" || !got[0].Fatal {
		t.Fatalf("got %+v", got)
	}
	// Back with the same leader and timeline: recovered, and not a failover.
	if got := tr.Observe([]Observation{obs(healthy(), pods(true, true, true))}); kinds(got) != "recovered" {
		t.Fatalf("got %s", kinds(got))
	}
}

func TestTrackerForgetsDeletedClusters(t *testing.T) {
	tr := NewTracker()
	bad := healthy()
	bad[0].State = "x"
	b := obs(bad, pods(true, true, true))
	tr.Observe([]Observation{b})
	tr.Observe([]Observation{b})
	tr.Observe(nil)
	// Reappearing cluster starts from a clean baseline.
	if got := tr.Observe([]Observation{b}); len(got) != 0 {
		t.Fatalf("got %s", kinds(got))
	}
}

type fakePods struct {
	pods []Pod
	err  error
}

func (f *fakePods) ListSpiloPods(context.Context) ([]Pod, error) { return f.pods, f.err }

type fakePatroni struct {
	mu     sync.Mutex
	byIP   map[string][]Member
	called []string
}

func (f *fakePatroni) Cluster(_ context.Context, ip string) ([]Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = append(f.called, ip)
	if m, ok := f.byIP[ip]; ok {
		return m, nil
	}
	return nil, errors.New("connection refused")
}

type capture struct {
	mu  sync.Mutex
	evs []notify.Event
}

func (c *capture) Publish(_ context.Context, ev notify.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evs = append(c.evs, ev)
	return nil
}
func (c *capture) Enabled() bool { return true }

func TestWatcherSweepPublishesEdgesOnly(t *testing.T) {
	ps := &fakePods{pods: pods(true, true, true)}
	pa := &fakePatroni{byIP: map[string][]Member{"10.0.0.1": healthy(), "10.0.0.2": healthy(), "10.0.0.3": healthy()}}
	cap := &capture{}
	w := New(ps, pa, cap)
	w.Now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := w.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(cap.evs) != 0 {
		t.Fatalf("healthy produced %d events", len(cap.evs))
	}
	// Whole cluster stops answering.
	pa.byIP = map[string][]Member{}
	ps.pods = pods(false, false, false)
	for i := 0; i < 4; i++ {
		_ = w.Sweep(ctx)
	}
	if len(cap.evs) != 1 {
		t.Fatalf("events = %d", len(cap.evs))
	}
	ev := cap.evs[0]
	if ev.Kind != KindDegraded || ev.Severity != notify.SeverityError || ev.Subject != "ns/db" || ev.ID == "" || !strings.Contains(ev.Body, "no pod answered") {
		t.Fatalf("event = %+v", ev)
	}
	dbs, at, _ := w.Databases()
	if len(dbs) != 1 || dbs[0].Healthy || dbs[0].Reachable || at.IsZero() {
		t.Fatalf("snapshot = %+v", dbs)
	}
	// Back.
	pa.byIP = map[string][]Member{"10.0.0.1": healthy()}
	ps.pods = pods(true, true, true)
	_ = w.Sweep(ctx)
	if len(cap.evs) != 2 || cap.evs[1].Kind != KindRecovered || cap.evs[1].Severity != notify.SeverityInfo {
		t.Fatalf("events = %+v", cap.evs)
	}
}

func TestWatcherTriesNextPodWhenOneIsDown(t *testing.T) {
	ps := &fakePods{pods: pods(false, true, true)}
	pa := &fakePatroni{byIP: map[string][]Member{"10.0.0.2": healthy()}}
	w := New(ps, pa, &capture{})
	o := w.observe(context.Background(), ps.pods)
	if !o.Reachable || len(pa.called) == 0 || pa.called[0] != "10.0.0.2" {
		t.Fatalf("obs=%+v called=%v", o, pa.called)
	}
}

func TestWatcherListErrorKeepsStateAndReports(t *testing.T) {
	w := New(&fakePods{err: errors.New("forbidden")}, &fakePatroni{}, &capture{})
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if _, _, e := w.Databases(); e != "forbidden" {
		t.Fatalf("err = %q", e)
	}
}

func TestWatcherFailoverEvent(t *testing.T) {
	ps := &fakePods{pods: pods(true, true, true)}
	pa := &fakePatroni{byIP: map[string][]Member{"10.0.0.1": healthy()}}
	cap := &capture{}
	w := New(ps, pa, cap)
	_ = w.Sweep(context.Background())
	pa.byIP["10.0.0.1"] = []Member{
		{Name: "db-0", Role: "leader", State: "running", Timeline: 4, LagBytes: -1},
		{Name: "db-1", Role: "replica", State: "streaming", Timeline: 4},
		{Name: "db-2", Role: "replica", State: "streaming", Timeline: 4},
	}
	_ = w.Sweep(context.Background())
	if len(cap.evs) != 1 || cap.evs[0].Kind != KindFailover || cap.evs[0].Severity != notify.SeverityWarning ||
		!strings.Contains(cap.evs[0].Title, "db-1 → db-0") || cap.evs[0].Labels["leader"] != "db-0" {
		t.Fatalf("events = %+v", cap.evs)
	}
}

func TestIntervalFromEnv(t *testing.T) {
	get := func(v string) func(string) string { return func(string) string { return v } }
	for _, off := range []string{"", " ", "0"} {
		if d, err := IntervalFromEnv(get(off)); err != nil || d != 0 {
			t.Errorf("%q: %v %v", off, d, err)
		}
	}
	if d, err := IntervalFromEnv(get("1m")); err != nil || d != time.Minute {
		t.Errorf("1m: %v %v", d, err)
	}
	for _, bad := range []string{"soon", "1s", "-1m"} {
		if _, err := IntervalFromEnv(get(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestHandler(t *testing.T) {
	w := New(&fakePods{pods: pods(true, true, true)}, &fakePatroni{byIP: map[string][]Member{"10.0.0.1": healthy()}}, &capture{})
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/databases", nil))
	if !strings.Contains(rec.Body.String(), `"databases":[]`) {
		t.Fatalf("before sweep: %s", rec.Body)
	}
	_ = w.Sweep(context.Background())
	rec = httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/databases", nil))
	b := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(b, `"cluster":"db"`) || !strings.Contains(b, `"healthy":true`) || !strings.Contains(b, "sweptAt") {
		t.Fatalf("after sweep: %d %s", rec.Code, b)
	}
}
