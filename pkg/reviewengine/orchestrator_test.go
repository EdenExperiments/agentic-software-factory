package reviewengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type fakeLLM struct {
	fn func(ctx context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error)
}

func (f *fakeLLM) CompleteJSON(ctx context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	return f.fn(ctx, req)
}

type seqIDGen struct {
	n atomic.Int64
}

func (g *seqIDGen) NextID() string {
	return "ID-" + string(rune('0'+g.n.Add(1)))
}

func TestCachePrimerHeaderReadyFanOut(t *testing.T) {
	var lens1HeadersCalled atomic.Bool
	var otherStartedBeforeHeaders atomic.Bool

	llm := &fakeLLM{fn: func(ctx context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		if strings.Contains(req.UserPrompt, "Active Lens: correctness") {
			if req.OnHeadersReady != nil {
				lens1HeadersCalled.Store(true)
				req.OnHeadersReady()
			}
		} else if !lens1HeadersCalled.Load() {
			otherStartedBeforeHeaders.Store(true)
		}
		return core.LLMCompletionResponse{
			RawJSON: json.RawMessage(`{"findings":[]}`),
			Usage:   core.LLMUsage{InputTokens: 100, CacheReadTokens: 80, CostUSD: 0.01},
		}, nil
	}}

	eng := &Engine{
		LLM:   llm,
		Clock: core.FixedClock{Time: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)},
		Primer: PrimerConfig{
			StaggerTimeout:      5 * time.Second,
			ModelCacheMinTokens: 10,
		},
	}
	bundle := StaticPrefixBundle{
		SystemPrompt:          SharedReviewerSystemPrompt,
		StaticPrefix:          strings.Repeat("x", 200),
		CacheKey:              "review-test",
		EstimatedPrefixTokens: 100,
	}

	out, err := eng.RunLensesWithCachePrimer(context.Background(), bundle, []Lens{LensCorrectness, LensSecurity, LensArchitecture}, LensRequestOptions{ModelAlias: "standard"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if otherStartedBeforeHeaders.Load() {
		t.Fatal("expected other lenses to wait for Lens 1 OnHeadersReady")
	}
	if out.PrimerTimedOut || out.PrimerSkipped || out.FallbackSequential {
		t.Fatalf("unexpected primer flags: %+v", out)
	}
	if len(out.LensesRun) != 3 {
		t.Fatalf("lenses run = %d, want 3", len(out.LensesRun))
	}
}

func TestCachePrimerTimeoutDoesNotCancelLens1(t *testing.T) {
	var lens1CtxCancelled atomic.Bool
	releaseLens1 := make(chan struct{})

	llm := &fakeLLM{fn: func(ctx context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		if strings.Contains(req.UserPrompt, "Active Lens: correctness") {
			<-releaseLens1
			if ctx.Err() != nil {
				lens1CtxCancelled.Store(true)
			}
			return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
		}
		// Once parallel lens runs, release Lens 1 so test finishes cleanly.
		close(releaseLens1)
		return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
	}}

	eng := &Engine{
		LLM: llm,
		Primer: PrimerConfig{
			StaggerTimeout:      5 * time.Second,
			ModelCacheMinTokens: 10,
		},
		HeaderWait: func(_ context.Context, _ <-chan struct{}, timeout time.Duration) (bool, error) {
			if timeout != 5*time.Second {
				t.Errorf("timeout = %v, want 5s", timeout)
			}
			return true, nil // Instant simulated 5s timeout.
		},
	}
	bundle := StaticPrefixBundle{SystemPrompt: "sys", StaticPrefix: "pref", EstimatedPrefixTokens: 100}

	out, err := eng.RunLensesWithCachePrimer(context.Background(), bundle, []Lens{LensCorrectness, LensSecurity}, LensRequestOptions{ModelAlias: "standard"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !out.PrimerTimedOut {
		t.Fatal("expected PrimerTimedOut=true")
	}
	if lens1CtxCancelled.Load() {
		t.Fatal("Lens 1 must never be cancelled on stagger timeout")
	}
	if len(out.LensesRun) != 2 {
		t.Fatalf("lenses run = %d, want 2", len(out.LensesRun))
	}
}

func TestCachePrimerSkipsBelowMinTokens(t *testing.T) {
	llm := &fakeLLM{fn: func(_ context.Context, _ core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
	}}
	eng := &Engine{
		LLM:    llm,
		Primer: PrimerConfig{ModelCacheMinTokens: 4096},
	}
	bundle := StaticPrefixBundle{SystemPrompt: "sys", StaticPrefix: "tiny", EstimatedPrefixTokens: 10}

	out, err := eng.RunLensesWithCachePrimer(context.Background(), bundle, []Lens{LensCorrectness, LensSecurity}, LensRequestOptions{ModelAlias: "standard"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !out.PrimerSkipped {
		t.Fatal("expected PrimerSkipped=true when prefix < min tokens")
	}
}

func TestCachePrimer429And529SequentialFallback(t *testing.T) {
	for _, code := range []int{429, 529} {
		t.Run("status_"+string(rune('0'+code/100)), func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var lens1Attempts int
			var waits []time.Duration

			llm := &fakeLLM{fn: func(_ context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
				mu.Lock()
				if strings.Contains(req.UserPrompt, "Active Lens: correctness") {
					lens1Attempts++
					calls = append(calls, "correctness")
					if lens1Attempts == 1 {
						mu.Unlock()
						return core.LLMCompletionResponse{}, &StatusError{StatusCode: code, Message: "busy"}
					}
				} else {
					calls = append(calls, "security")
				}
				mu.Unlock()
				return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
			}}

			eng := &Engine{
				LLM: llm,
				Primer: PrimerConfig{
					StaggerTimeout:      5 * time.Second,
					ModelCacheMinTokens: 10,
					MaxRetries:          2,
					BackoffBase:         100 * time.Millisecond,
				},
				Wait: func(_ context.Context, d time.Duration) error {
					mu.Lock()
					waits = append(waits, d)
					mu.Unlock()
					return nil
				},
			}
			bundle := StaticPrefixBundle{SystemPrompt: "sys", StaticPrefix: "pref", EstimatedPrefixTokens: 100}

			out, err := eng.RunLensesWithCachePrimer(context.Background(), bundle, []Lens{LensCorrectness, LensSecurity}, LensRequestOptions{ModelAlias: "standard"})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !out.FallbackSequential {
				t.Fatal("expected FallbackSequential=true on throttle/overload")
			}
			if len(waits) < 2 {
				t.Fatalf("expected backoff waits via WaitHook, got %v", waits)
			}
			if len(calls) != 3 {
				t.Fatalf("expected 3 calls (fail+retry+security), got %v", calls)
			}
		})
	}
}

func TestIsThrottleOrOverloadErrorMatchesDirectHTTPErrorFormat(t *testing.T) {
	if !IsThrottleOrOverloadError(errors.New("upstream returned status 429: rate limit")) {
		t.Fatal("expected 429 string match")
	}
	if !IsThrottleOrOverloadError(errors.New("upstream returned status 529: overloaded")) {
		t.Fatal("expected 529 string match")
	}
	if IsThrottleOrOverloadError(errors.New("upstream returned status 400: bad request")) {
		t.Fatal("did not expect 400 to match")
	}
}

func TestEngineReviewEndToEnd(t *testing.T) {
	reader := newFakeSnapshotReader(map[string]string{
		"HEAD:internal/auth/token.go": "package auth\nfunc Check(a, b []byte) bool {\n\treturn bytes.Equal(a, b)\n}\n",
	})

	var criticModelSeen string
	var criticSawUngrounded bool
	llm := &fakeLLM{fn: func(_ context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		if req.SystemPrompt == DefaultCriticSystemPrompt {
			criticModelSeen = req.ModelAlias
			criticSawUngrounded = strings.Contains(req.UserPrompt, "ghost.go")
			// Intentionally return low severity on breaks_ac finding to verify host deterministic floor!
			return core.LLMCompletionResponse{
				RawJSON: json.RawMessage(`{"findings":[{"finding_type":"defect","fingerprint":"sec-hmac:internal/auth/token.go","lens":"security","severity":"low","breaks_ac":true,"ac_id":"AC-1","file":"internal/auth/token.go","line":3,"title":"Non-constant-time compare","evidence":"bytes.Equal","suggested_fix":"hmac.Equal"}]}`),
				Usage:   core.LLMUsage{InputTokens: 500, OutputTokens: 100, CostUSD: 0.02},
			}, nil
		}
		if strings.Contains(req.UserPrompt, "Active Lens: security") {
			return core.LLMCompletionResponse{
				RawJSON: json.RawMessage(`{"findings":[
					{"finding_type":"defect","fingerprint":"sec-hmac:internal/auth/token.go","lens":"security","severity":"high","file":"internal/auth/token.go","line":3,"title":"Non-constant-time compare","evidence":"bytes.Equal","evidence_quote":"bytes.Equal(a, b)","suggested_fix":"hmac.Equal"},
					{"finding_type":"defect","fingerprint":"halluc:ghost.go","lens":"security","severity":"critical","file":"ghost.go","line":1,"title":"Hallucinated","evidence":"x","evidence_quote":"x","suggested_fix":"y"}
				]}`),
				Usage: core.LLMUsage{InputTokens: 1000, CacheReadTokens: 800, CostUSD: 0.03},
			}, nil
		}
		return core.LLMCompletionResponse{
			RawJSON: json.RawMessage(`{"findings":[]}`),
			Usage:   core.LLMUsage{InputTokens: 1000, CacheReadTokens: 800, CostUSD: 0.03},
		}, nil
	}}

	eng := &Engine{
		LLM:    llm,
		Reader: reader,
		IDGen:  &seqIDGen{},
		Clock:  core.FixedClock{Time: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)},
	}

	verdict, err := eng.Review(context.Background(), ReviewRequest{
		RepoFullName:        "owner/repo",
		IssueNumber:         42,
		BaseSHA:             "base000",
		HeadSHA:             "head111",
		Round:               2,
		Mode:                ReviewModeTaskContract,
		TouchedFiles:        []string{"internal/auth/token.go"},
		ReviewConfig:        config.ReviewConfig{SendBack: config.SendBackConfig{Level: "high"}},
		WriterModel:         "anthropic/claude-sonnet-4-6",
		LensModel:           "anthropic/claude-sonnet-4-6",
		CriticModel:         "anthropic/claude-sonnet-4-6",
		CriticAltModel:      "openai/gpt-5.2",
		ConfiguredProviders: map[string]bool{"anthropic": true, "openai": true},
		PriorFindings: []Finding{
			{ID: "F-01", Fingerprint: "sec-hmac:internal/auth/token.go", Lens: LensSecurity, File: "internal/auth/token.go"},
		},
	})
	if err != nil {
		t.Fatalf("Engine.Review failed: %v", err)
	}
	if criticSawUngrounded {
		t.Fatal("ungrounded finding from ghost.go leaked to Critic")
	}
	if criticModelSeen != "openai/gpt-5.2" || verdict.SameFamily {
		t.Fatalf("expected auto cross-family Critic, got model=%q same_family=%v", criticModelSeen, verdict.SameFamily)
	}
	if verdict.IdempotencyKey != "owner/repo#42@head111:r2" {
		t.Fatalf("idempotency_key = %q", verdict.IdempotencyKey)
	}
	if verdict.OverallSeverity != SeverityHigh || verdict.Decision != DecisionSendBack {
		t.Fatalf("expected breaks_ac to floor at high/send_back, got %s/%s", verdict.OverallSeverity, verdict.Decision)
	}
	if !verdict.NonConverged {
		t.Fatal("expected NonConverged=true on repeated fingerprint in round 2")
	}
}

func TestEngineReviewSkipLLMOnLowRiskAndZeroGroundedSkipCritic(t *testing.T) {
	var llmCalls atomic.Int64
	llm := &fakeLLM{fn: func(_ context.Context, _ core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		llmCalls.Add(1)
		return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
	}}
	eng := &Engine{LLM: llm, Reader: newFakeSnapshotReader(nil)}

	v, err := eng.Review(context.Background(), ReviewRequest{
		RepoFullName: "owner/repo",
		PRNumber:     7,
		HeadSHA:      "sha7",
		Mode:         ReviewModePROnly,
		TouchedFiles: []string{"pkg/util/a.go"},
		ReviewConfig: config.ReviewConfig{
			SendBack:         config.SendBackConfig{Level: "high"},
			SkipLLMOnLowRisk: true,
		},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on low-risk skip, got %d", llmCalls.Load())
	}
	if v.Decision != DecisionApprove || v.OverallSeverity != SeverityNone {
		t.Fatalf("unexpected verdict: %+v", v)
	}

	// Now with skip=false: 1 lens runs, 0 grounded findings -> Critic skipped.
	v2, err := eng.Review(context.Background(), ReviewRequest{
		RepoFullName: "owner/repo",
		PRNumber:     8,
		HeadSHA:      "sha8",
		Mode:         ReviewModePROnly,
		TouchedFiles: []string{"pkg/util/a.go"},
		ReviewConfig: config.ReviewConfig{SendBack: config.SendBackConfig{Level: "high"}},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected only 1 lens call (Critic skipped on 0 grounded), got %d", llmCalls.Load())
	}
	if v2.Decision != DecisionApprove {
		t.Fatalf("expected approve, got %s", v2.Decision)
	}
}

func TestEngineReviewConcurrentSafe(t *testing.T) {
	llm := &fakeLLM{fn: func(_ context.Context, _ core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
		return core.LLMCompletionResponse{RawJSON: json.RawMessage(`{"findings":[]}`)}, nil
	}}
	eng := &Engine{LLM: llm, Reader: newFakeSnapshotReader(nil)}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := eng.Review(context.Background(), ReviewRequest{
				RepoFullName:        "owner/repo",
				PRNumber:            idx + 1,
				HeadSHA:             "sha",
				Mode:                ReviewModePROnly,
				TouchedFiles:        []string{"pkg/a/x.go"},
				ModelCacheMinTokens: 100 + idx*10,
				ReviewConfig:        config.ReviewConfig{SendBack: config.SendBackConfig{Level: "high"}},
			})
			if err != nil {
				t.Errorf("concurrent review %d failed: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
}
