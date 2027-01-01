// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"uuid"

	"github.com/yousysadmin/pacer/internal/core/auditing"
	"github.com/yousysadmin/pacer/internal/core/ec2lt"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	poolmodel "github.com/yousysadmin/pacer/internal/models/pool"
)

// Materialize creates or bumps the EC2 launch template that backs p and
// sets its id and version on p. The caller holds Runtime.PoolMu from
// reading the pool until writing it.
//
// With aws.disabled a placeholder id is stamped, so the row still looks
// like it has a template.
//
// The runner version, the bootstrap token and server.public_url are
// frozen into the template until the next call.
func Materialize(ctx context.Context, rt *env.Runtime, p *poolmodel.Pool, projectName string, projectTags map[string]string) error {
	if rt.EC2 == nil {
		if p.LaunchTemplateID == "" {
			p.LaunchTemplateID = "lt-dev-" + uuid.New().String()[:8]
			p.LaunchTemplateVersion = 1
		} else {
			p.LaunchTemplateVersion++
		}

		return nil
	}

	runnerVersion := p.RunnerVersion
	if rt.RunnerVersion != nil {
		runnerVersion = rt.RunnerVersion.Resolve(p.RunnerVersion)
	}

	bootstrapToken, _ := rt.BootstrapAPIToken.Load().(string)

	return ec2lt.CreateOrUpdate(ctx, rt.EC2, rt.IAM, p, projectName, projectTags,
		rt.Config.Server.PublicURL, runnerVersion, bootstrapToken)
}

// Rematerialize bumps the launch template of a stored pool to pick up a
// change made outside of it, such as project tags. It reads the current
// row and writes back only the template pointer. A pool deleted
// meanwhile is not an error.
func Rematerialize(ctx context.Context, rt *env.Runtime, poolID string) error {
	rt.PoolMu.Lock()
	defer rt.PoolMu.Unlock()

	p, err := rt.Store.Pool.Get(ctx, poolID)
	if err != nil || p == nil {
		return err
	}

	proj, err := rt.Store.Project.Get(ctx, p.ProjectID)
	if err != nil {
		return err
	}

	if proj == nil {
		return fmt.Errorf("project %s missing for pool %s", p.ProjectID, poolID)
	}

	if err := Materialize(ctx, rt, p, proj.Name, proj.Tags); err != nil {
		return fmt.Errorf("ec2lt: %w", err)
	}

	return rt.Store.Pool.SetLaunchTemplate(ctx, p.ID, p.LaunchTemplateID, p.LaunchTemplateVersion)
}

// AuditDetail renders a saved pool for the audit log. before is nil for
// a new pool. source names the path when it is not the pool form.
//
// The user-data scripts may hold secrets, so only hashes are recorded.
func AuditDetail(before, after *poolmodel.Pool, source string) string {
	d := map[string]any{
		"name":                   after.Name,
		"ami_id":                 after.AMIID,
		"iam_instance_profile":   after.IAMInstanceProfile,
		"security_group_ids":     after.SecurityGroupIDs,
		"subnet_ids":             after.SubnetIDs,
		"runner_user":            after.RunnerUser,
		"spot":                   after.Spot,
		"spot_fallback":          after.SpotFallback,
		"spawn_method":           after.SpawnMethod,
		"allocation_strategy":    after.AllocationStrategy,
		"extra_labels":           after.ExtraLabels,
		"max_runtime_minutes":    after.MaxRuntimeMinutes,
		"max_concurrent_runners": after.MaxConcurrentRunners,
		"is_default":             after.IsDefault,
		"disabled":               after.Disabled,
		"lt_id":                  after.LaunchTemplateID,
		"lt_version":             after.LaunchTemplateVersion,
	}

	for key, script := range map[string]string{
		"user_data_pre_sha256":   after.UserDataPre,
		"user_data_extra_sha256": after.UserDataExtra,
	} {
		if script != "" {
			sum := sha256.Sum256([]byte(script))
			d[key] = hex.EncodeToString(sum[:])
		}
	}

	if before != nil {
		d["changed"] = auditing.ChangedFields(before, after, "launch_template_id", "launch_template_version")
	}

	if source != "" {
		d["source"] = source
	}

	return audit.Detail(d)
}
