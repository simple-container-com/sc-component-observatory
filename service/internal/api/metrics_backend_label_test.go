// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSetStoreBackend_RecordsGCS(t *testing.T) {
	SetStoreBackend("gcs")
	rec := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{`observatory_store_backend{backend="gcs"} 1`, `observatory_store_backend{backend="s3"} 0`} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics lacks %q", want)
		}
	}
}
