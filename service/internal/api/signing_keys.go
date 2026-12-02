// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

// SigningKeys picks the HS256 key a token must verify against from its op.
//
// Tenant is the consumer-visible signingKey. Operator, when set, is the
// only key a privileged op (anything not in tenantOps) verifies against,
// so a consumer that holds signingKey cannot mint one. Unset keeps the
// single-key behaviour.
type SigningKeys struct {
	Tenant   []byte
	Operator []byte
}

// tenantOps are the ops a consumer mints with signingKey.
var tenantOps = map[string]bool{OpRegister: true, OpDeregister: true}

// NewSigningKeys validates an optional operator key against the tenant one.
func NewSigningKeys(tenant, operator string) (SigningKeys, error) {
	k := SigningKeys{Tenant: []byte(tenant)}
	if operator == "" {
		return k, nil
	}
	if len(operator) < 32 {
		return k, fmt.Errorf("SERVICE_OPERATOR_JWT_SECRET must be at least 32 bytes (HS256 floor), got %d", len(operator))
	}
	if operator == tenant {
		return k, fmt.Errorf("SERVICE_OPERATOR_JWT_SECRET must differ from SERVICE_JWT_SECRET")
	}
	k.Operator = []byte(operator)
	return k, nil
}

// ForOp is the key a token carrying op is minted and verified with.
func (k SigningKeys) ForOp(op string) []byte {
	if len(k.Operator) > 0 && !tenantOps[op] {
		return k.Operator
	}
	return k.Tenant
}

func (k SigningKeys) keyFunc(t *jwt.Token) (any, error) {
	if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
		return nil, jwt.ErrSignatureInvalid
	}
	c, ok := t.Claims.(*Claims)
	if !ok {
		return nil, jwt.ErrTokenInvalidClaims
	}
	return k.ForOp(c.Op), nil
}
