// Package factory implements the Tier-2 direct-mode Factory orchestrator,
// dispatch gate coordinator, durable River episode driver, idempotent publisher,
// Slice-2 PR body builder, redacted webhook notifier, and factory metrics.
package factory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// MetricsStoreStats summarizes durable task, claim, and run counts for FactoryMetricsReader.
type MetricsStoreStats struct {
	ActiveRuns        int
	QueuedTasks       int
	BlockedTasks      int
	MergedPRs         int64
	ClosedUnmergedPRs int64
	TotalSpendUSD     float64
}

// TaskStore persists and transitions durable task lifecycles, claims, and runs.
type TaskStore interface {
	UpsertTask(ctx context.Context, task durable.Task) (durable.Task, error)
	GetTask(ctx context.Context, taskID string) (durable.Task, error)
	GetTaskByIssue(ctx context.Context, repo string, issueNumber int64) (durable.Task, error)
	GetTaskByPR(ctx context.Context, repo string, prNumber int64) (durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
	ClaimAndEnqueue(ctx context.Context, req durable.ClaimAndEnqueueRequest) (durable.ClaimAndEnqueueResult, error)
	CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
	CancelClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
	FailClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
	GetClaim(ctx context.Context, claimID string) (durable.TaskClaim, error)
	ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error)
	ListBlockedTasksByBlocker(ctx context.Context, blockerRef string) ([]durable.Task, error)
	HasBlockedTasks(ctx context.Context, repo string) (bool, error)
	ListQueuedTasks(ctx context.Context, repo string) ([]durable.Task, error)
	ListTrackedTasksWithPR(ctx context.Context, repo string) ([]durable.Task, error)
	RecordRunStart(ctx context.Context, params durable.RunStartParams) (durable.RunRecord, error)
	RecordRunFinish(ctx context.Context, runID, status string, costUSD float64) (durable.RunRecord, error)
	ReadMetricsStats(ctx context.Context) (MetricsStoreStats, error)
}

// StepStore checkpoints and executes re-entrant run steps for an episode.
type StepStore interface {
	BeginStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error)
	CompleteStep(ctx context.Context, runID, stepName string, output any) (durable.StepRecord, error)
	FailStep(ctx context.Context, runID, stepName, errMsg string) (durable.StepRecord, error)
	GetStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error)
	ExecuteEpisode(ctx context.Context, driver durable.AgentEpisodeDriver, req durable.EpisodeRequest) (durable.EpisodeArtifactResult, error)
}

// SlotLeaser enforces global and per-repo container concurrency leases.
type SlotLeaser interface {
	AcquireDualSlot(ctx context.Context, req durable.SlotAcquireRequest) (durable.SlotLease, error)
	RenewLease(ctx context.Context, runID string, ttl time.Duration) error
	ReleaseRunLeases(ctx context.Context, runID string) error
}

// EpisodeEnqueuer enqueues short execution-bounded episodes onto lane queues.
type EpisodeEnqueuer interface {
	EnqueueEpisode(ctx context.Context, lane config.Lane, args EpisodeJobArgs, opts *river.InsertOpts) (int64, error)
}

// Backend aggregates all durable store, checkpoint, slot lease, and enqueue capabilities.
type Backend interface {
	TaskStore
	StepStore
	SlotLeaser
	EpisodeEnqueuer
}

var (
	_ Backend = (*PostgresBackend)(nil)
	_ Backend = (*MemoryBackend)(nil)
)

// ErrClaimAlreadyActive indicates a second active claim was attempted on the same issue.
var ErrClaimAlreadyActive = errors.New("active claim already exists for issue")

// PostgresBackendConfig configures PostgresBackend wrapping internal/durable components.
type PostgresBackendConfig struct {
	FactoryPool *pgxpool.Pool
	TaskStore   *durable.TaskStore
	StepStore   *durable.StepStore
	SlotLeaser  *durable.SlotLeaseManager
	RiverHost   *durable.RiverHost
}

// PostgresBackend implements Backend over factory_role Postgres tables, River,
// and ops.slot_leases via internal/durable.
type PostgresBackend struct {
	pool  *pgxpool.Pool
	tasks *durable.TaskStore
	steps *durable.StepStore
	slots SlotLeaser
	host  *durable.RiverHost
}

// NewPostgresBackend constructs a validated PostgresBackend from cfg.
func NewPostgresBackend(cfg PostgresBackendConfig) (*PostgresBackend, error) {
	taskStore, stepStore, err := resolveDurableStores(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.RiverHost == nil {
		return nil, errors.New("postgres backend: RiverHost is required")
	}
	if cfg.SlotLeaser == nil {
		return nil, errors.New("postgres backend: SlotLeaser is required")
	}
	return &PostgresBackend{
		pool:  cfg.FactoryPool,
		tasks: taskStore,
		steps: stepStore,
		slots: cfg.SlotLeaser,
		host:  cfg.RiverHost,
	}, nil
}

func resolveDurableStores(cfg PostgresBackendConfig) (*durable.TaskStore, *durable.StepStore, error) {
	tasks := cfg.TaskStore
	if tasks == nil {
		if cfg.FactoryPool == nil {
			return nil, nil, errors.New("postgres backend: TaskStore or FactoryPool is required")
		}
		var err error
		tasks, err = durable.NewTaskStore(cfg.FactoryPool)
		if err != nil {
			return nil, nil, err
		}
	}
	steps := cfg.StepStore
	if steps == nil {
		if cfg.FactoryPool == nil {
			return nil, nil, errors.New("postgres backend: StepStore or FactoryPool is required")
		}
		var err error
		steps, err = durable.NewStepStore(cfg.FactoryPool)
		if err != nil {
			return nil, nil, err
		}
	}
	return tasks, steps, nil
}

// UpsertTask inserts or updates a task record in factory.tasks.
func (b *PostgresBackend) UpsertTask(ctx context.Context, task durable.Task) (durable.Task, error) {
	return b.tasks.UpsertTask(ctx, task)
}

// GetTask fetches a task by primary key task_id.
func (b *PostgresBackend) GetTask(ctx context.Context, taskID string) (durable.Task, error) {
	return b.tasks.GetTask(ctx, taskID)
}

// GetTaskByIssue fetches a task by its unique (repo, issue_number) pair.
func (b *PostgresBackend) GetTaskByIssue(ctx context.Context, repo string, issueNumber int64) (durable.Task, error) {
	return b.tasks.GetTaskByIssue(ctx, repo, issueNumber)
}

// GetTaskByPR fetches the tracked task associated with (repo, pr_number).
func (b *PostgresBackend) GetTaskByPR(ctx context.Context, repo string, prNumber int64) (durable.Task, error) {
	if b.pool == nil {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	row := b.pool.QueryRow(ctx, `SELECT `+pgTaskSelectCols+` FROM factory.tasks WHERE repo = $1 AND pr_number = $2`, repo, prNumber)
	task, err := scanFactoryTask(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	if err != nil {
		return durable.Task{}, fmt.Errorf("get task by pr %s#%d: %w", repo, prNumber, err)
	}
	return task, nil
}

// TransitionTaskCAS atomically updates task fields only if claim_epoch equals expectedEpoch.
func (b *PostgresBackend) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	return b.tasks.TransitionTaskCAS(ctx, taskID, expectedEpoch, update)
}

// ClaimAndEnqueue atomically checks owning_paths disjointness, updates/upserts the task,
// inserts the River job onto the target lane queue, and creates an active claim.
func (b *PostgresBackend) ClaimAndEnqueue(ctx context.Context, req durable.ClaimAndEnqueueRequest) (durable.ClaimAndEnqueueResult, error) {
	copied := req
	opts, err := normalizeInsertOpts(req.Task.PendingLane, req.InsertOpts)
	if err != nil {
		return durable.ClaimAndEnqueueResult{}, err
	}
	copied.InsertOpts = opts
	return b.tasks.ClaimAndEnqueueTx(ctx, b.host, copied)
}

func normalizeInsertOpts(lane workflow.OriginLane, opts *river.InsertOpts) (*river.InsertOpts, error) {
	var out river.InsertOpts
	if opts != nil {
		out = *opts
	}
	if strings.TrimSpace(out.Queue) == "" {
		cfgLane := config.Lane(lane)
		if cfgLane == "" || cfgLane == config.Lane(workflow.OriginLaneAutoRebase) {
			cfgLane = config.LaneRebase
		}
		q, err := durable.QueueForLane(cfgLane)
		if err != nil {
			return nil, err
		}
		out.Queue = q
	}
	return &out, nil
}

// CompleteClaimCAS transitions an active claim to completed if claim_epoch matches.
func (b *PostgresBackend) CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return b.tasks.CompleteClaimCAS(ctx, claimID, expectedEpoch)
}

// CancelClaimCAS transitions an active claim to cancelled if claim_epoch matches.
func (b *PostgresBackend) CancelClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return b.tasks.CancelClaimCAS(ctx, claimID, expectedEpoch)
}

// FailClaimCAS transitions an active claim to failed if claim_epoch matches.
func (b *PostgresBackend) FailClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return b.tasks.FailClaimCAS(ctx, claimID, expectedEpoch)
}

// GetClaim fetches a task claim by claim_id.
func (b *PostgresBackend) GetClaim(ctx context.Context, claimID string) (durable.TaskClaim, error) {
	return b.tasks.GetClaim(ctx, claimID)
}

// ListActiveClaims returns all active task_claims in repo.
func (b *PostgresBackend) ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error) {
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(ctx, `
		SELECT claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id, created_at, updated_at
		FROM factory.task_claims
		WHERE repo = $1 AND status = 'active'
		ORDER BY created_at ASC, claim_id ASC
	`, repo)
	if err != nil {
		return nil, fmt.Errorf("list active claims for %q: %w", repo, err)
	}
	defer rows.Close()

	var claims []durable.TaskClaim
	for rows.Next() {
		c, scanErr := scanFactoryClaim(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan active claim for %q: %w", repo, scanErr)
		}
		claims = append(claims, c)
	}
	return claims, rows.Err()
}

// ListBlockedTasksByBlocker returns blocked tasks referencing blockerRef.
func (b *PostgresBackend) ListBlockedTasksByBlocker(ctx context.Context, blockerRef string) ([]durable.Task, error) {
	return b.tasks.ListBlockedTasksByBlocker(ctx, blockerRef)
}

// HasBlockedTasks reports whether any tasks in repo are currently blocked.
func (b *PostgresBackend) HasBlockedTasks(ctx context.Context, repo string) (bool, error) {
	if b.pool == nil {
		return false, nil
	}
	var exists bool
	err := b.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM factory.tasks WHERE repo = $1 AND status = 'blocked')
	`, repo).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check blocked tasks for %q: %w", repo, err)
	}
	return exists, nil
}

// ListQueuedTasks returns tasks in repo awaiting dispatch in FIFO order.
func (b *PostgresBackend) ListQueuedTasks(ctx context.Context, repo string) ([]durable.Task, error) {
	return b.queryTasks(ctx, `
		SELECT `+pgTaskSelectCols+`
		FROM factory.tasks
		WHERE repo = $1 AND status = 'queued'
		ORDER BY created_at ASC, task_id ASC
	`, repo)
}

// ListTrackedTasksWithPR returns tasks in repo that have an associated open/active PR.
func (b *PostgresBackend) ListTrackedTasksWithPR(ctx context.Context, repo string) ([]durable.Task, error) {
	return b.queryTasks(ctx, `
		SELECT `+pgTaskSelectCols+`
		FROM factory.tasks
		WHERE repo = $1 AND pr_number IS NOT NULL
			AND status IN ('ready_for_review', 'needs_attention', 'ci_fix', 'rebasing', 'revising')
		ORDER BY updated_at DESC, task_id ASC
	`, repo)
}

func (b *PostgresBackend) queryTasks(ctx context.Context, query string, args ...any) ([]durable.Task, error) {
	if b.pool == nil {
		return nil, nil
	}
	rows, err := b.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query factory.tasks: %w", err)
	}
	defer rows.Close()

	var tasks []durable.Task
	for rows.Next() {
		t, scanErr := scanFactoryTask(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan factory.tasks: %w", scanErr)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// RecordRunStart inserts a run record into factory.runs.
func (b *PostgresBackend) RecordRunStart(ctx context.Context, params durable.RunStartParams) (durable.RunRecord, error) {
	return b.tasks.RecordRunStart(ctx, params)
}

// RecordRunFinish finalizes a run record in factory.runs.
func (b *PostgresBackend) RecordRunFinish(ctx context.Context, runID, status string, costUSD float64) (durable.RunRecord, error) {
	return b.tasks.RecordRunFinish(ctx, runID, status, costUSD)
}

// ReadMetricsStats reads aggregated task, claim, and run spend counts from factory.*.
func (b *PostgresBackend) ReadMetricsStats(ctx context.Context) (MetricsStoreStats, error) {
	if b.pool == nil {
		return MetricsStoreStats{}, nil
	}
	var stats MetricsStoreStats
	err := b.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM factory.task_claims WHERE status = 'active'),
			(SELECT COUNT(*) FROM factory.tasks WHERE status = 'queued'),
			(SELECT COUNT(*) FROM factory.tasks WHERE status = 'blocked'),
			(SELECT COUNT(*) FROM factory.tasks WHERE status = 'completed'),
			(SELECT COALESCE(SUM(cost_usd), 0)::double precision FROM factory.runs)
	`).Scan(&stats.ActiveRuns, &stats.QueuedTasks, &stats.BlockedTasks, &stats.MergedPRs, &stats.TotalSpendUSD)
	if err != nil {
		return MetricsStoreStats{}, fmt.Errorf("read factory metrics stats: %w", err)
	}
	return stats, nil
}

// BeginStep records (runID, stepName) as running in factory.run_steps.
func (b *PostgresBackend) BeginStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error) {
	return b.steps.BeginStep(ctx, runID, stepName)
}

// CompleteStep checkpoints (runID, stepName) as completed in factory.run_steps.
func (b *PostgresBackend) CompleteStep(ctx context.Context, runID, stepName string, output any) (durable.StepRecord, error) {
	return b.steps.CompleteStep(ctx, runID, stepName, output)
}

// FailStep marks (runID, stepName) as failed in factory.run_steps.
func (b *PostgresBackend) FailStep(ctx context.Context, runID, stepName, errMsg string) (durable.StepRecord, error) {
	return b.steps.FailStep(ctx, runID, stepName, errMsg)
}

// GetStep retrieves a step checkpoint from factory.run_steps.
func (b *PostgresBackend) GetStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error) {
	return b.steps.GetStep(ctx, runID, stepName)
}

// ExecuteEpisode executes the re-entrant 4-step durable episode loop using durable.ExecuteAgentEpisode.
func (b *PostgresBackend) ExecuteEpisode(ctx context.Context, driver durable.AgentEpisodeDriver, req durable.EpisodeRequest) (durable.EpisodeArtifactResult, error) {
	return durable.ExecuteAgentEpisode(ctx, b.steps, driver, req)
}

// AcquireDualSlot acquires both global and per-repo container slot leases.
func (b *PostgresBackend) AcquireDualSlot(ctx context.Context, req durable.SlotAcquireRequest) (durable.SlotLease, error) {
	return b.slots.AcquireDualSlot(ctx, req)
}

// RenewLease extends expires_at for runID's active slot leases.
func (b *PostgresBackend) RenewLease(ctx context.Context, runID string, ttl time.Duration) error {
	return b.slots.RenewLease(ctx, runID, ttl)
}

// ReleaseRunLeases releases all slot leases owned by runID.
func (b *PostgresBackend) ReleaseRunLeases(ctx context.Context, runID string) error {
	return b.slots.ReleaseRunLeases(ctx, runID)
}

// EnqueueEpisode inserts an EpisodeJobArgs onto the canonical River lane queue.
func (b *PostgresBackend) EnqueueEpisode(ctx context.Context, lane config.Lane, args EpisodeJobArgs, opts *river.InsertOpts) (int64, error) {
	q, err := durable.QueueForLane(lane)
	if err != nil {
		return 0, err
	}
	var copied river.InsertOpts
	if opts != nil {
		copied = *opts
	}
	copied.Queue = q
	res, err := b.host.Insert(ctx, args, &copied)
	if err != nil {
		return 0, err
	}
	return res.Job.ID, nil
}

const pgTaskSelectCols = `task_id, repo, issue_number, status, pending_lane, origin_lane, claim_epoch,
	blocked_by_issues, pr_number, pr_node_id, branch_name, base_branch,
	last_pushed_sha, pending_push_sha, initial_ready_sha, initial_diff_lines,
	active_run_id, issue_snapshot_hash, synthesized_spec_json, triage_approved_snapshot_hash,
	pending_revise, needs_retarget_rebase, last_event_at,
	tier0_retries, review_rounds, ci_fix_retries, rebase_retries, revise_rounds,
	created_at, updated_at`

func scanFactoryTask(row pgx.Row) (durable.Task, error) {
	var t durable.Task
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
		return durable.Task{}, err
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

func scanFactoryClaim(row pgx.Row) (durable.TaskClaim, error) {
	var c durable.TaskClaim
	var statusStr string
	err := row.Scan(
		&c.ClaimID, &c.Repo, &c.IssueNumber, &c.ClaimEpoch, &statusStr,
		&c.OwningPaths, &c.RiverJobID, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return durable.TaskClaim{}, err
	}
	c.Status = durable.ClaimStatus(statusStr)
	if c.OwningPaths == nil {
		c.OwningPaths = []string{}
	}
	return c, nil
}

// MemoryBackendConfig configures an in-memory Backend for dry_run and fast CI tests.
type MemoryBackendConfig struct {
	MaxActiveContainers int
	PerRepoMaxActive    int
	SyncDispatch        bool
	Clock               core.Clock
	IDGen               core.IDGen
}

// MemoryBackend is a concurrency-safe in-memory Backend implementation.
type MemoryBackend struct {
	clock        core.Clock
	idGen        core.IDGen
	syncDispatch bool
	slots        *memorySlotTracker

	mu       sync.Mutex
	nextJob  atomic.Int64
	tasks    map[string]durable.Task
	byIssue  map[string]string
	claims   map[string]durable.TaskClaim
	steps    map[string]durable.StepRecord
	runs     map[string]durable.RunRecord
	handler  func(context.Context, EpisodeJobArgs) error
	wg       sync.WaitGroup
	draining bool
	baseCtx  context.Context
	cancel   context.CancelFunc
}

// NewMemoryBackend constructs an in-memory Backend.
func NewMemoryBackend(cfg MemoryBackendConfig) *MemoryBackend {
	clk := cfg.Clock
	if clk == nil {
		clk = wallClock{}
	}
	idGen := cfg.IDGen
	if idGen == nil {
		idGen = randomIDGen{prefix: "mem"}
	}
	maxGlobal := cfg.MaxActiveContainers
	if maxGlobal <= 0 {
		maxGlobal = 2
	}
	perRepo := cfg.PerRepoMaxActive
	if perRepo <= 0 {
		perRepo = 1
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	return &MemoryBackend{
		clock:        clk,
		idGen:        idGen,
		syncDispatch: cfg.SyncDispatch,
		slots:        newMemorySlotTracker(maxGlobal, perRepo, clk),
		tasks:        make(map[string]durable.Task),
		byIssue:      make(map[string]string),
		claims:       make(map[string]durable.TaskClaim),
		steps:        make(map[string]durable.StepRecord),
		runs:         make(map[string]durable.RunRecord),
		baseCtx:      baseCtx,
		cancel:       cancel,
	}
}

func (m *MemoryBackend) setEpisodeHandler(fn func(context.Context, EpisodeJobArgs) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handler = fn
}

// WaitDrained waits for all asynchronous in-flight episodes to finish or ctx to expire.
func (m *MemoryBackend) WaitDrained(ctx context.Context) error {
	m.mu.Lock()
	m.draining = true
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		m.cancel()
		return ctx.Err()
	}
}

// UpsertTask inserts or updates a task record in memory.
func (m *MemoryBackend) UpsertTask(ctx context.Context, task durable.Task) (durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return durable.Task{}, err
	}
	if err := validateMemTaskDefaults(&task); err != nil {
		return durable.Task{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now().UTC()
	stored := cloneTask(task)
	if existing, ok := m.tasks[stored.TaskID]; ok {
		stored.CreatedAt = existing.CreatedAt
	} else if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	stored.UpdatedAt = now
	m.tasks[stored.TaskID] = stored
	m.byIssue[issueKey(stored.Repo, stored.IssueNumber)] = stored.TaskID
	return cloneTask(stored), nil
}

// GetTask fetches a task by primary key task_id.
func (m *MemoryBackend) GetTask(ctx context.Context, taskID string) (durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return durable.Task{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[taskID]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	return cloneTask(t), nil
}

// GetTaskByIssue fetches a task by (repo, issue_number).
func (m *MemoryBackend) GetTaskByIssue(ctx context.Context, repo string, issueNumber int64) (durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return durable.Task{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byIssue[issueKey(repo, issueNumber)]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	t, ok := m.tasks[id]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	return cloneTask(t), nil
}

// GetTaskByPR fetches a tracked task matching (repo, pr_number).
func (m *MemoryBackend) GetTaskByPR(ctx context.Context, repo string, prNumber int64) (durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return durable.Task{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tasks {
		if strings.EqualFold(t.Repo, repo) && t.PRNumber != nil && *t.PRNumber == prNumber {
			return cloneTask(t), nil
		}
	}
	return durable.Task{}, durable.ErrTaskNotFound
}

// TransitionTaskCAS atomically updates a task when claim_epoch matches expectedEpoch.
func (m *MemoryBackend) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return durable.Task{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transitionTaskCASLocked(taskID, expectedEpoch, update)
}

func (m *MemoryBackend) transitionTaskCASLocked(taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	t, ok := m.tasks[taskID]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	if t.ClaimEpoch != expectedEpoch {
		actual := t.ClaimEpoch
		return durable.Task{}, &durable.ClaimEpochMismatchError{
			TaskID:        taskID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	applyTaskUpdate(&t, update)
	t.UpdatedAt = m.clock.Now().UTC()
	m.tasks[taskID] = t
	m.byIssue[issueKey(t.Repo, t.IssueNumber)] = t.TaskID
	return cloneTask(t), nil
}

// ClaimAndEnqueue atomically verifies owning_paths disjointness, persists the task,
// creates the active claim, and dispatches the episode job.
func (m *MemoryBackend) ClaimAndEnqueue(ctx context.Context, req durable.ClaimAndEnqueueRequest) (durable.ClaimAndEnqueueResult, error) {
	if err := ctx.Err(); err != nil {
		return durable.ClaimAndEnqueueResult{}, err
	}
	if strings.TrimSpace(req.ClaimID) == "" || req.JobArgs == nil {
		return durable.ClaimAndEnqueueResult{}, errors.New("claim_id and job_args are required")
	}
	if err := validateMemTaskDefaults(&req.Task); err != nil {
		return durable.ClaimAndEnqueueResult{}, err
	}

	m.mu.Lock()
	if err := m.checkClaimConflictsLocked(req); err != nil {
		m.mu.Unlock()
		return durable.ClaimAndEnqueueResult{}, err
	}
	persisted, err := m.applyClaimTaskLocked(req)
	if err != nil {
		m.mu.Unlock()
		return durable.ClaimAndEnqueueResult{}, err
	}

	jobID := m.nextJob.Add(1)
	now := m.clock.Now().UTC()
	claim := durable.TaskClaim{
		ClaimID:     req.ClaimID,
		Repo:        persisted.Repo,
		IssueNumber: persisted.IssueNumber,
		ClaimEpoch:  persisted.ClaimEpoch,
		Status:      durable.ClaimStatusActive,
		OwningPaths: slices.Clone(req.OwningPaths),
		RiverJobID:  jobID,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if claim.OwningPaths == nil {
		claim.OwningPaths = []string{}
	}
	m.claims[claim.ClaimID] = claim
	handler := m.handler
	draining := m.draining
	m.mu.Unlock()

	if epArgs, ok := req.JobArgs.(EpisodeJobArgs); ok && handler != nil && !draining {
		if err := m.dispatchEpisode(ctx, handler, epArgs); err != nil {
			return durable.ClaimAndEnqueueResult{}, err
		}
	}
	return durable.ClaimAndEnqueueResult{
		Task:       persisted,
		Claim:      cloneClaim(claim),
		RiverJobID: jobID,
	}, nil
}

func (m *MemoryBackend) checkClaimConflictsLocked(req durable.ClaimAndEnqueueRequest) error {
	for _, c := range m.claims {
		if c.Status != durable.ClaimStatusActive || !strings.EqualFold(c.Repo, req.Task.Repo) {
			continue
		}
		if c.IssueNumber == req.Task.IssueNumber {
			return fmt.Errorf("%w: %s#%d", ErrClaimAlreadyActive, req.Task.Repo, req.Task.IssueNumber)
		}
		if overlaps, pairs := workflow.OwningPathsOverlap(req.OwningPaths, c.OwningPaths); overlaps {
			return &durable.OwningPathsConflictError{
				Repo:               req.Task.Repo,
				ConflictingClaimID: c.ClaimID,
				Overlaps:           pairs,
			}
		}
	}
	return nil
}

func (m *MemoryBackend) applyClaimTaskLocked(req durable.ClaimAndEnqueueRequest) (durable.Task, error) {
	if req.ExpectedEpoch == nil {
		now := m.clock.Now().UTC()
		stored := cloneTask(req.Task)
		if existing, ok := m.tasks[stored.TaskID]; ok {
			stored.CreatedAt = existing.CreatedAt
		} else if stored.CreatedAt.IsZero() {
			stored.CreatedAt = now
		}
		stored.UpdatedAt = now
		m.tasks[stored.TaskID] = stored
		m.byIssue[issueKey(stored.Repo, stored.IssueNumber)] = stored.TaskID
		return cloneTask(stored), nil
	}
	var upd durable.TaskUpdate
	if req.TaskUpdate != nil {
		upd = *req.TaskUpdate
	} else {
		nextEpoch := req.Task.ClaimEpoch
		upd = durable.TaskUpdate{
			Status:         &req.Task.Status,
			PendingLane:    &req.Task.PendingLane,
			OriginLane:     &req.Task.OriginLane,
			NextClaimEpoch: &nextEpoch,
			ActiveRunID:    req.Task.ActiveRunID,
			BranchName:     req.Task.BranchName,
			BaseBranch:     req.Task.BaseBranch,
		}
	}
	return m.transitionTaskCASLocked(req.Task.TaskID, *req.ExpectedEpoch, upd)
}

func (m *MemoryBackend) dispatchEpisode(ctx context.Context, handler func(context.Context, EpisodeJobArgs) error, args EpisodeJobArgs) error {
	if m.syncDispatch {
		return handler(ctx, args)
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		_ = handler(m.baseCtx, args)
	}()
	return nil
}

// CompleteClaimCAS transitions an active claim to completed if claim_epoch matches.
func (m *MemoryBackend) CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return m.transitionClaimCAS(ctx, claimID, expectedEpoch, durable.ClaimStatusCompleted)
}

// CancelClaimCAS transitions an active claim to cancelled if claim_epoch matches.
func (m *MemoryBackend) CancelClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return m.transitionClaimCAS(ctx, claimID, expectedEpoch, durable.ClaimStatusCancelled)
}

// FailClaimCAS transitions an active claim to failed if claim_epoch matches.
func (m *MemoryBackend) FailClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	return m.transitionClaimCAS(ctx, claimID, expectedEpoch, durable.ClaimStatusFailed)
}

func (m *MemoryBackend) transitionClaimCAS(ctx context.Context, claimID string, expectedEpoch int64, target durable.ClaimStatus) (durable.TaskClaim, error) {
	if err := ctx.Err(); err != nil {
		return durable.TaskClaim{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.claims[claimID]
	if !ok {
		return durable.TaskClaim{}, durable.ErrClaimNotFound
	}
	if c.ClaimEpoch != expectedEpoch {
		actual := c.ClaimEpoch
		return durable.TaskClaim{}, &durable.ClaimEpochMismatchError{
			ClaimID:       claimID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	if c.Status != durable.ClaimStatusActive {
		return durable.TaskClaim{}, fmt.Errorf("%w: claim %q has status %q", durable.ErrClaimNotActive, claimID, c.Status)
	}
	c.Status = target
	c.UpdatedAt = m.clock.Now().UTC()
	m.claims[claimID] = c
	return cloneClaim(c), nil
}

// GetClaim fetches a task claim by claim_id.
func (m *MemoryBackend) GetClaim(ctx context.Context, claimID string) (durable.TaskClaim, error) {
	if err := ctx.Err(); err != nil {
		return durable.TaskClaim{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.claims[claimID]
	if !ok {
		return durable.TaskClaim{}, durable.ErrClaimNotFound
	}
	return cloneClaim(c), nil
}

// ListActiveClaims returns all active claims in repo.
func (m *MemoryBackend) ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []durable.TaskClaim
	for _, c := range m.claims {
		if c.Status == durable.ClaimStatusActive && strings.EqualFold(c.Repo, repo) {
			out = append(out, cloneClaim(c))
		}
	}
	return out, nil
}

// ListBlockedTasksByBlocker returns blocked tasks containing blockerRef.
func (m *MemoryBackend) ListBlockedTasksByBlocker(ctx context.Context, blockerRef string) ([]durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []durable.Task
	for _, t := range m.tasks {
		if t.Status != workflow.StateBlocked {
			continue
		}
		for _, ref := range t.BlockedByIssues {
			if strings.EqualFold(ref, blockerRef) {
				out = append(out, cloneTask(t))
				break
			}
		}
	}
	return out, nil
}

// HasBlockedTasks reports whether any tasks in repo are blocked.
func (m *MemoryBackend) HasBlockedTasks(ctx context.Context, repo string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tasks {
		if strings.EqualFold(t.Repo, repo) && t.Status == workflow.StateBlocked {
			return true, nil
		}
	}
	return false, nil
}

// ListQueuedTasks returns queued tasks in repo sorted by creation order.
func (m *MemoryBackend) ListQueuedTasks(ctx context.Context, repo string) ([]durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []durable.Task
	for _, t := range m.tasks {
		if strings.EqualFold(t.Repo, repo) && t.Status == workflow.StateQueued {
			out = append(out, cloneTask(t))
		}
	}
	slices.SortFunc(out, func(a, b durable.Task) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return strings.Compare(a.TaskID, b.TaskID)
	})
	return out, nil
}

// ListTrackedTasksWithPR returns tracked tasks with active PRs in repo.
func (m *MemoryBackend) ListTrackedTasksWithPR(ctx context.Context, repo string) ([]durable.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []durable.Task
	for _, t := range m.tasks {
		if strings.EqualFold(t.Repo, repo) && t.PRNumber != nil && isTrackedPRState(t.Status) {
			out = append(out, cloneTask(t))
		}
	}
	return out, nil
}

func isTrackedPRState(st workflow.State) bool {
	switch st {
	case workflow.StateReadyForReview, workflow.StateNeedsAttention,
		workflow.StateCIFix, workflow.StateRebasing, workflow.StateRevising:
		return true
	case workflow.StateAwaitingReady, workflow.StateBlocked, workflow.StateQueued,
		workflow.StateNeedsHumanInput, workflow.StateFailed, workflow.StateCancelled,
		workflow.StateCompleted, workflow.StatePreWriteTriage, workflow.StateWriting,
		workflow.StateTier0Gate, workflow.StateReviewing, workflow.StateSendBack,
		workflow.StateCancelling:
		return false
	default:
		return false
	}
}

// RecordRunStart records a run start in memory.
func (m *MemoryBackend) RecordRunStart(ctx context.Context, params durable.RunStartParams) (durable.RunRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.RunRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	status := strings.TrimSpace(params.Status)
	if status == "" {
		status = "running"
	}
	rec := durable.RunRecord{
		RunID:     params.RunID,
		TaskID:    params.TaskID,
		Lane:      params.Lane,
		Adapter:   params.Adapter,
		Model:     params.Model,
		Status:    status,
		StartedAt: m.clock.Now().UTC(),
	}
	m.runs[params.RunID] = rec
	return rec, nil
}

// RecordRunFinish records a run completion in memory.
func (m *MemoryBackend) RecordRunFinish(ctx context.Context, runID, status string, costUSD float64) (durable.RunRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.RunRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.runs[runID]
	if !ok {
		return durable.RunRecord{}, durable.ErrRunNotFound
	}
	ended := m.clock.Now().UTC()
	rec.Status = status
	rec.CostUSD = costUSD
	rec.EndedAt = &ended
	m.runs[runID] = rec
	return rec, nil
}

// ReadMetricsStats aggregates task, claim, and run statistics from memory.
func (m *MemoryBackend) ReadMetricsStats(ctx context.Context) (MetricsStoreStats, error) {
	if err := ctx.Err(); err != nil {
		return MetricsStoreStats{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var stats MetricsStoreStats
	for _, c := range m.claims {
		if c.Status == durable.ClaimStatusActive {
			stats.ActiveRuns++
		}
	}
	for _, t := range m.tasks {
		switch t.Status {
		case workflow.StateQueued:
			stats.QueuedTasks++
		case workflow.StateBlocked:
			stats.BlockedTasks++
		case workflow.StateCompleted:
			stats.MergedPRs++
		case workflow.StateAwaitingReady, workflow.StateNeedsHumanInput, workflow.StateReadyForReview,
			workflow.StateFailed, workflow.StateCancelled, workflow.StateNeedsAttention,
			workflow.StatePreWriteTriage, workflow.StateWriting, workflow.StateTier0Gate,
			workflow.StateReviewing, workflow.StateSendBack, workflow.StateRevising,
			workflow.StateCIFix, workflow.StateRebasing, workflow.StateCancelling:
		}
	}
	for _, r := range m.runs {
		stats.TotalSpendUSD += r.CostUSD
	}
	return stats, nil
}

// BeginStep records a running step checkpoint in memory.
func (m *MemoryBackend) BeginStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.StepRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := durable.StepRecord{
		RunID:     runID,
		StepName:  stepName,
		Status:    durable.StepStatusRunning,
		UpdatedAt: m.clock.Now().UTC(),
	}
	m.steps[stepKey(runID, stepName)] = rec
	return rec, nil
}

// CompleteStep records a completed step checkpoint with JSON output in memory.
func (m *MemoryBackend) CompleteStep(ctx context.Context, runID, stepName string, output any) (durable.StepRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.StepRecord{}, err
	}
	raw, err := encodeStepOutput(output)
	if err != nil {
		return durable.StepRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := durable.StepRecord{
		RunID:      runID,
		StepName:   stepName,
		Status:     durable.StepStatusCompleted,
		OutputJSON: raw,
		UpdatedAt:  m.clock.Now().UTC(),
	}
	m.steps[stepKey(runID, stepName)] = rec
	return rec, nil
}

// FailStep records a failed step checkpoint in memory.
func (m *MemoryBackend) FailStep(ctx context.Context, runID, stepName, errMsg string) (durable.StepRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.StepRecord{}, err
	}
	payload, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: errMsg})
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := durable.StepRecord{
		RunID:      runID,
		StepName:   stepName,
		Status:     durable.StepStatusFailed,
		OutputJSON: payload,
		UpdatedAt:  m.clock.Now().UTC(),
	}
	m.steps[stepKey(runID, stepName)] = rec
	return rec, nil
}

// GetStep retrieves an in-memory step checkpoint.
func (m *MemoryBackend) GetStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error) {
	if err := ctx.Err(); err != nil {
		return durable.StepRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.steps[stepKey(runID, stepName)]
	if !ok {
		return durable.StepRecord{}, durable.ErrStepNotFound
	}
	return rec, nil
}

// ExecuteEpisode executes the re-entrant 4-step episode protocol against MemoryBackend.
func (m *MemoryBackend) ExecuteEpisode(ctx context.Context, driver durable.AgentEpisodeDriver, req durable.EpisodeRequest) (durable.EpisodeArtifactResult, error) {
	if driver == nil {
		return durable.EpisodeArtifactResult{}, errors.New("agent episode driver must not be nil")
	}
	ws, err := runMemoryStep(ctx, m, req.RunID, durable.StepPrepareWorkspace, func() (durable.WorkspaceHandle, error) {
		return driver.PrepareWorkspace(ctx, req)
	})
	if err != nil {
		return durable.EpisodeArtifactResult{}, err
	}
	comp, err := runMemoryExecPhase(ctx, m, driver, req, ws)
	if err != nil {
		return durable.EpisodeArtifactResult{}, err
	}
	return runMemoryStep(ctx, m, req.RunID, durable.StepCollectBundleAndArchive, func() (durable.EpisodeArtifactResult, error) {
		return driver.CollectBundleAndArchive(ctx, req, ws, comp)
	})
}

func runMemoryExecPhase(
	ctx context.Context,
	store StepStore,
	driver durable.AgentEpisodeDriver,
	req durable.EpisodeRequest,
	ws durable.WorkspaceHandle,
) (durable.AgentCompletionResult, error) {
	if driver.SupportsReattach() {
		launch, err := runMemoryStep(ctx, store, req.RunID, durable.StepLaunchAgent, func() (durable.AgentLaunchHandle, error) {
			return driver.LaunchAgent(ctx, req, ws)
		})
		if err != nil {
			return durable.AgentCompletionResult{}, err
		}
		return runMemoryStep(ctx, store, req.RunID, durable.StepAwaitCompletion, func() (durable.AgentCompletionResult, error) {
			return driver.AwaitCompletion(ctx, req, ws, launch)
		})
	}
	return runMemoryStep(ctx, store, req.RunID, durable.StepLaunchAndAwait, func() (durable.AgentCompletionResult, error) {
		launch, err := driver.LaunchAgent(ctx, req, ws)
		if err != nil {
			return durable.AgentCompletionResult{}, err
		}
		return driver.AwaitCompletion(ctx, req, ws, launch)
	})
}

func runMemoryStep[T any](
	ctx context.Context,
	store StepStore,
	runID, stepName string,
	fn func() (T, error),
) (T, error) {
	var zero T
	rec, err := store.GetStep(ctx, runID, stepName)
	if err == nil && rec.Status == durable.StepStatusCompleted {
		if len(rec.OutputJSON) == 0 {
			return zero, nil
		}
		var out T
		if uErr := json.Unmarshal(rec.OutputJSON, &out); uErr != nil {
			return zero, uErr
		}
		return out, nil
	}
	if _, bErr := store.BeginStep(ctx, runID, stepName); bErr != nil {
		return zero, bErr
	}
	out, execErr := fn()
	if execErr != nil {
		_, _ = store.FailStep(ctx, runID, stepName, execErr.Error())
		return zero, execErr
	}
	if _, cErr := store.CompleteStep(ctx, runID, stepName, out); cErr != nil {
		return zero, cErr
	}
	return out, nil
}

// AcquireDualSlot acquires an in-memory dual container+repo slot lease.
func (m *MemoryBackend) AcquireDualSlot(ctx context.Context, req durable.SlotAcquireRequest) (durable.SlotLease, error) {
	return m.slots.AcquireDualSlot(ctx, req)
}

// RenewLease renews the TTL for an active in-memory slot lease.
func (m *MemoryBackend) RenewLease(ctx context.Context, runID string, ttl time.Duration) error {
	return m.slots.RenewLease(ctx, runID, ttl)
}

// ReleaseRunLeases releases in-memory slot leases for runID.
func (m *MemoryBackend) ReleaseRunLeases(ctx context.Context, runID string) error {
	return m.slots.ReleaseRunLeases(ctx, runID)
}

// EnqueueEpisode dispatches EpisodeJobArgs onto the in-memory worker handler.
func (m *MemoryBackend) EnqueueEpisode(ctx context.Context, _ config.Lane, args EpisodeJobArgs, _ *river.InsertOpts) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.mu.Lock()
	handler := m.handler
	draining := m.draining
	m.mu.Unlock()

	jobID := m.nextJob.Add(1)
	if handler != nil && !draining {
		if err := m.dispatchEpisode(ctx, handler, args); err != nil {
			return jobID, err
		}
	}
	return jobID, nil
}

type memorySlotTracker struct {
	maxGlobal int
	perRepo   int
	clock     core.Clock

	mu     sync.Mutex
	leases map[string]durable.SlotLease
	wakeCh chan struct{}
}

func newMemorySlotTracker(maxGlobal, perRepo int, clk core.Clock) *memorySlotTracker {
	return &memorySlotTracker{
		maxGlobal: maxGlobal,
		perRepo:   perRepo,
		clock:     clk,
		leases:    make(map[string]durable.SlotLease),
		wakeCh:    make(chan struct{}),
	}
}

func (s *memorySlotTracker) AcquireDualSlot(ctx context.Context, req durable.SlotAcquireRequest) (durable.SlotLease, error) {
	if err := ctx.Err(); err != nil {
		return durable.SlotLease{}, err
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = durable.DefaultSlotLeaseTTL
	}
	for {
		s.mu.Lock()
		if lease, ok := s.tryAcquireLocked(req, ttl); ok {
			s.mu.Unlock()
			return lease, nil
		}
		wake := s.wakeCh
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return durable.SlotLease{}, ctx.Err()
		case <-wake:
		}
	}
}

func (s *memorySlotTracker) tryAcquireLocked(req durable.SlotAcquireRequest, ttl time.Duration) (durable.SlotLease, bool) {
	now := s.clock.Now().UTC()
	for id, l := range s.leases {
		if !l.ExpiresAt.After(now) {
			delete(s.leases, id)
		}
	}
	if existing, ok := s.leases[req.RunID]; ok {
		existing.ExpiresAt = now.Add(ttl)
		s.leases[req.RunID] = existing
		return existing, true
	}
	maxG := s.maxGlobal
	if req.MaxActiveContainers > 0 {
		maxG = req.MaxActiveContainers
	}
	maxR := s.perRepo
	if req.PerRepoMaxActive > 0 {
		maxR = req.PerRepoMaxActive
	}
	repoCount := 0
	for _, l := range s.leases {
		if strings.EqualFold(l.Repo, req.Repo) {
			repoCount++
		}
	}
	if len(s.leases) >= maxG || repoCount >= maxR {
		return durable.SlotLease{}, false
	}
	lease := durable.SlotLease{
		RunID:            req.RunID,
		Repo:             req.Repo,
		ContainerSlotKey: fmt.Sprintf("container:%d", len(s.leases)),
		RepoSlotKey:      fmt.Sprintf("repo:%s:%d", req.Repo, repoCount),
		DaemonBootID:     "memory",
		AcquiredAt:       now,
		ExpiresAt:        now.Add(ttl),
	}
	s.leases[req.RunID] = lease
	return lease, true
}

func (s *memorySlotTracker) RenewLease(_ context.Context, runID string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[runID]
	if !ok {
		return durable.ErrLeaseNotFound
	}
	if ttl <= 0 {
		ttl = durable.DefaultSlotLeaseTTL
	}
	l.ExpiresAt = s.clock.Now().UTC().Add(ttl)
	s.leases[runID] = l
	return nil
}

func (s *memorySlotTracker) ReleaseRunLeases(_ context.Context, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.leases[runID]; ok {
		delete(s.leases, runID)
		close(s.wakeCh)
		s.wakeCh = make(chan struct{})
	}
	return nil
}

func issueKey(repo string, issueNumber int64) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(strings.TrimSpace(repo)), issueNumber)
}

func stepKey(runID, stepName string) string {
	return runID + "\x00" + stepName
}

func encodeStepOutput(output any) (json.RawMessage, error) {
	if output == nil {
		return nil, nil
	}
	if raw, ok := output.(json.RawMessage); ok {
		return slices.Clone(raw), nil
	}
	return json.Marshal(output)
}

func validateMemTaskDefaults(task *durable.Task) error {
	if strings.TrimSpace(task.TaskID) == "" || strings.TrimSpace(task.Repo) == "" || task.IssueNumber <= 0 {
		return errors.New("task_id, repo, and positive issue_number are required")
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

func applyTaskUpdate(t *durable.Task, u durable.TaskUpdate) {
	applyTaskStateUpdate(t, u)
	applyTaskGitUpdate(t, u)
	applyTaskMetaUpdate(t, u)
	applyTaskCounterUpdate(t, u)
}

func applyTaskStateUpdate(t *durable.Task, u durable.TaskUpdate) {
	if u.Status != nil {
		t.Status = *u.Status
	}
	if u.PendingLane != nil {
		t.PendingLane = *u.PendingLane
	}
	if u.OriginLane != nil {
		t.OriginLane = *u.OriginLane
	}
	if u.NextClaimEpoch != nil {
		t.ClaimEpoch = *u.NextClaimEpoch
	}
	if u.BlockedByIssues != nil {
		t.BlockedByIssues = slices.Clone(*u.BlockedByIssues)
	}
}

func applyTaskGitUpdate(t *durable.Task, u durable.TaskUpdate) {
	if u.PRNumber != nil {
		t.PRNumber = cloneInt64Ptr(u.PRNumber)
	}
	if u.PRNodeID != nil {
		t.PRNodeID = cloneStringPtr(u.PRNodeID)
	}
	if u.BranchName != nil {
		t.BranchName = cloneStringPtr(u.BranchName)
	}
	if u.BaseBranch != nil {
		t.BaseBranch = cloneStringPtr(u.BaseBranch)
	}
	if u.LastPushedSHA != nil {
		t.LastPushedSHA = cloneStringPtr(u.LastPushedSHA)
	}
	if u.ClearPendingPushSHA {
		t.PendingPushSHA = nil
	} else if u.PendingPushSHA != nil {
		t.PendingPushSHA = cloneStringPtr(u.PendingPushSHA)
	}
	if u.InitialReadySHA != nil {
		t.InitialReadySHA = cloneStringPtr(u.InitialReadySHA)
	}
	if u.InitialDiffLines != nil {
		v := *u.InitialDiffLines
		t.InitialDiffLines = &v
	}
}

func applyTaskMetaUpdate(t *durable.Task, u durable.TaskUpdate) {
	if u.ClearActiveRunID {
		t.ActiveRunID = nil
	} else if u.ActiveRunID != nil {
		t.ActiveRunID = cloneStringPtr(u.ActiveRunID)
	}
	if u.IssueSnapshotHash != nil {
		t.IssueSnapshotHash = cloneStringPtr(u.IssueSnapshotHash)
	}
	if len(u.SynthesizedSpecJSON) > 0 {
		t.SynthesizedSpecJSON = slices.Clone(u.SynthesizedSpecJSON)
	}
	if u.TriageApprovedSnapshotHash != nil {
		t.TriageApprovedSnapshotHash = cloneStringPtr(u.TriageApprovedSnapshotHash)
	}
	if u.PendingRevise != nil {
		t.PendingRevise = *u.PendingRevise
	}
	if u.NeedsRetargetRebase != nil {
		t.NeedsRetargetRebase = *u.NeedsRetargetRebase
	}
	if u.LastEventAt != nil {
		ts := *u.LastEventAt
		t.LastEventAt = &ts
	}
}

func applyTaskCounterUpdate(t *durable.Task, u durable.TaskUpdate) {
	if u.Tier0Retries != nil {
		t.Tier0Retries = *u.Tier0Retries
	}
	if u.ReviewRounds != nil {
		t.ReviewRounds = *u.ReviewRounds
	}
	if u.CIFixRetries != nil {
		t.CIFixRetries = *u.CIFixRetries
	}
	if u.RebaseRetries != nil {
		t.RebaseRetries = *u.RebaseRetries
	}
	if u.ReviseRounds != nil {
		t.ReviseRounds = *u.ReviseRounds
	}
}

func cloneTask(t durable.Task) durable.Task {
	out := t
	out.BlockedByIssues = slices.Clone(t.BlockedByIssues)
	out.PRNumber = cloneInt64Ptr(t.PRNumber)
	out.PRNodeID = cloneStringPtr(t.PRNodeID)
	out.BranchName = cloneStringPtr(t.BranchName)
	out.BaseBranch = cloneStringPtr(t.BaseBranch)
	out.LastPushedSHA = cloneStringPtr(t.LastPushedSHA)
	out.PendingPushSHA = cloneStringPtr(t.PendingPushSHA)
	out.InitialReadySHA = cloneStringPtr(t.InitialReadySHA)
	if t.InitialDiffLines != nil {
		v := *t.InitialDiffLines
		out.InitialDiffLines = &v
	}
	out.ActiveRunID = cloneStringPtr(t.ActiveRunID)
	out.IssueSnapshotHash = cloneStringPtr(t.IssueSnapshotHash)
	out.SynthesizedSpecJSON = slices.Clone(t.SynthesizedSpecJSON)
	out.TriageApprovedSnapshotHash = cloneStringPtr(t.TriageApprovedSnapshotHash)
	if t.LastEventAt != nil {
		ts := *t.LastEventAt
		out.LastEventAt = &ts
	}
	return out
}

func cloneClaim(c durable.TaskClaim) durable.TaskClaim {
	out := c
	out.OwningPaths = slices.Clone(c.OwningPaths)
	return out
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

type randomIDGen struct {
	prefix string
}

func (g randomIDGen) NextID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%s-%d", g.prefix, time.Now().UnixNano())
	}
	return g.prefix + "-" + hex.EncodeToString(buf[:])
}
