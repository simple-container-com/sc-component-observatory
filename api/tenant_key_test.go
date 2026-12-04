// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/hex"
	"testing"
)

// The same vector is pinned in the service module and in every SC component,
// so all of them derive identical keys.
func TestTenantSigningKey_GoldenVector(t *testing.T) {
	const master = "0123456789abcdef0123456789abcdef"
	for tenant, want := range map[string]string{
		"tenant-a": "08f13a8d338c47cde60ac86e0b9387c43c1f336465654be68dfbbc8b4d692981",
		"tenant-b": "2b692fbc70e69161a88315c4f9780d248a99d185e794f4be078e86a0e43965e6",
	} {
		if got := TenantSigningKey(master, tenant); got != want {
			t.Errorf("TenantSigningKey(%q) = %s, want %s", tenant, got, want)
		}
		if got := hex.EncodeToString(DeriveTenantKey([]byte(master), tenant)); got != want {
			t.Errorf("DeriveTenantKey(%q) = %s, want %s", tenant, got, want)
		}
	}
}

func TestDeriveTenantKey_Is32Bytes(t *testing.T) {
	if n := len(DeriveTenantKey([]byte("0123456789abcdef0123456789abcdef"), "tenant-a")); n != 32 {
		t.Errorf("len = %d, want 32", n)
	}
}
