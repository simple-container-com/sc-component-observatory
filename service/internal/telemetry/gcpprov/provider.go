// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package gcpprov is the GCP telemetry provider: Cloud Logging for logs,
// Cloud Monitoring for metrics, the Cloud Run Admin API for live
// workload state. It reads through the service's own identity (ADC);
// every grant it needs is a viewer role the component's cloudrun
// defaults request: roles/logging.viewer, roles/monitoring.viewer,
// roles/run.viewer.
package gcpprov

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

// Roles named in permission errors.
const (
	RoleLogging    = "roles/logging.viewer"
	RoleMonitoring = "roles/monitoring.viewer"
	RoleRun        = "roles/run.viewer"
)

// Config is the provider's wiring.
type Config struct {
	// ProjectID is the project read when a handle names none. Required.
	ProjectID string

	// DefaultRegion is the Cloud Run location used for workload lookups
	// when a handle names none.
	DefaultRegion string

	// Now is injected for tests.
	Now func() time.Time
}

// Provider implements telemetry.Provider for GCP.
type Provider struct {
	cfg Config

	newLogs    func(context.Context) (logsAPI, error)
	newMetrics func(context.Context) (metricsAPI, error)
	newRun     func(context.Context) (runAPI, error)

	mu      sync.Mutex
	logs    logsAPI
	metrics metricsAPI
	run     runAPI
}

// New builds the provider. Clients are created on first use, so a
// missing credential surfaces per request rather than failing boot.
func New(cfg Config) (*Provider, error) {
	if cfg.ProjectID == "" {
		return nil, errors.New("gcpprov: ProjectID is required (GOOGLE_CLOUD_PROJECT)")
	}
	return &Provider{
		cfg:        cfg,
		newLogs:    newLoggingAdapter,
		newMetrics: newMonitoringAdapter,
		newRun:     newRunAdapter,
	}, nil
}

func (p *Provider) now() time.Time {
	if p.cfg.Now == nil {
		return time.Now().UTC()
	}
	return p.cfg.Now().UTC()
}

func (p *Provider) Name() string { return registry.CloudGCP }

// Capabilities reports logs and metrics. Workloads is false: it reads
// Cloud Run only (a GKE service gets Unsupported), and no route serves it
// yet, so advertising it would promise a view no GCP service can open.
func (p *Provider) Capabilities() telemetry.Capabilities {
	return telemetry.Capabilities{Logs: true, Metrics: true, Workloads: false}
}

// Close releases every client this provider opened.
func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for _, c := range []any{p.logs, p.metrics, p.run} {
		if cl, ok := c.(interface{ Close() error }); ok {
			errs = append(errs, cl.Close())
		}
	}
	p.logs, p.metrics, p.run = nil, nil, nil
	return errors.Join(errs...)
}

func (p *Provider) logsClient(ctx context.Context) (logsAPI, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.logs == nil {
		c, err := p.newLogs(ctx)
		if err != nil {
			return nil, fmt.Errorf("cloud logging client: %w", err)
		}
		p.logs = c
	}
	return p.logs, nil
}

func (p *Provider) metricsClient(ctx context.Context) (metricsAPI, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.metrics == nil {
		c, err := p.newMetrics(ctx)
		if err != nil {
			return nil, fmt.Errorf("cloud monitoring client: %w", err)
		}
		p.metrics = c
	}
	return p.metrics, nil
}

func (p *Provider) runClient(ctx context.Context) (runAPI, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run == nil {
		c, err := p.newRun(ctx)
		if err != nil {
			return nil, fmt.Errorf("cloud run admin client: %w", err)
		}
		p.run = c
	}
	return p.run, nil
}

// Health proves the identity can read Cloud Logging, the grant the log
// view needs first.
func (p *Provider) Health(ctx context.Context) error {
	api, err := p.logsClient(ctx)
	if err != nil {
		return err
	}
	since := p.now().Add(-5 * time.Minute).Format(time.RFC3339Nano)
	_, _, err = api.ListLogEntries(ctx, logRequest(p.cfg.ProjectID, "timestamp>="+quote(since), 1, ""))
	if err != nil {
		return classify(err, "Cloud Logging", RoleLogging)
	}
	return nil
}

// classify turns a refused read into a PermissionError naming the role
// that fixes it, and leaves every other error as is.
func classify(err error, api, role string) error {
	if isPermissionDenied(err) {
		return &telemetry.PermissionError{Provider: registry.CloudGCP, API: api, Role: role, Err: err}
	}
	return err
}

func isPermissionDenied(err error) bool {
	if err == nil {
		return false
	}
	if status.Code(err) == codes.PermissionDenied {
		return true
	}
	var h interface{ HTTPCode() int }
	return errors.As(err, &h) && h.HTTPCode() == 403
}

func isNotFound(err error) bool {
	if status.Code(err) == codes.NotFound {
		return true
	}
	var h interface{ HTTPCode() int }
	return errors.As(err, &h) && h.HTTPCode() == 404
}

var labelKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// target is one handle resolved to a project and a resource filter.
type target struct {
	project  string
	resource string
	region   string
	labels   map[string]string
	prefix   bool
	desc     string
}

// resolveTargets picks the handles of one kind and validates them. A
// label key that is not a plain identifier is refused rather than
// spliced into a filter.
func (p *Provider) resolveTargets(sources []registry.TelemetrySource, kind string) ([]target, []string) {
	var (
		out   []target
		warns []string
	)
	for _, s := range sources {
		if s.Kind != kind {
			continue
		}
		if !labelKey.MatchString(s.Ref) {
			warns = append(warns, fmt.Sprintf("handle %q: resource type is not a GCP monitored-resource type", s.Ref))
			continue
		}
		t := target{project: p.cfg.ProjectID, resource: s.Ref, region: s.Region, labels: map[string]string{}}
		bad := false
		for k, v := range s.Dims {
			switch k {
			case "match":
				t.prefix = v == "prefix"
			case "project_id":
				if v != "" {
					t.project = v
				}
			default:
				if !labelKey.MatchString(k) {
					warns = append(warns, fmt.Sprintf("handle %q: label %q is not a valid resource label", s.Ref, k))
					bad = true
					continue
				}
				t.labels[k] = v
			}
		}
		if bad {
			continue
		}
		t.desc = describe(t)
		out = append(out, t)
	}
	return out, warns
}

func describe(t target) string {
	keys := sortedKeys(t.labels)
	parts := make([]string, 0, len(keys)+1)
	op := "="
	if t.prefix {
		op = "^="
	}
	for _, k := range keys {
		parts = append(parts, k+op+t.labels[k])
	}
	if t.region != "" {
		parts = append(parts, "location="+t.region)
	}
	return fmt.Sprintf("%s/%s{%s}", t.project, t.resource, strings.Join(parts, ","))
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// quote renders a filter string literal; both Cloud Logging and Cloud
// Monitoring accept backslash escapes inside double quotes.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
