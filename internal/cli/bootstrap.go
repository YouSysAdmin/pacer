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

	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/core/env"
	usermodel "github.com/yousysadmin/pacer/internal/models/user"

	"uuid"
)

// passwordFileName holds the generated password, beside the database.
const passwordFileName = "bootstrap-password"

// bootstrapUser inserts the first operator user when the users table
// is empty. The password comes from auth.local.password, or is
// generated and written to a file only the service user can read. It
// never reaches the log, which more people can read and which is kept.
func bootstrapUser(ctx context.Context, rt *env.Runtime) error {
	count, err := rt.Store.User.Count(ctx)
	if err != nil {
		return fmt.Errorf("count users: %w", err)
	}

	if count > 0 {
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

	u := &usermodel.User{
		ID:           uuid.New().String(),
		Email:        rt.Config.Auth.Local.Email,
		PasswordHash: hash,
		Role:         usermodel.RoleAdmin,
		SuperUser:    true,
	}
	if err := rt.Store.User.Put(ctx, u); err != nil {
		if file != "" {
			_ = os.Remove(file)
		}

		return fmt.Errorf("put user: %w", err)
	}

	if file == "" {
		rt.Log.Info("auth: bootstrap user created with the configured password", "email", u.Email, "user_id", u.ID)

		return nil
	}

	rt.Log.Warn("auth: bootstrap user created, read the password from the file and then delete it",
		"email", u.Email, "user_id", u.ID, "password_file", file)

	return nil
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
