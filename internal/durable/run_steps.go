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

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// ErrStepNotFound indicates no checkpoint exists in factory.run_steps for (run_id, step_name).
var ErrStepNotFound = errors.New("run step not found")

// StepStatus matches the factory.run_steps status constraint.
type StepStatus string

const (
	StepStatusRunning   StepStatus = "running"
	StepStatusCompleted StepStatus = "completed"
	StepStatusFailed    StepStatus = "failed"
)

// Canonical factory.run_steps checkpoint step names.
const (
	StepPrepareWorkspace        = "prepareWorkspace"
	StepLaunchAgent             = "launchAgent"
	StepAwaitCompletion         = "awaitCompletion"
	StepLaunchAndAwait          = "launchAndAwait"
	StepCollectBundleAndArchive = "collectBundleAndArchive"
)

// StepRecord mirrors a checkpoint row in factory.run_steps.
type StepRecord struct {
	RunID      string
	StepName   string
	Status     StepStatus
	OutputJSON json.RawMessage
	UpdatedAt  time.Time
}

type stepFailurePayload struct {
	Error string `json:"error"`
}

func encodeRedactedStepFailure(errMsg string, c *secretclassifier.Classifier) ([]byte, error) {
	if c == nil {
		c = secretclassifier.New()
	}
	return json.Marshal(stepFailurePayload{Error: c.Redact(errMsg)})
}

// EpisodeRequest carries durable episode metadata into AgentEpisodeDriver stages.
type EpisodeRequest struct {
	RunID       string          `json:"run_id"`
	TaskID      string          `json:"task_id"`
	Repo        string          `json:"repo"`
	IssueNumber int64           `json:"issue_number"`
	ClaimEpoch  int64           `json:"claim_epoch"`
	Lane        config.Lane     `json:"lane"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// WorkspaceHandle is the JSON-checkpointed output of prepareWorkspace.
type WorkspaceHandle struct {
	WorkDir    string          `json:"work_dir"`
	MirrorPath string          `json:"mirror_path,omitempty"`
	BaseSHA    string          `json:"base_sha,omitempty"`
	SessionDir string          `json:"session_dir,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

// AgentLaunchHandle is the JSON-checkpointed output of launchAgent used to reattach awaitCompletion.
type AgentLaunchHandle struct {
	ContainerID string          `json:"container_id,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
	Endpoint    string          `json:"endpoint,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

// AgentCompletionResult is the JSON-checkpointed output of awaitCompletion (or launchAndAwait).
type AgentCompletionResult struct {
	ExitCode   int             `json:"exit_code"`
	BundlePath string          `json:"bundle_path,omitempty"`
	UsageJSON  json.RawMessage `json:"usage_json,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

// EpisodeArtifactResult is the JSON-checkpointed output of collectBundleAndArchive.
type EpisodeArtifactResult struct {
	ArchiveDir  string          `json:"archive_dir,omitempty"`
	ManifestSHA string          `json:"manifest_sha,omitempty"`
	CommitSHA   string          `json:"commit_sha,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

// AgentEpisodeDriver abstracts agent workspace setup, execution, and bundle collection
// so internal/durable remains isolated from sibling Tier-1 packages like internal/agentruntime.
type AgentEpisodeDriver interface {
	SupportsReattach() bool
	PrepareWorkspace(ctx context.Context, req EpisodeRequest) (WorkspaceHandle, error)
	LaunchAgent(ctx context.Context, req EpisodeRequest, ws WorkspaceHandle) (AgentLaunchHandle, error)
	AwaitCompletion(ctx context.Context, req EpisodeRequest, ws WorkspaceHandle, launch AgentLaunchHandle) (AgentCompletionResult, error)
	CollectBundleAndArchive(ctx context.Context, req EpisodeRequest, ws WorkspaceHandle, completion AgentCompletionResult) (EpisodeArtifactResult, error)
}

// StepStore persists and queries re-entrant episode step checkpoints in factory.run_steps.
type StepStore struct {
	pool       *pgxpool.Pool
	classifier *secretclassifier.Classifier
}

// NewStepStore constructs a StepStore backed by a factory_role pgxpool.Pool.
func NewStepStore(pool *pgxpool.Pool) (*StepStore, error) {
	if pool == nil {
		return nil, errors.New("factory pool must not be nil")
	}
	return &StepStore{pool: pool, classifier: secretclassifier.New()}, nil
}

// BeginStep records (runID, stepName) as 'running' in factory.run_steps.
func (s *StepStore) BeginStep(ctx context.Context, runID, stepName string) (StepRecord, error) {
	if err := validateStepKey(runID, stepName); err != nil {
		return StepRecord{}, err
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO factory.run_steps (run_id, step_name, status, output_json)
		VALUES ($1, $2, 'running', NULL)
		ON CONFLICT (run_id, step_name) DO UPDATE SET
			status = 'running',
			output_json = NULL,
			updated_at = now()
		RETURNING run_id, step_name, status, output_json, updated_at
	`, runID, stepName)
	rec, err := scanStep(row)
	if err != nil {
		return StepRecord{}, fmt.Errorf("begin step %s/%s: %w", runID, stepName, err)
	}
	return rec, nil
}

// CompleteStep checkpoints (runID, stepName) as 'completed' with JSON output.
func (s *StepStore) CompleteStep(ctx context.Context, runID, stepName string, output any) (StepRecord, error) {
	if err := validateStepKey(runID, stepName); err != nil {
		return StepRecord{}, err
	}
	payloadArg, err := marshalStepOutput(output)
	if err != nil {
		return StepRecord{}, fmt.Errorf("marshal output for step %s/%s: %w", runID, stepName, err)
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO factory.run_steps (run_id, step_name, status, output_json)
		VALUES ($1, $2, 'completed', $3::jsonb)
		ON CONFLICT (run_id, step_name) DO UPDATE SET
			status = 'completed',
			output_json = EXCLUDED.output_json,
			updated_at = now()
		RETURNING run_id, step_name, status, output_json, updated_at
	`, runID, stepName, payloadArg)
	rec, err := scanStep(row)
	if err != nil {
		return StepRecord{}, fmt.Errorf("complete step %s/%s: %w", runID, stepName, err)
	}
	return rec, nil
}

// FailStep marks (runID, stepName) as 'failed' and stores redacted errMsg in output_json.
func (s *StepStore) FailStep(ctx context.Context, runID, stepName, errMsg string) (StepRecord, error) {
	if err := validateStepKey(runID, stepName); err != nil {
		return StepRecord{}, err
	}
	payload, err := encodeRedactedStepFailure(errMsg, s.classifier)
	if err != nil {
		return StepRecord{}, fmt.Errorf("marshal failure for step %s/%s: %w", runID, stepName, err)
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO factory.run_steps (run_id, step_name, status, output_json)
		VALUES ($1, $2, 'failed', $3::jsonb)
		ON CONFLICT (run_id, step_name) DO UPDATE SET
			status = 'failed',
			output_json = EXCLUDED.output_json,
			updated_at = now()
		RETURNING run_id, step_name, status, output_json, updated_at
	`, runID, stepName, payload)
	rec, err := scanStep(row)
	if err != nil {
		return StepRecord{}, fmt.Errorf("fail step %s/%s: %w", runID, stepName, err)
	}
	return rec, nil
}

// GetStep retrieves the current checkpoint row for (runID, stepName).
func (s *StepStore) GetStep(ctx context.Context, runID, stepName string) (StepRecord, error) {
	if err := validateStepKey(runID, stepName); err != nil {
		return StepRecord{}, err
	}
	row := s.pool.QueryRow(ctx, `
		SELECT run_id, step_name, status, output_json, updated_at
		FROM factory.run_steps
		WHERE run_id = $1 AND step_name = $2
	`, runID, stepName)
	rec, err := scanStep(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return StepRecord{}, ErrStepNotFound
	}
	if err != nil {
		return StepRecord{}, fmt.Errorf("get step %s/%s: %w", runID, stepName, err)
	}
	return rec, nil
}

// ExecuteAgentEpisode runs prepareWorkspace -> launchAgent -> awaitCompletion -> collectBundleAndArchive
// with kill-9-safe memoization in factory.run_steps. When driver.SupportsReattach() is true, a completed
// launchAgent checkpoint is reused to reattach awaitCompletion without starting a duplicate container.
// When driver.SupportsReattach() is false, launchAgent + awaitCompletion run as one atomic launchAndAwait step.
func ExecuteAgentEpisode(ctx context.Context, steps *StepStore, driver AgentEpisodeDriver, req EpisodeRequest) (EpisodeArtifactResult, error) {
	if steps == nil {
		return EpisodeArtifactResult{}, errors.New("step store must not be nil")
	}
	if driver == nil {
		return EpisodeArtifactResult{}, errors.New("agent episode driver must not be nil")
	}
	if strings.TrimSpace(req.RunID) == "" {
		return EpisodeArtifactResult{}, errors.New("episode run_id must not be empty")
	}

	ws, err := runMemoizedStep(ctx, steps, req.RunID, StepPrepareWorkspace, func() (WorkspaceHandle, error) {
		return driver.PrepareWorkspace(ctx, req)
	})
	if err != nil {
		return EpisodeArtifactResult{}, err
	}

	completion, err := runExecutionPhase(ctx, steps, driver, req, ws)
	if err != nil {
		return EpisodeArtifactResult{}, err
	}

	return runMemoizedStep(ctx, steps, req.RunID, StepCollectBundleAndArchive, func() (EpisodeArtifactResult, error) {
		return driver.CollectBundleAndArchive(ctx, req, ws, completion)
	})
}

func runExecutionPhase(
	ctx context.Context,
	steps *StepStore,
	driver AgentEpisodeDriver,
	req EpisodeRequest,
	ws WorkspaceHandle,
) (AgentCompletionResult, error) {
	if driver.SupportsReattach() {
		launch, err := runMemoizedStep(ctx, steps, req.RunID, StepLaunchAgent, func() (AgentLaunchHandle, error) {
			return driver.LaunchAgent(ctx, req, ws)
		})
		if err != nil {
			return AgentCompletionResult{}, err
		}
		return runMemoizedStep(ctx, steps, req.RunID, StepAwaitCompletion, func() (AgentCompletionResult, error) {
			return driver.AwaitCompletion(ctx, req, ws, launch)
		})
	}

	return runMemoizedStep(ctx, steps, req.RunID, StepLaunchAndAwait, func() (AgentCompletionResult, error) {
		launch, err := driver.LaunchAgent(ctx, req, ws)
		if err != nil {
			return AgentCompletionResult{}, err
		}
		return driver.AwaitCompletion(ctx, req, ws, launch)
	})
}

func runMemoizedStep[T any](
	ctx context.Context,
	steps *StepStore,
	runID string,
	stepName string,
	execFn func() (T, error),
) (T, error) {
	var zero T
	rec, err := steps.GetStep(ctx, runID, stepName)
	if err == nil && rec.Status == StepStatusCompleted {
		if len(rec.OutputJSON) == 0 {
			return zero, nil
		}
		var cached T
		if unmarshalErr := json.Unmarshal(rec.OutputJSON, &cached); unmarshalErr != nil {
			return zero, fmt.Errorf("decode completed step %s/%s output: %w", runID, stepName, unmarshalErr)
		}
		return cached, nil
	}
	if err != nil && !errors.Is(err, ErrStepNotFound) {
		return zero, err
	}

	if _, beginErr := steps.BeginStep(ctx, runID, stepName); beginErr != nil {
		return zero, beginErr
	}

	out, execErr := execFn()
	if execErr != nil {
		if _, failErr := steps.FailStep(ctx, runID, stepName, execErr.Error()); failErr != nil && ctx.Err() == nil {
			return zero, errors.Join(execErr, failErr)
		}
		return zero, execErr
	}

	if _, completeErr := steps.CompleteStep(ctx, runID, stepName, out); completeErr != nil {
		return zero, completeErr
	}
	return out, nil
}

func validateStepKey(runID, stepName string) error {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(stepName) == "" {
		return errors.New("run_id and step_name must not be empty")
	}
	return nil
}

func marshalStepOutput(output any) (any, error) {
	if output == nil {
		return nil, nil
	}
	if raw, ok := output.(json.RawMessage); ok {
		if len(raw) == 0 {
			return nil, nil
		}
		return []byte(raw), nil
	}
	b, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func scanStep(row pgx.Row) (StepRecord, error) {
	var rec StepRecord
	var statusStr string
	var outBytes []byte
	err := row.Scan(&rec.RunID, &rec.StepName, &statusStr, &outBytes, &rec.UpdatedAt)
	if err != nil {
		return StepRecord{}, err
	}
	rec.Status = StepStatus(statusStr)
	if outBytes != nil {
		rec.OutputJSON = json.RawMessage(outBytes)
	}
	return rec, nil
}
