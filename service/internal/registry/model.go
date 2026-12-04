// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package registry holds observatory's own system of record: which
// services are deployed, where, at what version, and what telemetry
// handles they expose.
//
// This is NOT telemetry storage. Logs and metrics are read from the
// target cloud's own stores at query time and never ingested here.
package registry

import "time"

// Cloud identifies which telemetry provider can serve a service.
// Recorded per-service because one fleet spans several.
const (
	CloudAWS        = "aws"
	CloudYandex     = "yandex"
	CloudKubernetes = "kubernetes"
	CloudGCP        = "gcp"
)

// TelemetrySource is one queryable telemetry handle for a deployed
// workload. Opaque to observatory except for Kind, which selects the
// provider path, and Dims, which become metric dimensions.
//
// The whole design rests on observatory never DERIVING these: the
// plugin that created a resource is the only thing that reliably knows
// its identifiers. Until every template plugin publishes them
// (design doc §6.A / decision D1), they are inferred from deterministic
// naming and the record is marked Inferred — a guess that renders AS a
// guess rather than looking authoritative.
type TelemetrySource struct {
	// Kind selects the provider path: "cloudwatch-logs",
	// "cloudwatch-metrics", "yc-logging", "yc-monitoring",
	// "k8s-pod-logs", "k8s-metrics", "prometheus".
	Kind string `bson:"kind" json:"kind"`

	// Ref is the handle itself — a CloudWatch log-group name, a YC
	// log-group id, a `namespace/selector` pair. Provider-specific.
	Ref string `bson:"ref" json:"ref"`

	// Dims carries metric dimensions / label selectors, e.g.
	// {"FunctionName": "..."} for CloudWatch or
	// {"container_id": "..."} for YC Monitoring.
	Dims map[string]string `bson:"dims,omitempty" json:"dims,omitempty"`

	// Region matters for AWS, where log groups and metrics are
	// per-region. Empty means "the provider's default region".
	Region string `bson:"region,omitempty" json:"region,omitempty"`
}

// ServiceRecord is one deployed service as observatory knows it.
//
// Written by the plugin's ComputeProcess on every consumer deploy
// (push-register, mirroring sc-component-backup's tenant.Record) and
// read by the dashboard.
type ServiceRecord struct {
	// Stack is the SC stack name and the primary key, e.g.
	// "forge-notifier--staging". Unique.
	Stack string `bson:"stack" json:"stack"`

	// Service and Env are Stack split on the "--" separator SC uses,
	// pre-computed so the dashboard can group without re-parsing.
	Service string `bson:"service" json:"service"`
	Env     string `bson:"env" json:"env"`

	// Cloud selects the telemetry provider. One of the Cloud* consts.
	Cloud string `bson:"cloud" json:"cloud"`

	// Template is the SC template that deployed it — "lambda",
	// "ecs-fargate", "yc-container", "kubernetes", "vm-compose".
	// Kept alongside Cloud because the permission and telemetry shapes
	// differ per template, not just per cloud.
	Template string `bson:"template" json:"template"`

	// TemplateType is Template's server.yaml `type:`. Template is an
	// operator-chosen name; when the plugin could read the type, it is
	// what cloud and telemetry derivation key on. Empty from older plugins.
	TemplateType string `bson:"templateType,omitempty" json:"template_type,omitempty"`

	// Version is the deployed version. In CI this is SC's CalVer,
	// `YYYY.MM.DD-<short-sha>` — SC injects VERSION as a build arg on
	// EVERY image build, so it is always present on a CI deploy. A
	// value of "0.0.0" means the Dockerfile default leaked through and
	// is a bug, not a normal reading.
	Version string `bson:"version" json:"version"`

	// Commit is the full git SHA, carried on the plugin bus since
	// api#640 (RequestHeader.deploy_commit, resolved from $GITHUB_SHA or
	// the local worktree).
	//
	// Before that it was only available when a service declared
	// GITHUB_SHA under `image.build.args` and routed it through the
	// compute context, because SC auto-injects VERSION and nothing else.
	// That fallback still applies against an older core. When absent
	// entirely, ShortCommit derives the short SHA out of Version.
	Commit string `bson:"commit,omitempty" json:"commit,omitempty"`

	// Repository is `<owner>/<repo>`, so the dashboard can link a
	// deployed service back to its source.
	//
	// Only knowable from the bus (api#640): it appears in no resource
	// config and in no env a sibling contributes. Empty against an
	// older core.
	Repository string `bson:"repository,omitempty" json:"repository,omitempty"`

	// DeployedAt is when this version registered. OBSERVED by
	// observatory at ComputeProcess time, never self-reported, so a
	// service cannot misrepresent its own freshness.
	DeployedAt time.Time `bson:"deployedAt" json:"deployed_at"`

	// FirstSeenAt is the first registration ever for this stack.
	// Preserved across re-registrations.
	FirstSeenAt time.Time `bson:"firstSeenAt" json:"first_seen_at"`

	// LastSeenAt is the most recent registration of any kind. Drives
	// the staleness badge: the plugin bus has no "consumer destroyed"
	// event, so a service that stops re-registering is the only signal
	// that it may be gone.
	LastSeenAt time.Time `bson:"lastSeenAt" json:"last_seen_at"`

	// EndpointURL is the service's public URL when the template
	// published one (AWS Lambda Function URL, YC container URL).
	EndpointURL string `bson:"endpointUrl,omitempty" json:"endpoint_url,omitempty"`

	// Sources are the telemetry handles. May be empty for a service
	// whose template publishes none and whose naming we cannot infer.
	Sources []TelemetrySource `bson:"sources,omitempty" json:"sources,omitempty"`

	// Inferred marks Sources as derived from naming conventions rather
	// than published by the owning template plugin. The dashboard shows
	// a warning badge so a wrong guess is visible instead of silently
	// returning no logs.
	Inferred bool `bson:"inferred,omitempty" json:"inferred,omitempty"`

	// Regions the service is deployed into. Health is probed per
	// region, because a multi-region deploy can be healthy in one and
	// down in another, and a single aggregate status would hide that.
	// Empty means single-region / unknown, probed once.
	Regions []string `bson:"regions,omitempty" json:"regions,omitempty"`

	// HealthPath overrides the component-wide default for this service.
	// Extracted from the client config at registration when the service
	// declares its own healthcheck (a compose `healthcheck:` block, an
	// explicit `healthPath`), because the service knows where its own
	// probe lives better than a fleet-wide default does.
	HealthPath string `bson:"healthPath,omitempty" json:"health_path,omitempty"`

	// SoftDeleted marks a service its consumer deregistered: the stack was
	// destroyed, or dropped this component from `uses:`. It is no longer
	// probed, but the record and its deploy and health history are kept for
	// a postmortem. The next registration revives it.
	SoftDeleted    bool      `bson:"softDeleted,omitempty" json:"soft_deleted,omitempty"`
	DeregisteredAt time.Time `bson:"deregisteredAt,omitzero" json:"deregistered_at,omitzero"`

	// Project is the SC project this tenant is bound to: the project claim of
	// its first tenant op signed with a project key. Set only by the service,
	// kept across soft delete, and removed only with the record.
	Project string `bson:"project,omitempty" json:"project,omitempty"`

	// ClientConfig is the consumer's FULL resolved client config as the
	// plugin saw it at deploy time, stored verbatim.
	//
	// Kept whole rather than cherry-picked because the useful fields
	// are not knowable in advance: a compose healthcheck, resource
	// limits, scaling bounds, the schedule list, which `uses:` entries
	// were declared. Picking fields means re-deploying the component
	// every time an operator wants to see one more of them. Secrets are
	// NOT included — the plugin strips them before sending (see
	// SanitizeClientConfig), because this lands in object storage and
	// is served to the dashboard.
	ClientConfig map[string]any `bson:"clientConfig,omitempty" json:"client_config,omitempty"`
}

// HealthResult is one probe outcome for one service in one region.
//
// Stored append-only, like deploy events: a dashboard that only shows
// current health cannot answer "was it down overnight", which is the
// question that actually gets asked.
type HealthResult struct {
	Stack  string    `bson:"stack" json:"stack"`
	Region string    `bson:"region,omitempty" json:"region,omitempty"`
	At     time.Time `bson:"at" json:"at"`

	// Status is one of HealthUp / HealthDown / HealthUnknown.
	Status string `bson:"status" json:"status"`

	// HTTPStatus is the response code when the probe got one. Zero for
	// a transport failure, which is a different thing from a 500 and
	// must stay distinguishable.
	HTTPStatus int `bson:"httpStatus,omitempty" json:"http_status,omitempty"`

	// LatencyMS is the round trip. Useful on its own as a crude
	// availability signal before real metrics land.
	LatencyMS int64 `bson:"latencyMs,omitempty" json:"latency_ms,omitempty"`

	// Error is the transport or protocol failure, truncated. Empty when
	// the probe succeeded.
	Error string `bson:"error,omitempty" json:"error,omitempty"`

	// Version and Commit are what the probed service REPORTED about
	// itself, when its health body is JSON carrying those fields.
	//
	// This is the live answer, and it is a different fact from the
	// ServiceRecord's deploy-time Version — deliberately kept separate
	// rather than overwriting it. The two disagreeing is precisely the
	// signal that a deploy did not replace the running code, which is
	// invisible if one value clobbers the other.
	//
	// It is also the only available answer when deploy-time version is
	// unknown: the plugin bus carries no version field, so a consumer
	// that passes no build arg registers with Version "". Reading it
	// off the probe fills that in from the service's own mouth.
	Version string `bson:"version,omitempty" json:"version,omitempty"`
	Commit  string `bson:"commit,omitempty" json:"commit,omitempty"`

	// Retried records that the first attempt failed at the transport
	// level and this is the second reading.
	//
	// Kept because it changes how the latency should be read — a
	// retried probe's number is the warm request, not what a user's
	// first hit would see — and because a service that is retried on
	// every sweep is telling you something (an idle Lambda, a cold
	// container) even while reporting `up`.
	Retried bool `bson:"retried,omitempty" json:"retried,omitempty"`

	// URL actually probed, recorded so a wrong health path is visible
	// in the UI rather than presenting as a down service.
	URL string `bson:"url,omitempty" json:"url,omitempty"`
}

// Health status tokens.
const (
	HealthUp      = "up"
	HealthDown    = "down"
	HealthUnknown = "unknown"
)

// DeployEvent is one append-only registration. The dashboard renders
// these as a per-service timeline — what version landed when, from
// which commit — which is the single most-asked-for thing on a deploy
// dashboard and costs one small object per deploy.
type DeployEvent struct {
	// ID is a stable identifier derived from stack + timestamp so a
	// retried registration does not double-count.
	ID         string    `bson:"_id" json:"id"`
	Stack      string    `bson:"stack" json:"stack"`
	Version    string    `bson:"version" json:"version"`
	Commit     string    `bson:"commit,omitempty" json:"commit,omitempty"`
	Template   string    `bson:"template" json:"template"`
	Cloud      string    `bson:"cloud" json:"cloud"`
	DeployedAt time.Time `bson:"deployedAt" json:"deployed_at"`

	// Repository is `<owner>/<repo>` at the time of this deploy, so a
	// timeline row can link to the source it came from even after the
	// service's current record moved on. Empty against an older SC core
	// (api#640).
	Repository string `bson:"repository,omitempty" json:"repository,omitempty"`

	// PreviousVersion is what this deploy replaced, empty on the first
	// registration. Lets the timeline show version transitions without
	// the reader diffing adjacent rows.
	PreviousVersion string `bson:"previousVersion,omitempty" json:"previous_version,omitempty"`

	// ConfigCaptured says a sanitized client-config snapshot was stored
	// for this deploy and can be fetched with Store.DeployConfig.
	//
	// It records what THIS registration carried, not what the merged
	// record holds. The merge rules preserve a previous config when a
	// deploy sends none (so the dashboard keeps showing something), and
	// using that for a diff would silently compare a deploy against
	// itself and report "no changes" — a wrong answer dressed as a
	// confident one. False means the diff renders as unavailable with
	// the reason, which is the honest outcome.
	ConfigCaptured bool `bson:"configCaptured,omitempty" json:"config_captured,omitempty"`
}
