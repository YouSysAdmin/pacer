// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yousysadmin/pacer/internal/core/env"
)

func (s *Server) send(t *testing.T, method, path string, headers map[string]string) int {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Host = "pacer.internal:3000"
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := s.app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode
}

func TestCrossOrigin(t *testing.T) {
	const path = "/api/settings/bootstrap-token/rotate"
	srv, _ := newTestServer(t, env.Config{
		Server: env.ServerConfig{PublicURL: "https://pacer.example.com/"},
		Auth:   env.AuthConfig{Disabled: true},
	})
	for name, tc := range map[string]struct {
		method  string
		path    string
		headers map[string]string
		blocked bool
	}{
		"cross-site":           {http.MethodPost, path, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.test"}, true},
		"sibling subdomain":    {http.MethodPost, path, map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://blog.example.com"}, true},
		"import":               {http.MethodPost, "/api/backup/import", map[string]string{"Sec-Fetch-Site": "same-site"}, true},
		"login":                {http.MethodPost, "/api/auth/login", map[string]string{"Sec-Fetch-Site": "cross-site"}, true},
		"delete":               {http.MethodDelete, "/api/pools/x", map[string]string{"Sec-Fetch-Site": "cross-site"}, true},
		"plain http, foreign":  {http.MethodPost, path, map[string]string{"Origin": "http://evil.test"}, true},
		"sandboxed frame":      {http.MethodPost, path, map[string]string{"Origin": "null"}, true},
		"console":              {http.MethodPost, path, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://pacer.example.com"}, false},
		"plain http console":   {http.MethodPost, path, map[string]string{"Origin": "http://pacer.internal:3000"}, false},
		"proxy rewrote Host":   {http.MethodPost, path, map[string]string{"Origin": "https://pacer.example.com"}, false},
		"curl":                 {http.MethodPost, path, nil, false},
		"link from other site": {http.MethodGet, "/api/projects", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := srv.send(t, tc.method, tc.path, tc.headers)
			if (got == http.StatusForbidden) != tc.blocked {
				t.Fatalf("blocked: want %v, got status %d", tc.blocked, got)
			}
		})
	}
}
