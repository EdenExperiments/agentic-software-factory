package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func runGitTest(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(
		t.Context(),
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv(env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func setupShallowRepoForFake(t *testing.T) (string, string, string) {
	t.Helper()

	authorEnv := []string{
		"GIT_AUTHOR_NAME=Seed",
		"GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=Seed",
		"GIT_COMMITTER_EMAIL=seed@example.com",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	}

	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runGitTest(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")

	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runGitTest(t, seedDir, nil, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(seedDir, "go.mod"), []byte("module example.com/fake\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	runGitTest(t, seedDir, nil, "add", "go.mod")
	runGitTest(t, seedDir, authorEnv, "commit", "--no-verify", "-m", "init")
	baseSHA := strings.TrimSpace(runGitTest(t, seedDir, nil, "rev-parse", "HEAD"))
	runGitTest(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := agentruntime.EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}

	wsDir := filepath.Join(t.TempDir(), "ws")
	if _, err := agentruntime.ProvisionWorkspace(t.Context(), agentruntime.ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: wsDir,
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace ws: %v", err)
	}

	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := agentruntime.ProvisionWorkspace(t.Context(), agentruntime.ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace pristine: %v", err)
	}
	return wsDir, pristineDir, baseSHA
}

func collectStreamEvents(t *testing.T, ch <-chan agentruntime.StreamEvent) []agentruntime.StreamEvent {
	t.Helper()
	var events []agentruntime.StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	return events
}

func TestFakeAgentAdapter_ValidationUnknownAndCapabilities(t *testing.T) {
	t.Parallel()

	adapter := NewFakeAgentAdapter(Config{
		Capabilities: &agentruntime.AdapterCapabilities{
			SupportsStreaming: true,
			SupportsReattach:  false,
			SupportsROPolicy:  false,
		},
	})
	caps := adapter.Capabilities()
	if !caps.SupportsStreaming || caps.SupportsReattach || caps.SupportsROPolicy {
		t.Fatalf("unexpected custom capabilities: %+v", caps)
	}

	defaultAdapter := NewFakeAgentAdapter(Config{
		Clock: core.FixedClock{Time: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)},
	})
	assertDefaultCapabilitiesAndModels(t, defaultAdapter)
	assertSubmitValidationErrors(t, defaultAdapter)
	assertUnknownRunIDErrors(t, defaultAdapter, adapter)
}

func assertDefaultCapabilitiesAndModels(t *testing.T, adapter *FakeAgentAdapter) {
	t.Helper()
	caps := adapter.Capabilities()
	if !caps.SupportsStreaming || !caps.SupportsReattach || !caps.SupportsROPolicy {
		t.Fatalf("unexpected default capabilities: %+v", caps)
	}
	models, err := adapter.ListModels(t.Context())
	if err != nil || len(models) < 3 {
		t.Fatalf("ListModels = (%v, %v), want >=3 models", models, err)
	}
}

func assertSubmitValidationErrors(t *testing.T, adapter *FakeAgentAdapter) {
	t.Helper()
	_, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "bad/id",
		Scope:        agentruntime.RunScopeWriter,
		Lane:         config.LaneWriter,
		WorkspaceDir: t.TempDir(),
	})
	if !errors.Is(err, agentruntime.ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID, got %v", err)
	}
	_, err = adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-untrusted-reg",
		Scope:        agentruntime.RunScopeUntrusted,
		Lane:         config.LanePRReview,
		WorkspaceDir: t.TempDir(),
		RegProxyURL:  agentruntime.DefaultWriterRegProxyURL,
	})
	if workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy for untrusted regproxy, got %v", err)
	}
}

func assertUnknownRunIDErrors(t *testing.T, defaultAdapter, noReattachAdapter *FakeAgentAdapter) {
	t.Helper()
	if _, err := defaultAdapter.Stream(t.Context(), "missing-run"); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Stream unknown expected ErrRunNotFound, got %v", err)
	}
	if _, err := defaultAdapter.Status(t.Context(), "missing-run"); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Status unknown expected ErrRunNotFound, got %v", err)
	}
	if err := defaultAdapter.Cancel(t.Context(), "missing-run"); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Cancel unknown expected ErrRunNotFound, got %v", err)
	}
	if _, err := defaultAdapter.GetUsage(t.Context(), "missing-run"); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("GetUsage unknown expected ErrRunNotFound, got %v", err)
	}
	if err := defaultAdapter.Reattach(t.Context(), agentruntime.RunHandle{RunID: "missing-run"}); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Reattach unknown expected ErrRunNotFound, got %v", err)
	}
	if err := noReattachAdapter.Reattach(t.Context(), agentruntime.RunHandle{RunID: "any"}); workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy on Reattach when SupportsReattach=false, got %v", err)
	}
}

func TestFakeAgentAdapter_ScriptPrecedenceFilesAndBundleIngest(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowRepoForFake(t)
	outDir := filepath.Join(t.TempDir(), "output")
	adapter := newScriptedPrecedenceAdapter()

	assertExactRunIDWins(t, adapter)
	assertLaneAttemptBundleRoundTrip(t, adapter, wsDir, pristineDir, outDir, baseSHA)
	assertQueueFallbackRun(t, adapter)
}

func newScriptedPrecedenceAdapter() *FakeAgentAdapter {
	adapter := NewFakeAgentAdapter(Config{
		Clock: core.FixedClock{Time: time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)},
	})
	adapter.SetScriptForLane(config.LaneWriter, ScriptedRun{
		Events: []agentruntime.StreamEvent{{Type: agentruntime.StreamEventOutput, Content: "lane writer"}},
	})
	adapter.SetScriptForLaneAttempt(config.LaneWriter, 2, ScriptedRun{
		Events: []agentruntime.StreamEvent{
			{Type: agentruntime.StreamEventFileEdit, FilePath: "hello.go"},
			{
				Type: agentruntime.StreamEventUsage,
				Usage: &agentruntime.UsageReport{
					Usage: core.LLMUsage{InputTokens: 300, OutputTokens: 50, CacheReadTokens: 100, CostUSD: 0.25},
				},
			},
		},
		Files: map[string]string{
			"hello.go": "package main\n\nfunc Hello() string { return \"world\" }\n",
		},
		Mutator: func(_ context.Context, req agentruntime.RunRequest) error {
			return os.WriteFile(filepath.Join(req.WorkspaceDir, "mutated.txt"), []byte("ok\n"), 0o600)
		},
		CommitMessage: "feat: add hello and mutated",
		CreateBundle:  true,
		Message:       "completed via lane+attempt",
	})
	adapter.SetScriptForRunID("run-exact-1", ScriptedRun{
		Events: []agentruntime.StreamEvent{{Type: agentruntime.StreamEventOutput, Content: "exact run id"}},
	})
	adapter.Enqueue(ScriptedRun{
		Events: []agentruntime.StreamEvent{{Type: agentruntime.StreamEventOutput, Content: "queued run"}},
	})
	return adapter
}

func assertExactRunIDWins(t *testing.T, adapter *FakeAgentAdapter) {
	t.Helper()
	h1, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-exact-1",
		RepoFullName: "org/repo",
		Lane:         config.LaneWriter,
		Attempt:      2,
		Scope:        agentruntime.RunScopeWriter,
		WorkspaceDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Submit run-exact-1: %v", err)
	}
	ch1, err := adapter.Stream(t.Context(), h1.RunID)
	if err != nil {
		t.Fatalf("Stream run-exact-1: %v", err)
	}
	evs1 := collectStreamEvents(t, ch1)
	if len(evs1) != 2 || evs1[0].Content != "exact run id" || evs1[1].Type != agentruntime.StreamEventCompleted {
		t.Fatalf("unexpected run-exact-1 events: %+v", evs1)
	}
}

func assertLaneAttemptBundleRoundTrip(t *testing.T, adapter *FakeAgentAdapter, wsDir, pristineDir, outDir, baseSHA string) {
	t.Helper()
	h2, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-bundle-2",
		RepoFullName: "org/repo",
		Lane:         config.LaneWriter,
		Attempt:      2,
		Scope:        agentruntime.RunScopeWriter,
		Model:        "standard",
		WorkspaceDir: wsDir,
		OutputDir:    outDir,
	})
	if err != nil {
		t.Fatalf("Submit run-bundle-2: %v", err)
	}
	ch2, err := adapter.Stream(t.Context(), h2.RunID)
	if err != nil {
		t.Fatalf("Stream run-bundle-2: %v", err)
	}
	evs2 := collectStreamEvents(t, ch2)
	if len(evs2) != 3 || evs2[2].Type != agentruntime.StreamEventCompleted {
		t.Fatalf("unexpected run-bundle-2 events: %+v", evs2)
	}

	st2, err := adapter.Status(t.Context(), h2.RunID)
	wantBundle := filepath.Join(outDir, "run.bundle")
	if err != nil || st2.State != agentruntime.RunStateSucceeded || st2.BundlePath != wantBundle {
		t.Fatalf("unexpected run-bundle-2 status: (%+v, %v)", st2, err)
	}
	usage2, err := adapter.GetUsage(t.Context(), h2.RunID)
	gotTotal := usage2.TotalTokens
	if err != nil || gotTotal != 450 || usage2.Usage.CostUSD != 0.25 {
		t.Fatalf("unexpected GetUsage: (%+v, %v)", usage2, err)
	}
	assertIngestedBundleHasHello(t, st2.BundlePath, pristineDir, baseSHA)
}

func assertIngestedBundleHasHello(t *testing.T, bundlePath, pristineDir, baseSHA string) {
	t.Helper()
	ingestRes, err := agentruntime.IngestBundle(t.Context(), agentruntime.BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil || ingestRes.NewObjectCount == 0 {
		t.Fatalf("IngestBundle failed on FakeAgentAdapter bundle: (%+v, %v)", ingestRes, err)
	}
	helloBytes, err := agentruntime.ReadRepoFileSafe(pristineDir, "hello.go")
	if err != nil || !strings.Contains(string(helloBytes), `return "world"`) {
		t.Fatalf("expected hello.go in pristine clone after ingest, got (%q, %v)", helloBytes, err)
	}
}

func assertQueueFallbackRun(t *testing.T, adapter *FakeAgentAdapter) {
	t.Helper()
	h3, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-queued-3",
		RepoFullName: "org/repo",
		Lane:         config.LaneReviewer,
		Scope:        agentruntime.RunScopeWriter,
		WorkspaceDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Submit run-queued-3: %v", err)
	}
	ch3, _ := adapter.Stream(t.Context(), h3.RunID)
	evs3 := collectStreamEvents(t, ch3)
	if len(evs3) != 2 || evs3[0].Content != "queued run" {
		t.Fatalf("unexpected queued events: %+v", evs3)
	}
	if len(adapter.SubmittedRequests()) != 3 {
		t.Fatalf("expected 3 submitted requests, got %d", len(adapter.SubmittedRequests()))
	}
}

func TestFakeAgentAdapter_ReadOnlyPolicyAndReattach(t *testing.T) {
	t.Parallel()

	adapter := NewFakeAgentAdapter(Config{
		ByRunID: map[string]ScriptedRun{
			"run-ro-ok": {
				Events: []agentruntime.StreamEvent{
					{Type: agentruntime.StreamEventToolCall, ToolName: "read"},
					{Type: agentruntime.StreamEventOutput, Content: "review ok"},
				},
			},
			"run-ro-mutate": {
				Files: map[string]string{"hack.txt": "bad"},
			},
		},
	})

	wsOK := t.TempDir()
	if _, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-ro-ok",
		Lane:         config.LaneReviewer,
		Scope:        agentruntime.RunScopeWriter,
		ReadOnly:     true,
		WorkspaceDir: wsOK,
	}); err != nil {
		t.Fatalf("Submit run-ro-ok: %v", err)
	}
	chOK, _ := adapter.Stream(t.Context(), "run-ro-ok")
	_ = collectStreamEvents(t, chOK)
	stOK, _ := adapter.Status(t.Context(), "run-ro-ok")
	if stOK.State != agentruntime.RunStateSucceeded {
		t.Fatalf("expected read-only review run to succeed, got %+v", stOK)
	}

	wsMut := t.TempDir()
	hMut, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-ro-mutate",
		Lane:         config.LanePRReview,
		Scope:        agentruntime.RunScopeUntrusted,
		ReadOnly:     true,
		WorkspaceDir: wsMut,
	})
	if err != nil {
		t.Fatalf("Submit run-ro-mutate: %v", err)
	}
	if err := adapter.Reattach(t.Context(), hMut); err != nil {
		t.Fatalf("Reattach: %v", err)
	}
	if adapter.ReattachCount("run-ro-mutate") != 1 {
		t.Fatalf("expected ReattachCount=1, got %d", adapter.ReattachCount("run-ro-mutate"))
	}

	chMut, _ := adapter.Stream(t.Context(), "run-ro-mutate")
	evsMut := collectStreamEvents(t, chMut)
	stMut, _ := adapter.Status(t.Context(), "run-ro-mutate")
	if stMut.State != agentruntime.RunStateFailed || !strings.Contains(stMut.Error, "readonly_policy_violation") {
		t.Fatalf("expected readonly_policy_violation failure, got %+v (events=%+v)", stMut, evsMut)
	}
	if _, statErr := os.Stat(filepath.Join(wsMut, "hack.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("workspace must not be mutated on RO run, statErr=%v", statErr)
	}
}

func TestFakeAgentAdapter_BlockingCancelAndWatchdogIntegration(t *testing.T) {
	t.Parallel()

	startedCh := make(chan struct{})
	adapter := NewFakeAgentAdapter(Config{
		ByRunID: map[string]ScriptedRun{
			"run-watchdog-1": {
				StartedCh:       startedCh,
				HoldUntilCancel: true,
				Events: []agentruntime.StreamEvent{
					{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckExitCode: 1, CheckHash: "same-err"},
					{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckExitCode: 1, CheckHash: "same-err"},
					{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckExitCode: 1, CheckHash: "same-err"},
				},
			},
		},
	})

	handle, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-watchdog-1",
		RepoFullName: "org/repo",
		Lane:         config.LaneWriter,
		Scope:        agentruntime.RunScopeWriter,
		WorkspaceDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	<-startedCh

	events, err := adapter.Stream(t.Context(), handle.RunID)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	wd := agentruntime.NewTrajectoryWatchdog(agentruntime.WatchdogOptions{
		RunID: handle.RunID,
		Config: config.TrajectoryWatchdogConfig{
			Enabled:                   true,
			MaxIdenticalCheckFailures: 3,
			EscalateModelOnce:         true,
		},
		CurrentTier: "standard",
		Cancel:      adapter.Cancel,
	})

	dec := wd.Monitor(t.Context(), events)
	if !dec.Triggered || dec.Reason != agentruntime.WatchdogReasonIdenticalCheckFailures || dec.Action != agentruntime.WatchdogActionEscalateModel {
		t.Fatalf("unexpected watchdog decision: %+v", dec)
	}
	if adapter.CancelCount(handle.RunID) != 1 {
		t.Fatalf("expected 1 Cancel call, got %d", adapter.CancelCount(handle.RunID))
	}
	st, err := adapter.Status(t.Context(), handle.RunID)
	if err != nil || st.State != agentruntime.RunStateCancelled {
		t.Fatalf("expected RunStateCancelled, got (%+v, %v)", st, err)
	}

	// Verify channel closes cleanly after cancellation.
	for range events {
	}

	// Verify BlockCh release and Request Timeout.
	blockCh := make(chan struct{})
	adapter.SetScriptForRunID("run-timeout-2", ScriptedRun{
		BlockCh: blockCh,
		Events:  []agentruntime.StreamEvent{{Type: agentruntime.StreamEventStatus, Content: "waiting"}},
	})
	_, err = adapter.Submit(t.Context(), agentruntime.RunRequest{
		RunID:        "run-timeout-2",
		Lane:         config.LaneWriter,
		Scope:        agentruntime.RunScopeWriter,
		WorkspaceDir: t.TempDir(),
		Timeout:      30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Submit timeout run: %v", err)
	}
	chT, _ := adapter.Stream(t.Context(), "run-timeout-2")
	_ = collectStreamEvents(t, chT)
	stT, _ := adapter.Status(t.Context(), "run-timeout-2")
	if stT.State != agentruntime.RunStateTimedOut {
		t.Fatalf("expected RunStateTimedOut, got %+v", stT)
	}
}

func TestFakeAgentAdapter_ConcurrentRunsUnderRace(t *testing.T) {
	t.Parallel()

	adapter := NewFakeAgentAdapter(Config{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := fmt.Sprintf("concurrent-run-%d", idx)
			h, err := adapter.Submit(t.Context(), agentruntime.RunRequest{
				RunID:        runID,
				Lane:         config.LaneWriter,
				Scope:        agentruntime.RunScopeWriter,
				WorkspaceDir: t.TempDir(),
			})
			if err != nil {
				t.Errorf("Submit %s: %v", runID, err)
				return
			}
			ch, err := adapter.Stream(t.Context(), h.RunID)
			if err != nil {
				t.Errorf("Stream %s: %v", runID, err)
				return
			}
			for range ch {
			}
			st, err := adapter.Status(t.Context(), h.RunID)
			if err != nil || st.State != agentruntime.RunStateSucceeded {
				t.Errorf("Status %s: (%+v, %v)", runID, st, err)
			}
		}(i)
	}
	wg.Wait()
}
