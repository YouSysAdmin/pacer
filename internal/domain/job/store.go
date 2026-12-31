// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package job

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/yousysadmin/pacer/internal/core/dbutil"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
)

// Store is the SQLite-backed persistence for the job queue + lifecycle.
type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// ErrJobMissing is returned by lifecycle writes (StampSpawn, ...) when
// the targeted job row no longer exists. Callers treat this as a
// roll-back signal: the orchestrator unwinds an in-flight spawn.
var ErrJobMissing = errors.New("job: row missing")

// ErrStatusConflict is returned by the Mark* transitions when the row
// exists but its current status does not allow the transition. The
// check lives in the UPDATE's WHERE clause so two concurrent callers
// cannot both win a read-then-write race.
var ErrStatusConflict = errors.New("job: status does not allow transition")

// foreignGrace leaves a job on a foreign runner time for its completed
// webhook.
const foreignGrace = time.Hour

// terminalStatuses is the SQL list of states no webhook or runner
// callback may overwrite. A late redelivery after the reaper or the
// orchestrator finalized the row must be a no-op.
const terminalStatuses = `('completed','failed','cancelled','reaped')`

// execTransition runs an UPDATE that carries its own status predicate
// and maps "0 rows" to ErrJobMissing or ErrStatusConflict.
func (s *Store) execTransition(ctx context.Context, id, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n > 0 {
		return nil
	}

	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobMissing
		}

		return err
	}

	return ErrStatusConflict
}

// ErrBootstrapUnavailable is returned by ConsumeBootstrap when no
// valid job row matches the requested instance_id (missing,
// already-consumed, stale, or no longer in claimed state). Handler
// surfaces this as 410 Gone so the runner doesn't retry.
var ErrBootstrapUnavailable = errors.New("job: bootstrap unavailable")

func (s *Store) Put(ctx context.Context, j *jobmodel.Job) error {
	if j.QueuedAt.IsZero() {
		j.QueuedAt = time.Now()
	}

	j.QueuedAt = j.QueuedAt.UTC()
	_, err := s.db.ExecContext(ctx, `
        INSERT INTO jobs (
            id, gh_job_id, gh_run_id, installation_id, repo_full_name,
            project_id, pool_id, status, instance_id, callback_token_hash,
            queued_at, claimed_at, started_at, completed_at,
            failure_stage, failure_message, attempts, next_retry_at,
            sender_login, payload
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    `,
		j.ID, j.GHJobID, j.GHRunID, j.InstallationID, j.RepoFullName,
		j.ProjectID, dbutil.NullStr(j.PoolID), string(j.Status),
		dbutil.NullStr(j.InstanceID), dbutil.NullStr(j.CallbackTokenHash),
		j.QueuedAt, dbutil.NullTime(j.ClaimedAt), dbutil.NullTime(j.StartedAt), dbutil.NullTime(j.CompletedAt),
		dbutil.NullStr(j.FailureStage), dbutil.NullStr(j.FailureMessage),
		j.Attempts, dbutil.NullTime(j.NextRetryAt), j.SenderLogin, string(j.Payload),
	)

	return err
}

func (s *Store) Get(ctx context.Context, id string) (*jobmodel.Job, error) {
	return s.scanOne(ctx, "WHERE id = ?", id)
}

func (s *Store) GetByGHJobID(ctx context.Context, ghJobID int64) (*jobmodel.Job, error) {
	return s.scanOne(ctx, "WHERE gh_job_id = ?", ghJobID)
}

// GetByInstanceID returns the unfinished job occupying an instance -
// the reaper's question before it ends anything.
//
// A confirmed answer wins: a row whose runner_instance_id names this
// host was placed there by GitHub. Failing that, the job launched for
// the host counts, but only while nothing has placed it elsewhere -
// once its runner_instance_id names another machine, this host is
// running someone else's work or none at all, and guessing is exactly
// the mistake this lookup exists to stop.
//
// Pre-terminal rows only. A finished job keeps its binding as history
// and must not be re-finalized.
func (s *Store) GetByInstanceID(ctx context.Context, instanceID string) (*jobmodel.Job, error) {
	if instanceID == "" {
		return nil, nil
	}

	return s.scanOne(ctx,
		`WHERE status NOT IN `+terminalStatuses+`
		   AND (runner_instance_id = ?
		        OR (runner_instance_id IS NULL AND foreign_runner = 0 AND instance_id = ?))
		 ORDER BY (runner_instance_id IS NULL), queued_at DESC
		 LIMIT 1`, instanceID, instanceID)
}

// Claim atomically pops the oldest queued job whose POOL still has
// capacity (active jobs < pool.max_concurrent_runners) AND whose
// PROJECT-wide ceiling (when set non-zero) is not yet reached AND
// whose REPO cap (when bound and non-zero) is not yet reached, then
// flips it to claimed.
//
// A job of a repo-scoped project also needs its repo still bound there.
//
// The project and repo ceilings read "<= 0 means no ceiling" rather
// than "= 0": a count is never below a negative bound, so a bad row
// would otherwise hold every one of its jobs in the queue with
// nothing logged anywhere to say why.
// MaxOpenConns(1) on the connection pool serializes this with all other writes.
// Explicit transaction kept for clarity and ease of porting to postgres.
func (s *Store) Claim(ctx context.Context, now time.Time) (*jobmodel.Job, error) {
	now = dbutil.UTC(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}

	defer func() { _ = tx.Rollback() }()

	var id string
	row := tx.QueryRowContext(ctx, `
        SELECT j.id
        FROM jobs j
        JOIN pools po ON po.id = j.pool_id AND po.disabled = 0
        JOIN projects pr ON pr.id = j.project_id AND pr.disabled = 0
        LEFT JOIN repos re ON re.full_name = j.repo_full_name
        WHERE j.status = 'queued'
          AND (j.next_retry_at IS NULL OR j.next_retry_at <= ?)
          AND (pr.scope = 'org' OR re.project_id = j.project_id)
          AND (
              SELECT COUNT(*) FROM jobs jc
              WHERE jc.pool_id = j.pool_id
                AND jc.status IN ('claimed','starting','running') AND jc.foreign_runner = 0
          ) < po.max_concurrent_runners
          AND (
              pr.max_concurrent_runners <= 0
              OR (
                  SELECT COUNT(*) FROM jobs jc
                  WHERE jc.project_id = j.project_id
                    AND jc.status IN ('claimed','starting','running') AND jc.foreign_runner = 0
              ) < pr.max_concurrent_runners
          )
          AND (
              re.full_name IS NULL
              OR COALESCE(re.max_concurrent_runners, 0) <= 0
              OR (
                  SELECT COUNT(*) FROM jobs jc
                  WHERE jc.repo_full_name = j.repo_full_name
                    AND jc.status IN ('claimed','starting','running') AND jc.foreign_runner = 0
              ) < re.max_concurrent_runners
          )
        ORDER BY j.queued_at ASC
        LIMIT 1
    `, now)
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}

		return nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = 'claimed', claimed_at = ? WHERE id = ?`,
		now, id); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// The deferred Rollback returns sql.ErrTxDone after a successful
	// Commit. That's expected and the standard library treats it as a
	// no-op, so the blank-identifier discard is intentional.
	return s.Get(ctx, id)
}

func (s *Store) StampSpawn(ctx context.Context, id, instanceID, callbackTokenHash, bootstrapToken string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET instance_id = ?, callback_token_hash = ?, bootstrap_token = ? WHERE id = ?`,
		instanceID, callbackTokenHash, bootstrapToken, id)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrJobMissing
	}

	return nil
}

// BindRunnerInstance records which machine GitHub actually dispatched
// the job to, from workflow_job.runner_name.
//
// Written to its own column rather than over instance_id, because the
// two answer different questions and both have callers. instance_id
// is where the job's own runner callbacks arrive from and what its
// cost is billed against. runner_instance_id is where the work ran,
// and it is what the reaper must consult before ending anything.
//
// They diverge whenever a pool runs more than one job at once: pool
// runners share a label set by construction, so GitHub gives a queued
// job to whichever is free, with no notion of which job the instance
// was launched for.
//
// Pre-terminal rows only. A finished job's account of where it ran is
// history and does not get rewritten by a late redelivery.
func (s *Store) BindRunnerInstance(ctx context.Context, id, instanceID string) error {
	return s.execTransition(ctx, id,
		`UPDATE jobs SET runner_instance_id = ?, foreign_runner = 0 WHERE id = ? AND status NOT IN `+terminalStatuses,
		instanceID, id)
}

// MarkForeign records that GitHub ran the job on a runner Pacer did not
// launch. Such a job holds no concurrency slot. ErrStatusConflict means
// the job is over or already bound to an instance.
func (s *Store) MarkForeign(ctx context.Context, id string) error {
	return s.execTransition(ctx, id,
		`UPDATE jobs SET foreign_runner = 1 WHERE id = ? AND runner_instance_id IS NULL AND status NOT IN `+terminalStatuses,
		id)
}

// ConsumeBootstrap atomically reads-and-clears the bootstrap_token for
// the job stamped with this instance_id. Returns the raw callback
// token (the value the orchestrator stashed at spawn) or
// ErrBootstrapUnavailable when:
//
//   - no job exists with this instance_id, OR
//   - the job is no longer in status 'claimed' (already registered,
//     failed, or reaped) and was not displaced, OR
//   - claimed_at is older than ttl (stale spawn), OR
//   - bootstrap_token is NULL (already consumed - single-use).
//
// A displaced instance is one whose job GitHub gave to another runner
// while it was booting. It still gets its token as long as a job it
// could serve is waiting for a runner, because that job's own machine
// is the one that got taken.
//
// Single-use is enforced by the UPDATE clearing bootstrap_token. A
// concurrent second call will find NULL and return ErrBootstrapUnavailable.
func (s *Store) ConsumeBootstrap(ctx context.Context, instanceID string, ttl time.Duration, now time.Time) (token, jobID string, err error) {
	now = dbutil.UTC(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}

	defer func() { _ = tx.Rollback() }()

	cutoff := now.Add(-ttl)
	row := tx.QueryRowContext(ctx, `
        SELECT j.id, j.bootstrap_token
        FROM jobs j
        WHERE j.instance_id = ?
          AND j.bootstrap_token IS NOT NULL
          AND j.claimed_at IS NOT NULL
          AND j.claimed_at >= ?
          AND (
              (j.status = 'claimed' AND j.runner_instance_id IS NULL)
              OR (
                  j.runner_instance_id <> j.instance_id
                  AND EXISTS (
                      SELECT 1
                      FROM jobs w
                      JOIN projects pr ON pr.id = w.project_id
                      WHERE w.id <> j.id
                        AND w.pool_id = j.pool_id
                        AND w.status IN ('claimed','starting','running')
                        AND w.runner_instance_id IS NULL AND w.foreign_runner = 0
                        AND (pr.scope = 'org' OR w.repo_full_name = j.repo_full_name)
                  )
              )
          )
    `, instanceID, cutoff)
	var (
		id   string
		btok sql.NullString
	)
	if err := row.Scan(&id, &btok); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrBootstrapUnavailable
		}

		return "", "", err
	}

	if !btok.Valid || btok.String == "" {
		return "", "", ErrBootstrapUnavailable
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET bootstrap_token = NULL WHERE id = ?`, id); err != nil {
		return "", "", err
	}

	if err := tx.Commit(); err != nil {
		return "", "", err
	}

	return btok.String, id, nil
}

// MarkRunning moves a pre-run job to running. Only queued, claimed
// and starting rows qualify, so a late in_progress webhook or a
// second Register call cannot resurrect or double-start a job.
func (s *Store) MarkRunning(ctx context.Context, id, instanceID string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'running', instance_id = COALESCE(?, instance_id), started_at = ?
		 WHERE id = ? AND status IN ('queued','claimed','starting')`,
		dbutil.NullStr(instanceID), now, id)
}

// UpdatePayload overwrites jobs.payload with the latest workflow_job
// webhook body. The in_progress and completed actions carry a richer
// blob than the queued action (steps[] is populated, started_at /
// completed_at are stamped, sender drift is reflected) and the modal
// is more useful when that data is on hand. Job-row state columns
// (status, claimed_at, etc.) are authoritative. The payload is purely
// for display.
func (s *Store) UpdatePayload(ctx context.Context, id string, payload []byte) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET payload = ? WHERE id = ?`,
		string(payload), id)

	return err
}

// UpdatePayloadIfRunning is the conditional variant used by the
// detail-endpoint inline refresh path. The WHERE clause closes the
// race where a `completed` webhook lands between the handler's status
// check and our UPDATE - without it, an in-flight refresh could
// regress an authoritative final payload back to a partial running
// snapshot. Zero rows affected is silent success: it just means the
// job moved out of running state and our stale view should be
// discarded.
func (s *Store) UpdatePayloadIfRunning(ctx context.Context, id string, payload []byte) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET payload = ? WHERE id = ? AND status = 'running'`,
		string(payload), id)

	return err
}

// costSubquery is the SQL fragment that derives a job's estimated
// USD cost at terminal-state time - price_per_hour * elapsed-hours
// since the instance launched, looked up via the job's instance_id.
// julianday() returns days. * 24 converts to hours.
// An instance that already ended is billed for its own life only, since
// a job can be settled days after its machine is gone.
// NULL-safe: a missing instance row, or a NULL price, leaves the result NULL.
//
// Both timestamps are sliced to YYYY-MM-DDTHH:MM:SS (chars 1..19)
// before being fed to julianday(). modernc/sqlite stores time.Time
// as RFC3339Nano (9-digit fractional seconds plus trailing Z), and
// some sqlite builds return NULL from julianday() when the
// fractional precision is wider than the .SSS shape they accept.
// Truncating loses up to one second of precision - negligible for
// hour-billed compute.
const costSubquery = `(
    SELECT i.price_per_hour * 24 * MAX(0,
        COALESCE(julianday(substr(i.terminated_at, 1, 19)), julianday(substr(?, 1, 19)))
        - julianday(substr(i.launched_at, 1, 19)))
    FROM instances i
    WHERE i.id = jobs.instance_id
)`

// MarkCompleted finalizes a job as completed. Rows already in a
// terminal state are left untouched and ErrStatusConflict is returned.
func (s *Store) MarkCompleted(ctx context.Context, id string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'completed', completed_at = ?,
		    estimated_cost_usd = `+costSubquery+`
		 WHERE id = ? AND status NOT IN `+terminalStatuses,
		now, now, id)
}

// MarkFailed finalizes a job as failed with a stage and message.
// Same terminal-state guard as MarkCompleted.
func (s *Store) MarkFailed(ctx context.Context, id, stage, message string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'failed', failure_stage = ?, failure_message = ?,
		    completed_at = ?,
		    estimated_cost_usd = `+costSubquery+`
		 WHERE id = ? AND status NOT IN `+terminalStatuses,
		stage, message, now, now, id)
}

// MarkCancelled is the user-initiated-cancellation variant: GitHub
// reports workflow_job.completed with conclusion=cancelled when the
// user aborts a run from the UI / API. Lifecycle-wise identical to
// MarkFailed (terminal state, cost rollup runs) - the separate
// status lets the UI distinguish "the job blew up" from "the user
// cancelled it" without parsing failure_message.
func (s *Store) MarkCancelled(ctx context.Context, id, stage, message string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'cancelled', failure_stage = ?, failure_message = ?,
		    completed_at = ?,
		    estimated_cost_usd = `+costSubquery+`
		 WHERE id = ? AND status NOT IN `+terminalStatuses,
		stage, message, now, now, id)
}

// MarkConcluded finalizes a job from GitHub's workflow_job conclusion.
func (s *Store) MarkConcluded(ctx context.Context, id, conclusion string, now time.Time) error {
	switch conclusion {
	case "cancelled":
		return s.MarkCancelled(ctx, id, "github", "conclusion=cancelled", now)
	case "failure", "timed_out":
		return s.MarkFailed(ctx, id, "github", "conclusion="+conclusion, now)
	default:
		return s.MarkCompleted(ctx, id, now)
	}
}

// MarkFailedWithLog is the runner-bootstrap-error variant: the
// spawned instance posts the captured stdout/stderr to
// /api/runner/error and the handler routes here so the operator can
// see what blew up before the runner ever connected.
// Same lifecycle as MarkFailed otherwise.
func (s *Store) MarkFailedWithLog(ctx context.Context, id, stage, message, log string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'failed', failure_stage = ?, failure_message = ?,
		    failure_log = ?, completed_at = ?,
		    estimated_cost_usd = `+costSubquery+`
		 WHERE id = ? AND status NOT IN `+terminalStatuses,
		stage, message, log, now, now, id)
}

// AttachFailureLog records what an instance reported without deciding
// the job's outcome: only the diagnostic columns are touched, so
// status, completed_at and cost stay with whoever owns them.
//
// For a job GitHub is tracking, that owner is the workflow_job
// webhook. Used by the runner-error path once a job is running.
//
// No terminal-state guard: a webhook that already landed leaves the
// row failed with no log, and the log is what the operator needs.
// Stage and message are overwritten for the same reason.
func (s *Store) AttachFailureLog(ctx context.Context, id, stage, message, log string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET failure_stage = ?, failure_message = ?, failure_log = ? WHERE id = ?`,
		stage, message, log, id)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrJobMissing
	}

	return nil
}

// MarkReaped finalizes a job whose instance the reaper had to kill.
// Rows already finalized by the webhook keep their status and cost,
// the reaper only records the instance side in that case.
func (s *Store) MarkReaped(ctx context.Context, id string, now time.Time) error {
	now = dbutil.UTC(now)

	return s.execTransition(ctx, id,
		`UPDATE jobs SET status = 'reaped', completed_at = ?,
		    estimated_cost_usd = `+costSubquery+`
		 WHERE id = ? AND status NOT IN `+terminalStatuses,
		now, now, id)
}

// ReclaimStale returns jobs that were claimed before cutoff but never
// got an instance stamped (process crash or cancelled shutdown mid
// spawn) back to the queue. Jobs with an instance_id are left alone,
// since the reaper owns them through the instance row.
func (s *Store) ReclaimStale(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
        UPDATE jobs
        SET status = 'queued',
            claimed_at = NULL,
            callback_token_hash = NULL,
            bootstrap_token = NULL
        WHERE status = 'claimed'
          AND instance_id IS NULL
          AND claimed_at < ?
    `, cutoff.UTC())
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()

	return int(n), err
}

// Reschedule flips a claimed job back to 'queued', bumps its
// attempts counter, and gates it from being re-claimed until
// nextRetryAt. Used by the orchestrator when a capacity-class
// failure exhausts every (instance_type, subnet) combo - the job
// stays in flight rather than failing, and the next tick after
// nextRetryAt picks it up.
//
// Clears every credential the abandoned attempt minted, bootstrap_token
// included: the next attempt mints its own, and a raw token left on a
// queued row is a secret nothing can ever redeem.
//
// Returns ErrStatusConflict when GitHub gave the job to another runner
// during the launch, which settles it without this attempt.
func (s *Store) Reschedule(ctx context.Context, id string, attempts int, nextRetryAt time.Time) error {
	return s.execTransition(ctx, id, `
        UPDATE jobs
        SET status = 'queued',
            instance_id = NULL,
            callback_token_hash = NULL,
            bootstrap_token = NULL,
            claimed_at = NULL,
            attempts = ?,
            next_retry_at = ?
        WHERE id = ? AND status = 'claimed' AND runner_instance_id IS NULL
    `, attempts, dbutil.UTC(nextRetryAt), id)
}

// FailSpawn finalizes a job no machine could be launched for. Same
// guard as Reschedule.
func (s *Store) FailSpawn(ctx context.Context, id, message string, now time.Time) error {
	return s.execTransition(ctx, id, `
        UPDATE jobs SET status = 'failed', failure_stage = 'spawn', failure_message = ?, completed_at = ?
        WHERE id = ? AND status = 'claimed' AND runner_instance_id IS NULL
    `, message, dbutil.UTC(now), id)
}

// CancelUnbound finishes queued jobs of repo-scoped projects whose repo
// is no longer bound to them, and returns their ids. Claim would never
// pick them up.
func (s *Store) CancelUnbound(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
        UPDATE jobs
        SET status = 'cancelled', failure_stage = 'queue',
            failure_message = 'repository is no longer bound to the project', completed_at = ?
        WHERE status = 'queued'
          AND EXISTS (SELECT 1 FROM projects pr WHERE pr.id = jobs.project_id AND pr.scope <> 'org')
          AND NOT EXISTS (
              SELECT 1 FROM repos re
              WHERE re.full_name = jobs.repo_full_name AND re.project_id = jobs.project_id
          )
        RETURNING id`, dbutil.UTC(now))
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		ids = append(ids, id)
	}

	return ids, rows.Err()
}

// RepoQueuedCount counts the queued jobs of a repo in a project.
func (s *Store) RepoQueuedCount(ctx context.Context, projectID, repoFullName string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE status = 'queued' AND project_id = ? AND repo_full_name = ?`,
		projectID, repoFullName).Scan(&n)

	return n, err
}

// RunnerWanted reports whether a job is waiting that a spare runner,
// registered for the given job, could take. ConsumeBootstrap uses the
// same rule.
func (s *Store) RunnerWanted(ctx context.Context, j *jobmodel.Job) (bool, error) {
	var wanted bool
	err := s.db.QueryRowContext(ctx, `
        SELECT EXISTS (
            SELECT 1
            FROM jobs w
            JOIN projects pr ON pr.id = w.project_id
            WHERE w.id <> ?
              AND w.pool_id = ?
              AND w.status IN ('claimed','starting','running')
              AND w.runner_instance_id IS NULL AND w.foreign_runner = 0
              AND (pr.scope = 'org' OR w.repo_full_name = ?)
        )`, j.ID, j.PoolID, j.RepoFullName).Scan(&wanted)

	return wanted, err
}

// RanOtherJob reports whether GitHub ran a job other than id on the
// instance.
func (s *Store) RanOtherJob(ctx context.Context, instanceID, id string) (bool, error) {
	var ran bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM jobs WHERE runner_instance_id = ? AND id <> ?)`,
		instanceID, id).Scan(&ran)

	return ran, err
}

// ListOrphaned returns in-flight jobs whose host ended before cutoff,
// oldest first. The host is the runner GitHub named, or the launched
// instance while no runner is known to have taken the job.
//
// Without a runner the usual cause is GitHub giving another job to
// that instance. With one, the completed webhook never came. Either
// row still holds a concurrency slot, and nothing else revisits it.
//
// Jobs on foreign runners have no host to watch. They follow at the end
// of the list, foreignGrace after their start.
func (s *Store) ListOrphaned(ctx context.Context, cutoff time.Time, limit int) ([]*jobmodel.Job, error) {
	return s.listWhere(ctx, `
        WHERE status IN ('claimed','starting','running')
          AND (
              (foreign_runner = 1 AND started_at <= ?)
              OR (foreign_runner = 0 AND EXISTS (
                  SELECT 1 FROM instances i
                  WHERE i.id = COALESCE(jobs.runner_instance_id, jobs.instance_id)
                    AND i.state IN ('terminated','reaped')
                    AND i.terminated_at <= ?
              ))
          )
        ORDER BY foreign_runner, queued_at ASC
        LIMIT ?`, dbutil.UTC(cutoff.Add(-foreignGrace)), dbutil.UTC(cutoff), limit)
}

// listWhere runs jobListSelect with the given tail.
func (s *Store) listWhere(ctx context.Context, tail string, args ...any) ([]*jobmodel.Job, error) {
	rows, err := s.db.QueryContext(ctx, jobListSelect+" "+tail, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()
	var out []*jobmodel.Job
	for rows.Next() {
		j, err := scanJobRow(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, j)
	}

	return out, rows.Err()
}

// strandedWhere matches an in-flight job whose live host took another
// job, when the spare hosts of its pool do not cover all such jobs. A
// spare host has had no job yet and can serve the same repo, or any
// repo of an org-scoped project. The one argument is the latest time
// the other job may have started.
const strandedWhere = `
    status IN ('claimed','starting','running')
    AND runner_instance_id IS NULL AND foreign_runner = 0
    AND EXISTS (
        SELECT 1 FROM instances h
        JOIN jobs o ON o.runner_instance_id = h.id AND o.id <> jobs.id
        WHERE h.id = jobs.instance_id AND h.state IN ('starting','running')
          AND COALESCE(o.started_at, o.completed_at) <= ?
    )
    AND (
        SELECT COUNT(*) FROM jobs w
        JOIN projects pr ON pr.id = w.project_id
        JOIN instances h ON h.id = w.instance_id AND h.state IN ('starting','running')
        WHERE w.pool_id = jobs.pool_id
          AND w.status IN ('claimed','starting','running')
          AND w.runner_instance_id IS NULL AND w.foreign_runner = 0
          AND (pr.scope = 'org' OR w.repo_full_name = jobs.repo_full_name)
    ) > (
        SELECT COUNT(*) FROM instances h
        JOIN jobs l ON l.id = h.job_id
        JOIN projects pr ON pr.id = l.project_id
        WHERE h.pool_id = jobs.pool_id AND h.state IN ('starting','running')
          AND (pr.scope = 'org' OR l.repo_full_name = jobs.repo_full_name)
          AND NOT EXISTS (SELECT 1 FROM jobs o WHERE o.runner_instance_id = h.id)
    )`

// ListStranded returns jobs whose host GitHub gave to another job
// before cutoff, with no spare host left for them. The usual cause is a
// job that was still queued here and so has no machine to give back.
func (s *Store) ListStranded(ctx context.Context, cutoff time.Time, limit int) ([]*jobmodel.Job, error) {
	return s.listWhere(ctx, `WHERE `+strandedWhere+` ORDER BY queued_at ASC LIMIT ?`, dbutil.UTC(cutoff), limit)
}

// RequeueStranded puts a job from ListStranded back in the queue. The
// conditions are checked again, so several stranded jobs do not all
// leave for one missing host. Attempts stay, since nothing failed.
func (s *Store) RequeueStranded(ctx context.Context, id string, cutoff time.Time) error {
	return s.execTransition(ctx, id, `
        UPDATE jobs
        SET status = 'queued',
            instance_id = NULL,
            callback_token_hash = NULL,
            bootstrap_token = NULL,
            claimed_at = NULL,
            started_at = NULL,
            next_retry_at = NULL
        WHERE id = ? AND `+strandedWhere, id, dbutil.UTC(cutoff))
}

// RetryBootstrap requeues a job whose host failed before its runner
// registered. The report stays on the row until the next one.
func (s *Store) RetryBootstrap(ctx context.Context, id, stage, message, log string, nextRetryAt time.Time) error {
	return s.execTransition(ctx, id, `
        UPDATE jobs
        SET status = 'queued',
            instance_id = NULL,
            callback_token_hash = NULL,
            bootstrap_token = NULL,
            claimed_at = NULL,
            attempts = attempts + 1,
            next_retry_at = ?,
            failure_stage = ?, failure_message = ?, failure_log = ?
        WHERE id = ? AND status IN ('claimed','starting') AND runner_instance_id IS NULL
    `, dbutil.UTC(nextRetryAt), stage, message, log, id)
}

// RequeueOrphaned puts a job from ListOrphaned that never had a runner
// back in the queue and bumps its attempts. The WHERE clause repeats
// those conditions, so a webhook that lands in between wins and the
// caller gets ErrStatusConflict.
func (s *Store) RequeueOrphaned(ctx context.Context, id, instanceID string) error {
	return s.execTransition(ctx, id, `
        UPDATE jobs
        SET status = 'queued',
            instance_id = NULL,
            callback_token_hash = NULL,
            bootstrap_token = NULL,
            claimed_at = NULL,
            started_at = NULL,
            next_retry_at = NULL,
            foreign_runner = 0,
            attempts = attempts + 1
        WHERE id = ?
          AND instance_id = ?
          AND runner_instance_id IS NULL
          AND status IN ('claimed','starting','running')
    `, id, instanceID)
}

// List returns jobs filtered by Status / ProjectID / PoolID / Repo,
// newest first, capped at f.Limit (default 100, max 500) and skipping
// f.Offset rows.
//
// FailureLog and Payload come back empty on every row - see
// jobListSelect. Fetch the job by id when you need either.
func (s *Store) List(ctx context.Context, f jobmodel.ListFilter) ([]*jobmodel.Job, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}

	if limit > 500 {
		limit = 500
	}

	offset := max(f.Offset, 0)

	where, args := buildJobWhere(f)
	q := jobListSelect + where + " ORDER BY queued_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	var out []*jobmodel.Job
	for rows.Next() {
		j, err := scanJobRow(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, j)
	}

	return out, rows.Err()
}

// ClearLogsOlderThan drops the captured bootstrap log from finished
// jobs older than cutoff, returning how many rows it cleared.
//
// The log is cleared, NOT the job. A failure_log runs to 64 KiB while
// the row that owns it is a few hundred bytes, so this is where the
// unbounded growth lives - and deleting the rows instead would tear
// holes in the cost and runtime rollups, which read the jobs table
// directly. An operator debugging a month-old failure has lost the
// log by then anyway. An operator asking what last quarter cost has
// not lost the answer.
//
// Gated on completed_at so an in-flight job cannot have its log
// cleared out from under it, and on a non-empty failure_log so repeat
// sweeps over an already-clean window report zero instead of
// rewriting rows they have nothing to change.
func (s *Store) ClearLogsOlderThan(ctx context.Context, cutoff time.Time) (int, error) {
	cutoff = dbutil.UTC(cutoff)
	res, err := s.db.ExecContext(ctx, `
        UPDATE jobs
           SET failure_log = ''
         WHERE completed_at IS NOT NULL
           AND completed_at < ?
           AND failure_log IS NOT NULL
           AND failure_log != ''`, cutoff)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(n), nil
}

// Count returns the number of rows matching f, ignoring Limit + Offset.
// Sharing buildJobWhere with List guarantees pagination math (showing
// X-Y of total) reflects what's actually on the page.
func (s *Store) Count(ctx context.Context, f jobmodel.ListFilter) (int, error) {
	where, args := buildJobWhere(f)
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs"+where, args...).Scan(&n); err != nil {
		return 0, err
	}

	return n, nil
}

// buildJobWhere assembles the shared WHERE clause for List / Count
// so pagination totals match the page contents.
func buildJobWhere(f jobmodel.ListFilter) (string, []any) {
	var (
		conds []string
		args  []any
	)
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(f.Status))
	}

	if f.ProjectID != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, f.ProjectID)
	}

	if f.PoolID != "" {
		conds = append(conds, "pool_id = ?")
		args = append(args, f.PoolID)
	}

	if f.Repo != "" {
		conds = append(conds, "repo_full_name = ?")
		args = append(args, f.Repo)
	}

	if len(conds) == 0 {
		return "", args
	}

	return " WHERE " + strings.Join(conds, " AND "), args
}

// The two read shapes differ only in their bulky columns, so they
// share a head and tail and splice those in - one place to add a
// column, no chance of the projections drifting out of scan order.
const (
	jobColsHead = `id, gh_job_id, gh_run_id, installation_id, repo_full_name,
       project_id, pool_id, status, instance_id, runner_instance_id, foreign_runner,
       callback_token_hash,
       queued_at, claimed_at, started_at, completed_at,
       failure_stage, failure_message, `
	jobColsTail = `, estimated_cost_usd,
       attempts, next_retry_at, sender_login, `
	jobColsEnd = `, bootstrap_token
FROM jobs`
)

// jobSelect reads the whole row. Used by Get / GetByGHJobID, which
// feed the detail modal.
const jobSelect = `
SELECT ` + jobColsHead + `failure_log` + jobColsTail + `payload` + jobColsEnd

// jobListSelect blanks the two columns that carry bulk: failure_log
// runs to 64 KiB and payload is the whole GitHub webhook body. Only
// the detail view renders either, while the jobs table polls every
// 5 s at up to 500 rows a page - reading them there is megabytes of
// SQLite and JSON work per poll for data nothing on the page shows.
const jobListSelect = `
SELECT ` + jobColsHead + `''` + jobColsTail + `''` + jobColsEnd

func (s *Store) scanOne(ctx context.Context, where string, args ...any) (*jobmodel.Job, error) {
	row := s.db.QueryRowContext(ctx, jobSelect+" "+where, args...)
	j, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return j, err
}

func scanJobRow(r interface{ Scan(...any) error }) (*jobmodel.Job, error) {
	var j jobmodel.Job
	var poolID, instID, runnerInstID, callbackHash, failStage, failMsg, failLog, bootstrapTok sql.NullString
	var claimedAt, startedAt, completedAt, nextRetryAt sql.NullTime
	var costUSD sql.NullFloat64
	var status, senderLogin, payload string
	if err := r.Scan(&j.ID, &j.GHJobID, &j.GHRunID, &j.InstallationID,
		&j.RepoFullName, &j.ProjectID, &poolID,
		&status, &instID, &runnerInstID, &j.ForeignRunner, &callbackHash,
		&j.QueuedAt, &claimedAt, &startedAt, &completedAt,
		&failStage, &failMsg, &failLog, &costUSD,
		&j.Attempts, &nextRetryAt, &senderLogin, &payload, &bootstrapTok); err != nil {
		return nil, err
	}

	_ = bootstrapTok // raw token is read-and-cleared via ConsumeBootstrap. Not surfaced on the model
	j.SenderLogin = senderLogin
	j.PoolID = poolID.String
	j.Status = jobmodel.Status(status)
	j.InstanceID = instID.String
	j.RunnerInstanceID = runnerInstID.String
	j.CallbackTokenHash = callbackHash.String
	j.FailureStage = failStage.String
	j.FailureMessage = failMsg.String
	j.FailureLog = failLog.String
	if claimedAt.Valid {
		j.ClaimedAt = new(claimedAt.Time)
	}

	if startedAt.Valid {
		j.StartedAt = new(startedAt.Time)
	}

	if completedAt.Valid {
		j.CompletedAt = new(completedAt.Time)
	}

	if costUSD.Valid {
		j.EstimatedCostUSD = new(costUSD.Float64)
	}

	if nextRetryAt.Valid {
		j.NextRetryAt = new(nextRetryAt.Time)
	}

	j.Payload = []byte(payload)

	return &j, nil
}

// FinalizeCost recomputes a job's estimated_cost_usd from its
// instance's full billable window (terminated_at - launched_at), so
// the runner-shutdown tail that runs AFTER the workflow_job webhook
// fires is included. Called from every UpdateState(terminated|reaped)
// path. The earlier estimate stamped at MarkCompleted/MarkFailed/
// MarkReaped is overwritten in place.
//
// Both timestamps are sliced to char 1..19 for the same reason as
// costSubquery / StatusTimeseries: modernc/sqlite writes 9-digit
// nanos that some sqlite builds reject from julianday().
//
// No-op when the instance row is missing, its terminated_at is NULL
// (instance not yet marked terminated), or its price is NULL (the
// pricing fetch failed at spawn time - nothing to multiply by).
// The EXISTS guard in the outer WHERE is what makes those cases true
// no-ops: without it the no-row subquery would overwrite a cost
// already stamped by MarkCompleted/MarkFailed/MarkReaped with NULL.
func (s *Store) FinalizeCost(ctx context.Context, instanceID string) error {
	_, err := s.db.ExecContext(ctx, `
        UPDATE jobs
        SET estimated_cost_usd = (
            SELECT i.price_per_hour
                 * (julianday(substr(i.terminated_at, 1, 19))
                  - julianday(substr(i.launched_at,  1, 19))) * 24
            FROM instances i
            WHERE i.id = jobs.instance_id
              AND i.terminated_at  IS NOT NULL
              AND i.price_per_hour IS NOT NULL
        )
        WHERE jobs.instance_id = ?
          AND EXISTS (
            SELECT 1 FROM instances i
            WHERE i.id = jobs.instance_id
              AND i.terminated_at  IS NOT NULL
              AND i.price_per_hour IS NOT NULL
          )
    `, instanceID)

	return err
}

// StatusTimeseries groups terminal-state jobs by UTC calendar day.
// Rows outside [from, to) by completed_at are filtered out.
//
// We slice the date prefix with substr() rather than calling
// sqlite's date(): modernc/sqlite stores time.Time as RFC3339Nano
// (9-digit fractional seconds), and some sqlite builds return NULL
// from date() / strftime() when the fractional component is wider
// than the .SSS shape they accept. substr(x, 1, 10) is format-
// agnostic and works regardless of fractional precision because
// every RFC3339 string starts with YYYY-MM-DD.
//
// Empty response when no jobs completed in the window - the chart
// renderer pads zero-bars for the missing days if it wants a
// continuous axis.
// projectID narrows the chart to one project (the console's scope
// selector). Empty means every project.
func (s *Store) StatusTimeseries(ctx context.Context, from, to time.Time, projectID string) ([]jobmodel.DayBucket, error) {
	from = dbutil.UTC(from)
	to = dbutil.UTC(to)
	scope := ""
	args := []any{from, to}
	if projectID != "" {
		scope = "\n          AND j.project_id = ?"
		args = append(args, projectID)
	}

	rows, err := s.db.QueryContext(ctx, `
        SELECT substr(j.completed_at, 1, 10)                           AS day,
               SUM(CASE WHEN j.status = 'completed' THEN 1 ELSE 0 END) AS completed,
               SUM(CASE WHEN j.status = 'failed'    THEN 1 ELSE 0 END) AS failed,
               SUM(CASE WHEN j.status = 'cancelled' THEN 1 ELSE 0 END) AS cancelled,
               SUM(CASE WHEN j.status = 'reaped'    THEN 1 ELSE 0 END) AS reaped
        FROM jobs j
        WHERE j.status IN ('completed','failed','cancelled','reaped')
          AND j.completed_at IS NOT NULL
          AND j.completed_at >= ?
          AND j.completed_at <  ?`+scope+`
        GROUP BY day
        ORDER BY day ASC
    `, args...)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	var out []jobmodel.DayBucket
	for rows.Next() {
		var b jobmodel.DayBucket
		if err := rows.Scan(&b.Day, &b.Completed, &b.Failed, &b.Cancelled, &b.Reaped); err != nil {
			return nil, err
		}

		out = append(out, b)
	}

	return out, rows.Err()
}
