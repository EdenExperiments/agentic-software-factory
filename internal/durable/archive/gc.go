package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	// RetentionGCJobKind is the River job kind for periodic retention garbage collection.
	RetentionGCJobKind = "durable_retention_gc"
	// DefaultGCInterval is the default periodic sweep interval for RetentionGC.
	DefaultGCInterval = time.Hour
	// DefaultContainersTTL is the default max age for pruning expired managed containers
	// when a ContainerPruner is configured with an explicit TTL.
	DefaultContainersTTL = 24 * time.Hour
	// DefaultGCQueue is the canonical internal/durable River queue used by GC sweeps.
	DefaultGCQueue = durable.QueueIntake
	// DefaultPeriodicGCJobID is the unique River periodic job identifier for RetentionGC.
	DefaultPeriodicGCJobID = "durable_retention_gc"
)

// ContainerPruner deletes expired managed containers created before cutoff.
// It defines a narrow local contract so internal/durable/archive never imports
// sibling Tier-1 packages such as internal/agentruntime.
// Implementations should restrict pruning to factory-managed non-running
// containers (or otherwise protect active runs) created before cutoff.
type ContainerPruner interface {
	PruneExpiredContainers(ctx context.Context, cutoff time.Time) (int, error)
}

// RetentionGCConfig configures disk, container, and database TTL pruning across
// artifacts, clones, sessions, containers, River jobs, and build/package cache volumes.
type RetentionGCConfig struct {
	Retention         config.RetentionConfig
	ArtifactsDir      string
	ClonesDir         string
	SessionsDir       string
	SessionChecker    ActiveSessionChecker
	RiverPruners      []RiverJobPruner
	CacheVolumePruner CacheVolumePruner
	ContainerPruner   ContainerPruner
	// ContainersTTL sets the max age for managed containers pruned by ContainerPruner.
	// When <= 0, PruneContainers is a no-op (matching the other RetentionGC TTL fields).
	ContainersTTL time.Duration

	// Optional convenience pools used to construct default PostgresSessionChecker
	// and PostgresRiverJobPruner instances when explicit interfaces are omitted.
	FactoryPool *pgxpool.Pool
	ReviewPool  *pgxpool.Pool
	OpsPool     *pgxpool.Pool

	Now func() time.Time
}

// GCReport summarizes items deleted during a single RetentionGC sweep.
type GCReport struct {
	ArtifactsPruned    int
	ClonesPruned       int
	SessionsPruned     int
	RiverJobsPruned    int64
	CacheVolumesPruned int
	ContainersPruned   int
}

// RetentionGC enforces retention TTL policies for local filesystem directories,
// managed containers, Postgres River jobs, and coordinated cache volumes.
type RetentionGC struct {
	retention         config.RetentionConfig
	artifactsDir      string
	clonesDir         string
	sessionsDir       string
	sessionChecker    ActiveSessionChecker
	riverPruners      []RiverJobPruner
	cacheVolumePruner CacheVolumePruner
	containerPruner   ContainerPruner
	containersTTL     time.Duration
	now               func() time.Time
}

// NewRetentionGC validates cfg and constructs a RetentionGC runner.
func NewRetentionGC(cfg RetentionGCConfig) (*RetentionGC, error) {
	if err := validateRetentionTTLs(cfg.Retention); err != nil {
		return nil, err
	}
	if cfg.ContainersTTL < 0 {
		return nil, errors.New("retention.containers_ttl must not be negative")
	}

	sessionChecker, err := resolveSessionChecker(cfg)
	if err != nil {
		return nil, err
	}
	riverPruners, err := resolveRiverPruners(cfg)
	if err != nil {
		return nil, err
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	return &RetentionGC{
		retention:         cfg.Retention,
		artifactsDir:      cleanOptionalDir(cfg.ArtifactsDir),
		clonesDir:         cleanOptionalDir(cfg.ClonesDir),
		sessionsDir:       cleanOptionalDir(cfg.SessionsDir),
		sessionChecker:    sessionChecker,
		riverPruners:      riverPruners,
		cacheVolumePruner: cfg.CacheVolumePruner,
		containerPruner:   cfg.ContainerPruner,
		containersTTL:     cfg.ContainersTTL,
		now:               nowFn,
	}, nil
}

func validateRetentionTTLs(r config.RetentionConfig) error {
	checks := []struct {
		name string
		val  config.Duration
	}{
		{"artifacts_ttl", r.ArtifactsTTL},
		{"clones_ttl", r.ClonesTTL},
		{"sessions_ttl", r.SessionsTTL},
		{"river_jobs_ttl", r.RiverJobsTTL},
		{"unused_cache_volumes_ttl", r.UnusedCacheVolumesTTL},
	}
	for _, c := range checks {
		if c.val.Std() < 0 {
			return fmt.Errorf("retention.%s must not be negative", c.name)
		}
	}
	return nil
}

func resolveSessionChecker(cfg RetentionGCConfig) (ActiveSessionChecker, error) {
	checker := cfg.SessionChecker
	if checker == nil && cfg.FactoryPool != nil {
		var opts []SessionCheckerOption
		if cfg.OpsPool != nil {
			opts = append(opts, WithOpsPool(cfg.OpsPool))
		}
		pgChecker, err := NewPostgresSessionChecker(cfg.FactoryPool, opts...)
		if err != nil {
			return nil, err
		}
		checker = pgChecker
	}
	if cleanOptionalDir(cfg.SessionsDir) != "" && cfg.Retention.SessionsTTL.Std() > 0 && checker == nil {
		return nil, errors.New("sessions_ttl pruning requires SessionChecker or FactoryPool to protect active claims and needs_human_input runs")
	}
	return checker, nil
}

func resolveRiverPruners(cfg RetentionGCConfig) ([]RiverJobPruner, error) {
	if len(cfg.RiverPruners) > 0 {
		out := make([]RiverJobPruner, 0, len(cfg.RiverPruners))
		for _, p := range cfg.RiverPruners {
			if p != nil {
				out = append(out, p)
			}
		}
		return out, nil
	}
	var out []RiverJobPruner
	if cfg.FactoryPool != nil {
		p, err := NewPostgresRiverJobPruner(cfg.FactoryPool, durable.SchemaFactory)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if cfg.ReviewPool != nil {
		p, err := NewPostgresRiverJobPruner(cfg.ReviewPool, durable.SchemaReview)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func cleanOptionalDir(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

// Run executes all configured retention sweeps and aggregates counts and errors.
func (g *RetentionGC) Run(ctx context.Context) (GCReport, error) {
	if g == nil {
		return GCReport{}, errors.New("retention GC is nil")
	}
	if err := contextErr(ctx); err != nil {
		return GCReport{}, err
	}

	var report GCReport
	var errs []error

	var err error
	report.ArtifactsPruned, err = g.PruneArtifacts(ctx)
	errs = appendNonNil(errs, err)

	report.ClonesPruned, err = g.PruneClones(ctx)
	errs = appendNonNil(errs, err)

	report.SessionsPruned, err = g.PruneSessions(ctx)
	errs = appendNonNil(errs, err)

	report.RiverJobsPruned, err = g.PruneRiverJobs(ctx)
	errs = appendNonNil(errs, err)

	report.CacheVolumesPruned, err = g.PruneCacheVolumes(ctx)
	errs = appendNonNil(errs, err)

	report.ContainersPruned, err = g.PruneContainers(ctx)
	errs = appendNonNil(errs, err)

	return report, errors.Join(errs...)
}

// PruneArtifacts removes expired run artifact directories older than artifacts_ttl
// while preserving runs with fresh files and cleaning empty repository parent directories.
func (g *RetentionGC) PruneArtifacts(ctx context.Context) (int, error) {
	ttl := g.retention.ArtifactsTTL.Std()
	if g.artifactsDir == "" || ttl <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}

	root, err := os.OpenRoot(g.artifactsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open artifacts root %q: %w", g.artifactsDir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, fmt.Errorf("read artifacts root %q: %w", g.artifactsDir, err)
	}

	cutoff := g.now().Add(-ttl)
	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		if !entry.IsDir() {
			if rmErr := maybeRemoveExpiredEntry(root, entry.Name(), cutoff); rmErr != nil {
				return pruned, rmErr
			}
			continue
		}
		n, nodeErr := pruneArtifactNode(ctx, root, entry.Name(), 1, cutoff)
		pruned += n
		if nodeErr != nil {
			return pruned, nodeErr
		}
	}
	return pruned, nil
}

func pruneArtifactNode(ctx context.Context, root *os.Root, rel string, depth int, cutoff time.Time) (int, error) {
	entries, err := fs.ReadDir(root.FS(), rel)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read artifact dir %q: %w", rel, err)
	}

	if hasDirectFiles(entries) || depth >= 3 {
		removed, rmErr := maybeRemoveExpiredTree(root, rel, cutoff)
		if rmErr != nil || !removed {
			return 0, rmErr
		}
		return 1, nil
	}

	if len(entries) == 0 {
		return 0, maybeRemoveExpiredEntry(root, rel, cutoff)
	}
	return pruneArtifactChildren(ctx, root, rel, entries, depth, cutoff)
}

func pruneArtifactChildren(
	ctx context.Context,
	root *os.Root,
	rel string,
	entries []fs.DirEntry,
	depth int,
	cutoff time.Time,
) (int, error) {
	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		child := path.Join(rel, entry.Name())
		if !entry.IsDir() {
			if rmErr := maybeRemoveExpiredEntry(root, child, cutoff); rmErr != nil {
				return pruned, rmErr
			}
			continue
		}
		n, childErr := pruneArtifactNode(ctx, root, child, depth+1, cutoff)
		pruned += n
		if childErr != nil {
			return pruned, childErr
		}
	}
	removeDirIfEmpty(root, rel)
	return pruned, nil
}

// PruneClones removes expired workspace and pristine clone directories older than clones_ttl.
func (g *RetentionGC) PruneClones(ctx context.Context) (int, error) {
	ttl := g.retention.ClonesTTL.Std()
	if g.clonesDir == "" || ttl <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}

	root, err := os.OpenRoot(g.clonesDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open clones root %q: %w", g.clonesDir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, fmt.Errorf("read clones root %q: %w", g.clonesDir, err)
	}

	cutoff := g.now().Add(-ttl)
	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		if !entry.IsDir() {
			if rmErr := maybeRemoveExpiredEntry(root, entry.Name(), cutoff); rmErr != nil {
				return pruned, rmErr
			}
			continue
		}
		n, nodeErr := pruneCloneNode(ctx, root, entry.Name(), 1, cutoff)
		pruned += n
		if nodeErr != nil {
			return pruned, nodeErr
		}
	}
	return pruned, nil
}

func pruneCloneNode(ctx context.Context, root *os.Root, rel string, depth int, cutoff time.Time) (int, error) {
	if depth >= 3 || dirHasGitMarker(root, rel) || !subtreeHasGitMarker(root, rel, depth) {
		removed, err := maybeRemoveExpiredTree(root, rel, cutoff)
		if err != nil || !removed {
			return 0, err
		}
		return 1, nil
	}
	return pruneCloneChildren(ctx, root, rel, depth, cutoff)
}

func pruneCloneChildren(ctx context.Context, root *os.Root, rel string, depth int, cutoff time.Time) (int, error) {
	entries, err := fs.ReadDir(root.FS(), rel)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read clone group dir %q: %w", rel, err)
	}

	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		child := path.Join(rel, entry.Name())
		if !entry.IsDir() {
			if rmErr := maybeRemoveExpiredEntry(root, child, cutoff); rmErr != nil {
				return pruned, rmErr
			}
			continue
		}
		n, childErr := pruneCloneNode(ctx, root, child, depth+1, cutoff)
		pruned += n
		if childErr != nil {
			return pruned, childErr
		}
	}
	removeDirIfEmpty(root, rel)
	return pruned, nil
}

// PruneSessions removes expired session directories older than sessions_ttl while
// failing closed on checker errors and skipping any session tied to an active claim
// lease or a task in status 'needs_human_input'.
func (g *RetentionGC) PruneSessions(ctx context.Context) (int, error) {
	ttl := g.retention.SessionsTTL.Std()
	if g.sessionsDir == "" || ttl <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	if g.sessionChecker == nil {
		return 0, errors.New("session checker is required for sessions_ttl pruning")
	}

	protected, err := g.sessionChecker.ProtectedSessions(ctx)
	if err != nil {
		return 0, fmt.Errorf("inspect protected sessions: %w", err)
	}

	root, err := os.OpenRoot(g.sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open sessions root %q: %w", g.sessionsDir, err)
	}
	defer func() { _ = root.Close() }()

	return pruneSessionEntries(ctx, root, g.sessionsDir, protected, g.now().Add(-ttl))
}

func pruneSessionEntries(
	ctx context.Context,
	root *os.Root,
	sessionsDir string,
	protected ProtectedSessionSet,
	cutoff time.Time,
) (int, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, fmt.Errorf("read sessions root %q: %w", sessionsDir, err)
	}

	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		name := entry.Name()
		fullPath := filepath.Join(sessionsDir, name)
		if protected.Contains(fullPath, name) {
			continue
		}
		removed, rmErr := maybeRemoveExpiredTree(root, name, cutoff)
		if rmErr != nil {
			return pruned, rmErr
		}
		if removed {
			pruned++
		}
	}
	return pruned, nil
}

// PruneRiverJobs deletes completed, cancelled, and discarded River jobs finalized
// earlier than river_jobs_ttl across all configured RiverJobPruners.
func (g *RetentionGC) PruneRiverJobs(ctx context.Context) (int64, error) {
	ttl := g.retention.RiverJobsTTL.Std()
	if len(g.riverPruners) == 0 || ttl <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}

	cutoff := g.now().Add(-ttl)
	var total int64
	var errs []error
	for _, pruner := range g.riverPruners {
		if pruner == nil {
			continue
		}
		n, err := pruner.PruneRiverJobs(ctx, cutoff)
		total += n
		errs = appendNonNil(errs, err)
	}
	return total, errors.Join(errs...)
}

// PruneCacheVolumes delegates unused cache volume pruning to the configured CacheVolumePruner.
func (g *RetentionGC) PruneCacheVolumes(ctx context.Context) (int, error) {
	ttl := g.retention.UnusedCacheVolumesTTL.Std()
	if g.cacheVolumePruner == nil || ttl <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	return g.cacheVolumePruner.PruneUnusedVolumes(ctx, ttl)
}

// PruneContainers delegates expired managed container pruning to the configured
// ContainerPruner using cutoff = now - ContainersTTL.
func (g *RetentionGC) PruneContainers(ctx context.Context) (int, error) {
	if g.containerPruner == nil || g.containersTTL <= 0 {
		return 0, nil
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	cutoff := g.now().Add(-g.containersTTL)
	return g.containerPruner.PruneExpiredContainers(ctx, cutoff)
}

// RetentionGCJobArgs identifies the River periodic garbage-collection job.
type RetentionGCJobArgs struct {
	Trigger string `json:"trigger,omitempty"`
}

// Kind returns the canonical River job kind for RetentionGC.
func (RetentionGCJobArgs) Kind() string {
	return RetentionGCJobKind
}

// InsertOpts places GC sweeps onto durable.QueueIntake by default.
func (RetentionGCJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       DefaultGCQueue,
		MaxAttempts: 3,
	}
}

// RetentionGCWorker executes RetentionGC.Run inside River workers.
type RetentionGCWorker struct {
	river.WorkerDefaults[RetentionGCJobArgs]
	gc *RetentionGC
}

// NewRetentionGCWorker constructs a River worker wrapping gc.
func NewRetentionGCWorker(gc *RetentionGC) (*RetentionGCWorker, error) {
	if gc == nil {
		return nil, errors.New("retention GC must not be nil")
	}
	return &RetentionGCWorker{gc: gc}, nil
}

// Work executes one retention GC sweep.
func (w *RetentionGCWorker) Work(ctx context.Context, _ *river.Job[RetentionGCJobArgs]) error {
	if w == nil || w.gc == nil {
		return errors.New("retention GC worker is not initialized")
	}
	_, err := w.gc.Run(ctx)
	return err
}

// PeriodicGCConfig configures the periodic River job schedule for RetentionGC.
type PeriodicGCConfig struct {
	Interval   time.Duration
	Queue      string
	JobID      string
	RunOnStart bool
}

// NewPeriodicGCJob builds a *river.PeriodicJob for RetentionGC using internal/durable
// queue conventions (defaulting to durable.QueueIntake and 1h interval).
func NewPeriodicGCJob(cfg PeriodicGCConfig) (*river.PeriodicJob, error) {
	interval := cfg.Interval
	if interval < 0 {
		return nil, errors.New("periodic GC interval must not be negative")
	}
	if interval == 0 {
		interval = DefaultGCInterval
	}
	queue := strings.TrimSpace(cfg.Queue)
	if queue == "" {
		queue = DefaultGCQueue
	}
	jobID := strings.TrimSpace(cfg.JobID)
	if jobID == "" {
		jobID = DefaultPeriodicGCJobID
	}

	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return RetentionGCJobArgs{Trigger: "periodic"}, &river.InsertOpts{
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

// RegisterRetentionGC registers RetentionGCWorker on workers and returns the configured
// *river.PeriodicJob ready for durable.RiverHostConfig.PeriodicJobs.
func RegisterRetentionGC(workers *river.Workers, gc *RetentionGC, cfg PeriodicGCConfig) (*river.PeriodicJob, error) {
	if workers == nil {
		return nil, errors.New("river workers must not be nil")
	}
	worker, err := NewRetentionGCWorker(gc)
	if err != nil {
		return nil, err
	}
	periodicJob, err := NewPeriodicGCJob(cfg)
	if err != nil {
		return nil, err
	}
	river.AddWorker(workers, worker)
	return periodicJob, nil
}

// RegisterOnHost dynamically registers the periodic RetentionGC job onto a running RiverHost.
func (g *RetentionGC) RegisterOnHost(host *durable.RiverHost, cfg PeriodicGCConfig) (rivertype.PeriodicJobHandle, error) {
	if g == nil {
		return 0, errors.New("retention GC is nil")
	}
	if host == nil {
		return 0, errors.New("river host must not be nil")
	}
	periodicJob, err := NewPeriodicGCJob(cfg)
	if err != nil {
		return 0, err
	}
	return host.RegisterPeriodicJob(periodicJob)
}

func maybeRemoveExpiredEntry(root *os.Root, rel string, cutoff time.Time) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %q: %w", rel, err)
	}
	if !info.ModTime().Before(cutoff) {
		return nil
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %q: %w", rel, err)
	}
	return nil
}

func maybeRemoveExpiredTree(root *os.Root, rel string, cutoff time.Time) (bool, error) {
	newest, err := latestModTime(root, rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !newest.Before(cutoff) {
		return false, nil
	}
	if err := root.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove expired directory %q: %w", rel, err)
	}
	return true, nil
}

func latestModTime(root *os.Root, rel string) (time.Time, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return time.Time{}, err
	}
	newest := info.ModTime()
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return newest, nil
	}

	walkErr := fs.WalkDir(root.FS(), rel, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		dInfo, infoErr := d.Info()
		if infoErr != nil {
			if errors.Is(infoErr, os.ErrNotExist) {
				return nil
			}
			return infoErr
		}
		if dInfo.ModTime().After(newest) {
			newest = dInfo.ModTime()
		}
		return nil
	})
	if walkErr != nil {
		return time.Time{}, fmt.Errorf("walk %q for mtime: %w", rel, walkErr)
	}
	return newest, nil
}

func hasDirectFiles(entries []fs.DirEntry) bool {
	for _, entry := range entries {
		if !entry.IsDir() {
			return true
		}
	}
	return false
}

func removeDirIfEmpty(root *os.Root, rel string) {
	entries, err := fs.ReadDir(root.FS(), rel)
	if err != nil || len(entries) > 0 {
		return
	}
	_ = root.Remove(rel)
}

func dirHasGitMarker(root *os.Root, rel string) bool {
	_, err := root.Lstat(path.Join(rel, ".git"))
	return err == nil
}

func subtreeHasGitMarker(root *os.Root, rel string, depth int) bool {
	if depth >= 3 {
		return dirHasGitMarker(root, rel)
	}
	entries, err := fs.ReadDir(root.FS(), rel)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == ".git" {
			continue
		}
		child := path.Join(rel, entry.Name())
		if dirHasGitMarker(root, child) || subtreeHasGitMarker(root, child, depth+1) {
			return true
		}
	}
	return false
}

func appendNonNil(errs []error, err error) []error {
	if err != nil {
		return append(errs, err)
	}
	return errs
}
