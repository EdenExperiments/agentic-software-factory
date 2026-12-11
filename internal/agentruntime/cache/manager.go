package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cacheSnapshot struct {
	id            string
	dir           string
	goModCacheDir string
	goCacheDir    string
	activeLeases  int
}

type cacheVolume struct {
	metaMu      sync.Mutex
	key         CacheKey
	volumeID    string
	volumeDir   string
	baseSHA     string
	createdAt   time.Time
	lastUsedAt  time.Time
	totalLeases int
	current     *cacheSnapshot
	snapshots   map[string]*cacheSnapshot
}

// GoCacheManager manages two-phase Go dependency (GOMODCACHE) and build
// (GOCACHE) baseline snapshots, fail-closed trust checks, ephemeral per-run
// GOCACHE seeding, sandbox-safe permissions, and lease-aware volume pruning.
type GoCacheManager struct {
	mu            sync.RWMutex
	rootDir       string
	runner        GoRunner
	clock         func() time.Time
	volumes       map[string]*cacheVolume
	buildMu       sync.Mutex
	buildLocks    map[string]*sync.Mutex
	stagingMu     sync.Mutex
	activeStaging map[string]struct{}
	seq           atomic.Uint64
}

// NewGoCacheManager initializes a GoCacheManager rooted at cfg.RootDir and
// reloads any persisted baseline cache volumes and their last_used_at metadata.
func NewGoCacheManager(cfg ManagerConfig) (*GoCacheManager, error) {
	rootDir, err := ensureDestinationDir(cfg.RootDir, "cache root directory")
	if err != nil {
		return nil, err
	}
	if _, err := ensureDestinationDir(filepath.Join(rootDir, stagingDirName), "staging root directory"); err != nil {
		return nil, err
	}

	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	runner := cfg.Runner
	if runner == nil {
		runner = NewExecGoRunner(cfg.GoBinary)
	}

	mgr := &GoCacheManager{
		rootDir:       rootDir,
		runner:        runner,
		clock:         clk,
		volumes:       make(map[string]*cacheVolume),
		buildLocks:    make(map[string]*sync.Mutex),
		activeStaging: make(map[string]struct{}),
	}
	if err := mgr.loadExistingVolumes(); err != nil {
		return nil, err
	}
	mgr.cleanStaleStagingOnStartup()
	return mgr, nil
}

// RootDir returns the cleaned absolute cache root directory path.
func (m *GoCacheManager) RootDir() string {
	return m.rootDir
}

// PopulateBaseline executes Phase-1 trusted baseline population for req.Key,
// normalizing permissions to 0755/0644 and promoting an immutable snapshot.
// Any untrusted Path A, PR-fork, Phase-2, or unknown trust context fails closed.
func (m *GoCacheManager) PopulateBaseline(ctx context.Context, req PopulateBaselineRequest) (BaselineSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BaselineSnapshot{}, err
	}
	if err := ValidateBaselineMutationTrust(req.Trust, req.IsPathA, req.IsPRFork); err != nil {
		return BaselineSnapshot{}, err
	}
	volID, cleanSource, err := validatePopulateRequest(req)
	if err != nil {
		return BaselineSnapshot{}, err
	}

	keyMu := m.lockForVolume(volID)
	keyMu.Lock()
	defer keyMu.Unlock()

	stageDir, err := m.createStagingDir(volID)
	if err != nil {
		return BaselineSnapshot{}, err
	}
	defer m.cleanupStagingDir(stageDir)

	snapStage, err := m.buildStagedSnapshot(ctx, stageDir, cleanSource, req)
	if err != nil {
		return BaselineSnapshot{}, err
	}
	return m.commitStagedSnapshot(volID, req, snapStage)
}

func validatePopulateRequest(req PopulateBaselineRequest) (string, string, error) {
	volID, err := req.Key.VolumeID()
	if err != nil {
		return "", "", err
	}
	if strings.ContainsAny(req.BaseSHA, "\r\n\x00") {
		return "", "", fmt.Errorf("%w: invalid base SHA", ErrInvalidPath)
	}
	cleanSource := strings.TrimSpace(req.SourceDir)
	needsSource := !req.SkipModDownload || len(req.WarmPackages) > 0
	if cleanSource != "" {
		cleanSource, err = validateExistingNonSymlinkDir(cleanSource, "source directory")
		if err != nil {
			return "", "", err
		}
	} else if needsSource {
		return "", "", fmt.Errorf("%w: source directory is required for module download or package warming", ErrInvalidPath)
	}
	return volID, cleanSource, nil
}

func (m *GoCacheManager) buildStagedSnapshot(
	ctx context.Context,
	stageDir, cleanSource string,
	req PopulateBaselineRequest,
) (string, error) {
	snapStage := filepath.Join(stageDir, "snapshot")
	goModStage := filepath.Join(snapStage, gomodDirName)
	goCacheStage := filepath.Join(snapStage, gocacheDirName)
	workHome := filepath.Join(stageDir, "home")
	workTmp := filepath.Join(stageDir, "tmp")
	workGoPath := filepath.Join(stageDir, "gopath")
	workScratch := filepath.Join(stageDir, "work")

	for _, dir := range []string{snapStage, goModStage, goCacheStage, workHome, workTmp, workGoPath, workScratch} {
		if _, err := ensureDestinationDir(dir, "staging subdir"); err != nil {
			return "", err
		}
	}

	workDir := cleanSource
	if workDir == "" {
		workDir = workScratch
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultPopulateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := GoBuildEnv{
		WorkDir:    workDir,
		GoModCache: goModStage,
		GoCache:    goCacheStage,
		GoPath:     workGoPath,
		HomeDir:    workHome,
		TmpDir:     workTmp,
		CGOEnabled: true,
	}
	if !req.SkipModDownload {
		if err := m.runner.DownloadModules(runCtx, env); err != nil {
			return "", fmt.Errorf("phase 1 module download: %w", err)
		}
	}
	if !req.SkipStdlibRace || len(req.WarmPackages) > 0 {
		if err := m.runner.WarmBuildCache(runCtx, env, req.WarmPackages, !req.SkipStdlibRace); err != nil {
			return "", fmt.Errorf("phase 1 build cache warm: %w", err)
		}
	}

	if err := NormalizeTreePermissions(goModStage); err != nil {
		return "", fmt.Errorf("normalize GOMODCACHE permissions: %w", err)
	}
	if err := NormalizeTreePermissions(goCacheStage); err != nil {
		return "", fmt.Errorf("normalize GOCACHE permissions: %w", err)
	}
	return snapStage, nil
}

func (m *GoCacheManager) commitStagedSnapshot(
	volID string,
	req PopulateBaselineRequest,
	snapStage string,
) (BaselineSnapshot, error) {
	volDir := filepath.Join(m.rootDir, volID)
	snapsRoot := filepath.Join(volDir, snapshotsDir)

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, err := ensureDestinationDir(volDir, "volume directory"); err != nil {
		return BaselineSnapshot{}, err
	}
	if _, err := ensureDestinationDir(snapsRoot, "snapshots directory"); err != nil {
		return BaselineSnapshot{}, err
	}

	now := m.now()
	genID := fmt.Sprintf("snap-%d-%d", now.UTC().UnixNano(), m.seq.Add(1))
	snapDir := filepath.Join(snapsRoot, genID)
	if err := os.Rename(snapStage, snapDir); err != nil {
		return BaselineSnapshot{}, fmt.Errorf("promote baseline snapshot: %w", err)
	}
	if err := setDirPermViaRoot(snapDir); err != nil {
		return BaselineSnapshot{}, err
	}

	newSnap := &cacheSnapshot{
		id:            genID,
		dir:           snapDir,
		goModCacheDir: filepath.Join(snapDir, gomodDirName),
		goCacheDir:    filepath.Join(snapDir, gocacheDirName),
	}

	vol := m.getOrCreateVolumeLocked(volID, req.Key, volDir, now)
	staleDirs, snapshotView, err := m.activateSnapshot(vol, newSnap, req.BaseSHA, now)
	if err != nil {
		return BaselineSnapshot{}, err
	}

	for _, oldDir := range staleDirs {
		_ = makeTreeRemovable(oldDir)
		_ = os.RemoveAll(oldDir)
	}
	return snapshotView, nil
}

func (m *GoCacheManager) getOrCreateVolumeLocked(volID string, key CacheKey, volDir string, now time.Time) *cacheVolume {
	if vol, ok := m.volumes[volID]; ok {
		return vol
	}
	vol := &cacheVolume{
		key:        key,
		volumeID:   volID,
		volumeDir:  volDir,
		createdAt:  now,
		lastUsedAt: now,
		snapshots:  make(map[string]*cacheSnapshot),
	}
	m.volumes[volID] = vol
	return vol
}

func (m *GoCacheManager) activateSnapshot(vol *cacheVolume, newSnap *cacheSnapshot, baseSHA string, now time.Time) ([]string, BaselineSnapshot, error) {
	vol.metaMu.Lock()
	defer vol.metaMu.Unlock()

	vol.snapshots[newSnap.id] = newSnap
	vol.current = newSnap
	vol.baseSHA = strings.TrimSpace(baseSHA)
	vol.lastUsedAt = now

	if err := writeVolumeMeta(vol, m.seq.Add(1)); err != nil {
		return nil, BaselineSnapshot{}, err
	}

	var staleDirs []string
	for id, s := range vol.snapshots {
		if id != newSnap.id && s.activeLeases == 0 {
			staleDirs = append(staleDirs, s.dir)
			delete(vol.snapshots, id)
		}
	}
	return staleDirs, snapshotFromVolumeLocked(vol), nil
}

// AcquireLease pins the current baseline snapshot for key so PruneUnusedVolumes
// cannot reap it while a sandbox container is actively using the :ro mount.
// Callers must invoke Release() on the returned VolumeLease when finished.
func (m *GoCacheManager) AcquireLease(ctx context.Context, key CacheKey) (*VolumeLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	volID, err := key.VolumeID()
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}

	vol.metaMu.Lock()
	defer vol.metaMu.Unlock()

	if vol.current == nil {
		return nil, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}
	snap := vol.current
	snap.activeLeases++
	vol.totalLeases++
	vol.lastUsedAt = m.now()
	if err := writeVolumeMeta(vol, m.seq.Add(1)); err != nil {
		snap.activeLeases--
		vol.totalLeases--
		return nil, err
	}

	return &VolumeLease{
		manager: m,
		volID:   volID,
		key:     vol.key,
		snap:    snap,
	}, nil
}

// VolumeLease represents an active reader pin against a specific baseline snapshot.
type VolumeLease struct {
	manager     *GoCacheManager
	volID       string
	key         CacheKey
	snap        *cacheSnapshot
	releaseOnce sync.Once
	releaseErr  error
}

// Key returns the leased CacheKey.
func (l *VolumeLease) Key() CacheKey { return l.key }

// VolumeID returns the leased volume identifier.
func (l *VolumeLease) VolumeID() string { return l.volID }

// SnapshotID returns the pinned snapshot identifier.
func (l *VolumeLease) SnapshotID() string { return l.snap.id }

// GoModCacheDir returns the host path to the pinned :ro GOMODCACHE directory.
func (l *VolumeLease) GoModCacheDir() string { return l.snap.goModCacheDir }

// GoCacheBaselineDir returns the host path to the pinned :ro GOCACHE baseline directory.
func (l *VolumeLease) GoCacheBaselineDir() string { return l.snap.goCacheDir }

// BaselineMounts returns :ro mount specifications for this leased snapshot.
func (l *VolumeLease) BaselineMounts() BaselineMounts {
	return BaselineMounts{
		GoModCache: MountSpec{
			Source:   l.snap.goModCacheDir,
			Target:   ContainerGOMODCachePath,
			ReadOnly: true,
		},
		GoCache: MountSpec{
			Source:   l.snap.goCacheDir,
			Target:   ContainerGOCachePath,
			ReadOnly: true,
		},
	}
}

// SeedEphemeralGOCACHE seeds destDir from the leased baseline GOCACHE snapshot.
func (l *VolumeLease) SeedEphemeralGOCACHE(ctx context.Context, destDir string) (SeedResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SeedResult{}, err
	}
	cleanDst, err := ValidateAbsoluteCleanDir(destDir, "ephemeral GOCACHE directory")
	if err != nil {
		return SeedResult{}, err
	}
	if PathsOverlap(l.manager.rootDir, cleanDst) {
		return SeedResult{}, fmt.Errorf("%w: ephemeral GOCACHE %q cannot overlap cache root %q", ErrInvalidPath, cleanDst, l.manager.rootDir)
	}

	l.manager.mu.RLock()
	defer l.manager.mu.RUnlock()

	if vol, ok := l.manager.volumes[l.volID]; ok {
		vol.metaMu.Lock()
		vol.lastUsedAt = l.manager.now()
		_ = writeVolumeMeta(vol, l.manager.seq.Add(1))
		vol.metaMu.Unlock()
	}

	filesCopied, bytesCopied, err := CopyTreeNormalized(l.snap.goCacheDir, cleanDst)
	if err != nil {
		return SeedResult{}, err
	}
	return SeedResult{
		Key:         l.key,
		VolumeID:    l.volID,
		SnapshotID:  l.snap.id,
		DestDir:     cleanDst,
		FilesCopied: filesCopied,
		BytesCopied: bytesCopied,
	}, nil
}

// Release unpins the snapshot lease and updates last_used_at. Release is idempotent.
func (l *VolumeLease) Release() error {
	if l == nil {
		return nil
	}
	l.releaseOnce.Do(func() {
		l.releaseErr = l.manager.releaseSnapshotLease(l.volID, l.snap)
	})
	return l.releaseErr
}

func (m *GoCacheManager) releaseSnapshotLease(volID string, snap *cacheSnapshot) error {
	var needsCleanup bool
	var writeErr error

	m.mu.RLock()
	if vol, ok := m.volumes[volID]; ok {
		vol.metaMu.Lock()
		if snap.activeLeases > 0 {
			snap.activeLeases--
		}
		if vol.totalLeases > 0 {
			vol.totalLeases--
		}
		vol.lastUsedAt = m.now()
		writeErr = writeVolumeMeta(vol, m.seq.Add(1))
		needsCleanup = vol.current != snap && snap.activeLeases == 0
		vol.metaMu.Unlock()
	}
	m.mu.RUnlock()

	if needsCleanup {
		m.cleanupSupersededSnapshot(volID, snap)
	}
	return writeErr
}

func (m *GoCacheManager) cleanupSupersededSnapshot(volID string, snap *cacheSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return
	}
	vol.metaMu.Lock()
	canDelete := vol.current != snap && snap.activeLeases == 0
	if canDelete {
		delete(vol.snapshots, snap.id)
	}
	vol.metaMu.Unlock()

	if canDelete {
		_ = makeTreeRemovable(snap.dir)
		_ = os.RemoveAll(snap.dir)
	}
}

// SeedEphemeralGOCACHE copies the trusted baseline GOCACHE snapshot for key into
// a fresh, writable ephemeral directory destDir with 0755/0644 permissions so
// containers never mutate or poison the shared baseline.
func (m *GoCacheManager) SeedEphemeralGOCACHE(ctx context.Context, key CacheKey, destDir string) (SeedResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SeedResult{}, err
	}
	volID, err := key.VolumeID()
	if err != nil {
		return SeedResult{}, err
	}
	cleanDst, err := ValidateAbsoluteCleanDir(destDir, "ephemeral GOCACHE directory")
	if err != nil {
		return SeedResult{}, err
	}
	if PathsOverlap(m.rootDir, cleanDst) {
		return SeedResult{}, fmt.Errorf("%w: ephemeral GOCACHE %q cannot overlap cache root %q", ErrInvalidPath, cleanDst, m.rootDir)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return SeedResult{}, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}

	vol.metaMu.Lock()
	snap := vol.current
	if snap == nil {
		vol.metaMu.Unlock()
		return SeedResult{}, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}
	vol.lastUsedAt = m.now()
	if err := writeVolumeMeta(vol, m.seq.Add(1)); err != nil {
		vol.metaMu.Unlock()
		return SeedResult{}, err
	}
	volKey := vol.key
	vol.metaMu.Unlock()

	filesCopied, bytesCopied, err := CopyTreeNormalized(snap.goCacheDir, cleanDst)
	if err != nil {
		return SeedResult{}, err
	}
	return SeedResult{
		Key:         volKey,
		VolumeID:    volID,
		SnapshotID:  snap.id,
		DestDir:     cleanDst,
		FilesCopied: filesCopied,
		BytesCopied: bytesCopied,
	}, nil
}

// BaselineMountSpecs returns strictly :ro container mount specifications for the
// current baseline GOMODCACHE and GOCACHE snapshot and updates last_used_at.
func (m *GoCacheManager) BaselineMountSpecs(ctx context.Context, key CacheKey) (BaselineMounts, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BaselineMounts{}, err
	}
	volID, err := key.VolumeID()
	if err != nil {
		return BaselineMounts{}, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return BaselineMounts{}, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}

	vol.metaMu.Lock()
	defer vol.metaMu.Unlock()

	if vol.current == nil {
		return BaselineMounts{}, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}
	vol.lastUsedAt = m.now()
	if err := writeVolumeMeta(vol, m.seq.Add(1)); err != nil {
		return BaselineMounts{}, err
	}

	return BaselineMounts{
		GoModCache: MountSpec{
			Source:   vol.current.goModCacheDir,
			Target:   ContainerGOMODCachePath,
			ReadOnly: true,
		},
		GoCache: MountSpec{
			Source:   vol.current.goCacheDir,
			Target:   ContainerGOCachePath,
			ReadOnly: true,
		},
	}, nil
}

// PrepareRunMounts acquires an active lease on key's baseline, seeds a writable
// ephemeral GOCACHE at ephemeralGoCacheDir, and returns container mount specs
// plus the lease pin (released by caller after container exit).
func (m *GoCacheManager) PrepareRunMounts(
	ctx context.Context,
	key CacheKey,
	ephemeralGoCacheDir string,
) (RunCacheMounts, *VolumeLease, error) {
	lease, err := m.AcquireLease(ctx, key)
	if err != nil {
		return RunCacheMounts{}, nil, err
	}
	seedRes, err := lease.SeedEphemeralGOCACHE(ctx, ephemeralGoCacheDir)
	if err != nil {
		_ = lease.Release()
		return RunCacheMounts{}, nil, err
	}
	mounts := RunCacheMounts{
		GoModCache: MountSpec{
			Source:   lease.GoModCacheDir(),
			Target:   ContainerGOMODCachePath,
			ReadOnly: true,
		},
		EphemeralGoCache: MountSpec{
			Source:   seedRes.DestDir,
			Target:   ContainerGOCachePath,
			ReadOnly: false,
		},
		Env: []string{
			"GOMODCACHE=" + ContainerGOMODCachePath,
			"GOCACHE=" + ContainerGOCachePath,
			"GOWORK=off",
			"GOTOOLCHAIN=local",
		},
	}
	return mounts, lease, nil
}

// TouchVolume updates last_used_at for an existing baseline volume.
func (m *GoCacheManager) TouchVolume(ctx context.Context, key CacheKey) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	volID, err := key.VolumeID()
	if err != nil {
		return err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}

	vol.metaMu.Lock()
	defer vol.metaMu.Unlock()

	vol.lastUsedAt = m.now()
	return writeVolumeMeta(vol, m.seq.Add(1))
}

// VolumeInfo inspects a baseline volume without modifying its last_used_at timestamp.
func (m *GoCacheManager) VolumeInfo(ctx context.Context, key CacheKey) (BaselineSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BaselineSnapshot{}, err
	}
	volID, err := key.VolumeID()
	if err != nil {
		return BaselineSnapshot{}, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	vol, ok := m.volumes[volID]
	if !ok {
		return BaselineSnapshot{}, fmt.Errorf("%w: %s", ErrBaselineNotFound, key.String())
	}

	vol.metaMu.Lock()
	defer vol.metaMu.Unlock()

	return snapshotFromVolumeLocked(vol), nil
}

// ListVolumes returns snapshots of all tracked baseline volumes sorted by VolumeID
// without modifying last_used_at timestamps.
func (m *GoCacheManager) ListVolumes(ctx context.Context) ([]BaselineSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	ids := make([]string, 0, len(m.volumes))
	for id := range m.volumes {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	out := make([]BaselineSnapshot, 0, len(ids))
	for _, id := range ids {
		vol := m.volumes[id]
		vol.metaMu.Lock()
		out = append(out, snapshotFromVolumeLocked(vol))
		vol.metaMu.Unlock()
	}
	return out, nil
}

// PruneUnusedVolumes deletes idle cache volumes whose last_used_at age is >= olderThan
// while strictly skipping any volume holding an active reader/lease pin.
// Matches the standalone GC contract consumed by periodic retention sweeps.
func (m *GoCacheManager) PruneUnusedVolumes(ctx context.Context, olderThan time.Duration) (int, error) {
	if m == nil {
		return 0, errors.New("cache manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if olderThan < 0 {
		return 0, fmt.Errorf("%w: olderThan duration must be non-negative", ErrInvalidPath)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	cutoff := now.Add(-olderThan)

	ids := make([]string, 0, len(m.volumes))
	for id := range m.volumes {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	pruned := 0
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return pruned, err
		}
		removed, err := m.pruneSingleVolumeLocked(id, cutoff)
		if err != nil {
			return pruned, err
		}
		if removed {
			pruned++
		}
	}
	m.pruneOrphanStagingLocked(cutoff)
	return pruned, nil
}

func (m *GoCacheManager) pruneSingleVolumeLocked(volID string, cutoff time.Time) (bool, error) {
	vol, ok := m.volumes[volID]
	if !ok {
		return false, nil
	}

	vol.metaMu.Lock()
	inUse := volumeHasActiveLeasesLocked(vol)
	expired := !vol.lastUsedAt.After(cutoff)
	if inUse || !expired {
		superseded := collectUnpinnedSupersededLocked(vol)
		vol.metaMu.Unlock()
		for _, dir := range superseded {
			_ = makeTreeRemovable(dir)
			_ = os.RemoveAll(dir)
		}
		return false, nil
	}
	volDir := vol.volumeDir
	vol.metaMu.Unlock()

	if err := makeTreeRemovable(volDir); err != nil {
		return false, fmt.Errorf("prepare volume removal %s: %w", volID, err)
	}
	if err := os.RemoveAll(volDir); err != nil {
		return false, fmt.Errorf("remove expired volume %s: %w", volID, err)
	}
	delete(m.volumes, volID)
	return true, nil
}

func volumeHasActiveLeasesLocked(vol *cacheVolume) bool {
	if vol.totalLeases > 0 {
		return true
	}
	for _, snap := range vol.snapshots {
		if snap.activeLeases > 0 {
			return true
		}
	}
	return false
}

func collectUnpinnedSupersededLocked(vol *cacheVolume) []string {
	var stale []string
	for id, snap := range vol.snapshots {
		if vol.current != snap && snap.activeLeases == 0 {
			stale = append(stale, snap.dir)
			delete(vol.snapshots, id)
		}
	}
	return stale
}

func snapshotFromVolumeLocked(vol *cacheVolume) BaselineSnapshot {
	snap := BaselineSnapshot{
		Key:          vol.key,
		VolumeID:     vol.volumeID,
		VolumeDir:    vol.volumeDir,
		BaseSHA:      vol.baseSHA,
		CreatedAt:    vol.createdAt,
		LastUsedAt:   vol.lastUsedAt,
		ActiveLeases: vol.totalLeases,
	}
	if vol.current != nil {
		snap.SnapshotID = vol.current.id
		snap.GoModCacheDir = vol.current.goModCacheDir
		snap.GoCacheDir = vol.current.goCacheDir
	}
	return snap
}

func writeVolumeMeta(vol *cacheVolume, seq uint64) error {
	if vol.current == nil {
		return errors.New("cannot write metadata without active snapshot")
	}
	meta := volumeMetaDisk{
		Key:        vol.key,
		VolumeID:   vol.volumeID,
		SnapshotID: vol.current.id,
		BaseSHA:    vol.baseSHA,
		CreatedAt:  vol.createdAt.UTC(),
		LastUsedAt: vol.lastUsedAt.UTC(),
	}
	payload, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal volume metadata: %w", err)
	}
	payload = append(payload, '\n')

	root, err := os.OpenRoot(vol.volumeDir)
	if err != nil {
		return fmt.Errorf("open volume root %s: %w", vol.volumeDir, err)
	}
	defer func() { _ = root.Close() }()

	tmpName := fmt.Sprintf(".cache_meta-%d.tmp", seq)
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, CacheFilePerm)
	if err != nil {
		return fmt.Errorf("create temp metadata file: %w", err)
	}
	_, writeErr := f.Write(payload)
	chmodErr := f.Chmod(CacheFilePerm)
	closeErr := f.Close()
	if writeErr != nil || chmodErr != nil || closeErr != nil {
		_ = root.Remove(tmpName)
		return firstError(writeErr, chmodErr, closeErr)
	}
	if err := root.Rename(tmpName, metaFileName); err != nil {
		_ = root.Remove(tmpName)
		return fmt.Errorf("commit metadata file: %w", err)
	}
	return nil
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *GoCacheManager) loadExistingVolumes() error {
	entries, err := os.ReadDir(m.rootDir)
	if err != nil {
		return fmt.Errorf("scan cache root %s: %w", m.rootDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		volDir := filepath.Join(m.rootDir, name)
		vol, err := loadPersistedVolume(volDir, name)
		if err != nil {
			continue
		}
		m.volumes[vol.volumeID] = vol
	}
	return nil
}

func loadPersistedVolume(volDir, dirName string) (*cacheVolume, error) {
	root, err := os.OpenRoot(volDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(metaFileName)
	if err != nil {
		return nil, err
	}
	var meta volumeMetaDisk
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	expectedID, err := meta.Key.VolumeID()
	if err != nil || expectedID != dirName || meta.VolumeID != dirName {
		return nil, ErrInvalidCacheKey
	}
	if !isSafeTokenSegment(meta.SnapshotID) {
		return nil, ErrInvalidPath
	}

	snapDir := filepath.Join(volDir, snapshotsDir, meta.SnapshotID)
	goModDir := filepath.Join(snapDir, gomodDirName)
	goCacheDir := filepath.Join(snapDir, gocacheDirName)
	if _, err := validateExistingNonSymlinkDir(goModDir, "gomodcache"); err != nil {
		return nil, err
	}
	if _, err := validateExistingNonSymlinkDir(goCacheDir, "gocache"); err != nil {
		return nil, err
	}
	cleanOrphanSnapshots(filepath.Join(volDir, snapshotsDir), meta.SnapshotID)

	snap := &cacheSnapshot{
		id:            meta.SnapshotID,
		dir:           snapDir,
		goModCacheDir: goModDir,
		goCacheDir:    goCacheDir,
	}
	return &cacheVolume{
		key:        meta.Key,
		volumeID:   meta.VolumeID,
		volumeDir:  volDir,
		baseSHA:    meta.BaseSHA,
		createdAt:  meta.CreatedAt,
		lastUsedAt: meta.LastUsedAt,
		current:    snap,
		snapshots:  map[string]*cacheSnapshot{snap.id: snap},
	}, nil
}

func cleanOrphanSnapshots(snapsRoot, activeID string) {
	entries, err := os.ReadDir(snapsRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() == activeID {
			continue
		}
		p := filepath.Join(snapsRoot, e.Name())
		_ = makeTreeRemovable(p)
		_ = os.RemoveAll(p)
	}
}

func (m *GoCacheManager) lockForVolume(volID string) *sync.Mutex {
	m.buildMu.Lock()
	defer m.buildMu.Unlock()

	mu, ok := m.buildLocks[volID]
	if !ok {
		mu = &sync.Mutex{}
		m.buildLocks[volID] = mu
	}
	return mu
}

func (m *GoCacheManager) createStagingDir(volID string) (string, error) {
	stageName := fmt.Sprintf("%s-%d", volID, m.seq.Add(1))
	stageDir := filepath.Join(m.rootDir, stagingDirName, stageName)
	if _, err := ensureDestinationDir(stageDir, "staging directory"); err != nil {
		return "", err
	}
	m.stagingMu.Lock()
	m.activeStaging[stageDir] = struct{}{}
	m.stagingMu.Unlock()
	return stageDir, nil
}

func (m *GoCacheManager) cleanupStagingDir(stageDir string) {
	m.stagingMu.Lock()
	delete(m.activeStaging, stageDir)
	m.stagingMu.Unlock()
	_ = makeTreeRemovable(stageDir)
	_ = os.RemoveAll(stageDir)
}

func (m *GoCacheManager) cleanStaleStagingOnStartup() {
	stagingRoot := filepath.Join(m.rootDir, stagingDirName)
	entries, err := os.ReadDir(stagingRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(stagingRoot, e.Name())
		_ = makeTreeRemovable(p)
		_ = os.RemoveAll(p)
	}
}

func (m *GoCacheManager) pruneOrphanStagingLocked(cutoff time.Time) {
	stagingRoot := filepath.Join(m.rootDir, stagingDirName)
	entries, err := os.ReadDir(stagingRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(stagingRoot, e.Name())
		m.stagingMu.Lock()
		_, active := m.activeStaging[p]
		m.stagingMu.Unlock()
		if active {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !info.ModTime().After(cutoff) {
			_ = makeTreeRemovable(p)
			_ = os.RemoveAll(p)
		}
	}
}

func (m *GoCacheManager) now() time.Time {
	return m.clock().UTC()
}
