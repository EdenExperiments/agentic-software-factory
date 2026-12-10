package metering

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func examplePricingMap() map[string]config.ModelPricing {
	return map[string]config.ModelPricing{
		"anthropic/claude-opus-4-6": {
			Input:      15.00,
			Output:     75.00,
			CacheRead:  1.50,
			CacheWrite: 18.75,
		},
		"openai/gpt-5.2": {
			Input:      2.50,
			Output:     10.00,
			CacheRead:  0.625,
			CacheWrite: 0.00,
		},
		"google/gemini-2.5-flash": {
			Input:      0.15,
			Output:     0.60,
			CacheRead:  0.0375,
			CacheWrite: 0.00,
		},
	}
}

func assertApproxUSD(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("cost mismatch: got %.12f, want %.12f", got, want)
	}
}

func TestNewPricingTableValidationAndIsolation(t *testing.T) {
	tests := []struct {
		name    string
		prices  map[string]config.ModelPricing
		wantErr bool
	}{
		{
			name:   "nil map valid empty table",
			prices: nil,
		},
		{
			name:   "example 4-bucket pricing valid",
			prices: examplePricingMap(),
		},
		{
			name:    "blank model key rejected",
			prices:  map[string]config.ModelPricing{"   ": {Input: 1}},
			wantErr: true,
		},
		{
			name:    "negative input rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {Input: -0.01}},
			wantErr: true,
		},
		{
			name:    "negative output rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {Output: -1}},
			wantErr: true,
		},
		{
			name:    "negative cache_read rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {CacheRead: -1}},
			wantErr: true,
		},
		{
			name:    "negative cache_write rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {CacheWrite: -1}},
			wantErr: true,
		},
		{
			name:    "NaN rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {Input: math.NaN()}},
			wantErr: true,
		},
		{
			name:    "Inf rate rejected",
			prices:  map[string]config.ModelPricing{"openai/gpt-5.2": {Output: math.Inf(1)}},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tbl, err := NewPricingTable(tc.prices)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !errors.Is(err, ErrInvalidPricing) {
					t.Fatalf("expected ErrInvalidPricing, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tbl == nil {
				t.Fatal("expected non-nil PricingTable")
			}
		})
	}

	src := examplePricingMap()
	tbl, err := NewPricingTable(src)
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}
	src["openai/gpt-5.2"] = config.ModelPricing{Input: 999}
	got, ok := tbl.Lookup("openai/gpt-5.2")
	if !ok {
		t.Fatal("expected openai/gpt-5.2 in table")
	}
	assertApproxUSD(t, got.Input, 2.50)

	wantModels := []string{
		"anthropic/claude-opus-4-6",
		"google/gemini-2.5-flash",
		"openai/gpt-5.2",
	}
	if !reflect.DeepEqual(tbl.Models(), wantModels) {
		t.Fatalf("Models() = %v, want %v", tbl.Models(), wantModels)
	}
}

func TestPricingTableCostUSD(t *testing.T) {
	tbl, err := NewPricingTable(examplePricingMap())
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}

	tests := []struct {
		name    string
		model   string
		usage   core.LLMUsage
		wantUSD float64
		wantErr error
		anyErr  bool
	}{
		{
			name:  "anthropic 4-bucket calculation",
			model: "anthropic/claude-opus-4-6",
			usage: core.LLMUsage{
				InputTokens:      1_000_000,
				OutputTokens:     200_000,
				CacheReadTokens:  2_000_000,
				CacheWriteTokens: 500_000,
			},
			wantUSD: 15.00 + 15.00 + 3.00 + 9.375,
		},
		{
			name:    "zero usage returns zero usd",
			model:   "openai/gpt-5.2",
			usage:   core.LLMUsage{},
			wantUSD: 0.0,
		},
		{
			name:    "unknown model",
			model:   "anthropic/missing",
			usage:   core.LLMUsage{InputTokens: 100},
			wantErr: ErrUnknownModel,
			anyErr:  true,
		},
		{
			name:   "empty model",
			model:  " ",
			usage:  core.LLMUsage{InputTokens: 100},
			anyErr: true,
		},
		{
			name:   "negative input count",
			model:  "openai/gpt-5.2",
			usage:  core.LLMUsage{InputTokens: -1},
			anyErr: true,
		},
		{
			name:   "negative output count",
			model:  "openai/gpt-5.2",
			usage:  core.LLMUsage{OutputTokens: -1},
			anyErr: true,
		},
		{
			name:   "negative cache_read count",
			model:  "openai/gpt-5.2",
			usage:  core.LLMUsage{CacheReadTokens: -1},
			anyErr: true,
		},
		{
			name:   "negative cache_write count",
			model:  "openai/gpt-5.2",
			usage:  core.LLMUsage{CacheWriteTokens: -1},
			anyErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tbl.CostUSD(tc.model, tc.usage)
			if tc.anyErr {
				assertPricingError(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertApproxUSD(t, got, tc.wantUSD)
		})
	}
}

func TestPricingTableCalculate(t *testing.T) {
	tbl, err := NewPricingTable(examplePricingMap())
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}

	tests := []struct {
		name      string
		model     string
		provider  Provider
		raw       RawUsage
		wantUsage core.LLMUsage
		wantUSD   float64
		wantErr   error
		anyErr    bool
	}{
		{
			name:     "anthropic canonical model",
			model:    "anthropic/claude-opus-4-6",
			provider: ProviderAnthropic,
			raw: RawUsage{
				InputTokens:      100_000,
				OutputTokens:     50_000,
				CacheReadTokens:  500_000,
				CacheWriteTokens: 200_000,
			},
			wantUsage: core.LLMUsage{
				InputTokens:      100_000,
				OutputTokens:     50_000,
				CacheReadTokens:  500_000,
				CacheWriteTokens: 200_000,
			},
			wantUSD: 1.50 + 3.75 + 0.75 + 3.75,
		},
		{
			name:     "openai unprefixed model subtracts cache_read and ignores reasoning double count",
			model:    "gpt-5.2",
			provider: ProviderOpenAI,
			raw: RawUsage{
				InputTokens:     1_000_000,
				OutputTokens:    500_000,
				CacheReadTokens: 800_000,
				ThoughtsTokens:  200_000,
			},
			wantUsage: core.LLMUsage{
				InputTokens:     200_000,
				OutputTokens:    500_000,
				CacheReadTokens: 800_000,
			},
			wantUSD: 0.50 + 5.00 + 0.50,
		},
		{
			name:     "google unprefixed model subtracts cache_read and adds thoughtsTokenCount",
			model:    "gemini-2.5-flash",
			provider: ProviderGoogle,
			raw: RawUsage{
				InputTokens:     1_000_000,
				OutputTokens:    200_000,
				CacheReadTokens: 400_000,
				ThoughtsTokens:  300_000,
			},
			wantUsage: core.LLMUsage{
				InputTokens:     600_000,
				OutputTokens:    500_000,
				CacheReadTokens: 400_000,
			},
			wantUSD: 0.09 + 0.30 + 0.015,
		},
		{
			name:     "provider mismatch fails lookup",
			model:    "gpt-5.2",
			provider: ProviderAnthropic,
			raw:      RawUsage{InputTokens: 100},
			wantErr:  ErrUnknownModel,
			anyErr:   true,
		},
		{
			name:     "unsupported provider fails",
			model:    "gpt-5.2",
			provider: Provider("xai"),
			raw:      RawUsage{InputTokens: 100},
			wantErr:  ErrUnsupportedProvider,
			anyErr:   true,
		},
		{
			name:     "empty model fails",
			model:    "",
			provider: ProviderOpenAI,
			raw:      RawUsage{InputTokens: 100},
			anyErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotUsage, gotUSD, err := tbl.Calculate(tc.model, tc.provider, tc.raw)
			if tc.anyErr {
				assertPricingError(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertUsageEqual(t, gotUsage, tc.wantUsage)
			assertApproxUSD(t, gotUSD, tc.wantUSD)
			assertApproxUSD(t, gotUsage.CostUSD, tc.wantUSD)
		})
	}
}

func assertPricingError(t *testing.T, err, wantErr error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if wantErr != nil && !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}
}

func TestPricingTableHotReloadFormats(t *testing.T) {
	dir := t.TempDir()
	tbl, err := NewPricingTable(examplePricingMap())
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}

	// Failed Reload preserves existing table.
	if err := tbl.Reload(map[string]config.ModelPricing{"openai/gpt-5.2": {Input: -5}}); err == nil {
		t.Fatal("expected invalid reload error")
	}
	if _, ok := tbl.Lookup("anthropic/claude-opus-4-6"); !ok {
		t.Fatal("expected existing table preserved after failed Reload")
	}

	tests := []struct {
		name        string
		filename    string
		content     string
		wantModel   string
		wantInput   float64
		absentModel string
	}{
		{
			name:        "yaml direct map",
			filename:    "pricing.yaml",
			content:     "\"openai/gpt-5.2\":\n  input: 5.0\n  output: 20.0\n  cache_read: 1.25\n  cache_write: 0.0\n",
			wantModel:   "openai/gpt-5.2",
			wantInput:   5.0,
			absentModel: "anthropic/claude-opus-4-6",
		},
		{
			name:      "yaml wrapped pricing_usd_per_1m",
			filename:  "wrapped.yml",
			content:   "pricing_usd_per_1m:\n  \"google/gemini-2.5-flash\": { input: 0.30, output: 1.20, cache_read: 0.075, cache_write: 0.0 }\n",
			wantModel: "google/gemini-2.5-flash",
			wantInput: 0.30,
		},
		{
			name:      "json direct map",
			filename:  "pricing.json",
			content:   `{"anthropic/claude-opus-4-6":{"input":12.0,"output":60.0,"cache_read":1.2,"cache_write":15.0}}`,
			wantModel: "anthropic/claude-opus-4-6",
			wantInput: 12.0,
		},
		{
			name:      "json wrapped pricing_usd_per_1m",
			filename:  "wrapped.json",
			content:   `{"pricing_usd_per_1m":{"openai/gpt-5.2":{"input":3.0,"output":12.0,"cache_read":0.75,"cache_write":0}}}`,
			wantModel: "openai/gpt-5.2",
			wantInput: 3.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, tc.filename), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write %s: %v", tc.filename, err)
			}
			if err := tbl.ReloadFromFile(dir, tc.filename); err != nil {
				t.Fatalf("ReloadFromFile(%s): %v", tc.filename, err)
			}
			got, ok := tbl.Lookup(tc.wantModel)
			if !ok {
				t.Fatalf("expected %s after reload", tc.wantModel)
			}
			assertApproxUSD(t, got.Input, tc.wantInput)
			if tc.absentModel != "" {
				if _, exists := tbl.Lookup(tc.absentModel); exists {
					t.Fatalf("expected old model %s removed on reload", tc.absentModel)
				}
			}
		})
	}
}

func TestPricingTableReloadFromFileErrorsAndOpenRoot(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()

	outsideFile := filepath.Join(outsideDir, "secret.yaml")
	if err := os.WriteFile(outsideFile, []byte("\"openai/gpt-5.2\": { input: 99, output: 99 }\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "escape.yaml")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	tbl, err := NewPricingTable(map[string]config.ModelPricing{
		"openai/gpt-5.2": {Input: 3.0, Output: 12.0, CacheRead: 0.75},
	})
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}

	invalidFiles := []struct {
		name    string
		dir     string
		file    string
		content string
	}{
		{name: "empty dir", dir: "", file: "wrapped.json"},
		{name: "empty filename", dir: dir, file: ""},
		{name: "missing file", dir: dir, file: "missing.yaml"},
		{name: "dotdot traversal blocked by OpenRoot", dir: dir, file: "../secret.yaml"},
		{name: "symlink escape blocked by OpenRoot", dir: dir, file: "escape.yaml"},
		{name: "empty content", dir: dir, file: "empty.yaml", content: "   \n"},
		{name: "unknown yaml field", dir: dir, file: "unknown.yaml", content: "\"openai/gpt-5.2\": { input: 1, bogus: 2 }\n"},
		{name: "unknown json field", dir: dir, file: "unknown.json", content: `{"openai/gpt-5.2":{"input":1,"bogus":2}}`},
		{name: "trailing yaml doc", dir: dir, file: "multi.yaml", content: "\"openai/gpt-5.2\": {input: 1}\n---\n\"openai/gpt-5.2\": {input: 2}\n"},
		{name: "trailing json garbage", dir: dir, file: "trailing.json", content: `{"openai/gpt-5.2":{"input":1}}{}`},
		{name: "negative rate in file", dir: dir, file: "neg.json", content: `{"openai/gpt-5.2":{"input":-1}}`},
	}

	for _, tc := range invalidFiles {
		t.Run(tc.name, func(t *testing.T) {
			if tc.content != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.content), 0o600); err != nil {
					t.Fatalf("write fixture %s: %v", tc.file, err)
				}
			}
			if err := tbl.ReloadFromFile(tc.dir, tc.file); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			stillThere, ok := tbl.Lookup("openai/gpt-5.2")
			if !ok {
				t.Fatal("expected previous pricing intact after failed ReloadFromFile")
			}
			assertApproxUSD(t, stillThere.Input, 3.0)
		})
	}
}

func TestPricingTableConcurrentReloadAndCalculate(t *testing.T) {
	tbl, err := NewPricingTable(examplePricingMap())
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				if id%2 == 0 {
					_, _, _ = tbl.Calculate("anthropic/claude-opus-4-6", ProviderAnthropic, RawUsage{
						InputTokens:  int64(100 + i),
						OutputTokens: 50,
					})
					_ = tbl.Models()
				} else {
					m := examplePricingMap()
					entry := m["anthropic/claude-opus-4-6"]
					entry.Input = 15.0 + float64(i%5)
					m["anthropic/claude-opus-4-6"] = entry
					_ = tbl.Reload(m)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestPricingTableNilReceiver(t *testing.T) {
	var nilTbl *PricingTable
	if err := nilTbl.Reload(nil); err == nil {
		t.Fatal("expected error on nil Reload")
	}
	if err := nilTbl.ReloadFromFile(t.TempDir(), "x.json"); err == nil {
		t.Fatal("expected error on nil ReloadFromFile")
	}
	if _, ok := nilTbl.Lookup("openai/gpt-5.2"); ok {
		t.Fatal("expected false Lookup on nil table")
	}
	if got := nilTbl.Models(); len(got) > 0 {
		t.Fatalf("expected empty Models on nil table, got %v", got)
	}
	if _, err := nilTbl.CostUSD("openai/gpt-5.2", core.LLMUsage{}); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("expected ErrUnknownModel on nil table, got %v", err)
	}
}
