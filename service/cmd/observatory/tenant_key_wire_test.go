// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

func tkDerive(master, tenant string) string {
	m := hmac.New(sha256.New, []byte(master))
	m.Write([]byte("sc-tenant-key/v1:" + tenant))
	return hex.EncodeToString(m.Sum(nil))
}

// TestTenantKey_Wire boots the binary and checks SERVICE_ACCEPT_LEGACY_TENANT_KEY
// reaches the middleware.
func TestTenantKey_Wire(t *testing.T) {
	const tenant = "app--staging"
	bin := okBuild(t)
	pastAuth := func(code int) bool { return code != http.StatusUnauthorized && code != http.StatusForbidden }
	call := func(base, key string) int {
		return okDo(t, "DELETE", base+"/api/v1/services/"+tenant, "Authorization", okMint(t, key, "deregister", tenant, tenant), nil)
	}

	base, logs, _ := okStart(t, bin, "SERVICE_ACCEPT_LEGACY_TENANT_KEY=false")
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if got := call(base, okTenantKey); got != http.StatusUnauthorized {
		t.Errorf("legacy off: master-signed token got %d, want 401", got)
	}
	if got := call(base, tkDerive(okTenantKey, "other--staging")); got != http.StatusUnauthorized {
		t.Errorf("legacy off: token signed with another tenant's key got %d, want 401", got)
	}
	if got := call(base, tkDerive(okTenantKey, tenant)); !pastAuth(got) {
		t.Errorf("legacy off: derived-key token got %d, want it past auth\nlogs:\n%s", got, logs.String())
	}

	base, logs, _ = okStart(t, bin)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "SERVICE_ACCEPT_LEGACY_TENANT_KEY") {
		t.Errorf("no startup warning while legacy tenant keys are accepted\nlogs:\n%s", logs.String())
	}
	if got := call(base, okTenantKey); !pastAuth(got) {
		t.Errorf("legacy default: master-signed token got %d, want it past auth", got)
	}
	if !strings.Contains(logs.String(), `"tenant":"`+tenant+`"`) {
		t.Errorf("legacy acceptance did not log the tenant\nlogs:\n%s", logs.String())
	}

	if base, logs, _ := okStart(t, bin, "SERVICE_ACCEPT_LEGACY_TENANT_KEY=maybe"); base != "" {
		t.Errorf("booted with an unparsable SERVICE_ACCEPT_LEGACY_TENANT_KEY\nlogs:\n%s", logs.String())
	}
}
