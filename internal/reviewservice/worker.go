package reviewservice

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
)

// PathAReviewJobArgs carries a durable Path A external PR review episode stored in review.river_job.
type PathAReviewJobArgs struct {
	Request PathAReviewRequest `json:"request"`
}

// Kind implements river.JobArgs.
func (PathAReviewJobArgs) Kind() string {
	return PathAReviewJobKind
}

// InsertOpts pins Path A review jobs onto durable.QueuePRReview with bounded retries.
func (PathAReviewJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       durable.QueuePRReview,
		MaxAttempts: 3,
	}
}

// PathAReviewWorker executes durable Path A PR reviews on the review.river_* queue.
type PathAReviewWorker struct {
	river.WorkerDefaults[PathAReviewJobArgs]
	svc *Service
}

// NewPathAReviewWorker creates a River worker delegating to svc.ReviewPathA.
func NewPathAReviewWorker(svc *Service) (*PathAReviewWorker, error) {
	if svc == nil {
		return nil, errors.New("reviewservice: service must not be nil")
	}
	return &PathAReviewWorker{svc: svc}, nil
}

// Work executes one Path A external PR review episode. Permanent trust/policy
// rejections are logged as skipped outcomes rather than triggering retries.
func (w *PathAReviewWorker) Work(ctx context.Context, job *river.Job[PathAReviewJobArgs]) error {
	if job == nil {
		return errors.New("reviewservice: nil river job")
	}
	_, err := w.svc.ReviewPathA(ctx, job.Args.Request)
	if err != nil {
		if isNonRetryableReviewError(err) {
			return river.JobCancel(err)
		}
		return err
	}
	return nil
}

func isNonRetryableReviewError(err error) bool {
	return errors.Is(err, ErrPublicRepoDisabled) ||
		errors.Is(err, ErrTrustPolicyDenied) ||
		errors.Is(err, ErrFactoryAuthoredPR) ||
		errors.Is(err, ErrPathATestsDisabled) ||
		errors.Is(err, ErrPathATestsUnsafeRuntime) ||
		errors.Is(err, ErrInvalidRequest)
}

// RegisterPathAWorkers registers PathAReviewWorker onto workers.
func RegisterPathAWorkers(workers *river.Workers, svc *Service) error {
	if workers == nil {
		return errors.New("reviewservice: river workers registry must not be nil")
	}
	w, err := NewPathAReviewWorker(svc)
	if err != nil {
		return err
	}
	river.AddWorker(workers, w)
	return nil
}

// NewReviewRiverHost creates a *durable.RiverHost pinned strictly to the
// review schema (review.river_*) and registers PathAReviewWorker when working.
func NewReviewRiverHost(pool *pgxpool.Pool, cfg durable.RiverHostConfig, svc *Service) (*durable.RiverHost, error) {
	if pool == nil {
		return nil, errors.New("reviewservice: postgres pool must not be nil")
	}
	if cfg.Schema != "" && cfg.Schema != durable.SchemaReview {
		return nil, fmt.Errorf("reviewservice: River schema must be %q, got %q", durable.SchemaReview, cfg.Schema)
	}
	cfg.Schema = durable.SchemaReview
	if !cfg.InsertOnly {
		if cfg.Workers == nil {
			cfg.Workers = river.NewWorkers()
		}
		if err := RegisterPathAWorkers(cfg.Workers, svc); err != nil {
			return nil, err
		}
	}
	return durable.NewRiverHost(pool, cfg)
}

// RiverPathAEnqueuer submits Path A review jobs onto durable.QueuePRReview in review.river_*.
type RiverPathAEnqueuer struct {
	host *durable.RiverHost
}

// NewRiverPathAEnqueuer wraps a review-schema *durable.RiverHost as a PathAEnqueuer.
func NewRiverPathAEnqueuer(host *durable.RiverHost) (*RiverPathAEnqueuer, error) {
	if host == nil {
		return nil, errors.New("reviewservice: river host must not be nil")
	}
	if host.Schema() != durable.SchemaReview {
		return nil, fmt.Errorf("reviewservice: RiverHost schema must be %q, got %q", durable.SchemaReview, host.Schema())
	}
	return &RiverPathAEnqueuer{host: host}, nil
}

// EnqueuePathAReview inserts a PathAReviewJobArgs job into review.river_job.
func (e *RiverPathAEnqueuer) EnqueuePathAReview(ctx context.Context, req PathAReviewRequest) (int64, error) {
	res, err := e.host.Insert(ctx, PathAReviewJobArgs{Request: req}, &river.InsertOpts{
		Queue:       durable.QueuePRReview,
		MaxAttempts: 3,
	})
	if err != nil {
		return 0, fmt.Errorf("enqueue Path A review job: %w", err)
	}
	return res.Job.ID, nil
}

// EnqueuePathATx atomically inserts a PathAReviewJobArgs job inside a caller's
// review_role pgx.Tx.
func (e *RiverPathAEnqueuer) EnqueuePathATx(ctx context.Context, tx pgx.Tx, req PathAReviewRequest) (int64, error) {
	res, err := e.host.InsertTx(ctx, tx, PathAReviewJobArgs{Request: req}, &river.InsertOpts{
		Queue:       durable.QueuePRReview,
		MaxAttempts: 3,
	})
	if err != nil {
		return 0, fmt.Errorf("enqueue Path A review job in tx: %w", err)
	}
	return res.Job.ID, nil
}

// Compile-time check.
var _ PathAEnqueuer = (*RiverPathAEnqueuer)(nil)
