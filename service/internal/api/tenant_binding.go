// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"log/slog"
	"net/http"
)

// tenantProjectAllowed enforces the tenant-to-project binding for a verified
// tenant op. bound is the project stored on the tenant's record, "" when the
// tenant has no record or no binding yet. A legacy master-signed token is not
// held to the binding: its project claim is unauthenticated. On refusal it
// writes the 403.
func tenantProjectAllowed(w http.ResponseWriter, c *Claims, bound string) bool {
	if c.legacy || bound == "" || bound == c.Project {
		return true
	}
	slog.Warn("tenant token from another project rejected",
		"tenant", c.Tenant, "bound_project", bound, "token_project", c.Project)
	writeErr(w, http.StatusForbidden, "tenant bound to another project")
	return false
}

// bindProject is the project a successful tenant op binds an unbound tenant
// to: the token's, or "" for a legacy token, which never binds.
func (c *Claims) bindProject() string {
	if c.legacy {
		return ""
	}
	return c.Project
}
