// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegisterHealth_BothPaths(t *testing.T) {
	mux := http.NewServeMux()
	registerHealth(mux, "v-test", "c1")
	for _, p := range []string{"/healthz", "/health"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, p, nil))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"version":"v-test"`) {
			t.Fatalf("GET %s = %d %q", p, rr.Code, rr.Body.String())
		}
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthy", nil))
	if rr.Code == http.StatusOK {
		t.Fatal("GET /healthy = 200: the mux matches more than the two health paths")
	}
}
