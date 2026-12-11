package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// GoBuildEnv describes the isolated Phase-1 Go toolchain environment used to
// populate baseline GOMODCACHE and GOCACHE snapshots.
type GoBuildEnv struct {
	WorkDir    string
	GoModCache string
	GoCache    string
	GoPath     string
	HomeDir    string
	TmpDir     string
	CGOEnabled bool
}

// GoRunner abstracts script-disabled Phase-1 Go module downloads and build cache warming.
type GoRunner interface {
	DownloadModules(ctx context.Context, env GoBuildEnv) error
	WarmBuildCache(ctx context.Context, env GoBuildEnv, packages []string, race bool) error
}

// ExecGoRunner executes host Go toolchain commands directly without shell
// interpolation using a sanitized environment (GOWORK=off, GOTOOLCHAIN=local).
type ExecGoRunner struct {
	GoBinary string
}

// NewExecGoRunner constructs an ExecGoRunner using goBinary (defaults to "go").
func NewExecGoRunner(goBinary string) *ExecGoRunner {
	return &ExecGoRunner{GoBinary: strings.TrimSpace(goBinary)}
}

// DownloadModules runs `go mod download` in env.WorkDir against the trusted lockfiles.
func (r *ExecGoRunner) DownloadModules(ctx context.Context, env GoBuildEnv) error {
	if err := validateGoBuildEnv(env); err != nil {
		return err
	}
	goModPath := filepath.Join(env.WorkDir, "go.mod")
	if _, err := os.Lstat(goModPath); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: go.mod missing in %s", ErrInvalidPath, env.WorkDir)
	}
	return r.runGo(ctx, env, []string{"mod", "download"})
}

// WarmBuildCache warms GOCACHE by building stdlib (with -race when race is true)
// and any requested trusted package patterns in env.WorkDir.
func (r *ExecGoRunner) WarmBuildCache(ctx context.Context, env GoBuildEnv, packages []string, race bool) error {
	if err := validateGoBuildEnv(env); err != nil {
		return err
	}
	if race {
		if err := r.runGo(ctx, env, []string{"build", "-race", "std"}); err != nil {
			return fmt.Errorf("warm -race stdlib cache: %w", err)
		}
	}
	if len(packages) == 0 {
		return nil
	}
	for _, pkg := range packages {
		if err := validatePackagePattern(pkg); err != nil {
			return err
		}
	}
	args := []string{"build"}
	if race {
		args = append(args, "-race")
	}
	args = append(args, packages...)
	if err := r.runGo(ctx, env, args); err != nil {
		return fmt.Errorf("warm package cache: %w", err)
	}
	return nil
}

func (r *ExecGoRunner) runGo(ctx context.Context, env GoBuildEnv, args []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	bin := "go"
	if r != nil && strings.TrimSpace(r.GoBinary) != "" {
		bin = strings.TrimSpace(r.GoBinary)
	}
	if strings.ContainsAny(bin, "\r\n\x00") {
		return fmt.Errorf("%w: invalid go binary path", ErrInvalidPath)
	}

	var cmd *exec.Cmd
	if bin == "go" {
		cmd = exec.CommandContext(ctx, "go")
		cmd.Args = append(cmd.Args, args...)
	} else {
		resolved, err := exec.LookPath(bin)
		if err != nil {
			return fmt.Errorf("resolve go binary %q: %w", bin, err)
		}
		cmd = exec.CommandContext(ctx, "go")
		cmd.Err = nil
		cmd.Path = resolved
		cmd.Args = append([]string{resolved}, args...)
	}

	cmd.Dir = env.WorkDir
	cmd.Env = buildSanitizedGoEnv(env)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		redacted := redactRunnerText(stderrBuf.String())
		if redacted == "" {
			return fmt.Errorf("go %s failed: %w", strings.Join(args, " "), err)
		}
		return fmt.Errorf("go %s failed: %s: %w", strings.Join(args, " "), redacted, err)
	}
	return nil
}

func redactRunnerText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return secretclassifier.New().Redact(trimmed)
}

func validateGoBuildEnv(env GoBuildEnv) error {
	if strings.TrimSpace(env.WorkDir) == "" {
		return fmt.Errorf("%w: build WorkDir is required", ErrInvalidPath)
	}
	if strings.TrimSpace(env.GoModCache) == "" {
		return fmt.Errorf("%w: GoModCache is required", ErrInvalidPath)
	}
	if strings.TrimSpace(env.GoCache) == "" {
		return fmt.Errorf("%w: GoCache is required", ErrInvalidPath)
	}
	return nil
}

func validatePackagePattern(pkg string) error {
	trimmed := strings.TrimSpace(pkg)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\r\n\x00") {
		return fmt.Errorf("%w: invalid package pattern %q", ErrInvalidPath, pkg)
	}
	return nil
}

var allowedGoHostEnvExact = map[string]bool{
	"PATH":          true,
	"CC":            true,
	"CXX":           true,
	"AR":            true,
	"LD":            true,
	"GOPROXY":       true,
	"GOSUMDB":       true,
	"GOPRIVATE":     true,
	"GONOPROXY":     true,
	"GONOSUMDB":     true,
	"SSL_CERT_FILE": true,
	"SSL_CERT_DIR":  true,
	"HTTP_PROXY":    true,
	"HTTPS_PROXY":   true,
	"NO_PROXY":      true,
	"USER":          true,
	"LOGNAME":       true,
	"LANG":          true,
}

var allowedGoHostEnvPrefixes = []string{
	"LC_",
	"PKG_CONFIG_",
	"CGO_",
}

func buildSanitizedGoEnv(env GoBuildEnv) []string {
	out := make([]string, 0, 24)
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if isAllowedGoHostEnv(key) {
			out = append(out, kv)
		}
	}
	cgoVal := "0"
	if env.CGOEnabled {
		cgoVal = "1"
	}
	out = append(out,
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=",
		"CGO_ENABLED="+cgoVal,
		"GOMODCACHE="+env.GoModCache,
		"GOCACHE="+env.GoCache,
	)
	if env.GoPath != "" {
		out = append(out, "GOPATH="+env.GoPath)
	}
	if env.HomeDir != "" {
		out = append(out, "HOME="+env.HomeDir)
	}
	if env.TmpDir != "" {
		out = append(out, "TMPDIR="+env.TmpDir)
	}
	return out
}

func isAllowedGoHostEnv(key string) bool {
	if key == "CGO_ENABLED" {
		return false
	}
	if allowedGoHostEnvExact[key] {
		return true
	}
	for _, p := range allowedGoHostEnvPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}
