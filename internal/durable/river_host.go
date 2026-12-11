package durable

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// TxJobInserter abstracts transactional River job insertion for atomic claim-and-enqueue operations.
type TxJobInserter interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

// RiverHostConfig configures a RiverHost backed by a role-scoped pgxpool.Pool.
type RiverHostConfig struct {
	// Schema specifies the PostgreSQL schema containing River tables (defaults to "factory").
	Schema string
	// Concurrency controls MaxWorkers across all 8 canonical queues.
	Concurrency config.ConcurrencyConfig
	// Workers registers the job handlers. If nil (or InsertOnly is true), Queues are omitted.
	Workers *river.Workers
	// PeriodicJobs registers River periodic schedules on a working RiverHost.
	PeriodicJobs []*river.PeriodicJob
	// SoftStopTimeout optionally escalates graceful drain to context cancellation after elapsing.
	SoftStopTimeout time.Duration
	// FetchCooldown overrides River's minimum delay between queue fetches.
	FetchCooldown time.Duration
	// FetchPollInterval overrides River's polling fallback interval.
	FetchPollInterval time.Duration
	// JobTimeout overrides River's default per-job timeout.
	JobTimeout time.Duration
	// CompletedJobRetentionPeriod overrides River's built-in completed job cleaner
	// horizon. Zero defaults to -1 (disabled) because archive.RetentionGC
	// (PostgresRiverJobPruner) is the single owner of retention.river_jobs_ttl (720h)
	// per docs/architecture/durable-runtime-and-forge.md §3.
	CompletedJobRetentionPeriod time.Duration
	// CancelledJobRetentionPeriod overrides River's built-in cancelled job cleaner
	// horizon. Zero defaults to -1 (disabled); see CompletedJobRetentionPeriod.
	CancelledJobRetentionPeriod time.Duration
	// DiscardedJobRetentionPeriod overrides River's built-in discarded job cleaner
	// horizon. Zero defaults to -1 (disabled); see CompletedJobRetentionPeriod.
	DiscardedJobRetentionPeriod time.Duration
	// Logger configures River's structured logger.
	Logger *slog.Logger
	// TestOnly disables production jitter/stagger for fast deterministic tests.
	TestOnly bool
	// InsertOnly creates an insert-only client even if Workers is non-nil.
	InsertOnly bool
}

// RiverHost wraps *river.Client[pgx.Tx] over riverpgxv5 with schema isolation,
// canonical 8-lane queue topology, graceful drain, and periodic job registration.
type RiverHost struct {
	client  *river.Client[pgx.Tx]
	schema  string
	canWork bool
}

// NewRiverHost initializes a *RiverHost over pool using riverpgxv5.New(pool).
func NewRiverHost(pool *pgxpool.Pool, cfg RiverHostConfig) (*RiverHost, error) {
	if pool == nil {
		return nil, errors.New("database pool must not be nil")
	}

	schema := strings.TrimSpace(cfg.Schema)
	if schema == "" {
		schema = SchemaFactory
	}
	if schema != SchemaFactory && schema != SchemaReview {
		return nil, fmt.Errorf("invalid River schema %q: must be factory or review", schema)
	}

	canWork := cfg.Workers != nil && !cfg.InsertOnly
	if !canWork && len(cfg.PeriodicJobs) > 0 {
		return nil, errors.New("periodic jobs require Workers configured and InsertOnly disabled")
	}

	// Default River's built-in JobCleaner horizons to -1 (disabled) so
	// archive.RetentionGC (PostgresRiverJobPruner) remains the single owner of
	// retention.river_jobs_ttl (720h) rather than River's 24h/7d defaults.
	riverCfg := &river.Config{
		Schema:                      schema,
		Logger:                      cfg.Logger,
		SoftStopTimeout:             cfg.SoftStopTimeout,
		FetchCooldown:               cfg.FetchCooldown,
		FetchPollInterval:           cfg.FetchPollInterval,
		JobTimeout:                  cfg.JobTimeout,
		CompletedJobRetentionPeriod: defaultJobRetentionPeriod(cfg.CompletedJobRetentionPeriod),
		CancelledJobRetentionPeriod: defaultJobRetentionPeriod(cfg.CancelledJobRetentionPeriod),
		DiscardedJobRetentionPeriod: defaultJobRetentionPeriod(cfg.DiscardedJobRetentionPeriod),
		TestOnly:                    cfg.TestOnly,
		Workers:                     cfg.Workers,
	}
	if canWork {
		riverCfg.Queues = AllQueueConfigs(cfg.Concurrency)
		riverCfg.PeriodicJobs = cfg.PeriodicJobs
	}

	client, err := river.NewClient(riverpgxv5.New(pool), riverCfg)
	if err != nil {
		return nil, fmt.Errorf("create river client (schema=%s): %w", schema, err)
	}
	return &RiverHost{
		client:  client,
		schema:  schema,
		canWork: canWork,
	}, nil
}

// Client returns the underlying River client.
func (h *RiverHost) Client() *river.Client[pgx.Tx] {
	return h.client
}

// Schema returns the PostgreSQL schema configured on this RiverHost.
func (h *RiverHost) Schema() string {
	return h.schema
}

// Start begins fetching and working jobs across the configured queues.
func (h *RiverHost) Start(ctx context.Context) error {
	if !h.canWork {
		return errors.New("cannot start insert-only RiverHost without Workers")
	}
	if err := h.client.Start(ctx); err != nil {
		return fmt.Errorf("start river host: %w", err)
	}
	return nil
}

// StopAndDrain gracefully stops fetching new jobs and waits for all active
// in-flight episodes to finish (used by POST /api/ops/drain).
func (h *RiverHost) StopAndDrain(ctx context.Context) error {
	if err := h.client.Stop(ctx); err != nil {
		return fmt.Errorf("drain river host: %w", err)
	}
	return nil
}

// StopAndCancel initiates an immediate stop, cancelling active job contexts and
// waiting for workers to exit.
func (h *RiverHost) StopAndCancel(ctx context.Context) error {
	if err := h.client.StopAndCancel(ctx); err != nil {
		return fmt.Errorf("stop and cancel river host: %w", err)
	}
	return nil
}

// Stopped returns a channel closed once the underlying River client has completely stopped.
func (h *RiverHost) Stopped() <-chan struct{} {
	return h.client.Stopped()
}

// InsertTx atomically inserts a River job within the caller's pgx.Tx.
func (h *RiverHost) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if tx == nil {
		return nil, errors.New("transaction must not be nil")
	}
	if args == nil {
		return nil, errors.New("job args must not be nil")
	}
	res, err := h.client.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, fmt.Errorf("insert river job %q in tx: %w", args.Kind(), err)
	}
	return res, nil
}

// InsertLaneTx atomically inserts a River job onto the canonical queue for lane within tx.
func (h *RiverHost) InsertLaneTx(ctx context.Context, tx pgx.Tx, lane config.Lane, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	queueName, err := QueueForLane(lane)
	if err != nil {
		return nil, err
	}
	var copied river.InsertOpts
	if opts != nil {
		copied = *opts
	}
	copied.Queue = queueName
	return h.InsertTx(ctx, tx, args, &copied)
}

// Insert inserts a River job outside an explicit transaction.
func (h *RiverHost) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if args == nil {
		return nil, errors.New("job args must not be nil")
	}
	res, err := h.client.Insert(ctx, args, opts)
	if err != nil {
		return nil, fmt.Errorf("insert river job %q: %w", args.Kind(), err)
	}
	return res, nil
}

// RegisterPeriodicJob adds a periodic job to a working RiverHost.
func (h *RiverHost) RegisterPeriodicJob(job *river.PeriodicJob) (rivertype.PeriodicJobHandle, error) {
	if job == nil {
		return 0, errors.New("periodic job must not be nil")
	}
	if !h.canWork {
		return 0, errors.New("cannot register periodic job on insert-only RiverHost")
	}
	handle, err := h.client.PeriodicJobs().AddSafely(job)
	if err != nil {
		return 0, fmt.Errorf("register periodic job: %w", err)
	}
	return handle, nil
}

func defaultJobRetentionPeriod(d time.Duration) time.Duration {
	if d == 0 {
		return -1
	}
	return d
}
