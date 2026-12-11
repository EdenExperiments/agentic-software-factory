package agentruntime

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRunWithAskPass_LifecycleAndPermissions(t *testing.T) {
	t.Parallel()

	const credVal = "factory-ephemeral-test-val-123"
	var capturedDir string
	var capturedScript string

	err := RunWithAskPass(t.Context(), credVal, func(env []string) error {
		scriptPath := envSliceToMap(env)["GIT_ASKPASS"]
		if scriptPath == "" {
			t.Fatalf("missing GIT_ASKPASS in env: %v", env)
		}
		capturedScript = scriptPath
		capturedDir = filepath.Dir(scriptPath)
		assertAskPassTempPermsAndContent(t, capturedDir, credVal)

		userOut, runErr := execAskPassScript(t, scriptPath, env, "Username for 'https://github.com':")
		if runErr != nil || strings.TrimSpace(userOut) != "x-access-token" {
			t.Fatalf("username prompt = (%q, %v), want x-access-token", userOut, runErr)
		}
		passOut, runErr := execAskPassScript(t, scriptPath, env, "Password for 'https://github.com':")
		if runErr != nil || strings.TrimSpace(passOut) != credVal {
			t.Fatalf("password prompt mismatch (err=%v)", runErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWithAskPass: %v", err)
	}
	assertPathRemoved(t, capturedDir)
	assertPathRemoved(t, capturedScript)

	assertAskPassCleanupOnError(t, credVal)
}

func assertAskPassTempPermsAndContent(t *testing.T, tmpDir, credVal string) {
	t.Helper()
	dirInfo, statErr := os.Stat(tmpDir)
	if statErr != nil {
		t.Fatalf("stat askpass dir: %v", statErr)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("askpass dir mode = %04o, want 0700", dirInfo.Mode().Perm())
	}
	scriptInfo, statErr := os.Stat(filepath.Join(tmpDir, "askpass.sh"))
	if statErr != nil {
		t.Fatalf("stat askpass script: %v", statErr)
	}
	if scriptInfo.Mode().Perm() != 0o700 {
		t.Fatalf("askpass script mode = %04o, want 0700", scriptInfo.Mode().Perm())
	}
	scriptContent := readFileInDirSafe(t, tmpDir, "askpass.sh")
	if strings.Contains(scriptContent, credVal) {
		t.Fatalf("askpass script must not embed credential on disk")
	}
}

func assertAskPassCleanupOnError(t *testing.T, credVal string) {
	t.Helper()
	boom := errors.New("boom")
	var failDir string
	err := RunWithAskPass(t.Context(), credVal, func(env []string) error {
		failDir = filepath.Dir(envSliceToMap(env)["GIT_ASKPASS"])
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
	assertPathRemoved(t, failDir)
}

func assertPathRemoved(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, stat err = %v", p, err)
	}
}

func TestRunWithAskPass_Validation(t *testing.T) {
	t.Parallel()

	if err := RunWithAskPass(t.Context(), "valid", nil); err == nil {
		t.Fatalf("expected error on nil callback")
	}
	for _, badCred := range []string{"", "   ", "abc\x00def", "abc\ndef", "abc\rdef"} {
		err := RunWithAskPass(t.Context(), badCred, func(_ []string) error { return nil })
		if err == nil {
			t.Errorf("RunWithAskPass(%q) unexpectedly succeeded", badCred)
		}
	}
	if err := RunWithAskPass(t.Context(), " ", func(_ []string) error { return nil }); !errors.Is(err, ErrEmptyCredential) {
		t.Fatalf("expected ErrEmptyCredential, got %v", err)
	}
}

func TestPushWithLeaseAndLsRemoteIdempotency(t *testing.T) {
	t.Parallel()

	remoteDir, seedDir, commits := initTestRemoteWithCommits(t)
	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}
	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   commits[2],
	}); err != nil {
		t.Fatalf("ProvisionWorkspace: %v", err)
	}

	const branch = "factory/task-25a"
	assertRemoteBranchAbsent(t, pristineDir, remoteDir, branch)

	pushed1 := commitTestRepoFile(t, pristineDir, "work.txt", "v1\n", "feat: v1")
	if err := PushWithLease(t.Context(), pristineDir, remoteDir, branch, "", ""); err != nil {
		t.Fatalf("initial PushWithLease: %v", err)
	}
	assertRemoteBranchSHA(t, pristineDir, remoteDir, branch, pushed1)

	// Simulate collaborator moving remote branch ahead to collabSHA.
	runTestGit(t, seedDir, nil, "checkout", "-B", "collab", commits[2])
	collabSHA := commitTestRepoFile(t, seedDir, "collab.txt", "collab\n", "collab edit")
	runTestGit(t, seedDir, nil, "push", "--force", "--", remoteDir, "collab:refs/heads/"+branch)

	runTestGit(t, pristineDir, nil, "checkout", "--detach", commits[2])
	rebasedSHA := commitTestRepoFile(t, pristineDir, "work.txt", "v2\n", "feat: v2")

	if err := PushWithLease(t.Context(), pristineDir, remoteDir, branch, pushed1, ""); !errors.Is(err, ErrPushLeaseMismatch) {
		t.Fatalf("expected ErrPushLeaseMismatch, got %v", err)
	}
	assertRemoteBranchSHA(t, pristineDir, remoteDir, branch, collabSHA)

	if err := PushWithLease(t.Context(), pristineDir, remoteDir, branch, "", ""); !errors.Is(err, ErrPushRejected) {
		t.Fatalf("expected ErrPushRejected, got %v", err)
	}
	if err := PushWithLease(t.Context(), pristineDir, remoteDir, branch, collabSHA, ""); err != nil {
		t.Fatalf("PushWithLease with updated lease: %v", err)
	}
	assertRemoteBranchSHA(t, pristineDir, remoteDir, branch, rebasedSHA)
}

func assertRemoteBranchAbsent(t *testing.T, repoDir, remoteURL, branch string) {
	t.Helper()
	sha, exists, err := LsRemoteBranchSHA(t.Context(), repoDir, remoteURL, branch, "")
	if err != nil || exists || sha != "" {
		t.Fatalf("expected branch %s absent, got (%q, %v, %v)", branch, sha, exists, err)
	}
}

func assertRemoteBranchSHA(t *testing.T, repoDir, remoteURL, branch, wantSHA string) {
	t.Helper()
	gotSHA, exists, err := LsRemoteBranchSHA(t.Context(), repoDir, remoteURL, branch, "")
	if err != nil || !exists || gotSHA != wantSHA {
		t.Fatalf("LsRemoteBranchSHA(%s) = (%q, %v, %v), want %s", branch, gotSHA, exists, err, wantSHA)
	}
}

func TestPushAndLsRemoteOverHTTPWithAskPass_NoCredInConfig(t *testing.T) {
	t.Parallel()

	const httpBackend = "/usr/lib/git-core/git-http-backend"
	if _, err := os.Stat(httpBackend); err != nil {
		t.Skip("git-http-backend not present")
	}

	remoteParent, baseSHA := setupHTTPTestRemote(t)
	const expectedAuthVal = "ephemeral-http-install-val-9876"
	srv := newAuthenticatedGitHTTPServer(t, remoteParent, expectedAuthVal)
	defer srv.Close()

	remoteURL := srv.URL + "/repo.git"
	gotSHA, exists, err := LsRemoteBranchSHA(t.Context(), "", remoteURL, "main", expectedAuthVal)
	if err != nil || !exists || gotSHA != baseSHA {
		t.Fatalf("HTTP LsRemoteBranchSHA = (%q, %v, %v), want %s", gotSHA, exists, err, baseSHA)
	}

	pristineDir := provisionHTTPTestPristine(t, remoteURL, baseSHA, expectedAuthVal)
	pushedSHA := commitTestRepoFile(t, pristineDir, "http.txt", "via askpass\n", "feat: http push")
	if err := PushWithLease(t.Context(), pristineDir, remoteURL, "factory/http-test", "", expectedAuthVal); err != nil {
		t.Fatalf("HTTP PushWithLease: %v", err)
	}

	cfgContent := readFileInDirSafe(t, filepath.Join(pristineDir, ".git"), "config")
	if strings.Contains(cfgContent, expectedAuthVal) {
		t.Fatalf("credential leaked into .git/config")
	}

	remoteSHA, exists, err := LsRemoteBranchSHA(t.Context(), pristineDir, remoteURL, "factory/http-test", expectedAuthVal)
	if err != nil || !exists || remoteSHA != pushedSHA {
		t.Fatalf("HTTP LsRemoteBranchSHA after push = (%q, %v, %v), want %s", remoteSHA, exists, err, pushedSHA)
	}

	const rejectedInput = "wrong-http-input-leakcheck-999"
	_, _, badErr := LsRemoteBranchSHA(t.Context(), pristineDir, remoteURL, "main", rejectedInput)
	if badErr == nil || strings.Contains(badErr.Error(), rejectedInput) {
		t.Fatalf("expected redacted 401 error without input leak, got %v", badErr)
	}
}

func setupHTTPTestRemote(t *testing.T) (string, string) {
	t.Helper()
	remoteParent := t.TempDir()
	remoteDir := filepath.Join(remoteParent, "repo.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runTestGit(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")
	runTestGit(t, remoteDir, nil, "config", "--local", "http.receivepack", "true")

	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runTestGit(t, seedDir, nil, "init", "--initial-branch=main")
	baseSHA := commitTestRepoFile(t, seedDir, "README.md", "hello\n", "init")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")
	return remoteParent, baseSHA
}

func provisionHTTPTestPristine(t *testing.T, remoteURL, baseSHA, authVal string) string {
	t.Helper()
	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := RunWithAskPass(t.Context(), authVal, func(env []string) error {
		return EnsureBareMirror(t.Context(), mirrorDir, remoteURL, env)
	}); err != nil {
		t.Fatalf("EnsureBareMirror over HTTP askpass: %v", err)
	}
	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace: %v", err)
	}
	return pristineDir
}

func newAuthenticatedGitHTTPServer(t *testing.T, projectRoot, expectedAuthVal string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || !constTimeEqual(user, "x-access-token") || !constTimeEqual(pass, expectedAuthVal) {
			w.Header().Set("WWW-Authenticate", `Basic realm="factory-test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		serveGitHTTPBackend(w, r, projectRoot)
	}))
}

func constTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) > 0
}

func serveGitHTTPBackend(w http.ResponseWriter, r *http.Request, projectRoot string) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cmd := exec.CommandContext(r.Context(), "/usr/lib/git-core/git-http-backend")
	cmd.Env = []string{
		"GIT_PROJECT_ROOT=" + projectRoot,
		"GIT_HTTP_EXPORT_ALL=1",
		"REMOTE_USER=factory-bot",
		"REQUEST_METHOD=" + r.Method,
		"PATH_INFO=" + r.URL.Path,
		"QUERY_STRING=" + r.URL.RawQuery,
		"CONTENT_TYPE=" + r.Header.Get("Content-Type"),
		"CONTENT_LENGTH=" + strconv.Itoa(len(bodyBytes)),
	}
	cmd.Stdin = bytes.NewReader(bodyBytes)
	out, err := cmd.Output()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeCGIResponse(w, out)
}

func writeCGIResponse(w http.ResponseWriter, raw []byte) {
	br := bufio.NewReader(bytes.NewReader(raw))
	hdrs, err := textproto.NewReader(br).ReadMIMEHeader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	statusCode := http.StatusOK
	for k, vals := range hdrs {
		if strings.EqualFold(k, "Status") && len(vals) > 0 {
			if code, parseErr := strconv.Atoi(strings.Fields(vals[0])[0]); parseErr == nil {
				statusCode = code
			}
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(statusCode)
	_, _ = io.Copy(w, br)
}

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func execAskPassScript(t *testing.T, scriptPath string, env []string, prompt string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh")
	cmd.Args = append(cmd.Args, scriptPath, prompt)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}
