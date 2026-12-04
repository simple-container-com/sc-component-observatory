// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const bdStack = "app--staging"

func bdMux(cfg *ServicesConfig, legacy bool) *http.ServeMux {
	m := http.NewServeMux()
	auth := KeyedJWTMiddleware(tkKeys(legacy))
	m.Handle("DELETE /api/v1/services/{stack}", auth(http.HandlerFunc(cfg.Delete)))
	m.Handle("POST /api/v1/services/register", auth(http.HandlerFunc(cfg.Register)))
	return m
}

func bdTok(t *testing.T, op, project string) string {
	return tkMint(t, tkProjectKey(project), op, bdStack, project)
}

func bdOperator(t *testing.T) string {
	t.Helper()
	now := time.Now()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"op": OpOperator, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	}).SignedString([]byte(tkMaster))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func bdRegister(t *testing.T, m *http.ServeMux, token string) int {
	t.Helper()
	return do(t, m, "POST", "/api/v1/services/register", token, registerBody(bdStack, "1.0.0", false)).Code
}

func bdDeregister(t *testing.T, m *http.ServeMux, token string) int {
	t.Helper()
	return do(t, m, "DELETE", "/api/v1/services/"+bdStack, token, nil).Code
}

func bdBound(t *testing.T, cfg *ServicesConfig) (string, bool) {
	t.Helper()
	rec, found, err := cfg.Registry.Get(context.Background(), bdStack)
	if err != nil || !found {
		t.Fatalf("record for %s: found=%v err=%v", bdStack, found, err)
	}
	return rec.Project, rec.SoftDeleted
}

func TestBinding_FirstRegisterBinds(t *testing.T) {
	cfg, _ := newCfg()
	m := bdMux(cfg, false)
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("first register got %d, want 200", code)
	}
	if p, _ := bdBound(t, cfg); p != "project-a" {
		t.Errorf("bound project = %q, want project-a", p)
	}
}

func TestBinding_OtherProjectRejected(t *testing.T) {
	logs := tkLogs(t)
	cfg, _ := newCfg()
	m := bdMux(cfg, true)
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("project-a register got %d, want 200", code)
	}
	for name, call := range map[string]func() int{
		"register":   func() int { return bdRegister(t, m, bdTok(t, OpRegister, "project-b")) },
		"deregister": func() int { return bdDeregister(t, m, bdTok(t, OpDeregister, "project-b")) },
	} {
		logs.Reset()
		if code := call(); code != http.StatusForbidden {
			t.Errorf("%s with a valid project-b token for a project-a tenant got %d, want 403", name, code)
		}
		if l := logs.String(); !strings.Contains(l, "tenant="+bdStack) || !strings.Contains(l, "bound_project=project-a") || !strings.Contains(l, "token_project=project-b") {
			t.Errorf("%s: rejection logged %q, want tenant, bound and token project", name, l)
		}
		if p, gone := bdBound(t, cfg); p != "project-a" || gone {
			t.Errorf("%s: after rejection bound=%q soft-deleted=%v, want project-a and live", name, p, gone)
		}
	}
	// Control: the bound project still passes.
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Errorf("project-a register after rejections got %d, want 200", code)
	}
}

func TestBinding_LegacyDoesNotBind(t *testing.T) {
	cfg, _ := newCfg()
	m := bdMux(cfg, true)
	legacy := tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")
	if code := bdRegister(t, m, legacy); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if p, _ := bdBound(t, cfg); p != "" {
		t.Errorf("legacy register bound the tenant to %q, want no binding", p)
	}
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after a legacy one got %d, want 200", code)
	}
	if p, _ := bdBound(t, cfg); p != "project-b" {
		t.Fatalf("bound project = %q, want project-b", p)
	}
	// A legacy token is not held to the binding and does not move it.
	if code := bdRegister(t, m, tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")); code != http.StatusOK {
		t.Errorf("legacy register on a bound tenant got %d, want 200", code)
	}
	if p, _ := bdBound(t, cfg); p != "project-b" {
		t.Errorf("legacy register moved the binding to %q, want project-b", p)
	}
}

func TestBinding_FirstDeregisterBinds(t *testing.T) {
	cfg, _ := newCfg()
	m := bdMux(cfg, true)
	if code := bdRegister(t, m, tkMint(t, []byte(tkMaster), OpRegister, bdStack, "")); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if code := bdDeregister(t, m, bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := bdBound(t, cfg); p != "project-a" || !gone {
		t.Errorf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
}

func TestBinding_SoftDeleteKeepsBinding(t *testing.T) {
	cfg, _ := newCfg()
	m := bdMux(cfg, false)
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	if code := bdDeregister(t, m, bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := bdBound(t, cfg); p != "project-a" || !gone {
		t.Fatalf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-b")); code != http.StatusForbidden {
		t.Errorf("project-b revive got %d, want 403", code)
	}
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Errorf("project-a revive got %d, want 200", code)
	}
	if p, gone := bdBound(t, cfg); p != "project-a" || gone {
		t.Errorf("after revive bound=%q soft-deleted=%v, want project-a and live", p, gone)
	}
}

func TestBinding_OperatorHardDeleteUnbinds(t *testing.T) {
	cfg, _ := newCfg()
	m := bdMux(cfg, false)
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	if code := bdDeregister(t, m, bdOperator(t)); code != http.StatusOK {
		t.Fatalf("operator delete got %d, want 200", code)
	}
	if code := bdRegister(t, m, bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after hard delete got %d, want 200", code)
	}
	if p, _ := bdBound(t, cfg); p != "project-b" {
		t.Errorf("bound project = %q, want project-b", p)
	}
}
