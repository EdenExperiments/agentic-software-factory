package agentruntime

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runTestGit(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(
		t.Context(),
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = HardenedGitEnv(env...)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %q failed: %v\nstdout:\n%s\nstderr:\n%s",
			args, dir, err, stdoutBuf.String(), stderrBuf.String())
	}
	return stdoutBuf.String()
}

func runTestGitWithStdin(t *testing.T, dir, stdin string, env []string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(
		t.Context(),
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = HardenedGitEnv(env...)
	cmd.Stdin = strings.NewReader(stdin)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %q failed: %v\nstdout:\n%s\nstderr:\n%s",
			args, dir, err, stdoutBuf.String(), stderrBuf.String())
	}
	return stdoutBuf.String()
}

func testAuthorEnv() []string {
	const ts = "2026-01-01T00:00:00Z"
	return []string{
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test-author@example.com",
		"GIT_AUTHOR_DATE=" + ts,
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test-author@example.com",
		"GIT_COMMITTER_DATE=" + ts,
	}
}

func writeTestRepoFile(t *testing.T, dir, relPath, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func commitTestRepoFile(t *testing.T, workDir, relPath, content, msg string) string {
	t.Helper()
	writeTestRepoFile(t, workDir, relPath, content)
	runTestGit(t, workDir, nil, "add", "--", relPath)
	runTestGit(t, workDir, testAuthorEnv(), "commit", "--no-verify", "-m", msg)
	return strings.TrimSpace(runTestGit(t, workDir, nil, "rev-parse", "HEAD"))
}

func commitTestRepoSymlink(t *testing.T, workDir, linkPath, target, msg string) {
	t.Helper()
	oid := strings.TrimSpace(runTestGitWithStdin(t, workDir, target, nil, "hash-object", "-w", "--stdin"))
	runTestGit(t, workDir, nil, "update-index", "--add", "--cacheinfo", "120000,"+oid+","+linkPath)
	runTestGit(t, workDir, testAuthorEnv(), "commit", "--no-verify", "-m", msg)
}

func commitTestRepoSubmodule(t *testing.T, workDir, subPath, gitlinkSHA, msg string) {
	t.Helper()
	runTestGit(t, workDir, nil, "update-index", "--add", "--cacheinfo", "160000,"+gitlinkSHA+","+subPath)
	runTestGit(t, workDir, testAuthorEnv(), "commit", "--no-verify", "-m", msg)
}

func initTestRemoteWithCommits(t *testing.T) (string, string, []string) {
	t.Helper()

	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runTestGit(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")

	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runTestGit(t, seedDir, nil, "init", "--initial-branch=main")

	c1 := commitTestRepoFile(t, seedDir, "go.mod", "module example.com/testrepo\n\ngo 1.27\n", "chore: init go.mod")
	c2 := commitTestRepoFile(t, seedDir, "calc.go", "package testrepo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n", "feat: add calc")
	c3 := commitTestRepoFile(t, seedDir, "calc_test.go", "package testrepo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"bad sum\")\n\t}\n}\n", "test: add calc test")

	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")
	return remoteDir, seedDir, []string{c1, c2, c3}
}

func readFileInDirSafe(t *testing.T, dir, rel string) string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s under %s: %v", rel, dir, err)
	}
	return string(data)
}
