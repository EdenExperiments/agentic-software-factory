package llmproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	runCredentialBytes  = 32
	runCredentialPrefix = "lpx_"
)

var (
	// ErrUnauthorized indicates missing, malformed, unknown, or wrong-bridge run credentials.
	ErrUnauthorized = errors.New("unauthorized run token")
	// ErrBridgeMismatch indicates a valid token was presented on the wrong isolated bridge.
	ErrBridgeMismatch = fmt.Errorf("%w: bridge mismatch", ErrUnauthorized)
	// ErrRunRevoked indicates the run token has been revoked or cancelled.
	ErrRunRevoked = errors.New("run token revoked")
	// ErrRunExists indicates a run with the same RunID is already registered.
	ErrRunExists = errors.New("run already registered")
	// ErrRunNotFound indicates no registered run exists for the given RunID.
	ErrRunNotFound = errors.New("run not found")
)

// Bridge identifies which isolated Docker --internal network bridge a run token is bound to.
type Bridge string

const (
	BridgeWriter    Bridge = "writer"
	BridgeUntrusted Bridge = "untrusted"
)

// IsValid reports whether b is a supported proxy bridge.
func (b Bridge) IsValid() bool {
	switch b {
	case BridgeWriter, BridgeUntrusted:
		return true
	default:
		return false
	}
}

// RunSpec configures a run registration and its per-run allowlist and budget metadata.
type RunSpec struct {
	RunID             string
	RepoFullName      string
	TaskKey           string
	Pool              core.BudgetPool
	ReservationID     string
	ClaimEpoch        int64
	Provider          metering.Provider
	Protocol          config.ProviderProtocol
	Models            []string
	Bridge            Bridge
	MaxCostUSD        float64
	MaxTokens         int64
	TaskCapUSD        float64
	RepoDailyCapUSD   float64
	GlobalDailyCapUSD float64
	PreflightUSD      float64
}

// UsageRecord stores metered or estimated 4-bucket usage for a single proxied request.
type UsageRecord struct {
	RequestID    string
	Endpoint     metering.Endpoint
	Model        string
	Provider     metering.Provider
	Usage        core.LLMUsage
	Estimated    bool
	Aborted      bool
	FinishReason string
	RecordedAt   time.Time
}

// RunMetadata is a thread-safe snapshot of a registered run's metadata, accumulated
// usage records, and active cancellation state.
type RunMetadata struct {
	RunID             string
	RepoFullName      string
	TaskKey           string
	Pool              core.BudgetPool
	ReservationID     string
	ClaimEpoch        int64
	Provider          metering.Provider
	Protocol          config.ProviderProtocol
	Models            []string
	Bridge            Bridge
	MaxCostUSD        float64
	MaxTokens         int64
	TaskCapUSD        float64
	RepoDailyCapUSD   float64
	GlobalDailyCapUSD float64
	PreflightUSD      float64
	Revoked           bool
	RevokeReason      string
	UsageRecords      []UsageRecord
	TotalUsage        core.LLMUsage
	ActiveRequests    int
}

// TotalTokens returns the sum of all 4 token buckets accumulated across the run.
func (m RunMetadata) TotalTokens() int64 {
	return m.TotalUsage.InputTokens +
		m.TotalUsage.OutputTokens +
		m.TotalUsage.CacheReadTokens +
		m.TotalUsage.CacheWriteTokens
}

// RegistryConfig configures RunTokenRegistry behavior.
type RegistryConfig struct {
	Clock      core.Clock
	Classifier *secretclassifier.Classifier
	RandReader io.Reader
}

type runEntry struct {
	spec         RunSpec
	credHash     [sha256.Size]byte
	revoked      bool
	revokeReason string
	usageRecords []UsageRecord
	totalUsage   core.LLMUsage
	cancels      map[uint64]context.CancelFunc
}

func (e *runEntry) snapshotLocked() RunMetadata {
	models := slices.Clone(e.spec.Models)
	records := slices.Clone(e.usageRecords)
	return RunMetadata{
		RunID:             e.spec.RunID,
		RepoFullName:      e.spec.RepoFullName,
		TaskKey:           e.spec.TaskKey,
		Pool:              e.spec.Pool,
		ReservationID:     e.spec.ReservationID,
		ClaimEpoch:        e.spec.ClaimEpoch,
		Provider:          e.spec.Provider,
		Protocol:          e.spec.Protocol,
		Models:            models,
		Bridge:            e.spec.Bridge,
		MaxCostUSD:        e.spec.MaxCostUSD,
		MaxTokens:         e.spec.MaxTokens,
		TaskCapUSD:        e.spec.TaskCapUSD,
		RepoDailyCapUSD:   e.spec.RepoDailyCapUSD,
		GlobalDailyCapUSD: e.spec.GlobalDailyCapUSD,
		PreflightUSD:      e.spec.PreflightUSD,
		Revoked:           e.revoked,
		RevokeReason:      e.revokeReason,
		UsageRecords:      records,
		TotalUsage:        e.totalUsage,
		ActiveRequests:    len(e.cancels),
	}
}

type utcWallClock struct{}

func (utcWallClock) Now() time.Time {
	return time.Now().UTC()
}

// RunTokenRegistry manages high-entropy per-run bearer credentials, per-bridge
// isolation, per-run metadata, accumulated usage, and active request CancelFuncs.
type RunTokenRegistry struct {
	mu           sync.RWMutex
	entries      map[string]*runEntry
	nextCancelID uint64
	clock        core.Clock
	classifier   *secretclassifier.Classifier
	randReader   io.Reader
}

// NewRunTokenRegistry constructs a thread-safe RunTokenRegistry.
func NewRunTokenRegistry(cfg RegistryConfig) *RunTokenRegistry {
	clk := cfg.Clock
	if clk == nil {
		clk = utcWallClock{}
	}
	reader := cfg.RandReader
	if reader == nil {
		reader = rand.Reader
	}
	return &RunTokenRegistry{
		entries:    make(map[string]*runEntry),
		clock:      clk,
		classifier: cfg.Classifier,
		randReader: reader,
	}
}

// Register creates a new run entry, generates a CSPRNG credential, optionally
// registers it as a literal secret in secretclassifier, and returns the bearer credential.
func (r *RunTokenRegistry) Register(spec RunSpec) (string, error) {
	if err := validateRunSpec(spec); err != nil {
		return "", err
	}

	rawCred, err := generateRunCredential(r.randReader)
	if err != nil {
		return "", err
	}
	credHash := sha256.Sum256([]byte(rawCred))

	clonedSpec := spec
	clonedSpec.Models = slices.Clone(spec.Models)

	r.mu.Lock()
	if _, exists := r.entries[spec.RunID]; exists {
		r.mu.Unlock()
		return "", fmt.Errorf("%w: %s", ErrRunExists, spec.RunID)
	}
	r.entries[spec.RunID] = &runEntry{
		spec:     clonedSpec,
		credHash: credHash,
		cancels:  make(map[uint64]context.CancelFunc),
	}
	r.mu.Unlock()

	if r.classifier != nil {
		r.classifier.RegisterLiteral("llmproxy_run_token", rawCred)
	}
	return rawCred, nil
}

// Authenticate validates candidate against registered runs using constant-time
// comparison and enforces per-bridge isolation and revocation state.
func (r *RunTokenRegistry) Authenticate(bridge Bridge, candidate string) (RunMetadata, error) {
	if !bridge.IsValid() || len(candidate) <= 0 {
		return RunMetadata{}, ErrUnauthorized
	}
	candHash := sha256.Sum256([]byte(candidate))

	r.mu.RLock()
	defer r.mu.RUnlock()

	var matched *runEntry
	for _, entry := range r.entries {
		if subtle.ConstantTimeCompare(entry.credHash[:], candHash[:]) == 1 {
			matched = entry
		}
	}
	if matched == nil {
		return RunMetadata{}, ErrUnauthorized
	}
	if matched.spec.Bridge != bridge {
		return RunMetadata{}, fmt.Errorf("%w: presented on %s bridge", ErrBridgeMismatch, bridge)
	}
	snap := matched.snapshotLocked()
	if matched.revoked {
		return snap, fmt.Errorf("%w: %s", ErrRunRevoked, matched.revokeReason)
	}
	return snap, nil
}

// Get returns a snapshot of the run metadata for runID, if registered.
func (r *RunTokenRegistry) Get(runID string) (RunMetadata, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[runID]
	if !ok {
		return RunMetadata{}, false
	}
	return entry.snapshotLocked(), true
}

// RecordUsage appends a usage record to runID and updates its cumulative 4-bucket totals.
func (r *RunTokenRegistry) RecordUsage(runID string, rec UsageRecord) error {
	if rec.RecordedAt.IsZero() {
		rec.RecordedAt = r.clock.Now().UTC()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.entries[runID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	entry.usageRecords = append(entry.usageRecords, rec)
	entry.totalUsage.InputTokens += rec.Usage.InputTokens
	entry.totalUsage.OutputTokens += rec.Usage.OutputTokens
	entry.totalUsage.CacheReadTokens += rec.Usage.CacheReadTokens
	entry.totalUsage.CacheWriteTokens += rec.Usage.CacheWriteTokens
	entry.totalUsage.CostUSD += rec.Usage.CostUSD
	return nil
}

// RegisterCancel registers an active in-flight request CancelFunc for runID.
// If the run is already revoked, cancel is invoked immediately and ErrRunRevoked is returned.
func (r *RunTokenRegistry) RegisterCancel(runID string, cancel context.CancelFunc) (uint64, error) {
	if cancel == nil {
		return 0, errors.New("cancel func must not be nil")
	}

	r.mu.Lock()
	entry, ok := r.entries[runID]
	if !ok {
		r.mu.Unlock()
		cancel()
		return 0, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	if entry.revoked {
		reason := entry.revokeReason
		r.mu.Unlock()
		cancel()
		return 0, fmt.Errorf("%w: %s", ErrRunRevoked, reason)
	}
	r.nextCancelID++
	id := r.nextCancelID
	entry.cancels[id] = cancel
	r.mu.Unlock()
	return id, nil
}

// UnregisterCancel removes a completed request CancelFunc from runID.
func (r *RunTokenRegistry) UnregisterCancel(runID string, cancelID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if entry, ok := r.entries[runID]; ok {
		delete(entry.cancels, cancelID)
	}
}

// CancelActiveRequests cancels all currently in-flight requests for runID without
// permanently revoking the run credential.
func (r *RunTokenRegistry) CancelActiveRequests(runID string) int {
	r.mu.Lock()
	entry, ok := r.entries[runID]
	if !ok || len(entry.cancels) == 0 {
		r.mu.Unlock()
		return 0
	}
	cancels := drainCancelsLocked(entry)
	r.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	return len(cancels)
}

// RevokeRun marks runID as revoked and immediately invokes all active request CancelFuncs.
func (r *RunTokenRegistry) RevokeRun(runID, reason string) int {
	r.mu.Lock()
	entry, ok := r.entries[runID]
	if !ok {
		r.mu.Unlock()
		return 0
	}
	entry.revoked = true
	if strings.TrimSpace(reason) != "" {
		entry.revokeReason = reason
	} else if entry.revokeReason == "" {
		entry.revokeReason = "revoked"
	}
	cancels := drainCancelsLocked(entry)
	r.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	return len(cancels)
}

// Unregister revokes active requests for runID and removes the entry from the registry.
func (r *RunTokenRegistry) Unregister(runID string) {
	r.mu.Lock()
	entry, ok := r.entries[runID]
	if !ok {
		r.mu.Unlock()
		return
	}
	entry.revoked = true
	if entry.revokeReason == "" {
		entry.revokeReason = "unregistered"
	}
	cancels := drainCancelsLocked(entry)
	delete(r.entries, runID)
	r.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

func drainCancelsLocked(entry *runEntry) []context.CancelFunc {
	if len(entry.cancels) == 0 {
		return nil
	}
	out := make([]context.CancelFunc, 0, len(entry.cancels))
	for id, fn := range entry.cancels {
		out = append(out, fn)
		delete(entry.cancels, id)
	}
	return out
}

func generateRunCredential(reader io.Reader) (string, error) {
	buf := make([]byte, runCredentialBytes)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("generate run credential: %w", err)
	}
	return runCredentialPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func validateRunSpec(spec RunSpec) error {
	if strings.TrimSpace(spec.RunID) == "" {
		return errors.New("run_id must not be empty")
	}
	if err := validateRunSpecProvider(spec.Provider, spec.Protocol); err != nil {
		return err
	}
	if !spec.Bridge.IsValid() {
		return fmt.Errorf("invalid proxy bridge %q", spec.Bridge)
	}
	if spec.Pool != "" && !spec.Pool.IsValid() {
		return fmt.Errorf("invalid budget pool %q", spec.Pool)
	}
	if spec.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be >= 0, got %d", spec.MaxTokens)
	}
	floatChecks := []struct {
		name string
		val  float64
	}{
		{"max_cost_usd", spec.MaxCostUSD},
		{"task_cap_usd", spec.TaskCapUSD},
		{"repo_daily_cap_usd", spec.RepoDailyCapUSD},
		{"global_daily_cap_usd", spec.GlobalDailyCapUSD},
		{"preflight_usd", spec.PreflightUSD},
	}
	for _, fc := range floatChecks {
		if math.IsNaN(fc.val) || math.IsInf(fc.val, 0) || fc.val < 0 {
			return fmt.Errorf("%s must be finite and >= 0, got %v", fc.name, fc.val)
		}
	}
	return nil
}

func validateRunSpecProvider(provider metering.Provider, proto config.ProviderProtocol) error {
	name := string(provider)
	if !config.IsValidProviderName(name) {
		return fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, provider)
	}
	if proto != "" {
		if !proto.IsValid() {
			return fmt.Errorf("%w: protocol %q", metering.ErrUnsupportedProvider, proto)
		}
		return nil
	}
	if _, ok := config.InferProviderProtocol(name); !ok {
		return fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, provider)
	}
	return nil
}
