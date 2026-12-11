package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultAuditListLimit = 50
	maxAuditListLimit     = 500
)

// PostgresETagCacheStore persists ingress conditional polling cursors in ops.etag_cache.
type PostgresETagCacheStore struct {
	pool  *pgxpool.Pool
	clock core.Clock
}

var _ ingress.ETagCacheStore = (*PostgresETagCacheStore)(nil)

// NewPostgresETagCacheStore constructs a PostgresETagCacheStore backed by an ops_role pool.
func NewPostgresETagCacheStore(pool *pgxpool.Pool, clk core.Clock) (*PostgresETagCacheStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	if clk == nil {
		clk = wallClock{}
	}
	return &PostgresETagCacheStore{pool: pool, clock: clk}, nil
}

// Get retrieves the cached ETag entry for streamKey from ops.etag_cache.
func (s *PostgresETagCacheStore) Get(ctx context.Context, streamKey string) (ingress.ETagCacheEntry, bool, error) {
	if err := ctx.Err(); err != nil {
		return ingress.ETagCacheEntry{}, false, err
	}
	if isBlank(streamKey) {
		return ingress.ETagCacheEntry{}, false, errors.New("stream_key must not be empty")
	}

	var entry ingress.ETagCacheEntry
	var etagPtr *string
	var hwPtr *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT stream_key, etag, high_water_at, poll_interval_s, updated_at
		FROM ops.etag_cache
		WHERE stream_key = $1
	`, streamKey).Scan(&entry.StreamKey, &etagPtr, &hwPtr, &entry.PollIntervalSeconds, &entry.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ingress.ETagCacheEntry{}, false, nil
	}
	if err != nil {
		return ingress.ETagCacheEntry{}, false, fmt.Errorf("get etag cache %q: %w", streamKey, err)
	}
	if etagPtr != nil {
		entry.ETag = *etagPtr
	}
	if hwPtr != nil {
		hw := hwPtr.UTC()
		entry.HighWaterAt = &hw
	}
	entry.UpdatedAt = entry.UpdatedAt.UTC()
	return entry, true, nil
}

// Put upserts an ETag cache entry into ops.etag_cache.
func (s *PostgresETagCacheStore) Put(ctx context.Context, entry ingress.ETagCacheEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isBlank(entry.StreamKey) {
		return errors.New("stream_key must not be empty")
	}
	if entry.PollIntervalSeconds < 0 {
		return errors.New("poll_interval_seconds must not be negative")
	}

	var etagArg *string
	if entry.ETag != "" {
		etagVal := entry.ETag
		etagArg = &etagVal
	}
	var hwArg *time.Time
	if entry.HighWaterAt != nil {
		hw := entry.HighWaterAt.UTC()
		hwArg = &hw
	}
	updatedAt := entry.UpdatedAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = s.clock.Now().UTC()
	}

	if _, err := s.pool.Exec(ctx, `
		INSERT INTO ops.etag_cache (stream_key, etag, high_water_at, poll_interval_s, updated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (stream_key) DO UPDATE
		SET etag = EXCLUDED.etag,
			high_water_at = EXCLUDED.high_water_at,
			poll_interval_s = EXCLUDED.poll_interval_s,
			updated_at = EXCLUDED.updated_at
	`, entry.StreamKey, etagArg, hwArg, entry.PollIntervalSeconds, updatedAt); err != nil {
		return fmt.Errorf("put etag cache %q: %w", entry.StreamKey, err)
	}
	return nil
}

// PostgresWebhookDedupStore deduplicates webhook deliveries in ops.webhook_deliveries.
type PostgresWebhookDedupStore struct {
	pool  *pgxpool.Pool
	clock core.Clock
}

var _ ingress.WebhookDedupStore = (*PostgresWebhookDedupStore)(nil)

// NewPostgresWebhookDedupStore constructs a PostgresWebhookDedupStore backed by an ops_role pool.
func NewPostgresWebhookDedupStore(pool *pgxpool.Pool, clk core.Clock) (*PostgresWebhookDedupStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	if clk == nil {
		clk = wallClock{}
	}
	return &PostgresWebhookDedupStore{pool: pool, clock: clk}, nil
}

// RecordDelivery inserts or refreshes deliveryID until expiresAt and reports whether
// an unexpired delivery record already existed.
func (s *PostgresWebhookDedupStore) RecordDelivery(
	ctx context.Context,
	deliveryID string,
	eventType string,
	expiresAt time.Time,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if isBlank(deliveryID) || isBlank(eventType) {
		return false, errors.New("delivery_id and event_type must not be empty")
	}

	now := s.clock.Now().UTC()
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO ops.webhook_deliveries (delivery_id, event_type, received_at, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (delivery_id) DO UPDATE
		SET event_type = EXCLUDED.event_type,
			received_at = EXCLUDED.received_at,
			expires_at = EXCLUDED.expires_at
		WHERE ops.webhook_deliveries.expires_at <= $3
	`, deliveryID, eventType, now, expiresAt.UTC())
	if err != nil {
		return false, fmt.Errorf("record webhook delivery %q: %w", deliveryID, err)
	}
	return tag.RowsAffected() == 0, nil
}

// PruneExpired deletes expired records from ops.webhook_deliveries.
func (s *PostgresWebhookDedupStore) PruneExpired(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM ops.webhook_deliveries
		WHERE expires_at <= $1
	`, s.clock.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("prune webhook deliveries: %w", err)
	}
	return tag.RowsAffected(), nil
}

// PostgresProcessedEventStore deduplicates ingress events in ops.processed_events.
type PostgresProcessedEventStore struct {
	pool  *pgxpool.Pool
	clock core.Clock
}

var _ ingress.ProcessedEventStore = (*PostgresProcessedEventStore)(nil)

// NewPostgresProcessedEventStore constructs a PostgresProcessedEventStore backed by an ops_role pool.
func NewPostgresProcessedEventStore(pool *pgxpool.Pool, clk core.Clock) (*PostgresProcessedEventStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	if clk == nil {
		clk = wallClock{}
	}
	return &PostgresProcessedEventStore{pool: pool, clock: clk}, nil
}

// MarkProcessed atomically records eventKey until expiresAt and reports whether an
// unexpired entry already existed.
func (s *PostgresProcessedEventStore) MarkProcessed(
	ctx context.Context,
	eventKey string,
	source ingress.EventSource,
	expiresAt time.Time,
) (bool, error) {
	return s.MarkProcessedWithGitHubEventID(ctx, eventKey, source, "", expiresAt)
}

// MarkProcessedWithGitHubEventID records eventKey alongside an optional GitHub event ID.
func (s *PostgresProcessedEventStore) MarkProcessedWithGitHubEventID(
	ctx context.Context,
	eventKey string,
	source ingress.EventSource,
	githubEventID string,
	expiresAt time.Time,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if isBlank(eventKey) || isBlank(string(source)) {
		return false, errors.New("event_key and source must not be empty")
	}

	now := s.clock.Now().UTC()
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO ops.processed_events (event_key, source_type, github_event_id, event_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (event_key) DO UPDATE
		SET source_type = EXCLUDED.source_type,
			github_event_id = EXCLUDED.github_event_id,
			event_at = EXCLUDED.event_at,
			expires_at = EXCLUDED.expires_at
		WHERE ops.processed_events.expires_at <= $4
	`, eventKey, string(source), githubEventID, now, expiresAt.UTC())
	if err != nil {
		return false, fmt.Errorf("mark processed event %q: %w", eventKey, err)
	}
	return tag.RowsAffected() == 0, nil
}

// PruneExpired deletes expired records from ops.processed_events.
func (s *PostgresProcessedEventStore) PruneExpired(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM ops.processed_events
		WHERE expires_at <= $1
	`, s.clock.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("prune processed events: %w", err)
	}
	return tag.RowsAffected(), nil
}

// AuditEntry mirrors a control-plane or operator audit record in ops.audit_log.
type AuditEntry struct {
	ID        int64     `json:"id"`
	Actor     string    `json:"actor"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	TraceID   string    `json:"trace_id"`
	CreatedAt time.Time `json:"created_at"`
}

// AuditLogStore persists and reads operator/control-plane audit entries.
type AuditLogStore interface {
	Record(ctx context.Context, entry AuditEntry) (AuditEntry, error)
	ListRecent(ctx context.Context, limit int) ([]AuditEntry, error)
}

func sanitizeAuditEntry(ctx context.Context, entry AuditEntry, classifier *secretclassifier.Classifier) (AuditEntry, error) {
	if isBlank(entry.Actor) || isBlank(entry.Action) || isBlank(entry.Target) {
		return AuditEntry{}, fmt.Errorf("%w: actor, action, and target are required", ErrInvalidAuditEntry)
	}
	traceID := strings.TrimSpace(entry.TraceID)
	if traceID == "" {
		traceID = TraceIDFromContext(ctx)
	}
	if classifier == nil {
		classifier = secretclassifier.New()
	}
	return AuditEntry{
		Actor:   classifier.Redact(strings.TrimSpace(entry.Actor)),
		Action:  classifier.Redact(strings.TrimSpace(entry.Action)),
		Target:  classifier.Redact(strings.TrimSpace(entry.Target)),
		TraceID: classifier.Redact(traceID),
	}, nil
}

func normalizeAuditLimit(limit int) int {
	if limit <= 0 {
		return defaultAuditListLimit
	}
	if limit > maxAuditListLimit {
		return maxAuditListLimit
	}
	return limit
}

// MemoryAuditLogStore is a thread-safe in-memory AuditLogStore implementation.
type MemoryAuditLogStore struct {
	clock      core.Clock
	classifier *secretclassifier.Classifier

	mu      sync.Mutex
	nextID  int64
	entries []AuditEntry
}

var _ AuditLogStore = (*MemoryAuditLogStore)(nil)

// NewMemoryAuditLogStore constructs an empty MemoryAuditLogStore.
func NewMemoryAuditLogStore(clk core.Clock, classifier *secretclassifier.Classifier) *MemoryAuditLogStore {
	if clk == nil {
		clk = wallClock{}
	}
	if classifier == nil {
		classifier = secretclassifier.New()
	}
	return &MemoryAuditLogStore{
		clock:      clk,
		classifier: classifier,
	}
}

// Record appends a secret-redacted AuditEntry to the in-memory audit log.
func (s *MemoryAuditLogStore) Record(ctx context.Context, entry AuditEntry) (AuditEntry, error) {
	if err := ctx.Err(); err != nil {
		return AuditEntry{}, err
	}
	sanitized, err := sanitizeAuditEntry(ctx, entry, s.classifier)
	if err != nil {
		return AuditEntry{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	sanitized.ID = s.nextID
	sanitized.CreatedAt = s.clock.Now().UTC()
	s.entries = append(s.entries, sanitized)
	return sanitized, nil
}

// ListRecent returns up to limit most recent audit entries (newest first).
func (s *MemoryAuditLogStore) ListRecent(ctx context.Context, limit int) ([]AuditEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := normalizeAuditLimit(limit)

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.entries) == 0 {
		return []AuditEntry{}, nil
	}
	count := min(n, len(s.entries))
	out := make([]AuditEntry, 0, count)
	for i := len(s.entries) - 1; i >= len(s.entries)-count; i-- {
		out = append(out, s.entries[i])
	}
	return slices.Clone(out), nil
}

// PostgresAuditLogStore persists audit log entries in ops.audit_log via an ops_role pool.
type PostgresAuditLogStore struct {
	pool       *pgxpool.Pool
	classifier *secretclassifier.Classifier
}

var _ AuditLogStore = (*PostgresAuditLogStore)(nil)

// NewPostgresAuditLogStore constructs a PostgresAuditLogStore backed by an ops_role pool.
func NewPostgresAuditLogStore(pool *pgxpool.Pool, classifier *secretclassifier.Classifier) (*PostgresAuditLogStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	if classifier == nil {
		classifier = secretclassifier.New()
	}
	return &PostgresAuditLogStore{
		pool:       pool,
		classifier: classifier,
	}, nil
}

// Record inserts a secret-redacted AuditEntry into ops.audit_log.
func (s *PostgresAuditLogStore) Record(ctx context.Context, entry AuditEntry) (AuditEntry, error) {
	if err := ctx.Err(); err != nil {
		return AuditEntry{}, err
	}
	sanitized, err := sanitizeAuditEntry(ctx, entry, s.classifier)
	if err != nil {
		return AuditEntry{}, err
	}

	var out AuditEntry
	err = s.pool.QueryRow(ctx, `
		INSERT INTO ops.audit_log (actor, action, target, trace_id)
		VALUES ($1, $2, $3, $4)
		RETURNING id, actor, action, target, trace_id, created_at
	`, sanitized.Actor, sanitized.Action, sanitized.Target, sanitized.TraceID).Scan(
		&out.ID, &out.Actor, &out.Action, &out.Target, &out.TraceID, &out.CreatedAt,
	)
	if err != nil {
		return AuditEntry{}, fmt.Errorf("record audit log entry: %w", err)
	}
	out.CreatedAt = out.CreatedAt.UTC()
	return out, nil
}

// ListRecent returns up to limit most recent audit entries from ops.audit_log (newest first).
func (s *PostgresAuditLogStore) ListRecent(ctx context.Context, limit int) ([]AuditEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := normalizeAuditLimit(limit)

	rows, err := s.pool.Query(ctx, `
		SELECT id, actor, action, target, trace_id, created_at
		FROM ops.audit_log
		ORDER BY id DESC
		LIMIT $1
	`, n)
	if err != nil {
		return nil, fmt.Errorf("list audit log entries: %w", err)
	}
	defer rows.Close()

	out := make([]AuditEntry, 0)
	for rows.Next() {
		var item AuditEntry
		if scanErr := rows.Scan(&item.ID, &item.Actor, &item.Action, &item.Target, &item.TraceID, &item.CreatedAt); scanErr != nil {
			return nil, fmt.Errorf("scan audit log entry: %w", scanErr)
		}
		item.CreatedAt = item.CreatedAt.UTC()
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit log entries: %w", err)
	}
	return out, nil
}
