// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/yousysadmin/pacer/internal/core/ec2lt"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/instance"
)

// leftoverGrace is how long a host may outlive its recorded end. It
// covers the shutdown delay and the pool's tail script, which runs
// after the host reported completion.
const leftoverGrace = 15 * time.Minute

// killLeftovers terminates hosts that still exist in EC2 although
// their row says they ended.
//
// A host reports its own end, and a workflow with root on it can
// cancel the shutdown that should follow. ListAlive no longer returns
// such a row, so only EC2 can tell. Hosts with no row are left alone,
// they can belong to another pacer in the same account.
func (r *Reaper) killLeftovers(ctx context.Context, c ec2API, now time.Time) {
	hosts, err := listManagedHosts(ctx, c)
	if err != nil {
		slog.Warn("reaper: list managed instances failed, skipping leftover check", "err", err)

		return
	}

	r.protected = hosts
	for id := range hosts {
		i, err := r.Runtime.Store.Instance.Get(ctx, id)
		if err != nil {
			slog.Error("reaper: leftover lookup failed", "instance_id", id, "err", err)
			continue
		}

		if i == nil || i.TerminatedAt == nil ||
			(i.State != instance.StateTerminated && i.State != instance.StateReaped) ||
			now.Sub(*i.TerminatedAt) < leftoverGrace ||
			r.holds(id, now.Sub(*i.TerminatedAt)-leftoverGrace) {
			continue
		}

		if err := r.killLeftover(ctx, c, i, now); err != nil {
			slog.Error("reaper: leftover not terminated, will retry", "instance_id", id, "err", err)
		}
	}
}

func (r *Reaper) killLeftover(ctx context.Context, c ec2API, i *instance.Instance, now time.Time) error {
	overdue := now.Sub(*i.TerminatedAt)
	slog.Warn("reaper: instance outlived its reported end, terminating",
		"instance_id", i.ID, "job_id", i.JobID, "overdue", overdue.String())

	return r.terminateHost(ctx, c, i, now, map[string]any{
		"job_id":          i.JobID,
		"reason":          "still running after its reported end",
		"overdue_seconds": int(overdue.Seconds()),
	})
}

// terminateHost ends a host that has no job left and records it.
func (r *Reaper) terminateHost(ctx context.Context, c ec2API, i *instance.Instance, now time.Time, detail map[string]any) error {
	r.deleteGitHubRunner(ctx, i)
	if _, err := c.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{i.ID},
	}); err != nil {
		return fmt.Errorf("terminate %s: %w", i.ID, err)
	}

	// The host was billed until now, whatever end it reported.
	if err := r.Runtime.Store.Instance.UpdateState(ctx, i.ID, instance.StateReaped, now); err != nil {
		return err
	}

	if err := r.Runtime.Store.Job.FinalizeCost(ctx, i.ID); err != nil {
		slog.Warn("reaper: finalize cost failed", "instance_id", i.ID, "err", err)
	}

	if err := r.Runtime.Store.Audit.Put(ctx, &audit.Entry{
		ID:         uuid.New().String(),
		Action:     audit.ActionInstanceReaped,
		TargetType: "instance",
		TargetID:   i.ID,
		Detail:     audit.Detail(detail),
		OccurredAt: now,
	}); err != nil {
		slog.Warn("reaper: audit write failed", "instance_id", i.ID, "err", err)
	}

	return nil
}

// protectLimit is how long past its normal end a protected host may
// stay. A forgotten tag must not keep a machine billed forever.
const protectLimit = 24 * time.Hour

// holds reports whether the protect tag still keeps a host that is
// overdue by the given time.
func (r *Reaper) holds(id string, overdue time.Duration) bool {
	if !r.protected[id] || overdue >= protectLimit {
		return false
	}

	slog.Info("reaper: instance is protected, leaving it up",
		"instance_id", id, "time_left", (protectLimit - overdue).Round(time.Minute).String())

	return true
}

// listManagedHosts returns every pacer-tagged instance that is not
// terminated or on its way there, and whether it is protected.
func listManagedHosts(ctx context.Context, c ec2API) (map[string]bool, error) {
	in := &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + ec2lt.ManagedByTagKey), Values: []string{ec2lt.ManagedByTagValue}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
		},
	}

	hosts := map[string]bool{}
	for {
		out, err := c.DescribeInstances(ctx, in)
		if err != nil {
			return nil, err
		}

		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				hosts[aws.ToString(inst.InstanceId)] = slices.ContainsFunc(inst.Tags, func(t ec2types.Tag) bool {
					return aws.ToString(t.Key) == ec2lt.ProtectTagKey && strings.EqualFold(aws.ToString(t.Value), "true")
				})
			}
		}

		if aws.ToString(out.NextToken) == "" {
			return hosts, nil
		}

		in.NextToken = out.NextToken
	}
}
