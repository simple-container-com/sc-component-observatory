// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRegistrationURLForComputeWithoutKubeconfig(t *testing.T) {
	got, cleanup, err := registrationURLForCompute(context.Background(), nil, "http://backup.ns.svc.cluster.local:8080")
	defer cleanup()
	if err != nil || got != "http://backup.ns.svc.cluster.local:8080" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestParseClusterServiceURL(t *testing.T) {
	got, err := parseClusterServiceURL("http://backup.backup-ns.svc.cluster.local:8080")
	if err != nil || got.service != "backup" || got.namespace != "backup-ns" || got.port != 8080 {
		t.Fatalf("got %+v, %v", got, err)
	}
	got, err = parseClusterServiceURL("http://backup.ns.svc.cluster.local")
	if err != nil || got.port != 80 {
		t.Fatalf("default port: %+v, %v", got, err)
	}
	for _, raw := range []string{
		"https://backup.ns.svc.cluster.local:8443",
		"http://localhost:8080",
		"http://backup.ns.svc.cluster.local:not-a-port",
	} {
		if _, err := parseClusterServiceURL(raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

// A component with both ingress.hostname and registrationKubeconfig resolves to
// the public URL, which must be used directly rather than skipping registration.
func TestRegistrationURLForComputePublicURLSkipsTunnel(t *testing.T) {
	raw := map[string]any{registrationKubeconfigField: "apiVersion: v1"}
	for _, serviceURL := range []string{"https://monitor.example.com", "http://monitor.example.com:8080"} {
		got, cleanup, err := registrationURLForCompute(context.Background(), raw, serviceURL)
		if err != nil || got != serviceURL {
			t.Fatalf("got %q, %v", got, err)
		}
		cleanup()
	}
}

func TestRegistrationTunnelRejectsHTTPSClusterURL(t *testing.T) {
	_, _, err := registrationURLForCompute(context.Background(), map[string]any{
		registrationKubeconfigField: "apiVersion: v1",
	}, "https://backup.ns.svc.cluster.local:8443")
	if err == nil || !strings.Contains(err.Error(), "http service URL") {
		t.Fatalf("got %v", err)
	}
}

// TestMain lets the test binary double as a fake kubectl (see fakeKubectl).
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_KUBECTL") == "1" {
		fakeKubectlMain()
		return
	}
	os.Exit(m.Run())
}

// fakeKubectlMain emulates `kubectl port-forward ... LOCAL:REMOTE`. The first
// FAKE_KUBECTL_STALL invocations hang without listening, like a port-forward
// whose first API request was lost; later ones listen on LOCAL.
func fakeKubectlMain() {
	counter := os.Getenv("FAKE_KUBECTL_COUNTER")
	prev, _ := os.ReadFile(counter)
	n := len(prev) + 1
	_ = os.WriteFile(counter, append(prev, 'x'), 0o600)
	stall, _ := strconv.Atoi(os.Getenv("FAKE_KUBECTL_STALL"))
	if n <= stall {
		time.Sleep(time.Minute)
		return
	}
	local := strings.SplitN(os.Args[len(os.Args)-1], ":", 2)[0]
	ln, err := net.Listen("tcp", "127.0.0.1:"+local)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.Close()
	}
}

// useFakeKubectl puts a kubectl on PATH that re-executes this test binary.
// stall is how many leading invocations hang; it returns the invocation count.
func useFakeKubectl(t *testing.T, stall int) func() int {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec " + self + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	counter := filepath.Join(dir, "count")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_KUBECTL", "1")
	t.Setenv("FAKE_KUBECTL_COUNTER", counter)
	t.Setenv("FAKE_KUBECTL_STALL", strconv.Itoa(stall))
	return func() int {
		b, _ := os.ReadFile(counter)
		return len(b)
	}
}

func shortenTunnelTimings(t *testing.T) {
	t.Helper()
	oldTimeout, oldPause := tunnelReadyTimeout, tunnelRetryPause
	tunnelReadyTimeout, tunnelRetryPause = 1500*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { tunnelReadyTimeout, tunnelRetryPause = oldTimeout, oldPause })
}

func TestForwardClusterServiceRetriesAStalledTunnel(t *testing.T) {
	shortenTunnelTimings(t)
	invocations := useFakeKubectl(t, 2)
	target := clusterServiceTarget{namespace: "ns", service: "backup", port: 8080}

	got, cleanup, err := forwardClusterService(context.Background(), "apiVersion: v1", target)
	if err != nil {
		t.Fatalf("expected the third attempt to succeed: %v", err)
	}
	defer cleanup()
	if !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Fatalf("got %q", got)
	}
	if n := invocations(); n != 3 {
		t.Fatalf("kubectl started %d times, want 3", n)
	}
}

func TestForwardClusterServiceGivesUpAfterAllAttempts(t *testing.T) {
	shortenTunnelTimings(t)
	invocations := useFakeKubectl(t, 100)
	target := clusterServiceTarget{namespace: "ns", service: "backup", port: 8080}

	_, _, err := forwardClusterService(context.Background(), "apiVersion: v1", target)
	if err == nil || !strings.Contains(err.Error(), "failed after 3 attempts") || !strings.Contains(err.Error(), "not ready within") {
		t.Fatalf("got %v", err)
	}
	if n := invocations(); n != tunnelAttempts {
		t.Fatalf("kubectl started %d times, want %d", n, tunnelAttempts)
	}
}

func TestForwardClusterServiceStopsRetryingWhenContextIsCancelled(t *testing.T) {
	shortenTunnelTimings(t)
	invocations := useFakeKubectl(t, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for invocations() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()

	_, _, err := forwardClusterService(ctx, "apiVersion: v1", clusterServiceTarget{namespace: "ns", service: "backup", port: 8080})
	if err == nil {
		t.Fatal("expected an error")
	}
	if n := invocations(); n != 1 {
		t.Fatalf("kubectl started %d times after cancel, want 1", n)
	}
}
