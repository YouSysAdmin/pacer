// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

// Package oidcutil runs a minimal OIDC identity provider for tests.
package oidcutil

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"

	pacoidc "github.com/yousysadmin/pacer/internal/core/oidc"
)

const clientID = "pacer-test"

// IDP answers every code exchange with the claims set by SetClaims.
type IDP struct {
	URL string

	mu     sync.Mutex
	claims map[string]any
}

// SetClaims replaces the ID-token claims. iss, aud and exp are added.
func (p *IDP) SetClaims(claims map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claims = claims
}

// NewIDP starts the provider and stops it when the test ends.
func NewIDP(t *testing.T) *IDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	p := &IDP{}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/auth",
			"token_endpoint":                        p.URL + "/token",
			"jwks_uri":                              p.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		claims := jwt.MapClaims{"iss": p.URL, "aud": clientID, "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}

		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k"
		raw, err := tok.SignedString(key)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		reply(w, map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": raw})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.URL = srv.URL

	return p
}

// Provider returns a pacer OIDC provider backed by p. The caller sets
// only the allowlist fields of cfg.
func (p *IDP) Provider(t *testing.T, cfg pacoidc.Config) *pacoidc.Provider {
	t.Helper()
	cfg.Issuer = p.URL
	cfg.ClientID = clientID
	cfg.ClientSecret = "secret"
	cfg.RedirectURL = "https://pacer.example.com/api/auth/oidc/callback"
	prov, err := pacoidc.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	return prov
}
