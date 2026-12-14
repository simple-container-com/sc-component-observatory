// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package pgwatch

import (
	"fmt"
	"sort"
	"strings"
)

// DefaultMaxLagBytes is the replication lag above which a replica counts as
// degraded.
const DefaultMaxLagBytes = 64 << 20

// Observation is one sweep's reading of one cluster.
type Observation struct {
	Namespace string
	Cluster   string
	// Pods are the cluster's pods; Members are Patroni's view. Reachable is
	// false when no pod answered /cluster (Members is then empty).
	Pods      []Pod
	Members   []Member
	Reachable bool
	// Err is why the cluster was unreachable, for the event body.
	Err string
}

// Key identifies a cluster across sweeps.
func (o Observation) Key() string { return o.Namespace + "/" + o.Cluster }

// Leader returns the leader member, if any.
func (o Observation) Leader() (Member, bool) {
	for _, m := range o.Members {
		if m.IsLeader() {
			return m, true
		}
	}
	return Member{}, false
}

// Problem is one reason a cluster is not healthy.
type Problem struct {
	Fatal  bool // no writable primary: the database cannot take writes
	Detail string
}

// Problems lists what is wrong with an observation. Empty means healthy.
func Problems(o Observation, maxLag int64) []Problem {
	if !o.Reachable {
		d := "no pod answered Patroni /cluster"
		if o.Err != "" {
			d += ": " + o.Err
		}
		return []Problem{{Fatal: true, Detail: d}}
	}
	var out []Problem
	if _, ok := o.Leader(); !ok {
		out = append(out, Problem{Fatal: true, Detail: "no leader"})
	}
	for _, m := range o.Members {
		if m.IsLeader() {
			continue
		}
		if m.State != "streaming" {
			out = append(out, Problem{Detail: fmt.Sprintf("replica %s is %q, not streaming", m.Name, m.State)})
		} else if maxLag > 0 && m.LagBytes > maxLag {
			out = append(out, Problem{Detail: fmt.Sprintf("replica %s lags %d MiB", m.Name, m.LagBytes>>20)})
		}
	}
	if len(o.Pods) > len(o.Members) {
		out = append(out, Problem{Detail: fmt.Sprintf("%d pods but %d Patroni members", len(o.Pods), len(o.Members))})
	}
	for _, p := range o.Pods {
		if !p.Ready {
			out = append(out, Problem{Detail: fmt.Sprintf("pod %s is not ready", p.Name)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Fatal && !out[j].Fatal })
	return out
}

// Transition is an edge worth telling someone about.
type Transition struct {
	Kind    string // degraded | failover | recovered
	Fatal   bool
	Obs     Observation
	Details []string
	// FromLeader/ToLeader and timelines are set for a failover.
	FromLeader, ToLeader string
	FromTL, ToTL         int64
}

type clusterState struct {
	leader   string
	timeline int64
	bad      int
	degraded bool
	seen     bool
}

// Tracker turns a stream of observations into edges. The first observation of
// a cluster only sets the baseline, so a restart of the observatory does not
// replay an alert or invent a failover.
type Tracker struct {
	// Confirm is how many consecutive bad sweeps raise "degraded"; a pod being
	// replaced for a few seconds is not an incident. Minimum 1.
	Confirm int
	MaxLag  int64
	st      map[string]*clusterState
}

// NewTracker builds a Tracker with the defaults: two sweeps, 64 MiB lag.
func NewTracker() *Tracker {
	return &Tracker{Confirm: 2, MaxLag: DefaultMaxLagBytes, st: map[string]*clusterState{}}
}

// Observe feeds one sweep and returns the edges it caused. Clusters absent from
// the sweep are forgotten, so a deleted database does not stay "degraded".
func (t *Tracker) Observe(obs []Observation) []Transition {
	confirm := t.Confirm
	if confirm < 1 {
		confirm = 1
	}
	var out []Transition
	present := map[string]bool{}
	for _, o := range obs {
		k := o.Key()
		present[k] = true
		s := t.st[k]
		if s == nil {
			s = &clusterState{}
			t.st[k] = s
		}
		var failover *Transition
		if o.Reachable {
			if l, ok := o.Leader(); ok {
				if s.seen && s.leader != "" && (l.Name != s.leader || l.Timeline > s.timeline) {
					failover = &Transition{Kind: "failover", Obs: o, FromLeader: s.leader, ToLeader: l.Name, FromTL: s.timeline, ToTL: l.Timeline}
				}
				s.leader, s.timeline = l.Name, l.Timeline
			}
		}
		s.seen = true
		if failover != nil {
			out = append(out, *failover)
		}
		probs := Problems(o, t.MaxLag)
		if len(probs) == 0 {
			s.bad = 0
			if s.degraded {
				s.degraded = false
				out = append(out, Transition{Kind: "recovered", Obs: o})
			}
			continue
		}
		s.bad++
		if !s.degraded && s.bad >= confirm {
			s.degraded = true
			tr := Transition{Kind: "degraded", Obs: o}
			for _, p := range probs {
				tr.Fatal = tr.Fatal || p.Fatal
				tr.Details = append(tr.Details, p.Detail)
			}
			out = append(out, tr)
		}
	}
	for k := range t.st {
		if !present[k] {
			delete(t.st, k)
		}
	}
	return out
}

// Summary renders members for an event body.
func Summary(o Observation) string {
	if !o.Reachable {
		return "unreachable"
	}
	parts := make([]string, 0, len(o.Members))
	for _, m := range o.Members {
		parts = append(parts, fmt.Sprintf("%s=%s/%s", m.Name, m.Role, m.State))
	}
	return strings.Join(parts, ", ")
}
