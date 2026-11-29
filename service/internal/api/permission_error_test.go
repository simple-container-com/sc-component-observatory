// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

func permErr(role string) error {
	return &telemetry.PermissionError{Provider: "gcp", API: "Cloud Logging", Role: role, Err: errors.New("rpc error: code = PermissionDenied")}
}

func assertDenied(t *testing.T, code int, body []byte, role string) {
	t.Helper()
	if code != http.StatusBadGateway {
		t.Fatalf("a denied read must not be a 200 with an empty result; got %d: %s", code, body)
	}
	var out map[string]string
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("body is not JSON: %q", body)
	}
	if out["missing_role"] != role || !strings.Contains(out["error"], role) {
		t.Fatalf("body must name the missing role %q: %v", role, out)
	}
}

func TestLogs_PermissionErrorNamesTheRole(t *testing.T) {
	cfg, prov := newLogsCfg(t, "aws", true)
	prov.err = permErr("roles/logging.viewer")
	rr := do(t, logsMux(cfg), "GET", "/api/v1/services/svc--staging/logs", jwtFor(t, "operator", ""), nil)
	assertDenied(t, rr.Code, rr.Body.Bytes(), "roles/logging.viewer")
}

func TestMetrics_PermissionErrorNamesTheRole(t *testing.T) {
	cfg, prov := newMetricsCfg(t, "aws", true)
	prov.err = permErr("roles/monitoring.viewer")
	rr := do(t, metricsMux(cfg), "GET", "/api/v1/services/svc--staging/metrics", jwtFor(t, "operator", ""), nil)
	assertDenied(t, rr.Code, rr.Body.Bytes(), "roles/monitoring.viewer")
}
