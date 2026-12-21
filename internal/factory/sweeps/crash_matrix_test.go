package sweeps_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	stepPrepare = durable.StepPrepareWorkspace
	stepLaunch  = durable.StepLaunchAgent
	stepAwait   = durable.StepAwaitCompletion
	stepCollect = durable.StepCollectBundleAndArchive
	stepGate    = "tier0Gate"
	stepPush    = "pushAndCreatePR"
)

var (
	errSimulatedSIGKILL = errors.New("simulated SIGKILL")
	errDuplicateBudget  = errors.New("duplicate budget reservation for run_id")
)

type crashPoint struct {
	name  string
	step  string
	phase string // "before_complete" | "after_complete" | "after_remote_push" | "after_pr_create"
}

type chaosHarness struct {
	mu sync.Mutex

	now          time.Time
	task         durable.Task
	claim        durable.TaskClaim
	steps        map[string]durable.StepRecord // key: runID + "/" + stepName
	leases       map[string]durable.SlotLease  // key: runID
	containers   map[string]sweeps.ManagedContainer
	budgetRows   map[string]chaosBudgetRow // UNIQUE(run_id)
	remoteBranch map[string]string
	prsByHead    map[string]int64
	nextPRNumber int64

	execCounts map[string]int
}

type chaosBudgetRow struct {
	RunID      string
	ClaimEpoch int64
	Status     string
	USD        float64
}

func newChaosHarness() *chaosHarness {
	now := time.Date(2026, 12, 21, 12, 30, 0, 0, time.UTC)
	runID := "org/repo#42:e1:r1:writer:a1"
	branch := "factory/issue-42"
	return &chaosHarness{
		now: now,
		task: durable.Task{
			TaskID:      "task-42",
			Repo:        "org/repo",
			IssueNumber: 42,
			Status:      workflow.StateWriting,
			OriginLane:  workflow.OriginLaneWriter,
			PendingLane: workflow.OriginLaneWriter,
			ClaimEpoch:  1,
			BranchName:  &branch,
			ActiveRunID: &runID,
		},
		claim: durable.TaskClaim{
			ClaimID:     "claim-42",
			Repo:        "org/repo",
			IssueNumber: 42,
			ClaimEpoch:  1,
			Status:      durable.ClaimStatusActive,
		},
		steps:        make(map[string]durable.StepRecord),
		leases:       make(map[string]durable.SlotLease),
		containers:   make(map[string]sweeps.ManagedContainer),
		budgetRows:   make(map[string]chaosBudgetRow),
		remoteBranch: make(map[string]string),
		prsByHead:    make(map[string]int64),
		nextPRNumber: 1,
		execCounts:   make(map[string]int),
	}
}

func (h *chaosHarness) stepKey(runID, step string) string { return runID + "/" + step }

func (h *chaosHarness) acquireLease(runID, bootID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leases[runID] = durable.SlotLease{
		RunID:            runID,
		Repo:             h.task.Repo,
		ContainerSlotKey: "container:0",
		RepoSlotKey:      "repo:" + h.task.Repo + ":0",
		DaemonBootID:     bootID,
		AcquiredAt:       h.now,
		ExpiresAt:        h.now.Add(45 * time.Second),
	}
}

func (h *chaosHarness) reserveBudgetOnce(runID string, epoch int64, reservedUSD float64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.budgetRows[runID]; ok {
		// Recovery must reuse the existing reservation rather than double-reserving.
		if existing.ClaimEpoch != epoch {
			return durable.ErrClaimEpochMismatch
		}
		return errDuplicateBudget
	}
	h.budgetRows[runID] = chaosBudgetRow{RunID: runID, ClaimEpoch: epoch, Status: "reserved", USD: reservedUSD}
	return nil
}

func (h *chaosHarness) settleBudgetCAS(runID string, epoch int64, actualUSD float64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	row, ok := h.budgetRows[runID]
	if !ok {
		return errors.New("budget reservation not found")
	}
	if row.ClaimEpoch != epoch {
		return &durable.ClaimEpochMismatchError{TaskID: h.task.TaskID, ExpectedEpoch: epoch, ActualEpoch: &row.ClaimEpoch}
	}
	if row.Status == "settled" {
		return nil
	}
	row.Status = "settled"
	row.USD = actualUSD
	h.budgetRows[runID] = row
	return nil
}

func (h *chaosHarness) transitionTaskCAS(expectedEpoch int64, upd durable.TaskUpdate) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.task.ClaimEpoch != expectedEpoch {
		actual := h.task.ClaimEpoch
		return &durable.ClaimEpochMismatchError{TaskID: h.task.TaskID, ExpectedEpoch: expectedEpoch, ActualEpoch: &actual}
	}
	applyTaskUpdate(&h.task, upd)
	return nil
}

func (h *chaosHarness) getCompletedStep(runID, step string) (durable.StepRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.steps[h.stepKey(runID, step)]
	return rec, ok && rec.Status == durable.StepStatusCompleted
}

func (h *chaosHarness) beginStep(runID, step string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.steps[h.stepKey(runID, step)] = durable.StepRecord{
		RunID:     runID,
		StepName:  step,
		Status:    durable.StepStatusRunning,
		UpdatedAt: h.now,
	}
}

func (h *chaosHarness) completeStep(runID, step string, out any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, _ := json.Marshal(out)
	h.steps[h.stepKey(runID, step)] = durable.StepRecord{
		RunID:      runID,
		StepName:   step,
		Status:     durable.StepStatusCompleted,
		OutputJSON: raw,
		UpdatedAt:  h.now,
	}
}

// StaleLeaseStore implementation.
func (h *chaosHarness) ListStaleBootLeases(_ context.Context, currentBootID string) ([]durable.SlotLease, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []durable.SlotLease
	for _, l := range h.leases {
		if l.DaemonBootID != currentBootID || !l.ExpiresAt.After(h.now) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (h *chaosHarness) SweepStaleBootLeases(_ context.Context, currentBootID string) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var swept int64
	for k, l := range h.leases {
		if l.DaemonBootID != currentBootID || !l.ExpiresAt.After(h.now) {
			delete(h.leases, k)
			swept += 2
		}
	}
	return swept, nil
}

func (h *chaosHarness) VerifyRunBootID(_ context.Context, runID, expectedBootID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.leases[runID]
	if !ok || !l.ExpiresAt.After(h.now) {
		return durable.ErrLeaseNotFound
	}
	if l.DaemonBootID != expectedBootID {
		return &durable.BootIDMismatchError{
			RunID:          runID,
			ExpectedBootID: expectedBootID,
			ActualBootIDs:  []string{l.DaemonBootID},
		}
	}
	return nil
}

// ContainerReaper implementation.
func (h *chaosHarness) ListManagedContainers(_ context.Context) ([]sweeps.ManagedContainer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]sweeps.ManagedContainer, 0, len(h.containers))
	for _, c := range h.containers {
		out = append(out, c)
	}
	return out, nil
}

func (h *chaosHarness) StopAndRemove(_ context.Context, ref string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.containers, ref)
	return nil
}

func (h *chaosHarness) runEpisode(ctx context.Context, bootID string, epoch int64, crash *crashPoint) error {
	runID := *h.task.ActiveRunID
	if err := h.VerifyRunBootID(ctx, runID, bootID); errors.Is(err, durable.ErrLeaseNotFound) {
		h.acquireLease(runID, bootID)
	} else if err != nil {
		return err
	}
	if err := h.reserveBudgetOnce(runID, epoch, 2.00); err != nil && !errors.Is(err, errDuplicateBudget) {
		return err
	}

	steps := []struct {
		name string
		fn   func() error
	}{
		{stepPrepare, func() error { return h.execMemoized(runID, stepPrepare, map[string]string{"dir": "/tmp/ws"}, crash) }},
		{stepLaunch, func() error { return h.execLaunch(runID, bootID, crash) }},
		{stepAwait, func() error {
			return h.execMemoized(runID, stepAwait, map[string]string{"bundle": "/tmp/run.bundle"}, crash)
		}},
		{stepCollect, func() error {
			return h.execMemoized(runID, stepCollect, map[string]string{"head": strings.Repeat("1", 40)}, crash)
		}},
		{stepGate, func() error { return h.execGate(runID, epoch, crash) }},
		{stepPush, func() error { return h.execPushAndPR(runID, epoch, crash) }},
	}

	for _, s := range steps {
		if err := s.fn(); err != nil {
			return err
		}
	}

	// Clean episode completion releases container & slot lease.
	h.mu.Lock()
	delete(h.containers, "ctr-"+runID)
	delete(h.leases, runID)
	h.claim.Status = durable.ClaimStatusCompleted
	h.mu.Unlock()
	return nil
}

func (h *chaosHarness) execMemoized(runID, step string, out any, crash *crashPoint) error {
	if _, done := h.getCompletedStep(runID, step); done {
		return nil
	}
	h.beginStep(runID, step)
	h.mu.Lock()
	h.execCounts[step]++
	h.mu.Unlock()
	if crash != nil && crash.step == step && crash.phase == "before_complete" {
		return errSimulatedSIGKILL
	}
	h.completeStep(runID, step, out)
	if crash != nil && crash.step == step && crash.phase == "after_complete" {
		return errSimulatedSIGKILL
	}
	return nil
}

func (h *chaosHarness) execLaunch(runID, bootID string, crash *crashPoint) error {
	if _, done := h.getCompletedStep(runID, stepLaunch); done {
		return nil
	}
	h.beginStep(runID, stepLaunch)
	h.mu.Lock()
	h.execCounts[stepLaunch]++
	cid := "ctr-" + runID
	h.containers[cid] = sweeps.ManagedContainer{
		ContainerID: cid,
		RunID:       runID,
		BootID:      bootID,
		State:       "running",
		CreatedAt:   h.now,
		Labels: map[string]string{
			sweeps.LabelFactoryManaged: "true",
			sweeps.LabelFactoryRunID:   runID,
			sweeps.LabelFactoryBootID:  bootID,
		},
	}
	h.mu.Unlock()
	if crash != nil && crash.step == stepLaunch && crash.phase == "before_complete" {
		return errSimulatedSIGKILL
	}
	h.completeStep(runID, stepLaunch, durable.AgentLaunchHandle{ContainerID: cid})
	if crash != nil && crash.step == stepLaunch && crash.phase == "after_complete" {
		return errSimulatedSIGKILL
	}
	return nil
}

func (h *chaosHarness) execGate(runID string, epoch int64, crash *crashPoint) error {
	if _, done := h.getCompletedStep(runID, stepGate); done {
		return nil
	}
	h.beginStep(runID, stepGate)
	h.mu.Lock()
	h.execCounts[stepGate]++
	h.mu.Unlock()
	if crash != nil && crash.step == stepGate && crash.phase == "before_complete" {
		return errSimulatedSIGKILL
	}
	gateState := workflow.StateTier0Gate
	if err := h.transitionTaskCAS(epoch, durable.TaskUpdate{Status: &gateState}); err != nil {
		return err
	}
	h.completeStep(runID, stepGate, map[string]bool{"passed": true})
	if crash != nil && crash.step == stepGate && crash.phase == "after_complete" {
		return errSimulatedSIGKILL
	}
	return nil
}

func (h *chaosHarness) execPushAndPR(runID string, epoch int64, crash *crashPoint) error {
	if _, done := h.getCompletedStep(runID, stepPush); done {
		return nil
	}
	h.beginStep(runID, stepPush)
	h.mu.Lock()
	h.execCounts[stepPush]++
	h.mu.Unlock()

	pendingSHA := strings.Repeat("e", 40)
	branch := *h.task.BranchName
	if err := h.transitionTaskCAS(epoch, durable.TaskUpdate{PendingPushSHA: &pendingSHA}); err != nil {
		return err
	}
	if crash != nil && crash.step == stepPush && crash.phase == "before_complete" {
		return errSimulatedSIGKILL
	}

	// Idempotent push: treat remote == pending_push_sha as success on SIGKILL recovery.
	h.mu.Lock()
	if h.remoteBranch[branch] != pendingSHA {
		h.remoteBranch[branch] = pendingSHA
	}
	h.mu.Unlock()
	if crash != nil && crash.step == stepPush && crash.phase == "after_remote_push" {
		return errSimulatedSIGKILL
	}

	if err := h.transitionTaskCAS(epoch, durable.TaskUpdate{LastPushedSHA: &pendingSHA, ClearPendingPushSHA: true}); err != nil {
		return err
	}

	// Idempotent PR upsert: query by head before creating (zero duplicate PRs).
	h.mu.Lock()
	headKey := h.task.Repo + ":" + branch
	prNum, exists := h.prsByHead[headKey]
	if !exists {
		prNum = h.nextPRNumber
		h.nextPRNumber++
		h.prsByHead[headKey] = prNum
	}
	h.mu.Unlock()
	if crash != nil && crash.step == stepPush && crash.phase == "after_pr_create" {
		return errSimulatedSIGKILL
	}

	ready := workflow.StateReadyForReview
	if err := h.transitionTaskCAS(epoch, durable.TaskUpdate{Status: &ready, PRNumber: &prNum, ClearActiveRunID: true}); err != nil {
		return err
	}
	if err := h.settleBudgetCAS(runID, epoch, 0.42); err != nil {
		return err
	}
	h.completeStep(runID, stepPush, map[string]any{"pr": prNum, "sha": pendingSHA})
	return nil
}

func TestKill9CrashMatrix(t *testing.T) {
	matrix := []crashPoint{
		{name: "prepare/before_complete", step: stepPrepare, phase: "before_complete"},
		{name: "prepare/after_complete", step: stepPrepare, phase: "after_complete"},
		{name: "launch/before_complete", step: stepLaunch, phase: "before_complete"},
		{name: "launch/after_complete", step: stepLaunch, phase: "after_complete"},
		{name: "await/before_complete", step: stepAwait, phase: "before_complete"},
		{name: "await/after_complete", step: stepAwait, phase: "after_complete"},
		{name: "collect/before_complete", step: stepCollect, phase: "before_complete"},
		{name: "collect/after_complete", step: stepCollect, phase: "after_complete"},
		{name: "gate/before_complete", step: stepGate, phase: "before_complete"},
		{name: "gate/after_complete", step: stepGate, phase: "after_complete"},
		{name: "push/before_complete", step: stepPush, phase: "before_complete"},
		{name: "push/after_remote_push", step: stepPush, phase: "after_remote_push"},
		{name: "push/after_pr_create", step: stepPush, phase: "after_pr_create"},
	}

	for _, cp := range matrix {
		t.Run(cp.name, func(t *testing.T) {
			ctx := context.Background()
			h := newChaosHarness()
			runID := *h.task.ActiveRunID

			// Phase 1: Boot-1 crashes with simulated SIGKILL at the step boundary.
			err := h.runEpisode(ctx, "boot-1", 1, &cp)
			if !errors.Is(err, errSimulatedSIGKILL) {
				t.Fatalf("expected simulated SIGKILL at %s, got %v", cp.name, err)
			}

			// Verify pre-recovery stale boot_id lease is detected by VerifyRunBootID.
			if verifyErr := h.VerifyRunBootID(ctx, runID, "boot-2"); !errors.Is(verifyErr, durable.ErrBootIDMismatch) {
				t.Fatalf("expected ErrBootIDMismatch for boot-2 against boot-1 lease, got %v", verifyErr)
			}

			// Phase 2: Boot-2 starts and runs OrphanContainerReaper before resuming.
			reaper, err := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
				CurrentBootID: "boot-2",
				Leases:        h,
				Containers:    h,
				Now:           func() time.Time { return h.now },
			})
			if err != nil {
				t.Fatalf("NewOrphanContainerReaper: %v", err)
			}
			reapReport, err := reaper.Run(ctx)
			if err != nil {
				t.Fatalf("OrphanContainerReaper.Run: %v", err)
			}
			if reapReport.StaleLeasesFound != 1 || reapReport.StaleLeasesSwept != 2 {
				t.Fatalf("expected 1 stale lease (2 rows) swept on boot-2 recovery, got %+v", reapReport)
			}

			// Phase 3: Boot-2 resumes the episode from factory.run_steps checkpoints.
			if err := h.runEpisode(ctx, "boot-2", 1, nil); err != nil {
				t.Fatalf("recovery episode failed: %v", err)
			}

			assertChaosInvariants(t, h, cp, runID)
		})
	}
}

func assertChaosInvariants(t *testing.T, h *chaosHarness, cp crashPoint, runID string) {
	t.Helper()
	// 1. Final state is ready_for_review with completed claim.
	if h.task.Status != workflow.StateReadyForReview {
		t.Fatalf("expected ready_for_review, got %s", h.task.Status)
	}
	if h.claim.Status != durable.ClaimStatusCompleted {
		t.Fatalf("expected completed claim, got %s", h.claim.Status)
	}
	// 2. Zero leaked slot leases and zero leaked containers.
	if len(h.leases) != 0 {
		t.Fatalf("leaked slot leases: %+v", h.leases)
	}
	if len(h.containers) != 0 {
		t.Fatalf("leaked managed containers: %+v", h.containers)
	}
	// 3. Zero duplicate PRs.
	if len(h.prsByHead) != 1 || h.nextPRNumber != 2 {
		t.Fatalf("expected exactly 1 PR created, got count=%d next=%d", len(h.prsByHead), h.nextPRNumber)
	}
	// 4. Zero double spend (exactly 1 budget row, settled once).
	if len(h.budgetRows) != 1 || h.budgetRows[runID].Status != "settled" || h.budgetRows[runID].USD != 0.42 {
		t.Fatalf("unexpected budget ledger state: %+v", h.budgetRows)
	}
	// 5. run_steps memoization: every completed step prior to crash (and the crashed
	// step when phase == "after_complete") MUST execute strictly once!
	order := []string{stepPrepare, stepLaunch, stepAwait, stepCollect, stepGate, stepPush}
	crashIdx := -1
	for i, s := range order {
		if s == cp.step {
			crashIdx = i
			break
		}
	}
	for i, s := range order {
		got := h.execCounts[s]
		want := 1
		if i == crashIdx && cp.phase != "after_complete" {
			want = 2
		}
		if got != want {
			t.Fatalf("step %s execCount=%d want=%d (crash=%s/%s)", s, got, want, cp.step, cp.phase)
		}
	}
}

func TestKill9CrashMatrix_StaleEpochRejected(t *testing.T) {
	ctx := context.Background()
	h := newChaosHarness()
	runID := *h.task.ActiveRunID
	if err := h.reserveBudgetOnce(runID, 1, 2.00); err != nil {
		t.Fatalf("reserveBudgetOnce: %v", err)
	}

	// Simulate /factory stop + resume bumping claim_epoch from 1 -> 2.
	nextEpoch := int64(2)
	if err := h.transitionTaskCAS(1, durable.TaskUpdate{NextClaimEpoch: &nextEpoch}); err != nil {
		t.Fatalf("bump epoch: %v", err)
	}
	h.mu.Lock()
	row := h.budgetRows[runID]
	row.ClaimEpoch = 2
	h.budgetRows[runID] = row
	h.mu.Unlock()

	// Stale pre-crash worker (epoch 1) wakes up late and attempts state mutation + budget settlement.
	if err := h.transitionTaskCAS(1, durable.TaskUpdate{Status: ptrState(workflow.StateReadyForReview)}); !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch on stale task transition, got %v", err)
	}
	if err := h.settleBudgetCAS(runID, 1, 9.99); !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch on stale budget settle, got %v", err)
	}
	if h.task.Status != workflow.StateWriting || h.budgetRows[runID].Status != "reserved" {
		t.Fatalf("stale worker corrupted state: task=%s budget=%+v", h.task.Status, h.budgetRows[runID])
	}
	if len(h.prsByHead) != 0 {
		t.Fatalf("stale worker must never create PRs")
	}

	// Active worker on epoch 2 completes cleanly.
	if err := h.runEpisode(ctx, "boot-2", 2, nil); err != nil {
		t.Fatalf("epoch-2 episode failed: %v", err)
	}
	if h.task.Status != workflow.StateReadyForReview || h.budgetRows[runID].USD != 0.42 {
		t.Fatalf("unexpected final epoch-2 state: status=%s budget=%+v", h.task.Status, h.budgetRows[runID])
	}
}

func ptrState(s workflow.State) *workflow.State { return &s }
