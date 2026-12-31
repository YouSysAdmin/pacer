// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package runner

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"uuid"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/callback"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/ghapp"
	"github.com/yousysadmin/pacer/internal/core/response"
	"github.com/yousysadmin/pacer/internal/core/validation"
	jobstore "github.com/yousysadmin/pacer/internal/domain/job"
	"github.com/yousysadmin/pacer/internal/domain/pool"
	"github.com/yousysadmin/pacer/internal/models/audit"
	instancemodel "github.com/yousysadmin/pacer/internal/models/instance"
	"github.com/yousysadmin/pacer/internal/models/job"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
)

// JITMinter is the slice of the GitHub App client this handler uses:
// two calls, both minting a single-use runner registration.
//
// An interface rather than *ghapp.Client so the refusal path stays
// testable: it decides what the runner does next (retry or stop) and
// whether the reason reaches the operator.
type JITMinter interface {
	JITConfig(ctx context.Context, installationID int64, repoOwner, repoName, runnerName string, labels []string, runnerGroupID int) (string, int64, error)
	JITConfigOrg(ctx context.Context, installationID int64, orgName, runnerName string, labels []string, runnerGroupID int) (string, int64, error)
}

// Compile-time proof the real client still fits.
var _ JITMinter = (*ghapp.Client)(nil)

// IdentityVerifier proves which EC2 instance a caller runs on.
type IdentityVerifier interface {
	Verify(document, signature, instanceID string) error
}

type Handler struct {
	Runtime  *env.Runtime
	GHApp    JITMinter
	HMACKey  []byte
	Identity IdentityVerifier
}

// bootstrapTTL caps how long after StampSpawn the runner can call
// /api/runner/bootstrap. Generous enough to cover slow AMIs (boot +
// cloud-init can stretch on first-launch of a fat image) but short
// enough to limit the attack window on a leaked instance_id + bootstrap
// API token combo.
const bootstrapTTL = 15 * time.Minute

// bootstrapInput is the body of POST /api/runner/bootstrap. The
// instance_id is the EC2 instance ID the in-instance script reads
// from IMDS. Pacer matches it against jobs.instance_id (status=claimed,
// claimed_at within TTL, bootstrap_token still set).
//
// identity_document and identity_signature are the base64 instance
// identity document and its RSA signature from IMDS. Not marked as
// required so user-data that predates them gets a useful message.
//
// instance_type and az are informational - we record them on the
// instance row at register time (with the same data via the
// /api/runner/register input), so accepting them here is for parity
// only.
type bootstrapInput struct {
	InstanceID        string `json:"instance_id"        validate:"required,min=1,max=32"`
	InstanceType      string `json:"instance_type"      validate:"omitempty,max=64"`
	AZ                string `json:"az"                 validate:"omitempty,max=32"`
	IdentityDocument  string `json:"identity_document"  validate:"omitempty,max=8192"`
	IdentitySignature string `json:"identity_signature" validate:"omitempty,max=1024"`
}

// registerInput is the runner self-registration body.
//
// Only the three fields the auth layer needs (job_id, instance_id,
// callback_token) are required - this preserves the prior behavior
// where auth runs before shape validation, so a caller without a
// valid token gets 401 rather than a 400 that would leak the full
// expected shape. instance_type and az are validated for length
// but optional in practice (downstream stamps them as-is).
type registerInput struct {
	JobID         string `json:"job_id"         validate:"required,min=1,max=64"`
	InstanceID    string `json:"instance_id"    validate:"required,min=1,max=32"`
	InstanceType  string `json:"instance_type"  validate:"omitempty,max=64"`
	AZ            string `json:"az"             validate:"omitempty,max=32"`
	CallbackToken string `json:"callback_token" validate:"required,min=1,max=512"`
}

type completeInput struct {
	JobID         string `json:"job_id"         validate:"required,min=1,max=64"`
	CallbackToken string `json:"callback_token" validate:"required,min=1,max=512"`
	ExitCode      int    `json:"exit_code"`
}

// errorInput carries the bootstrap-failure log. Stage is free-form
// (operator-supplied bash labels: "imdsv2", "runner-download",
// "register", "run.sh", ...) so we cap length but don't constrain
// charset. Log has NO max tag because the existing handler-side
// truncation logic keeps the trailing 64 KiB. A hard reject here
// would lose the tail of a runaway script before the user could see
// what blew up. Content-Length pre-check (256 KiB) still bounds the
// inbound payload.
type errorInput struct {
	JobID         string `json:"job_id"         validate:"required,min=1,max=64"`
	CallbackToken string `json:"callback_token" validate:"required,min=1,max=512"`
	Stage         string `json:"stage"          validate:"omitempty,max=64"`
	ExitCode      int    `json:"exit_code"`
	Line          int    `json:"line" validate:"min=0"`
	Log           string `json:"log"`
}

// A host that fails before its runner registers is replaced, since
// GitHub keeps the job queued. The cap stops a broken AMI from launching
// machines forever.
const (
	maxBootstrapAttempts = 3
	bootstrapRetryDelay  = 30 * time.Second
)

const (
	failureLogMaxBytes   = 64 * 1024
	errorRequestMaxBytes = 256 * 1024
)

// Stages the user-data script reports. Only these two are named in
// Go: "run" reads differently from the rest (the runner failed, not
// our script), and "bootstrap" is the fallback when a caller sends
// no stage at all. The script owns the full list.
const (
	stageRun       = "run"
	stageBootstrap = "bootstrap"
)

// Bootstrap is POST /api/runner/bootstrap.
//
// Called by the in-instance user-data script BEFORE /api/runner/register.
// Auth is `Authorization: Bearer <bootstrap_api_token>` where the
// token is the operator-managed shared secret stored in the settings
// table (auto-generated at first start, rotatable via Settings UI).
// On success, returns the per-job HMAC callback token stashed at
// spawn time + the job_id.
//
// Defense in depth:
//   - Bearer token verified constant-time against Runtime.BootstrapAPIToken.
//     Blocks all external attackers without the token.
//   - The instance identity document must be signed by AWS and name
//     instance_id. Every job can read the bearer token from its own
//     user-data, so the token alone does not say who is calling.
//   - jobs.instance_id must match a row in status=claimed, or one
//     GitHub ran elsewhere while another job still needs a runner.
//   - claimed_at must be within bootstrapTTL of now (15 min).
//   - bootstrap_token column must be non-NULL. Atomic read-and-clear
//     makes this single-use: a concurrent second call lands on the
//     post-clear NULL and returns 410.
//
// Failure modes -> HTTP status:
//   - Missing / wrong bearer  -> 401
//   - Body validation failure -> 400
//   - No identity document    -> 400
//   - Wrong identity document -> 401
//   - No matching job row     -> 410 (already consumed, stale, or
//     never existed - runner has no
//     viable recovery, just shut down)
func (h *Handler) Bootstrap(c *fiber.Ctx) error {
	if !h.checkBootstrapToken(c) {
		return nil // 401 already written
	}

	in, err := validation.BindAndValidate[bootstrapInput](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	if in.IdentityDocument == "" || in.IdentitySignature == "" {
		slog.Warn("runner.bootstrap: no identity document, the launch template is outdated. Rotate the bootstrap token to update every pool",
			"instance_id", in.InstanceID, "client_ip", c.IP())

		return response.BadRequest(c, "instance identity document required, the launch template of this pool is outdated")
	}

	if err := h.Identity.Verify(in.IdentityDocument, in.IdentitySignature, in.InstanceID); err != nil {
		slog.Warn("runner.bootstrap: identity check failed",
			"instance_id", in.InstanceID, "client_ip", c.IP(), "err", err)

		return response.Unauthorized(c, "instance identity check failed")
	}

	token, jobID, err := h.Runtime.Store.Job.ConsumeBootstrap(c.UserContext(), in.InstanceID, bootstrapTTL, time.Now().UTC())
	if err != nil {
		if errors.Is(err, jobstore.ErrBootstrapUnavailable) {
			slog.Info("runner.bootstrap: no eligible job row",
				"instance_id", in.InstanceID, "client_ip", c.IP())

			return response.Gone(c, "bootstrap unavailable")
		}

		return response.Internal(c, err)
	}

	slog.Info("runner.bootstrap: token issued", "job_id", jobID, "instance_id", in.InstanceID)

	return response.Success(c, fiber.Map{
		"callback_token": token,
		"job_id":         jobID,
	})
}

// checkBootstrapToken verifies the `Authorization: Bearer <token>`
// header against Runtime.BootstrapAPIToken. Writes 401 + returns
// false on any mismatch / missing header. The check is constant-time
// to avoid revealing prefix-correct partial guesses via timing.
func (h *Handler) checkBootstrapToken(c *fiber.Ctx) bool {
	want, _ := h.Runtime.BootstrapAPIToken.Load().(string)
	if want == "" {
		// Server misconfigured - no token loaded. Reject loudly
		// rather than letting unauthenticated requests through.
		slog.Error("runner.bootstrap: server has no bootstrap_api_token loaded")
		_ = response.Unauthorized(c, "bootstrap not configured")

		return false
	}

	got, ok := strings.CutPrefix(c.Get("Authorization"), "Bearer ")
	if !ok {
		_ = response.Unauthorized(c, "missing bearer token")

		return false
	}

	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		_ = response.Unauthorized(c, "invalid bearer token")

		return false
	}

	return true
}

// Register is POST /api/runner/register.
// Returns the JIT runner
// configuration on success. The instance feeds it to
// `./run.sh --jitconfig <value>`.
func (h *Handler) Register(c *fiber.Ctx) error {
	in, err := validation.BindAndValidate[registerInput](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	j := h.authenticate(c, in.JobID, in.CallbackToken)
	if j == nil {
		return nil // response already written by authenticate
	}

	displaced := isDisplaced(j)
	if j.Status != job.StatusClaimed && !displaced {
		return response.BadRequest(c, fmt.Sprintf("job in status %q, expected claimed", j.Status))
	}

	// Bind the caller to the instance the orchestrator actually
	// launched for this job (stamped by StampSpawn). Without this, a
	// caller holding a valid token could register under another
	// in-flight job's instance_id - repointing jobs.instance_id and
	// the instance row at a machine that belongs to a different job,
	// which later makes the reaper deregister the wrong runner while
	// the original instance waits forever.
	if j.InstanceID != "" && in.InstanceID != j.InstanceID {
		slog.Warn("runner.register: instance_id mismatch",
			"job_id", j.ID, "want", j.InstanceID, "got", in.InstanceID, "client_ip", c.IP())

		return response.Unauthorized(c, "instance_id does not match job")
	}

	// A displaced job's status no longer guards against a second
	// registration, so the instance row has to.
	if displaced {
		inst, err := h.Runtime.Store.Instance.Get(c.UserContext(), in.InstanceID)
		if err != nil {
			return response.Internal(c, err)
		}

		if inst == nil || inst.State != instancemodel.StateStarting {
			return response.Conflict(c, "instance already registered or gone")
		}
	}

	// Look up project + pool to derive runner labels.
	// Both lookups are required - a missing pool means the binding was deleted
	// mid-flight. Fail the registration rather than fall back to
	// generic labels.
	proj, err := h.Runtime.Store.Project.Get(c.UserContext(), j.ProjectID)
	if err != nil {
		return response.Internal(c, err)
	}

	if proj == nil {
		return response.Internal(c, fmt.Errorf("project %s missing for job %s", j.ProjectID, j.ID))
	}

	pl, err := h.Runtime.Store.Pool.Get(c.UserContext(), j.PoolID)
	if err != nil {
		return response.Internal(c, err)
	}

	if pl == nil {
		return response.Internal(c, fmt.Errorf("pool %s missing for job %s", j.PoolID, j.ID))
	}

	runnerName := job.RunnerNamePrefix + in.InstanceID

	// Org-scoped projects: drop the <owner>-<repo> narrowing label so
	// the runner can claim any matching job in the org / runner-group.
	// JIT config goes to /orgs/{org}/... rather than /repos/{owner}/{name}/...
	var (
		labels     []string
		jitConfig  string
		ghRunnerID int64
	)
	if proj.Scope == projectmodel.ScopeOrg {
		labels = pool.RunnerLabels(proj.Name, pl.Name, "", pl.ExtraLabels)
		jitConfig, ghRunnerID, err = h.GHApp.JITConfigOrg(c.UserContext(), j.InstallationID, proj.OrgName, runnerName, labels, proj.RunnerGroupID)
	} else {
		owner, name, splitErr := splitRepoFullName(j.RepoFullName)
		if splitErr != nil {
			return response.Internal(c, splitErr)
		}

		labels = pool.RunnerLabels(proj.Name, pl.Name, j.RepoFullName, pl.ExtraLabels)
		jitConfig, ghRunnerID, err = h.GHApp.JITConfig(c.UserContext(), j.InstallationID, owner, name, runnerName, labels, 1)
	}

	if err != nil {
		return h.jitConfigFailed(c, j, runnerName, err)
	}

	now := time.Now().UTC()
	if err := h.Runtime.Store.Instance.StampRegistration(c.UserContext(), in.InstanceID, in.InstanceType, in.AZ, ghRunnerID, now); err != nil {
		return response.Internal(c, err)
	}

	// A displaced job already has its status from GitHub.
	if !displaced {
		err := h.Runtime.Store.Job.MarkRunning(c.UserContext(), j.ID, in.InstanceID, now)
		if errors.Is(err, jobstore.ErrStatusConflict) {
			// The job may have been displaced while the JIT config was
			// being minted. The runner is still good for another job.
			cur, getErr := h.Runtime.Store.Job.Get(c.UserContext(), j.ID)
			if getErr != nil {
				return response.Internal(c, getErr)
			}

			if cur == nil || !isDisplaced(cur) {
				return response.Conflict(c, "job already started")
			}

			displaced = true
		} else if err != nil {
			return response.Internal(c, err)
		}
	}

	if err := h.Runtime.Store.Audit.Put(c.UserContext(), &audit.Entry{
		ID:         uuid.New().String(),
		Action:     audit.ActionInstanceRegistered,
		TargetType: "instance",
		TargetID:   in.InstanceID,
		Detail: audit.Detail(map[string]any{
			"job_id":    j.ID,
			"pool":      pl.Name,
			"type":      in.InstanceType,
			"az":        in.AZ,
			"displaced": displaced,
		}),
		ClientIP:   c.IP(),
		OccurredAt: now,
	}); err != nil {
		// Audit is best-effort here - the registration itself
		// succeeded and we don't want to fail the runner over a
		// missing log row. Surface the error so it isn't invisible.
		slog.Warn("runner.register: audit put failed", "job_id", j.ID, "err", err)
	}

	slog.Info("runner registered", "job_id", j.ID, "instance_id", in.InstanceID,
		"type", in.InstanceType, "pool", pl.Name, "displaced", displaced)

	return response.Success(c, fiber.Map{"jit_config": jitConfig})
}

// isDisplaced reports whether GitHub gave the job to a runner other
// than the instance launched for it. That instance then registers as
// spare capacity for whichever job lost its own machine.
func isDisplaced(j *job.Job) bool {
	return j.RunnerInstanceID != "" && j.RunnerInstanceID != j.InstanceID
}

// failureMessage is the one-line summary shown beside the stage in
// the jobs UI, above the captured log. The stage is displayed on its
// own, so this says what the number means rather than repeating
// where it happened.
//
// A "run" failure is the runner process exiting, not a line of our
// script blowing up, so it carries no line number.
func failureMessage(stage string, exitCode, line int) string {
	if stage == stageRun {
		return fmt.Sprintf("actions-runner exited %d", exitCode)
	}

	if line > 0 {
		return fmt.Sprintf("script exit=%d at line %d", exitCode, line)
	}

	return fmt.Sprintf("script exit=%d", exitCode)
}

// jitConfigFailed answers a runner whose JIT config GitHub refused.
//
// Three things happen here: the runner gets a status code telling it
// whether retrying is worth the billed seconds, the response carries
// GitHub's own words, and the reason is audited - the instance shuts
// down seconds later, taking its own log with it.
func (h *Handler) jitConfigFailed(c *fiber.Ctx, j *job.Job, runnerName string, err error) error {
	reason := err.Error()
	temporary := false
	if apiErr, ok := errors.AsType[*ghapp.APIError](err); ok {
		reason = apiErr.Error()
		temporary = apiErr.Temporary()
	}

	slog.Error("runner.register: jit config failed",
		"job_id", j.ID, "runner", runnerName, "temporary", temporary, "err", err)

	// Audited even though the runner reports its own failure: the
	// runner only saw a status code, and a revoked installation shows
	// up here as one row per attempt - the signal an operator needs
	// when every job in a project starts failing at once.
	if putErr := h.Runtime.Store.Audit.Put(c.UserContext(), &audit.Entry{
		ID:         uuid.New().String(),
		Action:     audit.ActionRunnerRegisterFailed,
		TargetType: "job",
		TargetID:   j.ID,
		Detail: audit.Detail(map[string]any{
			"reason":    reason,
			"temporary": temporary,
			"runner":    runnerName,
		}),
		ClientIP:   c.IP(),
		OccurredAt: time.Now().UTC(),
	}); putErr != nil {
		slog.Warn("runner.register: audit put failed", "job_id", j.ID, "err", putErr)
	}

	if temporary {
		// 503 is in curl's transient set, so the bootstrap's --retry
		// budget rides out a GitHub blip without us saying anything.
		return response.ServiceUnavailable(c, reason)
	}

	return response.FailedDependency(c, reason)
}

// Complete is POST /api/runner/complete.
// Best-effort - the authoritative job-completion signal is the
// GitHub workflow_job webhook.
// This endpoint only marks the local instance row and audits.
func (h *Handler) Complete(c *fiber.Ctx) error {
	in, err := validation.BindAndValidate[completeInput](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	j := h.authenticate(c, in.JobID, in.CallbackToken)
	if j == nil {
		return nil
	}

	// Lifecycle gate (layer 3 of the callback contract). The webhook
	// often lands first, so completed/failed/cancelled are normal here
	// - the instance really did run and its termination + final cost
	// still need recording. queued/claimed means the runner never
	// registered, and reaped means the reaper already terminated the
	// instance and stamped terminated_at. Accepting either would stamp
	// state (and re-finalize cost off a fresh terminated_at) for a
	// lifecycle this callback wasn't part of.
	switch j.Status {
	case job.StatusStarting, job.StatusRunning, job.StatusCompleted, job.StatusFailed, job.StatusCancelled:
	default:
		slog.Warn("runner.complete: rejected for job status",
			"job_id", j.ID, "status", j.Status, "client_ip", c.IP())

		return response.Conflict(c, fmt.Sprintf("job in status %q", j.Status))
	}

	now := time.Now().UTC()
	instanceID := h.callerInstance(j)
	if instanceID != "" {
		ended, err := h.Runtime.Store.Instance.MarkEnded(c.UserContext(), instanceID, now)
		if err != nil {
			slog.Warn("runner.complete: instance update failed",
				"job_id", j.ID, "instance_id", instanceID, "err", err)
		} else if !ended {
			// A replay. The first report already did all of this.
			return response.NoContent(c)
		}

		// Refine the cost estimate with the actual billable window
		// (terminated_at - launched_at) now that terminated_at is
		// stamped. The earlier MarkCompleted/MarkFailed estimate
		// missed the runner-shutdown tail that runs between the
		// workflow_job webhook and this callback.
		if err := h.Runtime.Store.Job.FinalizeCost(c.UserContext(), instanceID); err != nil {
			slog.Warn("runner.complete: cost finalize failed",
				"job_id", j.ID, "instance_id", instanceID, "err", err)
		}
	}

	if err := h.Runtime.Store.Audit.Put(c.UserContext(), &audit.Entry{
		ID:         uuid.New().String(),
		Action:     audit.ActionInstanceTerminated,
		TargetType: "instance",
		TargetID:   instanceID,
		Detail: audit.Detail(map[string]any{
			"job_id":    j.ID,
			"exit_code": in.ExitCode,
		}),
		ClientIP:   c.IP(),
		OccurredAt: now,
	}); err != nil {
		slog.Warn("runner.complete: audit put failed", "job_id", j.ID, "err", err)
	}

	return response.NoContent(c)
}

// callerInstance is the machine this callback came from.
//
// The runner knows only the job id it booted with, and jobs.instance_id
// is the machine launched for that job - so it identifies the caller
// even when GitHub ran the job somewhere else. That is the reason the
// launch pairing is kept in its own column: stamping
// runner_instance_id here would mark a live host terminated, dropping
// it out of the reaper's sweep to bill until max_runtime unwatched.
func (h *Handler) callerInstance(j *job.Job) string {
	return j.InstanceID
}

// Error is POST /api/runner/error.
// The user-data ERR-trap fires here when bootstrap blows up
// (IMDSv2 failure, runner download failure, ./run.sh exits non-zero, etc.).
// Same callback-token auth as Register / Complete - the token's hash was stamped on
// the job row at spawn time, so we can verify even when the runner
// never registered.
// Before the runner registered, requeues the job, or fails it once the
// attempts are used up. The captured log is attached either way.
// Truncates Log to failureLogMaxBytes to keep one runaway instance
// from filling the database.
func (h *Handler) Error(c *fiber.Ctx) error {
	// Endpoint-specific size cap, stricter than the global BodyLimit:
	// reject 256 KiB+ bodies before unmarshal to discourage chatty
	// runners from blasting multi-MB logs we'd just truncate below.
	// Checked via Content-Length so we don't have to read the body
	// first. A missing or malformed header falls through to the
	// global BodyLimit + truncation.
	if cl := c.Get("Content-Length"); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n > errorRequestMaxBytes {
			return response.BadRequest(c, "request body too large")
		}
	}

	in, err := validation.BindAndValidate[errorInput](c)
	if err != nil {
		fes := validation.Humanize(err)

		return response.BadRequestFields(c, validation.Summary(fes), fes)
	}

	j := h.authenticate(c, in.JobID, in.CallbackToken)
	if j == nil {
		return nil
	}

	// Lifecycle gate (layer 3 of the callback contract). Only in-flight
	// jobs may be failed from the instance side. The callback token
	// outlives the job by design (max_runtime + slack), so without this
	// gate a late or replayed error callback would overwrite a
	// completed/cancelled job's status, completed_at, and cost with an
	// attacker-chosen failure log. The shipped user-data even does this
	// innocently: cancel a workflow while the instance boots and the
	// register 400 trips the ERR trap.
	switch j.Status {
	case job.StatusClaimed, job.StatusStarting, job.StatusRunning:
	default:
		slog.Warn("runner.error: rejected for job status",
			"job_id", j.ID, "status", j.Status, "client_ip", c.IP())

		return response.Conflict(c, fmt.Sprintf("job in status %q", j.Status))
	}

	stage := strings.TrimSpace(in.Stage)
	stage = cmp.Or(stage, stageBootstrap)
	logBody := in.Log
	if len(logBody) > failureLogMaxBytes {
		// Keep the tail - the failure is almost always at the end
		// of the captured output.
		logBody = "...[truncated]...\n" + logBody[len(logBody)-failureLogMaxBytes:]
	}

	msg := failureMessage(stage, in.ExitCode, in.Line)

	// Pool runners take each other's jobs. A report from a host that ran
	// somebody else's job, or whose own job ran elsewhere, says nothing
	// about this job, and the workflow on the host could have written it.
	foreign := isDisplaced(j)
	if !foreign && j.InstanceID != "" {
		foreign, err = h.Runtime.Store.Job.RanOtherJob(c.UserContext(), j.InstanceID, j.ID)
		if err != nil {
			return response.Internal(c, err)
		}
	}

	if foreign {
		slog.Warn("runner.error: host did not run this job, report not attached",
			"job_id", j.ID, "instance_id", j.InstanceID, "ran_on", j.RunnerInstanceID, "stage", stage, "msg", msg)

		return response.NoContent(c)
	}

	now := time.Now().UTC()

	// Once the job is running, GitHub owns the verdict: a
	// workflow_job webhook carries the real conclusion, and the
	// runner process exiting non-zero says the machine had a problem,
	// not that the work failed. Writing 'failed' here would stick -
	// MarkCompleted will not move a row out of a terminal state.
	//
	// Before `running` no webhook is coming (the runner never
	// connected), so this report decides: another host, or failure.
	if j.Status == job.StatusRunning {
		if err := h.Runtime.Store.Job.AttachFailureLog(c.UserContext(), j.ID, stage, msg, logBody); err != nil {
			return response.Internal(c, err)
		}

		slog.Info("runner.error: log attached, outcome left to the webhook",
			"job_id", j.ID, "stage", stage, "exit_code", in.ExitCode)

		return response.NoContent(c)
	}

	attempts := j.Attempts + 1
	retry := attempts < maxBootstrapAttempts
	action := audit.ActionJobFailed
	if retry {
		action = audit.ActionJobRequeued
		err = h.Runtime.Store.Job.RetryBootstrap(c.UserContext(), j.ID, stage, msg, logBody, now.Add(bootstrapRetryDelay))
	} else {
		msg = fmt.Sprintf("%s, gave up after %d attempts", msg, attempts)
		err = h.Runtime.Store.Job.MarkFailedWithLog(c.UserContext(), j.ID, stage, msg, logBody, now)
	}

	if err != nil {
		if errors.Is(err, jobstore.ErrStatusConflict) {
			return response.Conflict(c, "job already finalized")
		}

		return response.Internal(c, err)
	}

	if instanceID := h.callerInstance(j); instanceID != "" {
		if _, err := h.Runtime.Store.Instance.MarkEnded(c.UserContext(), instanceID, now); err != nil {
			slog.Warn("runner.error: instance update failed",
				"job_id", j.ID, "instance_id", instanceID, "err", err)
		}

		// See Complete: refine cost using the now-stamped
		// terminated_at. Bootstrap-fail instances usually terminate
		// almost immediately, so the change is small but consistent.
		if err := h.Runtime.Store.Job.FinalizeCost(c.UserContext(), instanceID); err != nil {
			slog.Warn("runner.error: cost finalize failed",
				"job_id", j.ID, "instance_id", instanceID, "err", err)
		}
	}

	if err := h.Runtime.Store.Audit.Put(c.UserContext(), &audit.Entry{
		ID:         uuid.New().String(),
		Action:     action,
		TargetType: "job",
		TargetID:   j.ID,
		Detail: audit.Detail(map[string]any{
			"stage":    stage,
			"exit":     in.ExitCode,
			"line":     in.Line,
			"attempts": attempts,
		}),
		ClientIP:   c.IP(),
		OccurredAt: now,
	}); err != nil {
		slog.Warn("runner.error: audit put failed", "job_id", j.ID, "err", err)
	}

	slog.Warn("runner bootstrap failed", "job_id", j.ID, "stage", stage, "exit", in.ExitCode, "retry", retry)

	return response.NoContent(c)
}

// authenticate is the security boundary for runner self-callbacks.
// It implements the three-layer contract documented in
// internal/core/callback/callback.go:
//
//  1. callback.Verify - HMAC-SHA256 over <job_id>.<exp> proves the
//     token was minted by this server and is not yet expired. Constant
//     time inside hmac.Equal.
//  2. Hash(token) constant-time-compared (subtle.ConstantTimeCompare)
//     against the sha256 hex digest stored on the job row at spawn
//     time. Binds the token to a single job, so a leaked token cannot
//     be replayed against a different job.
//  3. Job-exists check (the Get above). Lifecycle-state checks
//     (e.g. j.Status == "claimed") happen at the call site after
//     authenticate returns the job.
//
// Contract for callers: on any auth failure the appropriate HTTP
// response is already written and authenticate returns nil. The
// caller MUST then `return nil` to Fiber rather than tuple-propagating
// the nil through error-returning helpers, otherwise the response is
// sent twice. See Register / Complete / Error above for the canonical
// pattern.
func (h *Handler) authenticate(c *fiber.Ctx, jobID, token string) *job.Job {
	parsedJobID, ok := callback.Verify(token, h.HMACKey)
	if !ok || parsedJobID != jobID {
		_ = response.Unauthorized(c, "invalid callback_token")

		return nil
	}

	j, err := h.Runtime.Store.Job.Get(c.UserContext(), jobID)
	if err != nil {
		_ = response.Internal(c, err)

		return nil
	}

	if j == nil {
		_ = response.NotFound(c, "job not found")

		return nil
	}

	want := callback.Hash(token)
	if subtle.ConstantTimeCompare([]byte(j.CallbackTokenHash), []byte(want)) != 1 {
		_ = response.Unauthorized(c, "callback_token mismatch")

		return nil
	}

	return j
}

func splitRepoFullName(s string) (owner, name string, err error) {
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("malformed repo full_name %q", s)
	}

	return parts[0], parts[1], nil
}
