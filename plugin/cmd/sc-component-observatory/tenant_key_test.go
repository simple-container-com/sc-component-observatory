// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestAcceptLegacyTenantKey_DefaultsTrue(t *testing.T) {
	for _, tc := range []struct {
		raw  map[string]any
		want string
	}{
		{map[string]any{}, "true"},
		{map[string]any{"acceptLegacyTenantKey": true}, "true"},
		{map[string]any{"acceptLegacyTenantKey": false}, "false"},
		{map[string]any{"acceptLegacyTenantKey": "false"}, "false"},
		{map[string]any{"acceptLegacyTenantKey": "nonsense"}, "true"},
	} {
		if got := acceptLegacyTenantKey(tc.raw); got != tc.want {
			t.Errorf("acceptLegacyTenantKey(%v) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestComponentDefaults_AcceptLegacyTenantKeyEnv(t *testing.T) {
	env, _ := decodeDefaults(t)["env"].(map[string]any)
	if got := env["SERVICE_ACCEPT_LEGACY_TENANT_KEY"]; got != "$$sc:${resource:${name}.accept-legacy-tenant-key}" {
		t.Errorf("env.SERVICE_ACCEPT_LEGACY_TENANT_KEY = %v", got)
	}
}
