// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// ProjectKeyLabel prefixes the project name in the per-project key derivation.
const ProjectKeyLabel = "sc-project-key/v1:"

// DeriveProjectKey returns HMAC-SHA256(master, ProjectKeyLabel+project): the
// 32 raw bytes of one consumer project's signing key.
func DeriveProjectKey(master []byte, project string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(ProjectKeyLabel + project))
	return m.Sum(nil)
}

// ProjectSigningKey is the value to seal into a consumer project's secrets
// scope as its signingKey: DeriveProjectKey, hex-encoded. Both the plugin and
// the service use the secret string's bytes as the HS256 key, so this string
// is the key.
func ProjectSigningKey(master, project string) string {
	return hex.EncodeToString(DeriveProjectKey([]byte(master), project))
}
