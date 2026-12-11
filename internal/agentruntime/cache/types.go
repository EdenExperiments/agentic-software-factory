// Package cache implements trust-partitioned Go dependency (GOMODCACHE) and
// build (GOCACHE) baseline cache management, ephemeral per-run GOCACHE seeding,
// sandbox-safe permission normalization, and lease-aware volume pruning.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// ContainerGOMODCachePath is the standard sandbox mountpoint for :ro GOMODCACHE.
	ContainerGOMODCachePath = "/go/pkg/mod"
	// ContainerGOCachePath is the standard sandbox mountpoint for ephemeral GOCACHE.
	ContainerGOCachePath = "/tmp/gocache"

	metaFileName   = ".cache_meta.json"
	stagingDirName = ".staging"
	snapshotsDir   = "snapshots"
	gomodDirName   = "gomodcache"
	gocacheDirName = "gocache"

	defaultPopulateTimeout = 10 * time.Minute
)

var (
	// ErrUntrustedBaselineMutation is returned when an untrusted (Path A, PR-fork,
	// Phase-2, or unknown) execution context attempts to populate or mutate the shared
	// baseline cache.
	ErrUntrustedBaselineMutation = errors.New("untrusted operation cannot populate or mutate shared baseline cache")

	// ErrBaselineNotFound is returned when no baseline cache volume exists for a key.
	ErrBaselineNotFound = errors.New("baseline cache volume not found")

	// ErrInvalidCacheKey is returned when a CacheKey toolchain or repo identifier is invalid.
	ErrInvalidCacheKey = errors.New("invalid cache key")

	// ErrInvalidPath is returned when a caller supplies an unsafe or malformed filesystem path.
	ErrInvalidPath = errors.New("invalid cache filesystem path")

	// ErrUnsafeSymlink is returned when a symlink is encountered inside a cache tree or root.
	ErrUnsafeSymlink = errors.New("unsafe symlink in cache tree")

	// ErrVolumeInUse is returned when a destructive operation encounters active lease pins.
	ErrVolumeInUse = errors.New("cache volume has active leases")
)

// ExecutionTrust identifies the trust boundary of an operation interacting with caches.
// The zero value ("") is untrusted and fails closed on baseline mutation.
type ExecutionTrust string

const (
	// TrustTrustedDefaultBranch designates a Phase-1 host execution sourced strictly
	// from a trusted repository default branch (or host-verified Dependabot target fetch).
	// Only this trust boundary may populate or mutate shared baseline cache volumes.
	TrustTrustedDefaultBranch ExecutionTrust = "trusted_default_branch"

	// TrustPathBFactory designates a Phase-2 factory run (Writer, Tier-0, or Reviewer).
	// Permitted to mount :ro baseline caches and seed ephemeral GOCACHE, never mutate baseline.
	TrustPathBFactory ExecutionTrust = "path_b_factory"

	// TrustUntrustedPathA designates an external / Path A PR review operation.
	// Permitted to mount :ro baseline caches and seed ephemeral GOCACHE, never mutate baseline.
	TrustUntrustedPathA ExecutionTrust = "untrusted_path_a"

	// TrustPRFork designates a PR-fork or untrusted head-branch operation.
	// Never permitted to populate or mutate shared baseline cache volumes.
	TrustPRFork ExecutionTrust = "pr_fork"
)

// IsValid reports whether t is a recognized ExecutionTrust value.
func (t ExecutionTrust) IsValid() bool {
	switch t {
	case TrustTrustedDefaultBranch, TrustPathBFactory, TrustUntrustedPathA, TrustPRFork:
		return true
	default:
		return false
	}
}

// ValidateBaselineMutationTrust enforces fail-closed Phase-1 trust validation before
// any shared baseline cache volume can be populated or mutated.
func ValidateBaselineMutationTrust(trust ExecutionTrust, isPathA, isPRFork bool) error {
	if isPathA {
		return newTerminalPolicyError(
			"cache_untrusted_path_a_baseline_mutation",
			"untrusted Path A operation rejected from baseline cache mutation",
			ErrUntrustedBaselineMutation,
		)
	}
	if isPRFork {
		return newTerminalPolicyError(
			"cache_pr_fork_baseline_mutation",
			"PR-fork operation rejected from baseline cache mutation",
			ErrUntrustedBaselineMutation,
		)
	}
	switch trust {
	case TrustTrustedDefaultBranch:
		return nil
	case TrustPathBFactory, TrustUntrustedPathA, TrustPRFork:
		return newTerminalPolicyError(
			"cache_untrusted_baseline_mutation",
			fmt.Sprintf("trust level %q is not allowed to populate or mutate shared baseline cache", trust),
			ErrUntrustedBaselineMutation,
		)
	default:
		return newTerminalPolicyError(
			"cache_unknown_trust_baseline_mutation",
			fmt.Sprintf("unrecognized trust level %q rejected (fail closed)", trust),
			ErrUntrustedBaselineMutation,
		)
	}
}

func newTerminalPolicyError(code, msg string, cause error) error {
	return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, code, msg, cause)
}

// CacheKey uniquely identifies a shared trusted baseline cache volume by Go toolchain
// version/target and repository name.
type CacheKey struct {
	Toolchain string `json:"toolchain"`
	Repo      string `json:"repo"`
}

// Validate checks that Toolchain and Repo are well-formed and traversal-safe.
func (k CacheKey) Validate() error {
	tc := strings.TrimSpace(k.Toolchain)
	if tc == "" || len(tc) > 64 || !isSafeTokenSegment(tc) {
		return fmt.Errorf("%w: invalid toolchain %q", ErrInvalidCacheKey, k.Toolchain)
	}
	repo := strings.TrimSpace(k.Repo)
	if err := validateRepoKey(repo); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidCacheKey, err)
	}
	return nil
}

// String returns the canonical "<toolchain>/<repo>" representation.
func (k CacheKey) String() string {
	return strings.TrimSpace(k.Toolchain) + "/" + strings.TrimSpace(k.Repo)
}

// VolumeID returns a deterministic, filesystem-safe volume directory name derived
// from the normalized Toolchain and Repo plus a SHA-256 collision guard suffix.
func (k CacheKey) VolumeID() (string, error) {
	if err := k.Validate(); err != nil {
		return "", err
	}
	tc := strings.TrimSpace(k.Toolchain)
	repo := strings.TrimSpace(k.Repo)
	sum := sha256.Sum256([]byte(tc + "\x00" + repo))
	suffix := hex.EncodeToString(sum[:6])
	slug := sanitizeSlug(tc) + "--" + sanitizeSlug(repo)
	if len(slug) > 96 {
		slug = slug[:96]
	}
	return slug + "-" + suffix, nil
}

func validateRepoKey(repo string) error {
	if repo == "" || len(repo) > 200 {
		return errors.New("repo is required")
	}
	if strings.ContainsAny(repo, "\x00\\") {
		return errors.New("repo contains invalid characters")
	}
	if strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") || strings.Contains(repo, "//") {
		return fmt.Errorf("repo %q has invalid slashes", repo)
	}
	for _, seg := range strings.Split(repo, "/") {
		if !isSafeTokenSegment(seg) {
			return fmt.Errorf("repo %q contains invalid segment %q", repo, seg)
		}
	}
	return nil
}

func isSafeTokenSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.HasPrefix(s, ".") || strings.HasPrefix(s, "-") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isSafeTokenByte(s[i]) {
			return false
		}
	}
	return true
}

func isSafeTokenByte(c byte) bool {
	if c >= 'a' && c <= 'z' {
		return true
	}
	if c >= 'A' && c <= 'Z' {
		return true
	}
	if c >= '0' && c <= '9' {
		return true
	}
	return c == '.' || c == '_' || c == '-'
}

func sanitizeSlug(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// MountSpec describes a host-to-container bind mount for Go caches.
type MountSpec struct {
	Source   string
	Target   string
	ReadOnly bool
}

// DockerBindArg formats the mount as "<source>:<target>:ro" or "<source>:<target>:rw"
// after verifying neither path contains delimiters or control characters.
func (m MountSpec) DockerBindArg() (string, error) {
	if err := validateMountPath(m.Source, "source"); err != nil {
		return "", err
	}
	if err := validateMountPath(m.Target, "target"); err != nil {
		return "", err
	}
	if !filepath.IsAbs(m.Target) {
		return "", fmt.Errorf("%w: container mount target %q must be absolute", ErrInvalidPath, m.Target)
	}
	mode := "rw"
	if m.ReadOnly {
		mode = "ro"
	}
	return m.Source + ":" + m.Target + ":" + mode, nil
}

func validateMountPath(p, label string) error {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || strings.ContainsAny(trimmed, ":\r\n\x00") {
		return fmt.Errorf("%w: invalid mount %s path %q", ErrInvalidPath, label, p)
	}
	return nil
}

// BaselineMounts returns strictly :ro container mount specifications for a volume's
// shared GOMODCACHE and baseline GOCACHE snapshot.
type BaselineMounts struct {
	GoModCache MountSpec
	GoCache    MountSpec
}

// RunCacheMounts holds per-run container mount specs and Go environment variables
// combining a :ro GOMODCACHE mount with a seeded writable ephemeral GOCACHE mount.
type RunCacheMounts struct {
	GoModCache       MountSpec
	EphemeralGoCache MountSpec
	Env              []string
}

// PopulateBaselineRequest configures a trusted Phase-1 baseline cache warm/population.
type PopulateBaselineRequest struct {
	Key             CacheKey
	Trust           ExecutionTrust
	IsPathA         bool
	IsPRFork        bool
	SourceDir       string
	BaseSHA         string
	WarmPackages    []string
	SkipStdlibRace  bool
	SkipModDownload bool
	Timeout         time.Duration
}

// BaselineSnapshot summarizes a persisted baseline cache volume and current snapshot.
type BaselineSnapshot struct {
	Key           CacheKey
	VolumeID      string
	VolumeDir     string
	SnapshotID    string
	GoModCacheDir string
	GoCacheDir    string
	BaseSHA       string
	CreatedAt     time.Time
	LastUsedAt    time.Time
	ActiveLeases  int
}

// SeedResult reports details of an ephemeral per-run GOCACHE copy.
type SeedResult struct {
	Key         CacheKey
	VolumeID    string
	SnapshotID  string
	DestDir     string
	FilesCopied int
	BytesCopied int64
}

// ManagerConfig configures a GoCacheManager instance.
type ManagerConfig struct {
	RootDir  string
	GoBinary string
	Runner   GoRunner
	Clock    func() time.Time
}

type volumeMetaDisk struct {
	Key        CacheKey  `json:"key"`
	VolumeID   string    `json:"volume_id"`
	SnapshotID string    `json:"snapshot_id"`
	BaseSHA    string    `json:"base_sha,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}
