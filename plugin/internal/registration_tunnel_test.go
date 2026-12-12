// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"context"
	"strings"
	"testing"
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

func TestRegistrationTunnelRequiresClusterLocalURL(t *testing.T) {
	_, _, err := registrationURLForCompute(context.Background(), map[string]any{
		registrationKubeconfigField: "apiVersion: v1",
	}, "https://backup.example.com")
	if err == nil || !strings.Contains(err.Error(), "http service URL") {
		t.Fatalf("got %v", err)
	}
}
