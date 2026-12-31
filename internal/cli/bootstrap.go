// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/yousysadmin/pacer/internal/core/auditing"
	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	usermodel "github.com/yousysadmin/pacer/internal/models/user"

	"uuid"
)

// passwordFileName holds the generated password, beside the database.
const passwordFileName = "bootstrap-password"

// bootstrapUser gives auth.local.email a password when no enabled user
// has one: on the first start, and when local login is turned back on
// after every account moved to SSO. The password comes from auth.local.password, or is
// generated and written to a file only the service user can read. It
// never reaches the log, which more people can read and which is kept.
func bootstrapUser(ctx context.Context, rt *env.Runtime) error {
	count, err := rt.Store.User.CountWithPassword(ctx)
	if err != nil {
		return fmt.Errorf("count users: %w", err)
	}

	if count > 0 {
		return nil
	}

	email := rt.Config.Auth.Local.Email
	existing, err := rt.Store.User.Get(ctx, email)
	if err != nil {
		return fmt.Errorf("get user: %w", err)
	}

	if existing != nil && existing.Disabled {
		rt.Log.Error("auth: no user can sign in and auth.local.email is disabled, name another address there", "email", email)

		return nil
	}

	var file string
	plain := rt.Config.Auth.Local.Password
	if plain == "" {
		plain, err = authenticator.GeneratePassword()
		if err != nil {
			return fmt.Errorf("generate password: %w", err)
		}

		file = filepath.Join(filepath.Dir(rt.Config.Database.Path), passwordFileName)
	}

	hash, err := authenticator.HashPassword(plain)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	// File first: a user whose password nobody can read is locked out.
	if file != "" {
		if err := writeSecretFile(file, plain+"\n"); err != nil {
			return fmt.Errorf("write bootstrap password: %w", err)
		}
	}

	u, err := saveBootstrapUser(ctx, rt, existing, hash)
	if err != nil {
		if file != "" {
			_ = os.Remove(file)
		}

		return err
	}

	if file == "" {
		rt.Log.Info("auth: bootstrap user set up with the configured password", "email", u.Email, "user_id", u.ID)

		return nil
	}

	rt.Log.Warn("auth: bootstrap user set up, read the password from the file and then delete it",
		"email", u.Email, "user_id", u.ID, "password_file", file)

	return nil
}

// saveBootstrapUser stores the password on the existing account, or
// creates an admin.
func saveBootstrapUser(ctx context.Context, rt *env.Runtime, existing *usermodel.User, hash string) (*usermodel.User, error) {
	if existing != nil {
		ok, err := rt.Store.User.SetPassword(ctx, existing.ID, hash)
		if err != nil {
			return nil, fmt.Errorf("set password: %w", err)
		}

		if !ok {
			return nil, fmt.Errorf("set password: user %s is gone or disabled", existing.Email)
		}

		auditing.Put(ctx, rt.Store.Audit, "", audit.ActionUserPasswordSet, "user", existing.ID,
			audit.Detail(map[string]any{"via": "bootstrap"}))

		return existing, nil
	}

	u := &usermodel.User{
		ID:           uuid.New().String(),
		Email:        rt.Config.Auth.Local.Email,
		PasswordHash: hash,
		Role:         usermodel.RoleAdmin,
		SuperUser:    true,
	}
	if err := rt.Store.User.Put(ctx, u); err != nil {
		return nil, fmt.Errorf("put user: %w", err)
	}

	auditing.Put(ctx, rt.Store.Audit, "", audit.ActionUserCreated, "user", u.ID,
		audit.Detail(map[string]any{"via": "bootstrap"}))

	return u, nil
}

// writeSecretFile replaces path with a new file of mode 0600. Reusing
// an existing file would keep its mode or follow a link.
func writeSecretFile(path, content string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	_, werr := f.WriteString(content)

	return errors.Join(werr, f.Close())
}
