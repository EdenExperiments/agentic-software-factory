package cache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type stepClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newStepClock(t time.Time) *stepClock {
	return &stepClock{cur: t.UTC()}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(d)
}

type fakeGoRunner struct {
	mu            sync.Mutex
	downloadCalls int
	warmCalls     int
	lastRace      bool
	modFiles      map[string]seedSpec
	cacheFiles    map[string]seedSpec
	onDownload    func(env GoBuildEnv) error
	onWarm        func(env GoBuildEnv) error
}

type seedSpec struct {
	data []byte
	mode os.FileMode
}

func (f *fakeGoRunner) DownloadModules(_ context.Context, env GoBuildEnv) error {
	f.mu.Lock()
	f.downloadCalls++
	fn := f.onDownload
	files := f.modFiles
	f.mu.Unlock()

	if fn != nil {
		if err := fn(env); err != nil {
			return err
		}
	}
	return materializeSeedMap(env.GoModCache, files)
}

func (f *fakeGoRunner) WarmBuildCache(_ context.Context, env GoBuildEnv, _ []string, race bool) error {
	f.mu.Lock()
	f.warmCalls++
	f.lastRace = race
	fn := f.onWarm
	files := f.cacheFiles
	f.mu.Unlock()

	if fn != nil {
		if err := fn(env); err != nil {
			return err
		}
	}
	return materializeSeedMap(env.GoCache, files)
}

func materializeSeedMap(root string, files map[string]seedSpec) error {
	for rel, spec := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, spec.data, 0o600); err != nil {
			return err
		}
		parentRoot, err := os.OpenRoot(filepath.Dir(full))
		if err != nil {
			return err
		}
		chmodErr := parentRoot.Chmod(filepath.Base(full), spec.mode)
		closeErr := parentRoot.Close()
		if chmodErr != nil {
			return chmodErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func defaultFakeRunner() *fakeGoRunner {
	return &fakeGoRunner{
		modFiles: map[string]seedSpec{
			"cache/download/example.com/dep/@v/v1.0.0.zip": {data: []byte("zip-bytes"), mode: 0o444},
			"example.com/dep@v1.0.0/bin/helper":            {data: []byte("#!/bin/sh\n"), mode: 0o700},
			"example.com/dep@v1.0.0/go.mod":                {data: []byte("module example.com/dep\n"), mode: 0o600},
		},
		cacheFiles: map[string]seedSpec{
			"00/0001-a":     {data: []byte("race-stdlib-obj"), mode: 0o600},
			"0a/nested/idx": {data: []byte("action-index"), mode: 0o640},
			"bin/cgo-tool":  {data: []byte("#!/bin/sh\n"), mode: 0o750},
			"wide/bad-exec": {data: []byte("world"), mode: 0o777},
		},
	}
}

func newTestManager(t *testing.T, rootDir string, runner GoRunner, clk *stepClock) *GoCacheManager {
	t.Helper()
	var clockFn func() time.Time
	if clk != nil {
		clockFn = clk.Now
	}
	mgr, err := NewGoCacheManager(ManagerConfig{
		RootDir: rootDir,
		Runner:  runner,
		Clock:   clockFn,
	})
	if err != nil {
		t.Fatalf("NewGoCacheManager() error = %v", err)
	}
	return mgr
}

func TestTrustedBaselineSeedingAndROMountSpecs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))
	runner := defaultFakeRunner()
	mgr := newTestManager(t, filepath.Join(t.TempDir(), "caches"), runner, clk)

	key := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/sample"}
	snap, err := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:          key,
		Trust:        TrustTrustedDefaultBranch,
		SourceDir:    t.TempDir(),
		BaseSHA:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		WarmPackages: []string{"./..."},
	})
	if err != nil {
		t.Fatalf("PopulateBaseline() error = %v", err)
	}
	if !runner.lastRace || runner.downloadCalls != 1 || runner.warmCalls != 1 {
		t.Fatalf("unexpected runner state: race=%v downloads=%d warms=%d", runner.lastRace, runner.downloadCalls, runner.warmCalls)
	}

	assertROMountSpecs(t, ctx, mgr, key, snap)
	assertBaselineNormalizedModes(t, snap)
	assertPrepareRunMountsLifecycle(t, ctx, mgr, key)
}

func assertROMountSpecs(t *testing.T, ctx context.Context, mgr *GoCacheManager, key CacheKey, snap BaselineSnapshot) {
	t.Helper()
	mounts, err := mgr.BaselineMountSpecs(ctx, key)
	if err != nil {
		t.Fatalf("BaselineMountSpecs() error = %v", err)
	}
	if !mounts.GoModCache.ReadOnly || mounts.GoModCache.Target != ContainerGOMODCachePath {
		t.Fatalf("unexpected GoModCache mount: %+v", mounts.GoModCache)
	}
	if !mounts.GoCache.ReadOnly || mounts.GoCache.Target != ContainerGOCachePath {
		t.Fatalf("unexpected GoCache mount: %+v", mounts.GoCache)
	}
	bindMod, err := mounts.GoModCache.DockerBindArg()
	if err != nil || bindMod != snap.GoModCacheDir+":/go/pkg/mod:ro" {
		t.Fatalf("unexpected GoModCache bind arg %q err=%v", bindMod, err)
	}
	bindCache, err := mounts.GoCache.DockerBindArg()
	if err != nil || bindCache != snap.GoCacheDir+":/tmp/gocache:ro" {
		t.Fatalf("unexpected GoCache bind arg %q err=%v", bindCache, err)
	}
}

func assertBaselineNormalizedModes(t *testing.T, snap BaselineSnapshot) {
	t.Helper()
	verifyTreeNormalizedModes(t, snap.GoModCacheDir)
	verifyTreeNormalizedModes(t, snap.GoCacheDir)
	assertMode(t, filepath.Join(snap.GoModCacheDir, "example.com/dep@v1.0.0/bin/helper"), 0o755)
	assertMode(t, filepath.Join(snap.GoModCacheDir, "example.com/dep@v1.0.0/go.mod"), 0o644)
	assertMode(t, filepath.Join(snap.GoCacheDir, "00/0001-a"), 0o644)
	assertMode(t, filepath.Join(snap.GoCacheDir, "bin/cgo-tool"), 0o755)
	assertMode(t, filepath.Join(snap.GoCacheDir, "wide/bad-exec"), 0o644)
}

func assertPrepareRunMountsLifecycle(t *testing.T, ctx context.Context, mgr *GoCacheManager, key CacheKey) {
	t.Helper()
	ephDir := filepath.Join(t.TempDir(), "run-gocache")
	runMounts, lease, err := mgr.PrepareRunMounts(ctx, key, ephDir)
	if err != nil {
		t.Fatalf("PrepareRunMounts() error = %v", err)
	}
	assertRunMountsAndLease(t, runMounts, lease, key, ephDir)
	assertActiveLeasesCount(t, ctx, mgr, key, 1)

	if err := lease.Release(); err != nil {
		t.Fatalf("lease.Release() error = %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("idempotent second lease.Release() error = %v", err)
	}
	assertActiveLeasesCount(t, ctx, mgr, key, 0)
}

func assertRunMountsAndLease(t *testing.T, runMounts RunCacheMounts, lease *VolumeLease, key CacheKey, ephDir string) {
	t.Helper()
	if !runMounts.GoModCache.ReadOnly || runMounts.EphemeralGoCache.ReadOnly {
		t.Fatalf("expected GoModCache RO and EphemeralGoCache RW, got %+v", runMounts)
	}
	if runMounts.EphemeralGoCache.Source != ephDir {
		t.Fatalf("expected ephemeral source %q, got %q", ephDir, runMounts.EphemeralGoCache.Source)
	}
	if lease.Key() != key || lease.VolumeID() == "" || lease.SnapshotID() == "" {
		t.Fatalf("unexpected lease metadata: %+v", lease)
	}
	if bm := lease.BaselineMounts(); !bm.GoModCache.ReadOnly || !bm.GoCache.ReadOnly {
		t.Fatalf("expected RO baseline mounts on lease, got %+v", bm)
	}
}

func assertActiveLeasesCount(t *testing.T, ctx context.Context, mgr *GoCacheManager, key CacheKey, want int) {
	t.Helper()
	info, err := mgr.VolumeInfo(ctx, key)
	if err != nil || info.ActiveLeases != want {
		t.Fatalf("expected ActiveLeases=%d, got %+v err=%v", want, info, err)
	}
}

func TestUntrustedPathAFailClosedBaselineMutation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))
	runner := defaultFakeRunner()
	mgr := newTestManager(t, filepath.Join(t.TempDir(), "caches"), runner, clk)

	sourceDir := t.TempDir()
	key := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/private"}
	origSnap, err := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:       key,
		Trust:     TrustTrustedDefaultBranch,
		SourceDir: sourceDir,
		BaseSHA:   "1111111111111111111111111111111111111111",
	})
	if err != nil {
		t.Fatalf("trusted PopulateBaseline() error = %v", err)
	}
	clk.Advance(2 * time.Hour)

	cases := []struct {
		name     string
		trust    ExecutionTrust
		isPathA  bool
		isPRFork bool
	}{
		{name: "untrusted_path_a", trust: TrustUntrustedPathA},
		{name: "pr_fork", trust: TrustPRFork},
		{name: "phase2_writer", trust: TrustPathBFactory},
		{name: "empty_zero_value_fail_closed", trust: ""},
		{name: "unknown_value_fail_closed", trust: ExecutionTrust("unrecognized")},
		{name: "trusted_flag_overridden_by_path_a", trust: TrustTrustedDefaultBranch, isPathA: true},
		{name: "trusted_flag_overridden_by_pr_fork", trust: TrustTrustedDefaultBranch, isPRFork: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertUntrustedRejected(t, ctx, mgr, key, sourceDir, tc.trust, tc.isPathA, tc.isPRFork)
		})
	}

	if runner.downloadCalls != 1 || runner.warmCalls != 1 {
		t.Fatalf("expected runner not invoked on untrusted calls, got %d/%d", runner.downloadCalls, runner.warmCalls)
	}
	after, err := mgr.VolumeInfo(ctx, key)
	if err != nil {
		t.Fatalf("VolumeInfo() error = %v", err)
	}
	if after.SnapshotID != origSnap.SnapshotID || !after.LastUsedAt.Equal(origSnap.LastUsedAt) {
		t.Fatalf("baseline altered by rejected mutation: before=%+v after=%+v", origSnap, after)
	}
}

func assertUntrustedRejected(
	t *testing.T,
	ctx context.Context,
	mgr *GoCacheManager,
	existingKey CacheKey,
	sourceDir string,
	trust ExecutionTrust,
	isPathA, isPRFork bool,
) {
	t.Helper()
	_, mutErr := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:       existingKey,
		Trust:     trust,
		IsPathA:   isPathA,
		IsPRFork:  isPRFork,
		SourceDir: sourceDir,
		BaseSHA:   "2222222222222222222222222222222222222222",
	})
	if !errors.Is(mutErr, ErrUntrustedBaselineMutation) || !workflow.IsTerminalPolicy(mutErr) {
		t.Fatalf("expected terminal ErrUntrustedBaselineMutation, got %v", mutErr)
	}

	newKey := CacheKey{Toolchain: "go1.27.5", Repo: "attacker/fork"}
	_, newErr := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:       newKey,
		Trust:     trust,
		IsPathA:   isPathA,
		IsPRFork:  isPRFork,
		SourceDir: sourceDir,
	})
	if !errors.Is(newErr, ErrUntrustedBaselineMutation) {
		t.Fatalf("expected ErrUntrustedBaselineMutation on new key, got %v", newErr)
	}
	if _, infoErr := mgr.VolumeInfo(ctx, newKey); !errors.Is(infoErr, ErrBaselineNotFound) {
		t.Fatalf("untrusted call must not create volume, VolumeInfo err = %v", infoErr)
	}
}

func TestSeedEphemeralGOCACHEIsolationAndPermissions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mgr := newTestManager(t, filepath.Join(t.TempDir(), "caches"), defaultFakeRunner(), nil)

	key := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/iso"}
	snap, err := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:       key,
		Trust:     TrustTrustedDefaultBranch,
		SourceDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("PopulateBaseline() error = %v", err)
	}

	eph1 := t.TempDir() // starts as 0700; SeedEphemeralGOCACHE must normalize to 0755
	res, err := mgr.SeedEphemeralGOCACHE(ctx, key, eph1)
	if err != nil || res.FilesCopied != 4 || res.BytesCopied == 0 {
		t.Fatalf("unexpected SeedResult %+v err=%v", res, err)
	}

	verifyTreeNormalizedModes(t, eph1)
	assertMode(t, filepath.Join(eph1, "00/0001-a"), 0o644)
	assertMode(t, filepath.Join(eph1, "bin/cgo-tool"), 0o755)
	assertMode(t, filepath.Join(eph1, "wide/bad-exec"), 0o644)
	assertDistinctInodes(t, filepath.Join(snap.GoCacheDir, "00/0001-a"), filepath.Join(eph1, "00/0001-a"))

	// Poison/mutate/delete inside ephemeral GOCACHE and confirm baseline stays intact.
	writeWithMode(t, filepath.Join(eph1, "00/0001-a"), []byte("POISONED_OBJECT"), 0o600)
	if err := os.Remove(filepath.Join(eph1, "0a/nested/idx")); err != nil {
		t.Fatalf("remove ephemeral file: %v", err)
	}
	writeWithMode(t, filepath.Join(eph1, "extra.bin"), []byte("run-only"), 0o600)

	assertRootFileContent(t, snap.GoCacheDir, "00/0001-a", "race-stdlib-obj")
	assertRootFileExists(t, snap.GoCacheDir, "0a/nested/idx")
	assertRootFileNotExists(t, snap.GoCacheDir, "extra.bin")

	eph2 := filepath.Join(t.TempDir(), "fresh-eph2")
	if _, err := mgr.SeedEphemeralGOCACHE(ctx, key, eph2); err != nil {
		t.Fatalf("second SeedEphemeralGOCACHE() error = %v", err)
	}
	assertRootFileContent(t, eph2, "00/0001-a", "race-stdlib-obj")

	if _, err := mgr.SeedEphemeralGOCACHE(ctx, key, filepath.Join(mgr.RootDir(), "bad-dest")); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for overlapping destDir, got %v", err)
	}
}

func TestPruneUnusedVolumesActiveLeasesAndExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := newStepClock(t0)
	cacheRoot := filepath.Join(t.TempDir(), "caches")
	mgr := newTestManager(t, cacheRoot, defaultFakeRunner(), clk)

	keyA := CacheKey{Toolchain: "go1.27.5", Repo: "org/repo-a"}
	keyB := CacheKey{Toolchain: "go1.27.5", Repo: "org/repo-b"}
	srcDir := t.TempDir()

	snapA := mustPopulate(t, ctx, mgr, keyA, srcDir)
	snapB := mustPopulate(t, ctx, mgr, keyB, srcDir)

	clk.Advance(10 * time.Hour)
	if err := mgr.TouchVolume(ctx, keyA); err != nil {
		t.Fatalf("TouchVolume A error = %v", err)
	}
	assertLastUsedAt(t, ctx, mgr, keyA, t0.Add(10*time.Hour))

	// Advance to t0+25h: B expires (>= 24h), A stays (age 15h).
	clk.Advance(15 * time.Hour)
	assertPrunedCount(t, ctx, mgr, 24*time.Hour, 1)
	assertPathNotExists(t, snapB.VolumeDir)

	// Pin A via active lease; advance 200h and verify olderThan=0 still skips pinned volume.
	leaseA, err := mgr.AcquireLease(ctx, keyA)
	if err != nil {
		t.Fatalf("AcquireLease A error = %v", err)
	}
	clk.Advance(200 * time.Hour)
	assertPrunedCount(t, ctx, mgr, 0, 0)
	assertPathExists(t, snapA.VolumeDir)

	// Refresh baseline while snapA is pinned -> snapA stays on disk until leaseA.Release().
	snapA2 := mustPopulate(t, ctx, mgr, keyA, srcDir)
	if snapA2.SnapshotID == snapA.SnapshotID {
		t.Fatalf("expected new snapshot ID on refresh")
	}
	assertPathExists(t, leaseA.GoCacheBaselineDir())
	if err := leaseA.Release(); err != nil {
		t.Fatalf("leaseA.Release() error = %v", err)
	}
	assertPathNotExists(t, filepath.Dir(snapA.GoCacheDir))

	// 1h after release: still fresh under 24h TTL. Verify reload preserves last_used_at.
	clk.Advance(1 * time.Hour)
	assertPrunedCount(t, ctx, mgr, 24*time.Hour, 0)

	restarted := newTestManager(t, cacheRoot, defaultFakeRunner(), clk)
	vols, err := restarted.ListVolumes(ctx)
	if err != nil || len(vols) != 1 || vols[0].Key != keyA {
		t.Fatalf("expected 1 persisted volume A after restart, got %+v err=%v", vols, err)
	}

	clk.Advance(24 * time.Hour)
	assertPrunedCount(t, ctx, restarted, 24*time.Hour, 1)
}

func TestManagerStartupCleanupAndValidationErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cacheRoot := filepath.Join(t.TempDir(), "caches")
	staleStage := filepath.Join(cacheRoot, stagingDirName, "leftover-1")
	mustMkdir(t, staleStage)

	mgr := newTestManager(t, cacheRoot, defaultFakeRunner(), nil)
	assertPathNotExists(t, staleStage)

	missing := CacheKey{Toolchain: "go1.27.5", Repo: "org/missing"}
	if _, err := mgr.AcquireLease(ctx, missing); !errors.Is(err, ErrBaselineNotFound) {
		t.Fatalf("expected ErrBaselineNotFound, got %v", err)
	}
	if _, err := mgr.SeedEphemeralGOCACHE(ctx, missing, filepath.Join(t.TempDir(), "dst")); !errors.Is(err, ErrBaselineNotFound) {
		t.Fatalf("expected ErrBaselineNotFound, got %v", err)
	}
	if _, err := mgr.BaselineMountSpecs(ctx, missing); !errors.Is(err, ErrBaselineNotFound) {
		t.Fatalf("expected ErrBaselineNotFound, got %v", err)
	}
	if err := mgr.TouchVolume(ctx, missing); !errors.Is(err, ErrBaselineNotFound) {
		t.Fatalf("expected ErrBaselineNotFound, got %v", err)
	}
	if _, err := mgr.PruneUnusedVolumes(ctx, -time.Second); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath on negative olderThan, got %v", err)
	}
}

func TestConcurrentReadersAndGCStress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))
	mgr := newTestManager(t, filepath.Join(t.TempDir(), "caches"), defaultFakeRunner(), clk)

	key := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/concurrent"}
	idleKey := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/idle"}
	srcDir := t.TempDir()

	mustPopulate(t, ctx, mgr, key, srcDir)
	mustPopulate(t, ctx, mgr, idleKey, srcDir)

	pin, err := mgr.AcquireLease(ctx, key)
	if err != nil {
		t.Fatalf("AcquireLease error = %v", err)
	}
	defer func() { _ = pin.Release() }()

	var errCount atomic.Int32
	var firstErr atomic.Value
	recordErr := func(e error) {
		if e != nil {
			errCount.Add(1)
			firstErr.CompareAndSwap(nil, e.Error())
		}
	}

	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			runConcurrentReaderWorker(t, ctx, mgr, key, id, 8, recordErr)
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		runConcurrentWriterAndGC(ctx, mgr, key, srcDir, clk, recordErr)
	}()

	wg.Wait()
	if errCount.Load() > 0 {
		t.Fatalf("concurrent stress failed (%d errors): %v", errCount.Load(), firstErr.Load())
	}
	if _, err := mgr.VolumeInfo(ctx, idleKey); !errors.Is(err, ErrBaselineNotFound) {
		t.Fatalf("expected idleKey pruned during GC, VolumeInfo err = %v", err)
	}
	info, err := mgr.VolumeInfo(ctx, key)
	if err != nil || info.ActiveLeases != 1 {
		t.Fatalf("expected pinned key ActiveLeases=1, got %+v err=%v", info, err)
	}
}

func runConcurrentReaderWorker(
	t *testing.T,
	ctx context.Context,
	mgr *GoCacheManager,
	key CacheKey,
	workerID, iters int,
	recordErr func(error),
) {
	for i := 0; i < iters; i++ {
		eph := filepath.Join(t.TempDir(), fmt.Sprintf("w%d-%d", workerID, i))
		if _, err := mgr.SeedEphemeralGOCACHE(ctx, key, eph); err != nil {
			recordErr(err)
			return
		}
		if _, err := mgr.BaselineMountSpecs(ctx, key); err != nil {
			recordErr(err)
			return
		}
		l, err := mgr.AcquireLease(ctx, key)
		if err != nil {
			recordErr(err)
			return
		}
		if _, err := mgr.VolumeInfo(ctx, key); err != nil {
			recordErr(err)
			_ = l.Release()
			return
		}
		if err := l.Release(); err != nil {
			recordErr(err)
			return
		}
	}
}

func runConcurrentWriterAndGC(
	ctx context.Context,
	mgr *GoCacheManager,
	key CacheKey,
	srcDir string,
	clk *stepClock,
	recordErr func(error),
) {
	for i := 0; i < 4; i++ {
		clk.Advance(1 * time.Hour)
		if _, err := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
			Key:       key,
			Trust:     TrustTrustedDefaultBranch,
			SourceDir: srcDir,
		}); err != nil {
			recordErr(err)
			return
		}
		if _, err := mgr.PruneUnusedVolumes(ctx, 30*time.Minute); err != nil {
			recordErr(err)
			return
		}
	}
}

func mustPopulate(t *testing.T, ctx context.Context, mgr *GoCacheManager, key CacheKey, srcDir string) BaselineSnapshot {
	t.Helper()
	snap, err := mgr.PopulateBaseline(ctx, PopulateBaselineRequest{
		Key:       key,
		Trust:     TrustTrustedDefaultBranch,
		SourceDir: srcDir,
	})
	if err != nil {
		t.Fatalf("PopulateBaseline(%s) error = %v", key.String(), err)
	}
	return snap
}

func assertPrunedCount(t *testing.T, ctx context.Context, mgr *GoCacheManager, ttl time.Duration, want int) {
	t.Helper()
	got, err := mgr.PruneUnusedVolumes(ctx, ttl)
	if err != nil {
		t.Fatalf("PruneUnusedVolumes(%v) error = %v", ttl, err)
	}
	if got != want {
		t.Fatalf("PruneUnusedVolumes(%v) = %d, want %d", ttl, got, want)
	}
}

func assertLastUsedAt(t *testing.T, ctx context.Context, mgr *GoCacheManager, key CacheKey, want time.Time) {
	t.Helper()
	info, err := mgr.VolumeInfo(ctx, key)
	if err != nil {
		t.Fatalf("VolumeInfo(%s) error = %v", key.String(), err)
	}
	if !info.LastUsedAt.Equal(want) {
		t.Fatalf("LastUsedAt(%s) = %v, want %v", key.String(), info.LastUsedAt, want)
	}
}

func assertDistinctInodes(t *testing.T, pathA, pathB string) {
	t.Helper()
	infoA, err := os.Stat(pathA)
	if err != nil {
		t.Fatalf("stat %s: %v", pathA, err)
	}
	infoB, err := os.Stat(pathB)
	if err != nil {
		t.Fatalf("stat %s: %v", pathB, err)
	}
	if os.SameFile(infoA, infoB) {
		t.Fatalf("%s and %s must not share the same inode", pathA, pathB)
	}
}

func assertRootFileContent(t *testing.T, dir, rel, want string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	got, err := root.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s/%s: %v", dir, rel, err)
	}
	if string(got) != want {
		t.Fatalf("file %s/%s = %q, want %q", dir, rel, string(got), want)
	}
}

func assertRootFileExists(t *testing.T, dir, rel string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Stat(rel); err != nil {
		t.Fatalf("expected %s/%s to exist: %v", dir, rel, err)
	}
}

func assertRootFileNotExists(t *testing.T, dir, rel string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Stat(rel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s/%s not to exist, got err=%v", dir, rel, err)
	}
}

func assertPathExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("expected path %s to exist: %v", p, err)
	}
}

func assertPathNotExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected path %s not to exist, got err=%v", p, err)
	}
}

func verifyTreeNormalizedModes(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			t.Fatalf("unexpected symlink in %s", p)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		perm := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		if info.IsDir() {
			if perm != 0o755 {
				t.Fatalf("dir %s mode = %#o, want 0755", p, perm)
			}
			return nil
		}
		if perm != 0o644 && perm != 0o755 {
			t.Fatalf("file %s mode = %#o, want 0644 or 0755", p, perm)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}
