package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var (
	// ErrTaskNotFound indicates the requested task does not exist in factory.tasks.
	ErrTaskNotFound = errors.New("task not found")
	// ErrClaimNotFound indicates the requested claim does not exist in factory.task_claims.
	ErrClaimNotFound = errors.New("task claim not found")
	// ErrClaimNotActive indicates the target claim is no longer in the active status.
	ErrClaimNotActive = errors.New("task claim is not active")
	// ErrRunNotFound indicates the requested run does not exist in factory.runs.
	ErrRunNotFound = errors.New("run not found")
	// ErrClaimEpochMismatch indicates an optimistic claim_epoch CAS check matched 0 rows.
	ErrClaimEpochMismatch = errors.New("claim epoch mismatch")
	// ErrOwningPathsConflict indicates candidate owning_paths intersect an active repo claim.
	ErrOwningPathsConflict = errors.New("owning_paths conflict with active claim")
)

// ClaimEpochMismatchError records the expected and observed claim_epoch on a failed CAS update.
type ClaimEpochMismatchError struct {
	TaskID        string
	ClaimID       string
	ExpectedEpoch int64
	ActualEpoch   *int64
}

// Error implements the error interface.
func (e *ClaimEpochMismatchError) Error() string {
	target := e.TaskID
	if target == "" {
		target = e.ClaimID
	}
	if e.ActualEpoch != nil {
		return fmt.Sprintf("%s for %q: expected epoch %d, actual epoch %d", ErrClaimEpochMismatch, target, e.ExpectedEpoch, *e.ActualEpoch)
	}
	return fmt.Sprintf("%s for %q: expected epoch %d", ErrClaimEpochMismatch, target, e.ExpectedEpoch)
}

// Is allows errors.Is(err, ErrClaimEpochMismatch) matching.
func (e *ClaimEpochMismatchError) Is(target error) bool {
	return target == ErrClaimEpochMismatch
}

// OwningPathsConflictError describes which active claim caused an owning_paths conflict.
type OwningPathsConflictError struct {
	Repo               string
	ConflictingClaimID string
	Overlaps           []workflow.PathOverlap
}

// Error implements the error interface.
func (e *OwningPathsConflictError) Error() string {
	return fmt.Sprintf("%s in repo %q against active claim %q (%d overlap(s))",
		ErrOwningPathsConflict, e.Repo, e.ConflictingClaimID, len(e.Overlaps))
}

// Is allows errors.Is(err, ErrOwningPathsConflict) matching.
func (e *OwningPathsConflictError) Is(target error) bool {
	return target == ErrOwningPathsConflict
}

// ClaimStatus identifies the lifecycle state of a row in factory.task_claims.
type ClaimStatus string

const (
	ClaimStatusActive    ClaimStatus = "active"
	ClaimStatusCompleted ClaimStatus = "completed"
	ClaimStatusCancelled ClaimStatus = "cancelled"
	ClaimStatusFailed    ClaimStatus = "failed"
)

// Task mirrors a row in factory.tasks.
type Task struct {
	TaskID                     string
	Repo                       string
	IssueNumber                int64
	Status                     workflow.State
	PendingLane                workflow.OriginLane
	OriginLane                 workflow.OriginLane
	ClaimEpoch                 int64
	BlockedByIssues            []string
	PRNumber                   *int64
	PRNodeID                   *string
	BranchName                 *string
	BaseBranch                 *string
	LastPushedSHA              *string
	PendingPushSHA             *string
	InitialReadySHA            *string
	InitialDiffLines           *int
	ActiveRunID                *string
	IssueSnapshotHash          *string
	SynthesizedSpecJSON        json.RawMessage
	TriageApprovedSnapshotHash *string
	PendingRevise              bool
	NeedsRetargetRebase        bool
	LastEventAt                *time.Time
	Tier0Retries               int
	ReviewRounds               int
	CIFixRetries               int
	RebaseRetries              int
	ReviseRounds               int
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

// TaskUpdate holds optional mutations applied atomically under claim_epoch CAS.
type TaskUpdate struct {
	Status                     *workflow.State
	PendingLane                *workflow.OriginLane
	OriginLane                 *workflow.OriginLane
	NextClaimEpoch             *int64
	BlockedByIssues            *[]string
	PRNumber                   *int64
	PRNodeID                   *string
	BranchName                 *string
	BaseBranch                 *string
	LastPushedSHA              *string
	PendingPushSHA             *string
	ClearPendingPushSHA        bool
	InitialReadySHA            *string
	InitialDiffLines           *int
	ActiveRunID                *string
	ClearActiveRunID           bool
	IssueSnapshotHash          *string
	SynthesizedSpecJSON        json.RawMessage
	TriageApprovedSnapshotHash *string
	PendingRevise              *bool
	NeedsRetargetRebase        *bool
	LastEventAt                *time.Time
	Tier0Retries               *int
	ReviewRounds               *int
	CIFixRetries               *int
	RebaseRetries              *int
	ReviseRounds               *int
}

// TaskClaim mirrors a row in factory.task_claims.
type TaskClaim struct {
	ClaimID     string
	Repo        string
	IssueNumber int64
	ClaimEpoch  int64
	Status      ClaimStatus
	OwningPaths []string
	RiverJobID  int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// RunStartParams specifies fields when inserting a new run in factory.runs.
type RunStartParams struct {
	RunID   string
	TaskID  string
	Lane    string
	Adapter string
	Model   string
	Status  string
}

// RunRecord mirrors a row in factory.runs.
type RunRecord struct {
	RunID     string
	TaskID    string
	Lane      string
	Adapter   string
	Model     string
	Status    string
	CostUSD   float64
	StartedAt time.Time
	EndedAt   *time.Time
}

// ClaimAndEnqueueRequest specifies inputs for an atomic task claim + River job enqueue transaction.
type ClaimAndEnqueueRequest struct {
	Task          Task
	ExpectedEpoch *int64
	TaskUpdate    *TaskUpdate
	ClaimID       string
	OwningPaths   []string
	JobArgs       river.JobArgs
	InsertOpts    *river.InsertOpts
}

// ClaimAndEnqueueResult captures the persisted task, active claim, and River job ID.
type ClaimAndEnqueueResult struct {
	Task       Task
	Claim      TaskClaim
	RiverJobID int64
}

// TaskStore manages durable factory.tasks, factory.task_claims, and factory.runs
// using a factory_role-scoped pgxpool.Pool.
type TaskStore struct {
	pool *pgxpool.Pool
}

// NewTaskStore constructs a TaskStore backed by a factory_role pgxpool.Pool.
func NewTaskStore(pool *pgxpool.Pool) (*TaskStore, error) {
	if pool == nil {
		return nil, errors.New("factory pool must not be nil")
	}
	return &TaskStore{pool: pool}, nil
}

const taskColumns = `task_id, repo, issue_number, status, pending_lane, origin_lane, claim_epoch,
	blocked_by_issues, pr_number, pr_node_id, branch_name, base_branch,
	last_pushed_sha, pending_push_sha, initial_ready_sha, initial_diff_lines,
	active_run_id, issue_snapshot_hash, synthesized_spec_json, triage_approved_snapshot_hash,
	pending_revise, needs_retarget_rebase, last_event_at,
	tier0_retries, review_rounds, ci_fix_retries, rebase_retries, revise_rounds,
	created_at, updated_at`

const upsertTaskSQL = `
INSERT INTO factory.tasks (
	task_id, repo, issue_number, status, pending_lane, origin_lane, claim_epoch,
	blocked_by_issues, pr_number, pr_node_id, branch_name, base_branch,
	last_pushed_sha, pending_push_sha, initial_ready_sha, initial_diff_lines,
	active_run_id, issue_snapshot_hash, synthesized_spec_json, triage_approved_snapshot_hash,
	pending_revise, needs_retarget_rebase, last_event_at,
	tier0_retries, review_rounds, ci_fix_retries, rebase_retries, revise_rounds
) VALUES (
	$1, $2, $3, $4, $5, $6, $7,
	$8, $9, $10, $11, $12,
	$13, $14, $15, $16,
	$17, $18, $19, $20,
	$21, $22, $23,
	$24, $25, $26, $27, $28
)
ON CONFLICT (task_id) DO UPDATE SET
	repo = EXCLUDED.repo,
	issue_number = EXCLUDED.issue_number,
	status = EXCLUDED.status,
	pending_lane = EXCLUDED.pending_lane,
	origin_lane = EXCLUDED.origin_lane,
	claim_epoch = EXCLUDED.claim_epoch,
	blocked_by_issues = EXCLUDED.blocked_by_issues,
	pr_number = EXCLUDED.pr_number,
	pr_node_id = EXCLUDED.pr_node_id,
	branch_name = EXCLUDED.branch_name,
	base_branch = EXCLUDED.base_branch,
	last_pushed_sha = EXCLUDED.last_pushed_sha,
	pending_push_sha = EXCLUDED.pending_push_sha,
	initial_ready_sha = EXCLUDED.initial_ready_sha,
	initial_diff_lines = EXCLUDED.initial_diff_lines,
	active_run_id = EXCLUDED.active_run_id,
	issue_snapshot_hash = EXCLUDED.issue_snapshot_hash,
	synthesized_spec_json = EXCLUDED.synthesized_spec_json,
	triage_approved_snapshot_hash = EXCLUDED.triage_approved_snapshot_hash,
	pending_revise = EXCLUDED.pending_revise,
	needs_retarget_rebase = EXCLUDED.needs_retarget_rebase,
	last_event_at = EXCLUDED.last_event_at,
	tier0_retries = EXCLUDED.tier0_retries,
	review_rounds = EXCLUDED.review_rounds,
	ci_fix_retries = EXCLUDED.ci_fix_retries,
	rebase_retries = EXCLUDED.rebase_retries,
	revise_rounds = EXCLUDED.revise_rounds,
	updated_at = now()
RETURNING ` + taskColumns

const transitionTaskCASSQL = `
UPDATE factory.tasks SET
	status = COALESCE($3::text, status),
	pending_lane = COALESCE($4::text, pending_lane),
	origin_lane = COALESCE($5::text, origin_lane),
	claim_epoch = COALESCE($6::int, claim_epoch),
	blocked_by_issues = CASE WHEN $7::boolean THEN $8::text[] ELSE blocked_by_issues END,
	pr_number = COALESCE($9::bigint, pr_number),
	pr_node_id = COALESCE($10::text, pr_node_id),
	branch_name = COALESCE($11::text, branch_name),
	base_branch = COALESCE($12::text, base_branch),
	last_pushed_sha = COALESCE($13::text, last_pushed_sha),
	pending_push_sha = CASE WHEN $14::boolean THEN NULL ELSE COALESCE($15::text, pending_push_sha) END,
	initial_ready_sha = COALESCE($16::text, initial_ready_sha),
	initial_diff_lines = COALESCE($17::int, initial_diff_lines),
	active_run_id = CASE WHEN $18::boolean THEN NULL ELSE COALESCE($19::text, active_run_id) END,
	issue_snapshot_hash = COALESCE($20::text, issue_snapshot_hash),
	synthesized_spec_json = COALESCE($21::jsonb, synthesized_spec_json),
	triage_approved_snapshot_hash = COALESCE($22::text, triage_approved_snapshot_hash),
	pending_revise = COALESCE($23::boolean, pending_revise),
	needs_retarget_rebase = COALESCE($24::boolean, needs_retarget_rebase),
	last_event_at = COALESCE($25::timestamptz, last_event_at),
	tier0_retries = COALESCE($26::int, tier0_retries),
	review_rounds = COALESCE($27::int, review_rounds),
	ci_fix_retries = COALESCE($28::int, ci_fix_retries),
	rebase_retries = COALESCE($29::int, rebase_retries),
	revise_rounds = COALESCE($30::int, revise_rounds),
	updated_at = now()
WHERE task_id = $1 AND claim_epoch = $2
RETURNING ` + taskColumns

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// UpsertTask inserts or updates a task record in factory.tasks.
func (s *TaskStore) UpsertTask(ctx context.Context, task Task) (Task, error) {
	return upsertTaskWith(ctx, s.pool, task)
}

// UpsertTaskTx inserts or updates a task record within an existing pgx.Tx.
func (s *TaskStore) UpsertTaskTx(ctx context.Context, tx pgx.Tx, task Task) (Task, error) {
	if tx == nil {
		return Task{}, errors.New("transaction must not be nil")
	}
	return upsertTaskWith(ctx, tx, task)
}

func upsertTaskWith(ctx context.Context, q rowQuerier, task Task) (Task, error) {
	if err := validateTaskDefaults(&task); err != nil {
		return Task{}, err
	}
	var specArg any
	if len(task.SynthesizedSpecJSON) > 0 {
		specArg = []byte(task.SynthesizedSpecJSON)
	}
	row := q.QueryRow(ctx, upsertTaskSQL,
		task.TaskID, task.Repo, task.IssueNumber, string(task.Status), string(task.PendingLane), string(task.OriginLane), task.ClaimEpoch,
		task.BlockedByIssues, task.PRNumber, task.PRNodeID, task.BranchName, task.BaseBranch,
		task.LastPushedSHA, task.PendingPushSHA, task.InitialReadySHA, task.InitialDiffLines,
		task.ActiveRunID, task.IssueSnapshotHash, specArg, task.TriageApprovedSnapshotHash,
		task.PendingRevise, task.NeedsRetargetRebase, task.LastEventAt,
		task.Tier0Retries, task.ReviewRounds, task.CIFixRetries, task.RebaseRetries, task.ReviseRounds,
	)
	out, err := scanTask(row)
	if err != nil {
		return Task{}, fmt.Errorf("upsert task %q: %w", task.TaskID, err)
	}
	return out, nil
}

func validateTaskDefaults(task *Task) error {
	if strings.TrimSpace(task.TaskID) == "" {
		return errors.New("task_id must not be empty")
	}
	if strings.TrimSpace(task.Repo) == "" {
		return errors.New("repo must not be empty")
	}
	if task.IssueNumber <= 0 {
		return errors.New("issue_number must be positive")
	}
	if task.Status == "" {
		task.Status = workflow.StateAwaitingReady
	}
	if task.PendingLane == "" {
		task.PendingLane = workflow.OriginLaneWriter
	}
	if task.OriginLane == "" {
		task.OriginLane = workflow.OriginLaneWriter
	}
	if task.BlockedByIssues == nil {
		task.BlockedByIssues = []string{}
	}
	return nil
}

// GetTask fetches a task by primary key task_id.
func (s *TaskStore) GetTask(ctx context.Context, taskID string) (Task, error) {
	if strings.TrimSpace(taskID) == "" {
		return Task{}, errors.New("task_id must not be empty")
	}
	row := s.pool.QueryRow(ctx, `SELECT `+taskColumns+` FROM factory.tasks WHERE task_id = $1`, taskID)
	task, err := scanTask(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, ErrTaskNotFound
	}
	if err != nil {
		return Task{}, fmt.Errorf("get task %q: %w", taskID, err)
	}
	return task, nil
}

// GetTaskByIssue fetches a task by its unique (repo, issue_number) pair.
func (s *TaskStore) GetTaskByIssue(ctx context.Context, repo string, issueNumber int64) (Task, error) {
	if strings.TrimSpace(repo) == "" || issueNumber <= 0 {
		return Task{}, errors.New("repo and positive issue_number are required")
	}
	row := s.pool.QueryRow(ctx, `SELECT `+taskColumns+` FROM factory.tasks WHERE repo = $1 AND issue_number = $2`, repo, issueNumber)
	task, err := scanTask(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, ErrTaskNotFound
	}
	if err != nil {
		return Task{}, fmt.Errorf("get task %s#%d: %w", repo, issueNumber, err)
	}
	return task, nil
}

// TransitionTaskCAS atomically updates task fields only if claim_epoch equals expectedEpoch.
func (s *TaskStore) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update TaskUpdate) (Task, error) {
	return transitionTaskCASWith(ctx, s.pool, taskID, expectedEpoch, update)
}

// TransitionTaskCASTx executes TransitionTaskCAS inside an existing transaction.
func (s *TaskStore) TransitionTaskCASTx(ctx context.Context, tx pgx.Tx, taskID string, expectedEpoch int64, update TaskUpdate) (Task, error) {
	if tx == nil {
		return Task{}, errors.New("transaction must not be nil")
	}
	return transitionTaskCASWith(ctx, tx, taskID, expectedEpoch, update)
}

func transitionTaskCASWith(ctx context.Context, q rowQuerier, taskID string, expectedEpoch int64, update TaskUpdate) (Task, error) {
	if strings.TrimSpace(taskID) == "" {
		return Task{}, errors.New("task_id must not be empty")
	}

	setBlockedBy := update.BlockedByIssues != nil
	blockedByVal := []string{}
	if setBlockedBy && *update.BlockedByIssues != nil {
		blockedByVal = *update.BlockedByIssues
	}
	var specArg any
	if len(update.SynthesizedSpecJSON) > 0 {
		specArg = []byte(update.SynthesizedSpecJSON)
	}

	row := q.QueryRow(ctx, transitionTaskCASSQL,
		taskID,
		expectedEpoch,
		statePtr(update.Status),
		originLanePtr(update.PendingLane),
		originLanePtr(update.OriginLane),
		update.NextClaimEpoch,
		setBlockedBy,
		blockedByVal,
		update.PRNumber,
		update.PRNodeID,
		update.BranchName,
		update.BaseBranch,
		update.LastPushedSHA,
		update.ClearPendingPushSHA,
		update.PendingPushSHA,
		update.InitialReadySHA,
		update.InitialDiffLines,
		update.ClearActiveRunID,
		update.ActiveRunID,
		update.IssueSnapshotHash,
		specArg,
		update.TriageApprovedSnapshotHash,
		update.PendingRevise,
		update.NeedsRetargetRebase,
		update.LastEventAt,
		update.Tier0Retries,
		update.ReviewRounds,
		update.CIFixRetries,
		update.RebaseRetries,
		update.ReviseRounds,
	)

	out, err := scanTask(row)
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Task{}, fmt.Errorf("transition task %q (epoch=%d): %w", taskID, expectedEpoch, err)
	}

	var actualEpoch int64
	checkErr := q.QueryRow(ctx, `SELECT claim_epoch FROM factory.tasks WHERE task_id = $1`, taskID).Scan(&actualEpoch)
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return Task{}, ErrTaskNotFound
	}
	if checkErr != nil {
		return Task{}, fmt.Errorf("check task %q epoch after CAS miss: %w", taskID, checkErr)
	}
	return Task{}, &ClaimEpochMismatchError{
		TaskID:        taskID,
		ExpectedEpoch: expectedEpoch,
		ActualEpoch:   &actualEpoch,
	}
}

// CheckOwningPathsOverlapTx acquires pg_advisory_xact_lock(hashtext(repo)) inside tx
// and returns ErrOwningPathsConflict if candidate intersects any active claim's owning_paths.
func (s *TaskStore) CheckOwningPathsOverlapTx(ctx context.Context, tx pgx.Tx, repo string, candidate []string) error {
	if tx == nil {
		return errors.New("transaction must not be nil")
	}
	if strings.TrimSpace(repo) == "" {
		return errors.New("repo must not be empty")
	}

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, repo); err != nil {
		return fmt.Errorf("acquire owning_paths advisory lock for %q: %w", repo, err)
	}

	rows, err := tx.Query(ctx, `
		SELECT claim_id, owning_paths
		FROM factory.task_claims
		WHERE repo = $1 AND status = 'active'
		ORDER BY created_at ASC, claim_id ASC
	`, repo)
	if err != nil {
		return fmt.Errorf("query active claims for %q: %w", repo, err)
	}
	defer rows.Close()

	for rows.Next() {
		var claimID string
		var activePaths []string
		if scanErr := rows.Scan(&claimID, &activePaths); scanErr != nil {
			return fmt.Errorf("scan active claim for %q: %w", repo, scanErr)
		}
		if overlaps, pairs := workflow.OwningPathsOverlap(candidate, activePaths); overlaps {
			return &OwningPathsConflictError{
				Repo:               repo,
				ConflictingClaimID: claimID,
				Overlaps:           pairs,
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate active claims for %q: %w", repo, err)
	}
	return nil
}

// ClaimAndEnqueueTx atomically acquires the per-repo advisory lock, checks owning_paths
// disjointness against active claims, updates/upserts factory.tasks, inserts the River job
// via InsertTx, and records the active factory.task_claims row with river_job_id in one
// factory_role transaction.
func (s *TaskStore) ClaimAndEnqueueTx(ctx context.Context, inserter TxJobInserter, req ClaimAndEnqueueRequest) (ClaimAndEnqueueResult, error) {
	if err := validateClaimAndEnqueueRequest(&req, inserter); err != nil {
		return ClaimAndEnqueueResult{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ClaimAndEnqueueResult{}, fmt.Errorf("begin claim transaction: %w", err)
	}
	defer rollbackTx(ctx, tx)

	if err := s.CheckOwningPathsOverlapTx(ctx, tx, req.Task.Repo, req.OwningPaths); err != nil {
		return ClaimAndEnqueueResult{}, err
	}

	persistedTask, err := applyClaimTaskTx(ctx, tx, req)
	if err != nil {
		return ClaimAndEnqueueResult{}, err
	}

	insertRes, err := inserter.InsertTx(ctx, tx, req.JobArgs, req.InsertOpts)
	if err != nil {
		return ClaimAndEnqueueResult{}, err
	}
	if insertRes == nil || insertRes.Job == nil {
		return ClaimAndEnqueueResult{}, errors.New("river InsertTx returned nil job result")
	}

	claim, err := insertActiveClaimTx(ctx, tx, req.ClaimID, persistedTask, req.OwningPaths, insertRes.Job.ID)
	if err != nil {
		return ClaimAndEnqueueResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return ClaimAndEnqueueResult{}, fmt.Errorf("commit claim transaction: %w", err)
	}
	return ClaimAndEnqueueResult{
		Task:       persistedTask,
		Claim:      claim,
		RiverJobID: insertRes.Job.ID,
	}, nil
}

func validateClaimAndEnqueueRequest(req *ClaimAndEnqueueRequest, inserter TxJobInserter) error {
	if inserter == nil {
		return errors.New("tx job inserter must not be nil")
	}
	if strings.TrimSpace(req.ClaimID) == "" {
		return errors.New("claim_id must not be empty")
	}
	if req.JobArgs == nil {
		return errors.New("job_args must not be nil")
	}
	if req.OwningPaths == nil {
		req.OwningPaths = []string{}
	}
	return validateTaskDefaults(&req.Task)
}

func applyClaimTaskTx(ctx context.Context, tx pgx.Tx, req ClaimAndEnqueueRequest) (Task, error) {
	if req.ExpectedEpoch == nil {
		return upsertTaskWith(ctx, tx, req.Task)
	}
	var update TaskUpdate
	if req.TaskUpdate != nil {
		update = *req.TaskUpdate
	} else {
		nextEpoch := req.Task.ClaimEpoch
		update = TaskUpdate{
			Status:         &req.Task.Status,
			PendingLane:    &req.Task.PendingLane,
			OriginLane:     &req.Task.OriginLane,
			NextClaimEpoch: &nextEpoch,
			ActiveRunID:    req.Task.ActiveRunID,
			BranchName:     req.Task.BranchName,
			BaseBranch:     req.Task.BaseBranch,
		}
	}
	return transitionTaskCASWith(ctx, tx, req.Task.TaskID, *req.ExpectedEpoch, update)
}

func insertActiveClaimTx(ctx context.Context, tx pgx.Tx, claimID string, task Task, owningPaths []string, riverJobID int64) (TaskClaim, error) {
	row := tx.QueryRow(ctx, `
		INSERT INTO factory.task_claims (
			claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id
		) VALUES ($1, $2, $3, $4, 'active', $5, $6)
		RETURNING claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id, created_at, updated_at
	`, claimID, task.Repo, task.IssueNumber, task.ClaimEpoch, owningPaths, riverJobID)

	claim, err := scanClaim(row)
	if err != nil {
		return TaskClaim{}, fmt.Errorf("insert active task claim %q: %w", claimID, err)
	}
	return claim, nil
}

// CompleteClaimCAS transitions an active claim to 'completed' only if claim_epoch matches.
func (s *TaskStore) CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (TaskClaim, error) {
	return transitionClaimCASWith(ctx, s.pool, claimID, expectedEpoch, ClaimStatusCompleted)
}

// CompleteClaimCASTx transitions an active claim to 'completed' within tx only if claim_epoch matches.
func (s *TaskStore) CompleteClaimCASTx(ctx context.Context, tx pgx.Tx, claimID string, expectedEpoch int64) (TaskClaim, error) {
	if tx == nil {
		return TaskClaim{}, errors.New("transaction must not be nil")
	}
	return transitionClaimCASWith(ctx, tx, claimID, expectedEpoch, ClaimStatusCompleted)
}

// CancelClaimCAS transitions an active claim to 'cancelled' only if claim_epoch matches.
func (s *TaskStore) CancelClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (TaskClaim, error) {
	return transitionClaimCASWith(ctx, s.pool, claimID, expectedEpoch, ClaimStatusCancelled)
}

// CancelClaimCASTx transitions an active claim to 'cancelled' within tx only if claim_epoch matches.
func (s *TaskStore) CancelClaimCASTx(ctx context.Context, tx pgx.Tx, claimID string, expectedEpoch int64) (TaskClaim, error) {
	if tx == nil {
		return TaskClaim{}, errors.New("transaction must not be nil")
	}
	return transitionClaimCASWith(ctx, tx, claimID, expectedEpoch, ClaimStatusCancelled)
}

// FailClaimCAS transitions an active claim to 'failed' only if claim_epoch matches.
func (s *TaskStore) FailClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (TaskClaim, error) {
	return transitionClaimCASWith(ctx, s.pool, claimID, expectedEpoch, ClaimStatusFailed)
}

// FailClaimCASTx transitions an active claim to 'failed' within tx only if claim_epoch matches.
func (s *TaskStore) FailClaimCASTx(ctx context.Context, tx pgx.Tx, claimID string, expectedEpoch int64) (TaskClaim, error) {
	if tx == nil {
		return TaskClaim{}, errors.New("transaction must not be nil")
	}
	return transitionClaimCASWith(ctx, tx, claimID, expectedEpoch, ClaimStatusFailed)
}

func transitionClaimCASWith(ctx context.Context, q rowQuerier, claimID string, expectedEpoch int64, targetStatus ClaimStatus) (TaskClaim, error) {
	if strings.TrimSpace(claimID) == "" {
		return TaskClaim{}, errors.New("claim_id must not be empty")
	}

	row := q.QueryRow(ctx, `
		UPDATE factory.task_claims
		SET status = $3, updated_at = now()
		WHERE claim_id = $1 AND claim_epoch = $2 AND status = 'active'
		RETURNING claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id, created_at, updated_at
	`, claimID, expectedEpoch, string(targetStatus))

	claim, err := scanClaim(row)
	if err == nil {
		return claim, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return TaskClaim{}, fmt.Errorf("transition claim %q to %s: %w", claimID, targetStatus, err)
	}

	var actualEpoch int64
	var actualStatus string
	checkErr := q.QueryRow(ctx,
		`SELECT claim_epoch, status FROM factory.task_claims WHERE claim_id = $1`,
		claimID,
	).Scan(&actualEpoch, &actualStatus)
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return TaskClaim{}, ErrClaimNotFound
	}
	if checkErr != nil {
		return TaskClaim{}, fmt.Errorf("inspect claim %q after CAS miss: %w", claimID, checkErr)
	}
	if actualEpoch != expectedEpoch {
		return TaskClaim{}, &ClaimEpochMismatchError{
			ClaimID:       claimID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actualEpoch,
		}
	}
	return TaskClaim{}, fmt.Errorf("%w: claim %q has status %q", ErrClaimNotActive, claimID, actualStatus)
}

// GetClaim fetches a task claim by claim_id.
func (s *TaskStore) GetClaim(ctx context.Context, claimID string) (TaskClaim, error) {
	if strings.TrimSpace(claimID) == "" {
		return TaskClaim{}, errors.New("claim_id must not be empty")
	}
	row := s.pool.QueryRow(ctx, `
		SELECT claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id, created_at, updated_at
		FROM factory.task_claims
		WHERE claim_id = $1
	`, claimID)
	claim, err := scanClaim(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return TaskClaim{}, ErrClaimNotFound
	}
	if err != nil {
		return TaskClaim{}, fmt.Errorf("get claim %q: %w", claimID, err)
	}
	return claim, nil
}

// ListBlockedTasksByBlocker returns all tasks in status 'blocked' whose blocked_by_issues
// array contains blockerRef (using the partial GIN index idx_factory_tasks_blocked).
func (s *TaskStore) ListBlockedTasksByBlocker(ctx context.Context, blockerRef string) ([]Task, error) {
	if strings.TrimSpace(blockerRef) == "" {
		return nil, errors.New("blockerRef must not be empty")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+taskColumns+`
		FROM factory.tasks
		WHERE status = 'blocked' AND blocked_by_issues @> ARRAY[$1]::text[]
		ORDER BY created_at ASC, task_id ASC
	`, blockerRef)
	if err != nil {
		return nil, fmt.Errorf("list blocked tasks for %q: %w", blockerRef, err)
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		task, scanErr := scanTask(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan blocked task for %q: %w", blockerRef, scanErr)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blocked tasks for %q: %w", blockerRef, err)
	}
	return tasks, nil
}

// RecordRunStart inserts a run audit record into factory.runs.
func (s *TaskStore) RecordRunStart(ctx context.Context, params RunStartParams) (RunRecord, error) {
	if strings.TrimSpace(params.RunID) == "" || strings.TrimSpace(params.TaskID) == "" {
		return RunRecord{}, errors.New("run_id and task_id must not be empty")
	}
	if strings.TrimSpace(params.Lane) == "" || strings.TrimSpace(params.Adapter) == "" {
		return RunRecord{}, errors.New("lane and adapter must not be empty")
	}
	status := strings.TrimSpace(params.Status)
	if status == "" {
		status = "running"
	}

	row := s.pool.QueryRow(ctx, `
		INSERT INTO factory.runs (run_id, task_id, lane, adapter, model, status)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING run_id, task_id, lane, adapter, model, status, cost_usd::double precision, started_at, ended_at
	`, params.RunID, params.TaskID, params.Lane, params.Adapter, params.Model, status)

	rec, err := scanRun(row)
	if err != nil {
		return RunRecord{}, fmt.Errorf("record run start %q: %w", params.RunID, err)
	}
	return rec, nil
}

// RecordRunFinish finalizes a run in factory.runs with terminal status, cost, and ended_at.
func (s *TaskStore) RecordRunFinish(ctx context.Context, runID, status string, costUSD float64) (RunRecord, error) {
	if strings.TrimSpace(runID) == "" {
		return RunRecord{}, errors.New("run_id must not be empty")
	}
	if strings.TrimSpace(status) == "" {
		return RunRecord{}, errors.New("status must not be empty")
	}
	if costUSD < 0 {
		return RunRecord{}, errors.New("cost_usd must not be negative")
	}

	row := s.pool.QueryRow(ctx, `
		UPDATE factory.runs
		SET status = $2, cost_usd = $3, ended_at = now()
		WHERE run_id = $1
		RETURNING run_id, task_id, lane, adapter, model, status, cost_usd::double precision, started_at, ended_at
	`, runID, status, costUSD)

	rec, err := scanRun(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunRecord{}, ErrRunNotFound
	}
	if err != nil {
		return RunRecord{}, fmt.Errorf("record run finish %q: %w", runID, err)
	}
	return rec, nil
}

// GetRun retrieves a run record by run_id.
func (s *TaskStore) GetRun(ctx context.Context, runID string) (RunRecord, error) {
	if strings.TrimSpace(runID) == "" {
		return RunRecord{}, errors.New("run_id must not be empty")
	}
	row := s.pool.QueryRow(ctx, `
		SELECT run_id, task_id, lane, adapter, model, status, cost_usd::double precision, started_at, ended_at
		FROM factory.runs
		WHERE run_id = $1
	`, runID)
	rec, err := scanRun(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunRecord{}, ErrRunNotFound
	}
	if err != nil {
		return RunRecord{}, fmt.Errorf("get run %q: %w", runID, err)
	}
	return rec, nil
}

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	var statusStr, pendingStr, originStr string
	var specBytes []byte

	err := row.Scan(
		&t.TaskID, &t.Repo, &t.IssueNumber, &statusStr, &pendingStr, &originStr, &t.ClaimEpoch,
		&t.BlockedByIssues, &t.PRNumber, &t.PRNodeID, &t.BranchName, &t.BaseBranch,
		&t.LastPushedSHA, &t.PendingPushSHA, &t.InitialReadySHA, &t.InitialDiffLines,
		&t.ActiveRunID, &t.IssueSnapshotHash, &specBytes, &t.TriageApprovedSnapshotHash,
		&t.PendingRevise, &t.NeedsRetargetRebase, &t.LastEventAt,
		&t.Tier0Retries, &t.ReviewRounds, &t.CIFixRetries, &t.RebaseRetries, &t.ReviseRounds,
		&t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return Task{}, err
	}
	t.Status = workflow.State(statusStr)
	t.PendingLane = workflow.OriginLane(pendingStr)
	t.OriginLane = workflow.OriginLane(originStr)
	if specBytes != nil {
		t.SynthesizedSpecJSON = json.RawMessage(specBytes)
	}
	if t.BlockedByIssues == nil {
		t.BlockedByIssues = []string{}
	}
	return t, nil
}

func scanClaim(row pgx.Row) (TaskClaim, error) {
	var c TaskClaim
	var statusStr string
	err := row.Scan(
		&c.ClaimID, &c.Repo, &c.IssueNumber, &c.ClaimEpoch, &statusStr,
		&c.OwningPaths, &c.RiverJobID, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return TaskClaim{}, err
	}
	c.Status = ClaimStatus(statusStr)
	if c.OwningPaths == nil {
		c.OwningPaths = []string{}
	}
	return c, nil
}

func scanRun(row pgx.Row) (RunRecord, error) {
	var r RunRecord
	err := row.Scan(
		&r.RunID, &r.TaskID, &r.Lane, &r.Adapter, &r.Model,
		&r.Status, &r.CostUSD, &r.StartedAt, &r.EndedAt,
	)
	if err != nil {
		return RunRecord{}, err
	}
	return r, nil
}

func statePtr(s *workflow.State) *string {
	if s == nil {
		return nil
	}
	v := string(*s)
	return &v
}

func originLanePtr(l *workflow.OriginLane) *string {
	if l == nil {
		return nil
	}
	v := string(*l)
	return &v
}

func rollbackTx(ctx context.Context, tx pgx.Tx) {
	if tx == nil {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
