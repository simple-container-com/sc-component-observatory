// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

const projectKeyLabel = "sc-project-key/v1:"

// projectSigningKey is the HS256 key for one consumer project's tenant
// tokens. It mirrors ProjectSigningKey in the api module, which the service
// does not import; both pin the same golden vector.
func projectSigningKey(master []byte, project string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(projectKeyLabel + project))
	return []byte(hex.EncodeToString(m.Sum(nil)))
}
