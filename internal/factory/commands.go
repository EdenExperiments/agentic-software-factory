package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	needsHumanPrefix           = "needs_human_input:"
	clarificationArtifactName  = "needs-clarification.json"
	clarificationCommentHeader = "**Clarification / approval needed:**"
)

// SlashCommandAuditOutcome classifies the disposition of a received slash command.
type SlashCommandAuditOutcome string

const (
	AuditOutcomeAccepted            SlashCommandAuditOutcome = "accepted"
	AuditOutcomeRejectedBot         SlashCommandAuditOutcome = "rejected_bot"
	AuditOutcomeRejectedPermission  SlashCommandAuditOutcome = "rejected_permission"
	AuditOutcomeRejectedStaleEpoch  SlashCommandAuditOutcome = "rejected_stale_epoch"
	AuditOutcomeIgnoredTaskNotFound SlashCommandAuditOutcome = "ignored_task_not_found"
	AuditOutcomeIgnoredInvalidState SlashCommandAuditOutcome = "ignored_invalid_state"
	AuditOutcomeIgnoredStaleEvent   SlashCommandAuditOutcome = "ignored_stale_event"
	AuditOutcomeError               SlashCommandAuditOutcome = "error"
)

// SlashCommandAuditEntry captures an auditable record for every collaborator slash command.
type SlashCommandAuditEntry struct {
	Repo        string                   `json:"repo"`
	TaskID      string                   `json:"task_id,omitempty"`
	IssueNumber int64                    `json:"issue_number,omitempty"`
	PRNumber    int64                    `json:"pr_number,omitempty"`
	CommentID   int64                    `json:"comment_id,omitempty"`
	Command     string                   `json:"command"`
	Args        string                   `json:"args,omitempty"`
	Actor       string                   `json:"actor,omitempty"`
	Permission  forge.PermissionLevel    `json:"permission,omitempty"`
	FromState   workflow.State           `json:"from_state,omitempty"`
	ToState     workflow.State           `json:"to_state,omitempty"`
	FromEpoch   int64                    `json:"from_epoch,omitempty"`
	ToEpoch     int64                    `json:"to_epoch,omitempty"`
	Outcome     SlashCommandAuditOutcome `json:"outcome"`
	Reason      string                   `json:"reason,omitempty"`
	OccurredAt  time.Time                `json:"occurred_at"`
}

// SlashCommandAuditor receives structured audit records for processed slash commands.
type SlashCommandAuditor interface {
	RecordSlashCommand(ctx context.Context, entry SlashCommandAuditEntry)
}

// ClarificationRequest describes a structured needs_human_input prompt recorded when
// an episode pauses cleanly for human clarification or lightweight triage approval.
type ClarificationRequest struct {
	Reason    string   `json:"reason"`
	Questions []string `json:"questions,omitempty"`
}

// FormatClarificationComment formats a deterministic, marker-anchored clarification prompt.
func FormatClarificationComment(req ClarificationRequest) string {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "Human clarification is required before continuing."
	}
	var b strings.Builder
	b.WriteString(statusMarker)
	b.WriteByte('\n')
	b.WriteString(clarificationCommentHeader)
	b.WriteByte(' ')
	b.WriteString(reason)
	for _, q := range req.Questions {
		trimmed := strings.TrimSpace(q)
		if trimmed == "" {
			continue
		}
		b.WriteString("\n- ")
		b.WriteString(trimmed)
	}
	return b.String()
}

func extractNeedsHumanInput(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < len(needsHumanPrefix) {
		return "", false
	}
	if !strings.EqualFold(trimmed[:len(needsHumanPrefix)], needsHumanPrefix) {
		return "", false
	}
	msg := strings.TrimSpace(trimmed[len(needsHumanPrefix):])
	if msg == "" {
		msg = "Agent requested human clarification."
	}
	return msg, true
}

// HandleSlashCommand implements ingress.SlashCommandSink by routing authorized
// structured commands through the standard Service.Emit entrypoint.
func (s *Service) HandleSlashCommand(ctx context.Context, cmd ingress.SlashCommand) error {
	if s == nil {
		return errors.New("factory service is nil")
	}
	return s.Emit(ctx, cmd.ToDomainEvent())
}

func (s *Service) handleSlashCommandEvent(ctx context.Context, event ingress.DomainEvent) error {
	if event.Command == nil {
		return nil
	}
	return s.executeSlashCommand(
		ctx,
		event,
		string(event.Command.Name),
		event.Command.RawArgs,
		event.Command.Permission,
		true,
	)
}

func (s *Service) executeSlashCommand(
	ctx context.Context,
	event ingress.DomainEvent,
	cmd, rawArgs string,
	preAuthPerm forge.PermissionLevel,
	hasPreAuthPerm bool,
) error {
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	baseAudit := newBaseCommandAudit(event, cmd, rawArgs, s.clock.Now().UTC())

	if s.isBotActor(event.Actor) || strings.EqualFold(strings.TrimSpace(event.Actor.Type), "Bot") {
		baseAudit.Outcome = AuditOutcomeRejectedBot
		baseAudit.Reason = "bot actors cannot execute slash commands"
		s.recordCommandAudit(ctx, baseAudit)
		return nil
	}

	perm, allowed, err := s.resolveCommandPermission(ctx, event, preAuthPerm, hasPreAuthPerm)
	baseAudit.Permission = perm
	if err != nil {
		baseAudit.Outcome = AuditOutcomeError
		baseAudit.Reason = err.Error()
		s.recordCommandAudit(ctx, baseAudit)
		return err
	}
	if !allowed {
		baseAudit.Outcome = AuditOutcomeRejectedPermission
		baseAudit.Reason = "actor permission is below write"
		s.recordCommandAudit(ctx, baseAudit)
		return nil
	}

	task, ok, err := s.findTaskForCommentEvent(ctx, event)
	if err != nil {
		baseAudit.Outcome = AuditOutcomeError
		baseAudit.Reason = err.Error()
		s.recordCommandAudit(ctx, baseAudit)
		return err
	}
	if !ok {
		baseAudit.Outcome = AuditOutcomeIgnoredTaskNotFound
		baseAudit.Reason = "no tracked task for comment target"
		s.recordCommandAudit(ctx, baseAudit)
		return nil
	}

	baseAudit.TaskID = task.TaskID
	baseAudit.IssueNumber = task.IssueNumber
	baseAudit.FromState = task.Status
	baseAudit.FromEpoch = task.ClaimEpoch
	if task.LastEventAt != nil && !event.OccurredAt.IsZero() && event.OccurredAt.Before(*task.LastEventAt) {
		baseAudit.Outcome = AuditOutcomeIgnoredStaleEvent
		baseAudit.Reason = "event timestamp precedes task last_event_at"
		s.recordCommandAudit(ctx, baseAudit)
		return nil
	}

	return s.dispatchAuthorizedCommand(ctx, event, task, cmd, baseAudit)
}

func (s *Service) resolveCommandPermission(
	ctx context.Context,
	event ingress.DomainEvent,
	preAuthPerm forge.PermissionLevel,
	hasPreAuthPerm bool,
) (forge.PermissionLevel, bool, error) {
	if hasPreAuthPerm && preAuthPerm != "" {
		return preAuthPerm, preAuthPerm.HasWriteAccess(), nil
	}
	login := strings.TrimSpace(event.Actor.Login)
	if login == "" {
		return forge.PermissionNone, false, nil
	}
	perm, err := s.gitForge.GetUserPermission(ctx, event.Repo, login)
	if err != nil {
		return forge.PermissionNone, false, err
	}
	return perm, perm.HasWriteAccess(), nil
}

func (s *Service) dispatchAuthorizedCommand(
	ctx context.Context,
	event ingress.DomainEvent,
	task durable.Task,
	cmd string,
	audit SlashCommandAuditEntry,
) error {
	switch cmd {
	case string(ingress.SlashCommandStop):
		return s.handleStopCommandAudited(ctx, event, task, audit)
	case string(ingress.SlashCommandRetry):
		return s.handleRetryCommandAudited(ctx, event, task, audit)
	case string(ingress.SlashCommandApprove):
		return s.handleApproveCommandAudited(ctx, event, task, audit)
	case "rebase":
		return s.handleRebaseCommand(ctx, event.Repo, task, event.OccurredAt)
	default:
		audit.Outcome = AuditOutcomeIgnoredInvalidState
		audit.Reason = "unsupported slash command"
		s.recordCommandAudit(ctx, audit)
		return nil
	}
}

func (s *Service) handleStopCommandAudited(
	ctx context.Context,
	event ingress.DomainEvent,
	task durable.Task,
	audit SlashCommandAuditEntry,
) error {
	updated, stopped, err := s.applyReadyRemovedOrStopResult(ctx, event.Repo, task, workflow.EventStopRequested, event.OccurredAt)
	if err != nil {
		s.recordCommandFailureAudit(ctx, audit, err)
		return err
	}
	if !stopped {
		audit.Outcome = AuditOutcomeIgnoredInvalidState
		audit.Reason = fmt.Sprintf("stop is not valid from state %s", task.Status)
		s.recordCommandAudit(ctx, audit)
		return nil
	}
	audit.Outcome = AuditOutcomeAccepted
	audit.ToState = updated.Status
	audit.ToEpoch = updated.ClaimEpoch
	s.recordCommandAudit(ctx, audit)
	return nil
}

func (s *Service) handleRetryCommandAudited(
	ctx context.Context,
	event ingress.DomainEvent,
	task durable.Task,
	audit SlashCommandAuditEntry,
) error {
	if !isTerminalReopenable(task.Status) {
		audit.Outcome = AuditOutcomeIgnoredInvalidState
		audit.Reason = fmt.Sprintf("retry is not valid from state %s", task.Status)
		s.recordCommandAudit(ctx, audit)
		return nil
	}
	updated, err := s.transitionToQueuedForRetry(ctx, event.Repo, task, workflow.OriginLaneWriter, event.OccurredAt)
	if err != nil {
		s.recordCommandFailureAudit(ctx, audit, err)
		return err
	}
	audit.Outcome = AuditOutcomeAccepted
	audit.ToState = updated.Status
	audit.ToEpoch = updated.ClaimEpoch
	s.recordCommandAudit(ctx, audit)
	return s.reenterDispatchAfterRetry(ctx, event.Repo, &updated, event.OccurredAt)
}

func (s *Service) handleApproveCommandAudited(
	ctx context.Context,
	event ingress.DomainEvent,
	task durable.Task,
	audit SlashCommandAuditEntry,
) error {
	if task.Status != workflow.StateNeedsHumanInput {
		audit.Outcome = AuditOutcomeIgnoredInvalidState
		audit.Reason = fmt.Sprintf("approve is only valid from %s, got %s", workflow.StateNeedsHumanInput, task.Status)
		s.recordCommandAudit(ctx, audit)
		return nil
	}
	updated, err := s.transitionFromHumanInput(ctx, event.Repo, task, true, event.OccurredAt)
	if err != nil {
		s.recordCommandFailureAudit(ctx, audit, err)
		return err
	}
	audit.Outcome = AuditOutcomeAccepted
	audit.ToState = updated.Status
	audit.ToEpoch = updated.ClaimEpoch
	s.recordCommandAudit(ctx, audit)
	return s.reenterDispatchAfterResume(ctx, event.Repo, &updated, event.OccurredAt)
}

func (s *Service) recordCommandFailureAudit(ctx context.Context, audit SlashCommandAuditEntry, err error) {
	if errors.Is(err, durable.ErrClaimEpochMismatch) {
		audit.Outcome = AuditOutcomeRejectedStaleEpoch
		audit.Reason = err.Error()
		s.recordCommandAudit(ctx, audit)
		return
	}
	audit.Outcome = AuditOutcomeError
	audit.Reason = err.Error()
	s.recordCommandAudit(ctx, audit)
}

func (s *Service) recordCommandAudit(ctx context.Context, entry SlashCommandAuditEntry) {
	if entry.Outcome == AuditOutcomeAccepted {
		s.logInfo(ctx, "slash command accepted",
			"repo", entry.Repo,
			"task_id", entry.TaskID,
			"issue", entry.IssueNumber,
			"command", entry.Command,
			"actor", entry.Actor,
			"permission", string(entry.Permission),
			"from_state", string(entry.FromState),
			"to_state", string(entry.ToState),
			"from_epoch", entry.FromEpoch,
			"to_epoch", entry.ToEpoch,
		)
	} else {
		s.logWarn(ctx, "slash command not applied",
			"repo", entry.Repo,
			"task_id", entry.TaskID,
			"issue", entry.IssueNumber,
			"command", entry.Command,
			"actor", entry.Actor,
			"permission", string(entry.Permission),
			"from_state", string(entry.FromState),
			"outcome", string(entry.Outcome),
			"reason", entry.Reason,
		)
	}
	if s.commandAuditor != nil {
		s.commandAuditor.RecordSlashCommand(ctx, entry)
	}
}

func (s *Service) persistClarificationArtifact(ctx context.Context, st *episodeState, req ClarificationRequest) {
	if s.artifacts == nil || st.currentRunID == "" {
		return
	}
	payload, err := json.MarshalIndent(map[string]any{
		"task_id":      st.task.TaskID,
		"run_id":       st.currentRunID,
		"claim_epoch":  st.task.ClaimEpoch,
		"issue_number": st.issue.Number,
		"reason":       strings.TrimSpace(req.Reason),
		"questions":    req.Questions,
		"paused_at":    s.clock.Now().UTC(),
	}, "", "  ")
	if err != nil {
		return
	}
	_ = s.artifacts.WriteArtifact(ctx, st.repo.String(), st.currentRunID, clarificationArtifactName, payload)
}

func newBaseCommandAudit(event ingress.DomainEvent, cmd, rawArgs string, now time.Time) SlashCommandAuditEntry {
	occurred := event.OccurredAt
	if occurred.IsZero() {
		occurred = now
	}
	return SlashCommandAuditEntry{
		Repo:        event.Repo.String(),
		IssueNumber: event.IssueNumber,
		PRNumber:    event.PRNumber,
		CommentID:   event.CommentID,
		Command:     cmd,
		Args:        rawArgs,
		Actor:       strings.TrimSpace(event.Actor.Login),
		FromEpoch:   0,
		OccurredAt:  occurred.UTC(),
	}
}

func parseCommentSlashCommand(body string) (cmd, rawArgs string, ok bool) {
	if parsed, found := ingress.ParseSlashCommand(body); found {
		return string(parsed.Name), parsed.RawArgs, true
	}
	line, found := ingress.FindCommandLine(body, func(c string) bool {
		return c == "rebase"
	})
	if !found {
		return "", "", false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", "", false
	}
	if len(fields) > 2 {
		rawArgs = strings.Join(fields[2:], " ")
	}
	return strings.ToLower(fields[1]), rawArgs, true
}
