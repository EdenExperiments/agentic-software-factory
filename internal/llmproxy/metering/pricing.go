package metering

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	perMillionTokens    = 1_000_000.0
	maxPricingFileBytes = 4 << 20 // 4 MiB safety ceiling
)

var (
	// ErrUnknownModel indicates no pricing entry exists for the requested model.
	ErrUnknownModel = errors.New("unknown pricing model")
	// ErrInvalidPricing indicates invalid or negative pricing rates.
	ErrInvalidPricing = errors.New("invalid pricing configuration")
)

// PricingTable stores thread-safe, atomically reloadable 4-bucket USD per 1M
// token pricing keyed by canonical model ID (e.g. "anthropic/claude-opus-4-6").
type PricingTable struct {
	prices atomic.Pointer[map[string]config.ModelPricing]
}

// NewPricingTable constructs a PricingTable validated and copied from prices.
func NewPricingTable(prices map[string]config.ModelPricing) (*PricingTable, error) {
	t := &PricingTable{}
	if err := t.Reload(prices); err != nil {
		return nil, err
	}
	return t, nil
}

// Reload validates prices and atomically replaces the active pricing table.
// On validation failure, the previous table remains unchanged.
func (t *PricingTable) Reload(prices map[string]config.ModelPricing) error {
	if t == nil {
		return errors.New("pricing table is nil")
	}
	cloned, err := cloneAndValidatePrices(prices)
	if err != nil {
		return err
	}
	t.prices.Store(&cloned)
	return nil
}

// ReloadFromFile loads 4-bucket pricing from filename inside dir using
// os.OpenRoot(dir) to prevent symlink and path-traversal escapes, and
// atomically replaces the active pricing table on success.
func (t *PricingTable) ReloadFromFile(dir, filename string) error {
	if t == nil {
		return errors.New("pricing table is nil")
	}
	if strings.TrimSpace(dir) == "" {
		return errors.New("pricing directory must not be empty")
	}
	if strings.TrimSpace(filename) == "" {
		return errors.New("pricing filename must not be empty")
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open pricing directory %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(filename)
	if err != nil {
		return fmt.Errorf("open pricing file %q: %w", filename, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxPricingFileBytes+1))
	if err != nil {
		return fmt.Errorf("read pricing file %q: %w", filename, err)
	}
	if int64(len(data)) > maxPricingFileBytes {
		return fmt.Errorf("pricing file %q exceeds %d bytes", filename, maxPricingFileBytes)
	}

	parsed, err := decodePricingFile(filename, data)
	if err != nil {
		return fmt.Errorf("decode pricing file %q: %w", filename, err)
	}
	return t.Reload(parsed)
}

// Lookup returns the configured 4-bucket pricing for canonical model ID.
func (t *PricingTable) Lookup(model string) (config.ModelPricing, bool) {
	if t == nil || strings.TrimSpace(model) == "" {
		return config.ModelPricing{}, false
	}
	snapshot := t.prices.Load()
	if snapshot == nil {
		return config.ModelPricing{}, false
	}
	p, ok := (*snapshot)[model]
	return p, ok
}

// Models returns the sorted list of canonical model IDs currently configured.
func (t *PricingTable) Models() []string {
	if t == nil {
		return nil
	}
	snapshot := t.prices.Load()
	if snapshot == nil || len(*snapshot) <= 0 {
		return nil
	}
	out := make([]string, 0, len(*snapshot))
	for k := range *snapshot {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// CostUSD calculates the 4-bucket USD cost for an already-normalized usage struct.
func (t *PricingTable) CostUSD(model string, usage core.LLMUsage) (float64, error) {
	if strings.TrimSpace(model) == "" {
		return 0, errors.New("model must not be empty")
	}
	if err := validateLLMUsageCounts(usage); err != nil {
		return 0, err
	}
	price, ok := t.Lookup(model)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownModel, model)
	}
	return computeCostUSD(price, usage)
}

// Calculate normalizes raw provider usage, computes 4-bucket USD cost against
// canonical model pricing (falling back to "<provider>/<model>" when model has
// no provider prefix), and returns the populated core.LLMUsage and cost.
func (t *PricingTable) Calculate(model string, provider Provider, raw RawUsage) (core.LLMUsage, float64, error) {
	if strings.TrimSpace(model) == "" {
		return core.LLMUsage{}, 0, errors.New("model must not be empty")
	}
	usage, err := NormalizeUsageChecked(provider, raw)
	if err != nil {
		return core.LLMUsage{}, 0, err
	}

	price, ok := t.lookupForProvider(model, provider)
	if !ok {
		return core.LLMUsage{}, 0, fmt.Errorf("%w: %q", ErrUnknownModel, model)
	}

	cost, err := computeCostUSD(price, usage)
	if err != nil {
		return core.LLMUsage{}, 0, err
	}
	usage.CostUSD = cost
	return usage, cost, nil
}

func (t *PricingTable) lookupForProvider(model string, provider Provider) (config.ModelPricing, bool) {
	if price, ok := t.Lookup(model); ok {
		return price, true
	}
	if !strings.Contains(model, "/") && provider.IsValid() {
		return t.Lookup(string(provider) + "/" + model)
	}
	return config.ModelPricing{}, false
}

func computeCostUSD(price config.ModelPricing, usage core.LLMUsage) (float64, error) {
	inCount := float64(usage.InputTokens)
	outCount := float64(usage.OutputTokens)
	readCount := float64(usage.CacheReadTokens)
	writeCount := float64(usage.CacheWriteTokens)

	total := (inCount*price.Input +
		outCount*price.Output +
		readCount*price.CacheRead +
		writeCount*price.CacheWrite) / perMillionTokens
	if math.IsNaN(total) || math.IsInf(total, 0) {
		return 0, fmt.Errorf("%w: computed cost is non-finite", ErrInvalidPricing)
	}
	return total, nil
}

func validateLLMUsageCounts(usage core.LLMUsage) error {
	counts := [4]struct {
		name string
		val  int64
	}{
		{"input", usage.InputTokens},
		{"output", usage.OutputTokens},
		{"cache_read", usage.CacheReadTokens},
		{"cache_write", usage.CacheWriteTokens},
	}
	for _, item := range counts {
		if item.val < 0 {
			return fmt.Errorf("negative %s count %d", item.name, item.val)
		}
	}
	return nil
}

func cloneAndValidatePrices(prices map[string]config.ModelPricing) (map[string]config.ModelPricing, error) {
	cloned := make(map[string]config.ModelPricing, len(prices))
	for model, p := range prices {
		if strings.TrimSpace(model) == "" {
			return nil, fmt.Errorf("%w: model key must not be empty", ErrInvalidPricing)
		}
		if err := validateModelPricing(model, p); err != nil {
			return nil, err
		}
		cloned[model] = p
	}
	return cloned, nil
}

func validateModelPricing(model string, p config.ModelPricing) error {
	buckets := [4]struct {
		name string
		rate float64
	}{
		{"input", p.Input},
		{"output", p.Output},
		{"cache_read", p.CacheRead},
		{"cache_write", p.CacheWrite},
	}
	for _, b := range buckets {
		if math.IsNaN(b.rate) || math.IsInf(b.rate, 0) || b.rate < 0 {
			return fmt.Errorf("%w: %s.%s must be finite and >= 0, got %v", ErrInvalidPricing, model, b.name, b.rate)
		}
	}
	return nil
}

type jsonModelPricing struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

func decodePricingFile(filename string, data []byte) (map[string]config.ModelPricing, error) {
	if len(bytes.TrimSpace(data)) <= 0 {
		return nil, errors.New("pricing file must not be empty")
	}
	if strings.EqualFold(filepath.Ext(filename), ".json") {
		return decodePricingJSON(data)
	}
	return decodePricingYAML(data)
}

func decodePricingJSON(data []byte) (map[string]config.ModelPricing, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) <= 0 || trimmed[0] != '{' {
		return nil, errors.New("json pricing root must be an object")
	}

	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("parse json object: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing json content")
	}

	target := trimmed
	if len(top) == 1 {
		if nested, hasWrapper := top["pricing_usd_per_1m"]; hasWrapper {
			nestedTrimmed := bytes.TrimSpace(nested)
			if len(nestedTrimmed) <= 0 || nestedTrimmed[0] != '{' {
				return nil, errors.New("pricing_usd_per_1m must be a json object")
			}
			target = nestedTrimmed
		}
	}

	var rawPrices map[string]jsonModelPricing
	strictDec := json.NewDecoder(bytes.NewReader(target))
	strictDec.DisallowUnknownFields()
	if err := strictDec.Decode(&rawPrices); err != nil {
		return nil, fmt.Errorf("decode pricing entries: %w", err)
	}

	out := make(map[string]config.ModelPricing, len(rawPrices))
	for k, v := range rawPrices {
		out[k] = config.ModelPricing{
			Input:      v.Input,
			Output:     v.Output,
			CacheRead:  v.CacheRead,
			CacheWrite: v.CacheWrite,
		}
	}
	return out, nil
}

func decodePricingYAML(data []byte) (map[string]config.ModelPricing, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing yaml document")
		}
		return nil, fmt.Errorf("trailing yaml content: %w", err)
	}

	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("yaml pricing root must be a mapping")
	}

	if hasSinglePricingWrapperKey(root) {
		var wrapper struct {
			PricingUSDPer1M map[string]config.ModelPricing `yaml:"pricing_usd_per_1m"`
		}
		strictDec := yaml.NewDecoder(bytes.NewReader(data))
		strictDec.KnownFields(true)
		if err := strictDec.Decode(&wrapper); err != nil {
			return nil, fmt.Errorf("decode wrapped yaml pricing: %w", err)
		}
		return wrapper.PricingUSDPer1M, nil
	}

	var prices map[string]config.ModelPricing
	strictDec := yaml.NewDecoder(bytes.NewReader(data))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(&prices); err != nil {
		return nil, fmt.Errorf("decode yaml pricing: %w", err)
	}
	return prices, nil
}

func hasSinglePricingWrapperKey(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode || len(node.Content) != 2 {
		return false
	}
	return node.Content[0].Value == "pricing_usd_per_1m" && node.Content[1].Kind == yaml.MappingNode
}
