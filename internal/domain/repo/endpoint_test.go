// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package repo_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/domain/repo"
	"github.com/yousysadmin/pacer/internal/models/audit"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
	repomodel "github.com/yousysadmin/pacer/internal/models/repo"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

func newApp(t *testing.T) (*fiber.App, *env.Runtime) {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	h := &repo.Handler{Runtime: rt}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Post("/api/repos", h.Bind)

	return app, rt
}

func seedProject(t *testing.T, rt *env.Runtime) *projectmodel.Project {
	t.Helper()
	p := &projectmodel.Project{
		ID:    "proj-uuid",
		Name:  "alpha",
		Scope: projectmodel.ScopeRepo,
		Tags:  map[string]string{},
	}
	if err := rt.Store.Project.Put(t.Context(), p); err != nil {
		t.Fatalf("Project.Put: %v", err)
	}

	return p
}

func bind(t *testing.T, app *fiber.App, body map[string]any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/repos", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	return res
}

// A negative cap is unsatisfiable in Job.Claim's comparison, so it
// would park every job for the repo in the queue with nothing logged
// to say why. Reject it at the edge.
func TestRepoBind_RejectsNegativeConcurrencyCap(t *testing.T) {
	app, rt := newApp(t)
	p := seedProject(t, rt)

	res := bind(t, app, map[string]any{
		"full_name":              "octocat/hello-world",
		"project_id":             p.ID,
		"max_concurrent_runners": -1,
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d", res.StatusCode)
	}

	r, err := rt.Store.Repo.Get(t.Context(), "octocat/hello-world")
	if err != nil {
		t.Fatalf("Repo.Get: %v", err)
	}

	if r != nil {
		t.Fatalf("rejected bind must not persist a row, got %+v", r)
	}
}

func TestRepoBind_AcceptsZeroAndPositiveCaps(t *testing.T) {
	app, rt := newApp(t)
	p := seedProject(t, rt)

	for _, tc := range []struct {
		name string
		repo string
		cap  int
	}{
		{"zero means no cap", "octocat/zero", 0},
		{"positive cap", "octocat/three", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := bind(t, app, map[string]any{
				"full_name":              tc.repo,
				"project_id":             p.ID,
				"max_concurrent_runners": tc.cap,
			})
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("status: want 201, got %d", res.StatusCode)
			}

			r, err := rt.Store.Repo.Get(t.Context(), tc.repo)
			if err != nil || r == nil {
				t.Fatalf("Repo.Get: %v %v", r, err)
			}

			if r.MaxConcurrentRunners == nil || *r.MaxConcurrentRunners != tc.cap {
				t.Fatalf("cap: want %d, got %v", tc.cap, r.MaxConcurrentRunners)
			}
		})
	}
}

func TestRepoBind_MoveIsRefusedWhileJobsAreQueued(t *testing.T) {
	app, rt := newApp(t)
	seedProject(t, rt)
	if err := rt.Store.Project.Put(t.Context(), &projectmodel.Project{ID: "other", Name: "other", Scope: projectmodel.ScopeRepo}); err != nil {
		t.Fatal(err)
	}

	to := func(project string) int {
		t.Helper()

		return bind(t, app, map[string]any{"full_name": "octo/r", "project_id": project}).StatusCode
	}

	if got := to("proj-uuid"); got >= 300 {
		t.Fatalf("bind: %d", got)
	}

	if _, err := rt.DB.DB().ExecContext(t.Context(), `
		INSERT INTO jobs (id, gh_job_id, gh_run_id, repo_full_name, project_id, installation_id, status, payload)
		VALUES ('j', 1, 1, 'octo/r', 'proj-uuid', 1, 'queued', '{}')`); err != nil {
		t.Fatal(err)
	}

	if got := to("other"); got != 409 {
		t.Fatalf("move with a queued job: want 409, got %d", got)
	}

	if got := to("proj-uuid"); got >= 300 {
		t.Fatalf("saving in the same project: %d", got)
	}

	if _, err := rt.DB.DB().ExecContext(t.Context(), `UPDATE jobs SET status = 'completed'`); err != nil {
		t.Fatal(err)
	}

	if got := to("other"); got >= 300 {
		t.Fatalf("move after the job ended: %d", got)
	}
}

func TestRepoUnbind_DecodesThePath(t *testing.T) {
	app, rt := newApp(t)
	app.Delete("/api/repos/:owner/:name", (&repo.Handler{Runtime: rt}).Unbind)
	seedProject(t, rt)
	if err := rt.Store.Repo.Put(t.Context(), &repomodel.Repo{FullName: "octo/a.b", ProjectID: "proj-uuid"}); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]int{"/api/repos/octo/none": 404, "/api/repos/octo/a%2Eb": 204} {
		resp, err := app.Test(httptest.NewRequest("DELETE", path, nil), -1)
		if err != nil {
			t.Fatal(err)
		}

		if resp.StatusCode != want {
			t.Errorf("%s: want %d, got %d", path, want, resp.StatusCode)
		}
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionRepoUnbound})
	if len(entries) != 1 || !strings.Contains(entries[0].Detail, "proj-uuid") {
		t.Fatalf("audit: %+v", entries)
	}
}
