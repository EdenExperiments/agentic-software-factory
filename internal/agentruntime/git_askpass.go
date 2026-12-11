package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrEmptyCredential indicates an empty authentication credential passed to askpass.
	ErrEmptyCredential = errors.New("askpass credential must not be empty")
	// ErrPushRejected indicates a remote rejected a git push (e.g. non-fast-forward).
	ErrPushRejected = errors.New("git push rejected by remote")
	// ErrPushLeaseMismatch indicates --force-with-lease failed because remote ref moved.
	ErrPushLeaseMismatch = errors.New("git push force-with-lease mismatch")
)

func buildAskPassScript() string {
	return strings.Join([]string{
		"#!/bin/sh",
		`case "${1:-}" in`,
		"  *Username*|*username*)",
		`    printf '%s\n' "${FACTORY_GIT_USERNAME:-x-access-token}"`,
		"    ;;",
		"  *)",
		`    printf '%s\n' "${FACTORY_GIT_TOKEN:-}"`,
		"    ;;",
		"esac",
		"",
	}, "\n")
}

// RunWithAskPass creates a private 0700 temp directory containing an ephemeral
// 0700 GIT_ASKPASS script that reads credentials solely from FACTORY_GIT_TOKEN
// in process env (never process argv or .git/config), runs fn with the env slice,
// and deletes the temp directory unconditionally on return.
func RunWithAskPass(ctx context.Context, cred string, fn func(env []string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("askpass callback must not be nil")
	}
	if strings.TrimSpace(cred) == "" {
		return ErrEmptyCredential
	}
	if strings.ContainsRune(cred, '\x00') || strings.ContainsAny(cred, "\r\n") {
		return errors.New("askpass credential contains invalid control characters")
	}

	tmpDir, err := os.MkdirTemp("", "factory-askpass-*")
	if err != nil {
		return fmt.Errorf("create askpass temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	scriptPath, err := createAskPassScript(tmpDir)
	if err != nil {
		return err
	}

	env := []string{
		"GIT_ASKPASS=" + scriptPath,
		"GIT_TERMINAL_PROMPT=0",
		"FACTORY_GIT_USERNAME=x-access-token",
		"FACTORY_GIT_TOKEN=" + cred,
	}
	return fn(env)
}

func createAskPassScript(tmpDir string) (string, error) {
	dirInfo, err := os.Stat(tmpDir)
	if err != nil {
		return "", fmt.Errorf("stat askpass temp dir: %w", err)
	}
	if dirInfo.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("askpass temp dir permissions %04o expose group/other bits", dirInfo.Mode().Perm())
	}

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		return "", fmt.Errorf("open askpass root: %w", err)
	}
	defer func() { _ = root.Close() }()

	scriptFile, err := root.OpenFile("askpass.sh", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create askpass script: %w", err)
	}
	if _, err := scriptFile.WriteString(buildAskPassScript()); err != nil {
		_ = scriptFile.Close()
		return "", fmt.Errorf("write askpass script: %w", err)
	}
	if err := scriptFile.Chmod(0o600 | os.FileMode(0o100)); err != nil {
		_ = scriptFile.Close()
		return "", fmt.Errorf("chmod askpass script: %w", err)
	}
	if err := scriptFile.Close(); err != nil {
		return "", fmt.Errorf("close askpass script: %w", err)
	}
	return filepath.Join(tmpDir, "askpass.sh"), nil
}

// PushWithLease pushes HEAD from repoDir to refs/heads/<branch> on remoteURL.
// When expectedRemoteSHA is non-empty, it passes
// --force-with-lease=refs/heads/<branch>:<expectedRemoteSHA>.
func PushWithLease(
	ctx context.Context,
	repoDir, remoteURL, branch, expectedRemoteSHA, cred string,
) error {
	cleanRepo, err := cleanRequiredDirPath(repoDir, "repo directory")
	if err != nil {
		return err
	}
	if err := validateRemoteURL(remoteURL); err != nil {
		return err
	}
	cleanBranch, err := normalizeBranchName(branch)
	if err != nil {
		return err
	}
	expectedSHA := strings.TrimSpace(expectedRemoteSHA)
	if expectedSHA != "" {
		if err := validateGitSHA(expectedSHA); err != nil {
			return fmt.Errorf("invalid expectedRemoteSHA: %w", err)
		}
	}

	fullRef := "refs/heads/" + cleanBranch
	args := []string{"push"}
	if expectedSHA != "" {
		args = append(args, fmt.Sprintf("--force-with-lease=%s:%s", fullRef, expectedSHA))
	}
	args = append(args, "--", remoteURL, "HEAD:"+fullRef)

	execPush := func(askpassEnv []string) error {
		_, stderrBytes, runErr := runHardenedGit(ctx, gitExecOpts{
			Dir:          cleanRepo,
			Env:          askpassEnv,
			ExtraConfigs: []string{"-c", "credential.helper="},
			Args:         args,
			RedactValues: []string{cred},
		})
		if runErr != nil {
			return classifyPushError(stderrBytes, runErr)
		}
		return nil
	}

	if strings.TrimSpace(cred) != "" {
		return RunWithAskPass(ctx, cred, execPush)
	}
	return execPush(nil)
}

func classifyPushError(stderrBytes []byte, err error) error {
	lower := strings.ToLower(string(stderrBytes))
	if strings.Contains(lower, "stale info") || strings.Contains(lower, "cannot lock ref") {
		return fmt.Errorf("%w: %w", ErrPushLeaseMismatch, err)
	}
	if strings.Contains(lower, "non-fast-forward") ||
		strings.Contains(lower, "failed to push some refs") ||
		strings.Contains(lower, "[rejected]") {
		return fmt.Errorf("%w: %w", ErrPushRejected, err)
	}
	return err
}

// LsRemoteBranchSHA queries remoteURL for refs/heads/<branch> via git ls-remote
// (using ephemeral GIT_ASKPASS when cred is non-empty) so the host can verify
// remote_sha == pending_push_sha after a SIGKILL on non-fast-forward recovery.
func LsRemoteBranchSHA(
	ctx context.Context,
	repoDir, remoteURL, branch, cred string,
) (string, bool, error) {
	if err := validateRemoteURL(remoteURL); err != nil {
		return "", false, err
	}
	cleanBranch, err := normalizeBranchName(branch)
	if err != nil {
		return "", false, err
	}

	var dir string
	if strings.TrimSpace(repoDir) != "" {
		dir, err = cleanRequiredDirPath(repoDir, "repo directory")
		if err != nil {
			return "", false, err
		}
	}

	targetRef := "refs/heads/" + cleanBranch
	var outBytes []byte
	execLsRemote := func(askpassEnv []string) error {
		stdoutBytes, _, runErr := runHardenedGit(ctx, gitExecOpts{
			Dir:          dir,
			Env:          askpassEnv,
			ExtraConfigs: []string{"-c", "credential.helper="},
			Args:         []string{"ls-remote", "--heads", "--", remoteURL, targetRef},
			RedactValues: []string{cred},
		})
		if runErr != nil {
			return runErr
		}
		outBytes = stdoutBytes
		return nil
	}

	if strings.TrimSpace(cred) != "" {
		if err := RunWithAskPass(ctx, cred, execLsRemote); err != nil {
			return "", false, err
		}
	} else if err := execLsRemote(nil); err != nil {
		return "", false, err
	}

	return parseLsRemoteRefSHA(string(outBytes), targetRef)
}

func parseLsRemoteRefSHA(output, targetRef string) (string, bool, error) {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		if fields[1] == targetRef {
			if err := validateGitSHA(fields[0]); err != nil {
				return "", false, fmt.Errorf("invalid remote sha %q: %w", fields[0], err)
			}
			return fields[0], true, nil
		}
	}
	return "", false, nil
}

func normalizeBranchName(branch string) (string, error) {
	trimmed := strings.TrimSpace(branch)
	trimmed = strings.TrimPrefix(trimmed, "refs/heads/")
	if err := validateGitRef(trimmed); err != nil {
		return "", fmt.Errorf("invalid branch name: %w", err)
	}
	return trimmed, nil
}
