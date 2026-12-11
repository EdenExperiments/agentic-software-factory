package archive_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
)

func syn(parts ...string) string {
	return strings.Join(parts, "")
}

func TestFSArtifactStoreValidationAndLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	verifyStoreConstructorValidation(t)

	root := filepath.Join(t.TempDir(), "artifacts")
	store, err := archive.NewFSArtifactStore(root, archive.WithArtifactPerms(0o750, 0o640))
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}
	if store.RootDir() != root {
		t.Fatalf("RootDir() = %q, want %q", store.RootDir(), root)
	}

	verifyStoreCRUD(ctx, t, store)
	verifyStoreCancelledCtx(ctx, t, store)
}

func verifyStoreConstructorValidation(t *testing.T) {
	t.Helper()
	if _, err := archive.NewFSArtifactStore("   "); err == nil {
		t.Fatal("expected error for empty root dir")
	}
	if _, err := archive.NewFSArtifactStore("bad\x00root"); err == nil {
		t.Fatal("expected error for null byte in root dir")
	}
}

func verifyStoreCRUD(ctx context.Context, t *testing.T, store *archive.FSArtifactStore) {
	t.Helper()
	listed, err := store.ListArtifacts(ctx, "org/repo", "run-missing")
	if err != nil {
		t.Fatalf("ListArtifacts missing run: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected empty list for missing run, got %v", listed)
	}

	writeMust(ctx, t, store, "org/repo", "run-1", "manifest.json", []byte(`{"ok":true}`))
	writeMust(ctx, t, store, "org/repo", "run-1", "logs/tier0.txt", []byte("pass"))
	writeMust(ctx, t, store, "org/repo", "run-1", "empty.txt", nil)
	writeMust(ctx, t, store, "org/repo", "run-1", "manifest.json", []byte(`{"ok":true,"v":2}`))

	got := readMust(ctx, t, store, "org/repo", "run-1", "manifest.json")
	if string(got) != `{"ok":true,"v":2}` {
		t.Fatalf("ReadArtifact = %q, want updated JSON", got)
	}
	if emptyData := readMust(ctx, t, store, "org/repo", "run-1", "empty.txt"); len(emptyData) != 0 {
		t.Fatalf("expected 0 bytes, got %d", len(emptyData))
	}

	listed, err = store.ListArtifacts(ctx, "org/repo", "run-1")
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	wantList := []string{"empty.txt", "logs/tier0.txt", "manifest.json"}
	if !slices.Equal(listed, wantList) {
		t.Fatalf("ListArtifacts = %v, want %v", listed, wantList)
	}

	writeMust(ctx, t, store, "org/other-repo", "run-1", "manifest.json", []byte(`{"repo":"other"}`))
	if other := string(readMust(ctx, t, store, "org/other-repo", "run-1", "manifest.json")); other != `{"repo":"other"}` {
		t.Fatalf("other-repo ReadArtifact = %q, want other JSON", other)
	}

	if _, err := store.ReadArtifact(ctx, "org/repo", "run-1", "logs"); err == nil {
		t.Fatal("expected error reading directory as artifact")
	}
	if _, err := store.ReadArtifact(ctx, "org/repo", "run-1", "does-not-exist.txt"); err == nil {
		t.Fatal("expected error reading missing artifact")
	}
}

func verifyStoreCancelledCtx(ctx context.Context, t *testing.T, store *archive.FSArtifactStore) {
	t.Helper()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.WriteArtifact(cancelledCtx, "org/repo", "run-1", "x.txt", []byte("hi")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on WriteArtifact, got %v", err)
	}
	if _, err := store.OpenWriter(cancelledCtx, "org/repo", "run-1", "x.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on OpenWriter, got %v", err)
	}
	if _, err := store.ReadArtifact(cancelledCtx, "org/repo", "run-1", "manifest.json"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ReadArtifact, got %v", err)
	}
	if _, err := store.ListArtifacts(cancelledCtx, "org/repo", "run-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ListArtifacts, got %v", err)
	}
}

func TestFSArtifactStoreSegmentValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store, err := archive.NewFSArtifactStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}

	badValues := []string{
		"",
		"   ",
		".",
		"..",
		"../escape",
		"a/../b",
		"a/..",
		"/leading",
		"trailing/",
		"a//b",
		"has\x00null",
		`back\slash`,
		"ctrl\nchar",
		" leading-space",
		"trailing-space ",
	}

	for _, bad := range badValues {
		assertRejectedAllOps(ctx, t, store, bad, "run-1", "manifest.json", "repo="+bad)
		assertRejectedAllOps(ctx, t, store, "org/repo", bad, "manifest.json", "runID="+bad)
		assertRejectedFileOps(ctx, t, store, "org/repo", "run-1", bad, "name="+bad)
	}

	assertRejectedAllOps(ctx, t, store, "org/repo", "run/sub", "manifest.json", "multi-segment-runID")

	if err := store.RegisterRunSecret("../bad", "k", "val"); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("RegisterRunSecret expected ErrInvalidSegment, got %v", err)
	}
}

func assertRejectedAllOps(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, repo, runID, name, label string) {
	t.Helper()
	assertRejectedFileOps(ctx, t, store, repo, runID, name, label)
	if _, err := store.ListArtifacts(ctx, repo, runID); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("ListArtifacts(%s): expected ErrInvalidSegment, got %v", label, err)
	}
}

func assertRejectedFileOps(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, repo, runID, name, label string) {
	t.Helper()
	if err := store.WriteArtifact(ctx, repo, runID, name, []byte("x")); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("WriteArtifact(%s): expected ErrInvalidSegment, got %v", label, err)
	}
	if _, err := store.OpenWriter(ctx, repo, runID, name); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("OpenWriter(%s): expected ErrInvalidSegment, got %v", label, err)
	}
	if _, err := store.ReadArtifact(ctx, repo, runID, name); !errors.Is(err, archive.ErrInvalidSegment) {
		t.Fatalf("ReadArtifact(%s): expected ErrInvalidSegment, got %v", label, err)
	}
}

func TestFSArtifactStoreSymlinkEscapeRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret-host-data"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	rootDir := t.TempDir()
	store, err := archive.NewFSArtifactStore(rootDir)
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}

	verifyRepoSymlinkRejected(ctx, t, store, rootDir, outsideDir)
	verifyRunSymlinkRejected(ctx, t, store, rootDir, outsideDir)
	verifyFileSymlinksRejected(ctx, t, store, rootDir, outsideDir, outsideFile)
}

func verifyRepoSymlinkRejected(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, rootDir, outsideDir string) {
	t.Helper()
	mustMkdirAll(t, filepath.Join(rootDir, "org"))
	mustSymlink(t, outsideDir, filepath.Join(rootDir, "org", "escaped-repo"))

	if _, err := store.ReadArtifact(ctx, "org/escaped-repo", "run-1", "host-secret.txt"); err == nil {
		t.Fatal("expected symlink escape error on repo symlink ReadArtifact")
	}
	if err := store.WriteArtifact(ctx, "org/escaped-repo", "run-1", "pwn.txt", []byte("x")); err == nil {
		t.Fatal("expected symlink escape error on repo symlink WriteArtifact")
	}
	if _, err := store.ListArtifacts(ctx, "org/escaped-repo", "run-1"); err == nil {
		t.Fatal("expected symlink escape error on repo symlink ListArtifacts")
	}
}

func verifyRunSymlinkRejected(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, rootDir, outsideDir string) {
	t.Helper()
	mustMkdirAll(t, filepath.Join(rootDir, "org", "repo"))
	mustSymlink(t, outsideDir, filepath.Join(rootDir, "org", "repo", "run-symlink"))

	if _, err := store.ReadArtifact(ctx, "org/repo", "run-symlink", "host-secret.txt"); err == nil {
		t.Fatal("expected symlink escape error on run symlink ReadArtifact")
	}
	if _, err := store.OpenWriter(ctx, "org/repo", "run-symlink", "pwn.txt"); err == nil {
		t.Fatal("expected symlink escape error on run symlink OpenWriter")
	}
}

func verifyFileSymlinksRejected(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, rootDir, outsideDir, outsideFile string) {
	t.Helper()
	writeMust(ctx, t, store, "org/repo", "run-good", "manifest.json", []byte(`{"safe":true}`))
	writeMust(ctx, t, store, "org/repo", "run-other", "secret.json", []byte(`{"other":true}`))

	runGoodDir := filepath.Join(rootDir, "org", "repo", "run-good")
	mustSymlink(t, outsideFile, filepath.Join(runGoodDir, "escape.txt"))
	mustSymlink(t, filepath.Join("..", "run-other", "secret.json"), filepath.Join(runGoodDir, "cross-run.json"))
	mustSymlink(t, outsideDir, filepath.Join(runGoodDir, "escape-dir"))

	for _, name := range []string{"escape.txt", "cross-run.json", "escape-dir/host-secret.txt"} {
		if _, err := store.ReadArtifact(ctx, "org/repo", "run-good", name); err == nil {
			t.Fatalf("ReadArtifact(%q) unexpectedly succeeded through symlink", name)
		}
		if err := store.WriteArtifact(ctx, "org/repo", "run-good", name, []byte("overwrite")); err == nil {
			t.Fatalf("WriteArtifact(%q) unexpectedly succeeded through symlink", name)
		}
		if _, err := store.OpenWriter(ctx, "org/repo", "run-good", name); err == nil {
			t.Fatalf("OpenWriter(%q) unexpectedly succeeded through symlink", name)
		}
	}

	listed, err := store.ListArtifacts(ctx, "org/repo", "run-good")
	if err != nil {
		t.Fatalf("ListArtifacts run-good: %v", err)
	}
	if !slices.Equal(listed, []string{"manifest.json"}) {
		t.Fatalf("ListArtifacts = %v, want [manifest.json]", listed)
	}
}

func TestFSArtifactStoreRedactionAndCrossChunk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store, err := archive.NewFSArtifactStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}

	runSecret := syn("ephemeral_run_", strings.Repeat("A9z2", 80))
	globalSecret := syn("global_proxy_", "tok_9f8e7d6c5b4a3210")
	ghPAT := syn("ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
	anthKey := syn("sk-ant-api03-", "abcdefghijklmnopqrstuvwxyz0123456789")
	pgDSN := syn("postgres://", "factory_role:", "S3cr3tPassw0rd99", "@db.internal:5432/factory")

	if err := store.RegisterRunSecret("run-red", "opencode_pw", runSecret); err != nil {
		t.Fatalf("RegisterRunSecret: %v", err)
	}
	if err := store.RegisterGlobalSecret("proxy_tok", globalSecret); err != nil {
		t.Fatalf("RegisterGlobalSecret: %v", err)
	}

	raw := strings.Join([]string{
		"pat=" + ghPAT,
		"anth=" + anthKey,
		"dsn=" + pgDSN,
		"run=" + runSecret,
		"global=" + globalSecret,
	}, "\n")
	writeMust(ctx, t, store, "org/repo", "run-red", "tier0-gate.json", []byte(raw))
	gotWrite := readMust(ctx, t, store, "org/repo", "run-red", "tier0-gate.json")
	assertNoLeakedValues(t, string(gotWrite), ghPAT, anthKey, "S3cr3tPassw0rd99", runSecret, globalSecret)
	assertContainsAll(t, string(gotWrite),
		"[REDACTED:github_pat]",
		"[REDACTED:anthropic_api_key]",
		"[REDACTED:postgres_dsn_password]",
		"[REDACTED:registered_literal]",
	)

	verifyStreamingCrossChunkRedaction(ctx, t, store, ghPAT, runSecret, anthKey)
	verifyPerRunLiteralIsolation(ctx, t, store, runSecret, globalSecret)
}

func verifyStreamingCrossChunkRedaction(
	ctx context.Context,
	t *testing.T,
	store *archive.FSArtifactStore,
	ghPAT, runSecret, anthKey string,
) {
	t.Helper()
	streamPayload := strings.Repeat("safe prefix ", 30) +
		ghPAT + " mid " +
		runSecret + " mid2 " +
		anthKey +
		strings.Repeat(" safe suffix", 30)

	for _, chunkSize := range []int{1, 7, 64, 255} {
		name := fmt.Sprintf("stream-%d.jsonl", chunkSize)
		w, err := store.OpenWriter(ctx, "org/repo", "run-red", name)
		if err != nil {
			t.Fatalf("OpenWriter(%s): %v", name, err)
		}
		for i := 0; i < len(streamPayload); i += chunkSize {
			end := min(i+chunkSize, len(streamPayload))
			if _, writeErr := w.Write([]byte(streamPayload[i:end])); writeErr != nil {
				t.Fatalf("Write chunk: %v", writeErr)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if _, err := w.Write([]byte("after")); err == nil {
			t.Fatal("expected error writing after Close")
		}

		gotStream := string(readMust(ctx, t, store, "org/repo", "run-red", name))
		assertNoLeakedValues(t, gotStream, ghPAT, runSecret, anthKey)
		if strings.Count(gotStream, "[REDACTED:") < 3 {
			t.Fatalf("expected 3 redaction placeholders in chunk=%d output, got %q", chunkSize, gotStream)
		}
	}
}

func verifyPerRunLiteralIsolation(
	ctx context.Context,
	t *testing.T,
	store *archive.FSArtifactStore,
	runSecret, globalSecret string,
) {
	t.Helper()
	writeMust(ctx, t, store, "org/repo", "run-other", "note.txt", []byte("text="+runSecret+" global="+globalSecret))
	otherData := string(readMust(ctx, t, store, "org/repo", "run-other", "note.txt"))
	if strings.Contains(otherData, globalSecret) {
		t.Fatalf("global literal leaked in run-other: %q", otherData)
	}
	if !strings.Contains(otherData, runSecret) {
		t.Fatal("expected run-red literal not to be registered on run-other")
	}

	store.ClearRunSecrets("run-red")
	writeMust(ctx, t, store, "org/repo", "run-red", "after-clear.txt", []byte("text="+runSecret))
	afterClear := string(readMust(ctx, t, store, "org/repo", "run-red", "after-clear.txt"))
	if !strings.Contains(afterClear, runSecret) {
		t.Fatal("expected cleared literal to no longer match")
	}
}

func TestFSArtifactStoreConcurrentAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store, err := archive.NewFSArtifactStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := fmt.Sprintf("run-conc-%d", idx)
			lit := fmt.Sprintf("conc_lit_%d_ephemeral_val_987654", idx)
			if err := store.RegisterRunSecret(runID, "conc", lit); err != nil {
				t.Errorf("RegisterRunSecret: %v", err)
				return
			}
			w, err := store.OpenWriter(ctx, "org/conc", runID, "stream.jsonl")
			if err != nil {
				t.Errorf("OpenWriter: %v", err)
				return
			}
			if _, err := w.Write([]byte("line1 " + lit[:8])); err != nil {
				t.Errorf("Write 1: %v", err)
				return
			}
			if _, err := w.Write([]byte(lit[8:] + "\n")); err != nil {
				t.Errorf("Write 2: %v", err)
				return
			}
			if err := w.Close(); err != nil {
				t.Errorf("Close: %v", err)
				return
			}
			got, err := store.ReadArtifact(ctx, "org/conc", runID, "stream.jsonl")
			if err != nil {
				t.Errorf("ReadArtifact: %v", err)
				return
			}
			if strings.Contains(string(got), lit) {
				t.Errorf("leaked concurrent literal in %s", runID)
			}
		}(i)
	}
	wg.Wait()
}

func writeMust(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, repo, runID, name string, data []byte) {
	t.Helper()
	if err := store.WriteArtifact(ctx, repo, runID, name, data); err != nil {
		t.Fatalf("WriteArtifact(%s/%s/%s): %v", repo, runID, name, err)
	}
}

func readMust(ctx context.Context, t *testing.T, store *archive.FSArtifactStore, repo, runID, name string) []byte {
	t.Helper()
	got, err := store.ReadArtifact(ctx, repo, runID, name)
	if err != nil {
		t.Fatalf("ReadArtifact(%s/%s/%s): %v", repo, runID, name, err)
	}
	return got
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", link, target, err)
	}
}

func assertNoLeakedValues(t *testing.T, content string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(content, v) {
			t.Fatalf("leaked sensitive value of length %d in artifact output", len(v))
		}
	}
}

func assertContainsAll(t *testing.T, content string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(content, w) {
			t.Fatalf("missing %q in output %q", w, content)
		}
	}
}
