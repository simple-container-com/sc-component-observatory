// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const deregKey = "0123456789abcdef0123456789abcdef-dereg"

type deregCall struct {
	method, path, op, tenant, project string
	hasProject                        bool
	ttl                               time.Duration
}

// deregServer records each request and verifies its token with deregKey.
func deregServer(t *testing.T, status int, delay time.Duration) (*httptest.Server, func() []deregCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []deregCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := jwt.MapClaims{}
		_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), claims,
			func(*jwt.Token) (any, error) { return []byte(deregKey), nil }, jwt.WithValidMethods([]string{"HS256"}))
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		op, _ := claims["op"].(string)
		tenant, _ := claims["tenant"].(string)
		project, hasProject := claims["project"].(string)
		exp, _ := claims["exp"].(float64)
		iat, _ := claims["iat"].(float64)
		mu.Lock()
		calls = append(calls, deregCall{r.Method, r.URL.Path, op, tenant, project, hasProject, time.Duration(exp-iat) * time.Second})
		mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []deregCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]deregCall(nil), calls...)
	}
}

func outputJSON(s string) []byte {
	b, _ := json.Marshal(map[string]any{"Value": s, "Secret": false})
	return b
}

func usedResource(name, serviceURL string, raw map[string]any) *scpluginv1.PreDestroyUsedResource {
	if raw == nil {
		raw = map[string]any{}
	}
	if _, ok := raw["signingKey"]; !ok {
		raw["signingKey"] = deregKey
	}
	b, _ := json.Marshal(raw)
	return &scpluginv1.PreDestroyUsedResource{
		ResourceName:  name,
		ResourceType:  "sc-observatory",
		ComponentRaw:  b,
		ParentOutputs: map[string][]byte{ServiceURLExport(name): outputJSON(serviceURL)},
	}
}

func destroyReq(dryRun bool, used ...*scpluginv1.PreDestroyUsedResource) *scpluginv1.PreDestroyRequest {
	return &scpluginv1.PreDestroyRequest{
		Header:        &scpluginv1.RequestHeader{StackName: "app--prod", ProjectName: "app", Environment: "prod", DryRun: dryRun},
		UsedResources: used,
	}
}

// drain returns the log lines at severity sev.
func drain(pub *scPlugin.Publisher, sev scpluginv1.LogSeverity) []string {
	pub.Close()
	var out []string
	for {
		batch, ok := pub.Drain()
		if !ok {
			return out
		}
		for _, ev := range batch {
			if ev.GetSeverity() == sev {
				out = append(out, ev.GetMessage())
			}
		}
	}
}

func preDestroy(ctx context.Context, pub *scPlugin.Publisher, req *scpluginv1.PreDestroyRequest) error {
	DeregisterUsed(ctx, pub, req)
	return nil
}

func TestPreDestroy_DeregistersConsumerWithTokenForThatStackOnly(t *testing.T) {
	srv, calls := deregServer(t, http.StatusOK, 0)
	pub := scPlugin.NewPublisher(0)
	if err := preDestroy(t.Context(), pub, destroyReq(false, usedResource("my-comp", srv.URL, nil))); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if len(got) != 1 {
		t.Fatalf("calls = %+v, want one DELETE", got)
	}
	c := got[0]
	if c.method != http.MethodDelete || c.path != "/api/v1/services/app--prod" {
		t.Errorf("request = %s %s, want DELETE /api/v1/services/app--prod", c.method, c.path)
	}
	if c.op != "deregister" || c.tenant != "app--prod" || c.project != "app" {
		t.Errorf("token op=%q tenant=%q project=%q, want deregister for app--prod in project app", c.op, c.tenant, c.project)
	}
	if c.ttl <= 0 || c.ttl > time.Minute {
		t.Errorf("token lifetime = %s, want short (<= 1m)", c.ttl)
	}
	if w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}

func TestPreDestroy_DeregisterOnDestroyFalseSkips(t *testing.T) {
	srv, calls := deregServer(t, http.StatusOK, 0)
	for _, v := range []any{false, "false"} {
		if err := preDestroy(t.Context(), scPlugin.NewPublisher(0), destroyReq(false, usedResource("my-comp", srv.URL, map[string]any{"deregisterOnDestroy": v}))); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("deregisterOnDestroy=false must not call the service, got %+v", got)
	}
}

func TestPreDestroy_DryRunSkips(t *testing.T) {
	srv, calls := deregServer(t, http.StatusOK, 0)
	if err := preDestroy(t.Context(), scPlugin.NewPublisher(0), destroyReq(true, usedResource("my-comp", srv.URL, nil))); err != nil {
		t.Fatal(err)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("dry run must not call the service, got %+v", got)
	}
}

func TestPreDestroy_NotFoundIsSuccess(t *testing.T) {
	srv, calls := deregServer(t, http.StatusNotFound, 0)
	pub := scPlugin.NewPublisher(0)
	if err := preDestroy(t.Context(), pub, destroyReq(false, usedResource("my-comp", srv.URL, nil))); err != nil {
		t.Fatal(err)
	}
	if len(calls()) != 1 {
		t.Fatal("want one DELETE")
	}
	if w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN); len(w) != 0 {
		t.Errorf("404 means already gone and must not warn, got %v", w)
	}
}

func TestPreDestroy_ServiceFailureOnlyWarns(t *testing.T) {
	saved := deregisterClient
	deregisterClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { deregisterClient = saved })

	down, _ := deregServer(t, http.StatusServiceUnavailable, 0)
	slow, _ := deregServer(t, http.StatusOK, 500*time.Millisecond)
	pub := scPlugin.NewPublisher(0)
	err := preDestroy(t.Context(), pub, destroyReq(false,
		usedResource("down", down.URL, nil),
		usedResource("slow", slow.URL, nil),
	))
	if err != nil {
		t.Fatalf("a service failure must never fail the destroy, got %v", err)
	}
	w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN)
	if len(w) != 2 || !strings.Contains(w[0], "503") || !strings.Contains(w[1], "Timeout") {
		t.Errorf("want a 503 warning and a timeout warning, got %v", w)
	}
}

// An older core sends no project_name: the token then carries no project
// claim, which the service still accepts under acceptLegacyTenantKey.
func TestPreDestroy_NoProjectNameOmitsProjectClaim(t *testing.T) {
	srv, calls := deregServer(t, http.StatusOK, 0)
	req := destroyReq(false, usedResource("my-comp", srv.URL, nil))
	req.Header.ProjectName = ""
	if err := preDestroy(t.Context(), scPlugin.NewPublisher(0), req); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if len(got) != 1 {
		t.Fatalf("calls = %+v, want one DELETE", got)
	}
	if got[0].hasProject {
		t.Errorf("token carries project=%q without a project_name on the header, want no project claim", got[0].project)
	}
}

// TestHelperKubectl is the fake `kubectl port-forward`: it forwards the local
// port in its last argument to $FAKE_KUBECTL_TARGET until it is killed.
func TestHelperKubectl(t *testing.T) {
	target := os.Getenv("FAKE_KUBECTL_TARGET")
	if target == "" {
		t.Skip("helper process")
	}
	ports := strings.Split(os.Args[len(os.Args)-1], ":")
	ln, err := net.Listen("tcp", "127.0.0.1:"+ports[0])
	if err != nil {
		os.Exit(1)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func() {
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				return
			}
			go func() { _, _ = io.Copy(up, c); up.Close() }()
			_, _ = io.Copy(c, up)
			c.Close()
		}()
	}
}

// A consumer destroy runs on the SC host, which cannot resolve the component's
// cluster-local URL; with registrationKubeconfig set the DELETE must go
// through the same tunnel ComputeProcess used to register.
func TestPreDestroy_DeregistersThroughRegistrationTunnel(t *testing.T) {
	srv, calls := deregServer(t, http.StatusOK, 0)
	bin := t.TempDir() + "/kubectl"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec " + self + " -test.run=TestHelperKubectl -- \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_KUBECTL_TARGET", strings.TrimPrefix(srv.URL, "http://"))

	u := usedResource("my-comp", "http://my-comp.ns.svc.cluster.local:8080", map[string]any{
		registrationKubeconfigField: "apiVersion: v1",
	})
	pub := scPlugin.NewPublisher(0)
	if err := preDestroy(t.Context(), pub, destroyReq(false, u)); err != nil {
		t.Fatal(err)
	}
	if got := calls(); len(got) != 1 || got[0].path != "/api/v1/services/app--prod" {
		t.Fatalf("calls = %+v, want one DELETE through the tunnel", got)
	}
	if w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}
