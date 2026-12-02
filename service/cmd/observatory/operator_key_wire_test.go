// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	okTenantKey   = "0123456789abcdef0123456789abcdef"
	okOperatorKey = "fedcba9876543210fedcba9876543210-op"
	okPassword    = "operator-key-wiretest"
)

type okLogs struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *okLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *okLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func okBuild(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary; skipped under -short")
	}
	bin := filepath.Join(t.TempDir(), "observatory")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// okStart boots the binary and returns its base URL, or "" with the logs
// when it exited before serving.
func okStart(t *testing.T, bin string, extra ...string) (string, *okLogs, *exec.Cmd) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("PORT=%d", port),
		"STORAGE_PATH="+t.TempDir(),
		"SERVICE_JWT_SECRET="+okTenantKey,
		"OBSERVATORY_OPERATOR_PASSWORD="+okPassword,
		"STORAGE_TYPE=filesystem",
		"USE_GOEMBEDB=0",
		"COOKIE_INSECURE=1",
		"LOCAL_DEBUG=true",
	)
	cmd.Env = append(cmd.Env, extra...)
	logs := &okLogs{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return "", logs, cmd
		default:
		}
		if resp, err := http.Get(base + "/healthz"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base, logs, cmd
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("binary did not serve /healthz within 30s\nlogs:\n%s", logs.String())
	return "", nil, nil
}

func okMint(t *testing.T, key, op, tenant, sub string) string {
	t.Helper()
	now := time.Now()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"op": op, "tenant": tenant, "sub": sub,
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}).SignedString([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// okDo sends a request with the token in header ("Authorization" or
// "X-SC-Authorization") and returns the status.
func okDo(t *testing.T, method, url, header, token string, body any) int {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(header, "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func okLogin(t *testing.T, base string) *http.Cookie {
	t.Helper()
	resp, err := http.Post(base+"/api/v1/login", "application/json", strings.NewReader(`{"password":"`+okPassword+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Value != "" {
			return c
		}
	}
	t.Fatal("login set no cookie")
	return nil
}

// TestOperatorKey_SeparatesPrivilegedTokens: with SERVICE_OPERATOR_JWT_SECRET
// set, a consumer holding signingKey can no longer mint privileged tokens.
func TestOperatorKey_SeparatesPrivilegedTokens(t *testing.T) {
	base, logs, _ := okStart(t, okBuild(t), "SERVICE_OPERATOR_JWT_SECRET="+okOperatorKey)
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "SERVICE_OPERATOR_JWT_SECRET unset") {
		t.Errorf("warned about an unset operator key that is set")
	}

	if got := okDo(t, "GET", base+"/api/v1/services", "Authorization", okMint(t, okTenantKey, "operator", "", "forged"), nil); got != http.StatusUnauthorized {
		t.Errorf("op=operator signed with signingKey: %d, want 401", got)
	}
	if got := okDo(t, "GET", base+"/api/v1/services", "Authorization", okMint(t, okOperatorKey, "operator", "", "operator"), nil); got != http.StatusOK {
		t.Errorf("op=operator signed with operatorSigningKey: %d, want 200", got)
	}
	if got := okDo(t, "GET", base+"/api/v1/services", "Authorization", okMint(t, okOperatorKey, "register", "app--staging", ""), nil); got != http.StatusUnauthorized {
		t.Errorf("op=register signed with operatorSigningKey: %d, want 401", got)
	}

	if got := okDo(t, "POST", base+"/api/v1/scheduler/healthcheck/tick", "X-SC-Authorization", okMint(t, okTenantKey, "scheduler", "", "forged"), nil); got != http.StatusUnauthorized {
		t.Errorf("scheduler tick with a signingKey-signed token: %d, want 401", got)
	}
	if got := okDo(t, "POST", base+"/api/v1/scheduler/healthcheck/tick", "X-SC-Authorization", okMint(t, okOperatorKey, "scheduler", "", "scheduler"), nil); got/100 != 2 {
		t.Errorf("scheduler tick with an operatorSigningKey-signed token: %d, want 2xx\nlogs:\n%s", got, logs.String())
	}

	if got := okDo(t, "DELETE", base+"/api/v1/services/app--staging", "Authorization", okMint(t, okTenantKey, "deregister", "app--staging", ""), nil); got == http.StatusUnauthorized || got == http.StatusForbidden {
		t.Errorf("op=deregister signed with signingKey: %d, want it past auth", got)
	}

	req, _ := http.NewRequest("GET", base+"/api/v1/services", nil)
	req.AddCookie(okLogin(t, base))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("operator UI session after login: %d, want 200", resp.StatusCode)
	}
}

// TestOperatorKey_UnsetKeepsLegacyBehaviour: without the operator key the
// single signingKey still verifies everything, and boot warns.
func TestOperatorKey_UnsetKeepsLegacyBehaviour(t *testing.T) {
	base, logs, _ := okStart(t, okBuild(t))
	if base == "" {
		t.Fatalf("binary exited at boot\nlogs:\n%s", logs.String())
	}
	if got := okDo(t, "GET", base+"/api/v1/services", "Authorization", okMint(t, okTenantKey, "operator", "", "operator"), nil); got != http.StatusOK {
		t.Errorf("legacy op=operator signed with signingKey: %d, want 200", got)
	}
	if got := okDo(t, "POST", base+"/api/v1/scheduler/healthcheck/tick", "X-SC-Authorization", okMint(t, okTenantKey, "scheduler", "", "scheduler"), nil); got/100 != 2 {
		t.Errorf("legacy scheduler tick: %d, want 2xx", got)
	}
	if !strings.Contains(logs.String(), "SERVICE_OPERATOR_JWT_SECRET unset") {
		t.Errorf("no startup warning about the unset operator key\nlogs:\n%s", logs.String())
	}
}

// TestOperatorKey_RejectsReusedOrShortKey: an operator key equal to
// signingKey, or under the HS256 floor, separates nothing.
func TestOperatorKey_RejectsReusedOrShortKey(t *testing.T) {
	bin := okBuild(t)
	for _, k := range []string{okTenantKey, "short"} {
		if base, logs, _ := okStart(t, bin, "SERVICE_OPERATOR_JWT_SECRET="+k); base != "" {
			t.Errorf("booted with SERVICE_OPERATOR_JWT_SECRET=%q\nlogs:\n%s", k, logs.String())
		}
	}
}
