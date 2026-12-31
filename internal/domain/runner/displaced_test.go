// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/ec2identity"
	"github.com/yousysadmin/pacer/internal/core/env"
	instancemodel "github.com/yousysadmin/pacer/internal/models/instance"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// hookMinter runs onMint while the JIT config is being minted.
type hookMinter struct{ onMint func() }

func (m hookMinter) JITConfig(context.Context, int64, string, string, string, []string, int) (string, int64, error) {
	if m.onMint != nil {
		m.onMint()
	}

	return "jit", 42, nil
}

func (m hookMinter) JITConfigOrg(ctx context.Context, _ int64, _ string, _ string, _ []string, _ int) (string, int64, error) {
	return m.JITConfig(ctx, 0, "", "", "", nil, 0)
}

func displacedHarness(t *testing.T, onMint func(rt *env.Runtime)) (*harness, map[string]string) {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	rt.BootstrapAPIToken.Store("boot")
	seedProjectAndPool(t, rt)
	h := &Handler{Runtime: rt, HMACKey: hmacKey, Identity: ec2identity.NewWithKey(&identityKey().PublicKey), GHApp: hookMinter{onMint: func() {
		if onMint != nil {
			onMint(rt)
		}
	}}}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Post("/api/runner/bootstrap", h.Bootstrap)
	app.Post("/api/runner/register", h.Register)

	toks := map[string]string{}
	for _, id := range []string{"X", "Yy"} {
		tok := seedClaimedJob(t, rt, id, "i-"+id)
		toks[id] = tok
		j, err := rt.Store.Job.Get(t.Context(), id)
		if err != nil || j == nil {
			t.Fatalf("Job.Get: %v", err)
		}

		if err := rt.Store.Job.StampSpawn(t.Context(), id, "i-"+id, j.CallbackTokenHash, tok); err != nil {
			t.Fatalf("StampSpawn: %v", err)
		}
	}

	return &harness{app: app, rt: rt}, toks
}

func (h *harness) bootstrap(t *testing.T, instanceID string) *http.Response {
	t.Helper()
	doc, sig := signIdentity(t, instanceID)

	return h.bootstrapWith(t, map[string]any{
		"instance_id": instanceID, "identity_document": doc, "identity_signature": sig,
	})
}

func (h *harness) bootstrapWith(t *testing.T, body map[string]any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/runner/bootstrap", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer boot")
	resp, err := h.app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	return resp
}

// displace records what the in_progress webhook does when GitHub gives
// job X to the machine launched for Yy.
func displace(t *testing.T, rt *env.Runtime) {
	t.Helper()
	if err := rt.Store.Job.BindRunnerInstance(t.Context(), "X", "i-Yy"); err != nil {
		t.Fatalf("BindRunnerInstance: %v", err)
	}

	if err := rt.Store.Job.MarkRunning(t.Context(), "X", "i-X", time.Now()); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
}

func registerX(t *testing.T, h *harness, tok string) int {
	t.Helper()

	return h.postJSON(t, "/api/runner/register", map[string]any{
		"job_id": "X", "instance_id": "i-X", "callback_token": tok,
	}).StatusCode
}

func TestDisplacedInstance_BootstrapsAndRegisters(t *testing.T) {
	for _, finished := range []bool{false, true} {
		h, toks := displacedHarness(t, nil)
		displace(t, h.rt)
		if finished {
			if err := h.rt.Store.Job.MarkCompleted(t.Context(), "X", time.Now()); err != nil {
				t.Fatalf("MarkCompleted: %v", err)
			}
		}

		before, _ := h.rt.Store.Job.Get(t.Context(), "X")

		if got := h.bootstrap(t, "i-X").StatusCode; got != 200 {
			t.Fatalf("finished=%v bootstrap: want 200, got %d", finished, got)
		}

		if got := h.bootstrap(t, "i-X").StatusCode; got != 410 {
			t.Fatalf("finished=%v second bootstrap: want 410, got %d", finished, got)
		}

		if got := registerX(t, h, toks["X"]); got != 200 {
			t.Fatalf("finished=%v register: want 200, got %d", finished, got)
		}

		if got := registerX(t, h, toks["X"]); got != 409 {
			t.Fatalf("finished=%v second register: want 409, got %d", finished, got)
		}

		inst, _ := h.rt.Store.Instance.Get(t.Context(), "i-X")
		if inst.State != instancemodel.StateRunning || inst.GHRunnerID != 42 {
			t.Fatalf("instance not registered: %+v", inst)
		}

		after, _ := h.rt.Store.Job.Get(t.Context(), "X")
		if after.Status != before.Status || after.RunnerInstanceID != "i-Yy" {
			t.Fatalf("job X changed by a spare registering: %+v", after)
		}
	}
}

func TestDisplacedInstance_GoneWhenNothingWaits(t *testing.T) {
	h, _ := displacedHarness(t, nil)
	displace(t, h.rt)
	if err := h.rt.Store.Job.MarkCancelled(t.Context(), "Yy", "github", "cancelled", time.Now()); err != nil {
		t.Fatalf("MarkCancelled: %v", err)
	}

	if got := h.bootstrap(t, "i-X").StatusCode; got != 410 {
		t.Fatalf("want 410, got %d", got)
	}
}

// A repo-scoped runner cannot serve another repo's job.
func TestDisplacedInstance_IgnoresOtherReposUnlessOrgScoped(t *testing.T) {
	h, _ := displacedHarness(t, nil)
	displace(t, h.rt)
	exec := func(q string) {
		t.Helper()
		if _, err := h.rt.DB.DB().ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`UPDATE jobs SET repo_full_name = 'octocat/other' WHERE id = 'Yy'`)
	if got := h.bootstrap(t, "i-X").StatusCode; got != 410 {
		t.Fatalf("repo scope: want 410, got %d", got)
	}

	exec(`UPDATE projects SET scope = 'org', org_name = 'octocat'`)
	if got := h.bootstrap(t, "i-X").StatusCode; got != 200 {
		t.Fatalf("org scope: want 200, got %d", got)
	}
}

func TestCancelledJob_StillRefusesItsInstance(t *testing.T) {
	h, _ := displacedHarness(t, nil)
	if err := h.rt.Store.Job.MarkCancelled(t.Context(), "X", "github", "cancelled", time.Now()); err != nil {
		t.Fatalf("MarkCancelled: %v", err)
	}

	if got := h.bootstrap(t, "i-X").StatusCode; got != 410 {
		t.Fatalf("want 410, got %d", got)
	}
}

func TestRegister_DisplacedWhileMinting(t *testing.T) {
	h, toks := displacedHarness(t, func(rt *env.Runtime) { displace(t, rt) })
	if got := registerX(t, h, toks["X"]); got != 200 {
		t.Fatalf("want 200, got %d", got)
	}
}

func TestRegister_CancelledWhileMinting(t *testing.T) {
	h, toks := displacedHarness(t, func(rt *env.Runtime) {
		_ = rt.Store.Job.MarkCancelled(t.Context(), "X", "github", "cancelled", time.Now())
	})
	if got := registerX(t, h, toks["X"]); got != 409 {
		t.Fatalf("want 409, got %d", got)
	}

	j, _ := h.rt.Store.Job.Get(t.Context(), "X")
	if j.Status != jobmodel.StatusCancelled {
		t.Fatalf("status: want cancelled, got %q", j.Status)
	}
}
