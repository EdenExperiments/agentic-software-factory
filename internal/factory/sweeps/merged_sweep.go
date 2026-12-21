package sweeps

import (
	"context"
	"errors"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// MissedMergeSweepConfig configures a MissedMergeSweeper.
type MissedMergeSweepConfig struct {
	Tasks        OpenPRTaskStore
	PRChecker    MergedPRChecker
	Claims       ClaimFinalizer
	BlockerWaker BlockerWaker
	Labels       LabelSyncer
}

// MissedMergeReport summarizes one missed-merge reconciliation pass.
type MissedMergeReport struct {
	Evaluated            int
	StillOpen            int
	ReconciledTaskIDs    []string
	ClaimsCompleted      int
	SkippedAlreadyDone   int
	SkippedEpochMismatch int
	Errors               int
}

// MissedMergeSweeper detects open or active tasks whose PR already merged on
// the forge (e.g., due to a missed webhook or daemon downtime) and reconciles
// them cleanly to StateCompleted without re-running work.
type MissedMergeSweeper struct {
	tasks        OpenPRTaskStore
	prChecker    MergedPRChecker
	claims       ClaimFinalizer
	blockerWaker BlockerWaker
	labels       LabelSyncer
}

// NewMissedMergeSweeper validates cfg and constructs a MissedMergeSweeper.
func NewMissedMergeSweeper(cfg MissedMergeSweepConfig) (*MissedMergeSweeper, error) {
	if cfg.Tasks == nil {
		return nil, errors.New("missed-merge sweep: Tasks store is required")
	}
	if cfg.PRChecker == nil {
		return nil, errors.New("missed-merge sweep: PRChecker is required")
	}
	return &MissedMergeSweeper{
		tasks:        cfg.Tasks,
		prChecker:    cfg.PRChecker,
		claims:       cfg.Claims,
		blockerWaker: cfg.BlockerWaker,
		labels:       cfg.Labels,
	}, nil
}

// Run executes one idempotent missed-merge reconciliation pass.
func (s *MissedMergeSweeper) Run(ctx context.Context) (MissedMergeReport, error) {
	if s == nil {
		return MissedMergeReport{}, errors.New("missed-merge sweep: sweeper is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MissedMergeReport{}, err
	}

	tasks, err := s.tasks.ListTasksWithOpenPR(ctx)
	if err != nil {
		return MissedMergeReport{}, err
	}
	sortTasksDeterministically(tasks)

	var report MissedMergeReport
	var errs []error
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := s.reconcileTask(ctx, task, &report); err != nil {
			report.Errors++
			errs = append(errs, err)
		}
	}
	return report, errors.Join(errs...)
}

func (s *MissedMergeSweeper) reconcileTask(ctx context.Context, task durable.Task, report *MissedMergeReport) error {
	if task.PRNumber == nil || *task.PRNumber <= 0 {
		return nil
	}
	if task.Status == workflow.StateCompleted || task.Status == workflow.StateCancelled {
		report.SkippedAlreadyDone++
		return nil
	}

	report.Evaluated++
	prStatus, err := s.prChecker.CheckPullRequestStatus(ctx, task.Repo, *task.PRNumber)
	if err != nil {
		return err
	}
	if !prStatus.Merged {
		report.StillOpen++
		return nil
	}
	return s.applyMergedReconciliation(ctx, task, prStatus, report)
}

func (s *MissedMergeSweeper) applyMergedReconciliation(
	ctx context.Context,
	task durable.Task,
	prStatus PRMergeStatus,
	report *MissedMergeReport,
) error {
	upd, addLabels, removeLabels, err := buildMergedTaskUpdate(task, prStatus)
	if err != nil {
		return err
	}
	updated, err := s.tasks.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, upd)
	if errors.Is(err, durable.ErrClaimEpochMismatch) {
		report.SkippedEpochMismatch++
		return nil
	}
	if err != nil {
		return err
	}

	report.ReconciledTaskIDs = append(report.ReconciledTaskIDs, updated.TaskID)
	s.completeTaskClaims(ctx, updated, report)
	if s.labels != nil && (len(addLabels) > 0 || len(removeLabels) > 0) {
		_ = s.labels.SyncLabels(ctx, task.Repo, task.IssueNumber, addLabels, removeLabels)
	}
	if s.blockerWaker != nil {
		return s.blockerWaker.WakeBlockedBy(ctx, task.Repo, *task.PRNumber)
	}
	return nil
}

func buildMergedTaskUpdate(task durable.Task, status PRMergeStatus) (durable.TaskUpdate, []string, []string, error) {
	completed := workflow.StateCompleted
	upd := durable.TaskUpdate{
		Status:              &completed,
		ClearActiveRunID:    true,
		ClearPendingPushSHA: true,
	}
	if status.MergeCommitSHA != "" {
		sha := status.MergeCommitSHA
		upd.LastPushedSHA = &sha
	}
	if !status.MergedAt.IsZero() {
		ts := status.MergedAt.UTC()
		upd.LastEventAt = &ts
	}

	if task.Status == workflow.StateReadyForReview {
		tr, err := workflow.Transition(task.Status, workflow.EventPRMergedAndClosed, workflow.TransitionContext{
			ClaimEpoch:  task.ClaimEpoch,
			OriginLane:  task.OriginLane,
			PendingLane: task.PendingLane,
		})
		if err != nil {
			return durable.TaskUpdate{}, nil, nil, err
		}
		upd.Status = &tr.To
		return upd, tr.AddLabels, tr.RemoveLabels, nil
	}

	// Out-of-band merge while in an active or attention state: clear active/attention labels.
	remove := []string{workflow.LabelReadyForReview}
	if workflow.IsActiveEpisode(task.Status) {
		remove = append(remove, workflow.LabelInProgress)
	}
	if task.Status == workflow.StateNeedsAttention {
		remove = append(remove, workflow.LabelNeedsAttention)
	}
	return upd, nil, remove, nil
}

func (s *MissedMergeSweeper) completeTaskClaims(ctx context.Context, task durable.Task, report *MissedMergeReport) {
	if s.claims == nil {
		return
	}
	active, err := s.claims.ListActiveClaims(ctx, task.Repo)
	if err != nil {
		return
	}
	for _, claim := range active {
		if claim.IssueNumber != task.IssueNumber || claim.ClaimEpoch != task.ClaimEpoch {
			continue
		}
		if _, err := s.claims.CompleteClaimCAS(ctx, claim.ClaimID, claim.ClaimEpoch); err == nil {
			report.ClaimsCompleted++
		}
	}
}
