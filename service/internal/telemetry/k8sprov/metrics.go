// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package k8sprov

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// metrics.k8s.io serves the LATEST sample only; there is no history to chart.
// Each metric therefore comes back as one point, and the result says so
// (Adjusted) rather than letting a single dot pass for a series.
var catalogue = []struct{ name, unit, stat string }{
	{"CPUCores", "Cores", "Current"},
	{"MemoryUsedBytes", "Bytes", "Current"},
	{"RestartCount", "Count", "Current"},
}

// Metrics returns the current CPU, memory and restart count summed over the
// pods of each handle.
func (p *Provider) Metrics(ctx context.Context, q telemetry.MetricQuery) (telemetry.MetricResult, error) {
	res := telemetry.MetricResult{Series: []telemetry.Series{}, Queried: []string{}, Warnings: []string{}}
	if q.Start.IsZero() || q.End.IsZero() || !q.Start.Before(q.End) {
		return res, &telemetry.UnavailableError{Reason: "the metric query carries no usable time window"}
	}
	targets, warns := resolveTargets(q.Sources, registry.KindK8sMetrics)
	res.Warnings = append(res.Warnings, warns...)
	if len(targets) == 0 {
		return res, &telemetry.UnavailableError{Reason: "this service has no Kubernetes metrics handles recorded"}
	}
	res.Adjusted = true
	res.AdjustReason = "metrics.k8s.io keeps no history: each series is the current sample, not the requested window"
	res.Stat = "Current"

	known := make([]string, 0, len(catalogue))
	for _, c := range catalogue {
		known = append(known, c.name)
	}
	for _, t := range targets {
		res.Queried = append(res.Queried, t.desc())
		for _, name := range q.Names {
			if !slices.Contains(known, name) {
				res.Series = append(res.Series, telemetry.Series{Name: name, Label: name + " " + t.desc(), Absent: true, Points: []telemetry.Point{},
					Reason: fmt.Sprintf("kubernetes has no metric %q; known: %s", name, strings.Join(known, ", "))})
			}
		}
		pods, err := p.api.ListPods(ctx, t.ns, t.selector)
		res.Calls++
		if err != nil {
			return res, classify(err, "pods")
		}
		restarts := 0
		for _, po := range pods {
			for _, cs := range po.Status.ContainerStatuses {
				restarts += cs.RestartCount
			}
		}
		pm, err := p.api.PodMetrics(ctx, t.ns, t.selector)
		res.Calls++
		var cpu, mem float64
		at := p.now().UTC()
		haveUsage := false
		switch {
		case err != nil:
			var h *httpError
			if errors.As(err, &h) && (h.Status == 404 || h.Status == 503) {
				res.Warnings = append(res.Warnings, t.desc()+": metrics-server is not available, so CPU and memory are absent")
			} else if pe := classify(err, "pods.metrics.k8s.io"); pe != err {
				return res, pe
			} else {
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %v", t.desc(), err))
			}
		default:
			for _, m := range pm {
				if m.Timestamp.After(time.Time{}) {
					at = m.Timestamp.UTC()
				}
				for _, c := range m.Containers {
					cpu += parseQuantity(c.Usage["cpu"])
					mem += parseQuantity(c.Usage["memory"])
					haveUsage = true
				}
			}
		}
		for _, c := range catalogue {
			if len(q.Names) > 0 && !slices.Contains(q.Names, c.name) {
				continue
			}
			s := telemetry.Series{Name: c.name, Unit: c.unit, Stat: c.stat, Label: c.name + " " + t.desc(),
				Dims: map[string]string{"namespace": t.ns}, Points: []telemetry.Point{}}
			switch {
			case c.name == "RestartCount":
				s.Points = append(s.Points, telemetry.Point{At: at, Value: float64(restarts)})
			case !haveUsage:
				s.Absent = true
				s.Reason = "no usage sample: metrics-server returned none for these pods"
			case c.name == "CPUCores":
				s.Points = append(s.Points, telemetry.Point{At: at, Value: cpu})
			default:
				s.Points = append(s.Points, telemetry.Point{At: at, Value: mem})
			}
			res.Series = append(res.Series, s)
		}
	}
	return res, nil
}

// parseQuantity reads the Kubernetes quantity forms metrics.k8s.io emits:
// "250m", "12345678n", "1u", "64Mi", "1Gi", "1000", "1k".
func parseQuantity(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	suffixes := []struct {
		suf  string
		mult float64
	}{
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
		{"n", 1e-9}, {"u", 1e-6}, {"m", 1e-3},
		{"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12},
	}
	for _, x := range suffixes {
		if strings.HasSuffix(s, x.suf) {
			v, err := strconv.ParseFloat(strings.TrimSuffix(s, x.suf), 64)
			if err != nil {
				return 0
			}
			return v * x.mult
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}
