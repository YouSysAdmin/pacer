// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	pacoidc "github.com/yousysadmin/pacer/internal/core/oidc"
	authdomain "github.com/yousysadmin/pacer/internal/domain/auth"
	"github.com/yousysadmin/pacer/internal/models/audit"
	usermodel "github.com/yousysadmin/pacer/internal/models/user"
	"github.com/yousysadmin/pacer/internal/testutil/oidcutil"
)

// signIn runs the whole flow and returns where it ends and whether a
// session was issued.
func (s *Server) signIn(t *testing.T, idp *oidcutil.IDP, sub, email string) (location string, ok bool) {
	t.Helper()
	location, ck := s.signInCookie(t, idp, sub, email)

	return location, ck != nil
}

func (s *Server) signInCookie(t *testing.T, idp *oidcutil.IDP, sub, email string) (string, *http.Cookie) {
	t.Helper()
	start := s.request(t, "GET", "/api/auth/oidc/start")
	loc, err := url.Parse(start.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	q := loc.Query()
	idp.SetClaims(map[string]any{"sub": sub, "email": email, "email_verified": true, "nonce": q.Get("nonce")})
	back := s.request(t, "GET", "/api/auth/oidc/callback?code=c&state="+q.Get("state"), responseCookie(start, pacoidc.StateCookie))

	return back.Header.Get("Location"), responseCookie(back, authdomain.SessionCookie)
}

func TestOIDCLinking(t *testing.T) {
	const email = "a@example.com"
	for name, tc := range map[string]struct {
		issuer, subject string
		disabled        bool
		wantOK          bool
	}{
		"local account":        {wantOK: true},
		"same identity":        {issuer: "idp", subject: "s1", wantOK: true},
		"address was reused":   {issuer: "idp", subject: "s-old"},
		"moved to another IdP": {issuer: "https://old.example", subject: "s-old", wantOK: true},
		"disabled account":     {disabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			idp := oidcutil.NewIDP(t)
			srv, rt := sessionServer(t, idp.Provider(t, pacoidc.Config{AllowedDomains: []string{"example.com"}}))
			issuer := tc.issuer
			if issuer == "idp" {
				issuer = idp.URL
			}

			before := usermodel.User{ID: "u1", Email: email, PasswordHash: "h", OIDCIssuer: issuer, OIDCSubject: tc.subject, Disabled: tc.disabled}
			if err := rt.Store.User.Put(t.Context(), &before); err != nil {
				t.Fatal(err)
			}

			loc, ck := srv.signInCookie(t, idp, "s1", email)
			ok := ck != nil
			if ok {
				if got := srv.request(t, "GET", "/api/projects", ck).StatusCode; got != 200 {
					t.Errorf("the new session does not work: %d", got)
				}
			}

			if ok != tc.wantOK {
				t.Fatalf("session=%v, redirected to %s", ok, loc)
			}

			u, err := rt.Store.User.GetByID(t.Context(), "u1")
			if err != nil {
				t.Fatal(err)
			}

			logins, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionOIDCLoginOK})
			if !tc.wantOK {
				if u.OIDCSubject != tc.subject || u.PasswordHash != "h" || len(logins) != 0 {
					t.Errorf("a refused sign-in changed the account: %+v", u)
				}

				return
			}

			if u.OIDCSubject != "s1" || u.OIDCIssuer != idp.URL {
				t.Errorf("identity: %+v", u)
			}

			if tc.subject != "s1" && u.PasswordHash != "" {
				t.Error("linking must drop the local password")
			}

			if linked := tc.subject != "s1"; (u.RefreshVersion == 1) != linked {
				t.Errorf("sessions from before the link: version %d", u.RefreshVersion)
			}

			if len(logins) != 1 || logins[0].ActorEmail != email {
				t.Errorf("login audit: %+v", logins)
			}
		})
	}
}

func TestOIDCLinking_ReusedAddressIsExplained(t *testing.T) {
	idp := oidcutil.NewIDP(t)
	srv, rt := sessionServer(t, idp.Provider(t, pacoidc.Config{}))
	if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: "u1", Email: "a@example.com", OIDCIssuer: idp.URL, OIDCSubject: "s-old"}); err != nil {
		t.Fatal(err)
	}

	loc, _ := srv.signIn(t, idp, "s1", "a@example.com")
	if !strings.Contains(loc, "sso_access_denied") {
		t.Errorf("redirect: %s", loc)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{})
	if len(entries) != 1 || !strings.Contains(entries[0].Detail, "another identity") {
		t.Errorf("audit: %+v", entries)
	}
}

// The actor in the log is the signed-in user, not only an address.
func TestAudit_RecordsTheSignedInUser(t *testing.T) {
	srv, rt := sessionServer(t, nil)
	if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: "u1", Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}

	resp := srv.requestJSON(t, "POST", "/api/projects", `{"name":"demo"}`, mintSession(t, "u1", "a@example.com", 0))
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d", resp.StatusCode)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionProjectCreated})
	if len(entries) != 1 || entries[0].ActorUserID != "u1" || entries[0].ActorEmail != "a@example.com" {
		t.Fatalf("audit: %+v", entries)
	}
}

func TestServer_TimeoutsAndLimits(t *testing.T) {
	srv, _ := sessionServer(t, nil)
	cfg := srv.app.Config()
	if cfg.ReadTimeout != readTimeout || cfg.IdleTimeout != idleTimeout || cfg.WriteTimeout != writeTimeout || cfg.Concurrency <= maxConnections {
		t.Fatalf("read=%v idle=%v concurrency=%d", cfg.ReadTimeout, cfg.IdleTimeout, cfg.Concurrency)
	}
}
