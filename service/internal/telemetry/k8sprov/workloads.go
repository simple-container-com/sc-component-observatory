// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package k8sprov

import (
	"context"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// Workloads reports the Deployments the handles select: replicas wanted vs
// ready, the limits, and the image. A namespace with none yields an empty
// list, not an error.
func (p *Provider) Workloads(ctx context.Context, q telemetry.WorkloadQuery) ([]telemetry.Workload, error) {
	targets, _ := resolveTargets(q.Sources, registry.KindK8sPodLogs, registry.KindK8sMetrics)
	if len(targets) == 0 {
		return nil, telemetry.Unsupported("the Kubernetes provider", "workload state without a Kubernetes handle")
	}
	out := []telemetry.Workload{}
	for _, t := range targets {
		ds, err := p.api.ListDeployments(ctx, t.ns, t.selector)
		if err != nil {
			return nil, classify(err, "deployments")
		}
		for _, d := range ds {
			w := telemetry.Workload{Kind: "k8s-deployment", Name: t.ns + "/" + d.Metadata.Name, Extra: map[string]string{}}
			desired, ready := 1, d.Status.ReadyReplicas
			if d.Spec.Replicas != nil {
				desired = *d.Spec.Replicas
			}
			w.Desired, w.Running = &desired, &ready
			if cs := d.Spec.Template.Spec.Containers; len(cs) > 0 {
				w.Extra["image"] = cs[0].Image
				if m := cs[0].Resources.Limits["memory"]; m != "" {
					mb := int(parseQuantity(m) / (1 << 20))
					w.MemoryMB = &mb
				}
				w.CPU = cs[0].Resources.Limits["cpu"]
			}
			out = append(out, w)
		}
	}
	return out, nil
}
