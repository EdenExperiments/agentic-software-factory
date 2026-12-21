package factory_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type recordingCommandAuditor struct {
	mu      sync.Mutex
	entries []factory.SlashCommandAuditEntry
}

func (r *recordingCommandAuditor) RecordSlashCommand(_ context.Context, entry factory.SlashCommandAuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
}

func (r *recordingCommandAuditor) Entries() []factory.SlashCommandAuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.entries)
}

type seedJobArgs struct{}

func (seedJobArgs) Kind() string { return "seed" }

type staleEpochOnceBackend struct {
	factory.Backend
	mu        sync.Mutex
	failOnce  bool
	onAttempt func()
}

func (b *staleEpochOnceBackend) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, upd durable.TaskUpdate) (durable.Task, error) {
	b.mu.Lock()
	fail := b.failOnce
	b.failOnce = false
	cb := b.onAttempt
	b.mu.Unlock()
	if cb != nil {
		cb()
	}
	if fail {
		actual := expectedEpoch + 1
		return durable.Task{}, &durable.ClaimEpochMismatchError{
			TaskID:        taskID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	return b.Backend.TransitionTaskCAS(ctx, taskID, expectedEpoch, upd)
}

func TestSlashCommands_PermissionsAuditAndMarkdownFences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	auditor := &recordingCommandAuditor{}
	env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.CommandAuditor = auditor
	})
	env.forge.SetUserPermission(env.repo, "reader", forge.PermissionRead)
	env.forge.SetUserPermission(env.repo, "mod", forge.PermissionMaintain)
	env.forge.SetUserPermission(env.repo, "admin", forge.PermissionAdmin)

	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Auth matrix", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	snap := "snap-hash-1"
	_, err := env.backend.UpsertTask(ctx, durable.Task{
		TaskID:            "task-auth",
		Repo:              env.repo.String(),
		IssueNumber:       iss.Number,
		Status:            workflow.StateNeedsHumanInput,
		PendingLane:       workflow.OriginLaneWriter,
		OriginLane:        workflow.OriginLaneWriter,
		ClaimEpoch:        0,
		IssueSnapshotHash: &snap,
	})
	if err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}

	untrusted := []struct {
		name    string
		actor   forge.User
		body    string
		cmd     *ingress.SlashCommand
		wantOut factory.SlashCommandAuditOutcome
	}{
		{
			name:    "triage_rejected",
			actor:   forge.User{ID: 88, Login: "triager"},
			body:    "/factory stop",
			wantOut: factory.AuditOutcomeRejectedPermission,
		},
		{
			name:    "read_rejected",
			actor:   forge.User{ID: 89, Login: "reader"},
			body:    "/factory approve",
			wantOut: factory.AuditOutcomeRejectedPermission,
		},
		{
			name:    "none_rejected",
			actor:   forge.User{ID: 90, Login: "outsider"},
			body:    "/factory retry",
			wantOut: factory.AuditOutcomeRejectedPermission,
		},
		{
			name:    "bot_rejected",
			actor:   forge.User{ID: 91, Login: "some-bot[bot]", Type: "Bot"},
			body:    "/factory stop",
			wantOut: factory.AuditOutcomeRejectedBot,
		},
		{
			name:  "spoofed_preauth_triage_rejected",
			actor: forge.User{ID: 88, Login: "triager"},
			cmd: &ingress.SlashCommand{
				Name:        ingress.SlashCommandStop,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       forge.User{ID: 88, Login: "triager"},
				Permission:  forge.PermissionTriage,
			},
			wantOut: factory.AuditOutcomeRejectedPermission,
		},
	}

	for _, tc := range untrusted {
		t.Run(tc.name, func(t *testing.T) {
			ev := ingress.DomainEvent{
				Type:        ingress.EventIssueCommentCreated,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       tc.actor,
				CommentBody: tc.body,
				Command:     tc.cmd,
			}
			if err := env.svc.Emit(ctx, ev); err != nil {
				t.Fatalf("Emit %s: %v", tc.name, err)
			}
			got, _ := env.backend.GetTask(ctx, "task-auth")
			if got.Status != workflow.StateNeedsHumanInput || got.ClaimEpoch != 0 {
				t.Fatalf("untrusted %s mutated task: %+v", tc.name, got)
			}
			entries := auditor.Entries()
			last := entries[len(entries)-1]
			if last.Outcome != tc.wantOut {
				t.Fatalf("%s audit outcome = %q, want %q", tc.name, last.Outcome, tc.wantOut)
			}
		})
	}

	// Fenced code block, blockquote, and HTML comment from write user must NOT trigger /factory stop.
	issQueued := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Markdown fences", validIssueBody("pkg/calc/**", ""), []string{"change:feat", workflow.LabelReady})
	if _, err := env.backend.UpsertTask(ctx, durable.Task{
		TaskID:      "task-fences",
		Repo:        env.repo.String(),
		IssueNumber: issQueued.Number,
		Status:      workflow.StateQueued,
		PendingLane: workflow.OriginLaneWriter,
		OriginLane:  workflow.OriginLaneWriter,
		ClaimEpoch:  0,
	}); err != nil {
		t.Fatalf("UpsertTask task-fences: %v", err)
	}
	for _, body := range []string{"```\n/factory stop\n```", "> /factory stop", "<!-- /factory stop -->"} {
		if err := env.svc.Emit(ctx, ingress.DomainEvent{
			Type:        ingress.EventIssueCommentCreated,
			Repo:        env.repo,
			IssueNumber: issQueued.Number,
			Actor:       forge.User{ID: 77, Login: "alice"},
			CommentBody: body,
		}); err != nil {
			t.Fatalf("Emit ignored markdown: %v", err)
		}
	}
	got, _ := env.backend.GetTask(ctx, "task-fences")
	if got.Status != workflow.StateQueued {
		t.Fatalf("markdown-fenced/quoted command unexpectedly changed state to %s", got.Status)
	}
}

func TestSlashCommand_StopFromQueuedBlockedNeedsHuman(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name        string
		initial     workflow.State
		startLabels []string
		wantStopped bool
		wantFinal   workflow.State
		wantOutcome factory.SlashCommandAuditOutcome
		withClaim   bool
	}{
		{
			name:        "stop_from_queued",
			initial:     workflow.StateQueued,
			startLabels: []string{"change:feat", workflow.LabelReady},
			wantStopped: true,
			wantFinal:   workflow.StateCancelled,
			wantOutcome: factory.AuditOutcomeAccepted,
		},
		{
			name:        "stop_from_blocked",
			initial:     workflow.StateBlocked,
			startLabels: []string{"change:feat", workflow.LabelReady},
			wantStopped: true,
			wantFinal:   workflow.StateCancelled,
			wantOutcome: factory.AuditOutcomeAccepted,
		},
		{
			name:        "stop_from_needs_human_input",
			initial:     workflow.StateNeedsHumanInput,
			startLabels: []string{"change:feat", workflow.LabelReady, workflow.LabelNeedsClarification},
			wantStopped: true,
			wantFinal:   workflow.StateCancelled,
			wantOutcome: factory.AuditOutcomeAccepted,
			withClaim:   true,
		},
		{
			name:        "stop_ignored_from_completed",
			initial:     workflow.StateCompleted,
			startLabels: []string{"change:feat"},
			wantStopped: false,
			wantFinal:   workflow.StateCompleted,
			wantOutcome: factory.AuditOutcomeIgnoredInvalidState,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auditor := &recordingCommandAuditor{}
			env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
				scfg.CommandAuditor = auditor
			})
			iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: "+tc.name, validIssueBody("pkg/calc/**", ""), tc.startLabels)
			taskID := "task-" + tc.name
			if tc.withClaim {
				_, err := env.backend.ClaimAndEnqueue(ctx, durable.ClaimAndEnqueueRequest{
					Task: durable.Task{
						TaskID:      taskID,
						Repo:        env.repo.String(),
						IssueNumber: iss.Number,
						Status:      tc.initial,
						PendingLane: workflow.OriginLaneWriter,
						OriginLane:  workflow.OriginLaneWriter,
						ClaimEpoch:  2,
					},
					ClaimID:     "claim-" + tc.name,
					OwningPaths: []string{"pkg/calc/**"},
					JobArgs:     seedJobArgs{},
				})
				if err != nil {
					t.Fatalf("ClaimAndEnqueue: %v", err)
				}
			} else {
				if _, err := env.backend.UpsertTask(ctx, durable.Task{
					TaskID:      taskID,
					Repo:        env.repo.String(),
					IssueNumber: iss.Number,
					Status:      tc.initial,
					PendingLane: workflow.OriginLaneWriter,
					OriginLane:  workflow.OriginLaneWriter,
					ClaimEpoch:  2,
				}); err != nil {
					t.Fatalf("UpsertTask: %v", err)
				}
			}

			err := env.svc.Emit(ctx, ingress.DomainEvent{
				Type:        ingress.EventIssueCommentCreated,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       forge.User{ID: 77, Login: "alice"},
				CommentBody: "/factory stop superseded by #99",
			})
			if err != nil {
				t.Fatalf("Emit stop: %v", err)
			}

			got, _ := env.backend.GetTask(ctx, taskID)
			if got.Status != tc.wantFinal {
				t.Fatalf("status = %s, want %s", got.Status, tc.wantFinal)
			}
			if tc.wantStopped {
				gotIss, _ := env.forge.GetIssue(ctx, env.repo, iss.Number)
				if slices.Contains(gotIss.Labels, workflow.LabelReady) || slices.Contains(gotIss.Labels, workflow.LabelNeedsClarification) {
					t.Fatalf("expected hold/ready labels removed, got %v", gotIss.Labels)
				}
			}
			if tc.withClaim {
				c, _ := env.backend.GetClaim(ctx, "claim-"+tc.name)
				if c.Status != durable.ClaimStatusCancelled {
					t.Fatalf("expected active claim cancelled, got %s", c.Status)
				}
			}
			entries := auditor.Entries()
			if len(entries) != 1 || entries[0].Outcome != tc.wantOutcome || entries[0].Args != "superseded by #99" {
				t.Fatalf("unexpected audit entries: %+v", entries)
			}
		})
	}
}

func TestSlashCommand_RetryFromPausedAndHaltedStates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name        string
		initial     workflow.State
		startLabels []string
		wantOutcome factory.SlashCommandAuditOutcome
		wantEpoch   int64
		wantFinal   workflow.State
	}{
		{
			name:        "retry_from_failed",
			initial:     workflow.StateFailed,
			startLabels: []string{"change:feat"},
			wantOutcome: factory.AuditOutcomeAccepted,
			wantEpoch:   1,
			wantFinal:   workflow.StateReadyForReview,
		},
		{
			name:        "retry_from_cancelled",
			initial:     workflow.StateCancelled,
			startLabels: []string{"change:feat"},
			wantOutcome: factory.AuditOutcomeAccepted,
			wantEpoch:   1,
			wantFinal:   workflow.StateReadyForReview,
		},
		{
			name:        "retry_from_needs_attention",
			initial:     workflow.StateNeedsAttention,
			startLabels: []string{"change:feat", workflow.LabelNeedsAttention},
			wantOutcome: factory.AuditOutcomeAccepted,
			wantEpoch:   1,
			wantFinal:   workflow.StateReadyForReview,
		},
		{
			name:        "retry_ignored_from_needs_human_input",
			initial:     workflow.StateNeedsHumanInput,
			startLabels: []string{"change:feat", workflow.LabelReady, workflow.LabelNeedsClarification},
			wantOutcome: factory.AuditOutcomeIgnoredInvalidState,
			wantEpoch:   0,
			wantFinal:   workflow.StateNeedsHumanInput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auditor := &recordingCommandAuditor{}
			env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
				scfg.CommandAuditor = auditor
			})
			env.agent.Enqueue(happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"))
			iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: "+tc.name, validIssueBody("pkg/calc/**", ""), tc.startLabels)
			taskID := "task-" + tc.name
			if _, err := env.backend.UpsertTask(ctx, durable.Task{
				TaskID:        taskID,
				Repo:          env.repo.String(),
				IssueNumber:   iss.Number,
				Status:        tc.initial,
				PendingLane:   workflow.OriginLaneWriter,
				OriginLane:    workflow.OriginLaneWriter,
				ClaimEpoch:    0,
				Tier0Retries:  2,
				CIFixRetries:  1,
				RebaseRetries: 1,
			}); err != nil {
				t.Fatalf("UpsertTask: %v", err)
			}

			err := env.svc.Emit(ctx, ingress.DomainEvent{
				Type:        ingress.EventIssueCommentCreated,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       forge.User{ID: 77, Login: "alice"},
				CommentBody: "/factory retry",
			})
			if err != nil {
				t.Fatalf("Emit retry: %v", err)
			}

			got, _ := env.backend.GetTask(ctx, taskID)
			if got.Status != tc.wantFinal || got.ClaimEpoch != tc.wantEpoch {
				t.Fatalf("got status=%s epoch=%d, want status=%s epoch=%d", got.Status, got.ClaimEpoch, tc.wantFinal, tc.wantEpoch)
			}
			if tc.wantOutcome == factory.AuditOutcomeAccepted {
				if got.Tier0Retries != 0 || got.CIFixRetries != 0 || got.RebaseRetries != 0 {
					t.Fatalf("expected retry counters reset, got tier0=%d ci=%d rebase=%d", got.Tier0Retries, got.CIFixRetries, got.RebaseRetries)
				}
				gotIss, _ := env.forge.GetIssue(ctx, env.repo, iss.Number)
				if slices.Contains(gotIss.Labels, workflow.LabelNeedsAttention) || !slices.Contains(gotIss.Labels, workflow.LabelReadyForReview) {
					t.Fatalf("unexpected labels after retry: %v", gotIss.Labels)
				}
			}
			entries := auditor.Entries()
			if len(entries) != 1 || entries[0].Outcome != tc.wantOutcome {
				t.Fatalf("unexpected audit entries: %+v", entries)
			}
		})
	}
}

func TestNeedsHumanInput_CleanEpisodeTermination_AndApproveResumeEpochPlusOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	auditor := &recordingCommandAuditor{}
	env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.CommandAuditor = auditor
	})
	env.forge.SetUserPermission(env.repo, "maintainer", forge.PermissionMaintain)

	// Script 1: Agent escalates structured needs_human_input during writing.
	// Script 2: Resumed epoch+1 run succeeds.
	env.agent.Enqueue(
		agentfake.ScriptedRun{
			FinalState: agentruntime.RunStateFailed,
			Error:      "needs_human_input: Should Sub return 0 or negative values on underflow?",
		},
		happyBundleScript(
			"pkg/calc/sub.go", "package calc\n\n// Sub subtracts b from a.\nfunc Sub(a, b int) int { return a - b }\n",
			"pkg/calc/sub_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) { if Sub(5,2)!=3 { t.Fatal(\"bad\") } }\n",
		),
	)

	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Clarify underflow", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	if err := env.svc.Emit(ctx, ingress.DomainEvent{
		Type:        ingress.EventIssueLabeled,
		Repo:        env.repo,
		IssueNumber: iss.Number,
		Label:       workflow.LabelReady,
	}); err != nil {
		t.Fatalf("Emit ready: %v", err)
	}

	paused, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), iss.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue: %v", err)
	}
	if paused.Status != workflow.StateNeedsHumanInput {
		t.Fatalf("status = %s, want needs_human_input", paused.Status)
	}
	if paused.Tier0Retries != 0 || paused.ActiveRunID != nil || paused.ClaimEpoch != 0 {
		t.Fatalf("expected clean pause without burning retries/runID: %+v", paused)
	}
	// Active claim lock must be released (completed, not failed).
	activeClaims, _ := env.backend.ListActiveClaims(ctx, env.repo.String())
	if len(activeClaims) != 0 {
		t.Fatalf("expected 0 active claims after needs_human_input pause, got %+v", activeClaims)
	}
	// Budget must be released cleanly on $0 spend.
	bSnap, _ := env.budget.ReadBudgetMetrics(ctx)
	if bSnap.ActiveReservations != 0 || bSnap.StatusCounts["released"] != 1 {
		t.Fatalf("expected budget reservation released cleanly, got %+v", bSnap)
	}
	// Zero failure webhook notifications.
	for _, note := range env.webhooks.Events() {
		if note.Event == factory.NotifyEventFailed {
			t.Fatalf("unexpected NotifyEventFailed on needs_human_input pause: %+v", note)
		}
	}
	// factory:needs-clarification applied, factory:in-progress removed.
	gotIss, _ := env.forge.GetIssue(ctx, env.repo, iss.Number)
	if !slices.Contains(gotIss.Labels, workflow.LabelNeedsClarification) || slices.Contains(gotIss.Labels, workflow.LabelInProgress) {
		t.Fatalf("unexpected issue labels after pause: %v", gotIss.Labels)
	}
	// Clarification prompt comment posted.
	cmts, _ := env.forge.ListIssueComments(ctx, env.repo, iss.Number)
	if len(cmts) == 0 || !strings.Contains(cmts[0].Body, "Clarification / approval needed:") || !strings.Contains(cmts[0].Body, "underflow") {
		t.Fatalf("expected structured clarification prompt comment, got %+v", cmts)
	}
	// Clarification artifact persisted.
	runID, _ := agentruntime.FormatCanonicalRunID(env.repo.String(), iss.Number, 0, 1, "writer", 1)
	rawArt, err := env.artifacts.ReadArtifact(ctx, env.repo.String(), runID.String(), "needs-clarification.json")
	if err != nil {
		t.Fatalf("expected needs-clarification.json artifact: %v", err)
	}
	var artMap map[string]any
	if err := json.Unmarshal(rawArt, &artMap); err != nil || !strings.Contains(artMap["reason"].(string), "underflow") {
		t.Fatalf("unexpected clarification artifact content: %s (err=%v)", string(rawArt), err)
	}

	// Resume via HandleSlashCommand (EventSlashCommand) from maintain user with trailing args.
	err = env.svc.HandleSlashCommand(ctx, ingress.SlashCommand{
		Name:        ingress.SlashCommandApprove,
		Args:        []string{"allow", "negative"},
		RawArgs:     "allow negative",
		RawLine:     "/factory approve allow negative",
		Repo:        env.repo,
		IssueNumber: iss.Number,
		Actor:       forge.User{ID: 78, Login: "maintainer"},
		Permission:  forge.PermissionMaintain,
		Source:      ingress.SourceWebhook,
		EventID:     "cmd-approve-1",
	})
	if err != nil {
		t.Fatalf("HandleSlashCommand approve: %v", err)
	}

	resumed, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), iss.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue resumed: %v", err)
	}
	if resumed.Status != workflow.StateReadyForReview || resumed.ClaimEpoch != 1 {
		t.Fatalf("expected ready_for_review at epoch 1, got %+v", resumed)
	}
	if resumed.TriageApprovedSnapshotHash == nil || *resumed.TriageApprovedSnapshotHash != *paused.IssueSnapshotHash {
		t.Fatalf("expected TriageApprovedSnapshotHash locked to %v, got %v", paused.IssueSnapshotHash, resumed.TriageApprovedSnapshotHash)
	}
	gotIss, _ = env.forge.GetIssue(ctx, env.repo, iss.Number)
	if slices.Contains(gotIss.Labels, workflow.LabelNeedsClarification) || !slices.Contains(gotIss.Labels, workflow.LabelReadyForReview) {
		t.Fatalf("unexpected labels after approve resume: %v", gotIss.Labels)
	}
	entries := auditor.Entries()
	if len(entries) != 1 || entries[0].Outcome != factory.AuditOutcomeAccepted ||
		entries[0].FromEpoch != 0 || entries[0].ToEpoch != 1 ||
		entries[0].FromState != workflow.StateNeedsHumanInput || entries[0].ToState != workflow.StateQueued ||
		entries[0].Args != "allow negative" || entries[0].Permission != forge.PermissionMaintain {
		t.Fatalf("unexpected approve audit entry: %+v", entries)
	}
}

func TestSlashCommand_StaleEpochCASAndStaleEventRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		initial workflow.State
		body    string
	}{
		{name: "approve_stale_epoch", initial: workflow.StateNeedsHumanInput, body: "/factory approve"},
		{name: "retry_stale_epoch", initial: workflow.StateFailed, body: "/factory retry"},
		{name: "stop_stale_epoch", initial: workflow.StateQueued, body: "/factory stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auditor := &recordingCommandAuditor{}
			baseBackend := factory.NewMemoryBackend(factory.MemoryBackendConfig{
				MaxActiveContainers: 2,
				PerRepoMaxActive:    2,
				SyncDispatch:        true,
			})
			raceBackend := &staleEpochOnceBackend{Backend: baseBackend, failOnce: true}
			env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
				scfg.Backend = raceBackend
				scfg.CommandAuditor = auditor
			})

			iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: "+tc.name, validIssueBody("pkg/calc/**", ""), []string{"change:feat", workflow.LabelReady})
			now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
			if _, err := baseBackend.UpsertTask(ctx, durable.Task{
				TaskID:      "task-" + tc.name,
				Repo:        env.repo.String(),
				IssueNumber: iss.Number,
				Status:      tc.initial,
				PendingLane: workflow.OriginLaneWriter,
				OriginLane:  workflow.OriginLaneWriter,
				ClaimEpoch:  0,
				LastEventAt: &now,
			}); err != nil {
				t.Fatalf("UpsertTask: %v", err)
			}

			// 1. Out-of-order stale event timestamp is ignored before CAS.
			err := env.svc.Emit(ctx, ingress.DomainEvent{
				Type:        ingress.EventIssueCommentCreated,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       forge.User{ID: 77, Login: "alice"},
				CommentBody: tc.body,
				OccurredAt:  now.Add(-time.Minute),
			})
			if err != nil {
				t.Fatalf("expected stale event ignored cleanly, got %v", err)
			}
			if auditor.Entries()[0].Outcome != factory.AuditOutcomeIgnoredStaleEvent {
				t.Fatalf("expected ignored_stale_event, got %+v", auditor.Entries())
			}

			// 2. Concurrent stale-epoch CAS failure rejects cleanly with zero side effects.
			err = env.svc.Emit(ctx, ingress.DomainEvent{
				Type:        ingress.EventIssueCommentCreated,
				Repo:        env.repo,
				IssueNumber: iss.Number,
				Actor:       forge.User{ID: 77, Login: "alice"},
				CommentBody: tc.body,
				OccurredAt:  now.Add(time.Minute),
			})
			if !errors.Is(err, durable.ErrClaimEpochMismatch) {
				t.Fatalf("expected ErrClaimEpochMismatch, got %v", err)
			}
			entries := auditor.Entries()
			if entries[len(entries)-1].Outcome != factory.AuditOutcomeRejectedStaleEpoch {
				t.Fatalf("expected rejected_stale_epoch audit outcome, got %+v", entries)
			}
			if len(env.agent.SubmittedRequests()) != 0 {
				t.Fatalf("expected 0 agent runs after stale-epoch rejection")
			}
			got, _ := baseBackend.GetTask(ctx, "task-"+tc.name)
			if got.Status != tc.initial || got.ClaimEpoch != 0 {
				t.Fatalf("expected task unchanged on stale-epoch CAS rejection, got %+v", got)
			}
		})
	}
}

func TestFormatClarificationComment(t *testing.T) {
	t.Parallel()
	got := factory.FormatClarificationComment(factory.ClarificationRequest{
		Reason:    "Need API shape clarification.",
		Questions: []string{"Should Foo return error?", "  ", "Keep v1 alias?"},
	})
	for _, want := range []string{
		"<!-- factory-status:v1 -->",
		"**Clarification / approval needed:** Need API shape clarification.",
		"- Should Foo return error?",
		"- Keep v1 alias?",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
}
