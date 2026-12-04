// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const tkMaster = "0123456789abcdef0123456789abcdef"

// Computed with printf %s "sc-project-key/v1:<project>" | openssl dgst -sha256 -hmac <master>.
func TestProjectSigningKey_GoldenVector(t *testing.T) {
	for project, want := range map[string]string{
		"project-a": "42849cee6cadfeb3e8d19267b3b27df17469b4adcb834bbd8618f4dd00ab4bf4",
		"project-b": "91ebaca4ca42c8ccbbc5b9edd82a484b38de567bfa4020a4fa78cb740ef04a2f",
	} {
		if got := string(projectSigningKey([]byte(tkMaster), project)); got != want {
			t.Errorf("projectSigningKey(%q) = %s, want %s", project, got, want)
		}
	}
}

func tkProjectKey(project string) []byte { return projectSigningKey([]byte(tkMaster), project) }

// tkMint signs a tenant token; an empty tenant or project omits that claim.
func tkMint(t *testing.T, key []byte, op, tenant, project string) string {
	t.Helper()
	now := time.Now()
	c := jwt.MapClaims{"op": op, "sub": tenant, "iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(), "exp": now.Add(time.Minute).Unix()}
	if tenant != "" {
		c["tenant"] = tenant
	}
	if project != "" {
		c["project"] = project
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// tkServe runs token through KeyedJWTMiddleware and returns the status and
// the claims the handler saw.
func tkServe(keys SigningKeys, token string) (int, *Claims) {
	var seen *Claims
	h := KeyedJWTMiddleware(keys)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, seen
}

func tkKeys(legacy bool) SigningKeys {
	return SigningKeys{Tenant: []byte(tkMaster), AcceptLegacyTenant: legacy}
}

// tkLogs captures slog output for the test.
func tkLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

var tkTenantOps = []string{OpRegister, OpDeregister}

func TestTenantToken_ProjectKeyAccepted(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, legacy := range []bool{false, true} {
			tok := tkMint(t, tkProjectKey("project-a"), op, "app--staging", "project-a")
			code, c := tkServe(tkKeys(legacy), tok)
			if code != http.StatusOK || c.Tenant != "app--staging" || c.Project != "project-a" || c.legacy {
				t.Errorf("op %s legacy=%v: status %d claims %+v, want 200 for app--staging in project-a, not legacy", op, legacy, code, c)
			}
		}
	}
}

func TestTenantToken_OtherProjectsKeyRejected(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, legacy := range []bool{false, true} {
			tok := tkMint(t, tkProjectKey("project-b"), op, "app--staging", "project-a")
			if code, _ := tkServe(tkKeys(legacy), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s legacy=%v: project-a token signed with project-b's key got %d, want 401", op, legacy, code)
			}
		}
	}
}

func TestTenantToken_MasterSignedOnlyWithLegacyFlag(t *testing.T) {
	logs := tkLogs(t)
	for _, op := range tkTenantOps {
		for _, project := range []string{"project-a", ""} {
			tok := tkMint(t, []byte(tkMaster), op, "app--staging", project)
			if code, _ := tkServe(tkKeys(false), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s project %q legacy=false: master-signed token got %d, want 401", op, project, code)
			}
			logs.Reset()
			code, c := tkServe(tkKeys(true), tok)
			if code != http.StatusOK || c.Tenant != "app--staging" || !c.legacy {
				t.Errorf("op %s project %q legacy=true: master-signed token got %d claims %+v, want 200 marked legacy", op, project, code, c)
			}
			if !strings.Contains(logs.String(), "tenant=app--staging") {
				t.Errorf("op %s: legacy acceptance logged %q, want a warning naming the tenant", op, logs.String())
			}
		}
	}
}

func TestTenantToken_MissingTenantRejected(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, key := range [][]byte{[]byte(tkMaster), tkProjectKey("project-a")} {
			tok := tkMint(t, key, op, "", "project-a")
			if code, _ := tkServe(tkKeys(true), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s: token without a tenant claim got %d, want 401", op, code)
			}
		}
	}
}

func TestTenantToken_MissingProjectRejected(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, key := range [][]byte{[]byte(tkMaster), tkProjectKey("")} {
			tok := tkMint(t, key, op, "app--staging", "")
			if code, _ := tkServe(tkKeys(false), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s legacy=false: token without a project claim got %d, want 401", op, code)
			}
		}
		// Control: the same token with its project claim passes.
		if code, _ := tkServe(tkKeys(false), tkMint(t, tkProjectKey("project-a"), op, "app--staging", "project-a")); code != http.StatusOK {
			t.Errorf("op %s legacy=false: control token with a project claim got %d, want 200", op, code)
		}
	}
}

func TestTenantToken_NewSigningKeysDefaultsToLegacy(t *testing.T) {
	k, err := NewSigningKeys(tkMaster, "")
	if err != nil || !k.AcceptLegacyTenant {
		t.Fatalf("NewSigningKeys: legacy=%v err=%v, want legacy on by default", k.AcceptLegacyTenant, err)
	}
}

func TestParseAcceptLegacyTenantKey(t *testing.T) {
	for in, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, " 0 ": false} {
		if got, err := ParseAcceptLegacyTenantKey(in); err != nil || got != want {
			t.Errorf("ParseAcceptLegacyTenantKey(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseAcceptLegacyTenantKey("maybe"); err == nil {
		t.Error("ParseAcceptLegacyTenantKey(\"maybe\") accepted")
	}
}
