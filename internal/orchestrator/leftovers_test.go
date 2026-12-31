// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/instance"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

type describeFn = func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error)

func describePage(next string, ids ...string) describeFn {
	return func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
		out := &ec2.DescribeInstancesOutput{}
		if next != "" {
			out.NextToken = aws.String(next)
		}

		for _, id := range ids {
			out.Reservations = append(out.Reservations, ec2types.Reservation{
				Instances: []ec2types.Instance{{InstanceId: aws.String(id)}},
			})
		}

		return out, nil
	}
}

func leftoverRuntime(t *testing.T, now time.Time) *env.Runtime {
	t.Helper()
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	seedCrossedPair(t, rt)
	price := 1.0
	for id, tc := range map[string]struct {
		state instance.State
		ended time.Duration
	}{
		"i-old":    {instance.StateTerminated, time.Hour},
		"i-reaped": {instance.StateReaped, time.Hour},
		"i-tail":   {instance.StateTerminated, time.Minute},
	} {
		if err := rt.Store.Instance.Put(t.Context(), &instance.Instance{
			ID: id, JobID: "job-A", ProjectID: "p-1", PoolID: "po-1", State: tc.state,
			LaunchedAt: now.Add(-2 * time.Hour), TerminatedAt: new(now.Add(-tc.ended)), PricePerHour: &price,
		}); err != nil {
			t.Fatal(err)
		}
	}

	return rt
}

func TestKillLeftovers_OnlyHostsPastTheirReportedEnd(t *testing.T) {
	now := time.Now().UTC()
	rt := leftoverRuntime(t, now)
	var killed []string
	stub := &stubEC2{
		// i-aaa is running in our books, i-foreign has no row.
		describeFns: []describeFn{
			describePage("p2", "i-old", "i-tail", "i-foreign"),
			func(in *ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
				if aws.ToString(in.NextToken) != "p2" || len(in.Filters) != 2 {
					t.Errorf("second page: token=%q filters=%d", aws.ToString(in.NextToken), len(in.Filters))
				}

				return describePage("", "i-reaped", "i-aaa")(in)
			},
		},
		terminateFn: func(in *ec2.TerminateInstancesInput) (*ec2.TerminateInstancesOutput, error) {
			killed = append(killed, in.InstanceIds...)

			return &ec2.TerminateInstancesOutput{}, nil
		},
	}
	(&Reaper{Runtime: rt}).killLeftovers(t.Context(), stub, now)

	slices.Sort(killed)
	if !slices.Equal(killed, []string{"i-old", "i-reaped"}) {
		t.Fatalf("killed %v", killed)
	}

	// The end moves to the real one, so the extra hour is billed.
	i := mustGetInstance(t, rt, "i-old")
	if i.State != instance.StateReaped || now.Sub(*i.TerminatedAt).Abs() > time.Second {
		t.Fatalf("row not restamped: %s %v", i.State, i.TerminatedAt)
	}

	entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionInstanceReaped})
	if len(entries) != 2 {
		t.Fatalf("want 2 audit rows, got %d", len(entries))
	}
}

func TestKillLeftovers_FailuresAreRetried(t *testing.T) {
	now := time.Now().UTC()
	rt := leftoverRuntime(t, now)
	before := mustGetInstance(t, rt, "i-old").TerminatedAt
	boom := errors.New("throttled")
	stub := &stubEC2{
		describeFns: []describeFn{
			func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) { return nil, boom },
			describePage("", "i-old"),
			describePage("", "i-old"),
		},
		terminateFn: func(*ec2.TerminateInstancesInput) (*ec2.TerminateInstancesOutput, error) { return nil, boom },
	}
	r := &Reaper{Runtime: rt}
	for range 3 {
		r.killLeftovers(t.Context(), stub, now)
	}

	if stub.terminateCalls != 2 {
		t.Fatalf("want a retry on each sweep, got %d terminate calls", stub.terminateCalls)
	}

	if i := mustGetInstance(t, rt, "i-old"); i.State != instance.StateTerminated || !i.TerminatedAt.Equal(*before) {
		t.Fatal("a failed terminate must not touch the row")
	}
}
