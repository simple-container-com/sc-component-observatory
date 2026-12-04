// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// TenantKeyLabel prefixes the tenant name in the per-tenant key derivation.
const TenantKeyLabel = "sc-tenant-key/v1:"

// DeriveTenantKey returns HMAC-SHA256(master, TenantKeyLabel+tenant): the
// 32 raw bytes of one tenant's signing key.
func DeriveTenantKey(master []byte, tenant string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(TenantKeyLabel + tenant))
	return m.Sum(nil)
}

// TenantSigningKey is the value to store as a consumer's signingKey secret:
// DeriveTenantKey, hex-encoded. Both the plugin and the service use the
// secret string's bytes as the HS256 key, so this string is the key.
func TenantSigningKey(master, tenant string) string {
	return hex.EncodeToString(DeriveTenantKey([]byte(master), tenant))
}
