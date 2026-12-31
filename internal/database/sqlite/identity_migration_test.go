// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package sqlite

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestMigration_IdentityPinsKeepUsers(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = s.Close() }()
	db := s.DB()
	if err := goose.DownTo(db, ".", 9); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`
		INSERT INTO users (id, email, password_hash, oidc_subject, role, super_user, disabled, refresh_version, created_at) VALUES
			('u1', 'a@example.com', 'h', 's1', 'admin', 1, 0, 7, '2026-01-02T03:04:05Z'),
			('u2', 'b@example.com', 'h', NULL, 'user',  0, 1, 0, '2026-01-02T03:04:05Z')`); err != nil {
		t.Fatal(err)
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}

	var n int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM users
		WHERE (id = 'u1' AND email = 'a@example.com' AND password_hash = 'h' AND oidc_subject = 's1' AND oidc_issuer IS NULL
		       AND super_user = 1 AND refresh_version = 7 AND created_at LIKE '2026-01-02%')
		   OR (id = 'u2' AND disabled = 1 AND role = 'user' AND oidc_subject IS NULL)`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows kept: %d %v", n, err)
	}
}

func TestOpen_KeepsTheFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	for _, existing := range []bool{false, true} {
		if existing {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := s.DB().Exec(`INSERT INTO users (id, email) VALUES ('u', 'e') ON CONFLICT DO NOTHING`); err != nil {
			t.Fatal(err)
		}

		for _, name := range []string{path, path + "-wal", path + "-shm"} {
			st, err := os.Stat(name)
			if err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("existing=%v %s: %v %v", existing, filepath.Base(name), st, err)
			}
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
