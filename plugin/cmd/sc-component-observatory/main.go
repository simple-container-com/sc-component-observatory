// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Command sc-component-observatory is the SC plugin half of the
// sc-observatory Component.
//
// It implements four RPCs that matter:
//
//	Schema          — declares the resource type, the operator-config
//	                  allowlist, and plugin-side defaults.
//	PreProvision    — lands derived values (self-URL, storage bucket)
//	                  as tpl extensions BEFORE the compute template is
//	                  dispatched, so the deployed service receives them
//	                  as env without the operator writing any.
//	ComputeProcess  — fires per consumer that lists this component in
//	                  `uses:`; push-registers the deploy.
//	PreDestroy      : on a consumer destroy, deregisters that consumer
//	                  unless deregisterOnDestroy is false.
//
// Provision is a near-no-op: SC core's Path A sidecar dispatches the
// operator-chosen compute template (aws-lambda, etc.) BEFORE this
// plugin's Provision runs, so the service already exists by then.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/go-hclog"
	hplugin "github.com/hashicorp/go-plugin"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	observatoryApi "github.com/simple-container-com/sc-component-observatory/api"
	observatory "github.com/simple-container-com/sc-component-observatory/plugin/internal"
)

// version is stamped by the release workflow via -ldflags.
var version = "dev"

type observatoryPlugin struct {
	scpluginv1.UnimplementedSCCloudPluginServer
	progress *scPlugin.Publisher
	broker   *hplugin.GRPCBroker
}

// SetBroker implements scPlugin.BrokerAware.
func (p *observatoryPlugin) SetBroker(b *hplugin.GRPCBroker) { p.broker = b }

// componentDefaultsJSON is merged UNDER the operator's config at
// dispatch time — operator wins per key.
//
// This is where the "config under ten lines" goal is actually
// delivered. Every entry here is something the first SC Component made
// an operator write by hand before the lesson landed:
//
//   - maxMemory/timeout: sized from measurement, not the SC default.
//     The backup component shipped at the 128 MB default, OOMed, got
//     band-aided to 2048, and was finally measured at ~100 MB steady
//     state and set to 512. Starting from a measured number skips that
//     whole loop. Observatory's workload is smaller still (no dump
//     buffering) but log-query responses can be large, so 512.
//   - storage/metadata: colocated-in-one-bucket by default, so naming
//     a bucket is the only storage config.
//   - the self-URL and bucket placeholders resolve from PreProvision
//     tpl extensions; see Schema's SupportsPreProvision note.
var componentDefaultsJSON = func() []byte {
	defaults := map[string]any{
		"deployTo":  "lambda",
		"maxMemory": 512,
		// 300 s, not SC's 30. This is NOT about a slow handler: it is
		// the healthcheck tick, which fans out across every registered
		// service in every registered tenant and probes each one. The
		// operator of the fleet stack had already overridden 30 to 300
		// by hand, which is the clearest possible signal that the
		// default was wrong rather than that their workload is unusual.
		"timeout":  300,
		"metadata": map[string]any{"type": "colocated"},
		"storage":  map[string]any{"type": "s3"},
		// The permissions this component needs, declared BY THE
		// COMPONENT and granted BY THE TEMPLATE.
		//
		// This is the division the generic design turns on. The
		// component knows what it must be able to do — read logs,
		// read metrics, discover which resources exist, read and write
		// its own storage. It must NOT know how the chosen cloud
		// expresses that: an IAM policy here, folder roles on Yandex,
		// a ClusterRole on Kubernetes. So it names actions in the
		// template's own vocabulary under the template's key
		// (`cloudExtras.awsRoles` for aws-lambda) and the template
		// attaches them to the service's own identity. No access key
		// is created, so there is nothing to store, rotate or leak,
		// and the operator writes none of it.
		//
		// The read set is least-privilege, derived from what the
		// service actually calls rather than from a convenience
		// wildcard — a managed ReadOnlyAccess would grant read on
		// every service in the account, which is both more than this
		// needs and more than an operator should have to accept to get
		// a dashboard. There is no Put, Create or Delete outside the
		// component's own bucket: a dashboard that can change
		// infrastructure is a liability.
		"cloudExtras": map[string]any{
			// Function URL, not API Gateway. The APIGW path mounts the
			// lambda under a stage named "api", so every request
			// arrives path-prefixed and a SPA that serves its own
			// routes answers 404 for all of them — the stage-prefix
			// doubling that cost sc-component-backup a deploy cycle.
			"lambdaRoutingType": "function-url",
			// The healthcheck sweep's timer. The service exposes POST
			// /api/v1/scheduler/healthcheck/tick and runs the sweep
			// inline when called; nothing calls it on its own, and a
			// Lambda cannot hold a ticker (the runtime freezes
			// background goroutines when the handler returns). So the
			// timer has to be a platform resource — on aws-lambda, an
			// EventBridge rule built from this key.
			//
			// This block used to carry a ~25-line comment explaining
			// that it CANNOT live here, and the operator wrote it by
			// hand instead. That comment was a misdiagnosis; see
			// [schedulerTickRequest] for what actually went wrong on
			// 2026-11-19 and why the sentinel's POSITION is the whole
			// difference.
			"lambdaSchedules": []any{
				map[string]any{
					"name":       "hc-tick",
					"expression": "rate(5 minutes)",
					"request":    schedulerTickRequest("scheduled-healthcheck", "/api/v1/scheduler/healthcheck/tick"),
				},
			},
			"awsRoles": []string{
				// Storage — the component's own bucket: registry
				// records, deploy history, health results.
				"s3:PutObject", "s3:GetObject", "s3:ListBucket",
				"s3:DeleteObject", "s3:AbortMultipartUpload",

				// Logs. DescribeLogGroups/Streams resolve an inferred
				// log-group PREFIX to concrete groups, because the
				// Pulumi-generated function suffix is not derivable.
				// FilterLogEvents/GetLogEvents tail and search.
				// StartQuery/GetQueryResults/StopQuery run Insights for
				// what a filter cannot express.
				"logs:DescribeLogGroups", "logs:DescribeLogStreams",
				"logs:FilterLogEvents", "logs:GetLogEvents",
				"logs:StartQuery", "logs:StopQuery",
				"logs:GetQueryResults", "logs:DescribeQueries",

				// Metrics. ListMetrics discovers which dimensions
				// actually exist, so a metric the service never emitted
				// renders as absent rather than as an empty chart.
				"cloudwatch:GetMetricData", "cloudwatch:GetMetricStatistics",
				"cloudwatch:ListMetrics",

				// Discovery — resolve a stack name to its live
				// resources. Needed because the registry records what
				// SC deployed, while these answer what is actually
				// running.
				"lambda:ListFunctions", "lambda:GetFunction",
				"lambda:GetFunctionConfiguration", "lambda:ListTags",
				"ecs:ListClusters", "ecs:ListServices", "ecs:DescribeServices",
				"ecs:ListTasks", "ecs:DescribeTasks", "ecs:DescribeTaskDefinition",
			},
		},
		// The GCP cloudrun template's block (CONTRACT.md sections 2, 3, 6).
		// sc-plugin-aws ignores it, the cloudrun template ignores
		// cloudExtras, so both clouds' defaults ship side by side.
		// Values here overlay the top-level keys on Cloud Run only:
		// go-embedb and the store move to the same GCS bucket, the AWS-only
		// S3 knobs are blanked, and the healthcheck tick becomes a Cloud
		// Scheduler job with the same path, body and cadence as hc-tick.
		"cloudrun": map[string]any{
			"maxInstances": 1,
			"concurrency":  80,
			"cpuIdle":      true,
			// Org Domain Restricted Sharing rejects allUsers; the service has its own auth.
			"invoker": "public-iam-disabled",
			"storage": map[string]any{"type": "gcs"},
			"env": map[string]any{
				// *.run.app answers /healthz itself; /healthz stays a fallback.
				"HEALTHCHECK_PATH":    "/health",
				"GOEMBEDB_S3_BUCKET":  "",
				"STORAGE_REGION":      "",
				"GOEMBEDB_GCS_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
			},
			"bucketRoles": []any{
				map[string]any{"bucket": "$$sc:${resource:${name}.storage-bucket}", "role": "roles/storage.objectAdmin"},
			},
			"roles": []string{"roles/logging.viewer", "roles/monitoring.viewer", "roles/run.viewer"},
			"schedules": []any{
				map[string]any{
					"name":     "hc-tick",
					"cron":     "*/5 * * * *",
					"path":     "/api/v1/scheduler/healthcheck/tick",
					"method":   http.MethodPost,
					"body":     "{}",
					"appToken": "$$sc:${resource:${name}.scheduler-token}",
				},
			},
		},
		"env": map[string]any{
			// The service's own public URL, derived from
			// ingress.hostname at PreProvision. Lets the deployed
			// service log and display where it lives, and is the
			// callback base for the dispatched query worker in slice 2.
			"OBSERVATORY_SELF_URL": "$$sc:${resource:${name}.self-url}",
			// Transition switch for master-signed tenant tokens.
			"SERVICE_ACCEPT_LEGACY_TENANT_KEY": "$$sc:${resource:${name}.accept-legacy-tenant-key}",
			// Storage wiring. STORAGE_* rather than OBSERVATORY_S3_*
			// on purpose: sc-plugin-aws's generic storage-block → env
			// translation already emits these names, and the backup
			// component lost a deploy cycle to exactly that mismatch
			// (its service demanded BACKUP_S3_BUCKET while the
			// platform emitted STORAGE_BUCKET, and the dispatch
			// silently fell back to a broken path).
			"STORAGE_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
			"STORAGE_REGION": "$$sc:${resource:${name}.storage-region}",
			// go-embedb is the metadata engine, not an opt-in
			// experiment. The colocated S3 store it replaced served
			// read-modify-write upserts only from whichever warm
			// execution environment held the lease and answered
			// NotWritablePrimary(10107) from every other one, which is
			// not a tuning problem — it is a correctness one, and it
			// cost this component a generation of registry data. An
			// operator who leaves this unset should get the engine the
			// fleet actually runs.
			"USE_GOEMBEDB": "1",
			// The bucket go-embedb keeps its log + snapshots in: the
			// SAME bucket as the component's own data, under its own
			// prefix (GOEMBEDB_S3_PREFIX, defaulted in the service).
			// One bucket means one lifecycle policy and one set of
			// grants, and the `awsRoles` above already cover it.
			//
			// Derived from the same tpl extension STORAGE_BUCKET uses,
			// so the two cannot name different buckets — which was a
			// live hazard while this was a hand-written server.yaml
			// line, because a bare `storage: sc-observatory-data` grows
			// a `--<env>` suffix that an operator repeating the base
			// name by hand does not.
			"GOEMBEDB_S3_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
		},
	}
	// Kubernetes templates: SC core applies the overlay for the template
	// type `deployTo` resolves to, on top of everything above.
	k3sDefaults := kubernetesTemplateDefaults()
	// k3s ships exactly one storage class, local-path. SC's own fallback
	// (standard-rwo) is GKE's and would leave the claim Pending forever here.
	k3sDefaults["volumes"] = []any{
		map[string]any{"name": "data", "mountPath": "/data", "storage": "5Gi", "accessModes": []any{"ReadWriteOnce"}, "storageClassName": "local-path"},
	}
	defaults[templateDefaultsKey] = map[string]any{
		"k3s-cloudrun":        k3sDefaults,
		"kubernetes-cloudrun": kubernetesTemplateDefaults(),
	}
	// The service image this plugin version ships with; see
	// [defaultImage]. Omitted for an unstamped build.
	if img := defaultImage(); img != "" {
		defaults["image"] = img
	}
	b, err := json.Marshal(defaults)
	if err != nil {
		// A bad defaults payload would otherwise cascade into every
		// Schema() RPC; fail at load instead.
		panic("sc-component-observatory: componentDefaultsJSON: " + err.Error())
	}
	return b
}()

// templateDefaultsKey is SC core's pApi.ComponentTemplateDefaultsKey, spelled
// out so this plugin still builds against an api release that predates it.
const templateDefaultsKey = "templateDefaults"

// kubernetesTemplateDefaults is the overlay for a k3s-cloudrun /
// kubernetes-cloudrun template, expressed against the base defaults (null =
// delete the base key).
//
//   - RWO volume at /data holds go-embedb's SQLite and the object store. One
//     replica, and a rollout that stops the old pod before starting the new one
//     (maxSurge 0): a ReadWriteOnce claim cannot be mounted by two pods.
//   - The AWS/GCP bucket wiring is deleted, not blanked, and STORAGE_TYPE
//     switches to the filesystem store. Point STORAGE_TYPE/BUCKET/ENDPOINT at an
//     S3-compatible bucket (secrets via `secrets:`) to keep data off the cluster.
//   - serviceAccount: SC creates the ServiceAccount and a read-only ClusterRole
//     so the k8s telemetry provider can read pods, logs, metrics and Deployments
//     of the services it watches. Nothing here writes.
//   - OBSERVATORY_TICK_INTERVAL: nothing external calls the healthcheck tick
//     here (no EventBridge, no Cloud Scheduler), so the service runs it itself.
//   - LOCAL_DEBUG=true: outside Lambda the SDK serves plain HTTP only with it.
func kubernetesTemplateDefaults() map[string]any {
	return map[string]any{
		"maxMemory": nil,
		"timeout":   nil,
		"storage":   nil,
		"metadata":  nil,
		"cloudrun":  nil,
		"cloudExtras": map[string]any{
			"lambdaRoutingType": nil,
			"lambdaSchedules":   nil,
			"awsRoles":          nil,
			"rollingUpdate":     map[string]any{"maxSurge": 0, "maxUnavailable": 1},
		},
		"port":            8080,
		"replicas":        1,
		"imagePullPolicy": "IfNotPresent",
		"volumes": []any{
			map[string]any{"name": "data", "mountPath": "/data", "storage": "5Gi", "accessModes": []any{"ReadWriteOnce"}},
		},
		"serviceAccount": map[string]any{"rules": []any{
			map[string]any{"apiGroups": []any{""}, "resources": []any{"pods", "pods/log", "namespaces"}, "verbs": []any{"get", "list"}},
			map[string]any{"apiGroups": []any{"apps"}, "resources": []any{"deployments", "replicasets", "statefulsets"}, "verbs": []any{"get", "list"}},
			map[string]any{"apiGroups": []any{"metrics.k8s.io"}, "resources": []any{"pods"}, "verbs": []any{"get", "list"}},
		}},
		"env": map[string]any{
			"STORAGE_BUCKET":      nil,
			"STORAGE_REGION":      nil,
			"GOEMBEDB_S3_BUCKET":  nil,
			"STORAGE_TYPE":        "filesystem",
			"STORAGE_PATH":        "/data/objects",
			"GOEMBEDB_SQLITE_DIR": "/data/goembedb",
			"LOCAL_DEBUG":         "true",

			"OBSERVATORY_TICK_INTERVAL": "5m",
		},
	}
}

// imageRepo is the Docker Hub repository this plugin's service image is
// published to. Kept beside [defaultImage] because the two are a pair:
// release.yml pushes `<imageRepo>:<tag>` and stamps `<tag>` into
// [version] in the same job, off the same CalVer value.
const imageRepo = "simplecontainer/sc-component-observatory"

// defaultImage is the service image that matches THIS plugin binary.
//
// The plugin and its service image are released together —
// `.github/workflows/release.yml` computes one CalVer tag, stamps it
// into `main.version` with `-ldflags -X`, and pushes
// `simplecontainer/sc-component-observatory:<that same tag>`. So the
// binary already knows the image it belongs with, and an operator who
// pins the plugin version has, by construction, pinned the image too.
//
// Defaulting it here is therefore not a convenience — it ENFORCES the
// lockstep. Two pins for one release is two chances to bump one and not
// the other, and a plugin running against a mismatched service image
// fails in whichever way the contract happened to change that week,
// with nothing in the config to point at.
//
// Returns "" for an unstamped build (`version` is "dev" for a local
// `go build`), so a developer gets SC's own "image required" error
// instead of a pull of a tag that was never pushed.
func defaultImage() string {
	if version == "" || version == "dev" {
		return ""
	}

	return imageRepo + ":" + version
}

// schedulerTickRequest renders the EventBridge target input that drives
// the healthcheck sweep.
//
// THE SENTINEL POSITION IS THE WHOLE TRICK, and it is why this default
// was previously believed impossible. `substituteString`
// (api `pkg/clouds/pulumi/api/defaults_interpolation.go:174`) returns
// the string UNCHANGED unless it BEGINS with `$$sc:`. So the obvious
// shape — the sentinel next to the token it guards, as in
// `"Bearer $$sc:${resource:${name}.scheduler-token}"` — is skipped in
// silence. That is exactly what shipped here on 2026-11-19: the rule
// was created, fired on time, and the tick answered 401 twice
// (10:56:13, 11:01:13) with the literal
// `Bearer $$sc:${resource:${name}.scheduler-token}` in its input.
//
// The conclusion drawn then was that SC resolves `${secret:NAME}`
// inside a schedule payload but not the tpl-extension form, and that a
// generic component therefore cannot ship a schedule at all. A ~25-line
// comment to that effect went into all three components (it was where
// this function now stands), and every operator has been writing this
// block by hand since. It was a misdiagnosis.
//
// With the sentinel at position 0 of the WHOLE payload: `${name}`
// substitutes, the sentinel is stripped, and core's post-PreProvision
// `ResolvePlaceholders` pass (`plugin_sidecars.go:1580`) walks into
// `cloudExtras.lambdaSchedules[].request` — a string inside a map
// inside a slice — and substitutes `${resource:…}` mid-string. No core
// change required.
//
// Constraint worth keeping in view: a schedule `name` longer than 14
// characters is rejected at APPLY, after preview has passed.
func schedulerTickRequest(requestID, path string) string {
	req := map[string]any{
		"requestId":  requestID,
		"httpMethod": http.MethodPost,
		"path":       path,
		"requestContext": map[string]any{
			"http": map[string]any{
				"path":     path,
				"method":   http.MethodPost,
				"protocol": "HTTP/1.1",
			},
		},
		"body": "{}",
		"headers": map[string]any{
			"Authorization": "Bearer ${resource:${name}.scheduler-token}",
		},
	}
	b, err := json.Marshal(req)
	if err != nil {
		// Unreachable: every value above is a marshallable literal.
		// Panic rather than ship a schedule whose input is empty — a
		// rule that fires every five minutes and 400s reads as "the
		// dashboard is broken".
		panic("sc-component-observatory: schedulerTickRequest: " + err.Error())
	}

	return pApi.DefaultsSentinel + string(b)
}

var provisionOnlyFields = []string{"operatorPassword", "schedulerToken", "migrationToken", "operatorSigningKey", "acceptLegacyTenantKey", "signingKey"}

func (p *observatoryPlugin) Schema(_ context.Context, _ *scpluginv1.SchemaRequest) (*scpluginv1.SchemaResponse, error) {
	return &scpluginv1.SchemaResponse{
		PluginVersion:          "sc-component-observatory-" + version,
		ResourceTypes:          []string{observatoryApi.ResourceType},
		ComponentResourceTypes: []string{observatoryApi.ResourceType},
		ComputeProcessorTypes:  []string{observatoryApi.ResourceType},
		PulumiPlugins:          []*scpluginv1.PulumiPluginRequirement{},
		VmDrivers:              []*scpluginv1.VmDriverSpec{},

		ComponentDefaults: map[string][]byte{
			observatoryApi.ResourceType: componentDefaultsJSON,
		},

		// PreProvision must run BEFORE the compute template is
		// dispatched so its tpl extensions are available for the
		// `${resource:<name>.*}` placeholders in ComponentDefaults
		// above. Without this flag SC core never dials PreProvision and
		// the deployed service receives literal unresolved tokens in
		// its env — which looks like a working deploy right up until
		// the service cannot find its bucket.
		SupportsPreProvision: true,

		// Operator-config allowlist. SC core dual-uses this as the
		// allowed-top-level-keys list for the component config, so
		// EVERY key an operator may legitimately write must appear
		// here or parse-time validation rejects the whole stack with
		// "unknown or disallowed top-level key".
		//
		// Learned the hard way on sc-component-backup: `maxMemory` was
		// missing, so a config the plugin otherwise honoured was
		// refused at provision — and once allowlisted, it still did
		// not take effect until sc-plugin-aws's overlay learned to
		// write it through. Both halves are needed; both are in place
		// upstream now, so these are listed from commit one here.
		ComponentAllowedOverrides: map[string]*scpluginv1.StringList{
			observatoryApi.ResourceType: {Values: []string{
				// Template-side overlays.
				"image", "env", "secrets", "ingressRoutes", "imagePullSecretRef", "cloudExtras",
				// Kubernetes workload shape (k3s-cloudrun / kubernetes-cloudrun).
				"port", "replicas", "command", "args", "resources", "volumes",
				"readinessProbe", "livenessProbe", "startupProbe", "imagePullPolicy",
				// ServiceAccount + RBAC rules SC creates for the workload.
				"serviceAccount",
				// GCP cloudrun template block (maxInstances, env, roles,
				// schedules, ...); see the defaults above.
				"cloudrun",
				// Compute shape — operator wins over the defaults above.
				"maxMemory", "timeout",
				// Component-specific top-level keys.
				"storage", "metadata", "operatorPassword", "readers",
				// Which consumer environments may register as tenants.
				// Empty/absent allows all — the pre-filter behaviour.
				"tenantEnvironments",
				// The `op: "scheduler"` token the EventBridge rule
				// presents on the tick. Scoped to that one route, so the
				// credential in the rule's input can only fire a sweep.
				"schedulerToken",
				// The bearer the one-off S3 → go-embedb migration
				// endpoint demands. Bound through ComponentSecretEnvMap
				// below rather than written into `env`, so the token
				// that can rewrite the whole datastore lands in a
				// per-function SecretsManager entry instead of the
				// Lambda's environment. Set for the cutover, removed
				// afterwards — absent, the service never mounts the
				// route.
				"migrationToken",
				// Verifies operator/scheduler tokens instead of signingKey,
				// which every consumer holds. Provision-only.
				"operatorSigningKey",
				// Also accept master-signed tenant tokens. Provision-only.
				"acceptLegacyTenantKey",
				// Grandfather for the aws-lambda template's
				// per-Component resource naming (sc-plugin-aws#28): keeps
				// a Component deployed BEFORE that scoping on its
				// un-scoped names, because switching over is a pure
				// rename and Pulumi matches by name — so the plan would
				// create new resources and DELETE the live ones.
				//
				// This component has never deployed un-scoped, so it
				// will never need the flag. It is on the allowlist so an
				// operator who hits the same situation on a FUTURE
				// template-naming change has the same escape, and so the
				// key means the same thing on every Component rather
				// than being refused here and accepted next door. Here
				// only because SC core dual-uses this list as
				// allowed-top-level-keys; the key is read by the
				// template plugin, not by this one.
				"legacyResourceNames",
				// Optional short-lived kubectl tunnel for ClusterIP-only registration.
				"registrationKubeconfig",
				// Deregister a consumer when its stack is destroyed
				// (default true). Read at PreDestroy, so not provision-only.
				"deregisterOnDestroy",
			}},
		},

		// Generic secret-env wire: tells the template plugin which env
		// var to bind each `${secret:...}` config field to on the
		// dispatched service. The template plugin binds these to
		// per-function SecretsManager secrets rather than plain env, so
		// plaintext never lands in a Lambda's environment — and the
		// service resolves the ARN at startup (secret_resolver.go).
		ComponentSecretEnvMap: map[string]*scpluginv1.StringMap{
			observatoryApi.ResourceType: {Entries: map[string]string{
				"signingKey":         "SERVICE_JWT_SECRET",
				"operatorPassword":   "OBSERVATORY_OPERATOR_PASSWORD",
				"migrationToken":     "ADMIN_MIGRATION_TOKEN",
				"operatorSigningKey": "SERVICE_OPERATOR_JWT_SECRET",
			}},
		},

		// Read only by PreProvision and the dispatched service, never by
		// ComputeProcess: core strips them from a consumer's view, so a
		// consumer's secret scope need not hold them.
		ComponentProvisionOnlyFields: map[string]*scpluginv1.StringList{
			observatoryApi.ResourceType: {Values: provisionOnlyFields},
		},
	}, nil
}

// PreProvision lands derived values as tpl extensions.
//
// Everything computed here is deterministic from the operator's config
// — no AWS calls — so it cannot fail for environmental reasons and
// needs no error swallowing. That is a deliberate contrast with the
// backup component, whose PreProvision does a default-VPC lookup and
// has to tolerate that lookup failing.
func (p *observatoryPlugin) PreProvision(stdctx context.Context, req *scpluginv1.PreProvisionRequest) (resp *scpluginv1.PreProvisionResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	resName := req.GetResourceName()
	env := req.GetHeader().GetEnvironment()
	p.progress.Info("pre-provision", fmt.Sprintf("observatory component %q (env %q)", resName, env))

	var raw map[string]any
	if b := req.GetComponentRaw(); len(b) > 0 {
		if jerr := json.Unmarshal(b, &raw); jerr != nil {
			return nil, fmt.Errorf("decode ComponentRaw: %w", jerr)
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}

	tpl := map[string]string{
		"self-url":       observatory.SelfURLFromConfig(raw),
		"storage-bucket": storageBucket(raw, resName, env),
		"storage-region": storageRegion(raw),
		// The credential the deploy template's timer presents on the
		// healthcheck tick. Landed as a tpl extension rather than named
		// as a secret inside ComponentDefaults, because those defaults
		// ship to every operator and must not assume one stack's secret
		// names.
		"scheduler-token":          schedulerToken(raw),
		"accept-legacy-tenant-key": acceptLegacyTenantKey(raw),
	}

	return runtime.RunPreProvision(
		stdctx, rctx,
		api.Stack{Name: req.GetHeader().GetStackName()},
		api.ResourceInput{Descriptor: &api.ResourceDescriptor{
			Type: req.GetResourceType(),
			Name: resName,
		}},
		pApi.ProvisionParams{},
		func(_ *sdk.Context, _ api.Stack, _ api.ResourceInput, collector pApi.ComputeContextCollector, _ pApi.ProvisionParams) error {
			collector.AddResourceTplExtension(resName, tpl)
			p.progress.Info("pre-provision", fmt.Sprintf(
				"observatory %q derived: self-url=%q bucket=%q region=%q",
				resName, tpl["self-url"], tpl["storage-bucket"], tpl["storage-region"],
			))
			return nil
		},
	)
}

// storageBucket resolves the operator's `storage:` declaration — a
// REFERENCE to another SC resource — to the physical bucket the
// deployed service uses. See observatory.BucketForStorageRef for the
// accepted shapes and why the resolution is a convention rather than a
// lookup.
func storageBucket(raw map[string]any, resName, env string) string {
	return observatory.BucketForStorageRef(raw, resName, env)
}

// schedulerToken is the operator-declared credential the deploy
// template's timer presents on the healthcheck tick.
//
// Returns "" when unset, and the schedule then carries an empty bearer
// and the tick 401s. That is deliberately LOUD rather than silently
// skipping the schedule: a dashboard whose health never updates looks
// identical to a healthy fleet, which is the failure this whole slice
// exists to remove. A 401 every five minutes in the service's own log
// is a thing an operator can find.
func schedulerToken(raw map[string]any) string {
	if v, ok := raw["schedulerToken"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// acceptLegacyTenantKey is "true" unless the operator set acceptLegacyTenantKey: false.
func acceptLegacyTenantKey(raw map[string]any) string {
	switch v := raw["acceptLegacyTenantKey"].(type) {
	case bool:
		return strconv.FormatBool(v)
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return strconv.FormatBool(b)
		}
	}
	return "true"
}

// storageRegion defaults to eu-central-1, matching the fleet's primary.
// An operator in another region sets `storage.region` once.
func storageRegion(raw map[string]any) string {
	if st, ok := raw["storage"].(map[string]any); ok {
		if r, ok := st["region"].(string); ok && r != "" {
			return r
		}
	}
	return "eu-central-1"
}

// Provision is a near-no-op by design: Path A dispatches the
// operator-chosen compute template before this runs, so the service is
// already deployed. Kept so the RPC is answered rather than erroring,
// and so the deploy log records that the component was seen.
func (p *observatoryPlugin) Provision(stdctx context.Context, req *scpluginv1.ProvisionRequest) (resp *scpluginv1.ProvisionResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	if u, ok := observatory.DeployedServiceURL(req.GetDependencyOutputsJson()); ok {
		rctx.Pulumi.Export(observatory.ServiceURLExport(req.GetResourceName()), sdk.String(u))
		p.progress.Info("provision", fmt.Sprintf("observatory component %q: service URL %s", req.GetResourceName(), u))
	} else {
		p.progress.Warn("provision", fmt.Sprintf("observatory component %q: no dispatched service URL; consumers need ingress.hostname", req.GetResourceName()))
	}
	outputs, herr := runtime.HarvestExports(stdctx, rctx.Pulumi)
	if herr != nil {
		return nil, fmt.Errorf("harvest provision exports: %w", herr)
	}
	return &scpluginv1.ProvisionResponse{Outputs: outputs}, nil
}

// ComputeProcess fires once per consumer that lists this component in
// `uses:`, and push-registers that deploy.
func (p *observatoryPlugin) ComputeProcess(stdctx context.Context, req *scpluginv1.ComputeProcessRequest) (resp *scpluginv1.ComputeProcessResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	p.progress.Info("compute-process", fmt.Sprintf("resource=%q type=%q consumer=%q",
		req.GetResourceName(), req.GetResourceType(), req.GetHeader().GetStackName()))

	parent, err := runtime.ParentInfoFromRequest(req)
	if err != nil {
		return nil, fmt.Errorf("parent decode: %w", err)
	}
	deps, err := runtime.DependencyOutputsFromComputeProcessRequest(req)
	if err != nil {
		return nil, fmt.Errorf("deps decode: %w", err)
	}
	componentRaw, err := runtime.ComponentRawFromComputeProcessRequest(req)
	if err != nil {
		return nil, fmt.Errorf("component_raw decode: %w", err)
	}
	if componentRaw == nil {
		componentRaw = map[string]any{}
	}
	input := runtime.ResourceInputForComputeProcess(req, parent, componentRaw)

	// Environment gate — BEFORE any work, and before anything is sent.
	//
	// An SC parent stack can be cloned into short-lived isolated stacks
	// (the Forge fleet spins one per agent-workflow run). Those blocks
	// inherit the base config with a YAML merge key, and a merge key
	// cannot DELETE an inherited entry — so an isolated deploy inherits
	// `uses: [… my-observatory]` with no way to opt out from the YAML
	// side. Left alone the dashboard fills with rows for stacks that
	// were destroyed hours ago, all `health: unknown`, which reads
	// exactly like real services that stopped answering.
	//
	// Skipping is NOT silent: the deploy log says which environment was
	// refused and what the allowlist is, so an operator who adds a real
	// environment and forgets to list it finds out from the deploy that
	// should have registered it, rather than from an empty dashboard
	// weeks later.
	consumerEnv := consumerEnvironment(req, parent)
	if allowed := observatory.TenantEnvironmentsFromConfig(componentRaw); !observatory.EnvMayRegister(allowed, consumerEnv) {
		p.progress.Info("compute-process", fmt.Sprintf(
			"skipping tenant registration for %q: environment %q is not in tenantEnvironments %v",
			req.GetHeader().GetStackName(), consumerEnv, allowed,
		))
		return &scpluginv1.ComputeProcessResponse{}, nil
	}

	// The consuming stack's own client descriptor (api#639). Raw/map
	// form, not typed: this is FORWARDED to the service rather than
	// interpreted, and round-tripping through a typed struct would
	// silently drop any field this plugin's pinned api version does not
	// know about yet.
	//
	// A decode failure is logged and ignored rather than failing the
	// consumer's deploy — the dashboard losing one field of context is
	// not worth blocking a release over.
	clientCfg, cErr := runtime.ClientDescriptorRawFromComputeProcessRequest(req)
	if cErr != nil {
		p.progress.Warn("compute-process", "client descriptor decode: "+cErr.Error()+" — registering without the consumer's config")
		clientCfg = nil
	}

	processor := observatory.NewProcessor(p.processorConfig(req, clientCfg))

	// WithIncomingEnvVars seeds the collector from the shared compute
	// context, so this processor sees env emitted by PRECEDING `uses:`
	// entries — which is where VERSION, GITHUB_SHA and any published
	// telemetry handles come from. Hence the documented requirement
	// that `my-observatory` be listed LAST.
	resp, _, err = runtime.RunComputeProcess(
		stdctx, rctx,
		api.Stack{Name: req.GetHeader().GetStackName()}, input,
		pApi.ProvisionParams{Log: logger.New(), ParentStack: parent, ResourceOutputs: deps},
		processor.Process,
		runtime.WithIncomingEnvVars(req),
	)
	return resp, err
}

func (p *observatoryPlugin) processorConfig(req *scpluginv1.ComputeProcessRequest, clientCfg map[string]any) observatory.ProcessorConfig {
	return observatory.ProcessorConfig{
		Progress:     p.progress,
		ClientConfig: clientCfg,
		// Deploy identity off the bus header (api#640): the version the
		// CI action computed, the full commit SHA, and the repository.
		// Zero value against an older core, which is the pre-#640
		// behaviour — version then comes from the health probe.
		DeployIdentity: runtime.DeployIdentityFromHeader(req.GetHeader()),
		TemplateType:   strings.TrimSpace(req.GetTemplateType()),
		Project:        req.GetHeader().GetProjectName(),
		ResolveSecret:  observatory.NewSecretResolver(req.GetHeader()),
	}
}

// PreDestroy fires for the component's own resource and, because SC core
// calls every loaded plugin's PreDestroy on a child destroy too, for each
// consumer stack being destroyed. On a consumer destroy it deregisters the
// consumer (DELETE /api/v1/services/{stack}) unless the observatory sets
// deregisterOnDestroy: false; see observatory.DeregisterUsed. Never fails
// the destroy.
func (p *observatoryPlugin) PreDestroy(ctx context.Context, req *scpluginv1.PreDestroyRequest) (*scpluginv1.PreDestroyResponse, error) {
	p.progress.Info("pre-destroy", fmt.Sprintf("observatory pre-destroy (type %q, stack %q, used %d)",
		req.GetResourceType(), req.GetHeader().GetStackName(), len(req.GetUsedResources())))
	observatory.DeregisterUsed(ctx, p.progress, req)
	return &scpluginv1.PreDestroyResponse{}, nil
}

// LogStream drains the progress Publisher onto the gRPC stream. SC core
// opens one of these per plugin after Schema() returns; without it the
// Info/Warn lines this plugin emits never reach the deploy log, which
// would make a failed registration invisible.
func (p *observatoryPlugin) LogStream(_ *scpluginv1.LogStreamRequest, stream scpluginv1.SCCloudPlugin_LogStreamServer) error {
	ctx := stream.Context()
	for {
		batch, ok := p.progress.Drain()
		if !ok {
			return nil
		}
		for _, ev := range batch {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// Keeps the api package referenced even if a future edit drops its
// only other use, mirroring sc-component-backup.
var _ = api.Credentials{}

func main() {
	impl := &observatoryPlugin{progress: scPlugin.NewPublisher(0)}
	scPlugin.Serve(scPlugin.ServerConfig{
		Impl: impl,
		Logger: hclog.New(&hclog.LoggerOptions{
			Name:   "sc-component-observatory",
			Level:  hclog.Warn,
			Output: os.Stderr,
		}),
	})
}

// consumerEnvironment resolves the environment the CONSUMER is being
// deployed to.
//
// The header is authoritative. ParentInfo.StackEnv is the fallback for
// a dispatch shape that leaves the header's env empty, and the stack
// name's `--<env>` suffix is the last resort — it is what the service
// itself derives for display, so a value found there is at least
// consistent with what an operator sees.
func consumerEnvironment(req *scpluginv1.ComputeProcessRequest, parent *pApi.ParentInfo) string {
	if e := strings.TrimSpace(req.GetHeader().GetEnvironment()); e != "" {
		return e
	}
	if parent != nil {
		if e := strings.TrimSpace(parent.StackEnv); e != "" {
			return e
		}
	}
	if stack := req.GetHeader().GetStackName(); stack != "" {
		if i := strings.LastIndex(stack, "--"); i >= 0 && i+2 < len(stack) {
			return stack[i+2:]
		}
	}
	return ""
}
