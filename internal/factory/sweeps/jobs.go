package sweeps

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
)

// Canonical River periodic job kinds, queues, and default intervals for Task 3.5a sweeps
// running under the factory.river_* schema.
const (
	BlockedSweepJobKind        = "factory_sweep_blocked"
	MissedMergeSweepJobKind    = "factory_sweep_missed_merge"
	OrphanContainerReapJobKind = "factory_sweep_orphan_containers"
	AutoRebaseSweepJobKind     = "factory_sweep_auto_rebase"

	DefaultBlockedSweepInterval        = 5 * time.Minute
	DefaultMissedMergeSweepInterval    = 5 * time.Minute
	DefaultOrphanContainerReapInterval = 2 * time.Minute
	DefaultAutoRebaseSweepInterval     = 10 * time.Minute

	DefaultSweepQueue           = durable.QueueIntake
	DefaultAutoRebaseSweepQueue = durable.QueueRebase
)

// PeriodicJobConfig configures one River periodic sweep schedule.
type PeriodicJobConfig struct {
	Interval   time.Duration
	Queue      string
	JobID      string
	RunOnStart bool
}

// BlockedSweepJobArgs is the River job payload for periodic blocked-dependency sweeps.
type BlockedSweepJobArgs struct {
	Trigger string `json:"trigger,omitempty"`
}

// Kind implements river.JobArgs.
func (BlockedSweepJobArgs) Kind() string { return BlockedSweepJobKind }

// MissedMergeSweepJobArgs is the River job payload for periodic missed-merge sweeps.
type MissedMergeSweepJobArgs struct {
	Trigger string `json:"trigger,omitempty"`
}

// Kind implements river.JobArgs.
func (MissedMergeSweepJobArgs) Kind() string { return MissedMergeSweepJobKind }

// OrphanContainerReapJobArgs is the River job payload for periodic orphan container reaping.
type OrphanContainerReapJobArgs struct {
	Trigger string `json:"trigger,omitempty"`
}

// Kind implements river.JobArgs.
func (OrphanContainerReapJobArgs) Kind() string { return OrphanContainerReapJobKind }

// AutoRebaseSweepJobArgs is the River job payload for a single task $0 host auto-rebase job.
type AutoRebaseSweepJobArgs struct {
	Request RebaseRequest `json:"request"`
}

// Kind implements river.JobArgs.
func (AutoRebaseSweepJobArgs) Kind() string { return AutoRebaseSweepJobKind }

// InsertOpts routes auto-rebase jobs to the canonical lane_rebase queue by default.
func (AutoRebaseSweepJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       DefaultAutoRebaseSweepQueue,
		MaxAttempts: 3,
	}
}

// BlockedSweepWorker executes BlockedTaskSweeper as a River worker.
type BlockedSweepWorker struct {
	river.WorkerDefaults[BlockedSweepJobArgs]
	sweeper *BlockedTaskSweeper
}

// Work executes one blocked-dependency reconciliation sweep.
func (w *BlockedSweepWorker) Work(ctx context.Context, _ *river.Job[BlockedSweepJobArgs]) error {
	_, err := w.sweeper.Run(ctx)
	return err
}

// MissedMergeSweepWorker executes MissedMergeSweeper as a River worker.
type MissedMergeSweepWorker struct {
	river.WorkerDefaults[MissedMergeSweepJobArgs]
	sweeper *MissedMergeSweeper
}

// Work executes one missed-merge reconciliation sweep.
func (w *MissedMergeSweepWorker) Work(ctx context.Context, _ *river.Job[MissedMergeSweepJobArgs]) error {
	_, err := w.sweeper.Run(ctx)
	return err
}

// OrphanContainerReapWorker executes OrphanContainerReaper as a River worker.
type OrphanContainerReapWorker struct {
	river.WorkerDefaults[OrphanContainerReapJobArgs]
	reaper *OrphanContainerReaper
}

// Work executes one orphan container and stale boot lease sweep.
func (w *OrphanContainerReapWorker) Work(ctx context.Context, _ *river.Job[OrphanContainerReapJobArgs]) error {
	_, err := w.reaper.Run(ctx)
	return err
}

// AutoRebaseSweepWorker executes AutoRebaser for a queued rebase job.
type AutoRebaseSweepWorker struct {
	river.WorkerDefaults[AutoRebaseSweepJobArgs]
	rebaser *AutoRebaser
}

// Work executes one $0 host auto-rebase attempt.
func (w *AutoRebaseSweepWorker) Work(ctx context.Context, job *river.Job[AutoRebaseSweepJobArgs]) error {
	_, err := w.rebaser.Rebase(ctx, job.Args.Request)
	return err
}

// SuiteConfig wires optional sweepers and periodic schedule overrides so cmd/factoryd
// can register all Task 3.5a recovery sweeps on a factory.river_* RiverHost in one call.
type SuiteConfig struct {
	Blocked        *BlockedTaskSweeper
	MissedMerge    *MissedMergeSweeper
	OrphanReaper   *OrphanContainerReaper
	AutoRebaser    *AutoRebaser
	BlockedJob     PeriodicJobConfig
	MissedMergeJob PeriodicJobConfig
	OrphanJob      PeriodicJobConfig
}

// Suite groups Task 3.5a recovery sweep workers and their River periodic job definitions.
type Suite struct {
	cfg SuiteConfig
}

// NewSuite constructs a Suite from cfg.
func NewSuite(cfg SuiteConfig) (*Suite, error) {
	if cfg.Blocked == nil && cfg.MissedMerge == nil && cfg.OrphanReaper == nil && cfg.AutoRebaser == nil {
		return nil, errors.New("sweeps suite: at least one sweeper or auto-rebaser must be configured")
	}
	return &Suite{cfg: cfg}, nil
}

// RegisterWorkers registers every configured sweep worker onto workers and returns
// the matching *river.PeriodicJob definitions for durable.RiverHostConfig.PeriodicJobs.
func (s *Suite) RegisterWorkers(workers *river.Workers) ([]*river.PeriodicJob, error) {
	if s == nil {
		return nil, errors.New("sweeps suite is nil")
	}
	if workers == nil {
		return nil, errors.New("river workers must not be nil")
	}

	var jobs []*river.PeriodicJob
	if s.cfg.Blocked != nil {
		job, err := NewBlockedSweepPeriodicJob(s.cfg.BlockedJob)
		if err != nil {
			return nil, err
		}
		river.AddWorker(workers, &BlockedSweepWorker{sweeper: s.cfg.Blocked})
		jobs = append(jobs, job)
	}
	if s.cfg.MissedMerge != nil {
		job, err := NewMissedMergeSweepPeriodicJob(s.cfg.MissedMergeJob)
		if err != nil {
			return nil, err
		}
		river.AddWorker(workers, &MissedMergeSweepWorker{sweeper: s.cfg.MissedMerge})
		jobs = append(jobs, job)
	}
	if s.cfg.OrphanReaper != nil {
		job, err := NewOrphanContainerReapPeriodicJob(s.cfg.OrphanJob)
		if err != nil {
			return nil, err
		}
		river.AddWorker(workers, &OrphanContainerReapWorker{reaper: s.cfg.OrphanReaper})
		jobs = append(jobs, job)
	}
	if s.cfg.AutoRebaser != nil {
		river.AddWorker(workers, &AutoRebaseSweepWorker{rebaser: s.cfg.AutoRebaser})
	}
	return jobs, nil
}

// PeriodicJobs builds the *river.PeriodicJob slice for all configured periodic sweeps.
func (s *Suite) PeriodicJobs() ([]*river.PeriodicJob, error) {
	if s == nil {
		return nil, errors.New("sweeps suite is nil")
	}
	var jobs []*river.PeriodicJob
	if s.cfg.Blocked != nil {
		job, err := NewBlockedSweepPeriodicJob(s.cfg.BlockedJob)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if s.cfg.MissedMerge != nil {
		job, err := NewMissedMergeSweepPeriodicJob(s.cfg.MissedMergeJob)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if s.cfg.OrphanReaper != nil {
		job, err := NewOrphanContainerReapPeriodicJob(s.cfg.OrphanJob)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// RegisterOnHost dynamically attaches all configured periodic sweep jobs onto host.
func (s *Suite) RegisterOnHost(host *durable.RiverHost) ([]rivertype.PeriodicJobHandle, error) {
	if host == nil {
		return nil, errors.New("river host must not be nil")
	}
	jobs, err := s.PeriodicJobs()
	if err != nil {
		return nil, err
	}
	handles := make([]rivertype.PeriodicJobHandle, 0, len(jobs))
	for _, job := range jobs {
		handle, regErr := host.RegisterPeriodicJob(job)
		if regErr != nil {
			return handles, regErr
		}
		handles = append(handles, handle)
	}
	return handles, nil
}

// NewBlockedSweepPeriodicJob builds the River periodic job definition for blocked-dependency sweeps.
func NewBlockedSweepPeriodicJob(cfg PeriodicJobConfig) (*river.PeriodicJob, error) {
	return newPeriodicSweepJob(cfg, DefaultBlockedSweepInterval, DefaultSweepQueue, BlockedSweepJobKind,
		func() river.JobArgs { return BlockedSweepJobArgs{Trigger: "periodic"} })
}

// NewMissedMergeSweepPeriodicJob builds the River periodic job definition for missed-merge sweeps.
func NewMissedMergeSweepPeriodicJob(cfg PeriodicJobConfig) (*river.PeriodicJob, error) {
	return newPeriodicSweepJob(cfg, DefaultMissedMergeSweepInterval, DefaultSweepQueue, MissedMergeSweepJobKind,
		func() river.JobArgs { return MissedMergeSweepJobArgs{Trigger: "periodic"} })
}

// NewOrphanContainerReapPeriodicJob builds the River periodic job definition for orphan container reaping.
func NewOrphanContainerReapPeriodicJob(cfg PeriodicJobConfig) (*river.PeriodicJob, error) {
	return newPeriodicSweepJob(cfg, DefaultOrphanContainerReapInterval, DefaultSweepQueue, OrphanContainerReapJobKind,
		func() river.JobArgs { return OrphanContainerReapJobArgs{Trigger: "periodic"} })
}

func newPeriodicSweepJob(
	cfg PeriodicJobConfig,
	defaultInterval time.Duration,
	defaultQueue string,
	defaultID string,
	argsFn func() river.JobArgs,
) (*river.PeriodicJob, error) {
	if cfg.Interval < 0 {
		return nil, errors.New("periodic sweep interval must not be negative")
	}
	interval := cfg.Interval
	if interval == 0 {
		interval = defaultInterval
	}
	queue := strings.TrimSpace(cfg.Queue)
	if queue == "" {
		queue = defaultQueue
	}
	jobID := strings.TrimSpace(cfg.JobID)
	if jobID == "" {
		jobID = defaultID
	}

	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return argsFn(), &river.InsertOpts{
				Queue:       queue,
				MaxAttempts: 3,
			}
		},
		&river.PeriodicJobOpts{
			ID:         jobID,
			RunOnStart: cfg.RunOnStart,
		},
	), nil
}
