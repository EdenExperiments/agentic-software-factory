package sweeps

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
)

const (
	// LabelFactoryManaged marks sandbox containers owned by factoryd.
	LabelFactoryManaged = "factory.managed"
	// LabelFactoryRunID identifies the canonical run_id owning a managed container.
	LabelFactoryRunID = "factory.run_id"
	// LabelFactoryBootID optionally records the daemon_boot_id that launched a container.
	LabelFactoryBootID = "factory.boot_id"

	// DefaultOrphanGracePeriod prevents reaping newly spawned containers before
	// their slot lease row becomes visible.
	DefaultOrphanGracePeriod = 5 * time.Minute
)

// ContainerReaperConfig configures an OrphanContainerReaper.
type ContainerReaperConfig struct {
	CurrentBootID           string
	Leases                  StaleLeaseStore
	Containers              ContainerReaper
	ActiveRuns              ActiveRunChecker
	OrphanGracePeriod       time.Duration
	SweepLeasesOnStopErrors bool
	Now                     func() time.Time
}

// ContainerReapReport summarizes one orphan-container and stale-lease sweep.
type ContainerReapReport struct {
	StaleLeasesFound      int
	ContainersInspected   int
	ContainersReaped      []string
	ContainersProtected   int
	SkippedUnmanaged      int
	StaleLeasesSwept      int64
	SweepSkippedOnFailure bool
	Errors                int
}

// OrphanContainerReaper finds and reaps stale or orphaned factory-managed sandbox
// containers paired with durable.SlotLeaseManager's stale daemon_boot_id detection.
type OrphanContainerReaper struct {
	currentBootID           string
	leases                  StaleLeaseStore
	containers              ContainerReaper
	activeRuns              ActiveRunChecker
	gracePeriod             time.Duration
	sweepLeasesOnStopErrors bool
	now                     func() time.Time
}

// NewOrphanContainerReaper validates cfg and constructs an OrphanContainerReaper.
func NewOrphanContainerReaper(cfg ContainerReaperConfig) (*OrphanContainerReaper, error) {
	bootID := strings.TrimSpace(cfg.CurrentBootID)
	if bootID == "" {
		return nil, errors.New("orphan reaper: CurrentBootID is required")
	}
	if cfg.Leases == nil {
		return nil, errors.New("orphan reaper: Leases store is required")
	}
	if cfg.Containers == nil {
		return nil, errors.New("orphan reaper: Containers reaper is required")
	}
	if cfg.OrphanGracePeriod < 0 {
		return nil, errors.New("orphan reaper: OrphanGracePeriod must not be negative")
	}
	grace := cfg.OrphanGracePeriod
	if grace == 0 {
		grace = DefaultOrphanGracePeriod
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &OrphanContainerReaper{
		currentBootID:           bootID,
		leases:                  cfg.Leases,
		containers:              cfg.Containers,
		activeRuns:              cfg.ActiveRuns,
		gracePeriod:             grace,
		sweepLeasesOnStopErrors: cfg.SweepLeasesOnStopErrors,
		now:                     nowFn,
	}, nil
}

// Run lists stale boot leases, stops and removes orphaned managed containers,
// and sweeps stale slot leases via SweepStaleBootLeases.
func (r *OrphanContainerReaper) Run(ctx context.Context) (ContainerReapReport, error) {
	if r == nil {
		return ContainerReapReport{}, errors.New("orphan reaper: reaper is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ContainerReapReport{}, err
	}

	staleLeases, err := r.leases.ListStaleBootLeases(ctx, r.currentBootID)
	if err != nil {
		return ContainerReapReport{}, err
	}
	staleRunIDs := make(map[string]struct{}, len(staleLeases))
	for _, lease := range staleLeases {
		if id := strings.TrimSpace(lease.RunID); id != "" {
			staleRunIDs[id] = struct{}{}
		}
	}

	containers, err := r.containers.ListManagedContainers(ctx)
	if err != nil {
		return ContainerReapReport{StaleLeasesFound: len(staleLeases)}, err
	}
	sortContainersDeterministically(containers)

	report := ContainerReapReport{StaleLeasesFound: len(staleLeases)}
	errs, stopFailures := r.reapContainers(ctx, containers, staleRunIDs, &report)

	if stopFailures > 0 && !r.sweepLeasesOnStopErrors {
		report.SweepSkippedOnFailure = true
		return report, errors.Join(errs...)
	}

	swept, sweepErr := r.leases.SweepStaleBootLeases(ctx, r.currentBootID)
	if sweepErr != nil {
		report.Errors++
		errs = append(errs, sweepErr)
	} else {
		report.StaleLeasesSwept = swept
	}
	return report, errors.Join(errs...)
}

func (r *OrphanContainerReaper) reapContainers(
	ctx context.Context,
	containers []ManagedContainer,
	staleRunIDs map[string]struct{},
	report *ContainerReapReport,
) ([]error, int) {
	var errs []error
	stopFailures := 0
	cutoff := r.now().UTC().Add(-r.gracePeriod)

	for _, c := range containers {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if !isFactoryManagedContainer(c) {
			report.SkippedUnmanaged++
			continue
		}
		report.ContainersInspected++

		shouldReap, err := r.shouldReapContainer(ctx, c, staleRunIDs, cutoff)
		if err != nil {
			report.Errors++
			errs = append(errs, err)
			continue
		}
		if !shouldReap {
			report.ContainersProtected++
			continue
		}

		ref := containerRef(c)
		if err := r.containers.StopAndRemove(ctx, ref); err != nil {
			report.Errors++
			stopFailures++
			errs = append(errs, err)
			continue
		}
		report.ContainersReaped = append(report.ContainersReaped, ref)
	}
	return errs, stopFailures
}

func (r *OrphanContainerReaper) shouldReapContainer(
	ctx context.Context,
	c ManagedContainer,
	staleRunIDs map[string]struct{},
	cutoff time.Time,
) (bool, error) {
	runID := resolveContainerRunID(c)
	if runID != "" {
		if _, isStale := staleRunIDs[runID]; isStale {
			return true, nil
		}
	}
	bootID := resolveContainerBootID(c)
	if bootID != "" && bootID != r.currentBootID {
		return true, nil
	}
	if runID == "" {
		return !c.CreatedAt.IsZero() && c.CreatedAt.Before(cutoff), nil
	}

	err := r.leases.VerifyRunBootID(ctx, runID, r.currentBootID)
	if err == nil {
		// Current daemon boot owns an active unexpired lease for this run.
		return false, nil
	}
	if errors.Is(err, durable.ErrBootIDMismatch) {
		return true, nil
	}
	if !errors.Is(err, durable.ErrLeaseNotFound) {
		return false, err
	}
	return r.isUnleasedContainerExpired(ctx, runID, c.CreatedAt, cutoff)
}

func (r *OrphanContainerReaper) isUnleasedContainerExpired(
	ctx context.Context,
	runID string,
	createdAt time.Time,
	cutoff time.Time,
) (bool, error) {
	if createdAt.IsZero() || !createdAt.Before(cutoff) {
		return false, nil
	}
	if r.activeRuns == nil {
		return true, nil
	}
	active, err := r.activeRuns.IsRunActive(ctx, runID)
	if err != nil {
		return false, err
	}
	return !active, nil
}

func isFactoryManagedContainer(c ManagedContainer) bool {
	if c.Labels == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.Labels[LabelFactoryManaged]), "true")
}

func resolveContainerRunID(c ManagedContainer) string {
	if id := strings.TrimSpace(c.RunID); id != "" {
		return id
	}
	if c.Labels != nil {
		return strings.TrimSpace(c.Labels[LabelFactoryRunID])
	}
	return ""
}

func resolveContainerBootID(c ManagedContainer) string {
	if id := strings.TrimSpace(c.BootID); id != "" {
		return id
	}
	if c.Labels != nil {
		return strings.TrimSpace(c.Labels[LabelFactoryBootID])
	}
	return ""
}

func containerRef(c ManagedContainer) string {
	if id := strings.TrimSpace(c.ContainerID); id != "" {
		return id
	}
	return strings.TrimSpace(c.ContainerName)
}

func sortContainersDeterministically(containers []ManagedContainer) {
	slices.SortFunc(containers, func(a, b ManagedContainer) int {
		if cmp := strings.Compare(containerRef(a), containerRef(b)); cmp != 0 {
			return cmp
		}
		return strings.Compare(resolveContainerRunID(a), resolveContainerRunID(b))
	})
}

// DockerRunnerReaper adapts *agentruntime.DockerRunner to ContainerReaper.
type DockerRunnerReaper struct {
	runner *agentruntime.DockerRunner
}

// NewDockerRunnerReaper wraps runner as a ContainerReaper.
func NewDockerRunnerReaper(runner *agentruntime.DockerRunner) (*DockerRunnerReaper, error) {
	if runner == nil {
		return nil, errors.New("docker runner reaper: runner must not be nil")
	}
	return &DockerRunnerReaper{runner: runner}, nil
}

// ListManagedContainers lists factory-managed containers via DockerRunner.
func (d *DockerRunnerReaper) ListManagedContainers(ctx context.Context) ([]ManagedContainer, error) {
	list, err := d.runner.ListManagedContainers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ManagedContainer, 0, len(list))
	for _, info := range list {
		out = append(out, ManagedContainer{
			ContainerID:   info.ContainerID,
			ContainerName: info.ContainerName,
			RunID:         info.RunID,
			BootID:        info.Labels[LabelFactoryBootID],
			State:         info.State,
			CreatedAt:     info.CreatedAt,
			Labels:        info.Labels,
		})
	}
	return out, nil
}

// StopAndRemove stops and removes the named/ID container via DockerRunner.
func (d *DockerRunnerReaper) StopAndRemove(ctx context.Context, containerRef string) error {
	return d.runner.StopAndRemove(ctx, containerRef)
}
