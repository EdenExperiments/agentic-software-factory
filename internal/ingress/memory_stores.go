package ingress

import (
	"context"
	"sync"
	"time"
)

// MemoryETagCacheStore is a thread-safe in-memory ETagCacheStore implementation.
type MemoryETagCacheStore struct {
	mu      sync.RWMutex
	entries map[string]ETagCacheEntry
}

// NewMemoryETagCacheStore constructs an empty MemoryETagCacheStore.
func NewMemoryETagCacheStore() *MemoryETagCacheStore {
	return &MemoryETagCacheStore{
		entries: make(map[string]ETagCacheEntry),
	}
}

// Get returns the cached ETag entry for streamKey if present.
func (s *MemoryETagCacheStore) Get(_ context.Context, streamKey string) (ETagCacheEntry, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.entries[streamKey]
	if !ok {
		return ETagCacheEntry{}, false, nil
	}
	if entry.HighWaterAt != nil {
		hw := *entry.HighWaterAt
		entry.HighWaterAt = &hw
	}
	return entry, true, nil
}

// Put stores or updates an ETag cache entry.
func (s *MemoryETagCacheStore) Put(_ context.Context, entry ETagCacheEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry.HighWaterAt != nil {
		hw := *entry.HighWaterAt
		entry.HighWaterAt = &hw
	}
	s.entries[entry.StreamKey] = entry
	return nil
}

type webhookDeliveryRecord struct {
	eventType string
	expiresAt time.Time
}

// MemoryWebhookDedupStore is a thread-safe in-memory WebhookDedupStore with TTL pruning.
type MemoryWebhookDedupStore struct {
	mu         sync.Mutex
	deliveries map[string]webhookDeliveryRecord
	nowFn      func() time.Time
}

// NewMemoryWebhookDedupStore constructs an empty MemoryWebhookDedupStore.
func NewMemoryWebhookDedupStore(nowFn func() time.Time) *MemoryWebhookDedupStore {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &MemoryWebhookDedupStore{
		deliveries: make(map[string]webhookDeliveryRecord),
		nowFn:      nowFn,
	}
}

// RecordDelivery records deliveryID until expiresAt and reports whether it was already seen.
func (s *MemoryWebhookDedupStore) RecordDelivery(
	_ context.Context,
	deliveryID string,
	eventType string,
	expiresAt time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	if rec, ok := s.deliveries[deliveryID]; ok && rec.expiresAt.After(now) {
		return true, nil
	}
	s.deliveries[deliveryID] = webhookDeliveryRecord{
		eventType: eventType,
		expiresAt: expiresAt,
	}
	return false, nil
}

// Prune removes expired webhook delivery records.
func (s *MemoryWebhookDedupStore) Prune(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := 0
	for id, rec := range s.deliveries {
		if !rec.expiresAt.After(now) {
			delete(s.deliveries, id)
			removed++
		}
	}
	return removed
}

type processedEventRecord struct {
	source    EventSource
	expiresAt time.Time
}

// MemoryProcessedEventStore is a thread-safe in-memory ProcessedEventStore with TTL pruning.
type MemoryProcessedEventStore struct {
	mu     sync.Mutex
	events map[string]processedEventRecord
	nowFn  func() time.Time
}

// NewMemoryProcessedEventStore constructs an empty MemoryProcessedEventStore.
func NewMemoryProcessedEventStore(nowFn func() time.Time) *MemoryProcessedEventStore {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &MemoryProcessedEventStore{
		events: make(map[string]processedEventRecord),
		nowFn:  nowFn,
	}
}

// MarkProcessed records eventKey until expiresAt and reports whether it was already processed.
func (s *MemoryProcessedEventStore) MarkProcessed(
	_ context.Context,
	eventKey string,
	source EventSource,
	expiresAt time.Time,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	if rec, ok := s.events[eventKey]; ok && rec.expiresAt.After(now) {
		return true, nil
	}
	s.events[eventKey] = processedEventRecord{
		source:    source,
		expiresAt: expiresAt,
	}
	return false, nil
}

// Prune removes expired processed event records.
func (s *MemoryProcessedEventStore) Prune(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := 0
	for k, rec := range s.events {
		if !rec.expiresAt.After(now) {
			delete(s.events, k)
			removed++
		}
	}
	return removed
}

// MemoryEventSink is a thread-safe in-memory EventSink for tests and local runs.
type MemoryEventSink struct {
	mu     sync.Mutex
	events []DomainEvent
}

// NewMemoryEventSink constructs an empty MemoryEventSink.
func NewMemoryEventSink() *MemoryEventSink {
	return &MemoryEventSink{}
}

// Emit appends the DomainEvent to the in-memory slice.
func (s *MemoryEventSink) Emit(_ context.Context, event DomainEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

// Events returns a copy of all emitted DomainEvents.
func (s *MemoryEventSink) Events() []DomainEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]DomainEvent, len(s.events))
	copy(out, s.events)
	return out
}
