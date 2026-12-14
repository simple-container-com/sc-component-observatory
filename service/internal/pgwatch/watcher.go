// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package pgwatch

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/notify"
)

// Event kinds published by the watcher.
const (
	KindDegraded  = "postgres.degraded"
	KindFailover  = "postgres.failover"
	KindRecovered = "postgres.recovered"
)

// IntervalFromEnv reads OBSERVATORY_PG_WATCH_INTERVAL. Unset, empty or "0"
// means off.
func IntervalFromEnv(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv("OBSERVATORY_PG_WATCH_INTERVAL"))
	if raw == "" || raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%q is not a Go duration (e.g. \"1m\"): %w", raw, err)
	}
	if d < 5*time.Second {
		return 0, fmt.Errorf("%q is below the 5s minimum", raw)
	}
	return d, nil
}

// Database is the last observed state of one cluster, for the API.
type Database struct {
	Namespace string   `json:"namespace"`
	Cluster   string   `json:"cluster"`
	Reachable bool     `json:"reachable"`
	Leader    string   `json:"leader,omitempty"`
	Timeline  int64    `json:"timeline,omitempty"`
	Members   []Member `json:"members"`
	Problems  []string `json:"problems"`
	Healthy   bool     `json:"healthy"`
}

// Watcher sweeps Patroni clusters and publishes edges.
type Watcher struct {
	Pods    PodLister
	Patroni Patroni
	Pub     notify.Publisher
	Tracker *Tracker
	Now     func() time.Time

	mu      sync.RWMutex
	last    []Database
	lastAt  time.Time
	lastErr string
}

// New builds a Watcher with the default Tracker.
func New(p PodLister, pa Patroni, pub notify.Publisher) *Watcher {
	return &Watcher{Pods: p, Patroni: pa, Pub: pub, Tracker: NewTracker(), Now: time.Now}
}

// Sweep observes every cluster once and publishes the resulting edges.
func (w *Watcher) Sweep(ctx context.Context) error {
	pods, err := w.Pods.ListSpiloPods(ctx)
	if err != nil {
		w.mu.Lock()
		w.lastErr = err.Error()
		w.mu.Unlock()
		return err
	}
	groups := map[string][]Pod{}
	for _, p := range pods {
		k := p.Namespace + "/" + p.Cluster
		groups[k] = append(groups[k], p)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	obs := make([]Observation, 0, len(keys))
	for _, k := range keys {
		obs = append(obs, w.observe(ctx, groups[k]))
	}

	snap := make([]Database, 0, len(obs))
	for _, o := range obs {
		d := Database{Namespace: o.Namespace, Cluster: o.Cluster, Reachable: o.Reachable, Members: o.Members, Problems: []string{}}
		if d.Members == nil {
			d.Members = []Member{}
		}
		if l, ok := o.Leader(); ok {
			d.Leader, d.Timeline = l.Name, l.Timeline
		}
		for _, p := range Problems(o, w.Tracker.MaxLag) {
			d.Problems = append(d.Problems, p.Detail)
		}
		d.Healthy = len(d.Problems) == 0
		snap = append(snap, d)
	}
	w.mu.Lock()
	w.last, w.lastAt, w.lastErr = snap, w.Now(), ""
	w.mu.Unlock()

	for _, tr := range w.Tracker.Observe(obs) {
		ev := w.event(tr)
		if err := w.Pub.Publish(ctx, ev); err != nil {
			slog.Warn("pgwatch: publish failed", "kind", ev.Kind, "subject", ev.Subject, "err", err)
		}
	}
	return nil
}

func (w *Watcher) observe(ctx context.Context, pods []Pod) Observation {
	o := Observation{Namespace: pods[0].Namespace, Cluster: pods[0].Cluster, Pods: pods}
	var lastErr error
	// Ready pods first: an unready one is the likeliest to hang.
	ordered := append([]Pod(nil), pods...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Ready && !ordered[j].Ready })
	for _, p := range ordered {
		if p.IP == "" {
			continue
		}
		members, err := w.Patroni.Cluster(ctx, p.IP)
		if err != nil {
			lastErr = err
			continue
		}
		o.Members, o.Reachable = members, true
		return o
	}
	if lastErr != nil {
		o.Err = lastErr.Error()
	} else {
		o.Err = "no pod has an IP yet"
	}
	return o
}

func (w *Watcher) event(tr Transition) notify.Event {
	o := tr.Obs
	at := w.Now()
	subject := o.Namespace + "/" + o.Cluster
	ev := notify.Event{
		Source:  "observatory",
		Subject: subject,
		At:      at,
		Labels:  map[string]string{"namespace": o.Namespace, "cluster": o.Cluster},
	}
	switch tr.Kind {
	case "degraded":
		ev.Kind = KindDegraded
		ev.Severity = notify.SeverityWarning
		if tr.Fatal {
			ev.Severity = notify.SeverityError
		}
		ev.Title = "Postgres degraded: " + subject
		ev.Body = strings.Join(tr.Details, "; ") + "\nmembers: " + Summary(o)
	case "failover":
		ev.Kind = KindFailover
		ev.Severity = notify.SeverityWarning
		ev.Title = fmt.Sprintf("Postgres failover: %s (%s → %s)", subject, tr.FromLeader, tr.ToLeader)
		ev.Body = fmt.Sprintf("leader %s → %s, timeline %d → %d\nmembers: %s", tr.FromLeader, tr.ToLeader, tr.FromTL, tr.ToTL, Summary(o))
		ev.Labels["leader"] = tr.ToLeader
	default:
		ev.Kind = KindRecovered
		ev.Severity = notify.SeverityInfo
		ev.Title = "Postgres recovered: " + subject
		ev.Body = "members: " + Summary(o)
	}
	ev.ID = fmt.Sprintf("observatory:%s:%s:%d", ev.Kind, subject, at.Unix())
	return ev
}

// Databases returns the last sweep.
func (w *Watcher) Databases() ([]Database, time.Time, string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return append([]Database(nil), w.last...), w.lastAt, w.lastErr
}

// Run sweeps every interval until ctx ends; the first sweep runs at once so the
// baseline is set early.
func (w *Watcher) Run(ctx context.Context, every time.Duration) {
	slog.Info("postgres watcher started", "interval", every.String())
	sweep := func() {
		if err := w.Sweep(ctx); err != nil {
			slog.Warn("pgwatch: sweep failed", "err", err)
		}
	}
	sweep()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}
