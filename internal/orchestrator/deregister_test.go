// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

type fakeRunners struct {
	deleted []string
	busy    bool
	busyErr error
}

func (f *fakeRunners) RunnerBusyRepo(context.Context, int64, string, string, int64) (bool, error) {
	return f.busy, f.busyErr
}

func (f *fakeRunners) RunnerBusyOrg(context.Context, int64, string, int64) (bool, error) {
	return f.busy, f.busyErr
}

func (f *fakeRunners) DeleteRunnerRepo(_ context.Context, inst int64, owner, repo string, id int64) error {
	f.deleted = append(f.deleted, strconv.FormatInt(inst, 10)+":"+owner+"/"+repo+":"+strconv.FormatInt(id, 10))

	return nil
}

func (f *fakeRunners) DeleteRunnerOrg(_ context.Context, _ int64, org string, id int64) error {
	f.deleted = append(f.deleted, org+":"+strconv.FormatInt(id, 10))

	return nil
}

// i-aaa was launched for job-A, which ran elsewhere, and job-B is done,
// so the host is idle. Its registration must still go.
func TestDeadIdleHost_IsDeregistered(t *testing.T) {
	for _, reap := range []bool{false, true} {
		rt := runtimeutil.NewRuntime(t, &env.Config{})
		seedCrossedPair(t, rt)
		if err := rt.Store.Job.MarkCompleted(t.Context(), "job-B", time.Now()); err != nil {
			t.Fatalf("MarkCompleted: %v", err)
		}

		runners := &fakeRunners{}
		r := &Reaper{Runtime: rt, runners: runners}
		inst := mustGetInstance(t, rt, "i-aaa")
		inst.GHRunnerID = 77
		if reap {
			inst.LaunchedAt = time.Now().Add(-3 * time.Hour)
			if err := r.reapVia(t.Context(), &stubEC2{}, inst); err != nil {
				t.Fatalf("reapVia: %v", err)
			}
		} else {
			r.markLost(t.Context(), inst, deadState{StateName: "terminated"})
		}

		if !slices.Equal(runners.deleted, []string{"1:octocat/hello-world:77"}) {
			t.Fatalf("reap=%v: deleted %v", reap, runners.deleted)
		}
	}
}
