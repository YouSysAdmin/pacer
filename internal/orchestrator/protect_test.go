// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func describeTagged(id, value string) describeFn {
	return func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
		return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
			InstanceId: aws.String(id),
			Tags:       []ec2types.Tag{{Key: aws.String("gha:protect"), Value: aws.String(value)}},
		}}}}}, nil
	}
}

func TestProtect_Leftover(t *testing.T) {
	for name, tc := range map[string]struct {
		value  string
		later  time.Duration
		killed bool
	}{
		"protected":      {"true", 0, false},
		"any case":       {"True", 0, false},
		"switched off":   {"false", 0, true},
		"limit not over": {"true", 23 * time.Hour, false},
		"limit over":     {"true", 24 * time.Hour, true},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			rt := leftoverRuntime(t, now)
			stub := &stubEC2{describeFns: []describeFn{describeTagged("i-old", tc.value)}}
			(&Reaper{Runtime: rt}).killLeftovers(t.Context(), stub, now.Add(tc.later))
			if (stub.terminateCalls == 1) != tc.killed {
				t.Fatalf("terminate calls: %d", stub.terminateCalls)
			}
		})
	}
}

func TestProtect_IdleAndMaxRuntime(t *testing.T) {
	const age = `UPDATE instances SET launched_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now', ?)`
	const live = `UPDATE jobs SET status = 'running', completed_at = NULL WHERE id = 'job-A'`
	for name, tc := range map[string]struct {
		ago      time.Duration
		launched string
		sql      []string
		killed   bool
	}{
		"idle":                    {ago: time.Hour, launched: "-30 minutes"},
		"idle, limit over":        {ago: 25 * time.Hour, launched: "-30 hours", sql: []string{`UPDATE pools SET max_runtime_minutes = 10080`}, killed: true},
		"past max runtime":        {ago: time.Hour, launched: "-20 hours", sql: []string{live}},
		"max runtime, limit over": {ago: time.Hour, launched: "-8 days", sql: []string{live}, killed: true},
		"access withdrawn":        {ago: time.Hour, launched: "-20 hours", sql: []string{`UPDATE pools SET disabled = 1`}, killed: true},
	} {
		t.Run(name, func(t *testing.T) {
			rt := idleRuntime(t, time.Now().UTC(), tc.ago)
			exec(t, rt, age, tc.launched)
			exec(t, rt, `UPDATE instances SET registered_at = NULL`)
			for _, q := range tc.sql {
				exec(t, rt, q)
			}

			stub := &stubEC2{}
			r := &Reaper{Runtime: rt, runners: &fakeRunners{}, protected: map[string]bool{"i-bbb": true}}
			if err := r.reapVia(t.Context(), stub, mustGetInstance(t, rt, "i-bbb")); err != nil {
				t.Fatal(err)
			}

			if (stub.terminateCalls == 1) != tc.killed {
				t.Fatalf("terminate calls: %d", stub.terminateCalls)
			}
		})
	}
}

// One failed listing must not drop the protection.
func TestProtect_SurvivesAFailedListing(t *testing.T) {
	now := time.Now().UTC()
	stub := &stubEC2{describeFns: []describeFn{
		describeTagged("i-aaa", "true"),
		func(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
			return nil, errors.New("throttled")
		},
		describePage("", "i-aaa"),
	}}
	r := &Reaper{Runtime: leftoverRuntime(t, now)}
	for i, want := range []bool{true, true, false} {
		r.killLeftovers(t.Context(), stub, now)
		if r.protected["i-aaa"] != want {
			t.Fatalf("sweep %d: protected=%v", i, !want)
		}
	}
}
