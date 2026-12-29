package factory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// Emit handles normalized ingress DomainEvents (issues, comments, PR reviews, PR lifecycle).
func (s *Service) Emit(ctx context.Context, event ingress.DomainEvent) error {
	if s == nil {
		return errors.New("factory service is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.dispatchDomainEvent(ctx, event)
}

func (s *Service) dispatchDomainEvent(ctx context.Context, event ingress.DomainEvent) error {
	switch event.Type {
	case ingress.EventIssueOpened, ingress.EventIssueEdited, ingress.EventIssueLabeled, ingress.EventIssueReopened:
		return s.handleIssueUpsertEvent(ctx, event)
	case ingress.EventIssueUnlabeled:
		return s.handleIssueUnlabeledEvent(ctx, event)
	case ingress.EventIssueClosed:
		return s.handleIssueClosedEvent(ctx, event)
	case ingress.EventIssueCommentCreated, ingress.EventIssueCommentEdited, ingress.EventPullRequestReviewCommentAdded:
		return s.handleCommentEvent(ctx, event)
	case ingress.EventSlashCommand:
		return s.handleSlashCommandEvent(ctx, event)
	case ingress.EventPullRequestReviewSubmitted:
		return s.handlePRReviewSubmitted(ctx, event)
	case ingress.EventPullRequestMerged:
		return s.handlePRMergedEvent(ctx, event)
	case ingress.EventPullRequestClosedUnmerged:
		return s.handlePRClosedUnmergedEvent(ctx, event)
	case ingress.EventCheckRunCompleted, ingress.EventCommitStatusUpdated:
		return s.handleCIStatusEvent(ctx, event)
	case ingress.EventPullRequestOpened, ingress.EventPullRequestSynchronize,
		ingress.EventPullRequestLabeled, ingress.EventPullRequestUnlabeled,
		ingress.EventPullRequestReadyForReview, ingress.EventMergeableStateUpdated:
		return nil
	default:
		return nil
	}
}

// WakeBlockedBy immediately re-evaluates tasks in blocked state referencing (repo, number).
func (s *Service) WakeBlockedBy(ctx context.Context, repo forge.RepoID, number int64, _ ingress.EventType) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if number <= 0 || strings.TrimSpace(repo.Owner) == "" || strings.TrimSpace(repo.Name) == "" {
		return nil
	}
	blockerRef := fmt.Sprintf("%s#%d", repo.String(), number)
	blocked, err := s.backend.ListBlockedTasksByBlocker(ctx, blockerRef)
	if err != nil {
		return err
	}
	var errs []error
	for _, task := range blocked {
		taskRepo, parseErr := forge.ParseRepoID(task.Repo)
		if parseErr != nil {
			continue
		}
		issue, getErr := s.workTracker.GetIssue(ctx, taskRepo, task.IssueNumber)
		if getErr != nil {
			if !isForgeNotFound(getErr) {
				errs = append(errs, getErr)
			}
			continue
		}
		if dErr := s.evaluateAndDispatchIssue(ctx, taskRepo, issue, &task, time.Time{}); dErr != nil {
			errs = append(errs, dErr)
		}
	}
	return errors.Join(errs...)
}

// IsTrackedPR reports whether (repo, number) corresponds to a tracked factory task PR.
func (s *Service) IsTrackedPR(ctx context.Context, repo forge.RepoID, number int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err := s.backend.GetTaskByPR(ctx, repo.String(), number)
	if errors.Is(err, durable.ErrTaskNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HasBlockedTasks reports whether repo currently has any tasks in StateBlocked.
func (s *Service) HasBlockedTasks(ctx context.Context, repo forge.RepoID) (bool, error) {
	return s.backend.HasBlockedTasks(ctx, repo.String())
}

// ListActivePRs returns tracked PRs monitored by ingress Stream 3.
func (s *Service) ListActivePRs(ctx context.Context, repo forge.RepoID) ([]ingress.TrackedPR, error) {
	tasks, err := s.backend.ListTrackedTasksWithPR(ctx, repo.String())
	if err != nil {
		return nil, err
	}
	out := make([]ingress.TrackedPR, 0, len(tasks))
	for _, t := range tasks {
		if t.PRNumber == nil {
			continue
		}
		out = append(out, ingress.TrackedPR{
			Repo:    repo,
			Number:  *t.PRNumber,
			HeadSHA: stringValue(t.LastPushedSHA),
			BaseRef: stringValue(t.BaseBranch),
			Active:  true,
		})
	}
	return out, nil
}

func (s *Service) handleIssueUpsertEvent(ctx context.Context, event ingress.DomainEvent) error {
	issueNum, ok := extractIssueNumberFromEvent(event)
	if !ok {
		return nil
	}

	existing, hasExisting, stale, err := s.loadTaskCheckStale(ctx, event.Repo.String(), issueNum, event.OccurredAt)
	if err != nil || stale {
		return err
	}

	issue, skip, err := s.fetchDispatchableIssue(ctx, event.Repo, issueNum)
	if err != nil || skip {
		return err
	}
	if !hasLabelFold(issue.Labels, workflow.LabelReady) {
		return s.handleMissingReadyOnUpsert(ctx, event, existing, hasExisting)
	}

	taskPtr, err := s.resolveTaskPtrForUpsert(ctx, event, existing, hasExisting)
	if err != nil || (hasExisting && taskPtr == nil) {
		return err
	}
	return s.evaluateAndDispatchIssue(ctx, event.Repo, issue, taskPtr, event.OccurredAt)
}

func extractIssueNumberFromEvent(event ingress.DomainEvent) (int64, bool) {
	if event.Issue != nil && event.Issue.IsPullRequest {
		return 0, false
	}
	issueNum := event.IssueNumber
	if issueNum <= 0 && event.Issue != nil {
		issueNum = event.Issue.Number
	}
	return issueNum, issueNum > 0
}

func (s *Service) fetchDispatchableIssue(ctx context.Context, repo forge.RepoID, issueNum int64) (forge.Issue, bool, error) {
	issue, err := s.workTracker.GetIssue(ctx, repo, issueNum)
	if err != nil {
		if isForgeNotFound(err) {
			return forge.Issue{}, true, nil
		}
		return forge.Issue{}, false, err
	}
	if issue.IsPullRequest || strings.EqualFold(issue.State, "closed") {
		return forge.Issue{}, true, nil
	}
	return issue, false, nil
}

func (s *Service) handleMissingReadyOnUpsert(ctx context.Context, event ingress.DomainEvent, existing durable.Task, hasExisting bool) error {
	if hasExisting && shouldCancelOnReadyMissing(existing.Status) {
		return s.applyReadyRemovedOrStop(ctx, event.Repo, existing, workflow.EventReadyRemoved, event.OccurredAt)
	}
	return nil
}

func (s *Service) resolveTaskPtrForUpsert(
	ctx context.Context,
	event ingress.DomainEvent,
	existing durable.Task,
	hasExisting bool,
) (*durable.Task, error) {
	if !hasExisting {
		return nil, nil
	}
	return s.maybePrepareReappliedReadyTask(ctx, event, existing)
}

func (s *Service) maybePrepareReappliedReadyTask(
	ctx context.Context,
	event ingress.DomainEvent,
	existing durable.Task,
) (*durable.Task, error) {
	if workflow.IsActiveEpisode(existing.Status) ||
		existing.Status == workflow.StateReadyForReview ||
		existing.Status == workflow.StateCompleted ||
		existing.Status == workflow.StateNeedsHumanInput {
		return nil, nil
	}
	if isTerminalReopenable(existing.Status) {
		if event.Type != ingress.EventIssueLabeled || !strings.EqualFold(strings.TrimSpace(event.Label), workflow.LabelReady) {
			return nil, nil
		}
		tr, err := workflow.Transition(existing.Status, workflow.EventHumanTriagedReady, workflow.TransitionContext{
			ClaimEpoch:  existing.ClaimEpoch,
			OriginLane:  existing.OriginLane,
			PendingLane: existing.PendingLane,
		})
		if err != nil {
			return nil, err
		}
		updated, err := s.backend.TransitionTaskCAS(ctx, existing.TaskID, existing.ClaimEpoch, durable.TaskUpdate{
			Status:      &tr.To,
			LastEventAt: optionalTimePtr(event.OccurredAt),
		})
		if err != nil {
			return nil, err
		}
		s.syncIssueLabels(ctx, event.Repo, existing.IssueNumber, tr.AddLabels, tr.RemoveLabels)
		return &updated, nil
	}
	return &existing, nil
}

func (s *Service) handleIssueUnlabeledEvent(ctx context.Context, event ingress.DomainEvent) error {
	if event.Issue != nil && event.Issue.IsPullRequest {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(event.Label), workflow.LabelReady) {
		return nil
	}
	existing, hasExisting, stale, err := s.loadTaskCheckStale(ctx, event.Repo.String(), event.IssueNumber, event.OccurredAt)
	if err != nil || !hasExisting || stale {
		return err
	}
	return s.applyReadyRemovedOrStop(ctx, event.Repo, existing, workflow.EventReadyRemoved, event.OccurredAt)
}

func (s *Service) handleIssueClosedEvent(ctx context.Context, event ingress.DomainEvent) error {
	if err := s.WakeBlockedBy(ctx, event.Repo, event.IssueNumber, event.Type); err != nil {
		return err
	}
	existing, hasExisting, stale, err := s.loadTaskCheckStale(ctx, event.Repo.String(), event.IssueNumber, event.OccurredAt)
	if err != nil || !hasExisting || stale {
		return err
	}
	return s.applyReadyRemovedOrStop(ctx, event.Repo, existing, workflow.EventStopRequested, event.OccurredAt)
}

func (s *Service) handleCommentEvent(ctx context.Context, event ingress.DomainEvent) error {
	if s.isBotActor(event.Actor) || isFactoryMarkerComment(event.CommentBody) {
		return nil
	}
	if handled, err := s.tryHandleCommentSlashCommand(ctx, event); handled {
		return err
	}
	return s.resumeTaskOnHumanComment(ctx, event)
}

func (s *Service) tryHandleCommentSlashCommand(ctx context.Context, event ingress.DomainEvent) (bool, error) {
	if event.Command != nil {
		return true, s.executeSlashCommand(ctx, event, string(event.Command.Name), event.Command.RawArgs, event.Command.Permission, true)
	}
	if cmd, rawArgs, ok := parseCommentSlashCommand(event.CommentBody); ok {
		return true, s.executeSlashCommand(ctx, event, cmd, rawArgs, "", false)
	}
	return false, nil
}

func (s *Service) resumeTaskOnHumanComment(ctx context.Context, event ingress.DomainEvent) error {
	targetIssue := event.IssueNumber
	if targetIssue <= 0 {
		return nil
	}
	existing, hasExisting, stale, err := s.loadTaskCheckStale(ctx, event.Repo.String(), targetIssue, event.OccurredAt)
	if err != nil || !hasExisting || stale {
		return err
	}
	if existing.Status != workflow.StateNeedsHumanInput {
		return nil
	}
	allowed, err := s.hasWriteAccess(ctx, event.Repo, event.Actor.Login)
	if err != nil || !allowed {
		return err
	}
	updated, err := s.transitionFromHumanInput(ctx, event.Repo, existing, false, event.OccurredAt)
	if err != nil {
		return err
	}
	return s.reenterDispatchAfterResume(ctx, event.Repo, &updated, event.OccurredAt)
}

func (s *Service) findTaskForCommentEvent(ctx context.Context, event ingress.DomainEvent) (durable.Task, bool, error) {
	if event.IssueNumber > 0 {
		t, err := s.backend.GetTaskByIssue(ctx, event.Repo.String(), event.IssueNumber)
		if err == nil {
			return t, true, nil
		}
		if !errors.Is(err, durable.ErrTaskNotFound) {
			return durable.Task{}, false, err
		}
	}
	if event.PRNumber > 0 {
		t, err := s.backend.GetTaskByPR(ctx, event.Repo.String(), event.PRNumber)
		if err == nil {
			return t, true, nil
		}
		if !errors.Is(err, durable.ErrTaskNotFound) {
			return durable.Task{}, false, err
		}
	}
	return durable.Task{}, false, nil
}

func (s *Service) handleRetryCommand(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	lane workflow.OriginLane,
	occurredAt time.Time,
) error {
	if !isTerminalReopenable(task.Status) {
		return nil
	}
	updated, err := s.transitionToQueuedForRetry(ctx, repo, task, lane, occurredAt)
	if err != nil {
		return err
	}
	return s.reenterDispatchAfterRetry(ctx, repo, &updated, occurredAt)
}

func (s *Service) transitionToQueuedForRetry(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	lane workflow.OriginLane,
	occurredAt time.Time,
) (durable.Task, error) {
	tr, err := workflow.Transition(task.Status, workflow.EventRetryOrRebaseCommand, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: lane,
	})
	if err != nil {
		return durable.Task{}, err
	}
	zero := 0
	updated, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:           &tr.To,
		PendingLane:      &tr.PendingLane,
		NextClaimEpoch:   &tr.NextClaimEpoch,
		ClearActiveRunID: true,
		Tier0Retries:     &zero,
		CIFixRetries:     &zero,
		RebaseRetries:    &zero,
		LastEventAt:      optionalTimePtr(occurredAt),
	})
	if err != nil {
		return durable.Task{}, err
	}
	s.syncIssueLabels(ctx, repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	return updated, nil
}

func (s *Service) reenterDispatchAfterRetry(
	ctx context.Context,
	repo forge.RepoID,
	updated *durable.Task,
	occurredAt time.Time,
) error {
	issue, getErr := s.workTracker.GetIssue(ctx, repo, updated.IssueNumber)
	if getErr != nil {
		return getErr
	}
	if !hasLabelFold(issue.Labels, workflow.LabelReady) {
		if err := s.workTracker.AddLabels(ctx, repo, updated.IssueNumber, []string{workflow.LabelReady}); err != nil {
			return err
		}
		issue.Labels = append(issue.Labels, workflow.LabelReady)
	}
	return s.evaluateAndDispatchIssue(ctx, repo, issue, updated, occurredAt)
}

func (s *Service) handleRebaseCommand(ctx context.Context, repo forge.RepoID, task durable.Task, occurredAt time.Time) error {
	if task.Status == workflow.StateNeedsAttention {
		return s.handleRetryCommand(ctx, repo, task, workflow.OriginLaneRebase, occurredAt)
	}
	if task.Status == workflow.StateReadyForReview {
		return s.triggerPRFollowup(ctx, repo, task, workflow.OriginLaneRebase, occurredAt)
	}
	return nil
}

func (s *Service) transitionFromHumanInput(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	approveTriage bool,
	occurredAt time.Time,
) (durable.Task, error) {
	tr, err := workflow.Transition(task.Status, workflow.EventHumanRepliedOrApproved, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: workflow.OriginLaneWriter,
	})
	if err != nil {
		return durable.Task{}, err
	}
	upd := durable.TaskUpdate{
		Status:           &tr.To,
		PendingLane:      &tr.PendingLane,
		NextClaimEpoch:   &tr.NextClaimEpoch,
		ClearActiveRunID: true,
		LastEventAt:      optionalTimePtr(occurredAt),
	}
	if approveTriage && task.IssueSnapshotHash != nil {
		upd.TriageApprovedSnapshotHash = task.IssueSnapshotHash
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, upd)
	if err != nil {
		return durable.Task{}, err
	}
	s.syncIssueLabels(ctx, repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	return updated, nil
}

func (s *Service) reenterDispatchAfterResume(
	ctx context.Context,
	repo forge.RepoID,
	updated *durable.Task,
	occurredAt time.Time,
) error {
	issue, getErr := s.workTracker.GetIssue(ctx, repo, updated.IssueNumber)
	if getErr != nil {
		return getErr
	}
	return s.evaluateAndDispatchIssue(ctx, repo, issue, updated, occurredAt)
}

func (s *Service) handlePRReviewSubmitted(ctx context.Context, event ingress.DomainEvent) error {
	if s.isBotActor(event.Actor) || event.PRNumber <= 0 {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(event.ReviewState), "CHANGES_REQUESTED") {
		return nil
	}
	task, err := s.backend.GetTaskByPR(ctx, event.Repo.String(), event.PRNumber)
	if err != nil {
		if errors.Is(err, durable.ErrTaskNotFound) {
			return nil
		}
		return err
	}
	allowed, err := s.hasWriteAccess(ctx, event.Repo, event.Actor.Login)
	if err != nil || !allowed {
		return err
	}
	if workflow.IsActiveEpisode(task.Status) {
		flag := true
		_, err = s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
			PendingRevise: &flag,
		})
		return err
	}
	if task.Status == workflow.StateReadyForReview {
		return s.triggerPRFollowup(ctx, event.Repo, task, workflow.OriginLaneRevise, event.OccurredAt)
	}
	return nil
}

func (s *Service) handleCIStatusEvent(ctx context.Context, event ingress.DomainEvent) error {
	if event.PRNumber <= 0 {
		return nil
	}
	if !isFailingCIConclusion(event.CheckConclusion, event.CommitStatusState) {
		return nil
	}
	task, err := s.backend.GetTaskByPR(ctx, event.Repo.String(), event.PRNumber)
	if err != nil {
		if errors.Is(err, durable.ErrTaskNotFound) {
			return nil
		}
		return err
	}
	if task.Status != workflow.StateReadyForReview {
		return nil
	}
	if task.LastPushedSHA != nil && event.HeadSHA != "" && *task.LastPushedSHA != event.HeadSHA {
		return nil
	}
	return s.triggerPRFollowup(ctx, event.Repo, task, workflow.OriginLaneCIFix, event.OccurredAt)
}

func (s *Service) triggerPRFollowup(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	lane workflow.OriginLane,
	occurredAt time.Time,
) error {
	tr, err := workflow.Transition(task.Status, workflow.EventPRFollowupTriggered, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: lane,
	})
	if err != nil {
		return err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:         &tr.To,
		PendingLane:    &tr.PendingLane,
		NextClaimEpoch: &tr.NextClaimEpoch,
		LastEventAt:    optionalTimePtr(occurredAt),
	})
	if err != nil {
		return err
	}
	s.syncIssueLabels(ctx, repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	issue, getErr := s.workTracker.GetIssue(ctx, repo, task.IssueNumber)
	if getErr != nil {
		return getErr
	}
	return s.evaluateAndDispatchIssue(ctx, repo, issue, &updated, occurredAt)
}

func (s *Service) handlePRMergedEvent(ctx context.Context, event ingress.DomainEvent) error {
	if event.PRNumber <= 0 {
		return nil
	}
	_ = s.WakeBlockedBy(ctx, event.Repo, event.PRNumber, event.Type)
	task, err := s.backend.GetTaskByPR(ctx, event.Repo.String(), event.PRNumber)
	if err != nil {
		if errors.Is(err, durable.ErrTaskNotFound) {
			return nil
		}
		return err
	}
	if task.Status != workflow.StateReadyForReview {
		return nil
	}
	tr, err := workflow.Transition(task.Status, workflow.EventPRMergedAndClosed, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: task.PendingLane,
	})
	if err != nil {
		return err
	}
	if _, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:      &tr.To,
		LastEventAt: optionalTimePtr(event.OccurredAt),
	}); err != nil {
		return err
	}
	s.syncIssueLabels(ctx, event.Repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	s.metrics.RecordPRMerged()
	return nil
}

func (s *Service) handlePRClosedUnmergedEvent(ctx context.Context, event ingress.DomainEvent) error {
	if event.PRNumber <= 0 {
		return nil
	}
	task, err := s.backend.GetTaskByPR(ctx, event.Repo.String(), event.PRNumber)
	if err != nil {
		if errors.Is(err, durable.ErrTaskNotFound) {
			return nil
		}
		return err
	}
	if workflow.IsActiveEpisode(task.Status) {
		return s.applyReadyRemovedOrStop(ctx, event.Repo, task, workflow.EventStopRequested, event.OccurredAt)
	}
	if task.Status != workflow.StateReadyForReview {
		return nil
	}
	tr, err := workflow.Transition(task.Status, workflow.EventPRClosedUnmerged, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: task.PendingLane,
	})
	if err != nil {
		return err
	}
	if _, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:      &tr.To,
		LastEventAt: optionalTimePtr(event.OccurredAt),
	}); err != nil {
		return err
	}
	s.syncIssueLabels(ctx, event.Repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
	s.metrics.RecordPRClosedUnmerged()
	return nil
}

func (s *Service) applyReadyRemovedOrStop(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	event workflow.Event,
	occurredAt time.Time,
) error {
	_, _, err := s.applyReadyRemovedOrStopResult(ctx, repo, task, event, occurredAt)
	return err
}

func (s *Service) applyReadyRemovedOrStopResult(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	event workflow.Event,
	occurredAt time.Time,
) (durable.Task, bool, error) {
	if task.Status == workflow.StateAwaitingReady ||
		task.Status == workflow.StateCancelled ||
		task.Status == workflow.StateFailed ||
		task.Status == workflow.StateCompleted {
		return task, false, nil
	}

	tr, err := workflow.Transition(task.Status, event, workflow.TransitionContext{
		ClaimEpoch:  task.ClaimEpoch,
		OriginLane:  task.OriginLane,
		PendingLane: task.PendingLane,
	})
	if err != nil {
		return task, false, nil
	}
	upd := durable.TaskUpdate{
		Status:      &tr.To,
		LastEventAt: optionalTimePtr(occurredAt),
	}
	if tr.To == workflow.StateCancelled {
		upd.ClearActiveRunID = true
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, upd)
	if err != nil {
		return durable.Task{}, false, err
	}
	s.syncIssueLabels(ctx, repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)

	switch tr.To {
	case workflow.StateCancelling:
		s.cancelInFlightRun(ctx, repo, updated, occurredAt)
	case workflow.StateCancelled:
		s.cancelActiveRepoClaim(ctx, repo, updated.IssueNumber, updated.ClaimEpoch)
	case workflow.StateAwaitingReady, workflow.StateBlocked, workflow.StateQueued,
		workflow.StateNeedsHumanInput, workflow.StateReadyForReview, workflow.StateFailed,
		workflow.StateNeedsAttention, workflow.StateCompleted, workflow.StatePreWriteTriage,
		workflow.StateWriting, workflow.StateTier0Gate, workflow.StateReviewing,
		workflow.StateSendBack, workflow.StateRevising, workflow.StateCIFix, workflow.StateRebasing:
	}
	return updated, true, nil
}

func (s *Service) cancelInFlightRun(ctx context.Context, repo forge.RepoID, task durable.Task, occurredAt time.Time) {
	runID := stringValue(task.ActiveRunID)
	if s.llmRegistry != nil && runID != "" {
		s.llmRegistry.RevokeRun(runID, "task cancelled")
	}
	var cancelErr error
	if runID != "" {
		cancelErr = s.adapters.CancelRun(ctx, runID)
	}
	if runID == "" || errors.Is(cancelErr, agentruntime.ErrRunNotFound) {
		trDone, err := workflow.Transition(task.Status, workflow.EventContainerStopped, workflow.TransitionContext{
			ClaimEpoch:  task.ClaimEpoch,
			OriginLane:  task.OriginLane,
			PendingLane: task.PendingLane,
		})
		if err == nil {
			updated, casErr := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
				Status:           &trDone.To,
				ClearActiveRunID: true,
				LastEventAt:      optionalTimePtr(occurredAt),
			})
			if casErr == nil {
				task = updated
			}
			s.cleanupCancelledEpochArtifacts(ctx, repo, task)
			s.syncIssueLabels(ctx, repo, task.IssueNumber, trDone.AddLabels, trDone.RemoveLabels)
			s.cancelActiveRepoClaim(ctx, repo, task.IssueNumber, task.ClaimEpoch)
		}
	}
}

func (s *Service) cancelActiveRepoClaim(ctx context.Context, repo forge.RepoID, issueNum, epoch int64) {
	claims, err := s.backend.ListActiveClaims(ctx, repo.String())
	if err != nil {
		return
	}
	for _, c := range claims {
		if c.IssueNumber == issueNum && c.ClaimEpoch == epoch {
			_, _ = s.backend.CancelClaimCAS(ctx, c.ClaimID, epoch)
		}
	}
}

type dispatchInputs struct {
	repoMeta    forge.Repository
	rawYML      []byte
	previewCfg  config.RepoConfig
	contract    *workflow.TaskContract
	riskTier    string
	blockers    []workflow.GateBlocker
	blockerRefs []string
	claims      []workflow.ActiveClaim
	labelActors []workflow.LabelActorEvent
	gateInput   workflow.DispatchGateInput
}

func (s *Service) evaluateAndDispatchIssue(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	occurredAt time.Time,
) error {
	prep, err := s.prepareDispatchInputs(ctx, repo, issue, existing)
	if err != nil {
		return err
	}

	gateRes, gateErr := workflow.EvaluateDispatchGate(ctx, prep.gateInput)
	if !gateRes.Allowed {
		return s.handleRejectedDispatch(ctx, repo, issue, existing, prep, gateRes, gateErr, occurredAt)
	}
	return s.claimAndDispatchTask(ctx, repo, issue, existing, prep, gateRes, occurredAt)
}

func (s *Service) prepareDispatchInputs(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
) (dispatchInputs, error) {
	repoMeta, err := s.gitForge.GetRepository(ctx, repo)
	if err != nil {
		return dispatchInputs{}, err
	}
	defaultBranch := strings.TrimSpace(repoMeta.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	rawYML, err := s.loadDefaultBranchFactoryYML(ctx, repo, defaultBranch)
	if err != nil {
		return dispatchInputs{}, err
	}
	previewCfg := s.previewRepoConfig(repo.String(), rawYML)
	contract, _ := workflow.ParseTaskContract(issue.Body, issue.Labels, workflow.ContractOptionsFromConfig(previewCfg.IssueContract))
	riskTier := estimateIssueRiskTier(contract)

	blockers, blockerRefs, err := s.resolveGateBlockers(ctx, repo, issue.Number, contract)
	if err != nil {
		return dispatchInputs{}, err
	}
	activeClaims, err := s.resolveOtherActiveClaims(ctx, repo.String(), issue.Number)
	if err != nil {
		return dispatchInputs{}, err
	}
	labelActors, err := s.resolveLabelActors(ctx, repo, issue.Number)
	if err != nil {
		return dispatchInputs{}, err
	}
	authorLogin := strings.TrimSpace(issue.Author.Login)
	var authorPerm workflow.ActorPermission
	if authorLogin != "" && !s.isTrustedApp(authorLogin) {
		perm, permErr := s.gitForge.GetUserPermission(ctx, repo, authorLogin)
		if permErr != nil {
			return dispatchInputs{}, permErr
		}
		authorPerm = workflow.ActorPermission(perm)
	}

	taskID, claimEpoch, expectedSnap := taskIdentityForDispatch(repo.String(), issue.Number, existing)
	estLane := config.LaneWriter
	if existing != nil && existing.PendingLane != "" {
		estLane = config.Lane(existing.PendingLane)
	}
	laneEst := estimateLaneBudget(s.daemonCfg, previewCfg, estLane, riskTier)

	return dispatchInputs{
		repoMeta:    repoMeta,
		rawYML:      rawYML,
		previewCfg:  previewCfg,
		contract:    contract,
		riskTier:    riskTier,
		blockers:    blockers,
		blockerRefs: blockerRefs,
		claims:      activeClaims,
		labelActors: labelActors,
		gateInput: workflow.DispatchGateInput{
			RepoOwner:            repo.Owner,
			RepoName:             repo.Name,
			RepoVisibility:       workflow.RepoVisibility(repoMeta.Visibility),
			DaemonConfig:         s.daemonCfg,
			RepoConfig:           previewCfg,
			RawFactoryYML:        rawYML,
			OpsState:             s.opsState,
			Budget:               s.budget,
			RunID:                taskID,
			ClaimEpoch:           claimEpoch,
			RiskTier:             riskTier,
			LaneEstimateUSD:      laneEst,
			Issue:                workflow.GateIssue{Number: int(issue.Number), Title: issue.Title, Body: issue.Body, Labels: issue.Labels, AuthorLogin: authorLogin, AuthorPermission: authorPerm},
			Blockers:             blockers,
			ActiveClaims:         activeClaims,
			LabelActors:          labelActors,
			ExpectedSnapshotHash: expectedSnap,
		},
	}, nil
}

func (s *Service) loadDefaultBranchFactoryYML(ctx context.Context, repo forge.RepoID, ref string) ([]byte, error) {
	raw, err := s.gitForge.GetFileContent(ctx, repo, "factory.yml", ref)
	if err != nil {
		if isForgeNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return raw, nil
}

func (s *Service) previewRepoConfig(repoFullName string, rawYML []byte) config.RepoConfig {
	if len(rawYML) == 0 {
		return s.defaultRepoCfg
	}
	parsed, err := config.ParseRepoConfig(rawYML)
	if err != nil {
		return s.defaultRepoCfg
	}
	clamped, err := config.ClampRepoConfig(s.daemonCfg, repoFullName, parsed)
	if err != nil {
		return s.defaultRepoCfg
	}
	return clamped
}

func (s *Service) resolveGateBlockers(
	ctx context.Context,
	repo forge.RepoID,
	issueNum int64,
	contract *workflow.TaskContract,
) ([]workflow.GateBlocker, []string, error) {
	selfRef := forge.BlockerRef{Repo: repo, IssueNumber: issueNum}
	byIssue, err := s.workTracker.ListBlockedBy(ctx, repo, []forge.BlockerRef{selfRef})
	if err != nil {
		return nil, nil, err
	}

	mergedRefs := collectUniqueBlockerRefs(repo, byIssue[selfRef], contract)
	gateBlockers := make([]workflow.GateBlocker, 0, len(mergedRefs))
	blockerStrings := make([]string, 0, len(mergedRefs))
	for _, ref := range mergedRefs {
		gb, canonical, err := s.inspectSingleBlocker(ctx, ref)
		if err != nil {
			return nil, nil, err
		}
		gateBlockers = append(gateBlockers, gb)
		blockerStrings = append(blockerStrings, canonical)
	}
	return gateBlockers, blockerStrings, nil
}

func collectUniqueBlockerRefs(defaultRepo forge.RepoID, native []forge.BlockerRef, contract *workflow.TaskContract) []forge.BlockerRef {
	seen := make(map[string]struct{})
	var out []forge.BlockerRef
	add := func(ref forge.BlockerRef) {
		if ref.Repo.Owner == "" || ref.Repo.Name == "" {
			ref.Repo = defaultRepo
		}
		key := fmt.Sprintf("%s#%d", strings.ToLower(ref.Repo.String()), ref.IssueNumber)
		if _, ok := seen[key]; !ok && ref.IssueNumber > 0 {
			seen[key] = struct{}{}
			out = append(out, ref)
		}
	}
	for _, r := range native {
		add(r)
	}
	if contract != nil {
		for _, c := range contract.BlockedBy {
			r := defaultRepo
			if c.Repo != "" {
				if parsed, err := forge.ParseRepoID(c.Repo); err == nil {
					r = parsed
				}
			}
			add(forge.BlockerRef{Repo: r, IssueNumber: int64(c.IssueNumber)})
		}
	}
	return out
}

func (s *Service) inspectSingleBlocker(ctx context.Context, ref forge.BlockerRef) (workflow.GateBlocker, string, error) {
	canonical := fmt.Sprintf("%s#%d", ref.Repo.String(), ref.IssueNumber)
	closed := strings.EqualFold(strings.TrimSpace(ref.State), "closed")
	if !closed {
		bIssue, err := s.workTracker.GetIssue(ctx, ref.Repo, ref.IssueNumber)
		if err == nil {
			closed = strings.EqualFold(strings.TrimSpace(bIssue.State), "closed")
		} else if !isForgeNotFound(err) {
			return workflow.GateBlocker{}, "", err
		}
	}
	var taskState workflow.State
	var hasOpenPR bool
	if bt, err := s.backend.GetTaskByIssue(ctx, ref.Repo.String(), ref.IssueNumber); err == nil {
		taskState = bt.Status
		hasOpenPR = bt.PRNumber != nil && !closed
	}
	return workflow.GateBlocker{
		Repo:        ref.Repo.String(),
		IssueNumber: int(ref.IssueNumber),
		Closed:      closed,
		TaskState:   taskState,
		HasOpenPR:   hasOpenPR,
	}, canonical, nil
}

func (s *Service) resolveOtherActiveClaims(ctx context.Context, repo string, selfIssue int64) ([]workflow.ActiveClaim, error) {
	claims, err := s.backend.ListActiveClaims(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := make([]workflow.ActiveClaim, 0, len(claims))
	for _, c := range claims {
		if c.IssueNumber == selfIssue {
			continue
		}
		out = append(out, workflow.ActiveClaim{
			TaskID:      fmt.Sprintf("%s#%d", c.Repo, c.IssueNumber),
			OwningPaths: c.OwningPaths,
		})
	}
	return out, nil
}

func (s *Service) resolveLabelActors(ctx context.Context, repo forge.RepoID, issueNum int64) ([]workflow.LabelActorEvent, error) {
	timeline, err := s.workTracker.ListIssueTimeline(ctx, repo, issueNum)
	if err != nil {
		return nil, err
	}
	permCache := make(map[string]forge.PermissionLevel)
	byLabel := make(map[string]workflow.LabelActorEvent)
	for _, ev := range timeline {
		if ev.Event != "labeled" || strings.TrimSpace(ev.Label) == "" {
			continue
		}
		login := strings.TrimSpace(ev.Actor.Login)
		isApp := s.isTrustedApp(login)
		var perm forge.PermissionLevel
		if !isApp && login != "" {
			perm, err = s.lookupCachedPerm(ctx, repo, login, permCache)
			if err != nil {
				return nil, err
			}
		}
		key := strings.ToLower(strings.TrimSpace(ev.Label))
		byLabel[key] = workflow.LabelActorEvent{
			Label:        ev.Label,
			ActorLogin:   login,
			Permission:   workflow.ActorPermission(perm),
			IsFactoryApp: isApp,
		}
	}
	out := make([]workflow.LabelActorEvent, 0, len(byLabel))
	for _, ev := range byLabel {
		out = append(out, ev)
	}
	return out, nil
}

func (s *Service) lookupCachedPerm(
	ctx context.Context,
	repo forge.RepoID,
	login string,
	cache map[string]forge.PermissionLevel,
) (forge.PermissionLevel, error) {
	key := strings.ToLower(login)
	if perm, ok := cache[key]; ok {
		return perm, nil
	}
	perm, err := s.gitForge.GetUserPermission(ctx, repo, login)
	if err != nil {
		return forge.PermissionNone, err
	}
	cache[key] = perm
	return perm, nil
}

func (s *Service) handleRejectedDispatch(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	prep dispatchInputs,
	gateRes workflow.DispatchGateResult,
	gateErr error,
	occurredAt time.Time,
) error {
	if gateRes.Blocked {
		return s.persistBlockedState(ctx, repo, issue, existing, prep, gateRes.SnapshotHash, occurredAt)
	}
	if gateRes.QueuedOverlap {
		return s.persistQueuedState(ctx, repo, issue, existing, prep.contract, gateRes.SnapshotHash, occurredAt)
	}
	if gateRes.FailedStep == 2 {
		if st, stErr := s.opsState.State(ctx); stErr == nil && st == core.DaemonStatePaused {
			_ = s.notifier.NotifyPaused(ctx, "dispatch halted because factoryd is paused")
		}
		return nil
	}
	errClass := workflow.ClassifyError(gateErr)
	if errClass == workflow.ErrorClassTransientInfra {
		return gateErr
	}
	if errClass == workflow.ErrorClassTerminalPolicy {
		return s.handleTerminalDispatchRejection(ctx, repo, issue, existing, gateErr, occurredAt)
	}
	return s.handleDeterministicDispatchRejection(ctx, repo, issue, gateRes, gateErr)
}

func (s *Service) persistBlockedState(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	prep dispatchInputs,
	snapHash string,
	occurredAt time.Time,
) error {
	taskID, epoch, _ := taskIdentityForDispatch(repo.String(), issue.Number, existing)
	if existing == nil || existing.Status == workflow.StateAwaitingReady {
		if existing != nil {
			if _, err := workflow.Transition(existing.Status, workflow.EventReadyAppliedBlocked, workflow.TransitionContext{ClaimEpoch: epoch}); err != nil {
				return err
			}
		}
		_, err := s.backend.UpsertTask(ctx, durable.Task{
			TaskID:            taskID,
			Repo:              repo.String(),
			IssueNumber:       issue.Number,
			Status:            workflow.StateBlocked,
			PendingLane:       workflow.OriginLaneWriter,
			OriginLane:        workflow.OriginLaneWriter,
			ClaimEpoch:        epoch,
			BlockedByIssues:   prep.blockerRefs,
			IssueSnapshotHash: &snapHash,
			LastEventAt:       optionalTimePtr(occurredAt),
		})
		return err
	}
	if existing.Status == workflow.StateBlocked {
		_, err := s.backend.TransitionTaskCAS(ctx, existing.TaskID, existing.ClaimEpoch, durable.TaskUpdate{
			BlockedByIssues:   &prep.blockerRefs,
			IssueSnapshotHash: &snapHash,
			LastEventAt:       optionalTimePtr(occurredAt),
		})
		return err
	}
	return nil
}

func (s *Service) persistQueuedState(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	_ *workflow.TaskContract,
	snapHash string,
	occurredAt time.Time,
) error {
	taskID, epoch, _ := taskIdentityForDispatch(repo.String(), issue.Number, existing)
	pendingLane := workflow.OriginLaneWriter
	if existing != nil && existing.PendingLane != "" {
		pendingLane = existing.PendingLane
	}
	if existing == nil {
		_, err := s.backend.UpsertTask(ctx, durable.Task{
			TaskID:            taskID,
			Repo:              repo.String(),
			IssueNumber:       issue.Number,
			Status:            workflow.StateQueued,
			PendingLane:       pendingLane,
			OriginLane:        workflow.OriginLaneWriter,
			ClaimEpoch:        epoch,
			IssueSnapshotHash: &snapHash,
			LastEventAt:       optionalTimePtr(occurredAt),
		})
		return err
	}
	if existing.Status == workflow.StateQueued {
		return nil
	}
	ev := workflow.EventReadyAppliedGatePassed
	if existing.Status == workflow.StateBlocked {
		ev = workflow.EventBlockersResolvedGatePassed
	}
	tr, err := workflow.Transition(existing.Status, ev, workflow.TransitionContext{
		ClaimEpoch:  existing.ClaimEpoch,
		OriginLane:  existing.OriginLane,
		PendingLane: pendingLane,
	})
	if err != nil {
		return err
	}
	empty := []string{}
	_, err = s.backend.TransitionTaskCAS(ctx, existing.TaskID, existing.ClaimEpoch, durable.TaskUpdate{
		Status:            &tr.To,
		PendingLane:       &tr.PendingLane,
		BlockedByIssues:   &empty,
		IssueSnapshotHash: &snapHash,
		LastEventAt:       optionalTimePtr(occurredAt),
	})
	return err
}

func (s *Service) handleTerminalDispatchRejection(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	gateErr error,
	occurredAt time.Time,
) error {
	_ = s.workTracker.RemoveLabel(ctx, repo, issue.Number, workflow.LabelReady)
	msg := fmt.Sprintf("%s\n**Dispatch halted (`terminal_policy`):** %s", statusMarker, gateErr.Error())
	_, _ = s.workTracker.UpsertMarkerComment(ctx, repo, issue.Number, statusMarker, msg)

	taskID, epoch, _ := taskIdentityForDispatch(repo.String(), issue.Number, existing)
	if existing != nil {
		st := workflow.StateFailed
		_, _ = s.backend.TransitionTaskCAS(ctx, taskID, epoch, durable.TaskUpdate{
			Status:      &st,
			LastEventAt: optionalTimePtr(occurredAt),
		})
	}
	_ = s.notifier.Notify(ctx, Notification{
		Event:   NotifyEventFailed,
		Repo:    repo.String(),
		TaskID:  taskID,
		Issue:   issue.Number,
		Title:   fmt.Sprintf("Dispatch rejected for %s#%d", repo.String(), issue.Number),
		Message: gateErr.Error(),
	})
	return nil
}

func (s *Service) handleDeterministicDispatchRejection(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	gateRes workflow.DispatchGateResult,
	gateErr error,
) error {
	if gateRes.FailedStep == 8 {
		body := fmt.Sprintf("%s\n**Invalid `/factory.yml` on default branch:** %s", configErrorMarker, gateErr.Error())
		_, _ = s.workTracker.UpsertMarkerComment(ctx, repo, issue.Number, configErrorMarker, body)
		return nil
	}
	if gateRes.FailedStep == 5 {
		body := fmt.Sprintf("%s\n**Task contract validation failed:** %s", statusMarker, gateErr.Error())
		_, _ = s.workTracker.UpsertMarkerComment(ctx, repo, issue.Number, statusMarker, body)
	}
	return nil
}

func (s *Service) claimAndDispatchTask(
	ctx context.Context,
	repo forge.RepoID,
	issue forge.Issue,
	existing *durable.Task,
	prep dispatchInputs,
	gateRes workflow.DispatchGateResult,
	occurredAt time.Time,
) error {
	taskID, epoch, _ := taskIdentityForDispatch(repo.String(), issue.Number, existing)
	pendingLane := workflow.OriginLaneWriter
	originLane := workflow.OriginLaneWriter
	round := 1
	if existing != nil {
		if existing.PendingLane != "" {
			pendingLane = existing.PendingLane
		}
		if existing.OriginLane != "" {
			originLane = existing.OriginLane
		}
		if existing.ReviewRounds > 0 {
			round = existing.ReviewRounds + 1
		}
	}

	tr, err := workflow.Transition(workflow.StateQueued, workflow.EventCapacityReserved, workflow.TransitionContext{
		ClaimEpoch:  epoch,
		PendingLane: pendingLane,
		OriginLane:  originLane,
	})
	if err != nil {
		return err
	}

	branchName := resolveTaskBranchName(existing, issue, gateRes.Contract)
	baseBranch := resolveBaseBranchName(durable.Task{}, prep.repoMeta)
	runID, err := agentruntime.FormatCanonicalRunID(repo.String(), issue.Number, int(epoch), round, config.Lane(tr.OriginLane), 1)
	if err != nil {
		runID = agentruntime.CanonicalRunID(s.nextID("run"))
	}
	runIDStr := runID.String()
	claimID := s.nextID("claim")

	req, err := buildClaimRequest(existing, taskID, repo.String(), issue.Number, tr, epoch, gateRes, branchName, baseBranch, runIDStr, claimID, round, occurredAt)
	if err != nil {
		return err
	}
	s.syncIssueLabels(ctx, repo, issue.Number, tr.AddLabels, tr.RemoveLabels)
	_, err = s.backend.ClaimAndEnqueue(ctx, req)
	if err != nil {
		s.syncIssueLabels(ctx, repo, issue.Number, nil, tr.AddLabels)
		if errors.Is(err, durable.ErrOwningPathsConflict) {
			return s.persistQueuedState(ctx, repo, issue, existing, gateRes.Contract, gateRes.SnapshotHash, occurredAt)
		}
		if errors.Is(err, ErrClaimAlreadyActive) || errors.Is(err, durable.ErrClaimEpochMismatch) {
			return nil
		}
		return err
	}
	return nil
}

func buildClaimRequest(
	existing *durable.Task,
	taskID, repo string,
	issueNum int64,
	tr workflow.TransitionResult,
	epoch int64,
	gateRes workflow.DispatchGateResult,
	branchName, baseBranch, runID, claimID string,
	round int,
	occurredAt time.Time,
) (durable.ClaimAndEnqueueRequest, error) {
	configSnapshot, err := config.MarshalRepoConfigSnapshot(gateRes.RepoConfig)
	if err != nil {
		return durable.ClaimAndEnqueueRequest{}, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "claim_config_snapshot_failed", "failed to snapshot effective /factory.yml on claim", err)
	}
	owningPaths := []string{}
	if gateRes.Contract != nil {
		owningPaths = gateRes.Contract.OwningPaths
	}
	task := durable.Task{
		TaskID:            taskID,
		Repo:              repo,
		IssueNumber:       issueNum,
		Status:            tr.To,
		PendingLane:       tr.PendingLane,
		OriginLane:        tr.OriginLane,
		ClaimEpoch:        epoch,
		BlockedByIssues:   []string{},
		BranchName:        &branchName,
		BaseBranch:        &baseBranch,
		ActiveRunID:       &runID,
		IssueSnapshotHash: &gateRes.SnapshotHash,
		LastEventAt:       optionalTimePtr(occurredAt),
	}
	req := durable.ClaimAndEnqueueRequest{
		Task:        task,
		ClaimID:     claimID,
		OwningPaths: owningPaths,
		JobArgs: EpisodeJobArgs{
			TaskID:             taskID,
			Repo:               repo,
			IssueNumber:        issueNum,
			ClaimID:            claimID,
			ClaimEpoch:         epoch,
			Lane:               tr.OriginLane,
			Round:              round,
			SnapshotHash:       gateRes.SnapshotHash,
			OwningPaths:        owningPaths,
			ConfigSnapshotJSON: append([]byte(nil), configSnapshot...),
		},
	}
	if existing != nil {
		req.ExpectedEpoch = &epoch
		empty := []string{}
		req.TaskUpdate = &durable.TaskUpdate{
			Status:            &tr.To,
			PendingLane:       &tr.PendingLane,
			OriginLane:        &tr.OriginLane,
			BlockedByIssues:   &empty,
			BranchName:        &branchName,
			BaseBranch:        &baseBranch,
			ActiveRunID:       &runID,
			IssueSnapshotHash: &gateRes.SnapshotHash,
			LastEventAt:       optionalTimePtr(occurredAt),
		}
	}
	return req, nil
}

func (s *Service) tryWakeQueuedTasks(ctx context.Context, repo forge.RepoID) {
	queued, err := s.backend.ListQueuedTasks(ctx, repo.String())
	if err != nil || len(queued) == 0 {
		return
	}
	for _, task := range queued {
		issue, getErr := s.workTracker.GetIssue(ctx, repo, task.IssueNumber)
		if getErr != nil {
			continue
		}
		if !hasLabelFold(issue.Labels, workflow.LabelReady) || strings.EqualFold(issue.State, "closed") {
			continue
		}
		_ = s.evaluateAndDispatchIssue(ctx, repo, issue, &task, time.Time{})
	}
}

func (s *Service) loadTaskCheckStale(
	ctx context.Context,
	repo string,
	issueNum int64,
	occurredAt time.Time,
) (durable.Task, bool, bool, error) {
	task, err := s.backend.GetTaskByIssue(ctx, repo, issueNum)
	if errors.Is(err, durable.ErrTaskNotFound) {
		return durable.Task{}, false, false, nil
	}
	if err != nil {
		return durable.Task{}, false, false, err
	}
	if task.LastEventAt != nil && !occurredAt.IsZero() && occurredAt.Before(*task.LastEventAt) {
		return task, true, true, nil
	}
	return task, true, false, nil
}

func (s *Service) hasWriteAccess(ctx context.Context, repo forge.RepoID, login string) (bool, error) {
	trimmed := strings.TrimSpace(login)
	if trimmed == "" {
		return false, nil
	}
	if s.isTrustedApp(trimmed) {
		return true, nil
	}
	perm, err := s.gitForge.GetUserPermission(ctx, repo, trimmed)
	if err != nil {
		return false, err
	}
	return perm.HasWriteAccess(), nil
}

func (s *Service) syncIssueLabels(ctx context.Context, repo forge.RepoID, issueNum int64, addLabels, removeLabels []string) {
	if len(addLabels) > 0 {
		_ = s.workTracker.AddLabels(ctx, repo, issueNum, addLabels)
	}
	for _, lbl := range removeLabels {
		_ = s.workTracker.RemoveLabel(ctx, repo, issueNum, lbl)
	}
}

func taskIdentityForDispatch(repo string, issueNum int64, existing *durable.Task) (taskID string, claimEpoch int64, snapHash string) {
	if existing != nil {
		return existing.TaskID, existing.ClaimEpoch, stringValue(existing.IssueSnapshotHash)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", strings.ToLower(repo), issueNum)))
	return "task-" + hex.EncodeToString(sum[:8]), 0, ""
}

func resolveTaskBranchName(existing *durable.Task, issue forge.Issue, contract *workflow.TaskContract) string {
	if existing != nil && existing.BranchName != nil && strings.TrimSpace(*existing.BranchName) != "" {
		return strings.TrimSpace(*existing.BranchName)
	}
	ct := "task"
	if contract != nil && contract.ChangeType != "" {
		ct = contract.ChangeType
	}
	return workflow.BuildBranchName(int(issue.Number), ct, issue.Title)
}

func defaultLaneEstimateUSD(lane config.Lane) float64 {
	switch lane {
	case config.LaneIntake:
		return 0.50
	case config.LaneReviewer, config.LanePRReview, config.LaneCritic:
		return 1.00
	case config.LaneRebase:
		return 1.50
	case config.LaneCIFix, config.LaneRevise:
		return 2.50
	case config.LaneWriter:
		return 5.00
	default:
		return 5.00
	}
}

func estimateLaneBudget(daemonCfg config.DaemonConfig, repoCfg config.RepoConfig, lane config.Lane, riskTier string) float64 {
	taskCap := pickRiskTierBudget(daemonCfg.Budgets.DefaultMaxCostUSDPerTask, riskTier)
	repoTaskCap := pickRiskTierBudget(repoCfg.Execution.Budgets.MaxCostUSDPerTask, riskTier)
	if repoTaskCap > 0 && (taskCap == 0 || repoTaskCap < taskCap) {
		taskCap = repoTaskCap
	}
	laneEst := defaultLaneEstimateUSD(lane)
	if taskCap <= 0 {
		if laneEst > 0 {
			return laneEst
		}
		return defaultPreflight
	}
	if laneEst > 0 && laneEst < taskCap {
		return laneEst
	}
	return taskCap
}

func shouldCancelOnReadyMissing(st workflow.State) bool {
	return workflow.IsActiveEpisode(st) ||
		st == workflow.StateBlocked ||
		st == workflow.StateQueued ||
		st == workflow.StateNeedsHumanInput
}

func isTerminalReopenable(st workflow.State) bool {
	return st == workflow.StateFailed || st == workflow.StateCancelled || st == workflow.StateNeedsAttention
}

func isFailingCIConclusion(checkConc, statusState string) bool {
	switch strings.ToLower(strings.TrimSpace(checkConc)) {
	case "failure", "timed_out", "action_required", "startup_failure":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(statusState)) {
	case "failure", "error":
		return true
	}
	return false
}

func isFactoryMarkerComment(body string) bool {
	return strings.Contains(body, statusMarker) ||
		strings.Contains(body, configErrorMarker) ||
		strings.Contains(body, "<!-- factory-review:v1 -->")
}

func optionalTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func stringValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
