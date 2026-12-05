// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const masterKey = "a-master-signing-key-that-is-not-the-project-key"

type fakeCore struct {
	scpluginv1.UnimplementedSCCoreServer
	secrets map[string]string
	refs    []string
}

func (f *fakeCore) ResolveSecret(_ context.Context, req *scpluginv1.ResolveSecretRequest) (*scpluginv1.ResolveSecretResponse, error) {
	f.refs = append(f.refs, req.GetSecretRef())
	v, ok := f.secrets[req.GetSecretRef()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such secret")
	}
	return &scpluginv1.ResolveSecretResponse{Value: v}, nil
}

func startCore(t *testing.T, impl scpluginv1.SCCoreServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	scpluginv1.RegisterSCCoreServer(s, impl)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}

func deregWithCore(t *testing.T, addr string) []deregCall {
	t.Helper()
	srv, calls := deregServer(t, http.StatusOK, 0)
	req := destroyReq(false, usedResource("my-comp", srv.URL, map[string]any{"signingKey": masterKey}))
	req.Header.SccoreAddress = addr
	if err := preDestroy(t.Context(), scPlugin.NewPublisher(0), req); err != nil {
		t.Fatal(err)
	}
	return calls()
}

func TestTenantSigningKey_UsesProjectKeyWhenCoreHasIt(t *testing.T) {
	core := &fakeCore{secrets: map[string]string{"my-comp-project-key--app": deregKey}}
	got := deregWithCore(t, startCore(t, core))
	if len(got) != 1 {
		t.Fatalf("calls = %+v, want one DELETE verified with the project key", got)
	}
	if len(core.refs) != 1 || core.refs[0] != "my-comp-project-key--app" {
		t.Errorf("resolved refs = %v, want [my-comp-project-key--app]", core.refs)
	}
}

func TestTenantSigningKey_FallsBackToSigningKey(t *testing.T) {
	for name, impl := range map[string]scpluginv1.SCCoreServer{
		"not found":     &fakeCore{secrets: map[string]string{}},
		"older core":    scpluginv1.UnimplementedSCCoreServer{},
		"other project": &fakeCore{secrets: map[string]string{"my-comp-project-key--other": deregKey}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := deregWithCore(t, startCore(t, impl)); len(got) != 0 {
				t.Errorf("a token the server verified with the project key was minted without it: %+v", got)
			}
		})
	}
}

type noResources struct{}

func (noResources) Call(a sdk.MockCallArgs) (resource.PropertyMap, error) { return a.Args.Copy(), nil }
func (noResources) NewResource(a sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	return a.Name, a.Inputs.Copy(), nil
}

func TestProcess_RegistersWithProjectKey(t *testing.T) {
	const projectKey = "the-project-key-for-app-0123456789abcdef"
	var verified, rejected int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
			func(*jwt.Token) (any, error) { return []byte(projectKey), nil }, jwt.WithValidMethods([]string{"HS256"}))
		if err != nil {
			atomic.AddInt32(&rejected, 1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		atomic.AddInt32(&verified, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	resolve := func(_ context.Context, ref string) (string, bool) {
		if ref == "my-observatory-project-key--app" {
			return projectKey, true
		}
		return "", false
	}
	in := api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{Type: "sc-observatory", Name: "my-observatory", Config: api.Config{Config: map[string]any{
			"signingKey": masterKey,
			"ingress":    map[string]any{"hostname": strings.TrimPrefix(srv.URL, "https://")},
		}}},
		StackParams: &api.StackParams{StackName: "app--staging"},
	}
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "app--staging", "staging")
	p := NewProcessor(ProcessorConfig{HTTPClient: srv.Client(), Project: "app", ResolveSecret: resolve})
	var procErr error
	if err := sdk.RunErr(func(ctx *sdk.Context) error {
		_, procErr = p.Process(ctx, api.Stack{}, in, collector, pApi.ProvisionParams{})
		return nil
	}, sdk.WithMocks("project", "stack", noResources{})); err != nil {
		t.Fatal(err)
	}
	if procErr != nil {
		t.Fatal(procErr)
	}
	if verified != 1 || rejected != 0 {
		t.Errorf("register verified=%d rejected=%d, want one request signed with the project key", verified, rejected)
	}
}

// Core strips signingKey from a consumer's view (provision-only): the project
// key signs, and a project without one fails naming the secret to seal.
func TestProcess_ConsumerWithoutSigningKey(t *testing.T) {
	const projectKey = "the-project-key-for-app-0123456789abcdef"
	var verified int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
			func(*jwt.Token) (any, error) { return []byte(projectKey), nil }, jwt.WithValidMethods([]string{"HS256"})); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		atomic.AddInt32(&verified, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	resolve := func(_ context.Context, ref string) (string, bool) {
		if ref == "my-observatory-project-key--app" {
			return projectKey, true
		}
		return "", false
	}
	run := func(project string) error {
		in := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{Type: "sc-observatory", Name: "my-observatory", Config: api.Config{Config: map[string]any{
				"ingress": map[string]any{"hostname": strings.TrimPrefix(srv.URL, "https://")},
			}}},
			StackParams: &api.StackParams{StackName: "app--staging"},
		}
		collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "app--staging", "staging")
		p := NewProcessor(ProcessorConfig{HTTPClient: srv.Client(), Project: project, ResolveSecret: resolve})
		var procErr error
		if err := sdk.RunErr(func(ctx *sdk.Context) error {
			_, procErr = p.Process(ctx, api.Stack{}, in, collector, pApi.ProvisionParams{})
			return nil
		}, sdk.WithMocks("project", "stack", noResources{})); err != nil {
			t.Fatal(err)
		}
		return procErr
	}
	if err := run("app"); err != nil {
		t.Fatal(err)
	}
	if verified != 1 {
		t.Errorf("verified=%d, want one register signed with the project key", verified)
	}
	err := run("other")
	if err == nil || !strings.Contains(err.Error(), `"my-observatory-project-key--other"`) {
		t.Errorf("project without a key: err = %v, want it to name the project key", err)
	}
}
