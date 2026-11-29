// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/run/apiv2/runpb"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// Workloads reports Cloud Run services and their revisions from the Run
// Admin API. A service that does not exist yields an empty list, not an
// error; a refused read is a PermissionError.
func (p *Provider) Workloads(ctx context.Context, q telemetry.WorkloadQuery) ([]telemetry.Workload, error) {
	var targets []target
	seen := map[string]bool{}
	for _, kind := range []string{registry.KindGCPMonitoring, registry.KindGCPLogging} {
		ts, _ := p.resolveTargets(q.Sources, kind)
		for _, t := range ts {
			if t.resource != registry.GCPResourceCloudRun || seen[t.desc] {
				continue
			}
			seen[t.desc] = true
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		return nil, telemetry.Unsupported("the GCP provider", "live workload state for anything but Cloud Run")
	}
	api, err := p.runClient(ctx)
	if err != nil {
		return nil, err
	}

	out := []telemetry.Workload{}
	listed := map[string][]*runpb.Service{}
	reported := map[string]bool{}
	for _, t := range targets {
		region := t.region
		if region == "" {
			region = p.cfg.DefaultRegion
		}
		if region == "" {
			return nil, &telemetry.UnavailableError{Reason: "no Cloud Run location is known for " + t.desc + " (set GOOGLE_CLOUD_REGION or record a region)"}
		}
		want := t.labels["service_name"]
		parent := fmt.Sprintf("projects/%s/locations/%s", t.project, region)
		services, done := listed[parent]
		if !done {
			var err error
			services, err = api.ListServices(ctx, parent)
			if err != nil && !isNotFound(err) {
				return nil, classify(err, "Cloud Run Admin API", RoleRun)
			}
			listed[parent] = services
		}
		for _, svc := range services {
			short := lastSegment(svc.GetName())
			if !(short == want || (t.prefix && strings.HasPrefix(short, want))) || reported[svc.GetName()] {
				continue
			}
			reported[svc.GetName()] = true
			out = append(out, serviceWorkload(svc))
			revs, err := api.ListRevisions(ctx, svc.GetName())
			if err != nil {
				if isNotFound(err) {
					continue
				}
				return nil, classify(err, "Cloud Run Admin API", RoleRun)
			}
			traffic := map[string]int32{}
			for _, ts := range svc.GetTrafficStatuses() {
				traffic[lastSegment(ts.GetRevision())] += ts.GetPercent()
			}
			for _, r := range revs {
				out = append(out, revisionWorkload(short, r, traffic))
			}
		}
	}
	return out, nil
}

func serviceWorkload(svc *runpb.Service) telemetry.Workload {
	tpl := svc.GetTemplate()
	w := telemetry.Workload{
		Kind: "cloud-run-service",
		Name: lastSegment(svc.GetName()),
		Extra: map[string]string{
			"uri":                     svc.GetUri(),
			"latest_ready_revision":   lastSegment(svc.GetLatestReadyRevision()),
			"latest_created_revision": lastSegment(svc.GetLatestCreatedRevision()),
			"min_instances":           strconv.Itoa(int(tpl.GetScaling().GetMinInstanceCount())),
			"max_instances":           strconv.Itoa(int(tpl.GetScaling().GetMaxInstanceCount())),
		},
	}
	if c := int(tpl.GetMaxInstanceRequestConcurrency()); c > 0 {
		w.ConcurrencyCap = &c
	}
	if cs := tpl.GetContainers(); len(cs) > 0 {
		limits := cs[0].GetResources().GetLimits()
		w.CPU = limits["cpu"]
		if mb, ok := memoryMB(limits["memory"]); ok {
			w.MemoryMB = &mb
		}
	}
	return w
}

func revisionWorkload(service string, r *runpb.Revision, traffic map[string]int32) telemetry.Workload {
	name := lastSegment(r.GetName())
	ready := "unknown"
	for _, c := range r.GetConditions() {
		if c.GetType() == "Ready" {
			ready = strings.ToLower(strings.TrimPrefix(c.GetState().String(), "CONDITION_"))
		}
	}
	w := telemetry.Workload{
		Kind: "cloud-run-revision",
		Name: name,
		Extra: map[string]string{
			"service":         service,
			"created":         r.GetCreateTime().AsTime().UTC().Format("2006-01-02T15:04:05Z"),
			"ready":           ready,
			"traffic_percent": strconv.Itoa(int(traffic[name])),
		},
	}
	if c := int(r.GetMaxInstanceRequestConcurrency()); c > 0 {
		w.ConcurrencyCap = &c
	}
	return w
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// memoryMB parses a Kubernetes-style quantity as Cloud Run reports it.
func memoryMB(q string) (int, bool) {
	units := []struct {
		suffix string
		mb     float64
	}{{"Gi", 1024}, {"Mi", 1}, {"G", 1000 * 1000 * 1000 / (1 << 20)}, {"M", 1000 * 1000 / float64(1<<20)}}
	for _, u := range units {
		if n, ok := strings.CutSuffix(q, u.suffix); ok {
			f, err := strconv.ParseFloat(n, 64)
			if err != nil {
				return 0, false
			}
			return int(f * u.mb), true
		}
	}
	return 0, false
}
