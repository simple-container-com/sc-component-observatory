// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package k8sprov is the in-cluster Kubernetes telemetry provider: pod logs
// from the kubelet through the API server, current CPU and memory from
// metrics.k8s.io, and Deployment state. It reads through the pod's own
// ServiceAccount; the grants are the read-only rules the component's
// templateDefaults put in `serviceAccount.rules`.
package k8sprov

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// Provider implements telemetry.Provider against the cluster it runs in.
type Provider struct {
	api kubeAPI
	now func() time.Time
}

// New builds the provider from the pod's ServiceAccount. It fails outside a
// cluster, which the caller treats as "no Kubernetes telemetry here".
func New() (*Provider, error) {
	c, err := newInClusterClient()
	if err != nil {
		return nil, err
	}
	return &Provider{api: c, now: time.Now}, nil
}

func (p *Provider) Name() string { return registry.CloudKubernetes }

func (p *Provider) Capabilities() telemetry.Capabilities {
	return telemetry.Capabilities{Logs: true, Metrics: true, Workloads: true}
}

// Health proves the ServiceAccount can list pods and the API answers.
func (p *Provider) Health(ctx context.Context) error {
	_, err := p.api.ListPods(ctx, "kube-system", "k8s-app=kube-dns")
	return classify(err, "pods")
}

const rbacHint = "grant it through the component's `serviceAccount.rules` (the k3s-cloudrun defaults already do)"

// classify turns a 403 into a PermissionError naming the grant.
func classify(err error, resource string) error {
	var h *httpError
	if errors.As(err, &h) && h.Status == 403 {
		return &telemetry.PermissionError{Provider: registry.CloudKubernetes, API: resource, Role: "get/list on " + resource + " — " + rbacHint, Err: err}
	}
	return err
}

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	selRe    = regexp.MustCompile(`^[A-Za-z0-9._/-]+=[A-Za-z0-9._-]+$`)
)

// target is one namespace and the label selector within it.
type target struct{ ns, selector string }

func (t target) desc() string { return t.ns + "{" + t.selector + "}" }

// resolveTargets picks handles of the given kinds. A handle is accepted only in
// the exact shape the plugin derives — namespace == the app-name label's value
// — so a registered record cannot point the ServiceAccount's cluster-wide read
// at a namespace or selector it did not deploy.
func resolveTargets(sources []registry.TelemetrySource, kinds ...string) ([]target, []string) {
	var (
		out   []target
		warns []string
		seen  = map[string]bool{}
	)
	for _, s := range sources {
		match := false
		for _, k := range kinds {
			match = match || s.Kind == k
		}
		if !match {
			continue
		}
		sel := s.Dims["selector"]
		switch {
		case !dnsLabel.MatchString(s.Ref):
			warns = append(warns, fmt.Sprintf("handle %q: not a valid namespace", s.Ref))
		case !selRe.MatchString(sel), sel != registry.K8sAppLabel+"="+s.Ref:
			warns = append(warns, fmt.Sprintf("handle %q: selector %q must be %s=%s", s.Ref, sel, registry.K8sAppLabel, s.Ref))
		default:
			t := target{ns: s.Ref, selector: sel}
			if !seen[t.desc()] {
				seen[t.desc()] = true
				out = append(out, t)
			}
		}
	}
	return out, warns
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
