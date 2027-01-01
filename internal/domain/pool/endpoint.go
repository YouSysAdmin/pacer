// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package pool

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/auditing"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/response"
	"github.com/yousysadmin/pacer/internal/core/validation"
	"github.com/yousysadmin/pacer/internal/models/audit"
	poolmodel "github.com/yousysadmin/pacer/internal/models/pool"
)

type Handler struct {
	Runtime *env.Runtime
}

// input is the pool create/update DTO.
//
// MaxLen sources track the AWS / GitHub natural caps:
//   - name                  -> 128 (LT name, runner_label rule rejects "---")
//   - ami_id                -> 32  (AWS AMI IDs are well under)
//   - instance type entries -> 64
//   - subnet / SG IDs       -> 32  (AWS resource IDs)
//   - iam_instance_profile  -> 128
//   - extra_labels entries  -> 64  (GitHub runner-label cap)
//   - runner_version        -> 32
//   - runner_user           -> 32  (POSIX cap)
//   - user_data_pre / extra -> 32 KiB (operator scripts, EC2 caps the
//     whole rendered user-data at 16 KiB)
//
// Slice caps stop unbounded list payloads even when each entry is
// short (32 across InstanceTypes / SubnetIDs / SecurityGroupIDs /
// ExtraLabels. 50 for Tags).
type input struct {
	Name                 string            `json:"name"                   validate:"required,min=1,max=128,runner_label_strict"`
	IsDefault            bool              `json:"is_default"`
	Priority             int               `json:"priority"               validate:"min=0"`
	AMIID                string            `json:"ami_id"                 validate:"required,min=1,max=32"`
	InstanceTypes        []string          `json:"instance_types"         validate:"required,min=1,max=32,dive,min=1,max=64"`
	SubnetIDs            []string          `json:"subnet_ids"             validate:"required,min=1,max=32,dive,min=1,max=32"`
	SecurityGroupIDs     []string          `json:"security_group_ids"     validate:"required,min=1,max=32,dive,min=1,max=32"`
	IAMInstanceProfile   string            `json:"iam_instance_profile"   validate:"omitempty,max=128"                                            normalize:"trim"`
	RootVolumeGB         int               `json:"root_volume_gb"         validate:"min=0"`
	MaxRuntimeMinutes    int               `json:"max_runtime_minutes"    validate:"min=0"`
	MaxConcurrentRunners int               `json:"max_concurrent_runners" validate:"min=0"`
	Spot                 bool              `json:"spot"`
	SpotFallback         bool              `json:"spot_fallback"`
	SpawnMethod          string            `json:"spawn_method"           validate:"oneof=fleet run_instances"                                    normalize:"normalize"`
	AllocationStrategy   string            `json:"allocation_strategy"    validate:"oneof=cost lowest_price capacity priority"                    normalize:"normalize"`
	ExtraLabels          []string          `json:"extra_labels"           validate:"omitempty,max=32,dive,min=1,max=64,gha_safe,runner_label,not_self_hosted"`
	Tags                 map[string]string `json:"tags"                   validate:"omitempty,max=50,dive,keys,required,min=1,max=128,gha_safe,endkeys,max=256"`
	RunnerVersion        string            `json:"runner_version"         validate:"omitempty,max=32"`
	RunnerUser           string            `json:"runner_user"            validate:"omitempty,max=32,posix_user"                                   normalize:"trim"`
	UserDataPre          string            `json:"user_data_pre"          validate:"omitempty,max=32768"`
	UserDataExtra        string            `json:"user_data_extra"        validate:"omitempty,max=32768"`
	Disabled             bool              `json:"disabled"`
}

// Normalize trims ExtraLabels entries (dropping blanks before
// validation runs), nil-safes Tags, and applies pool-specific
// defaults via the existing "<=0 means default" semantics
// (operator-friendly: omit the field OR pass 0 -> default kicks
// in). The sanitize+dedupe pass runs AFTER validation in the
// handler - doing it here would mask the gha_safe / runner_label /
// not_self_hosted rules, which compute SanitizeLabel internally and
// expect to see the raw operator input.
func (in *input) Normalize() {
	if in.SpawnMethod == "" {
		in.SpawnMethod = "fleet"
	}

	if in.AllocationStrategy == "" {
		in.AllocationStrategy = "cost"
	}

	if in.MaxRuntimeMinutes <= 0 {
		in.MaxRuntimeMinutes = 60
	}

	if in.MaxConcurrentRunners <= 0 {
		in.MaxConcurrentRunners = 5
	}

	if in.RootVolumeGB < 0 {
		in.RootVolumeGB = 0
	}

	if in.Priority <= 0 {
		in.Priority = 100
	}

	if in.Tags == nil {
		in.Tags = map[string]string{}
	}

	// Trim every extra_labels entry and drop the ones that go empty
	// post-trim. Doing it here (rather than per-entry via dive,...)
	// keeps the validators that follow (gha_safe / runner_label /
	// not_self_hosted) operating on consistent, trimmed input.
	if len(in.ExtraLabels) > 0 {
		trimmed := make([]string, 0, len(in.ExtraLabels))
		for _, raw := range in.ExtraLabels {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}

			trimmed = append(trimmed, raw)
		}

		in.ExtraLabels = trimmed
	}
}

// finalizeLabels sanitizes + dedupes the post-validation ExtraLabels
// so the persisted pool row matches what the runner will register
// with (the Match algorithm consumes SanitizeLabel-ed values). Runs
// after BindAndValidate so the validators can still reject the raw
// input on charset / reserved-name grounds.
func (in *input) finalizeLabels() {
	if len(in.ExtraLabels) == 0 {
		return
	}

	cleaned := make([]string, 0, len(in.ExtraLabels))
	seen := make(map[string]bool, len(in.ExtraLabels))
	for _, raw := range in.ExtraLabels {
		s := SanitizeLabel(raw)
		if s == "" || seen[s] {
			continue
		}

		seen[s] = true
		cleaned = append(cleaned, s)
	}

	in.ExtraLabels = cleaned
}

// Create is POST /api/projects/:project_id/pools.
// Materializes the EC2 launch template before persisting the row
// so an inconsistent pool (DB row pointing at non-existent LT)
// is impossible - the failure mode flips to "orphan LT in EC2 console".
func (h *Handler) Create(c *fiber.Ctx) error {
	h.Runtime.PoolMu.Lock()
	defer h.Runtime.PoolMu.Unlock()

	projectID := c.Params("project_id")
	proj, err := h.Runtime.Store.Project.Get(c.UserContext(), projectID)
	if err != nil {
		return response.Internal(c, err)
	}

	if proj == nil {
		return response.NotFound(c, "project not found")
	}

	in, err := validation.BindAndValidate[input](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	in.finalizeLabels()
	p := poolFromInput(&in, projectID)
	p.ID = uuid.New().String()
	dup, err := h.hasDuplicateName(c.UserContext(), p)
	if err != nil {
		return response.Internal(c, err)
	}

	if dup {
		return response.Conflict(c, fmt.Sprintf("pool %q already exists in this project", p.Name))
	}

	// Materialize BEFORE touching sibling pools: Materialize is the
	// fallible step (bad AMI, missing subnet, EC2 throttle), and
	// clearing the current default first would leave the project with
	// no default pool when the save aborts.
	if err := Materialize(c.UserContext(), h.Runtime, p, proj.Name, proj.Tags); err != nil {
		return response.BadRequest(c, "ec2: "+err.Error())
	}

	if err := h.ensureSingleDefault(c.UserContext(), p); err != nil {
		return response.Internal(c, err)
	}

	if err := h.Runtime.Store.Pool.Put(c.UserContext(), p); err != nil {
		return response.Internal(c, err)
	}

	auditing.PutCtx(c, h.Runtime.Store.Audit, audit.ActionPoolCreated, "pool", p.ID, AuditDetail(nil, p, ""))

	return response.Created(c, p)
}

// Update is PUT /api/pools/:id.
// Re-materializes the LT (bumps version + sets default) before persisting.
func (h *Handler) Update(c *fiber.Ctx) error {
	h.Runtime.PoolMu.Lock()
	defer h.Runtime.PoolMu.Unlock()

	id := c.Params("id")
	existing, err := h.Runtime.Store.Pool.Get(c.UserContext(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if existing == nil {
		return response.NotFound(c, "pool not found")
	}

	proj, err := h.Runtime.Store.Project.Get(c.UserContext(), existing.ProjectID)
	if err != nil {
		return response.Internal(c, err)
	}

	if proj == nil {
		return response.Internal(c, fmt.Errorf("project %s missing for pool %s", existing.ProjectID, id))
	}

	in, err := validation.BindAndValidate[input](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	in.finalizeLabels()
	p := poolFromInput(&in, existing.ProjectID)
	p.ID = existing.ID
	p.CreatedAt = existing.CreatedAt
	// Carry forward LT identity so ec2lt takes the Update path.
	p.LaunchTemplateID = existing.LaunchTemplateID
	p.LaunchTemplateVersion = existing.LaunchTemplateVersion
	dup, err := h.hasDuplicateName(c.UserContext(), p)
	if err != nil {
		return response.Internal(c, err)
	}

	if dup {
		return response.Conflict(c, fmt.Sprintf("pool %q already exists in this project", p.Name))
	}

	// Same ordering rationale as Create: fail on EC2 before mutating
	// sibling pools' is_default.
	if err := Materialize(c.UserContext(), h.Runtime, p, proj.Name, proj.Tags); err != nil {
		return response.BadRequest(c, "ec2: "+err.Error())
	}

	if err := h.ensureSingleDefault(c.UserContext(), p); err != nil {
		return response.Internal(c, err)
	}

	if err := h.Runtime.Store.Pool.Put(c.UserContext(), p); err != nil {
		return response.Internal(c, err)
	}

	auditing.PutCtx(c, h.Runtime.Store.Audit, audit.ActionPoolUpdated, "pool", p.ID, AuditDetail(existing, p, ""))

	return response.Success(c, p)
}

func (h *Handler) Get(c *fiber.Ctx) error {
	id := c.Params("id")
	p, err := h.Runtime.Store.Pool.Get(c.UserContext(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if p == nil {
		return response.NotFound(c, "pool not found")
	}

	return response.Success(c, p)
}

func (h *Handler) List(c *fiber.Ctx) error {
	ps, err := h.Runtime.Store.Pool.List(c.UserContext())
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ps)
}

func (h *Handler) ListByProject(c *fiber.Ctx) error {
	projectID := c.Params("project_id")
	ps, err := h.Runtime.Store.Pool.ListByProject(c.UserContext(), projectID)
	if err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ps)
}

func (h *Handler) Delete(c *fiber.Ctx) error {
	h.Runtime.PoolMu.Lock()
	defer h.Runtime.PoolMu.Unlock()

	id := c.Params("id")
	p, err := h.Runtime.Store.Pool.Get(c.UserContext(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if p == nil {
		return response.NotFound(c, "pool not found")
	}

	// Gate on every non-terminal job, queued included: Delete NULLs
	// jobs.pool_id, and a queued job without a pool can never be
	// claimed, failed, or expired - it would sit invisible forever.
	// The count error is a hard failure. Treating it as zero would let
	// a transient DB error wave the delete through with jobs in flight.
	active, err := h.Runtime.Store.Pool.ActiveJobCount(c.UserContext(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if active > 0 {
		return response.Conflict(c, fmt.Sprintf("pool has %d queued or active jobs, wait or cancel first", active))
	}

	// The reaper needs the pool of a live instance for its runtime cap.
	live, err := h.Runtime.Store.Pool.LiveInstanceCount(c.UserContext(), id)
	if err != nil {
		return response.Internal(c, err)
	}

	if live > 0 {
		return response.Conflict(c, fmt.Sprintf("pool has %d running instances, wait for them to end first", live))
	}

	if err := h.Runtime.Store.Pool.Delete(c.UserContext(), id); err != nil {
		// FK constraint = something we don't yet null-out in Pool.Delete
		// is still pointing at this pool. Surface a friendly 409 instead
		// of a generic 500 so the operator knows it's a relationship
		// problem, not a bug.
		if isFKConstraint(err) {
			return response.Conflict(c, "pool is still referenced by other records, remove dependents first")
		}

		return response.Internal(c, err)
	}

	ltDeleted := h.deleteLaunchTemplate(c.UserContext(), p)
	auditing.PutCtx(c, h.Runtime.Store.Audit, audit.ActionPoolDeleted, "pool", id, audit.Detail(map[string]any{
		"project_id": p.ProjectID,
		"lt_id":      p.LaunchTemplateID,
		"lt_deleted": ltDeleted,
	}))

	return response.NoContent(c)
}

// deleteLaunchTemplate best-effort deletes the pool's EC2 launch
// template after the DB row is gone. Failures are logged but never
// surfaced - the row is already deleted, so a transient EC2 hiccup
// or a manually-pre-deleted LT shouldn't make pool delete look failed.
// Returns whether the AWS call succeeded so the audit row records it.
func (h *Handler) deleteLaunchTemplate(ctx context.Context, p *poolmodel.Pool) bool {
	if h.Runtime.EC2 == nil {
		return false // dev mode: nothing in AWS to delete
	}

	if p.LaunchTemplateID == "" || strings.HasPrefix(p.LaunchTemplateID, "lt-dev-") {
		return false // never materialized for real (or dev placeholder)
	}

	_, err := h.Runtime.EC2.DeleteLaunchTemplate(ctx, &ec2.DeleteLaunchTemplateInput{
		LaunchTemplateId: aws.String(p.LaunchTemplateID),
	})
	if err != nil {
		slog.Warn("pool: launch-template cleanup failed, clean up via EC2 console",
			"pool_id", p.ID, "lt_id", p.LaunchTemplateID, "err", err)

		return false
	}

	return true
}

// hasDuplicateName reports whether another pool in the same project
// already uses p.Name. Checked before Materialize so the
// UNIQUE(project_id, name) constraint never fires after an LT version
// has been created for a save that cannot complete.
//
// Helpers return plain errors rather than writing the response: the
// response.* functions return nil once the body is written, so a
// caller testing "err != nil" on them would fall through and persist.
func (h *Handler) hasDuplicateName(ctx context.Context, p *poolmodel.Pool) (bool, error) {
	siblings, err := h.Runtime.Store.Pool.ListByProject(ctx, p.ProjectID)
	if err != nil {
		return false, err
	}

	for _, s := range siblings {
		if s.ID != p.ID && SanitizeLabel(s.Name) == SanitizeLabel(p.Name) {
			return true, nil
		}
	}

	return false, nil
}

// ensureSingleDefault clears the default flag from the other pools of
// the project before p is stored as the default. A partial unique index
// allows one default per project.
func (h *Handler) ensureSingleDefault(ctx context.Context, p *poolmodel.Pool) error {
	if !p.IsDefault {
		return nil
	}

	return h.Runtime.Store.Pool.ClearDefault(ctx, p.ProjectID, p.ID)
}

func poolFromInput(in *input, projectID string) *poolmodel.Pool {
	return &poolmodel.Pool{
		ProjectID:            projectID,
		Name:                 in.Name,
		IsDefault:            in.IsDefault,
		Priority:             in.Priority,
		AMIID:                in.AMIID,
		InstanceTypes:        in.InstanceTypes,
		SubnetIDs:            in.SubnetIDs,
		SecurityGroupIDs:     in.SecurityGroupIDs,
		IAMInstanceProfile:   in.IAMInstanceProfile,
		RootVolumeGB:         in.RootVolumeGB,
		MaxRuntimeMinutes:    in.MaxRuntimeMinutes,
		MaxConcurrentRunners: in.MaxConcurrentRunners,
		Spot:                 in.Spot,
		SpotFallback:         in.Spot && in.SpotFallback,
		SpawnMethod:          in.SpawnMethod,
		AllocationStrategy:   in.AllocationStrategy,
		ExtraLabels:          in.ExtraLabels,
		Tags:                 in.Tags,
		RunnerVersion:        in.RunnerVersion,
		RunnerUser:           in.RunnerUser,
		UserDataPre:          in.UserDataPre,
		UserDataExtra:        in.UserDataExtra,
		Disabled:             in.Disabled,
	}
}

// isFKConstraint matches modernc/sqlite's FK-violation error string.
// Used by Delete handlers to turn a 500 into a 409 when a child row is
// blocking the cascade. modernc/sqlite is the only backend, so a string
// match is fine. Revisit if/when a postgres backend lands and we need
// errors.Is on a typed error.
func isFKConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}
