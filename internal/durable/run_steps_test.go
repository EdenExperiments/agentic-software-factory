package durable_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type scriptedEpisodeDriver struct {
	reattach bool

	prepareCalls int
	launchCalls  int
	awaitCalls   int
	collectCalls int

	prepareErr error
	launchErr  error
	awaitErr   error
	collectErr error

	seenAwaitWS      durable.WorkspaceHandle
	seenAwaitLaunch  durable.AgentLaunchHandle
	seenCollectAwait durable.AgentCompletionResult
}

func (d *scriptedEpisodeDriver) SupportsReattach() bool {
	return d.reattach
}

func (d *scriptedEpisodeDriver) PrepareWorkspace(_ context.Context, req durable.EpisodeRequest) (durable.WorkspaceHandle, error) {
	d.prepareCalls++
	if d.prepareErr != nil {
		return durable.WorkspaceHandle{}, d.prepareErr
	}
	return durable.WorkspaceHandle{
		WorkDir:    "/tmp/ws/" + req.RunID,
		MirrorPath: "/var/cache/mirrors/" + req.Repo,
		BaseSHA:    "1111111111111111111111111111111111111111",
		SessionDir: "/tmp/sessions/" + req.RunID,
	}, nil
}

func (d *scriptedEpisodeDriver) LaunchAgent(_ context.Context, req durable.EpisodeRequest, _ durable.WorkspaceHandle) (durable.AgentLaunchHandle, error) {
	d.launchCalls++
	if d.launchErr != nil {
		return durable.AgentLaunchHandle{}, d.launchErr
	}
	return durable.AgentLaunchHandle{
		ContainerID: "ctr-" + req.RunID,
		SessionID:   "sess-" + req.RunID,
		Endpoint:    "http://10.200.28.2:4096",
	}, nil
}

func (d *scriptedEpisodeDriver) AwaitCompletion(_ context.Context, req durable.EpisodeRequest, ws durable.WorkspaceHandle, launch durable.AgentLaunchHandle) (durable.AgentCompletionResult, error) {
	d.awaitCalls++
	d.seenAwaitWS = ws
	d.seenAwaitLaunch = launch
	if d.awaitErr != nil {
		return durable.AgentCompletionResult{}, d.awaitErr
	}
	return durable.AgentCompletionResult{
		ExitCode:   0,
		BundlePath: "/output/" + req.RunID + "/run.bundle",
		UsageJSON:  json.RawMessage(`{"input_tokens":120,"output_tokens":45}`),
	}, nil
}

func (d *scriptedEpisodeDriver) CollectBundleAndArchive(_ context.Context, req durable.EpisodeRequest, _ durable.WorkspaceHandle, completion durable.AgentCompletionResult) (durable.EpisodeArtifactResult, error) {
	d.collectCalls++
	d.seenCollectAwait = completion
	if d.collectErr != nil {
		return durable.EpisodeArtifactResult{}, d.collectErr
	}
	return durable.EpisodeArtifactResult{
		ArchiveDir:  "/var/lib/factory/artifacts/" + req.RunID,
		ManifestSHA: "deadbeef",
		CommitSHA:   "2222222222222222222222222222222222222222",
	}, nil
}

func newTestStepStore(t *testing.T) *durable.StepStore {
	t.Helper()
	store, err := durable.NewStepStore(openTestFactoryPool(t))
	if err != nil {
		t.Fatalf("NewStepStore: %v", err)
	}
	return store
}

func TestStepStoreCRUDAndValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := durable.NewStepStore(nil); err == nil {
		t.Fatal("expected error for nil factory pool")
	}
	store := newTestStepStore(t)
	verifyStepStoreValidation(ctx, t, store)
	verifyStepStoreLifecycle(ctx, t, store)
}

func verifyStepStoreValidation(ctx context.Context, t *testing.T, store *durable.StepStore) {
	t.Helper()
	if _, err := store.BeginStep(ctx, "", durable.StepPrepareWorkspace); err == nil {
		t.Fatal("expected error for empty run_id")
	}
	if _, err := store.CompleteStep(ctx, "r", "", nil); err == nil {
		t.Fatal("expected error for empty step_name")
	}
	if _, err := store.FailStep(ctx, "r", "", "oops"); err == nil {
		t.Fatal("expected error for empty step_name")
	}
	if _, err := store.GetStep(ctx, "r", ""); err == nil {
		t.Fatal("expected error for empty step_name")
	}
	if _, err := store.GetStep(ctx, uniqueID("step-missing"), durable.StepPrepareWorkspace); !errors.Is(err, durable.ErrStepNotFound) {
		t.Fatalf("expected ErrStepNotFound, got %v", err)
	}
}

func verifyStepStoreLifecycle(ctx context.Context, t *testing.T, store *durable.StepStore) {
	t.Helper()
	runID := uniqueID("step-crud")

	begun, err := store.BeginStep(ctx, runID, durable.StepPrepareWorkspace)
	if err != nil {
		t.Fatalf("BeginStep: %v", err)
	}
	if begun.Status != durable.StepStatusRunning || begun.OutputJSON != nil {
		t.Fatalf("unexpected BeginStep record: %+v", begun)
	}

	failed, err := store.FailStep(ctx, runID, durable.StepPrepareWorkspace, "disk full")
	if err != nil {
		t.Fatalf("FailStep: %v", err)
	}
	if failed.Status != durable.StepStatusFailed || len(failed.OutputJSON) == 0 {
		t.Fatalf("unexpected FailStep record: %+v", failed)
	}

	verifyStepStoreCompleteAndFetch(ctx, t, store, runID)
}

func verifyStepStoreCompleteAndFetch(ctx context.Context, t *testing.T, store *durable.StepStore, runID string) {
	t.Helper()
	completed, err := store.CompleteStep(ctx, runID, durable.StepPrepareWorkspace, json.RawMessage(`{"work_dir":"/tmp/w"}`))
	if err != nil {
		t.Fatalf("CompleteStep: %v", err)
	}
	if completed.Status != durable.StepStatusCompleted {
		t.Fatalf("expected completed status, got %q", completed.Status)
	}

	fetched, err := store.GetStep(ctx, runID, durable.StepPrepareWorkspace)
	if err != nil || fetched.Status != durable.StepStatusCompleted || len(fetched.OutputJSON) == 0 {
		t.Fatalf("unexpected GetStep record: rec=%+v err=%v", fetched, err)
	}

	nilStep, err := store.CompleteStep(ctx, runID, "nilStep", nil)
	if err != nil || nilStep.Status != durable.StepStatusCompleted || len(nilStep.OutputJSON) != 0 {
		t.Fatalf("unexpected nil output step: rec=%+v err=%v", nilStep, err)
	}
}

func TestExecuteAgentEpisodeReattachRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store := newTestStepStore(t)
	verifyEpisodeRequestValidation(ctx, t, store)

	runID := uniqueID("ep-reattach")
	req := durable.EpisodeRequest{
		RunID:       runID,
		TaskID:      uniqueID("task-ep"),
		Repo:        "org/app",
		IssueNumber: 42,
		ClaimEpoch:  1,
		Lane:        config.LaneWriter,
	}

	verifyReattachCrashAfterLaunch(ctx, t, store, req)
	verifyReattachCrashAfterAwait(ctx, t, store, req)
	verifyReattachFinalCollect(ctx, t, store, req)
}

func verifyEpisodeRequestValidation(ctx context.Context, t *testing.T, store *durable.StepStore) {
	t.Helper()
	if _, err := durable.ExecuteAgentEpisode(ctx, nil, &scriptedEpisodeDriver{}, durable.EpisodeRequest{RunID: "r"}); err == nil {
		t.Fatal("expected error for nil step store")
	}
	if _, err := durable.ExecuteAgentEpisode(ctx, store, nil, durable.EpisodeRequest{RunID: "r"}); err == nil {
		t.Fatal("expected error for nil driver")
	}
	if _, err := durable.ExecuteAgentEpisode(ctx, store, &scriptedEpisodeDriver{}, durable.EpisodeRequest{RunID: " "}); err == nil {
		t.Fatal("expected error for empty run_id")
	}
}

func assertCallCounts(t *testing.T, label string, d *scriptedEpisodeDriver, prep, launch, await, collect int) {
	t.Helper()
	if d.prepareCalls != prep || d.launchCalls != launch || d.awaitCalls != await || d.collectCalls != collect {
		t.Fatalf("%s call counts = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
			label, d.prepareCalls, d.launchCalls, d.awaitCalls, d.collectCalls, prep, launch, await, collect)
	}
}

func assertStepStatus(ctx context.Context, t *testing.T, store *durable.StepStore, runID, stepName string, want durable.StepStatus) {
	t.Helper()
	rec, err := store.GetStep(ctx, runID, stepName)
	if err != nil {
		t.Fatalf("GetStep(%s/%s): %v", runID, stepName, err)
	}
	if rec.Status != want {
		t.Fatalf("step %s/%s status = %q, want %q", runID, stepName, rec.Status, want)
	}
}

func verifyReattachCrashAfterLaunch(ctx context.Context, t *testing.T, store *durable.StepStore, req durable.EpisodeRequest) {
	t.Helper()
	driver1 := &scriptedEpisodeDriver{
		reattach: true,
		awaitErr: errors.New("simulated SIGKILL mid-awaitCompletion"),
	}
	if _, err := durable.ExecuteAgentEpisode(ctx, store, driver1, req); err == nil {
		t.Fatal("expected simulated awaitCompletion error")
	}
	assertCallCounts(t, "attempt1", driver1, 1, 1, 1, 0)
	assertStepStatus(ctx, t, store, req.RunID, durable.StepPrepareWorkspace, durable.StepStatusCompleted)
	assertStepStatus(ctx, t, store, req.RunID, durable.StepLaunchAgent, durable.StepStatusCompleted)
	assertStepStatus(ctx, t, store, req.RunID, durable.StepAwaitCompletion, durable.StepStatusFailed)
}

func verifyReattachCrashAfterAwait(ctx context.Context, t *testing.T, store *durable.StepStore, req durable.EpisodeRequest) {
	t.Helper()
	driver2 := &scriptedEpisodeDriver{
		reattach:   true,
		collectErr: errors.New("transient archive write error"),
	}
	if _, err := durable.ExecuteAgentEpisode(ctx, store, driver2, req); err == nil {
		t.Fatal("expected simulated collect error on attempt2")
	}
	// SupportsReattach=true skips PrepareWorkspace and LaunchAgent (reattaches AwaitCompletion).
	assertCallCounts(t, "attempt2", driver2, 0, 0, 1, 1)
	if driver2.seenAwaitLaunch.ContainerID != "ctr-"+req.RunID || driver2.seenAwaitLaunch.SessionID != "sess-"+req.RunID {
		t.Fatalf("reattached awaitCompletion received wrong launch handle: %+v", driver2.seenAwaitLaunch)
	}
	if driver2.seenAwaitWS.WorkDir != "/tmp/ws/"+req.RunID {
		t.Fatalf("reattached awaitCompletion received wrong workspace handle: %+v", driver2.seenAwaitWS)
	}
}

func verifyReattachFinalCollect(ctx context.Context, t *testing.T, store *durable.StepStore, req durable.EpisodeRequest) {
	t.Helper()
	driver3 := &scriptedEpisodeDriver{reattach: true}
	artifact, err := durable.ExecuteAgentEpisode(ctx, store, driver3, req)
	if err != nil {
		t.Fatalf("ExecuteAgentEpisode attempt3: %v", err)
	}
	assertCallCounts(t, "attempt3", driver3, 0, 0, 0, 1)
	if artifact.CommitSHA != "2222222222222222222222222222222222222222" {
		t.Fatalf("unexpected artifact result: %+v", artifact)
	}
	if driver3.seenCollectAwait.BundlePath != "/output/"+req.RunID+"/run.bundle" {
		t.Fatalf("collect received wrong completion result: %+v", driver3.seenCollectAwait)
	}
}

func TestExecuteAgentEpisodeNonReattachAtomicLaunchAndAwait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store := newTestStepStore(t)
	runID := uniqueID("ep-nonreattach")
	req := durable.EpisodeRequest{
		RunID:       runID,
		TaskID:      uniqueID("task-acp"),
		Repo:        "org/app",
		IssueNumber: 77,
		ClaimEpoch:  0,
		Lane:        config.LaneWriter,
	}

	driver1 := &scriptedEpisodeDriver{
		reattach: false,
		awaitErr: errors.New("acp stdio connection severed"),
	}
	if _, err := durable.ExecuteAgentEpisode(ctx, store, driver1, req); err == nil {
		t.Fatal("expected simulated acp error")
	}
	assertCallCounts(t, "nonreattach-attempt1", driver1, 1, 1, 1, 0)
	assertStepStatus(ctx, t, store, runID, durable.StepLaunchAndAwait, durable.StepStatusFailed)
	if _, err := store.GetStep(ctx, runID, durable.StepLaunchAgent); !errors.Is(err, durable.ErrStepNotFound) {
		t.Fatalf("expected no separate launchAgent step for non-reattach driver, got %v", err)
	}

	// Attempt 2 skips prepareWorkspace and re-runs LaunchAgent + AwaitCompletion atomically.
	driver2 := &scriptedEpisodeDriver{reattach: false}
	artifact, err := durable.ExecuteAgentEpisode(ctx, store, driver2, req)
	if err != nil {
		t.Fatalf("ExecuteAgentEpisode non-reattach recovery: %v", err)
	}
	assertCallCounts(t, "nonreattach-attempt2", driver2, 0, 1, 1, 1)
	if artifact.ArchiveDir != "/var/lib/factory/artifacts/"+runID {
		t.Fatalf("unexpected artifact result: %+v", artifact)
	}

	// Attempt 3 skips all phases cleanly.
	driver3 := &scriptedEpisodeDriver{reattach: false}
	artifact3, err := durable.ExecuteAgentEpisode(ctx, store, driver3, req)
	if err != nil {
		t.Fatalf("ExecuteAgentEpisode idempotent replay: %v", err)
	}
	assertCallCounts(t, "nonreattach-replay", driver3, 0, 0, 0, 0)
	if artifact3.ManifestSHA != artifact.ManifestSHA {
		t.Fatalf("mismatched replayed artifact: %+v vs %+v", artifact3, artifact)
	}
}
