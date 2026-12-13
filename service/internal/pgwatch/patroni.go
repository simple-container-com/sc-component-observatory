// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package pgwatch watches Patroni-managed Postgres clusters (the Zalando
// operator's Spilo pods) from inside the cluster and publishes edges —
// degraded, failed over, recovered — to the notifier.
//
// It reads two things: the pod list (the ServiceAccount already holds
// cluster-wide get/list on pods) and each cluster's Patroni REST `/cluster`
// on pod port 8008. No exporter sidecar and no database credential.
package pgwatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"sort"
	"time"
)

// patroniPort is where Spilo serves Patroni's REST API.
const patroniPort = "8008"

// Member is one Patroni cluster member as /cluster reports it.
type Member struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	State    string `json:"state"`
	Timeline int64  `json:"timeline"`
	// LagBytes is the replication lag; -1 when Patroni does not know it
	// (it reports the string "unknown", and omits it for a leader).
	LagBytes int64 `json:"lag_bytes"`
}

// IsLeader is true for the primary, including a standby cluster's leader.
func (m Member) IsLeader() bool { return m.Role == "leader" || m.Role == "standby_leader" }

type rawMember struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	State    string `json:"state"`
	Timeline int64  `json:"timeline"`
	Lag      any    `json:"lag"`
}

// ParseCluster reads a Patroni `/cluster` body.
func ParseCluster(body []byte) ([]Member, error) {
	var doc struct {
		Members []rawMember `json:"members"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("patroni /cluster: %w", err)
	}
	if len(doc.Members) == 0 {
		return nil, fmt.Errorf("patroni /cluster: no members")
	}
	out := make([]Member, 0, len(doc.Members))
	for _, r := range doc.Members {
		m := Member{Name: r.Name, Role: r.Role, State: r.State, Timeline: r.Timeline, LagBytes: -1}
		if f, ok := r.Lag.(float64); ok && f >= 0 {
			m.LagBytes = int64(f)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// maxPatroniBody bounds a /cluster read; a real answer is a few hundred bytes
// per member.
const maxPatroniBody = 256 << 10

// Patroni reads /cluster from a pod.
type Patroni interface {
	Cluster(ctx context.Context, podIP string) ([]Member, error)
}

// HTTPPatroni is the default Patroni reader.
type HTTPPatroni struct{ Client *http.Client }

// NewHTTPPatroni builds a reader with a per-request timeout.
func NewHTTPPatroni(timeout time.Duration) *HTTPPatroni {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &HTTPPatroni{Client: &http.Client{Timeout: timeout}}
}

// Cluster asks one pod. The address must be a literal IP: the pod list is the
// only source, and a hostname there would be an SSRF vector.
func (p *HTTPPatroni) Cluster(ctx context.Context, podIP string) ([]Member, error) {
	if _, err := netip.ParseAddr(podIP); err != nil {
		return nil, fmt.Errorf("pod address %q is not an IP", podIP)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+podIP+":"+patroniPort+"/cluster", nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("patroni /cluster: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPatroniBody))
	if err != nil {
		return nil, err
	}
	return ParseCluster(body)
}
