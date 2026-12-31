// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package project_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/domain/project"
	"github.com/yousysadmin/pacer/internal/models/audit"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	poolmodel "github.com/yousysadmin/pacer/internal/models/pool"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

func newApp(t *testing.T) (*fiber.App, *env.Runtime) {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	h := &project.Handler{Runtime: rt}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Post("/api/projects", h.Create)

	return app, rt
}

func postJSON(t *testing.T, app *fiber.App, path string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	return resp
}

func bodyText(t *testing.T, r *http.Response) string {
	t.Helper()
	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(r.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}

	return buf.String()
}

func TestProjectCreate_RejectsReservedTagPrefix(t *testing.T) {
	app, _ := newApp(t)

	cases := []map[string]string{
		{"gha:cost_center": "alpha"},
		{"GHA:something": "x"}, // case-insensitive
		{"gha:": "empty-key-suffix"},
	}
	for _, tags := range cases {
		resp := postJSON(t, app, "/api/projects", map[string]any{
			"name": "demo",
			"tags": tags,
		})
		if resp.StatusCode != 400 {
			t.Errorf("tags %v: want 400, got %d", tags, resp.StatusCode)
		}

		if !strings.Contains(bodyText(t, resp), "reserved") {
			t.Errorf("tags %v: response should mention 'reserved'", tags)
		}
	}
}

func TestProjectCreate_RejectsEmptyTagKey(t *testing.T) {
	app, _ := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{
		"name": "demo",
		"tags": map[string]string{"": "value"},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
}

func TestProjectCreate_OrgScopeRequiresOrgName(t *testing.T) {
	app, _ := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{
		"name":  "demo",
		"scope": "org",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}

	// Friendly label is "Org login". Message should mention it so the
	// SPA's summary banner explains which field needs attention.
	if !strings.Contains(bodyText(t, resp), "Org login") {
		t.Fatal("response should explain that the org login is required")
	}
}

func TestProjectCreate_OrgScopeOK(t *testing.T) {
	app, _ := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{
		"name":            "demo",
		"scope":           "org",
		"org_name":        "octocat",
		"runner_group_id": 0,
	})
	if resp.StatusCode != 201 {
		t.Fatalf("status: want 201, got %d (%s)", resp.StatusCode, bodyText(t, resp))
	}
}

func TestProjectCreate_OrgNameNoSlashOrSpace(t *testing.T) {
	app, _ := newApp(t)
	for _, bad := range []string{"oct/cat", "oct cat", "oct\tcat"} {
		resp := postJSON(t, app, "/api/projects", map[string]any{
			"name":     "demo-" + bad,
			"scope":    "org",
			"org_name": bad,
		})
		if resp.StatusCode != 400 {
			t.Errorf("org_name %q: want 400, got %d", bad, resp.StatusCode)
		}
	}
}

func TestProjectCreate_InvalidScope(t *testing.T) {
	app, _ := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{
		"name":  "demo",
		"scope": "weird",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
}

func TestProjectCreate_NameRequired(t *testing.T) {
	app, _ := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
}

func TestProjectCreate_DefaultsToRepoScope(t *testing.T) {
	app, rt := newApp(t)
	resp := postJSON(t, app, "/api/projects", map[string]any{
		"name": "demo",
	})
	if resp.StatusCode != 201 {
		t.Fatalf("status: want 201, got %d (%s)", resp.StatusCode, bodyText(t, resp))
	}

	got, err := rt.Store.Project.GetByName(t.Context(), "demo")
	if err != nil || got == nil {
		t.Fatalf("GetByName: %v %v", got, err)
	}

	if got.Scope != "repo" {
		t.Fatalf("default scope: want repo, got %q", got.Scope)
	}
}

func TestProjectUpdate_OrgToRepoBlockedWhileJobsActive(t *testing.T) {
	app, rt := newApp(t)
	h := &project.Handler{Runtime: rt}
	app.Put("/api/projects/:id", h.Update)
	ctx := t.Context()

	pr := &projectmodel.Project{ID: "p-org", Name: "orgproj", Scope: projectmodel.ScopeOrg, OrgName: "octo", Tags: map[string]string{}}
	if err := rt.Store.Project.Put(ctx, pr); err != nil {
		t.Fatal(err)
	}

	if err := rt.Store.Pool.Put(ctx, &poolmodel.Pool{ID: "po-1", ProjectID: "p-org", Name: "default", IsDefault: true,
		AMIID: "ami-1", InstanceTypes: []string{"t3.small"}, SubnetIDs: []string{"s-1"}, MaxRuntimeMinutes: 60, MaxConcurrentRunners: 5}); err != nil {
		t.Fatal(err)
	}

	if err := rt.Store.Job.Put(ctx, &jobmodel.Job{ID: "j-1", GHJobID: 1, GHRunID: 1, InstallationID: 1,
		RepoFullName: "octo/r", ProjectID: "p-org", PoolID: "po-1", Status: jobmodel.StatusRunning, Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}

	body := map[string]any{"name": "orgproj", "scope": "repo", "max_concurrent_runners": 0}
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("PUT", "/api/projects/p-org", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, _ := app.Test(req, -1)
	if resp.StatusCode != 400 {
		t.Fatalf("want 400 while jobs active, got %d: %s", resp.StatusCode, bodyText(t, resp))
	}

	// Once the job is terminal the flip is allowed.
	if err := rt.Store.Job.MarkCompleted(ctx, "j-1", time.Now()); err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest("PUT", "/api/projects/p-org", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, _ = app.Test(req, -1)
	if resp.StatusCode != 200 {
		t.Fatalf("want 200 after jobs finished, got %d: %s", resp.StatusCode, bodyText(t, resp))
	}
}

func TestProjectUpdate_ScopeAndOrgAreFixedWhileInUse(t *testing.T) {
	const (
		toOrg    = `{"name":"demo","scope":"org","org_name":"octo"}`
		otherOrg = `{"name":"demo","scope":"org","org_name":"other"}`
		rename   = `{"name":"renamed","scope":"org","org_name":"Octo"}`
	)
	for name, tc := range map[string]struct {
		scope, org, body, sql string
		want                  int
	}{
		"queued job, to org":        {"repo", "", toOrg, `UPDATE jobs SET status = 'queued'`, 400},
		"live instance, to org":     {"repo", "", toOrg, `UPDATE instances SET state = 'running'`, 400},
		"queued job, other org":     {"org", "octo", otherOrg, `UPDATE jobs SET status = 'queued'`, 400},
		"queued job, same org name": {"org", "octo", rename, `UPDATE jobs SET status = 'queued'`, 200},
		"nothing left":              {"repo", "", toOrg, `UPDATE jobs SET status = 'completed'`, 200},
	} {
		t.Run(name, func(t *testing.T) {
			app, rt := newApp(t)
			app.Put("/api/projects/:id", (&project.Handler{Runtime: rt}).Update)
			if err := rt.Store.Project.Put(t.Context(), &projectmodel.Project{ID: "p", Name: "demo", Scope: tc.scope, OrgName: tc.org}); err != nil {
				t.Fatal(err)
			}

			for _, q := range []string{
				`INSERT INTO jobs (id, gh_job_id, gh_run_id, repo_full_name, project_id, installation_id, status, payload) VALUES ('j', 1, 1, 'octo/r', 'p', 1, 'completed', '{}')`,
				`INSERT INTO instances (id, job_id, project_id, state) VALUES ('i', 'j', 'p', 'terminated')`,
				tc.sql,
			} {
				if _, err := rt.DB.DB().ExecContext(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}

			req := httptest.NewRequest("PUT", "/api/projects/p", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req, -1)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tc.want {
				t.Fatalf("want %d, got %d: %s", tc.want, resp.StatusCode, bodyText(t, resp))
			}
		})
	}
}

func TestUpdate_AuditNamesTheChanges(t *testing.T) {
	app, rt := newApp(t)
	app.Put("/api/projects/:id", (&project.Handler{Runtime: rt}).Update)
	if err := rt.Store.Project.Put(t.Context(), &projectmodel.Project{ID: "p", Name: "demo", Scope: "org", OrgName: "octo", OrgGitHubID: 5, Disabled: true}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ body, want string }{
		{`{"name":"demo","scope":"org","org_name":"octo","runner_group_id":3}`, `"changed":["disabled","runner_group_id"]`},
		{`{"name":"demo","scope":"org","org_name":"octo","runner_group_id":3}`, `"changed":[]`},
	} {
		req := httptest.NewRequest("PUT", "/api/projects/p", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, -1)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%v %v", resp, err)
		}

		entries, err := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionProjectUpdated})
		if err != nil || len(entries) == 0 {
			t.Fatalf("audit: %v %v", entries, err)
		}

		if d := entries[0].Detail; !strings.Contains(d, tc.want) || !strings.Contains(d, `"runner_group_id":3`) {
			t.Errorf("want %s in %s", tc.want, d)
		}
	}
}
