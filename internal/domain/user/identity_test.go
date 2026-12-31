// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package user

import (
	"testing"

	usermodel "github.com/yousysadmin/pacer/internal/models/user"
	"github.com/yousysadmin/pacer/internal/testutil"
)

func mustPut(t *testing.T, s *Store, users ...usermodel.User) {
	t.Helper()
	for _, u := range users {
		if err := s.Put(t.Context(), &u); err != nil {
			t.Fatal(err)
		}
	}
}

func mustGet(t *testing.T, s *Store, id string) *usermodel.User {
	t.Helper()
	u, err := s.GetByID(t.Context(), id)
	if err != nil || u == nil {
		t.Fatalf("GetByID %s: %v %v", id, u, err)
	}

	return u
}

func TestUser_OIDCSubjectIsScopedToItsIssuer(t *testing.T) {
	s := NewStore(testutil.OpenTestDB(t))
	mustPut(t, s,
		usermodel.User{ID: "a", Email: "a@example.com", OIDCIssuer: "https://one", OIDCSubject: "s"},
		usermodel.User{ID: "b", Email: "b@example.com", OIDCIssuer: "https://two", OIDCSubject: "s"})

	for issuer, want := range map[string]string{"https://one": "a", "https://two": "b", "https://three": "", "": ""} {
		u, err := s.GetByOIDCSubject(t.Context(), issuer, "s")
		if err != nil {
			t.Fatal(err)
		}

		got := ""
		if u != nil {
			got = u.ID
		}

		if got != want {
			t.Errorf("%q: want %q, got %q", issuer, want, got)
		}
	}

	if err := s.Put(t.Context(), &usermodel.User{ID: "c", Email: "c@example.com", OIDCIssuer: "https://one", OIDCSubject: "s"}); err == nil {
		t.Error("two users with one identity accepted")
	}
}

func TestUser_LinkOIDC_DropsThePassword(t *testing.T) {
	s := NewStore(testutil.OpenTestDB(t))
	mustPut(t, s,
		usermodel.User{ID: "on", Email: "on@example.com", PasswordHash: "h"},
		usermodel.User{ID: "off", Email: "off@example.com", PasswordHash: "h", Disabled: true})

	if ok, err := s.LinkOIDC(t.Context(), "on", "https://one", "s1"); err != nil || !ok {
		t.Fatalf("link: %v %v", ok, err)
	}

	if u := mustGet(t, s, "on"); u.OIDCIssuer != "https://one" || u.OIDCSubject != "s1" || u.PasswordHash != "" || u.RefreshVersion != 1 {
		t.Errorf("linked: %+v", u)
	}

	if ok, err := s.LinkOIDC(t.Context(), "off", "https://one", "s2"); err != nil || ok {
		t.Errorf("disabled user linked: %v %v", ok, err)
	}
}

func TestUser_SettleOIDCLinks(t *testing.T) {
	s := NewStore(testutil.OpenTestDB(t))
	mustPut(t, s,
		usermodel.User{ID: "old", Email: "old@example.com", OIDCSubject: "s1", PasswordHash: "h"},
		usermodel.User{ID: "new", Email: "new@example.com", OIDCIssuer: "https://prev", OIDCSubject: "s2"},
		usermodel.User{ID: "local", Email: "local@example.com", PasswordHash: "h"})
	if err := s.SettleOIDCLinks(t.Context(), "https://now"); err != nil {
		t.Fatal(err)
	}

	// A restart must not end SSO sessions.
	if err := s.SettleOIDCLinks(t.Context(), "https://now"); err != nil {
		t.Fatal(err)
	}

	if u := mustGet(t, s, "old"); u.OIDCIssuer != "https://now" || u.PasswordHash != "" || u.RefreshVersion != 1 {
		t.Errorf("old: %+v", u)
	}

	if u := mustGet(t, s, "new"); u.OIDCIssuer != "https://prev" || u.RefreshVersion != 0 {
		t.Errorf("new: %+v", u)
	}

	if u := mustGet(t, s, "local"); u.OIDCIssuer != "" || u.PasswordHash != "h" {
		t.Errorf("local: %+v", u)
	}
}

func TestUser_SetPassword(t *testing.T) {
	s := NewStore(testutil.OpenTestDB(t))
	mustPut(t, s,
		usermodel.User{ID: "on", Email: "on@example.com"},
		usermodel.User{ID: "off", Email: "off@example.com", PasswordHash: "h", Disabled: true})

	count := func() int {
		t.Helper()
		n, err := s.CountWithPassword(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	if count() != 0 {
		t.Error("a disabled user cannot sign in")
	}

	if ok, err := s.SetPassword(t.Context(), "on", "new"); err != nil || !ok {
		t.Fatalf("SetPassword: %v %v", ok, err)
	}

	if u := mustGet(t, s, "on"); u.PasswordHash != "new" || u.RefreshVersion != 1 || count() != 1 {
		t.Errorf("after: %+v count=%d", u, count())
	}

	for _, id := range []string{"off", "missing"} {
		if ok, err := s.SetPassword(t.Context(), id, "new"); err != nil || ok {
			t.Errorf("%s: %v %v", id, ok, err)
		}
	}
}
