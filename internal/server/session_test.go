// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/core/env"
	pacoidc "github.com/yousysadmin/pacer/internal/core/oidc"
	authdomain "github.com/yousysadmin/pacer/internal/domain/auth"
	usermodel "github.com/yousysadmin/pacer/internal/models/user"
	"github.com/yousysadmin/pacer/internal/testutil/oidcutil"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

var sessionSecret = strings.Repeat("k", 32)

func sessionServer(t *testing.T, prov *pacoidc.Provider) (*Server, *env.Runtime) {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{
		GitHub: env.GitHubConfig{Disabled: true},
		AWS:    env.AWSConfig{Disabled: true},
		Auth:   env.AuthConfig{JWTSecret: sessionSecret, Local: env.AuthLocalConfig{Enabled: prov == nil}},
	})
	rt.Log = slog.New(slog.DiscardHandler)
	rt.OIDC = prov
	srv, err := New(Options{Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}

	return srv, rt
}

func (s *Server) request(t *testing.T, method, path string, cookies ...*http.Cookie) *http.Response {
	t.Helper()

	return s.requestJSON(t, method, path, "", cookies...)
}

func (s *Server) requestJSON(t *testing.T, method, path, body string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}

	resp, err := s.app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

func mintSession(t *testing.T, id, email string, version int) *http.Cookie {
	t.Helper()

	return mintSessionBy(t, authenticator.MethodLocal, id, email, version)
}

func mintSessionBy(t *testing.T, method, id, email string, version int) *http.Cookie {
	t.Helper()
	tok, err := authenticator.CreateToken(sessionSecret, method, id, email, version, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	return &http.Cookie{Name: authdomain.SessionCookie, Value: tok}
}

func responseCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}

	return nil
}

func TestLogout_EndsEverySessionOfTheUser(t *testing.T) {
	srv, rt := sessionServer(t, nil)
	for _, id := range []string{"u1", "u2"} {
		if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: id, Email: id + "@example.com"}); err != nil {
			t.Fatal(err)
		}
	}

	mine, copied, other := mintSession(t, "u1", "u1@example.com", 0), mintSession(t, "u1", "u1@example.com", 0), mintSession(t, "u2", "u2@example.com", 0)
	if got := srv.request(t, "GET", "/api/projects", mine).StatusCode; got != 200 {
		t.Fatalf("before logout: %d", got)
	}

	resp := srv.request(t, "POST", "/api/auth/logout", mine)
	if ck := responseCookie(resp, authdomain.SessionCookie); resp.StatusCode != 204 || ck == nil || ck.Value != "" {
		t.Fatalf("logout: %d %+v", resp.StatusCode, ck)
	}

	for name, tc := range map[string]struct {
		ck   *http.Cookie
		want int
	}{"same": {mine, 401}, "copied": {copied, 401}, "other user": {other, 200}} {
		if got := srv.request(t, "GET", "/api/projects", tc.ck).StatusCode; got != tc.want {
			t.Errorf("%s: want %d, got %d", name, tc.want, got)
		}
	}

	// A revoked cookie must not be able to sign out the next session.
	next := mintSession(t, "u1", "u1@example.com", 1)
	srv.request(t, "POST", "/api/auth/logout", copied)
	if got := srv.request(t, "GET", "/api/projects", next).StatusCode; got != 200 {
		t.Errorf("new session after a replayed logout: %d", got)
	}

	if got := srv.request(t, "POST", "/api/auth/logout").StatusCode; got != 204 {
		t.Errorf("logout without a session: %d", got)
	}
}

func TestLogout_StoreErrorIsReported(t *testing.T) {
	srv, rt := sessionServer(t, nil)
	ck := mintSession(t, "u1", "u1@example.com", 0)
	_ = rt.DB.Close()
	resp := srv.request(t, "POST", "/api/auth/logout", ck)
	if resp.StatusCode != 500 {
		t.Fatalf("want 500, got %d", resp.StatusCode)
	}

	if cleared := responseCookie(resp, authdomain.SessionCookie); cleared != nil {
		t.Error("without the cookie another try could not end the sessions")
	}
}

func TestSession_AllowlistRemovalEndsIt(t *testing.T) {
	idp := oidcutil.NewIDP(t)
	for name, tc := range map[string]struct {
		cfg  pacoidc.Config
		want int
	}{
		"no allowlist":     {pacoidc.Config{}, 200},
		"domain listed":    {pacoidc.Config{AllowedDomains: []string{"example.com"}}, 200},
		"domain removed":   {pacoidc.Config{AllowedDomains: []string{"other.com"}}, 401},
		"email listed":     {pacoidc.Config{AllowedEmails: []string{"a@example.com"}}, 200},
		"email removed":    {pacoidc.Config{AllowedEmails: []string{"b@example.com"}}, 401},
		"groups only":      {pacoidc.Config{GroupsClaim: "groups", AllowedGroups: []string{"ops"}}, 200},
		"unverified email": {pacoidc.Config{RequireEmailVerified: true}, 200},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rt := sessionServer(t, idp.Provider(t, tc.cfg))
			if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: "u1", Email: "a@example.com", OIDCSubject: "s1"}); err != nil {
				t.Fatal(err)
			}

			if got := srv.request(t, "GET", "/api/projects", mintSessionBy(t, authenticator.MethodOIDC, "u1", "a@example.com", 0)).StatusCode; got != tc.want {
				t.Errorf("want %d, got %d", tc.want, got)
			}
		})
	}
}

// The stored row keeps the address of the first sign-in, so a user
// renamed at the IdP must be judged by the address in the ID token.
func TestOIDCSignIn_AfterEmailChange(t *testing.T) {
	idp := oidcutil.NewIDP(t)
	srv, rt := sessionServer(t, idp.Provider(t, pacoidc.Config{
		RequireEmailVerified: true, AllowedDomains: []string{"new.example"},
	}))
	if err := rt.Store.User.Put(t.Context(), &usermodel.User{
		ID: "u1", Email: "a@old.example", OIDCSubject: "s1", RefreshVersion: 3,
	}); err != nil {
		t.Fatal(err)
	}

	start := srv.request(t, "GET", "/api/auth/oidc/start")
	loc, err := url.Parse(start.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	q := loc.Query()
	idp.SetClaims(map[string]any{
		"sub": "s1", "email": "A@New.example", "email_verified": true, "nonce": q.Get("nonce"),
	})

	back := srv.request(t, "GET", "/api/auth/oidc/callback?code=c&state="+q.Get("state"), responseCookie(start, pacoidc.StateCookie))
	ck := responseCookie(back, authdomain.SessionCookie)
	if ck == nil || back.Header.Get("Location") != "/" {
		t.Fatalf("sign-in failed: %d %s", back.StatusCode, back.Header.Get("Location"))
	}

	if got := srv.request(t, "GET", "/api/projects", ck).StatusCode; got != 200 {
		t.Fatalf("session after sign-in: want 200, got %d", got)
	}
}

func TestSession_EndsWithItsSignInMethod(t *testing.T) {
	idp := oidcutil.NewIDP(t)
	for name, tc := range map[string]struct {
		prov   *pacoidc.Provider
		method string
		want   int
	}{
		"local":          {nil, authenticator.MethodLocal, 200},
		"local, now SSO": {idp.Provider(t, pacoidc.Config{}), authenticator.MethodLocal, 401},
		"SSO":            {idp.Provider(t, pacoidc.Config{}), authenticator.MethodOIDC, 200},
		"SSO, now local": {nil, authenticator.MethodOIDC, 401},
		"older token":    {nil, "", 401},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rt := sessionServer(t, tc.prov)
			if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: "u1", Email: "a@example.com"}); err != nil {
				t.Fatal(err)
			}

			if got := srv.request(t, "GET", "/api/projects", mintSessionBy(t, tc.method, "u1", "a@example.com", 0)).StatusCode; got != tc.want {
				t.Errorf("want %d, got %d", tc.want, got)
			}
		})
	}
}
