// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// SigningKeys picks the HS256 key a token must verify against from its op.
//
// Tenant is the consumer-visible signingKey. Operator, when set, is the
// only key a privileged op (anything not in tenantOps) verifies against,
// so a consumer that holds signingKey cannot mint one. Unset keeps the
// single-key behaviour.
//
// A tenant op verifies against the key derived from Tenant for the token's
// tenant claim, so a consumer holding its own derived key cannot mint
// tokens for another tenant. AcceptLegacyTenant also accepts tenant tokens
// signed with Tenant itself; it is a transition switch, to be removed.
type SigningKeys struct {
	Tenant             []byte
	Operator           []byte
	AcceptLegacyTenant bool
}

// tenantOps are the ops a consumer mints with signingKey.
var tenantOps = map[string]bool{OpRegister: true, OpDeregister: true}

// NewSigningKeys validates an optional operator key against the tenant one.
func NewSigningKeys(tenant, operator string) (SigningKeys, error) {
	k := SigningKeys{Tenant: []byte(tenant), AcceptLegacyTenant: true}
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
	if tenantOps[c.Op] {
		if c.Tenant == "" {
			return nil, errNoTenant
		}
		return tenantSigningKey(k.Tenant, c.Tenant), nil
	}
	return k.ForOp(c.Op), nil
}

var errNoTenant = errors.New("tenant token carries no tenant claim")

// parse verifies raw. The unverified tenant claim only picks the key.
func (k SigningKeys) parse(raw string) (*Claims, error) {
	hs256 := jwt.WithValidMethods([]string{"HS256"})
	claims := &Claims{}
	_, err := jwt.ParseWithClaims(raw, claims, k.keyFunc, hs256)
	if err == nil {
		return claims, nil
	}
	if !k.AcceptLegacyTenant || !errors.Is(err, jwt.ErrTokenSignatureInvalid) || !tenantOps[claims.Op] {
		return nil, err
	}
	legacy := &Claims{}
	if _, lerr := jwt.ParseWithClaims(raw, legacy, func(*jwt.Token) (any, error) { return k.Tenant, nil }, hs256); lerr != nil {
		return nil, err
	}
	slog.Warn("tenant token signed with the master signingKey: seal this tenant's derived key into its secrets scope before acceptLegacyTenantKey is turned off",
		"tenant", legacy.Tenant, "op", legacy.Op)
	return legacy, nil
}

// ParseAcceptLegacyTenantKey reads SERVICE_ACCEPT_LEGACY_TENANT_KEY. Unset
// means true for this release.
func ParseAcceptLegacyTenantKey(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return true, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("SERVICE_ACCEPT_LEGACY_TENANT_KEY %q must be true or false", v)
	}
	return b, nil
}
