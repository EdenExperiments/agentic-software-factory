package archive_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
)

type controllableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newControllableClock(start time.Time) *controllableClock {
	return &controllableClock{now: start.UTC()}
}

func (c *controllableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controllableClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestFSCacheVolumePrunerLifecycleAndPins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := archive.NewFSCacheVolumePruner(""); err == nil {
		t.Fatal("expected error for empty root dir")
	}

	root := filepath.Join(t.TempDir(), "cache-volumes")
	clk := newControllableClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	pruner, err := archive.NewFSCacheVolumePruner(root, archive.WithCacheClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFSCacheVolumePruner: %v", err)
	}

	verifyCachePrunerEmptyAndValidation(ctx, t, pruner)
	seedTestCacheVolumes(ctx, t, pruner, root, clk.Now())

	releasePinned := pinAndVerifyCacheVolume(t, pruner, "vol-pinned")

	clk.Advance(200 * time.Hour)
	if err := pruner.Touch("vol-fresh"); err != nil {
		t.Fatalf("Touch vol-fresh: %v", err)
	}
	if ts, ok := pruner.LastUsedAt("vol-fresh"); !ok || !ts.Equal(clk.Now()) {
		t.Fatalf("LastUsedAt(vol-fresh) = (%v, %v), want %v", ts, ok, clk.Now())
	}

	pruned, err := pruner.PruneUnusedVolumes(ctx, 168*time.Hour)
	if err != nil {
		t.Fatalf("PruneUnusedVolumes: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneUnusedVolumes pruned = %d, want 2", pruned)
	}

	assertDirExists(t, filepath.Join(root, "vol-pinned"), true)
	assertDirExists(t, filepath.Join(root, "vol-fresh"), true)
	assertDirExists(t, filepath.Join(root, "vol-expired"), false)
	assertDirExists(t, filepath.Join(root, "vol-untracked-old"), false)

	verifyCacheVolumeReleaseExpiry(ctx, t, pruner, root, clk, releasePinned)
}

func verifyCachePrunerEmptyAndValidation(ctx context.Context, t *testing.T, pruner *archive.FSCacheVolumePruner) {
	t.Helper()
	n, err := pruner.PruneUnusedVolumes(ctx, 24*time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("PruneUnusedVolumes missing root = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := pruner.PruneUnusedVolumes(ctx, 0); err == nil {
		t.Fatal("expected error for non-positive olderThan")
	}
	if _, err := pruner.Acquire("../bad"); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("Acquire bad volume expected ErrInvalidSegment, got %v", err)
	}
	if err := pruner.Touch("bad/vol"); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("Touch bad volume expected ErrInvalidSegment, got %v", err)
	}
}

func seedTestCacheVolumes(
	ctx context.Context,
	t *testing.T,
	pruner *archive.FSCacheVolumePruner,
	root string,
	now time.Time,
) {
	t.Helper()
	for _, name := range []string{"vol-pinned", "vol-fresh", "vol-expired"} {
		if err := pruner.WithReadLease(ctx, name, func(volRoot *os.Root) error {
			return volRoot.WriteFile("pkg.a", []byte("cached"), 0o600)
		}); err != nil {
			t.Fatalf("WithReadLease %s: %v", name, err)
		}
	}

	untrackedDir := filepath.Join(root, "vol-untracked-old")
	mustMkdirAll(t, untrackedDir)
	setMtime(t, untrackedDir, now.Add(-200*time.Hour))
}

func pinAndVerifyCacheVolume(t *testing.T, pruner *archive.FSCacheVolumePruner, vol string) func() {
	t.Helper()
	release, err := pruner.Acquire(vol)
	if err != nil {
		t.Fatalf("Acquire %s: %v", vol, err)
	}
	if pruner.ActivePins(vol) != 1 {
		t.Fatalf("ActivePins(%s) = %d, want 1", vol, pruner.ActivePins(vol))
	}
	return release
}

func verifyCacheVolumeReleaseExpiry(
	ctx context.Context,
	t *testing.T,
	pruner *archive.FSCacheVolumePruner,
	root string,
	clk *controllableClock,
	releasePinned func(),
) {
	t.Helper()
	releasePinned()
	releasePinned()
	if pruner.ActivePins("vol-pinned") != 0 {
		t.Fatalf("ActivePins after release = %d, want 0", pruner.ActivePins("vol-pinned"))
	}

	pruned, err := pruner.PruneUnusedVolumes(ctx, 168*time.Hour)
	if err != nil || pruned != 0 {
		t.Fatalf("immediate prune after release = (%d, %v), want (0, nil)", pruned, err)
	}

	clk.Advance(100 * time.Hour)
	if err := pruner.Touch("vol-fresh"); err != nil {
		t.Fatalf("Touch vol-fresh: %v", err)
	}
	clk.Advance(69 * time.Hour)
	pruned, err = pruner.PruneUnusedVolumes(ctx, 168*time.Hour)
	if err != nil {
		t.Fatalf("prune after expiry: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected 1 pruned volume after expiry, got %d", pruned)
	}
	assertDirExists(t, filepath.Join(root, "vol-pinned"), false)
	assertDirExists(t, filepath.Join(root, "vol-fresh"), true)
}

func TestFSCacheVolumePrunerConcurrentReadersAndGC(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	root := filepath.Join(t.TempDir(), "cache-conc")
	clk := newControllableClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	pruner, err := archive.NewFSCacheVolumePruner(root, archive.WithCacheClock(clk.Now))
	if err != nil {
		t.Fatalf("NewFSCacheVolumePruner: %v", err)
	}

	var readCount atomic.Int64
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := range 5 {
				err := pruner.WithReadLease(ctx, "shared-go-cache", func(volRoot *os.Root) error {
					readCount.Add(1)
					name := fmt.Sprintf("f-%d-%d", idx, j)
					return volRoot.WriteFile(name, []byte("data"), 0o600)
				})
				if err != nil {
					t.Errorf("WithReadLease: %v", err)
					return
				}
			}
		}(i)
	}

	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, gcErr := pruner.PruneUnusedVolumes(ctx, time.Minute); gcErr != nil {
				t.Errorf("PruneUnusedVolumes concurrent: %v", gcErr)
			}
		}()
	}

	wg.Wait()
	if readCount.Load() != 30 {
		t.Fatalf("readCount = %d, want 30", readCount.Load())
	}
	assertDirExists(t, filepath.Join(root, "shared-go-cache"), true)
}

func assertDirExists(t *testing.T, p string, want bool) {
	t.Helper()
	_, err := os.Stat(p)
	if want && err != nil {
		t.Fatalf("expected %q to exist: %v", p, err)
	}
	if !want && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %q to be removed, stat err=%v", p, err)
	}
}
