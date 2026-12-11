package archive

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const defaultRiverDeleteBatchSize = 1000

const (
	pruneFactoryRiverJobsSQL = `
DELETE FROM factory.river_job
WHERE id IN (
	SELECT id FROM factory.river_job
	WHERE state IN ('completed', 'cancelled', 'discarded')
	  AND COALESCE(finalized_at, created_at) < $1
	ORDER BY id ASC
	LIMIT $2
)`
	pruneReviewRiverJobsSQL = `
DELETE FROM review.river_job
WHERE id IN (
	SELECT id FROM review.river_job
	WHERE state IN ('completed', 'cancelled', 'discarded')
	  AND COALESCE(finalized_at, created_at) < $1
	ORDER BY id ASC
	LIMIT $2
)`
)

var (
	_ ActiveSessionChecker = (*PostgresSessionChecker)(nil)
	_ RiverJobPruner       = (*PostgresRiverJobPruner)(nil)
)

// TaskSessionScope identifies an active or human-wait task scope protected from
// session volume pruning.
type TaskSessionScope struct {
	TaskID      string
	Repo        string
	IssueNumber int64
	ClaimEpoch  int64
	ActiveRunID string
}

// ProtectedSessionSet enumerates identifiers and paths that must be skipped during
// sessions_ttl garbage collection.
type ProtectedSessionSet struct {
	RunIDs      map[string]struct{}
	TaskIDs     map[string]struct{}
	SessionDirs map[string]struct{}
	TaskScopes  []TaskSessionScope
}

// Contains reports whether a session directory (full path and entry basename)
// matches any protected run, task, active claim scope, or recorded session_dir.
func (s ProtectedSessionSet) Contains(fullPath, entryName string) bool {
	if _, ok := s.RunIDs[entryName]; ok {
		return true
	}
	if _, ok := s.TaskIDs[entryName]; ok {
		return true
	}
	if fullPath != "" {
		if _, ok := s.SessionDirs[filepath.Clean(fullPath)]; ok {
			return true
		}
	}
	if _, ok := s.SessionDirs[entryName]; ok {
		return true
	}
	return s.matchesAnyScope(entryName)
}

func (s ProtectedSessionSet) matchesAnyScope(entryName string) bool {
	if entryName == "" {
		return false
	}
	for _, scope := range s.TaskScopes {
		if matchesScope(scope, entryName) {
			return true
		}
	}
	return false
}

func matchesScope(scope TaskSessionScope, entryName string) bool {
	if scope.ActiveRunID != "" && strings.HasPrefix(scope.ActiveRunID, entryName+":") {
		return true
	}
	if scope.Repo == "" || scope.IssueNumber <= 0 {
		return false
	}
	repoVariants := []string{
		scope.Repo,
		strings.ReplaceAll(scope.Repo, "/", "_"),
		strings.ReplaceAll(scope.Repo, "/", "-"),
	}
	for _, repoName := range repoVariants {
		baseScope := fmt.Sprintf("%s#%d", repoName, scope.IssueNumber)
		if entryName == baseScope {
			return true
		}
		epochPrefix := fmt.Sprintf("%s:e%d", baseScope, scope.ClaimEpoch)
		if entryName == epochPrefix || strings.HasPrefix(entryName, epochPrefix+":") {
			return true
		}
	}
	return false
}

// ActiveSessionChecker queries protected sessions that must not be pruned while
// tasks have active claims/episodes or are waiting in needs_human_input.
type ActiveSessionChecker interface {
	ProtectedSessions(ctx context.Context) (ProtectedSessionSet, error)
}

// RiverJobPruner deletes finalized River jobs older than cutoff.
type RiverJobPruner interface {
	PruneRiverJobs(ctx context.Context, cutoff time.Time) (int64, error)
}

// SessionCheckerOption configures optional PostgresSessionChecker dependencies.
type SessionCheckerOption func(*PostgresSessionChecker)

// WithOpsPool attaches an optional ops_role pool so unexpired ops.slot_leases
// also protect matching session directories.
func WithOpsPool(opsPool *pgxpool.Pool) SessionCheckerOption {
	return func(c *PostgresSessionChecker) {
		c.opsPool = opsPool
	}
}

// PostgresSessionChecker inspects factory.tasks, factory.task_claims, factory.runs,
// factory.run_steps (via factory_role) and optionally ops.slot_leases (via ops_role)
// to prevent pruning sessions needed by active claims or needs_human_input tasks.
type PostgresSessionChecker struct {
	factoryPool *pgxpool.Pool
	opsPool     *pgxpool.Pool
}

// NewPostgresSessionChecker constructs a PostgresSessionChecker backed by factoryPool.
func NewPostgresSessionChecker(factoryPool *pgxpool.Pool, opts ...SessionCheckerOption) (*PostgresSessionChecker, error) {
	if factoryPool == nil {
		return nil, errors.New("factory pool must not be nil")
	}
	c := &PostgresSessionChecker{factoryPool: factoryPool}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// ProtectedSessions queries Postgres for all runs, tasks, claims, and session_dir
// checkpoints that must be exempted from sessions_ttl pruning.
func (c *PostgresSessionChecker) ProtectedSessions(ctx context.Context) (ProtectedSessionSet, error) {
	if c == nil || c.factoryPool == nil {
		return ProtectedSessionSet{}, errors.New("postgres session checker is not initialized")
	}
	if err := contextErr(ctx); err != nil {
		return ProtectedSessionSet{}, err
	}

	out := ProtectedSessionSet{
		RunIDs:      make(map[string]struct{}),
		TaskIDs:     make(map[string]struct{}),
		SessionDirs: make(map[string]struct{}),
	}

	if err := c.collectProtectedTasksAndRuns(ctx, &out); err != nil {
		return ProtectedSessionSet{}, err
	}
	if err := c.collectActiveClaims(ctx, &out); err != nil {
		return ProtectedSessionSet{}, err
	}
	if err := c.collectRunStepSessionDirs(ctx, &out); err != nil {
		return ProtectedSessionSet{}, err
	}
	if err := c.collectActiveSlotLeases(ctx, &out); err != nil {
		return ProtectedSessionSet{}, err
	}
	return out, nil
}

func (c *PostgresSessionChecker) collectProtectedTasksAndRuns(ctx context.Context, out *ProtectedSessionSet) error {
	activeStates := activeEpisodeStateNames()
	rows, err := c.factoryPool.Query(ctx, `
		SELECT
			t.task_id,
			t.repo,
			t.issue_number,
			t.claim_epoch,
			COALESCE(t.active_run_id, ''),
			COALESCE(r.run_id, '')
		FROM factory.tasks t
		LEFT JOIN factory.runs r ON r.task_id = t.task_id
		WHERE t.status = 'needs_human_input'
		   OR t.status = ANY($1::text[])
		   OR EXISTS (
			   SELECT 1
			   FROM factory.task_claims tc
			   WHERE tc.repo = t.repo
			     AND tc.issue_number = t.issue_number
			     AND tc.status = 'active'
		   )
	`, activeStates)
	if err != nil {
		return fmt.Errorf("query protected tasks for session GC: %w", err)
	}
	defer rows.Close()

	seenTasks := make(map[string]struct{})
	for rows.Next() {
		var taskID, repo, activeRunID, runID string
		var issueNum, claimEpoch int64
		if scanErr := rows.Scan(&taskID, &repo, &issueNum, &claimEpoch, &activeRunID, &runID); scanErr != nil {
			return fmt.Errorf("scan protected task row: %w", scanErr)
		}
		out.TaskIDs[taskID] = struct{}{}
		addNonEmpty(out.RunIDs, activeRunID)
		addNonEmpty(out.RunIDs, runID)
		if _, seen := seenTasks[taskID]; !seen {
			seenTasks[taskID] = struct{}{}
			out.TaskScopes = append(out.TaskScopes, TaskSessionScope{
				TaskID:      taskID,
				Repo:        repo,
				IssueNumber: issueNum,
				ClaimEpoch:  claimEpoch,
				ActiveRunID: activeRunID,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate protected task rows: %w", err)
	}
	return nil
}

func (c *PostgresSessionChecker) collectActiveClaims(ctx context.Context, out *ProtectedSessionSet) error {
	rows, err := c.factoryPool.Query(ctx, `
		SELECT repo, issue_number, claim_epoch
		FROM factory.task_claims
		WHERE status = 'active'
	`)
	if err != nil {
		return fmt.Errorf("query active claims for session GC: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var repo string
		var issueNum, claimEpoch int64
		if scanErr := rows.Scan(&repo, &issueNum, &claimEpoch); scanErr != nil {
			return fmt.Errorf("scan active claim row: %w", scanErr)
		}
		out.TaskScopes = append(out.TaskScopes, TaskSessionScope{
			Repo:        repo,
			IssueNumber: issueNum,
			ClaimEpoch:  claimEpoch,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate active claim rows: %w", err)
	}
	return nil
}

func (c *PostgresSessionChecker) collectRunStepSessionDirs(ctx context.Context, out *ProtectedSessionSet) error {
	runList := make([]string, 0, len(out.RunIDs))
	for runID := range out.RunIDs {
		runList = append(runList, runID)
	}

	var (
		rows pgx.Rows
		err  error
	)
	if len(runList) > 0 {
		rows, err = c.factoryPool.Query(ctx, `
			SELECT run_id, status, COALESCE(output_json->>'session_dir', '')
			FROM factory.run_steps
			WHERE status = 'running' OR run_id = ANY($1::text[])
		`, runList)
	} else {
		rows, err = c.factoryPool.Query(ctx, `
			SELECT run_id, status, COALESCE(output_json->>'session_dir', '')
			FROM factory.run_steps
			WHERE status = 'running'
		`)
	}
	if err != nil {
		return fmt.Errorf("query run_steps for session GC: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var runID, status, sessionDir string
		if scanErr := rows.Scan(&runID, &status, &sessionDir); scanErr != nil {
			return fmt.Errorf("scan run_step session row: %w", scanErr)
		}
		if status == string(durable.StepStatusRunning) {
			addNonEmpty(out.RunIDs, runID)
		}
		if trimmed := strings.TrimSpace(sessionDir); trimmed != "" {
			clean := filepath.Clean(trimmed)
			out.SessionDirs[clean] = struct{}{}
			if base := filepath.Base(clean); base != "" && base != "." && base != string(filepath.Separator) {
				out.SessionDirs[base] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate run_step session rows: %w", err)
	}
	return nil
}

func (c *PostgresSessionChecker) collectActiveSlotLeases(ctx context.Context, out *ProtectedSessionSet) error {
	if c.opsPool == nil {
		return nil
	}
	rows, err := c.opsPool.Query(ctx, `
		SELECT run_id
		FROM ops.slot_leases
		WHERE expires_at > now()
	`)
	if err != nil {
		return fmt.Errorf("query ops.slot_leases for session GC: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var runID string
		if scanErr := rows.Scan(&runID); scanErr != nil {
			return fmt.Errorf("scan active slot lease row: %w", scanErr)
		}
		addNonEmpty(out.RunIDs, runID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate active slot lease rows: %w", err)
	}
	return nil
}

func activeEpisodeStateNames() []string {
	var states []string
	for _, s := range workflow.AllStates {
		if workflow.IsActiveEpisode(s) {
			states = append(states, string(s))
		}
	}
	return states
}

func addNonEmpty(dst map[string]struct{}, val string) {
	if trimmed := strings.TrimSpace(val); trimmed != "" {
		dst[trimmed] = struct{}{}
	}
}

// PostgresRiverJobPruner deletes finalized River jobs (completed, cancelled,
// discarded) older than cutoff within a single River schema ("factory" or "review").
type PostgresRiverJobPruner struct {
	pool      *pgxpool.Pool
	schema    string
	batchSize int
}

// NewPostgresRiverJobPruner constructs a RiverJobPruner targeting schema ("factory" or "review").
func NewPostgresRiverJobPruner(pool *pgxpool.Pool, schema string) (*PostgresRiverJobPruner, error) {
	if pool == nil {
		return nil, errors.New("database pool must not be nil")
	}
	trimmed := strings.TrimSpace(schema)
	if trimmed == "" {
		trimmed = durable.SchemaFactory
	}
	if trimmed != durable.SchemaFactory && trimmed != durable.SchemaReview {
		return nil, fmt.Errorf("invalid River schema %q: must be factory or review", trimmed)
	}
	return &PostgresRiverJobPruner{
		pool:      pool,
		schema:    trimmed,
		batchSize: defaultRiverDeleteBatchSize,
	}, nil
}

// PruneRiverJobs deletes completed, cancelled, and discarded jobs in p.schema
// finalized before cutoff, returning the total number of deleted jobs.
func (p *PostgresRiverJobPruner) PruneRiverJobs(ctx context.Context, cutoff time.Time) (int64, error) {
	if p == nil || p.pool == nil {
		return 0, errors.New("postgres river job pruner is not initialized")
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}

	query, err := p.deleteSQL()
	if err != nil {
		return 0, err
	}

	var totalDeleted int64
	for {
		if err := contextErr(ctx); err != nil {
			return totalDeleted, err
		}
		tag, execErr := p.pool.Exec(ctx, query, cutoff.UTC(), p.batchSize)
		if execErr != nil {
			return totalDeleted, fmt.Errorf("prune %s.river_job: %w", p.schema, execErr)
		}
		affected := tag.RowsAffected()
		totalDeleted += affected
		if affected < int64(p.batchSize) {
			break
		}
	}
	return totalDeleted, nil
}

func (p *PostgresRiverJobPruner) deleteSQL() (string, error) {
	switch p.schema {
	case durable.SchemaFactory:
		return pruneFactoryRiverJobsSQL, nil
	case durable.SchemaReview:
		return pruneReviewRiverJobsSQL, nil
	default:
		return "", fmt.Errorf("unsupported River schema %q", p.schema)
	}
}
