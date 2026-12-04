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

func TestTenantSigningKey_GoldenVector(t *testing.T) {
	for tenant, want := range map[string]string{
		"tenant-a": "08f13a8d338c47cde60ac86e0b9387c43c1f336465654be68dfbbc8b4d692981",
		"tenant-b": "2b692fbc70e69161a88315c4f9780d248a99d185e794f4be078e86a0e43965e6",
	} {
		if got := string(tenantSigningKey([]byte(tkMaster), tenant)); got != want {
			t.Errorf("tenantSigningKey(%q) = %s, want %s", tenant, got, want)
		}
	}
}

func tkMint(t *testing.T, key []byte, op, tenant string) string {
	t.Helper()
	now := time.Now()
	c := jwt.MapClaims{"op": op, "sub": tenant, "iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(), "exp": now.Add(time.Minute).Unix()}
	if tenant != "" {
		c["tenant"] = tenant
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// tkServe runs token through KeyedJWTMiddleware and returns the status and
// the tenant the handler saw.
func tkServe(keys SigningKeys, token string) (int, string) {
	var tenant string
	h := KeyedJWTMiddleware(keys)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant = ClaimsFromContext(r.Context()).Tenant
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, tenant
}

func tkKeys(legacy bool) SigningKeys {
	return SigningKeys{Tenant: []byte(tkMaster), AcceptLegacyTenant: legacy}
}

var tkTenantOps = []string{OpRegister, OpDeregister}

func TestTenantToken_DerivedKeyAccepted(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, legacy := range []bool{false, true} {
			tok := tkMint(t, tenantSigningKey([]byte(tkMaster), "tenant-a"), op, "tenant-a")
			if code, tenant := tkServe(tkKeys(legacy), tok); code != http.StatusOK || tenant != "tenant-a" {
				t.Errorf("op %s legacy=%v: status %d tenant %q, want 200 tenant-a", op, legacy, code, tenant)
			}
		}
	}
}

func TestTenantToken_OtherTenantsKeyRejected(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, legacy := range []bool{false, true} {
			tok := tkMint(t, tenantSigningKey([]byte(tkMaster), "tenant-b"), op, "tenant-a")
			if code, _ := tkServe(tkKeys(legacy), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s legacy=%v: tenant-a token signed with tenant-b's key got %d, want 401", op, legacy, code)
			}
		}
	}
}

func TestTenantToken_MasterSignedOnlyWithLegacyFlag(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, op := range tkTenantOps {
		tok := tkMint(t, []byte(tkMaster), op, "tenant-a")
		if code, _ := tkServe(tkKeys(false), tok); code != http.StatusUnauthorized {
			t.Errorf("op %s legacy=false: master-signed token got %d, want 401", op, code)
		}
		logs.Reset()
		if code, tenant := tkServe(tkKeys(true), tok); code != http.StatusOK || tenant != "tenant-a" {
			t.Errorf("op %s legacy=true: master-signed token got %d tenant %q, want 200 tenant-a", op, code, tenant)
		}
		if !strings.Contains(logs.String(), "tenant=tenant-a") {
			t.Errorf("op %s: legacy acceptance logged %q, want a warning naming tenant-a", op, logs.String())
		}
	}
}

func TestTenantToken_MissingTenantRejected(t *testing.T) {
	for _, op := range tkTenantOps {
		for _, key := range [][]byte{[]byte(tkMaster), tenantSigningKey([]byte(tkMaster), "")} {
			tok := tkMint(t, key, op, "")
			if code, _ := tkServe(tkKeys(true), tok); code != http.StatusUnauthorized {
				t.Errorf("op %s: token without a tenant claim got %d, want 401", op, code)
			}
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
