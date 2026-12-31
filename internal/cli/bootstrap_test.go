// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	usermodel "github.com/yousysadmin/pacer/internal/models/user"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

const bootstrapEmail = "ops@example.com"

func bootstrapRuntime(t *testing.T, password string) (rt *env.Runtime, logs *bytes.Buffer, file string) {
	t.Helper()
	dir := t.TempDir()
	rt = runtimeutil.NewRuntime(t, &env.Config{
		Database: env.DatabaseConfig{Path: filepath.Join(dir, "state.db")},
		Auth:     env.AuthConfig{Local: env.AuthLocalConfig{Enabled: true, Email: bootstrapEmail, Password: password}},
	})
	logs = &bytes.Buffer{}
	rt.Log = slog.New(slog.NewTextHandler(logs, nil))

	return rt, logs, filepath.Join(dir, passwordFileName)
}

func mustUser(t *testing.T, rt *env.Runtime) *usermodel.User {
	t.Helper()
	u, err := rt.Store.User.Get(t.Context(), bootstrapEmail)
	if err != nil || u == nil {
		t.Fatalf("user: %v %v", u, err)
	}

	return u
}

func TestBootstrapUser_GeneratedPasswordGoesToAPrivateFile(t *testing.T) {
	rt, logs, file := bootstrapRuntime(t, "")

	// Left over from an earlier bootstrap, readable by everyone.
	if err := os.WriteFile(file, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := bootstrapUser(t.Context(), rt); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	plain := strings.TrimSpace(string(raw))
	if !authenticator.VerifyPassword(mustUser(t, rt).PasswordHash, plain) {
		t.Fatal("the file does not hold the user's password")
	}

	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Errorf("mode: want 0600, got %o", st.Mode().Perm())
	}

	if strings.Contains(logs.String(), plain) || !strings.Contains(logs.String(), file) {
		t.Errorf("the log must name the file and not the password: %s", logs)
	}

	// The next start changes nothing, also after the file is deleted.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	if err := bootstrapUser(t.Context(), rt); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("second start wrote the file again: %v", err)
	}
}

func TestBootstrapUser_ConfiguredPassword(t *testing.T) {
	const password = "correct horse battery"
	rt, logs, file := bootstrapRuntime(t, password)
	if err := bootstrapUser(t.Context(), rt); err != nil {
		t.Fatal(err)
	}

	if !authenticator.VerifyPassword(mustUser(t, rt).PasswordHash, password) {
		t.Error("configured password not used")
	}

	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no file expected: %v", err)
	}

	if strings.Contains(logs.String(), password) {
		t.Error("password logged")
	}
}

func TestBootstrapUser_UnwritableFileCreatesNoUser(t *testing.T) {
	rt, _, _ := bootstrapRuntime(t, "")
	rt.Config.Database.Path = filepath.Join(t.TempDir(), "missing", "state.db")
	if err := bootstrapUser(t.Context(), rt); err == nil {
		t.Fatal("want an error")
	}

	if n, err := rt.Store.User.Count(t.Context()); err != nil || n != 0 {
		t.Fatalf("want no user, got %d %v", n, err)
	}
}

// Local login turned back on after every account moved to SSO.
func TestBootstrapUser_BreakGlass(t *testing.T) {
	const password = "correct horse battery"
	rt, _, _ := bootstrapRuntime(t, password)
	if err := rt.Store.User.Put(t.Context(), &usermodel.User{
		ID: "u1", Email: bootstrapEmail, OIDCIssuer: "https://idp", OIDCSubject: "s1",
	}); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := bootstrapUser(t.Context(), rt); err != nil {
			t.Fatal(err)
		}
	}

	u := mustUser(t, rt)
	if u.ID != "u1" || u.OIDCSubject != "s1" || !authenticator.VerifyPassword(u.PasswordHash, password) {
		t.Fatalf("user: %+v", u)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionUserPasswordSet})
	if len(entries) != 1 || entries[0].TargetID != "u1" {
		t.Fatalf("audit: %+v", entries)
	}
}

func TestBootstrapUser_DisabledAccountStaysDisabled(t *testing.T) {
	rt, logs, file := bootstrapRuntime(t, "")
	if err := rt.Store.User.Put(t.Context(), &usermodel.User{ID: "u1", Email: bootstrapEmail, Disabled: true}); err != nil {
		t.Fatal(err)
	}

	if err := bootstrapUser(t.Context(), rt); err != nil {
		t.Fatal(err)
	}

	if u := mustUser(t, rt); u.PasswordHash != "" || !u.Disabled {
		t.Errorf("user: %+v", u)
	}

	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(logs.String(), "disabled") {
		t.Errorf("file: %v, logs: %s", err, logs)
	}
}
