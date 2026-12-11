package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var _ CacheVolumePruner = (*FSCacheVolumePruner)(nil)

// CacheVolumePruner prunes unused build/package cache volumes older than olderThan.
// It defines a narrow local contract so internal/durable/archive never imports
// sibling Tier-1 packages such as internal/agentruntime.
type CacheVolumePruner interface {
	PruneUnusedVolumes(ctx context.Context, olderThan time.Duration) (int, error)
}

type cacheVolumeState struct {
	lastUsedAt time.Time
	activePins int
}

// CacheVolumeOption configures an FSCacheVolumePruner.
type CacheVolumeOption func(*FSCacheVolumePruner)

// WithCacheClock overrides the clock used for last_used_at and TTL comparisons.
func WithCacheClock(now func() time.Time) CacheVolumeOption {
	return func(p *FSCacheVolumePruner) {
		if now != nil {
			p.now = now
		}
	}
}

// FSCacheVolumePruner coordinates concurrent cache volume readers and retention
// pruning using sync.RWMutex, active reader pins, and per-volume last_used_at.
type FSCacheVolumePruner struct {
	rootDir string
	now     func() time.Time

	mu      sync.RWMutex
	volumes map[string]*cacheVolumeState
}

// NewFSCacheVolumePruner constructs an FSCacheVolumePruner rooted at rootDir.
func NewFSCacheVolumePruner(rootDir string, opts ...CacheVolumeOption) (*FSCacheVolumePruner, error) {
	trimmed := filepath.Clean(rootDir)
	if len(rootDir) == 0 || trimmed == "." {
		return nil, errors.New("cache volume root directory must not be empty")
	}
	p := &FSCacheVolumePruner{
		rootDir: trimmed,
		now:     func() time.Time { return time.Now().UTC() },
		volumes: make(map[string]*cacheVolumeState),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p, nil
}

// Acquire pins volumeID as in-use, updates its last_used_at timestamp, and returns
// an idempotent release function that unpins it and refreshes last_used_at.
func (p *FSCacheVolumePruner) Acquire(volumeID string) (func(), error) {
	if p == nil {
		return nil, errors.New("cache volume pruner is nil")
	}
	seg, err := validateSingleSegment("volume_id", volumeID)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	st := p.getOrCreateStateLocked(seg)
	st.activePins++
	st.lastUsedAt = p.now()
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if cur, ok := p.volumes[seg]; ok {
				if cur.activePins > 0 {
					cur.activePins--
				}
				cur.lastUsedAt = p.now()
			}
			p.mu.Unlock()
		})
	}, nil
}

// Touch records volumeID as recently used without holding an active pin.
func (p *FSCacheVolumePruner) Touch(volumeID string) error {
	if p == nil {
		return errors.New("cache volume pruner is nil")
	}
	seg, err := validateSingleSegment("volume_id", volumeID)
	if err != nil {
		return err
	}
	p.mu.Lock()
	st := p.getOrCreateStateLocked(seg)
	st.lastUsedAt = p.now()
	p.mu.Unlock()
	return nil
}

// WithReadLease pins volumeID, opens its contained *os.Root under a shared RLock,
// and executes fn while preventing concurrent GC from deleting the volume.
func (p *FSCacheVolumePruner) WithReadLease(
	ctx context.Context,
	volumeID string,
	fn func(volumeRoot *os.Root) error,
) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("cache volume callback must not be nil")
	}
	release, err := p.Acquire(volumeID)
	if err != nil {
		return err
	}
	defer release()

	p.mu.RLock()
	defer p.mu.RUnlock()

	if err := os.MkdirAll(p.rootDir, defaultDirPerm); err != nil {
		return fmt.Errorf("ensure cache volume root %q: %w", p.rootDir, err)
	}
	baseRoot, err := os.OpenRoot(p.rootDir)
	if err != nil {
		return fmt.Errorf("open cache volume root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()

	if err := ensureNoSymlinks(baseRoot, []string{volumeID}, false); err != nil {
		return err
	}
	if err := baseRoot.MkdirAll(volumeID, defaultDirPerm); err != nil {
		return fmt.Errorf("create cache volume %q: %w", volumeID, err)
	}
	volRoot, err := baseRoot.OpenRoot(volumeID)
	if err != nil {
		return fmt.Errorf("open cache volume %q: %w", volumeID, err)
	}
	defer func() { _ = volRoot.Close() }()

	return fn(volRoot)
}

// LastUsedAt returns the recorded last_used_at timestamp for volumeID, if tracked.
func (p *FSCacheVolumePruner) LastUsedAt(volumeID string) (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	st, ok := p.volumes[volumeID]
	if !ok || st.lastUsedAt.IsZero() {
		return time.Time{}, false
	}
	return st.lastUsedAt, true
}

// ActivePins returns the current active reader pin count for volumeID.
func (p *FSCacheVolumePruner) ActivePins(volumeID string) int {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	st, ok := p.volumes[volumeID]
	if !ok {
		return 0
	}
	return st.activePins
}

// PruneUnusedVolumes removes idle cache volume directories whose last_used_at is
// older than olderThan while skipping all actively pinned or recently used volumes.
func (p *FSCacheVolumePruner) PruneUnusedVolumes(ctx context.Context, olderThan time.Duration) (int, error) {
	if p == nil {
		return 0, errors.New("cache volume pruner is nil")
	}
	if err := contextErr(ctx); err != nil {
		return 0, err
	}
	if olderThan <= 0 {
		return 0, errors.New("olderThan must be positive")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	root, err := os.OpenRoot(p.rootDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open cache volume root %q: %w", p.rootDir, err)
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, fmt.Errorf("read cache volume root %q: %w", p.rootDir, err)
	}

	cutoff := p.now().Add(-olderThan)
	pruned := 0
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return pruned, err
		}
		removed, err := p.maybePruneVolume(root, entry, cutoff)
		if err != nil {
			return pruned, err
		}
		if removed {
			pruned++
		}
	}
	return pruned, nil
}

func (p *FSCacheVolumePruner) maybePruneVolume(root *os.Root, entry fs.DirEntry, cutoff time.Time) (bool, error) {
	name := entry.Name()
	st := p.volumes[name]
	if st != nil && st.activePins > 0 {
		return false, nil
	}

	lastUsed, err := p.volumeLastUsed(root, name, st)
	if errors.Is(err, os.ErrNotExist) {
		delete(p.volumes, name)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !lastUsed.Before(cutoff) {
		return false, nil
	}
	if err := root.RemoveAll(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove cache volume %q: %w", name, err)
	}
	delete(p.volumes, name)
	return true, nil
}

func (p *FSCacheVolumePruner) volumeLastUsed(root *os.Root, name string, st *cacheVolumeState) (time.Time, error) {
	if st != nil && !st.lastUsedAt.IsZero() {
		return st.lastUsedAt, nil
	}
	return latestModTime(root, name)
}

func (p *FSCacheVolumePruner) getOrCreateStateLocked(volumeID string) *cacheVolumeState {
	st, ok := p.volumes[volumeID]
	if !ok {
		st = &cacheVolumeState{}
		p.volumes[volumeID] = st
	}
	return st
}
