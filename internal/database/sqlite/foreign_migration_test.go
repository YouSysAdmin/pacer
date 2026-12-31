// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// Deliveries of older versions must not look interrupted.
func TestMigration_KeepsOldDeliveriesHandled(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = s.Close() }()
	db := s.DB()
	if err := goose.DownTo(db, ".", 10); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`INSERT INTO webhook_deliveries (id, event, payload) VALUES ('d', 'ping', '{}')`); err != nil {
		t.Fatal(err)
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries WHERE processed = 1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("handled: %d %v", n, err)
	}
}
