// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// metricDef is one catalogue entry: which metric, how each series is
// aligned, how series across revisions / pods / response codes are
// combined, and the unit after Scale.
type metricDef struct {
	Name       string
	MetricType string
	Unit       string
	Stat       string
	Aligner    monitoringpb.Aggregation_Aligner
	Reducer    monitoringpb.Aggregation_Reducer
	Scale      float64
}

var catalogue = map[string][]metricDef{
	registry.GCPResourceCloudRun: {
		{"RequestCount", "run.googleapis.com/request_count", "Count", "Sum", monitoringpb.Aggregation_ALIGN_DELTA, monitoringpb.Aggregation_REDUCE_SUM, 1},
		{"RequestLatencyP95", "run.googleapis.com/request_latencies", "Milliseconds", "p95", monitoringpb.Aggregation_ALIGN_PERCENTILE_95, monitoringpb.Aggregation_REDUCE_MAX, 1},
		{"CPUUtilizationP99", "run.googleapis.com/container/cpu/utilizations", "Percent", "p99", monitoringpb.Aggregation_ALIGN_PERCENTILE_99, monitoringpb.Aggregation_REDUCE_MAX, 100},
		{"MemoryUtilizationP99", "run.googleapis.com/container/memory/utilizations", "Percent", "p99", monitoringpb.Aggregation_ALIGN_PERCENTILE_99, monitoringpb.Aggregation_REDUCE_MAX, 100},
		{"InstanceCount", "run.googleapis.com/container/instance_count", "Count", "Maximum", monitoringpb.Aggregation_ALIGN_MAX, monitoringpb.Aggregation_REDUCE_SUM, 1},
	},
	registry.GCPResourceK8sContainer: {
		{"CPUCores", "kubernetes.io/container/cpu/core_usage_time", "Cores", "Rate", monitoringpb.Aggregation_ALIGN_RATE, monitoringpb.Aggregation_REDUCE_SUM, 1},
		{"MemoryUsedBytes", "kubernetes.io/container/memory/used_bytes", "Bytes", "Average", monitoringpb.Aggregation_ALIGN_MEAN, monitoringpb.Aggregation_REDUCE_SUM, 1},
		{"RestartCount", "kubernetes.io/container/restart_count", "Count", "Sum", monitoringpb.Aggregation_ALIGN_DELTA, monitoringpb.Aggregation_REDUCE_SUM, 1},
	},
}

const (
	defaultMaxSeries = 12
	// retention is what Cloud Monitoring keeps for GCP system metrics.
	retention = 6 * 7 * 24 * time.Hour
)

var periodSteps = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 3 * time.Hour, 6 * time.Hour, 24 * time.Hour,
}

// choosePeriod: an explicit period is rounded up to whole minutes (the
// API floor); otherwise about 100 points across the window.
func choosePeriod(start, end time.Time, requested time.Duration) time.Duration {
	if requested > 0 {
		return max(time.Minute, (requested + time.Minute - 1).Truncate(time.Minute))
	}
	want := end.Sub(start) / 100
	for _, s := range periodSteps {
		if s >= want {
			return s
		}
	}
	return periodSteps[len(periodSteps)-1]
}

func metricFilter(def metricDef, t target) string {
	clauses := []string{"metric.type=" + quote(def.MetricType), "resource.type=" + quote(t.resource)}
	for _, k := range sortedKeys(t.labels) {
		if t.prefix {
			clauses = append(clauses, "resource.label."+k+"=starts_with("+quote(t.labels[k])+")")
		} else {
			clauses = append(clauses, "resource.label."+k+"="+quote(t.labels[k]))
		}
	}
	if t.region != "" {
		clauses = append(clauses, "resource.label.location="+quote(t.region))
	}
	return strings.Join(clauses, " AND ")
}

// Metrics returns one reduced series per (catalogue metric x handle).
// A handle with no data in the window yields a series with no points
// and a reason, never a dropped series; a refused read is an error.
func (p *Provider) Metrics(ctx context.Context, q telemetry.MetricQuery) (telemetry.MetricResult, error) {
	res := telemetry.MetricResult{Series: []telemetry.Series{}, Queried: []string{}, Warnings: []string{}}
	start, end := q.Start, q.End
	if start.IsZero() || end.IsZero() || !start.Before(end) {
		return res, &telemetry.UnavailableError{Reason: "the metric query carries no usable time window"}
	}
	floor := p.now().Add(-retention)
	if !end.After(floor) {
		return res, &telemetry.UnavailableError{Reason: "the whole window is older than the 6 weeks Cloud Monitoring keeps"}
	}
	if start.Before(floor) {
		start = floor
		res.Adjusted = true
		res.AdjustReason = "window start moved to " + floor.Format(time.RFC3339) + ": Cloud Monitoring keeps 6 weeks"
	}
	period := choosePeriod(start, end, q.Period)
	res.PeriodSeconds = int(period / time.Second)
	res.Stat = q.Stat

	targets, warns := p.resolveTargets(q.Sources, registry.KindGCPMonitoring)
	res.Warnings = append(res.Warnings, warns...)
	if len(targets) == 0 {
		return res, &telemetry.UnavailableError{Reason: "this service has no Cloud Monitoring handles recorded"}
	}
	api, err := p.metricsClient(ctx)
	if err != nil {
		return res, err
	}
	maxSeries := q.MaxSeries
	if maxSeries <= 0 {
		maxSeries = defaultMaxSeries
	}

	type job struct {
		def metricDef
		t   target
	}
	var jobs []job
	for _, t := range targets {
		res.Queried = append(res.Queried, t.desc)
		defs := catalogue[t.resource]
		if len(defs) == 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: no metric catalogue for resource type %q", t.desc, t.resource))
			continue
		}
		known := make([]string, 0, len(defs))
		for _, d := range defs {
			known = append(known, d.Name)
		}
		for _, name := range q.Names {
			if !slices.Contains(known, name) {
				res.Series = append(res.Series, telemetry.Series{
					Name: name, Label: name + " " + t.desc, Absent: true, Points: []telemetry.Point{},
					Reason: fmt.Sprintf("%s has no metric %q; known: %s", t.resource, name, strings.Join(known, ", ")),
				})
			}
		}
		for _, d := range defs {
			if len(q.Names) == 0 || slices.Contains(q.Names, d.Name) {
				jobs = append(jobs, job{d, t})
			}
		}
	}
	if len(jobs) > maxSeries {
		res.Capped = true
		res.CapReason = fmt.Sprintf("%d of %d series fetched (MaxSeries); name the metrics you need", maxSeries, len(jobs))
		jobs = jobs[:maxSeries]
	}

	failed := 0
	var lastErr error
	for _, j := range jobs {
		s := telemetry.Series{
			Name: j.def.Name, Unit: j.def.Unit, Stat: j.def.Stat,
			Label: j.def.Name + " " + j.t.desc, Dims: j.t.labels, Points: []telemetry.Point{},
		}
		series, err := api.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{
			Name:     "projects/" + j.t.project,
			Filter:   metricFilter(j.def, j.t),
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(start), EndTime: timestamppb.New(end)},
			Aggregation: &monitoringpb.Aggregation{
				AlignmentPeriod:    durationpb.New(period),
				PerSeriesAligner:   j.def.Aligner,
				CrossSeriesReducer: j.def.Reducer,
			},
			View: monitoringpb.ListTimeSeriesRequest_FULL,
		})
		res.Calls++
		if err != nil {
			if isPermissionDenied(err) {
				return res, classify(err, "Cloud Monitoring", RoleMonitoring)
			}
			failed++
			lastErr = err
			s.Reason = "query failed: " + err.Error()
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s %s: %v", j.t.desc, j.def.Name, err))
			res.Series = append(res.Series, s)
			continue
		}
		for _, ts := range series {
			for _, pt := range ts.GetPoints() {
				v, ok := pointValue(pt.GetValue())
				if !ok {
					continue
				}
				s.Points = append(s.Points, telemetry.Point{At: pt.GetInterval().GetEndTime().AsTime().UTC(), Value: v * j.def.Scale})
			}
		}
		slices.SortFunc(s.Points, func(a, b telemetry.Point) int { return a.At.Compare(b.At) })
		if len(s.Points) == 0 {
			s.Reason = "no data points in the window"
		}
		res.Series = append(res.Series, s)
	}
	if len(jobs) > 0 && failed == len(jobs) {
		return res, fmt.Errorf("every Cloud Monitoring query failed: %w", lastErr)
	}
	return res, nil
}

func pointValue(v *monitoringpb.TypedValue) (float64, bool) {
	switch x := v.GetValue().(type) {
	case *monitoringpb.TypedValue_DoubleValue:
		return x.DoubleValue, true
	case *monitoringpb.TypedValue_Int64Value:
		return float64(x.Int64Value), true
	case *monitoringpb.TypedValue_DistributionValue:
		return x.DistributionValue.GetMean(), true
	}
	return 0, false
}
