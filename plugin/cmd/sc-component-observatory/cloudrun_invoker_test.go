// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestComponentDefaults_CloudRunInvokerAndHealthPath(t *testing.T) {
	resolved := resolveDefaults(t, map[string]string{
		"scheduler-token": "tok", "self-url": "https://m", "storage-bucket": "b--staging", "storage-region": "r",
	})
	cr := resolved["cloudrun"].(map[string]any)
	if cr["invoker"] != "public-iam-disabled" {
		t.Fatalf("invoker = %#v: allUsers is rejected under Domain Restricted Sharing", cr["invoker"])
	}
	env := cr["env"].(map[string]any)
	if env["HEALTHCHECK_PATH"] != "/health" {
		t.Fatalf("HEALTHCHECK_PATH = %#v: *.run.app reserves /healthz", env["HEALTHCHECK_PATH"])
	}
	if top, _ := resolved["env"].(map[string]any); top != nil {
		if _, set := top["HEALTHCHECK_PATH"]; set {
			t.Fatal("HEALTHCHECK_PATH must be Cloud Run only; AWS keeps /healthz")
		}
	}
}
