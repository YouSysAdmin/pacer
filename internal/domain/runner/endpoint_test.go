// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package runner

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/callback"
	"github.com/yousysadmin/pacer/internal/core/env"
	auditmodel "github.com/yousysadmin/pacer/internal/models/audit"
	instancemodel "github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	poolmodel "github.com/yousysadmin/pacer/internal/models/pool"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

var hmacKey = []byte("test-runner-callback-key-32-bytes-yes")

type harness struct {
	app *fiber.App
	rt  *env.Runtime
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	h := &Handler{Runtime: rt, HMACKey: hmacKey}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Post("/api/runner/register", h.Register)
	app.Post("/api/runner/complete", h.Complete)
	app.Post("/api/runner/error", h.Error)

	return &harness{app: app, rt: rt}
}

func (h *harness) postJSON(t *testing.T, path string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	return resp
}

func seedProjectAndPool(t *testing.T, rt *env.Runtime) {
	t.Helper()
	if err := rt.Store.Project.Put(t.Context(), &projectmodel.Project{
		ID: "p-1", Name: "demo", Scope: projectmodel.ScopeRepo,
	}); err != nil {
		t.Fatalf("project: %v", err)
	}

	if err := rt.Store.Pool.Put(t.Context(), &poolmodel.Pool{
		ID: "po-1", ProjectID: "p-1", Name: "default", IsDefault: true, Priority: 100,
		AMIID: "ami-test", InstanceTypes: []string{"t3.large"},
		SubnetIDs: []string{"subnet-1"}, SecurityGroupIDs: []string{"sg-1"},
		MaxConcurrentRunners: 5, MaxRuntimeMinutes: 60, RootVolumeGB: 30, Spot: true,
	}); err != nil {
		t.Fatalf("pool: %v", err)
	}
}

// seedClaimedJob inserts a job in `claimed` status with a known callback
// token + linked instance row. Returns the token string.
func seedClaimedJob(t *testing.T, rt *env.Runtime, jobID, instanceID string) string {
	t.Helper()
	tok, hash := callback.Mint(jobID, hmacKey, time.Hour)
	now := time.Now().UTC()

	j := &jobmodel.Job{
		ID: jobID, GHJobID: time.Now().UnixNano() + int64(len(jobID)), GHRunID: 1, InstallationID: 1,
		RepoFullName: "octocat/hello-world", ProjectID: "p-1", PoolID: "po-1",
		Status: jobmodel.StatusClaimed, InstanceID: instanceID, CallbackTokenHash: hash,
		QueuedAt: now, ClaimedAt: &now, Payload: []byte("{}"),
	}
	if err := rt.Store.Job.Put(t.Context(), j); err != nil {
		t.Fatalf("job Put: %v", err)
	}

	if err := rt.Store.Instance.Put(t.Context(), &instancemodel.Instance{
		ID: instanceID, JobID: jobID, ProjectID: "p-1", PoolID: "po-1",
		State: instancemodel.StateStarting, LaunchedAt: now,
	}); err != nil {
		t.Fatalf("instance Put: %v", err)
	}

	return tok
}

func TestRunner_Register_RejectsBadToken(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	_ = seedClaimedJob(t, h.rt, "j-1", "i-1")

	resp := h.postJSON(t, "/api/runner/register", map[string]any{
		"job_id":         "j-1",
		"instance_id":    "i-1",
		"callback_token": "garbage.token.here",
	})
	if resp.StatusCode != 401 {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}
}

func TestRunner_Register_RejectsCrossJobToken(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tokForJ1 := seedClaimedJob(t, h.rt, "j-1", "i-1")
	_ = seedClaimedJob(t, h.rt, "j-2", "i-2")

	// Token was minted for j-1. Sending it as j-2's token must fail
	// (parsedJobID != in.JobID gate).
	resp := h.postJSON(t, "/api/runner/register", map[string]any{
		"job_id":         "j-2",
		"instance_id":    "i-2",
		"callback_token": tokForJ1,
	})
	if resp.StatusCode != 401 {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}
}

func TestRunner_Register_RejectsBadStatus(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	if _, err := h.rt.DB.DB().ExecContext(t.Context(),
		`UPDATE jobs SET status='running' WHERE id=?`, "j-1"); err != nil {
		t.Fatalf("flip status: %v", err)
	}

	resp := h.postJSON(t, "/api/runner/register", map[string]any{
		"job_id":         "j-1",
		"instance_id":    "i-1",
		"callback_token": tok,
	})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
}

func TestRunner_Register_MissingFields(t *testing.T) {
	h := newHarness(t)
	resp := h.postJSON(t, "/api/runner/register", map[string]any{})
	if resp.StatusCode != 400 {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
}

func TestRunner_Complete_HappyPath(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	// Real flow: register moved the job to running before run.sh
	// finished and the complete callback fired.
	setJobStatus(t, h.rt, "j-1", jobmodel.StatusRunning)

	resp := h.postJSON(t, "/api/runner/complete", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"exit_code":      0,
	})
	if resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	inst, _ := h.rt.Store.Instance.Get(t.Context(), "i-1")
	if inst == nil || inst.State != instancemodel.StateTerminated {
		t.Fatalf("instance state: want terminated, got %v", inst)
	}

	entries, _ := h.rt.Store.Audit.List(t.Context(),
		auditmodel.ListFilter{Action: auditmodel.ActionInstanceTerminated})
	if len(entries) != 1 {
		t.Fatalf("want 1 instance.terminated audit entry, got %d", len(entries))
	}
}

func TestRunner_Complete_RejectsBadToken(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	_ = seedClaimedJob(t, h.rt, "j-1", "i-1")

	resp := h.postJSON(t, "/api/runner/complete", map[string]any{
		"job_id":         "j-1",
		"callback_token": "bogus.token.x",
	})
	if resp.StatusCode != 401 {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}
}

// setJobStatus flips a seeded job's status directly, bypassing the
// Mark* helpers so tests can stage arbitrary lifecycle states.
func setJobStatus(t *testing.T, rt *env.Runtime, jobID string, status jobmodel.Status) {
	t.Helper()
	if _, err := rt.DB.DB().ExecContext(t.Context(),
		`UPDATE jobs SET status=? WHERE id=?`, string(status), jobID); err != nil {
		t.Fatalf("set status: %v", err)
	}
}

func TestRunner_Register_RejectsInstanceMismatch(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	_ = seedClaimedJob(t, h.rt, "j-2", "i-2")

	// Valid token for j-1, but claiming to be j-2's instance. Without
	// the binding check this would repoint j-1 (and the i-2 instance
	// row) at a machine that belongs to a different job.
	resp := h.postJSON(t, "/api/runner/register", map[string]any{
		"job_id":         "j-1",
		"instance_id":    "i-2",
		"callback_token": tok,
	})
	if resp.StatusCode != 401 {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}

	j, _ := h.rt.Store.Job.Get(t.Context(), "j-1")
	if j.Status != jobmodel.StatusClaimed {
		t.Fatalf("job status: want claimed (untouched), got %q", j.Status)
	}

	if j.InstanceID != "i-1" {
		t.Fatalf("job instance_id: want i-1 (untouched), got %q", j.InstanceID)
	}
}

func TestRunner_Complete_RejectedBeforeRegistration(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")

	// Job still claimed = the runner never registered. A complete
	// callback here would stamp the instance terminated for a
	// lifecycle it wasn't part of.
	resp := h.postJSON(t, "/api/runner/complete", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"exit_code":      0,
	})
	if resp.StatusCode != 409 {
		t.Fatalf("status: want 409, got %d", resp.StatusCode)
	}

	inst, _ := h.rt.Store.Instance.Get(t.Context(), "i-1")
	if inst.State != instancemodel.StateStarting {
		t.Fatalf("instance state: want starting (untouched), got %q", inst.State)
	}
}

func TestRunner_Complete_AllowedAfterWebhookRacedAhead(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	// The workflow_job completed webhook usually lands before the
	// runner's own complete callback. The instance still needs its
	// termination recorded.
	setJobStatus(t, h.rt, "j-1", jobmodel.StatusCompleted)

	resp := h.postJSON(t, "/api/runner/complete", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"exit_code":      0,
	})
	if resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	inst, _ := h.rt.Store.Instance.Get(t.Context(), "i-1")
	if inst.State != instancemodel.StateTerminated {
		t.Fatalf("instance state: want terminated, got %q", inst.State)
	}
}

func TestRunner_Complete_RejectedAfterReap(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	setJobStatus(t, h.rt, "j-1", jobmodel.StatusReaped)

	resp := h.postJSON(t, "/api/runner/complete", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"exit_code":      0,
	})
	if resp.StatusCode != 409 {
		t.Fatalf("status: want 409, got %d", resp.StatusCode)
	}
}

func TestRunner_Error_DoesNotRegressTerminalJob(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)

	for _, status := range []jobmodel.Status{
		jobmodel.StatusCompleted, jobmodel.StatusCancelled, jobmodel.StatusReaped,
	} {
		jobID := "j-term-" + string(status)
		instID := "i-term-" + string(status)
		tok := seedClaimedJob(t, h.rt, jobID, instID)
		setJobStatus(t, h.rt, jobID, status)

		// The callback token outlives the job by design. A late or
		// replayed error callback must not flip a terminal job to
		// failed or attach a failure log.
		resp := h.postJSON(t, "/api/runner/error", map[string]any{
			"job_id":         jobID,
			"callback_token": tok,
			"stage":          "run.sh",
			"exit_code":      1,
			"log":            "spoofed failure log",
		})
		if resp.StatusCode != 409 {
			t.Fatalf("%s: status: want 409, got %d", status, resp.StatusCode)
		}

		j, _ := h.rt.Store.Job.Get(t.Context(), jobID)
		if j.Status != status {
			t.Fatalf("%s: job regressed to %q", status, j.Status)
		}

		if j.FailureLog != "" {
			t.Fatalf("%s: failure log attached to terminal job", status)
		}
	}
}

func TestRunner_Error_AllowedWhileRunning(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	setJobStatus(t, h.rt, "j-1", jobmodel.StatusRunning)

	resp := h.postJSON(t, "/api/runner/error", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"stage":          "run.sh",
		"exit_code":      1,
		"log":            "runner crashed mid-job",
	})
	if resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	// Accepted, and the log is kept. The status belongs to the
	// workflow_job webhook while GitHub is still tracking the job.
	j, _ := h.rt.Store.Job.Get(t.Context(), "j-1")
	if j.Status != jobmodel.StatusRunning {
		t.Fatalf("job status: want running, got %q", j.Status)
	}

	if !strings.Contains(j.FailureLog, "runner crashed mid-job") {
		t.Fatalf("log not attached: %q", j.FailureLog)
	}
}

func TestRunner_Error_MarksFailedAndStoresLog(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	setAttempts(t, h.rt, "j-1", maxBootstrapAttempts-1)

	resp := h.postJSON(t, "/api/runner/error", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"stage":          "runner-download",
		"exit_code":      127,
		"line":           42,
		"log":            "curl: command not found\n",
	})
	if resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	got, _ := h.rt.Store.Job.Get(t.Context(), "j-1")
	if got == nil || got.Status != jobmodel.StatusFailed {
		t.Fatalf("job status: want failed, got %v", got)
	}

	if got.FailureStage != "runner-download" {
		t.Fatalf("failure_stage: %q", got.FailureStage)
	}

	if got.FailureLog == "" {
		t.Fatal("failure_log should be captured")
	}
}

func TestRunner_Error_TruncatesOversizedLog(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")

	big := strings.Repeat("x", 80*1024)

	resp := h.postJSON(t, "/api/runner/error", map[string]any{
		"job_id":         "j-1",
		"callback_token": tok,
		"stage":          "bootstrap",
		"log":            big,
	})
	if resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	got, _ := h.rt.Store.Job.Get(t.Context(), "j-1")
	if got == nil {
		t.Fatal("job missing")
	}

	if !strings.Contains(got.FailureLog, "...[truncated]...") {
		t.Fatalf("expected truncation marker, got log of len %d", len(got.FailureLog))
	}

	// Cap is 64 KiB plus the short prefix. Allow generous slack.
	if len(got.FailureLog) > 64*1024+64 {
		t.Fatalf("log not truncated: %d bytes", len(got.FailureLog))
	}
}

func TestSplitRepoFullName(t *testing.T) {
	owner, name, err := splitRepoFullName("octocat/hello-world")
	if err != nil || owner != "octocat" || name != "hello-world" {
		t.Fatalf("good: %q %q %v", owner, name, err)
	}

	// "a/b/c" is accepted today (SplitN with N=2 stops at the first slash).
	// It's not a real GH full_name but the helper isn't responsible for that.
	for _, bad := range []string{"", "no-slash", "/leading", "trailing/", "/"} {
		if _, _, err := splitRepoFullName(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestRunner_Complete_ReplayChangesNothing(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	setJobStatus(t, h.rt, "j-1", jobmodel.StatusRunning)

	var first time.Time
	for n := range 3 {
		resp := h.postJSON(t, "/api/runner/complete", map[string]any{
			"job_id": "j-1", "callback_token": tok, "exit_code": 0,
		})
		if resp.StatusCode != 204 {
			t.Fatalf("call %d: want 204, got %d", n, resp.StatusCode)
		}

		inst, err := h.rt.Store.Instance.Get(t.Context(), "i-1")
		if err != nil || inst == nil || inst.TerminatedAt == nil {
			t.Fatalf("instance: %v %v", inst, err)
		}

		if n == 0 {
			first = *inst.TerminatedAt
		} else if !inst.TerminatedAt.Equal(first) {
			t.Fatal("a replay moved terminated_at")
		}
	}

	entries, _ := h.rt.Store.Audit.List(t.Context(), auditmodel.ListFilter{Action: auditmodel.ActionInstanceTerminated})
	if len(entries) != 1 {
		t.Fatalf("want 1 audit row, got %d", len(entries))
	}
}

func setAttempts(t *testing.T, rt *env.Runtime, jobID string, n int) {
	t.Helper()
	if _, err := rt.DB.DB().ExecContext(t.Context(), `UPDATE jobs SET attempts = ? WHERE id = ?`, n, jobID); err != nil {
		t.Fatal(err)
	}
}

// GitHub still has the job queued when the host fails before its runner
// registered, so another host has to be launched.
func TestRunner_Error_BeforeRegistrationIsRetried(t *testing.T) {
	h := newHarness(t)
	seedProjectAndPool(t, h.rt)
	tok := seedClaimedJob(t, h.rt, "j-1", "i-1")
	body := map[string]any{
		"job_id": "j-1", "callback_token": tok, "stage": "runner-sync",
		"exit_code": 28, "line": 7, "log": "download timed out",
	}
	if resp := h.postJSON(t, "/api/runner/error", body); resp.StatusCode != 204 {
		t.Fatalf("status: want 204, got %d", resp.StatusCode)
	}

	j, _ := h.rt.Store.Job.Get(t.Context(), "j-1")
	if j.Status != jobmodel.StatusQueued || j.Attempts != 1 || j.InstanceID != "" || j.CallbackTokenHash != "" || j.CompletedAt != nil {
		t.Fatalf("not cleanly requeued: %+v", j)
	}

	if j.NextRetryAt == nil || !j.NextRetryAt.After(time.Now()) {
		t.Fatalf("no retry delay: %v", j.NextRetryAt)
	}

	if j.FailureStage != "runner-sync" || !strings.Contains(j.FailureLog, "timed out") {
		t.Fatalf("report lost: %q %q", j.FailureStage, j.FailureLog)
	}

	if resp := h.postJSON(t, "/api/runner/error", body); resp.StatusCode != 401 {
		t.Fatalf("replayed report: want 401, got %d", resp.StatusCode)
	}
}
