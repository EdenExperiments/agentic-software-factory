package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestMemoryBudgetPort_CapEnforcement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	b, err := NewMemoryBudgetPort(MemoryBudgetConfig{
		TaskCapUSD:        1.00,
		RepoDailyCapUSD:   1.50,
		GlobalDailyCapUSD: 2.00,
		Clock:             core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewMemoryBudgetPort: %v", err)
	}

	ok, err := b.CanReserve(ctx, core.BudgetReserveRequest{
		RunID:        "r1",
		RepoFullName: "org/repo",
		TaskKey:      "t1",
		AmountUSD:    0.75,
	})
	if err != nil || !ok {
		t.Fatalf("expected CanReserve=true, got ok=%v err=%v", ok, err)
	}

	res1, err := b.Reserve(ctx, core.BudgetReserveRequest{
		RunID:        "r1",
		RepoFullName: "org/repo",
		TaskKey:      "t1",
		AmountUSD:    0.75,
		ClaimEpoch:   1,
	})
	if err != nil || !res1.Allowed {
		t.Fatalf("expected first reserve allowed, got %+v err=%v", res1, err)
	}

	// Exceeding task cap (0.75 + 0.50 > 1.00) must deny without mutating holds.
	res2, err := b.Reserve(ctx, core.BudgetReserveRequest{
		RunID:        "r2",
		RepoFullName: "org/repo",
		TaskKey:      "t1",
		AmountUSD:    0.50,
	})
	if err != nil {
		t.Fatalf("second reserve error: %v", err)
	}
	if res2.Allowed {
		t.Fatalf("expected task cap denial, got allowed=%+v", res2)
	}

	// Renew active reservation succeeds, mismatched claim_epoch fails.
	if err := b.Renew(ctx, res1.ReservationID, 2, 5*time.Minute); err == nil {
		t.Fatal("expected claim_epoch mismatch on Renew")
	}
	if err := b.Renew(ctx, res1.ReservationID, 1, 5*time.Minute); err != nil {
		t.Fatalf("Renew failed: %v", err)
	}

	// Settle at $0.40 frees headroom for another $0.50 on task t1.
	if err := b.Settle(ctx, core.BudgetSettleRequest{
		ReservationID: res1.ReservationID,
		RunID:         "r1",
		ClaimEpoch:    1,
		ActualUSD:     0.40,
	}); err != nil {
		t.Fatalf("Settle failed: %v", err)
	}

	res3, err := b.Reserve(ctx, core.BudgetReserveRequest{
		RunID:        "r3",
		RepoFullName: "org/repo",
		TaskKey:      "t1",
		AmountUSD:    0.50,
	})
	if err != nil || !res3.Allowed {
		t.Fatalf("expected reserve allowed after settle, got %+v err=%v", res3, err)
	}
	if err := b.Release(ctx, res3.ReservationID, 0); err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	snap := b.Snapshot()
	if snap.SettledCount != 1 || snap.ReleasedCount != 1 || snap.DeniedCount != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.SettledUSD < 0.399 || snap.SettledUSD > 0.401 {
		t.Fatalf("unexpected settled USD: %f", snap.SettledUSD)
	}
}

func TestEmbeddedProxy_LifecycleAndBudgetExhaustion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	defer upstream.Close()

	embedded, err := StartEmbeddedProxy(ctx, EmbeddedProxyConfig{
		MaxCostUSD: 0.05,
		Providers: map[metering.Provider]llmproxy.ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "sk-ant-test-key"},
		},
		PreflightUSD: 0.04,
	})
	if err != nil {
		t.Fatalf("StartEmbeddedProxy: %v", err)
	}
	defer func() { _ = embedded.Shutdown(context.Background()) }()

	if embedded.Proxy.WriterAddr() == "" || embedded.Proxy.UntrustedAddr() == "" {
		t.Fatal("expected ephemeral loopback listeners to be bound")
	}

	tok, err := embedded.Proxy.Registry().Register(llmproxy.RunSpec{
		RunID:        "cli-run-1",
		RepoFullName: "org/repo",
		TaskKey:      "org/repo#1",
		Pool:         core.BudgetPoolReviewExternal,
		Provider:     metering.ProviderAnthropic,
		Models:       []string{"claude-sonnet-4-6"},
		Bridge:       llmproxy.BridgeUntrusted,
		MaxCostUSD:   0.05,
		PreflightUSD: 0.04,
	})
	if err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}

	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+embedded.Proxy.UntrustedAddr()+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from embedded proxy, got %d", resp.StatusCode)
	}

	// Exhaust remaining budget via MemoryBudgetPort and verify proxy returns 403.
	hold, err := embedded.Budget.Reserve(ctx, core.BudgetReserveRequest{
		RunID:        "exhaust",
		RepoFullName: "org/repo",
		TaskKey:      "org/repo#1",
		AmountUSD:    0.045,
	})
	if err != nil || !hold.Allowed {
		t.Fatalf("expected exhaustion reserve to succeed, got %+v err=%v", hold, err)
	}

	req2, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+embedded.Proxy.UntrustedAddr()+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest 2: %v", err)
	}
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("x-api-key", tok)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("proxy request 2: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when in-memory budget is exhausted, got %d", resp2.StatusCode)
	}
}

func assertModelPricing(t *testing.T, pricing map[string]config.ModelPricing, model string, want config.ModelPricing) {
	t.Helper()
	got, ok := pricing[model]
	if !ok {
		t.Fatalf("missing pricing for %s", model)
	}
	if got != want {
		t.Fatalf("pricing[%q] = %+v, want %+v", model, got, want)
	}
}

func TestDefaultModelAliasesAndPricing(t *testing.T) {
	t.Parallel()
	aliases := DefaultModelAliases()
	pricing := DefaultModelPricing()

	if got := aliases["critic_alt"]; got != "openai/gpt-5.2" {
		t.Fatalf("critic_alt alias = %q, want %q", got, "openai/gpt-5.2")
	}
	if got := aliases["gemini_fast"]; got != "google/gemini-2.5-flash" {
		t.Fatalf("gemini_fast alias = %q, want %q", got, "google/gemini-2.5-flash")
	}
	if _, legacyExists := pricing["openai/gpt-5"]; legacyExists {
		t.Fatal("legacy openai/gpt-5 pricing key should be replaced by openai/gpt-5.2")
	}

	assertModelPricing(t, pricing, "openai/gpt-5.2", config.ModelPricing{
		Input: 2.5, Output: 10.0, CacheRead: 0.625, CacheWrite: 0.0,
	})
	assertModelPricing(t, pricing, "google/gemini-2.5-flash", config.ModelPricing{
		Input: 0.15, Output: 0.60, CacheRead: 0.0375, CacheWrite: 0.0,
	})

	tbl, err := metering.NewPricingTable(pricing)
	if err != nil {
		t.Fatalf("NewPricingTable(DefaultModelPricing()): %v", err)
	}
	for alias, model := range aliases {
		if _, ok := tbl.Lookup(model); !ok {
			t.Errorf("alias %q -> %q missing from DefaultModelPricing()", alias, model)
		}
	}
}
