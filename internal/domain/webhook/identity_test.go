// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package webhook

import (
	"encoding/json"
	"fmt"
	"testing"

	auditmodel "github.com/yousysadmin/pacer/internal/models/audit"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
	repomodel "github.com/yousysadmin/pacer/internal/models/repo"
)

func queuedFrom(t *testing.T, ghJobID, repoID, ownerID int64) []byte {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(workflowJobQueued("octocat/hello-world", ghJobID, []string{"self-hosted"}), &p); err != nil {
		t.Fatal(err)
	}

	r := p["repository"].(map[string]any)
	r["id"] = repoID
	r["owner"].(map[string]any)["id"] = ownerID
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// jobsAfter delivers one event per id pair and returns the number of
// jobs after each of them.
func (h *harness) jobsAfter(t *testing.T, ids ...[2]int64) []int {
	t.Helper()
	var out []int
	for i, id := range ids {
		resp := h.post(t, queuedFrom(t, int64(100+i), id[0], id[1]), map[string]string{
			"X-GitHub-Event": "workflow_job", "X-GitHub-Delivery": fmt.Sprintf("%s-%d", t.Name(), i),
		})
		if resp.StatusCode != 200 {
			t.Fatalf("delivery %d: %d %s", i, resp.StatusCode, bodyOf(t, resp))
		}

		jobs, err := h.rt.Store.Job.List(t.Context(), jobmodel.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, len(jobs))
	}

	return out
}

func TestWebhook_RepoNameTakenOverIsRefused(t *testing.T) {
	h := newHarness(t)
	seedRepoBoundProject(t, h.rt, "p-1", "demo", "octocat/hello-world", "po-1", "default", true, nil)

	// The first id is pinned, an event without an id changes nothing.
	if got := fmt.Sprint(h.jobsAfter(t, [2]int64{7, 1}, [2]int64{7, 1}, [2]int64{8, 1}, [2]int64{0, 0})); got != "[1 2 2 3]" {
		t.Fatalf("jobs: %s", got)
	}

	if n := countAudit(t, h, auditmodel.ActionJobIdentityMismatch); n != 1 {
		t.Fatalf("audit rows: %d", n)
	}

	// Saving the binding again keeps the pin. Unbinding drops it.
	ctx := t.Context()
	if err := h.rt.Store.Repo.Put(ctx, &repomodel.Repo{FullName: "octocat/hello-world", ProjectID: "p-1"}); err != nil {
		t.Fatal(err)
	}

	if r, _ := h.rt.Store.Repo.Get(ctx, "octocat/hello-world"); r.GitHubID != 7 {
		t.Fatalf("pin after a save: %d", r.GitHubID)
	}

	if err := h.rt.Store.Repo.Delete(ctx, "octocat/hello-world"); err != nil {
		t.Fatal(err)
	}

	if err := h.rt.Store.Repo.Put(ctx, &repomodel.Repo{FullName: "octocat/hello-world", ProjectID: "p-1"}); err != nil {
		t.Fatal(err)
	}

	if r, _ := h.rt.Store.Repo.Get(ctx, "octocat/hello-world"); r.GitHubID != 0 {
		t.Fatalf("pin after unbinding: %d", r.GitHubID)
	}
}

func TestWebhook_OrgNameTakenOverIsRefused(t *testing.T) {
	h := newHarness(t)
	seedOrgScopedProject(t, h.rt, "p-org", "demo", "octocat", "po-1", "default")
	if got := fmt.Sprint(h.jobsAfter(t, [2]int64{7, 1}, [2]int64{9, 1}, [2]int64{7, 2})); got != "[1 2 2]" {
		t.Fatalf("jobs: %s", got)
	}

	// The pin survives a save and goes with the org name.
	for _, tc := range []struct {
		org  string
		want int64
	}{{"Octocat", 1}, {"other", 0}} {
		if err := h.rt.Store.Project.Put(t.Context(), &projectmodel.Project{
			ID: "p-org", Name: "demo", Scope: projectmodel.ScopeOrg, OrgName: tc.org,
		}); err != nil {
			t.Fatal(err)
		}

		if p, _ := h.rt.Store.Project.Get(t.Context(), "p-org"); p.OrgGitHubID != tc.want {
			t.Errorf("%s: pin %d, want %d", tc.org, p.OrgGitHubID, tc.want)
		}
	}
}

// A runner registered outside of pacer can carry any name.
func TestWebhook_RunnerNameMustMatchAnInstanceOfThePool(t *testing.T) {
	h := newHarness(t)
	seedRepoBoundProject(t, h.rt, "p-1", "demo", "octocat/hello-world", "po-1", "default", true, nil)
	seedRunningJob(t, h, "job-A", "i-aaa", 1001)
	seedRunningJob(t, h, "job-B", "i-bbb", 1002)
	if _, err := h.rt.DB.DB().ExecContext(t.Context(), `UPDATE instances SET pool_id = NULL WHERE id = 'i-bbb'`); err != nil {
		t.Fatal(err)
	}

	for i, name := range []string{"ghr-i-bbb", "ghr-i-none"} {
		h.post(t, workflowJobOnRunner("in_progress", "octocat/hello-world", 1001, "", name),
			map[string]string{"X-GitHub-Event": "workflow_job", "X-GitHub-Delivery": fmt.Sprintf("d-%d", i)})
		j, err := h.rt.Store.Job.Get(t.Context(), "job-A")
		if err != nil || j.RunnerInstanceID != "" {
			t.Errorf("%s: bound to %q %v", name, j.RunnerInstanceID, err)
		}
	}
}
