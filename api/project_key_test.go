// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/hex"
	"testing"
)

// The same vector is pinned in the service module and in every SC component,
// so all of them derive identical keys. Computed with
// printf %s "sc-project-key/v1:<project>" | openssl dgst -sha256 -hmac <master>.
func TestProjectSigningKey_GoldenVector(t *testing.T) {
	const master = "0123456789abcdef0123456789abcdef"
	for project, want := range map[string]string{
		"project-a": "42849cee6cadfeb3e8d19267b3b27df17469b4adcb834bbd8618f4dd00ab4bf4",
		"project-b": "91ebaca4ca42c8ccbbc5b9edd82a484b38de567bfa4020a4fa78cb740ef04a2f",
	} {
		if got := ProjectSigningKey(master, project); got != want {
			t.Errorf("ProjectSigningKey(%q) = %s, want %s", project, got, want)
		}
		if got := hex.EncodeToString(DeriveProjectKey([]byte(master), project)); got != want {
			t.Errorf("DeriveProjectKey(%q) = %s, want %s", project, got, want)
		}
	}
}

func TestDeriveProjectKey_Is32Bytes(t *testing.T) {
	if n := len(DeriveProjectKey([]byte("0123456789abcdef0123456789abcdef"), "project-a")); n != 32 {
		t.Errorf("len = %d, want 32", n)
	}
}
