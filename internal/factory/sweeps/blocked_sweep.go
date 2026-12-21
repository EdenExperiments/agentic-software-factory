package sweeps

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// BlockedSweepConfig configures a BlockedTaskSweeper.
type BlockedSweepConfig struct {
	Tasks    BlockedTaskStore
	Blockers BlockerStatusChecker
	Requeuer TaskRequeuer
	Labels   LabelSyncer
}

// BlockedSweepReport summarizes the results of one blocked-dependency sweep.
type BlockedSweepReport struct {
	Evaluated            int
	StillBlocked         int
	PrunedBlockers       int
	UnblockedTaskIDs     []string
	SkippedEpochMismatch int
	Errors               int
}

// BlockedTaskSweeper re-evaluates tasks in StateBlocked, pruning resolved
// blockers and deterministically waking/re-queueing tasks whose dependencies
// have all closed or merged.
type BlockedTaskSweeper struct {
	tasks    BlockedTaskStore
	blockers BlockerStatusChecker
	requeuer TaskRequeuer
	labels   LabelSyncer
}

// NewBlockedTaskSweeper validates cfg and constructs a BlockedTaskSweeper.
func NewBlockedTaskSweeper(cfg BlockedSweepConfig) (*BlockedTaskSweeper, error) {
	if cfg.Tasks == nil {
		return nil, errors.New("blocked sweep: Tasks store is required")
	}
	if cfg.Blockers == nil {
		return nil, errors.New("blocked sweep: Blockers checker is required")
	}
	return &BlockedTaskSweeper{
		tasks:    cfg.Tasks,
		blockers: cfg.Blockers,
		requeuer: cfg.Requeuer,
		labels:   cfg.Labels,
	}, nil
}

// Run executes one idempotent blocked-dependency reconciliation sweep.
func (s *BlockedTaskSweeper) Run(ctx context.Context) (BlockedSweepReport, error) {
	if s == nil {
		return BlockedSweepReport{}, errors.New("blocked sweep: sweeper is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BlockedSweepReport{}, err
	}

	tasks, err := s.tasks.ListBlockedTasks(ctx)
	if err != nil {
		return BlockedSweepReport{}, err
	}
	sortTasksDeterministically(tasks)

	var report BlockedSweepReport
	var errs []error
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if task.Status != workflow.StateBlocked {
			continue
		}
		report.Evaluated++
		if err := s.evaluateTask(ctx, task, &report); err != nil {
			report.Errors++
			errs = append(errs, err)
		}
	}
	return report, errors.Join(errs...)
}

func (s *BlockedTaskSweeper) evaluateTask(ctx context.Context, task durable.Task, report *BlockedSweepReport) error {
	refs := normalizeBlockerRefs(task.BlockedByIssues)
	remaining, resolvedAny, err := s.checkAllBlockers(ctx, refs)
	if err != nil {
		// Fail closed: never unblock a task when a blocker's status is unknown.
		report.StillBlocked++
		return err
	}

	if len(remaining) > 0 {
		report.StillBlocked++
		if !resolvedAny {
			return nil
		}
		return s.pruneResolvedBlockers(ctx, task, remaining, report)
	}
	return s.unblockTask(ctx, task, report)
}

func (s *BlockedTaskSweeper) checkAllBlockers(ctx context.Context, refs []string) ([]string, bool, error) {
	if len(refs) == 0 {
		return nil, false, nil
	}
	var remaining []string
	resolvedAny := false
	for _, ref := range refs {
		resolved, err := s.blockers.IsBlockerResolved(ctx, ref)
		if err != nil {
			return nil, false, err
		}
		if resolved {
			resolvedAny = true
			continue
		}
		remaining = append(remaining, ref)
	}
	return remaining, resolvedAny, nil
}

func (s *BlockedTaskSweeper) pruneResolvedBlockers(
	ctx context.Context,
	task durable.Task,
	remaining []string,
	report *BlockedSweepReport,
) error {
	_, err := s.tasks.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		BlockedByIssues: &remaining,
	})
	if errors.Is(err, durable.ErrClaimEpochMismatch) {
		report.SkippedEpochMismatch++
		return nil
	}
	if err != nil {
		return err
	}
	report.PrunedBlockers++
	return nil
}

func (s *BlockedTaskSweeper) unblockTask(ctx context.Context, task durable.Task, report *BlockedSweepReport) error {
	tr, err := workflow.Transition(task.Status, workflow.EventBlockersResolvedGatePassed, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: task.PendingLane,
	})
	if err != nil {
		return err
	}

	emptyBlockers := []string{}
	updated, err := s.tasks.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:          &tr.To,
		PendingLane:     &tr.PendingLane,
		BlockedByIssues: &emptyBlockers,
	})
	if errors.Is(err, durable.ErrClaimEpochMismatch) {
		report.SkippedEpochMismatch++
		return nil
	}
	if err != nil {
		return err
	}

	if s.labels != nil && (len(tr.AddLabels) > 0 || len(tr.RemoveLabels) > 0) {
		_ = s.labels.SyncLabels(ctx, task.Repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	}
	report.UnblockedTaskIDs = append(report.UnblockedTaskIDs, updated.TaskID)

	if s.requeuer != nil {
		return s.requeuer.OnTaskUnblocked(ctx, updated)
	}
	return nil
}

func normalizeBlockerRefs(refs []string) []string {
	if len(refs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, raw := range refs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func sortTasksDeterministically(tasks []durable.Task) {
	slices.SortFunc(tasks, func(a, b durable.Task) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return strings.Compare(a.TaskID, b.TaskID)
	})
}
