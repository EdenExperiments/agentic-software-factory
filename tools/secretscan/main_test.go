package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func TestHardenedGitEnv(t *testing.T) {
	t.Parallel()
	base := []string{
		"PATH=/usr/bin",
		"GIT_CONFIG=/tmp/evil.gitconfig",
		"GIT_CONFIG_NOSYSTEM=0",
		"GIT_CONFIG_GLOBAL=/tmp/evil-global",
		"GIT_CONFIG_PARAMETERS='core.fsmonitor=evil'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/tmp/hooks",
		"GIT_TERMINAL_PROMPT=1",
		"GIT_INDEX_FILE=/tmp/repo/.git/index.lock",
	}

	got := hardenedGitEnv(base)

	for _, forbidden := range []string{
		"GIT_CONFIG=/tmp/evil.gitconfig",
		"GIT_CONFIG_NOSYSTEM=0",
		"GIT_CONFIG_GLOBAL=/tmp/evil-global",
		"GIT_CONFIG_PARAMETERS='core.fsmonitor=evil'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/tmp/hooks",
		"GIT_TERMINAL_PROMPT=1",
	} {
		if slices.Contains(got, forbidden) {
			t.Errorf("hardenedGitEnv leaked forbidden var %q", forbidden)
		}
	}

	for _, want := range []string{
		"PATH=/usr/bin",
		"GIT_INDEX_FILE=/tmp/repo/.git/index.lock",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("hardenedGitEnv missing required var %q (got=%v)", want, got)
		}
	}

	tail := got[len(got)-3:]
	if tail[0] != "GIT_TERMINAL_PROMPT=0" || tail[1] != "GIT_CONFIG_NOSYSTEM=1" || tail[2] != "GIT_CONFIG_GLOBAL=/dev/null" {
		t.Fatalf("expected hardened git vars pinned at tail, got %v", tail)
	}
}

func TestScanPaths_DetectsSyntheticSecretAndPassesCleanFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cleanPath := filepath.Join(dir, "clean.txt")
	dirtyPath := filepath.Join(dir, "dirty.txt")

	if err := os.WriteFile(cleanPath, []byte("hello world\n"), 0o600); err != nil {
		t.Fatalf("write clean file: %v", err)
	}
	syntheticPAT := "ghp_" + strings.Repeat("b", 36)
	if err := os.WriteFile(dirtyPath, []byte("token="+syntheticPAT+"\n"), 0o600); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}

	c := secretclassifier.New()
	n, err := scanPaths(c, []string{cleanPath})
	if err != nil || n != 0 {
		t.Fatalf("clean file: got findings=%d err=%v, want 0, nil", n, err)
	}

	n, err = scanPaths(c, []string{dirtyPath})
	if err != nil || n == 0 {
		t.Fatalf("dirty file: got findings=%d err=%v, want >0, nil", n, err)
	}
}
