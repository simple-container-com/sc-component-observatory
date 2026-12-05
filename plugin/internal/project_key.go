// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package observatory

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const resolveSecretTimeout = 10 * time.Second

// ResolveSecretFunc returns a secret the current deploy can open, or found=false.
type ResolveSecretFunc func(ctx context.Context, ref string) (value string, found bool)

// NewSecretResolver asks SC core over its SCCore callback. Nil when the core
// exposes no callback address (older core): callers then use signingKey.
func NewSecretResolver(header *scpluginv1.RequestHeader) ResolveSecretFunc {
	addr := header.GetSccoreAddress()
	if addr == "" {
		return nil
	}
	token := header.GetRunToken()
	return func(ctx context.Context, ref string) (string, bool) {
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return "", false
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(ctx, resolveSecretTimeout)
		defer cancel()
		resp, err := scpluginv1.NewSCCoreClient(conn).ResolveSecret(ctx, &scpluginv1.ResolveSecretRequest{RunToken: token, SecretRef: ref})
		if err != nil || resp.GetValue() == "" {
			return "", false
		}
		return resp.GetValue(), true
	}
}

// ProjectKeyRef names the per-project tenant key of one component resource.
func ProjectKeyRef(resName, project string) string {
	return resName + "-project-key--" + project
}

// TenantSigningKey is the project key sealed for this consumer's project when
// the deploy can open it, else the component's signingKey (accepted by the
// service only while acceptLegacyTenantKey is on).
func TenantSigningKey(ctx context.Context, resolve ResolveSecretFunc, resName, project, signingKey string) (key string, perProject bool) {
	if resolve == nil || project == "" {
		return signingKey, false
	}
	if v, ok := resolve(ctx, ProjectKeyRef(resName, project)); ok {
		return v, true
	}
	return signingKey, false
}
