// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

type noopMocks struct{}

func (noopMocks) NewResource(args sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	return args.Name + "_id", args.Inputs, nil
}

func (noopMocks) Call(_ sdk.MockCallArgs) (resource.PropertyMap, error) {
	return resource.PropertyMap{}, nil
}

type registerCapture struct {
	mu     sync.Mutex
	bodies []map[string]any
	tokens []string
}

func (c *registerCapture) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.tokens = append(c.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// runProcess runs the ComputeProcess hook against raw as component_raw
// and returns what it pushed to the service.
func runProcess(t *testing.T, raw map[string]any, templateType string) (map[string]any, string) {
	t.Helper()
	return runProcessAs(t, raw, templateType, "")
}

// runProcessAs is runProcess with RequestHeader.project_name set to project.
func runProcessAs(t *testing.T, raw map[string]any, templateType, project string) (map[string]any, string) {
	t.Helper()
	capture := &registerCapture{}
	srv := httptest.NewServer(http.HandlerFunc(capture.handler))
	defer srv.Close()
	raw["ingress"] = map[string]any{"hostname": srv.URL}

	clientCfg := map[string]any{"type": "cloud-compose", "parent": "org/infra", "template": "gke-ambient"}
	p := NewProcessor(ProcessorConfig{ClientConfig: clientCfg, TemplateType: templateType, Project: project})
	input := inputWithRaw(raw)
	input.StackParams = &api.StackParams{StackName: "app--staging"}

	err := sdk.RunErr(func(ctx *sdk.Context) error {
		_, perr := p.Process(ctx, api.Stack{Name: "app--staging"}, input, collectorWith(nil), pApi.ProvisionParams{})
		return perr
	}, sdk.WithMocks("observatory", "app--staging", noopMocks{}))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(capture.bodies) != 1 {
		t.Fatalf("register calls = %d, want 1", len(capture.bodies))
	}
	delete(capture.bodies[0], "endpoint_url")
	return capture.bodies[0], capture.tokens[0]
}

// TestProcess_RegistersWithoutProvisionOnlyFields: core strips the keys the
// Schema declares provision-only from component_raw; the hook must still
// mint with signingKey and register, and never have read those keys.
func TestProcess_RegistersWithoutProvisionOnlyFields(t *testing.T) {
	const key = "test-signing-key"
	stripped, token := runProcess(t, map[string]any{"signingKey": key}, "gcp-gke-autopilot")

	if _, err := jwt.Parse(token, func(*jwt.Token) (any, error) { return []byte(key), nil },
		jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Fatalf("register token not signed with signingKey: %v", err)
	}
	if stripped["cloud"] != CloudGCP || stripped["template_type"] != "gcp-gke-autopilot" || stripped["template"] != "gke-ambient" {
		t.Errorf("record = %v", stripped)
	}
	if src, _ := stripped["sources"].([]any); stripped["inferred"] != true || len(src) != 2 {
		t.Errorf("want 2 inferred GKE sources: %v", stripped)
	}

	full, fullToken := runProcess(t, map[string]any{
		"signingKey":       key,
		"operatorPassword": "op-pass",
		"schedulerToken":   "sched-token",
		"migrationToken":   "mig-token",
		// Must not be read: a token signed with it would be refused.
		"operatorSigningKey": "operator-signing-key",
	}, "gcp-gke-autopilot")
	if _, err := jwt.Parse(fullToken, func(*jwt.Token) (any, error) { return []byte(key), nil },
		jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Errorf("register token not signed with signingKey when operatorSigningKey is present: %v", err)
	}
	sb, _ := json.Marshal(stripped)
	fb, _ := json.Marshal(full)
	if string(sb) != string(fb) {
		t.Errorf("provision-only keys changed what ComputeProcess registers:\n without: %s\n with:    %s", sb, fb)
	}
}

func TestProcess_EmptyTemplateTypeFallsBackToName(t *testing.T) {
	rec, _ := runProcess(t, map[string]any{"signingKey": "k"}, "")
	if rec["cloud"] != "" || rec["template"] != "gke-ambient" {
		t.Errorf("an unknown template name with no type must stay cloud-less: %v", rec)
	}
	if _, ok := rec["template_type"]; ok {
		t.Errorf("template_type sent while empty: %v", rec)
	}
}

// The register token carries the header's project as its project claim, and
// no project claim against an older core that sends none.
func TestProcess_RegisterTokenCarriesProject(t *testing.T) {
	for _, project := range []string{"app", ""} {
		_, tok := runProcessAs(t, map[string]any{"signingKey": "0123456789abcdef0123456789abcdef"}, "", project)
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(tok, claims); err != nil {
			t.Fatalf("parse token: %v", err)
		}
		got, has := claims["project"].(string)
		if project == "" && has {
			t.Errorf("no project_name: token carries project=%q, want no project claim", got)
		}
		if project != "" && got != project {
			t.Errorf("token project=%q, want %q", got, project)
		}
		if claims["tenant"] != "app--staging" {
			t.Errorf("token tenant=%v, want app--staging", claims["tenant"])
		}
	}
}
