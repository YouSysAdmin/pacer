// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestMigration_RepairsCostOfLateSettledJobs(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = s.Close() }()
	db := s.DB()
	if err := goose.DownTo(db, ".", 8); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`
		PRAGMA foreign_keys = off;
		INSERT INTO jobs (id, gh_job_id, gh_run_id, repo_full_name, project_id, installation_id, status, instance_id, completed_at, estimated_cost_usd, payload) VALUES
			('late',    1, 1, 'o/r', 'p', 1, 'completed', 'i-1', '2026-12-31T13:00:00.123456789Z', 480.5, '{}'),
			('normal',  2, 1, 'o/r', 'p', 1, 'completed', 'i-2', '2026-11-20T10:50:00Z', 0.7, '{}'),
			('alive',   3, 1, 'o/r', 'p', 1, 'completed', 'i-3', '2026-11-20T10:50:00Z', 0.8, '{}'),
			('noprice', 4, 1, 'o/r', 'p', 1, 'failed',    'i-4', '2026-12-31T13:00:00Z', NULL, '{}');
		INSERT INTO instances (id, job_id, project_id, state, price_per_hour, launched_at, terminated_at) VALUES
			('i-1', 'late',    'p', 'terminated', 0.5,  '2026-11-20T10:00:00.5Z', '2026-11-20T11:00:00.5Z'),
			('i-2', 'normal',  'p', 'terminated', 0.5,  '2026-11-20T10:00:00Z', '2026-11-20T11:00:00Z'),
			('i-3', 'alive',   'p', 'running',    0.5,  '2026-11-20T10:00:00Z', NULL),
			('i-4', 'noprice', 'p', 'terminated', NULL, '2026-11-20T10:00:00Z', '2026-11-20T11:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}

	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]float64{"late": 0.5, "normal": 0.7, "alive": 0.8, "noprice": -1} {
		var got float64
		if err := db.QueryRow(`SELECT COALESCE(estimated_cost_usd, -1) FROM jobs WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}

		if got < want-0.001 || got > want+0.001 {
			t.Errorf("%s: cost %v, want %v", id, got, want)
		}
	}
}
