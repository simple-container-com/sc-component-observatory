// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
)

// oidcLikeToken is an RS256 token shaped like the Google OIDC token Cloud
// Scheduler puts in Authorization.
func oidcLikeToken(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://accounts.google.com", "aud": "https://obs-abc.a.run.app",
		"email": "sc-1234@p.iam.gserviceaccount.com", "op": OpScheduler,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestJWTMiddleware_AppAuthHeader(t *testing.T) {
	var seen *Claims
	h := JWTMiddleware([]byte(testKey))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	scheduler := jwtFor(t, OpScheduler, "")
	operator := jwtFor(t, OpOperator, "")
	oidc := oidcLikeToken(t)

	for name, tc := range map[string]struct {
		headers map[string]string
		cookie  string
		want    int
		wantOp  string
	}{
		"valid X-SC alone":                  {headers: map[string]string{AppAuthHeader: "Bearer " + scheduler}, want: 200, wantOp: OpScheduler},
		"OIDC in Authorization, valid X-SC": {headers: map[string]string{"Authorization": "Bearer " + oidc, AppAuthHeader: "Bearer " + scheduler}, want: 200, wantOp: OpScheduler},
		"invalid X-SC, valid Authorization": {headers: map[string]string{"Authorization": "Bearer " + operator, AppAuthHeader: "Bearer not-a-jwt"}, want: 401},
		"X-SC without Bearer prefix":        {headers: map[string]string{"Authorization": "Bearer " + operator, AppAuthHeader: scheduler}, want: 401},
		"empty X-SC, valid cookie":          {headers: map[string]string{AppAuthHeader: ""}, cookie: operator, want: 401},
		"X-SC signed with OIDC key":         {headers: map[string]string{AppAuthHeader: "Bearer " + oidc}, want: 401},
		"absent X-SC, Authorization works":  {headers: map[string]string{"Authorization": "Bearer " + operator}, want: 200, wantOp: OpOperator},
		"absent X-SC, cookie works":         {cookie: operator, want: 200, wantOp: OpOperator},
		"OIDC alone is not an app JWT":      {headers: map[string]string{"Authorization": "Bearer " + oidc}, want: 401},
	} {
		seen = nil
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		for k, v := range tc.headers {
			req.Header[http.CanonicalHeaderKey(k)] = []string{v}
		}
		if tc.cookie != "" {
			req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tc.cookie})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, tc.want)
			continue
		}
		if tc.wantOp != "" && (seen == nil || seen.Op != tc.wantOp) {
			t.Errorf("%s: claims %+v, want op %q", name, seen, tc.wantOp)
		}
	}
}

func TestHistory_RequiresOperatorOp(t *testing.T) {
	reg := registry.NewInMemoryStore()
	if err := reg.Put(context.Background(), registry.ServiceRecord{Stack: "svc--staging"}); err != nil {
		t.Fatal(err)
	}
	cfg := &HealthConfig{Registry: reg}
	m := http.NewServeMux()
	m.Handle("GET /api/v1/services/{stack}/health", JWTMiddleware([]byte(testKey))(http.HandlerFunc(cfg.History)))

	for name, tc := range map[string]struct {
		token string
		want  int
	}{
		"operator":  {jwtFor(t, OpOperator, ""), http.StatusOK},
		"register":  {jwtFor(t, OpRegister, "svc--staging"), http.StatusForbidden},
		"scheduler": {jwtFor(t, OpScheduler, ""), http.StatusForbidden},
		"unknown":   {jwtFor(t, "something-else", ""), http.StatusForbidden},
	} {
		rec := do(t, m, http.MethodGet, "/api/v1/services/svc--staging/health", tc.token, nil)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", name, rec.Code, tc.want, rec.Body.String())
		}
	}
}
