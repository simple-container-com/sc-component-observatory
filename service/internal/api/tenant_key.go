// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

const tenantKeyLabel = "sc-tenant-key/v1:"

// tenantSigningKey is the HS256 key for one tenant's tokens. It mirrors
// api.TenantSigningKey in the api module, which the service does not
// import; both pin the same golden vector.
func tenantSigningKey(master []byte, tenant string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(tenantKeyLabel + tenant))
	return []byte(hex.EncodeToString(m.Sum(nil)))
}
