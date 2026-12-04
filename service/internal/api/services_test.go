// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

const testKey = "a-fake-signing-key-that-is-at-least-32-bytes-long"

var now0 = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func mux(cfg *ServicesConfig) *http.ServeMux {
	m := http.NewServeMux()
	auth := JWTMiddleware([]byte(testKey))
	m.Handle("GET /api/v1/services", auth(http.HandlerFunc(cfg.List)))
	m.Handle("GET /api/v1/services/{stack}", auth(http.HandlerFunc(cfg.Get)))
	m.Handle("GET /api/v1/services/{stack}/deploys", auth(http.HandlerFunc(cfg.Deploys)))
	m.Handle("DELETE /api/v1/services/{stack}", auth(http.HandlerFunc(cfg.Delete)))
	m.Handle("POST /api/v1/services/register", auth(http.HandlerFunc(cfg.Register)))
	return m
}

// jwtFor mints a token for the tests.
//
// The timestamps come from real wall-clock, NOT the frozen now0 the
// service clock uses: jwt.ParseWithClaims validates exp/nbf against
// time.Now() and cannot be injected, so a token stamped with a fixed
// past date is simply expired and every request 401s.
func jwtFor(t *testing.T, op, tenant string) string {
	t.Helper()
	real := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"op": op, "tenant": tenant,
		"iat": real.Unix(), "exp": real.Add(time.Hour).Unix(), "nbf": real.Add(-time.Minute).Unix(),
	})
	s, err := tok.SignedString([]byte(testKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func do(t *testing.T, m *http.ServeMux, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	m.ServeHTTP(rr, req)
	return rr
}

func newCfg() (*ServicesConfig, *registry.InMemoryStore) {
	store := registry.NewInMemoryStore()
	return &ServicesConfig{Registry: store, Now: func() time.Time { return now0 }}, store
}

func registerBody(stack, version string, withSources bool) map[string]any {
	b := map[string]any{
		"stack": stack, "cloud": "aws", "template": "lambda",
		"version": version, "commit": "4603823b722bea46fc758b89ba775e1857fc94d9",
		"endpoint_url": "https://" + stack + ".example.com",
	}
	if withSources {
		b["sources"] = []map[string]any{{
			"kind": "cloudwatch-logs", "ref": "/aws/lambda/" + stack,
			"region": "eu-central-1", "dims": map[string]string{"FunctionName": stack},
		}}
	}
	return b
}

// TestRegister_HappyPath — a push-register lands a complete row.
func TestRegister_HappyPath(t *testing.T) {
	cfg, store := newCfg()
	rr := do(t, mux(cfg), "POST", "/api/v1/services/register",
		jwtFor(t, "register", "forge-notifier--staging"),
		registerBody("forge-notifier--staging", "2026.11.18-abc1234", true))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	rec, found, _ := store.Get(context.Background(), "forge-notifier--staging")
	if !found {
		t.Fatal("not persisted")
	}
	if rec.Service != "forge-notifier" || rec.Env != "staging" {
		t.Errorf("split wrong: %q / %q", rec.Service, rec.Env)
	}
	if rec.Version != "2026.11.18-abc1234" || len(rec.Sources) != 1 {
		t.Errorf("record wrong: %+v", rec)
	}
}

// TestRegister_RejectsCrossTenantToken — a consumer must not be able to
// register under another consumer's stack name with its own token.
func TestRegister_RejectsCrossTenantToken(t *testing.T) {
	cfg, _ := newCfg()
	rr := do(t, mux(cfg), "POST", "/api/v1/services/register",
		jwtFor(t, "register", "attacker--staging"),
		registerBody("victim--staging", "v1", true))
	if rr.Code != http.StatusForbidden {
		t.Errorf("want 403, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestRegister_RejectsWrongOp — an operator session token must not be
// usable to register a service.
func TestRegister_RejectsWrongOp(t *testing.T) {
	cfg, _ := newCfg()
	rr := do(t, mux(cfg), "POST", "/api/v1/services/register",
		jwtFor(t, "operator", "svc--staging"),
		registerBody("svc--staging", "v1", true))
	if rr.Code != http.StatusForbidden {
		t.Errorf("want 403, got %d", rr.Code)
	}
}

// TestRegister_NoCredential_401
func TestRegister_NoCredential_401(t *testing.T) {
	cfg, _ := newCfg()
	rr := do(t, mux(cfg), "POST", "/api/v1/services/register", "",
		registerBody("svc--staging", "v1", true))
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("want 401, got %d", rr.Code)
	}
}

// TestRegister_EmptySourcesDoesNotWipe — the API-level guard for the
// sc-component-backup incident: a re-register that observed no
// telemetry must not erase known-good handles.
func TestRegister_EmptySourcesDoesNotWipe(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	tok := jwtFor(t, "register", "svc--staging")

	if rr := do(t, m, "POST", "/api/v1/services/register", tok,
		registerBody("svc--staging", "v1", true)); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d", rr.Code)
	}
	if rr := do(t, m, "POST", "/api/v1/services/register", tok,
		registerBody("svc--staging", "v2", false)); rr.Code != http.StatusOK {
		t.Fatalf("second: %d", rr.Code)
	}

	rec, _, _ := store.Get(context.Background(), "svc--staging")
	if len(rec.Sources) != 1 {
		t.Errorf("sources wiped by a discovery miss: %d", len(rec.Sources))
	}
	if rec.Version != "v2" {
		t.Errorf("version should still advance: %q", rec.Version)
	}
}

// TestList_ShapeIsSpreadSafe — every array the UI touches must be
// present and non-null. The first SC Component crashed its SPA on one
// absent array field (`[...undefined]` → "e is not iterable"), so this
// asserts the JSON directly rather than trusting the Go zero value.
func TestList_ShapeIsSpreadSafe(t *testing.T) {
	cfg, _ := newCfg()
	m := mux(cfg)
	// A service with NO sources — the dangerous case.
	//
	// The template has to be one with no derivable naming convention:
	// the list handler re-derives handles for a `lambda`
	// (registry.WithDerivedSources), so a lambda with no stored sources
	// is no longer source-less by the time it reaches the wire.
	bare := registerBody("bare--staging", "v1", false)
	bare["template"] = "yc-container"
	if rr := do(t, m, "POST", "/api/v1/services/register",
		jwtFor(t, "register", "bare--staging"), bare); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d", rr.Code)
	}

	rr := do(t, m, "GET", "/api/v1/services", jwtFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	var resp struct {
		Count    int `json:"count"`
		Services []struct {
			Sources        *[]sourceJSON `json:"sources"`
			TelemetryReady bool          `json:"telemetry_ready"`
			ShortCommit    string        `json:"short_commit"`
		} `json:"services"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Count != 1 {
		t.Fatalf("want 1 service, got %d", resp.Count)
	}
	s := resp.Services[0]
	if s.Sources == nil {
		t.Error("sources must serialise as [] not null — a null crashes a JS spread")
	}
	if s.TelemetryReady {
		t.Error("a service with no sources must report telemetry_ready=false")
	}
	if s.ShortCommit != "4603823" {
		t.Errorf("short_commit computed server-side: got %q", s.ShortCommit)
	}
}

// TestGet_IncludesDeployTimeline
func TestGet_IncludesDeployTimeline(t *testing.T) {
	cfg, _ := newCfg()
	m := mux(cfg)
	tok := jwtFor(t, "register", "svc--staging")
	for _, v := range []string{"v1", "v2"} {
		if rr := do(t, m, "POST", "/api/v1/services/register", tok,
			registerBody("svc--staging", v, true)); rr.Code != http.StatusOK {
			t.Fatalf("seed %s: %d", v, rr.Code)
		}
	}

	rr := do(t, m, "GET", "/api/v1/services/svc--staging", jwtFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Service serviceJSON            `json:"service"`
		Deploys []registry.DeployEvent `json:"deploys"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Service.Version != "v2" {
		t.Errorf("current version: %q", resp.Service.Version)
	}
	if len(resp.Deploys) != 2 {
		t.Fatalf("want 2 deploy events, got %d", len(resp.Deploys))
	}
	if resp.Deploys[0].Version != "v2" || resp.Deploys[0].PreviousVersion != "v1" {
		t.Errorf("timeline newest-first with transition: %+v", resp.Deploys[0])
	}
}

func TestGet_Unknown_404(t *testing.T) {
	cfg, _ := newCfg()
	rr := do(t, mux(cfg), "GET", "/api/v1/services/nope--staging", jwtFor(t, "operator", ""), nil)
	if rr.Code != http.StatusNotFound {
		t.Errorf("want 404, got %d", rr.Code)
	}
}

// TestDelete_HappyPathAndTypo — removal works, and a typo is a visible
// 404 rather than a silent success.
func TestDelete_HappyPathAndTypo(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	if rr := do(t, m, "POST", "/api/v1/services/register",
		jwtFor(t, "register", "gone--staging"),
		registerBody("gone--staging", "v1", true)); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d", rr.Code)
	}

	if rr := do(t, m, "DELETE", "/api/v1/services/gone--staging",
		jwtFor(t, "operator", ""), nil); rr.Code != http.StatusOK {
		t.Fatalf("delete: %d", rr.Code)
	}
	if _, found, _ := store.Get(context.Background(), "gone--staging"); found {
		t.Error("record survived delete")
	}
	if rr := do(t, m, "DELETE", "/api/v1/services/typo--staging",
		jwtFor(t, "operator", ""), nil); rr.Code != http.StatusNotFound {
		t.Errorf("typo should 404, got %d", rr.Code)
	}
}

// TestErrorsAreJSON — every error path must be parseable JSON. The
// first SC Component served HTML 404s to a JSON-expecting SPA and the
// resulting crash was unreadable.
func TestErrorsAreJSON(t *testing.T) {
	cfg, _ := newCfg()
	m := mux(cfg)
	for _, tc := range []struct{ method, path, token string }{
		{"GET", "/api/v1/services", ""},                                      // 401
		{"GET", "/api/v1/services/nope--staging", jwtFor(t, "operator", "")}, // 404
	} {
		rr := do(t, m, tc.method, tc.path, tc.token, nil)
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Errorf("%s %s (status %d) body is not JSON: %q", tc.method, tc.path, rr.Code, rr.Body.String())
			continue
		}
		if _, ok := body["error"]; !ok {
			t.Errorf("%s %s: error body missing 'error' key: %v", tc.method, tc.path, body)
		}
	}
}

// TestRegisterRequest_CoversEveryRecordField is the guard for a whole
// CLASS of silent data loss, not just the one instance that prompted it.
//
// Registration decodes into `registerRequest` and then copies field by
// field into registry.ServiceRecord. Adding a field to the record and to
// the plugin that sends it is NOT enough — if the DTO lacks it, the JSON
// key is dropped at the door and everything downstream compiles, runs,
// and shows a blank.
//
// Live-caught 2026-11-19: `repository` was added to the plugin's wire
// type, the ServiceRecord, the merge rules, the API output and the SPA,
// and still arrived empty, because `registerRequest` never learned the
// field. Nothing failed; the dashboard just had no repository.
//
// This compares the two structs by JSON tag and fails on any record
// field a consumer can legitimately report that the DTO cannot receive.
func TestRegisterRequest_CoversEveryRecordField(t *testing.T) {
	// Fields the record owns and a consumer must NOT be able to set:
	// observed by the service itself, or derived.
	serviceOwned := map[string]bool{
		"first_seen_at": true, // observed, never self-reported
		"last_seen_at":  true,
		"deployed_at":   true, // observed at ComputeProcess time
		"sources":       true, // handled separately (nested shape)
		"stale":         true, // derived at render time
		// Derived from the stack name by SplitStack on every Register,
		// so accepting them from a consumer would let a caller claim a
		// service/env that disagrees with the stack its JWT is scoped to.
		"service": true,
		"env":     true,
		// Set only by the service on a consumer's deregistration, and
		// cleared by every registration.
		"soft_deleted":    true,
		"deregistered_at": true,
		// The tenant-to-project binding comes from the verified token.
		"project": true,
	}

	dtoTags := jsonTags(reflect.TypeOf(registerRequest{}))
	// Sorted so a failure lists fields deterministically rather than in
	// Go's randomised map order.
	recordTags := make([]string, 0)
	for tag := range jsonTags(reflect.TypeOf(registry.ServiceRecord{})) {
		recordTags = append(recordTags, tag)
	}
	sort.Strings(recordTags)

	for _, tag := range recordTags {
		if serviceOwned[tag] || dtoTags[tag] {
			continue
		}
		t.Errorf("registry.ServiceRecord has %q but registerRequest cannot receive it — "+
			"a consumer reporting that field would be silently dropped at the door", tag)
	}
}

// jsonTags returns the set of json tag names on a struct, ignoring
// options like ",omitempty" and skipping fields tagged "-".
func jsonTags(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		if comma := strings.Index(tag, ","); comma >= 0 {
			tag = tag[:comma]
		}
		if tag != "" {
			out[tag] = true
		}
	}
	return out
}

func TestDelete_ConsumerMayDeregisterOnlyItself(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	for _, s := range []string{"mine--staging", "other--staging"} {
		if rr := do(t, m, "POST", "/api/v1/services/register", jwtFor(t, "register", s), registerBody(s, "v1", true)); rr.Code != http.StatusOK {
			t.Fatalf("seed %s: %d", s, rr.Code)
		}
	}

	if rr := do(t, m, "DELETE", "/api/v1/services/other--staging", "", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated deregister: %d, want 401", rr.Code)
	}
	for _, op := range []string{"register", "deregister", "scheduler"} {
		if rr := do(t, m, "DELETE", "/api/v1/services/other--staging", jwtFor(t, op, "mine--staging"), nil); rr.Code != http.StatusForbidden {
			t.Fatalf("%s token for another stack: %d, want 403", op, rr.Code)
		}
	}
	if rr := do(t, m, "DELETE", "/api/v1/services/other--staging", jwtFor(t, "scheduler", "other--staging"), nil); rr.Code != http.StatusForbidden {
		t.Fatalf("scheduler token: %d, want 403", rr.Code)
	}
	if _, found, _ := store.Get(context.Background(), "other--staging"); !found {
		t.Fatal("a refused deregister removed the record")
	}

	if rr := do(t, m, "DELETE", "/api/v1/services/mine--staging", jwtFor(t, "deregister", "mine--staging"), nil); rr.Code != http.StatusOK {
		t.Fatalf("own deregister: %d", rr.Code)
	}
	if rec, found, _ := store.Get(context.Background(), "mine--staging"); !found || !rec.SoftDeleted {
		t.Fatalf("own deregister must soft-delete, got found=%v rec=%+v", found, rec)
	}
	if rec, _, _ := store.Get(context.Background(), "other--staging"); rec.SoftDeleted {
		t.Fatal("deregistering one stack retired another")
	}
}

// TestDelete_ConsumerDeregisterSoftDeletesAndKeepsHistory — a destroyed
// stack's deploy and health history is what a postmortem needs, so the
// consumer's own deregistration retires the record instead of erasing it.
func TestDelete_ConsumerDeregisterSoftDeletesAndKeepsHistory(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	ctx := context.Background()
	stack := "gone--staging"
	if rr := do(t, m, "POST", "/api/v1/services/register", jwtFor(t, "register", stack), registerBody(stack, "v1", true)); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d", rr.Code)
	}
	if err := store.PutHealth(ctx, registry.HealthResult{Stack: stack, Status: registry.HealthUp, At: now0}); err != nil {
		t.Fatal(err)
	}

	rr := do(t, m, "DELETE", "/api/v1/services/"+stack, jwtFor(t, "deregister", stack), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("deregister: %d %s", rr.Code, rr.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body["deregistered"] != stack || body["deregistered_at"] != now0.Format(time.RFC3339) {
		t.Fatalf("response = %s", rr.Body.String())
	}

	rec, found, _ := store.Get(ctx, stack)
	if !found || !rec.SoftDeleted || !rec.DeregisteredAt.Equal(now0) {
		t.Fatalf("record = found %v %+v, want soft-deleted at %v", found, rec, now0)
	}
	if deploys, _ := store.DeployHistory(ctx, stack, 0); len(deploys) != 1 {
		t.Errorf("deploy history = %d events, want 1 kept", len(deploys))
	}
	if hist, _ := store.HealthHistory(ctx, stack, 0); len(hist) != 1 {
		t.Errorf("health history = %d results, want 1 kept", len(hist))
	}

	list := do(t, m, "GET", "/api/v1/services", jwtFor(t, "operator", ""), nil)
	if !strings.Contains(list.Body.String(), `"soft_deleted":true`) || !strings.Contains(list.Body.String(), `"deregistered_at":"`+now0.Format(time.RFC3339)+`"`) {
		t.Errorf("list must show the retired service with its flags: %s", list.Body.String())
	}

	cfg.Now = func() time.Time { return now0.Add(time.Hour) }
	if rr := do(t, m, "DELETE", "/api/v1/services/"+stack, jwtFor(t, "deregister", stack), nil); rr.Code != http.StatusOK {
		t.Fatalf("second deregister: %d, want idempotent 200", rr.Code)
	}
	if rec, _, _ := store.Get(ctx, stack); !rec.DeregisteredAt.Equal(now0) {
		t.Errorf("a repeated deregister moved deregistered_at to %v", rec.DeregisteredAt)
	}
	if rr := do(t, m, "DELETE", "/api/v1/services/typo--staging", jwtFor(t, "deregister", "typo--staging"), nil); rr.Code != http.StatusNotFound {
		t.Errorf("unknown stack: %d, want 404", rr.Code)
	}
}

// TestDelete_OperatorStillHardDeletes — the operator's DELETE means "be rid
// of it", record and history.
func TestDelete_OperatorStillHardDeletes(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	ctx := context.Background()
	stack := "gone--staging"
	if rr := do(t, m, "POST", "/api/v1/services/register", jwtFor(t, "register", stack), registerBody(stack, "v1", true)); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d", rr.Code)
	}
	if rr := do(t, m, "DELETE", "/api/v1/services/"+stack, jwtFor(t, "operator", ""), nil); rr.Code != http.StatusOK {
		t.Fatalf("operator delete: %d", rr.Code)
	}
	if _, found, _ := store.Get(ctx, stack); found {
		t.Fatal("operator delete left the record")
	}
	if deploys, _ := store.DeployHistory(ctx, stack, 0); len(deploys) != 0 {
		t.Errorf("operator delete left %d deploy events", len(deploys))
	}
}

// TestRegister_RevivesSoftDeleted — a stack deployed again after a destroy
// is live again.
func TestRegister_RevivesSoftDeleted(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	stack := "back--staging"
	for i, step := range []struct{ method, path, op string }{
		{"POST", "/api/v1/services/register", "register"},
		{"DELETE", "/api/v1/services/" + stack, "deregister"},
		{"POST", "/api/v1/services/register", "register"},
	} {
		var body any
		if step.method == "POST" {
			body = registerBody(stack, "v1", true)
		}
		if rr := do(t, m, step.method, step.path, jwtFor(t, step.op, stack), body); rr.Code != http.StatusOK {
			t.Fatalf("step %d: %d", i, rr.Code)
		}
	}
	rec, _, _ := store.Get(context.Background(), stack)
	if rec.SoftDeleted || !rec.DeregisteredAt.IsZero() {
		t.Fatalf("register did not revive: %+v", rec)
	}
}

func TestRegister_TemplateTypeDrivesCloudAndSources(t *testing.T) {
	cfg, store := newCfg()
	m := mux(cfg)
	body := map[string]any{
		"stack": "app--staging", "cloud": "", "version": "v1",
		"template": "gke-ambient", "template_type": "gcp-gke-autopilot",
	}
	rr := do(t, m, "POST", "/api/v1/services/register", jwtFor(t, "register", "app--staging"), body)
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	rec, _, _ := store.Get(context.Background(), "app--staging")
	if rec.TemplateType != "gcp-gke-autopilot" {
		t.Fatalf("template_type not stored: %+v", rec)
	}
	var resp struct {
		Service struct {
			Cloud    string `json:"cloud"`
			Inferred bool   `json:"inferred"`
			Sources  []struct {
				Ref  string            `json:"ref"`
				Dims map[string]string `json:"dims"`
			} `json:"sources"`
		} `json:"service"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Service.Cloud != registry.CloudGCP || !resp.Service.Inferred || len(resp.Service.Sources) != 2 {
		t.Fatalf("service = %+v", resp.Service)
	}
	if s := resp.Service.Sources[0]; s.Ref != registry.GCPResourceK8sContainer || s.Dims["namespace_name"] != "app" {
		t.Errorf("source = %+v", s)
	}

	delete(body, "template_type")
	body["version"] = "v2"
	if rr := do(t, m, "POST", "/api/v1/services/register", jwtFor(t, "register", "app--staging"), body); rr.Code != http.StatusOK {
		t.Fatalf("re-register: %d", rr.Code)
	}
	if rec, _, _ := store.Get(context.Background(), "app--staging"); rec.TemplateType != "gcp-gke-autopilot" {
		t.Errorf("a registration without template_type erased it: %+v", rec)
	}
}
