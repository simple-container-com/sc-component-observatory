// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package api is observatory's HTTP surface.
package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

// listHealthConcurrency bounds the parallel per-service health reads in List.
const listHealthConcurrency = 8

// ServicesConfig wires the registry handlers.
type ServicesConfig struct {
	Registry registry.Store

	// Now is injected for tests; defaults to time.Now.
	Now func() time.Time
}

func (c *ServicesConfig) now() time.Time {
	if c.Now == nil {
		return time.Now().UTC()
	}
	return c.Now().UTC()
}

// serviceJSON is the wire shape for one row of the dashboard.
//
// Deliberately a separate type from registry.ServiceRecord rather than
// marshalling the record directly. The first SC Component shipped six
// endpoints its SPA called and one array field its SPA spread, and a
// single absent field produced `[...undefined]` → "e is not iterable",
// a blank screen with no clue. An explicit wire type means every field
// the UI reads is visible in one place and can be asserted in a test.
//
// Rules that follow from that: slices are ALWAYS present (never null),
// and anything the UI needs computed is computed here rather than in
// the browser.
type serviceJSON struct {
	Stack        string `json:"stack"`
	Service      string `json:"service"`
	Env          string `json:"env"`
	Cloud        string `json:"cloud"`
	Template     string `json:"template"`
	TemplateType string `json:"template_type,omitempty"`
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	ShortCommit  string `json:"short_commit"`
	// Repository is `<owner>/<repo>` when the bus carried it, so the UI
	// can link back to source. Empty is normal against an older SC core.
	Repository string `json:"repository,omitempty"`

	// VersionSource says where Version came from, so the dashboard can
	// label it rather than presenting two different facts identically:
	//
	//	"deploy" — recorded at registration. What SC deployed.
	//	"probe"  — read from the service's own health response. What is
	//	           actually running.
	//	""       — unknown.
	//
	// They can disagree, and that disagreement is the interesting case:
	// it means a deploy did not replace the running code. Collapsing
	// them into one unlabelled field would hide exactly the thing an
	// operator opens this page to find out.
	VersionSource string `json:"version_source"`

	// LiveVersion is always the probe-reported value when there is one,
	// even when Version came from the deploy. Lets the UI show the pair
	// side by side without a second request.
	LiveVersion string `json:"live_version,omitempty"`
	DeployedAt  string `json:"deployed_at"`
	FirstSeenAt string `json:"first_seen_at"`
	LastSeenAt  string `json:"last_seen_at"`
	EndpointURL string `json:"endpoint_url"`

	// Sources is never null — an empty array renders as "no telemetry
	// wired" rather than crashing a `.map()`.
	Sources []sourceJSON `json:"sources"`

	// Inferred tells the UI to show a warning badge: these handles were
	// guessed from naming conventions, not published by the template
	// plugin that owns the resource.
	Inferred bool `json:"inferred"`

	// Stale is computed server-side so the UI has no clock logic.
	Stale bool `json:"stale"`

	// SoftDeleted: the consumer deregistered this service; it is not
	// probed and its history is kept. DeregisteredAt is RFC3339.
	SoftDeleted    bool   `json:"soft_deleted,omitempty"`
	DeregisteredAt string `json:"deregistered_at,omitempty"`

	// TelemetryReady is false when we have no way to query this
	// service's logs or metrics. Surfaced explicitly because an empty
	// chart that looks like "no traffic" is worse than one that says
	// "not wired up" — the first Component taught us that silent
	// degradation costs more than a blunt error.
	TelemetryReady bool `json:"telemetry_ready"`

	// Health is the worst-wins summary across regions, one of
	// up/down/unknown, with the timestamp of the newest probe behind
	// it. Computed server-side so the UI holds no health logic.
	Health     string `json:"health"`
	HealthAt   string `json:"health_at"`
	HealthPath string `json:"health_path"`

	// Regions is never null.
	Regions []string `json:"regions"`

	// HasClientConfig tells the UI whether a detail view can render the
	// deploy config, without shipping the whole map in the list
	// response — the list is the hot path and a compose block is large.
	HasClientConfig bool `json:"has_client_config"`
}

type sourceJSON struct {
	Kind   string            `json:"kind"`
	Ref    string            `json:"ref"`
	Region string            `json:"region"`
	Dims   map[string]string `json:"dims"`
}

func toServiceJSON(r registry.ServiceRecord, now time.Time) serviceJSON {
	// Same re-derivation the log handler applies, in the one place both
	// the list and the detail pass through. Without it the dashboard
	// would display the handles frozen at registration while the log
	// panel queried this build's — and "which group did you search"
	// would have two different answers on the same page.
	r = registry.WithDerivedSources(r)
	out := serviceJSON{
		Stack:        r.Stack,
		Service:      r.Service,
		Env:          r.Env,
		Cloud:        r.Cloud,
		Template:     r.Template,
		TemplateType: r.TemplateType,
		Version:      r.Version,
		Commit:       r.Commit,
		ShortCommit:  r.ShortCommit(),
		Repository:   r.Repository,
		EndpointURL:  r.EndpointURL,
		Sources:      make([]sourceJSON, 0, len(r.Sources)),
		Inferred:     r.Inferred,
		Stale:        r.IsStale(now),
	}
	if !r.DeployedAt.IsZero() {
		out.DeployedAt = r.DeployedAt.UTC().Format(time.RFC3339)
	}
	out.SoftDeleted = r.SoftDeleted
	if !r.DeregisteredAt.IsZero() {
		out.DeregisteredAt = r.DeregisteredAt.UTC().Format(time.RFC3339)
	}
	if !r.FirstSeenAt.IsZero() {
		out.FirstSeenAt = r.FirstSeenAt.UTC().Format(time.RFC3339)
	}
	if !r.LastSeenAt.IsZero() {
		out.LastSeenAt = r.LastSeenAt.UTC().Format(time.RFC3339)
	}
	for _, s := range r.Sources {
		dims := s.Dims
		if dims == nil {
			dims = map[string]string{}
		}
		out.Sources = append(out.Sources, sourceJSON{
			Kind: s.Kind, Ref: s.Ref, Region: s.Region, Dims: dims,
		})
	}
	out.TelemetryReady = len(out.Sources) > 0
	out.HealthPath = r.HealthPath
	out.Regions = make([]string, 0, len(r.Regions))
	out.Regions = append(out.Regions, r.Regions...)
	out.HasClientConfig = len(r.ClientConfig) > 0
	// Health defaults to unknown; List/Get overlay the real summary.
	out.Health = registry.HealthUnknown
	return out
}

// List serves `GET /api/v1/services` — the dashboard's main table.
func (c *ServicesConfig) List(w http.ResponseWriter, r *http.Request) {
	if c.Registry == nil {
		writeErr(w, http.StatusNotImplemented, "registry not wired")
		return
	}
	if !requireOperator(w, r) {
		return
	}
	recs, err := c.Registry.List(r.Context())
	if err != nil {
		slog.Error("services list failed", "err", err)
		writeErr(w, http.StatusInternalServerError, "list failed")
		return
	}
	now := c.now()
	out := make([]serviceJSON, len(recs))
	// Health is read per service (the colocated store has no cross-service
	// index), concurrently and bounded so a large fleet cannot open an
	// unbounded number of store round-trips at once.
	var wg sync.WaitGroup
	sem := make(chan struct{}, listHealthConcurrency)
	for i, rec := range recs {
		out[i] = toServiceJSON(rec, now)
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, stack string) {
			defer wg.Done()
			defer func() { <-sem }()
			latest, err := c.Registry.LatestHealth(r.Context(), stack)
			if err != nil {
				return
			}
			status, at := summarizeHealth(latest)
			out[i].Health = status
			if !at.IsZero() {
				out[i].HealthAt = at.UTC().Format(time.RFC3339)
			}
			applyProbeVersion(&out[i], latest)
		}(i, rec.Stack)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{
		"count":    len(out),
		"services": out,
	})
}

// Get serves `GET /api/v1/services/{stack}` — one service plus its
// deploy timeline.
func (c *ServicesConfig) Get(w http.ResponseWriter, r *http.Request) {
	if c.Registry == nil {
		writeErr(w, http.StatusNotImplemented, "registry not wired")
		return
	}
	if !requireOperator(w, r) {
		return
	}
	stack := pathParam(r, "stack")
	if stack == "" {
		writeErr(w, http.StatusBadRequest, "stack path param required")
		return
	}
	rec, found, err := c.Registry.Get(r.Context(), stack)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "service not registered")
		return
	}
	hist, err := c.Registry.DeployHistory(r.Context(), stack, 50)
	if err != nil {
		// The timeline is additive — a history read failure must not
		// hide the service itself.
		slog.Warn("deploy history read failed", "stack", stack, "err", err)
		hist = nil
	}
	// Emitted through the wire type, not the record: one timeline shape
	// for both this endpoint and /deploys, so the SPA has a single
	// mirror to keep faithful. Diffs are not computed here — they cost
	// a snapshot GET per row and the detail view asks for them
	// separately.
	events := make([]deployJSON, 0, len(hist))
	for _, ev := range hist {
		events = append(events, toDeployJSON(ev))
	}

	svc := toServiceJSON(rec, c.now())
	latestHealth := map[string]registry.HealthResult{}
	if latest, herr := c.Registry.LatestHealth(r.Context(), stack); herr == nil {
		latestHealth = latest
		status, at := summarizeHealth(latest)
		svc.Health = status
		if !at.IsZero() {
			svc.HealthAt = at.UTC().Format(time.RFC3339)
		}
	}

	// client_config is served only on the detail view. Already stripped
	// of secrets plugin-side before it was ever stored; emitted as an
	// object (never null) so the UI can iterate it unguarded.
	clientConfig := rec.ClientConfig
	if clientConfig == nil {
		clientConfig = map[string]any{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"service":       svc,
		"deploys":       events,
		"health":        latestHealth,
		"client_config": clientConfig,
	})
}

// Delete serves `DELETE /api/v1/services/{stack}`: deregistration.
//
// An operator token hard-deletes any service: the record and its whole
// deploy and health history. A consumer may retire only itself, with a
// "register" or "deregister" token whose tenant claim is exactly the path's
// stack; a token for any other stack is a 403. The plugin's PreDestroy sends
// such a token when the stack is destroyed or drops this component from
// `uses:`, and that call only soft-deletes: the service stops being probed,
// its history stays for a postmortem, and its next registration revives it.
func (c *ServicesConfig) Delete(w http.ResponseWriter, r *http.Request) {
	if c.Registry == nil {
		writeErr(w, http.StatusNotImplemented, "registry not wired")
		return
	}
	stack := pathParam(r, "stack")
	if stack == "" {
		writeErr(w, http.StatusBadRequest, "stack path param required")
		return
	}
	claims := ClaimsFromContext(r.Context())
	if !mayDeregister(claims, stack) {
		writeErr(w, http.StatusForbidden, "token must be an operator token, or a register/deregister token for this stack")
		return
	}
	if claims.Op != OpOperator {
		existing, _, err := c.Registry.Get(r.Context(), stack)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "lookup failed")
			return
		}
		if !tenantProjectAllowed(w, claims, existing.Project) {
			return
		}
		rec, found, err := registry.SoftDelete(r.Context(), c.Registry, stack, claims.bindProject(), c.now())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "deregister failed")
			return
		}
		if !found {
			writeErr(w, http.StatusNotFound, "service not registered")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"deregistered":    stack,
			"deregistered_at": rec.DeregisteredAt.UTC().Format(time.RFC3339),
		})
		return
	}
	// 404 before deleting so a typo is visible rather than a silent
	// no-op that looks like success.
	if _, found, err := c.Registry.Get(r.Context(), stack); err != nil {
		writeErr(w, http.StatusInternalServerError, "lookup failed")
		return
	} else if !found {
		writeErr(w, http.StatusNotFound, "service not registered")
		return
	}
	if err := c.Registry.Delete(r.Context(), stack); err != nil {
		writeErr(w, http.StatusInternalServerError, "delete failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": stack})
}

// mayDeregister is the deregistration gate: an operator, or the consumer
// itself.
func mayDeregister(claims *Claims, stack string) bool {
	if claims == nil {
		return false
	}
	if claims.Op == OpOperator {
		return true
	}
	return (claims.Op == OpRegister || claims.Op == OpDeregister) && claims.Tenant != "" && claims.Tenant == stack
}

// registerRequest is the plugin's push-register body.
type registerRequest struct {
	Stack        string   `json:"stack"`
	Cloud        string   `json:"cloud"`
	Template     string   `json:"template"`
	TemplateType string   `json:"template_type"`
	Version      string   `json:"version"`
	Commit       string   `json:"commit"`
	Repository   string   `json:"repository"`
	EndpointURL  string   `json:"endpoint_url"`
	Inferred     bool     `json:"inferred"`
	Regions      []string `json:"regions"`
	HealthPath   string   `json:"health_path"`

	// ClientConfig is the consumer's full resolved client config, minus
	// secrets. Stored verbatim so a detail view can show what was
	// actually deployed without the component guessing in advance which
	// fields an operator will want.
	ClientConfig map[string]any `json:"client_config"`

	Sources []struct {
		Kind   string            `json:"kind"`
		Ref    string            `json:"ref"`
		Region string            `json:"region"`
		Dims   map[string]string `json:"dims"`
	} `json:"sources"`
}

// Register serves `POST /api/v1/services/register`.
//
// Called by the plugin's ComputeProcess on every consumer deploy. Auth
// is the same HS256 JWT shape the first Component uses: the token's
// `op` must be "register" and its `tenant` claim must equal the body's
// stack, so one consumer cannot register under another's name.
func (c *ServicesConfig) Register(w http.ResponseWriter, r *http.Request) {
	if c.Registry == nil {
		writeErr(w, http.StatusNotImplemented, "registry not wired")
		return
	}
	claims := ClaimsFromContext(r.Context())
	if claims == nil || claims.Op != OpRegister {
		writeErr(w, http.StatusForbidden, "token op must be 'register'")
		return
	}

	var body registerRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed JSON body")
		return
	}
	body.Stack = strings.TrimSpace(body.Stack)
	if body.Stack == "" {
		writeErr(w, http.StatusBadRequest, "stack is required")
		return
	}
	if claims.Tenant != body.Stack {
		writeErr(w, http.StatusForbidden, "JWT tenant does not match body stack")
		return
	}
	existing, _, err := c.Registry.Get(r.Context(), body.Stack)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if !tenantProjectAllowed(w, claims, existing.Project) {
		return
	}

	rec := registry.ServiceRecord{
		Stack:        body.Stack,
		Cloud:        body.Cloud,
		Template:     body.Template,
		TemplateType: strings.TrimSpace(body.TemplateType),
		Version:      body.Version,
		Commit:       body.Commit,
		Repository:   body.Repository,
		EndpointURL:  body.EndpointURL,
		Inferred:     body.Inferred,
		Regions:      body.Regions,
		HealthPath:   body.HealthPath,
		ClientConfig: body.ClientConfig,
		DeployedAt:   c.now(),
		Project:      claims.bindProject(),
	}
	for _, s := range body.Sources {
		rec.Sources = append(rec.Sources, registry.TelemetrySource{
			Kind: s.Kind, Ref: s.Ref, Region: s.Region, Dims: s.Dims,
		})
	}

	saved, err := registry.Register(r.Context(), c.Registry, rec, c.now())
	if err != nil {
		slog.Error("service register failed", "stack", rec.Stack, "err", err)
		writeErr(w, http.StatusInternalServerError, "register failed")
		return
	}

	slog.Info(
		"service registered",
		"stack", saved.Stack, "version", saved.Version,
		"cloud", saved.Cloud, "template", saved.Template, "template_type", saved.TemplateType,
		"sources", len(saved.Sources), "inferred", saved.Inferred,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": toServiceJSON(saved, c.now()),
	})
}

// applyProbeVersion overlays what the service reported about itself.
//
// Deploy-time version WINS when present — it is the fact about this
// deploy, and the probe value can lag a cold start or hit an older
// instance mid-rollout. The probe fills in only what the deploy did not
// know, which is the common case today: the plugin bus carries no
// version field, so a consumer passing no build arg registers with
// Version "".
//
// LiveVersion is set unconditionally from the probe, so a UI can show
// both and make a mismatch visible instead of silently preferring one.
func applyProbeVersion(row *serviceJSON, latest map[string]registry.HealthResult) {
	if row.Version != "" {
		row.VersionSource = "deploy"
	}

	// Newest probe across regions. Regions can disagree mid-rollout;
	// the most recent reading is the least stale answer.
	var newest registry.HealthResult
	for _, res := range latest {
		if res.Version == "" && res.Commit == "" {
			continue
		}
		if newest.At.IsZero() || res.At.After(newest.At) {
			newest = res
		}
	}
	if newest.Version == "" && newest.Commit == "" {
		return
	}
	row.LiveVersion = newest.Version

	if row.Version == "" && newest.Version != "" {
		row.Version = newest.Version
		row.VersionSource = "probe"
	}
	if row.Commit == "" && newest.Commit != "" {
		row.Commit = newest.Commit
		// Reuse the record's own rule so a probe-sourced commit is
		// displayed exactly like a deploy-sourced one.
		row.ShortCommit = registry.ServiceRecord{Commit: newest.Commit}.ShortCommit()
	}
}
