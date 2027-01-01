// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package pool_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/yousysadmin/pacer/internal/domain/pool"
	auditmodel "github.com/yousysadmin/pacer/internal/models/audit"
	poolmodel "github.com/yousysadmin/pacer/internal/models/pool"
)

func seedPool(t *testing.T, h *harness, id, name string, isDefault bool) {
	t.Helper()
	pool.MustPutPool(t, pool.NewStore(h.db), &poolmodel.Pool{
		ID: id, ProjectID: "p-1", Name: name, IsDefault: isDefault, AMIID: "ami-x",
		InstanceTypes: []string{"t3.large"}, SubnetIDs: []string{"subnet-1"}, SecurityGroupIDs: []string{"sg-1"},
		MaxRuntimeMinutes: 60, MaxConcurrentRunners: 5, LaunchTemplateID: "lt-1", LaunchTemplateVersion: 3,
	})
}

func mustGetPool(t *testing.T, h *harness, id string) *poolmodel.Pool {
	t.Helper()
	p, err := h.rt.Store.Pool.Get(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("Get %s: %v %v", id, p, err)
	}

	return p
}

func TestRematerialize_WritesOnlyTheTemplate(t *testing.T) {
	h := newHarness(t)
	seedProject(t, h, "p-1", "demo")
	seedPool(t, h, "po-1", "default", true)

	// An edit made after the caller listed the pools.
	if _, err := h.db.ExecContext(t.Context(), `UPDATE pools SET disabled = 1, ami_id = 'ami-new'`); err != nil {
		t.Fatal(err)
	}

	if err := pool.Rematerialize(t.Context(), h.rt, "po-1"); err != nil {
		t.Fatal(err)
	}

	if p := mustGetPool(t, h, "po-1"); !p.Disabled || p.AMIID != "ami-new" || p.LaunchTemplateID != "lt-1" || p.LaunchTemplateVersion != 4 {
		t.Errorf("pool: %+v", p)
	}

	if err := pool.Rematerialize(t.Context(), h.rt, "deleted"); err != nil {
		t.Errorf("deleted pool: %v", err)
	}
}

func TestClearDefault_TouchesOnlySiblings(t *testing.T) {
	h := newHarness(t)
	seedProject(t, h, "p-1", "demo")
	seedPool(t, h, "po-1", "one", true)
	seedPool(t, h, "po-2", "two", false)
	clear := func(except string) {
		t.Helper()
		if err := h.rt.Store.Pool.ClearDefault(t.Context(), "p-1", except); err != nil {
			t.Fatal(err)
		}
	}

	clear("po-1")
	if !mustGetPool(t, h, "po-1").IsDefault {
		t.Error("the named pool must keep the flag")
	}

	clear("po-2")
	if mustGetPool(t, h, "po-1").IsDefault {
		t.Error("po-1 must lose the flag once another pool is the default")
	}
}

func TestPool_Delete_BlockedByLiveInstances(t *testing.T) {
	h := newHarness(t)
	seedProject(t, h, "p-1", "demo")
	seedPool(t, h, "po-1", "default", true)
	pool.InsertJob(t, h.db, "j", "p-1", "po-1", "completed")
	pool.InsertInstance(t, h.db, "i-1", "j", "p-1", "po-1", "running")
	if got := h.do(t, "DELETE", "/api/pools/po-1", nil).StatusCode; got != 409 {
		t.Fatalf("live instance: want 409, got %d", got)
	}

	if _, err := h.db.ExecContext(t.Context(), `UPDATE instances SET state = 'terminated'`); err != nil {
		t.Fatal(err)
	}

	if got := h.do(t, "DELETE", "/api/pools/po-1", nil).StatusCode; got != 204 {
		t.Fatalf("after it ended: want 204, got %d", got)
	}
}

func TestPool_UpdateAudit_NamesChangesAndHidesUserData(t *testing.T) {
	h := newHarness(t)
	seedProject(t, h, "p-1", "demo")
	seedPool(t, h, "po-1", "default", true)
	in := poolInput("default", true)
	in["user_data_extra"] = "export TOKEN=hunter2"
	in["user_data_pre"] = "export FIRST=hunter2"
	in["iam_instance_profile"] = "runner-profile"
	if got := h.do(t, "PUT", "/api/pools/po-1", in).StatusCode; got != 200 {
		t.Fatalf("update: %d", got)
	}

	entries, _ := h.rt.Store.Audit.List(t.Context(), auditmodel.ListFilter{Action: auditmodel.ActionPoolUpdated})
	if len(entries) != 1 || strings.Contains(entries[0].Detail, "hunter2") {
		t.Fatalf("audit: %+v", entries)
	}

	var d struct {
		Changed []string `json:"changed"`
		Profile string   `json:"iam_instance_profile"`
		Hash    string   `json:"user_data_extra_sha256"`
		PreHash string   `json:"user_data_pre_sha256"`
	}
	if err := json.Unmarshal([]byte(entries[0].Detail), &d); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"ami_id", "iam_instance_profile", "user_data_pre", "user_data_extra"} {
		if !slices.Contains(d.Changed, want) {
			t.Errorf("%s missing in %v", want, d.Changed)
		}
	}

	if slices.Contains(d.Changed, "subnet_ids") || d.Profile != "runner-profile" || len(d.Hash) != 64 || len(d.PreHash) != 64 || d.Hash == d.PreHash {
		t.Errorf("detail: %+v", d)
	}
}
