package cache

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheKeyValidationAndVolumeID(t *testing.T) {
	t.Parallel()

	validA := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments/agentic-software-factory"}
	validB := CacheKey{Toolchain: "go1.27.5", Repo: "EdenExperiments-agentic/software-factory"}

	idA, err := validA.VolumeID()
	if err != nil {
		t.Fatalf("validA.VolumeID() error = %v", err)
	}
	idB, err := validB.VolumeID()
	if err != nil {
		t.Fatalf("validB.VolumeID() error = %v", err)
	}
	if idA == idB {
		t.Fatalf("expected collision-free volume IDs, both got %q", idA)
	}

	invalid := []CacheKey{
		{Toolchain: "", Repo: "org/repo"},
		{Toolchain: "../go", Repo: "org/repo"},
		{Toolchain: "go1.27.5", Repo: ""},
		{Toolchain: "go1.27.5", Repo: "../escape"},
		{Toolchain: "go1.27.5", Repo: "/abs/repo"},
		{Toolchain: "go1.27.5", Repo: "org//repo"},
		{Toolchain: "go1.27.5", Repo: "org\\repo"},
		{Toolchain: "go1.27.5", Repo: "org/.."},
		{Toolchain: "go1.27.5", Repo: "org/.hidden"},
		{Toolchain: "-bad", Repo: "org/repo"},
	}
	for _, tc := range invalid {
		if _, err := tc.VolumeID(); !errors.Is(err, ErrInvalidCacheKey) {
			t.Errorf("CacheKey(%+v).VolumeID() error = %v, want ErrInvalidCacheKey", tc, err)
		}
	}
}

func TestMountSpecDockerBindArg(t *testing.T) {
	t.Parallel()

	roSpec := MountSpec{
		Source:   "/var/lib/factoryd/caches/vol/gomodcache",
		Target:   ContainerGOMODCachePath,
		ReadOnly: true,
	}
	gotRO, err := roSpec.DockerBindArg()
	if err != nil {
		t.Fatalf("DockerBindArg() error = %v", err)
	}
	if gotRO != "/var/lib/factoryd/caches/vol/gomodcache:/go/pkg/mod:ro" {
		t.Fatalf("DockerBindArg() = %q", gotRO)
	}

	rwSpec := MountSpec{
		Source:   "/tmp/run-1/gocache",
		Target:   ContainerGOCachePath,
		ReadOnly: false,
	}
	gotRW, err := rwSpec.DockerBindArg()
	if err != nil {
		t.Fatalf("DockerBindArg() error = %v", err)
	}
	if gotRW != "/tmp/run-1/gocache:/tmp/gocache:rw" {
		t.Fatalf("DockerBindArg() = %q", gotRW)
	}

	bad := []MountSpec{
		{Source: "", Target: "/go/pkg/mod", ReadOnly: true},
		{Source: "/tmp/a:b", Target: "/go/pkg/mod", ReadOnly: true},
		{Source: "/tmp/a", Target: "relative/path", ReadOnly: true},
		{Source: "/tmp/a\nb", Target: "/go/pkg/mod", ReadOnly: true},
	}
	for _, tc := range bad {
		if _, err := tc.DockerBindArg(); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("DockerBindArg(%+v) error = %v, want ErrInvalidPath", tc, err)
		}
	}
}

func TestSanitizedGoEnvStripsSecretsAndForcesIsolation(t *testing.T) {
	// Constructed dynamically so secretscan never flags static secret patterns.
	fakeKey := "sk-ant-" + strings.Repeat("x", 24)
	t.Setenv("ANTHROPIC_API_KEY", fakeKey)
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("CGO_ENABLED", "0")

	env := buildSanitizedGoEnv(GoBuildEnv{
		WorkDir:    "/tmp/work",
		GoModCache: "/tmp/gomod",
		GoCache:    "/tmp/gocache",
		GoPath:     "/tmp/gopath",
		HomeDir:    "/tmp/home",
		TmpDir:     "/tmp/tmp",
		CGOEnabled: true,
	})

	joined := strings.Join(env, "\n")
	if strings.Contains(joined, fakeKey) || strings.Contains(joined, "ANTHROPIC_API_KEY") {
		t.Fatalf("expected sensitive env var stripped, got %q", joined)
	}
	for _, want := range []string{
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=",
		"CGO_ENABLED=1",
		"GOMODCACHE=/tmp/gomod",
		"GOCACHE=/tmp/gocache",
		"GOPATH=/tmp/gopath",
		"HOME=/tmp/home",
		"TMPDIR=/tmp/tmp",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in sanitized go env", want)
		}
	}
}

func TestExecGoRunnerRealTinyModuleAndExplicitBinary(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("lookpath go: %v", err)
	}
	runner := NewExecGoRunner(goPath)

	workDir := t.TempDir()
	writeWithMode(t, filepath.Join(workDir, "go.mod"), []byte("module example.com/tinycache\n\ngo 1.27.5\n"), 0o600)
	writeWithMode(t, filepath.Join(workDir, "tiny.go"), []byte("package tinycache\n\nfunc Value() int { return 42 }\n"), 0o600)

	env := GoBuildEnv{
		WorkDir:    workDir,
		GoModCache: filepath.Join(t.TempDir(), "gomod"),
		GoCache:    filepath.Join(t.TempDir(), "gocache"),
		GoPath:     filepath.Join(t.TempDir(), "gopath"),
		HomeDir:    filepath.Join(t.TempDir(), "home"),
		TmpDir:     filepath.Join(t.TempDir(), "tmp"),
		CGOEnabled: true,
	}
	for _, d := range []string{env.GoModCache, env.GoCache, env.GoPath, env.HomeDir, env.TmpDir} {
		mustMkdir(t, d)
	}

	if err := runner.DownloadModules(ctx, env); err != nil {
		t.Fatalf("DownloadModules() error = %v", err)
	}
	if err := runner.WarmBuildCache(ctx, env, []string{"./..."}, false); err != nil {
		t.Fatalf("WarmBuildCache() error = %v", err)
	}

	entries, err := os.ReadDir(env.GoCache)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected non-empty GOCACHE populated by real go build, len=%d err=%v", len(entries), err)
	}

	// Verify stderr secret redaction and validation failures.
	syntheticVal := "sk-ant-" + strings.Repeat("b", 26)
	redacted := redactRunnerText("error fetching with key " + syntheticVal)
	if strings.Contains(redacted, syntheticVal) || !strings.Contains(redacted, "[REDACTED:") {
		t.Fatalf("expected redacted marker, got %q", redacted)
	}
	if err := runner.WarmBuildCache(ctx, env, []string{"-flag"}, false); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected invalid package pattern error, got %v", err)
	}
	if err := runner.DownloadModules(ctx, GoBuildEnv{WorkDir: t.TempDir(), GoModCache: env.GoModCache, GoCache: env.GoCache}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected missing go.mod error, got %v", err)
	}
}
