package archive_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type stubSessionChecker struct {
	set archive.ProtectedSessionSet
	err error
}

func (s stubSessionChecker) ProtectedSessions(context.Context) (archive.ProtectedSessionSet, error) {
	if s.err != nil {
		return archive.ProtectedSessionSet{}, s.err
	}
	return s.set, nil
}

type stubCachePruner struct {
	pruned int
	err    error
	gotTTL time.Duration
}

func (s *stubCachePruner) PruneUnusedVolumes(_ context.Context, olderThan time.Duration) (int, error) {
	s.gotTTL = olderThan
	return s.pruned, s.err
}

type stubContainerPruner struct {
	mu        sync.Mutex
	calls     int
	pruned    int
	err       error
	gotCutoff time.Time
}

func (s *stubContainerPruner) PruneExpiredContainers(_ context.Context, cutoff time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.gotCutoff = cutoff
	return s.pruned, s.err
}

func (s *stubContainerPruner) snapshot() (int, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.gotCutoff
}

func TestRetentionGCValidation(t *testing.T) {
	t.Parallel()

	badTTLs := []config.RetentionConfig{
		{ArtifactsTTL: config.Duration(-time.Second)},
		{ClonesTTL: config.Duration(-time.Second)},
		{SessionsTTL: config.Duration(-time.Second)},
		{RiverJobsTTL: config.Duration(-time.Second)},
		{UnusedCacheVolumesTTL: config.Duration(-time.Second)},
	}
	for _, r := range badTTLs {
		if _, err := archive.NewRetentionGC(archive.RetentionGCConfig{Retention: r}); err == nil {
			t.Fatalf("expected error for negative TTL %+v", r)
		}
	}
	if _, err := archive.NewRetentionGC(archive.RetentionGCConfig{ContainersTTL: -time.Second}); err == nil {
		t.Fatal("expected error for negative ContainersTTL")
	}

	if _, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		SessionsDir: t.TempDir(),
		Retention: config.RetentionConfig{
			SessionsTTL: config.Duration(time.Hour),
		},
	}); err == nil {
		t.Fatal("expected error when sessions_ttl is enabled without SessionChecker")
	}

	if _, err := archive.NewRetentionGCWorker(nil); err == nil {
		t.Fatal("expected error for nil RetentionGC in NewRetentionGCWorker")
	}
	if _, err := archive.NewPeriodicGCJob(archive.PeriodicGCConfig{Interval: -time.Second}); err == nil {
		t.Fatal("expected error for negative periodic interval")
	}
	if _, err := archive.RegisterRetentionGC(nil, &archive.RetentionGC{}, archive.PeriodicGCConfig{}); err == nil {
		t.Fatal("expected error for nil River workers")
	}
}

func TestRetentionGCArtifactsAndClonesAndCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	baseDir := t.TempDir()
	artifactsDir := filepath.Join(baseDir, "artifacts")
	clonesDir := filepath.Join(baseDir, "clones")
	outsideSentinel := seedGCArtifactsAndClones(t, baseDir, artifactsDir, clonesDir, now)

	cacheStub := &stubCachePruner{pruned: 3}
	containerStub := &stubContainerPruner{pruned: 2}
	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention: config.RetentionConfig{
			ArtifactsTTL:          config.Duration(720 * time.Hour),
			ClonesTTL:             config.Duration(24 * time.Hour),
			UnusedCacheVolumesTTL: config.Duration(168 * time.Hour),
		},
		ArtifactsDir:      artifactsDir,
		ClonesDir:         clonesDir,
		CacheVolumePruner: cacheStub,
		ContainerPruner:   containerStub,
		ContainersTTL:     archive.DefaultContainersTTL,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}

	report, err := gc.Run(ctx)
	if err != nil {
		t.Fatalf("gc.Run: %v", err)
	}
	if report.ArtifactsPruned != 3 {
		t.Fatalf("ArtifactsPruned = %d, want 3", report.ArtifactsPruned)
	}
	if report.ClonesPruned != 3 {
		t.Fatalf("ClonesPruned = %d, want 3", report.ClonesPruned)
	}
	if report.CacheVolumesPruned != 3 || cacheStub.gotTTL != 168*time.Hour {
		t.Fatalf("CacheVolumesPruned = %d (ttl=%v), want 3 (168h)", report.CacheVolumesPruned, cacheStub.gotTTL)
	}
	calls, cutoff := containerStub.snapshot()
	wantCutoff := now.Add(-archive.DefaultContainersTTL)
	if report.ContainersPruned != 2 || calls != 1 || !cutoff.Equal(wantCutoff) {
		t.Fatalf("ContainersPruned = %d (calls=%d, cutoff=%v), want 2 (calls=1, cutoff=%v)", report.ContainersPruned, calls, cutoff, wantCutoff)
	}

	assertDirExists(t, filepath.Join(artifactsDir, "org/repo/run-expired"), false)
	assertDirExists(t, filepath.Join(artifactsDir, "org/repo/run-fresh"), true)
	assertDirExists(t, filepath.Join(artifactsDir, "deadorg"), false)
	assertDirExists(t, filepath.Join(artifactsDir, "flat-expired"), false)

	assertDirExists(t, filepath.Join(clonesDir, "ws-old"), false)
	assertDirExists(t, filepath.Join(clonesDir, "ws-plain-old"), false)
	assertDirExists(t, filepath.Join(clonesDir, "ws-fresh"), true)
	assertDirExists(t, filepath.Join(clonesDir, "org"), false)
	assertDirExists(t, outsideSentinel, true)
}

func TestRetentionGCContainers_DisabledWithoutPrunerOrTTL(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	noPruner, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		ContainersTTL: 12 * time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}
	if n, err := noPruner.PruneContainers(context.Background()); err != nil || n != 0 {
		t.Fatalf("noPruner.PruneContainers = (%d, %v), want (0, nil)", n, err)
	}

	stub := &stubContainerPruner{pruned: 5}
	noTTL, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		ContainerPruner: stub,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}
	if n, err := noTTL.PruneContainers(context.Background()); err != nil || n != 0 {
		t.Fatalf("noTTL.PruneContainers = (%d, %v), want (0, nil)", n, err)
	}
	if calls, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("expected ContainerPruner not to be called when ContainersTTL is 0, got %d calls", calls)
	}
}

func TestRetentionGCContainers_RespectsCancelledContext(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	stub := &stubContainerPruner{pruned: 1}
	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		ContainerPruner: stub,
		ContainersTTL:   6 * time.Hour,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gc.PruneContainers(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("expected 0 calls on cancelled context, got %d", calls)
	}
}

func TestRetentionGCContainers_JoinsErrorAndRunsViaWorker(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	wantErr := errors.New("docker unavailable")
	cacheStub := &stubCachePruner{pruned: 4}
	containerStub := &stubContainerPruner{pruned: 1, err: wantErr}
	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention:         config.RetentionConfig{UnusedCacheVolumesTTL: config.Duration(24 * time.Hour)},
		CacheVolumePruner: cacheStub,
		ContainerPruner:   containerStub,
		ContainersTTL:     6 * time.Hour,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}
	report, err := gc.Run(context.Background())
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected joined error %v, got %v", wantErr, err)
	}
	if report.CacheVolumesPruned != 4 {
		t.Fatalf("CacheVolumesPruned = %d, want 4", report.CacheVolumesPruned)
	}
	if report.ContainersPruned != 1 {
		t.Fatalf("ContainersPruned = %d, want 1", report.ContainersPruned)
	}

	worker, err := archive.NewRetentionGCWorker(gc)
	if err != nil {
		t.Fatalf("NewRetentionGCWorker: %v", err)
	}
	if err := worker.Work(context.Background(), nil); !errors.Is(err, wantErr) {
		t.Fatalf("worker.Work error = %v, want %v", err, wantErr)
	}
	calls, cutoff := containerStub.snapshot()
	wantCutoff := now.Add(-6 * time.Hour)
	if calls != 2 || !cutoff.Equal(wantCutoff) {
		t.Fatalf("container calls=%d cutoff=%v, want calls=2 cutoff=%v", calls, cutoff, wantCutoff)
	}
}

func seedGCArtifactsAndClones(t *testing.T, baseDir, artifactsDir, clonesDir string, now time.Time) string {
	t.Helper()
	outsideDir := filepath.Join(baseDir, "outside-target")
	mustMkdirAll(t, outsideDir)
	outsideSentinel := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(outsideSentinel, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write outside sentinel: %v", err)
	}

	store, err := archive.NewFSArtifactStore(artifactsDir)
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}
	writeArtifactWithAge(t, store, "org/repo", "run-expired", "manifest.json", now.Add(-730*time.Hour))
	writeArtifactWithAge(t, store, "org/repo", "run-fresh", "manifest.json", now.Add(-730*time.Hour))
	writeArtifactWithAge(t, store, "org/repo", "run-fresh", "logs/fresh.log", now.Add(-2*time.Hour))
	setMtime(t, filepath.Join(artifactsDir, "org/repo/run-fresh"), now.Add(-730*time.Hour))
	writeArtifactWithAge(t, store, "deadorg/deadrepo", "run-only-old", "manifest.json", now.Add(-800*time.Hour))

	flatOld := filepath.Join(artifactsDir, "flat-expired")
	mustMkdirAll(t, flatOld)
	if err := os.WriteFile(filepath.Join(flatOld, "out.log"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write flatOld: %v", err)
	}
	setTreeMtime(t, flatOld, now.Add(-750*time.Hour))

	makeCloneDir(t, filepath.Join(clonesDir, "ws-old"), true, now.Add(-48*time.Hour))
	makeCloneDir(t, filepath.Join(clonesDir, "ws-plain-old"), false, now.Add(-48*time.Hour))
	makeCloneDir(t, filepath.Join(clonesDir, "ws-fresh"), true, now.Add(-2*time.Hour))
	makeCloneDir(t, filepath.Join(clonesDir, "org/repo/pristine-old"), true, now.Add(-48*time.Hour))
	mustSymlink(t, outsideDir, filepath.Join(clonesDir, "symlink-escape"))
	return outsideSentinel
}

func TestRetentionGCSessionsExemptionsAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	sessionsDir := filepath.Join(t.TempDir(), "sessions")
	seedUnitSessions(t, sessionsDir, now)

	failingGC, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention:      config.RetentionConfig{SessionsTTL: config.Duration(168 * time.Hour)},
		SessionsDir:    sessionsDir,
		SessionChecker: stubSessionChecker{err: errors.New("db unavailable")},
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC failing: %v", err)
	}
	if _, err := failingGC.Run(ctx); err == nil {
		t.Fatal("expected Run to fail closed when SessionChecker errors")
	}
	assertDirExists(t, filepath.Join(sessionsDir, "run-completed-old"), true)

	protected := archive.ProtectedSessionSet{
		RunIDs:      map[string]struct{}{"run-active-claim": {}},
		TaskIDs:     map[string]struct{}{"task-needs-human": {}},
		SessionDirs: map[string]struct{}{filepath.Join(sessionsDir, "sess-by-dir-path"): {}},
		TaskScopes: []archive.TaskSessionScope{
			{TaskID: "t-42", Repo: "org/app", IssueNumber: 42, ClaimEpoch: 2},
		},
	}
	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention:      config.RetentionConfig{SessionsTTL: config.Duration(168 * time.Hour)},
		SessionsDir:    sessionsDir,
		SessionChecker: stubSessionChecker{set: protected},
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}

	report, err := gc.Run(ctx)
	if err != nil {
		t.Fatalf("gc.Run: %v", err)
	}
	if report.SessionsPruned != 1 {
		t.Fatalf("SessionsPruned = %d, want 1", report.SessionsPruned)
	}

	assertDirExists(t, filepath.Join(sessionsDir, "run-active-claim"), true)
	assertDirExists(t, filepath.Join(sessionsDir, "task-needs-human"), true)
	assertDirExists(t, filepath.Join(sessionsDir, "sess-by-dir-path"), true)
	assertDirExists(t, filepath.Join(sessionsDir, "org_app#42:e2:r1:writer"), true)
	assertDirExists(t, filepath.Join(sessionsDir, "run-fresh-idle"), true)
	assertDirExists(t, filepath.Join(sessionsDir, "run-completed-old"), false)
}

func seedUnitSessions(t *testing.T, sessionsDir string, now time.Time) {
	t.Helper()
	oldAge := now.Add(-200 * time.Hour)
	for _, name := range []string{
		"run-active-claim",
		"task-needs-human",
		"sess-by-dir-path",
		"org_app#42:e2:r1:writer",
		"run-completed-old",
		"run-fresh-idle",
	} {
		dir := filepath.Join(sessionsDir, name, "opencode")
		mustMkdirAll(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0o600); err != nil {
			t.Fatalf("write session %s: %v", name, err)
		}
		age := oldAge
		if name == "run-fresh-idle" {
			age = now.Add(-2 * time.Hour)
		}
		setTreeMtime(t, filepath.Join(sessionsDir, name), age)
	}
}

func writeArtifactWithAge(t *testing.T, store *archive.FSArtifactStore, repo, runID, name string, mtime time.Time) {
	t.Helper()
	if err := store.WriteArtifact(context.Background(), repo, runID, name, []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteArtifact(%s/%s/%s): %v", repo, runID, name, err)
	}
	full := filepath.Join(store.RootDir(), repo, runID, name)
	setMtime(t, full, mtime)
	setMtime(t, filepath.Dir(full), mtime)
	setMtime(t, filepath.Join(store.RootDir(), repo, runID), mtime)
}

func makeCloneDir(t *testing.T, dir string, withGit bool, mtime time.Time) {
	t.Helper()
	if withGit {
		mustMkdirAll(t, filepath.Join(dir, ".git"))
		if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatalf("write HEAD: %v", err)
		}
	}
	mustMkdirAll(t, filepath.Join(dir, "src"))
	if err := os.WriteFile(filepath.Join(dir, "src", "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	setTreeMtime(t, dir, mtime)
}

func setTreeMtime(t *testing.T, root string, mtime time.Time) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		setMtime(t, p, mtime)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir %q: %v", root, err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		setMtime(t, dirs[i], mtime)
	}
}

func setMtime(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("Chtimes(%q): %v", path, err)
	}
}
