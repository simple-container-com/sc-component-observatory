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
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func pkDerive(master, project string) string {
	m := hmac.New(sha256.New, []byte(master))
	m.Write([]byte("sc-project-key/v1:" + project))
	return hex.EncodeToString(m.Sum(nil))
}

// pkMint signs a tenant token carrying a project claim when project is set.
func pkMint(t *testing.T, key, op, tenant, project string) string {
	t.Helper()
	now := time.Now()
	c := jwt.MapClaims{"op": op, "tenant": tenant, "sub": tenant, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if project != "" {
		c["project"] = project
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// TestProjectKey_Wire boots the binary and checks SERVICE_ACCEPT_LEGACY_TENANT_KEY
// reaches the middleware and tenant ops verify with the project key.
func TestProjectKey_Wire(t *testing.T) {
	const tenant, project = "app--staging", "app"
	bin := okBuild(t)
	pastAuth := func(code int) bool { return code != http.StatusUnauthorized && code != http.StatusForbidden }
	call := func(base, key, project string) int {
		return okDo(t, "DELETE", base+"/api/v1/services/"+tenant, "Authorization", pkMint(t, key, "deregister", tenant, project), nil)
	}

	base, logs, _ := okStart(t, bin, "SERVICE_ACCEPT_LEGACY_TENANT_KEY=false")
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if got := call(base, okTenantKey, project); got != http.StatusUnauthorized {
		t.Errorf("legacy off: master-signed token got %d, want 401", got)
	}
	if got := call(base, pkDerive(okTenantKey, "other"), project); got != http.StatusUnauthorized {
		t.Errorf("legacy off: token signed with another project's key got %d, want 401", got)
	}
	if got := call(base, pkDerive(okTenantKey, project), ""); got != http.StatusUnauthorized {
		t.Errorf("legacy off: token without a project claim got %d, want 401", got)
	}
	if got := call(base, pkDerive(okTenantKey, project), project); !pastAuth(got) {
		t.Errorf("legacy off: project-key token got %d, want it past auth\nlogs:\n%s", got, logs.String())
	}

	base, logs, _ = okStart(t, bin)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "SERVICE_ACCEPT_LEGACY_TENANT_KEY") {
		t.Errorf("no startup warning while legacy tenant keys are accepted\nlogs:\n%s", logs.String())
	}
	if got := call(base, okTenantKey, ""); !pastAuth(got) {
		t.Errorf("legacy default: master-signed token got %d, want it past auth", got)
	}
	if !strings.Contains(logs.String(), `"tenant":"`+tenant+`"`) {
		t.Errorf("legacy acceptance did not log the tenant\nlogs:\n%s", logs.String())
	}

	if base, logs, _ := okStart(t, bin, "SERVICE_ACCEPT_LEGACY_TENANT_KEY=maybe"); base != "" {
		t.Errorf("booted with an unparsable SERVICE_ACCEPT_LEGACY_TENANT_KEY\nlogs:\n%s", logs.String())
	}
}
