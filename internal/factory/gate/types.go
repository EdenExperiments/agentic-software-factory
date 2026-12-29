// Package gate implements the ordered, short-circuiting, --network=none :ro
// Tier-0 static/policy gate (Task 2.7c) and Tier-0.5 verification gate (Task 2.7d).
package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// BaseConfigContainerDir is the read-only mount root inside Tier-0 containers
// where base-SHA linter configurations are materialized.
const BaseConfigContainerDir = "/run/factory-base-configs"

// GateVerdict classifies the deterministic outcome of running the Tier-0/0.5 gate.
type GateVerdict string

const (
	VerdictPassed            GateVerdict = "passed"
	VerdictDeterministicGate GateVerdict = "deterministic_gate"
	VerdictTerminalPolicy    GateVerdict = "terminal_policy"
)

// IsPassed reports whether the verdict allows proceeding to review or push.
func (v GateVerdict) IsPassed() bool {
	return v == VerdictPassed
}

// ErrorClass maps GateVerdict onto the canonical 3-class workflow error taxonomy.
func (v GateVerdict) ErrorClass() workflow.ErrorClass {
	switch v {
	case VerdictPassed:
		return ""
	case VerdictDeterministicGate:
		return workflow.ErrorClassDeterministicGate
	case VerdictTerminalPolicy:
		return workflow.ErrorClassTerminalPolicy
	default:
		return workflow.ErrorClassTerminalPolicy
	}
}

// StepStatus records the execution state of an individual gate step.
type StepStatus string

const (
	StepPassed  StepStatus = "passed"
	StepFailed  StepStatus = "failed"
	StepSkipped StepStatus = "skipped"
)

// StepOutcome captures the result and timing of a single ordered gate step.
type StepOutcome struct {
	Step     int           `json:"step"`
	Name     string        `json:"name"`
	Status   StepStatus    `json:"status"`
	Verdict  GateVerdict   `json:"verdict,omitempty"`
	Code     string        `json:"code,omitempty"`
	Message  string        `json:"message,omitempty"`
	Duration time.Duration `json:"duration"`
}

// ClaimOverlap describes an intersection between a changed file and another
// active task claim's owning_paths lock.
type ClaimOverlap struct {
	TaskID  string `json:"task_id"`
	File    string `json:"file"`
	Pattern string `json:"pattern"`
}

// OwningPathsResult captures hybrid owning_paths enforcement details from Step 1.
type OwningPathsResult struct {
	Enforcement              string         `json:"enforcement"`
	InScopeFiles             []string       `json:"in_scope_files,omitempty"`
	UnlockedOutOfScopeFiles  []string       `json:"unlocked_out_of_scope_files,omitempty"`
	ActiveClaimOverlaps      []ClaimOverlap `json:"active_claim_overlaps,omitempty"`
	EscalateArchitectureLens bool           `json:"escalate_architecture_lens,omitempty"`
	PRBodyCallout            string         `json:"pr_body_callout,omitempty"`
}

// RedToGreenStatus captures $0 Red-to-Green reproduction results on change:fix tasks.
type RedToGreenStatus struct {
	Evaluated            bool     `json:"evaluated"`
	RedToGreenVerified   bool     `json:"red_to_green_verified,omitempty"`
	CompileErrorAdvisory bool     `json:"compile_error_advisory,omitempty"`
	AlreadyPassingOnBase bool     `json:"already_passing_on_base,omitempty"`
	ChangedTestFiles     []string `json:"changed_test_files,omitempty"`
	Diagnostics          string   `json:"diagnostics,omitempty"`
}

// MutationSurvivor summarizes a surviving mutant reported by gremlins.
type MutationSurvivor struct {
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Mutator string `json:"mutator,omitempty"`
	Status  string `json:"status,omitempty"`
}

// MutationReport captures Tier-0 mutation testing metrics from Step 7.
type MutationReport struct {
	Evaluated         bool               `json:"evaluated"`
	SkippedReason     string             `json:"skipped_reason,omitempty"`
	Packages          []string           `json:"packages,omitempty"`
	TotalMutants      int                `json:"total_mutants"`
	KilledMutants     int                `json:"killed_mutants"`
	TimedOutMutants   int                `json:"timed_out_mutants"`
	LivedMutants      int                `json:"lived_mutants"`
	NotCoveredMutants int                `json:"not_covered_mutants"`
	Efficacy          float64            `json:"efficacy"`
	MinEfficacy       int                `json:"min_efficacy"`
	MinMutants        int                `json:"min_mutants"`
	Passed            bool               `json:"passed"`
	Survivors         []MutationSurvivor `json:"survivors,omitempty"`
}

// TestFinding identifies a specific test-weakening or modification line.
type TestFinding struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Detail string `json:"detail"`
}

// TestIntegrityReport captures Step 8 test-weakening and Factory-Test-Change checks.
type TestIntegrityReport struct {
	Evaluated                 bool          `json:"evaluated"`
	DeletedTests              []string      `json:"deleted_tests,omitempty"`
	DeletedAssertions         []TestFinding `json:"deleted_assertions,omitempty"`
	AddedSkips                []TestFinding `json:"added_skips,omitempty"`
	ModifiedAssertionsOnFix   []TestFinding `json:"modified_assertions_on_fix,omitempty"`
	HasJustificationTrailer   bool          `json:"has_justification_trailer,omitempty"`
	TestChangeReasons         []string      `json:"test_change_reasons,omitempty"`
	EscalateTestIntegrityLens bool          `json:"escalate_test_integrity_lens,omitempty"`
	TestChangeCallouts        []string      `json:"test_change_callouts,omitempty"`
}

// SARIFFinding summarizes a single parsed SARIF result.
type SARIFFinding struct {
	RuleID    string `json:"rule_id"`
	Level     string `json:"level"`
	File      string `json:"file,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	Message   string `json:"message"`
}

// SARIFSummary aggregates parsed SARIF results from offline SAST tools.
type SARIFSummary struct {
	ToolName     string         `json:"tool_name,omitempty"`
	TotalResults int            `json:"total_results"`
	ErrorCount   int            `json:"error_count"`
	WarningCount int            `json:"warning_count"`
	NoteCount    int            `json:"note_count"`
	Findings     []SARIFFinding `json:"findings,omitempty"`
}

// SuppressionFinding describes a newly added linter/SAST/build suppression directive.
type SuppressionFinding struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Directive string `json:"directive"`
	LineText  string `json:"line_text"`
}

// SecretFindingSummary describes a detected secret leak location without exposing raw values.
type SecretFindingSummary struct {
	Location string `json:"location"`
	Rule     string `json:"rule"`
	Line     int    `json:"line,omitempty"`
}

// RenamedFile represents a git rename/copy entry between base and head.
type RenamedFile struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// CommitInfo stores metadata and trailers for a commit in base_sha..head_sha.
type CommitInfo struct {
	SHA               string   `json:"sha"`
	Subject           string   `json:"subject"`
	Body              string   `json:"body"`
	Trailers          []string `json:"trailers,omitempty"`
	TestChangeReasons []string `json:"test_change_reasons,omitempty"`
}

// DiffSummary holds hardened git diff inspection results between BaseSHA and HeadSHA.
type DiffSummary struct {
	BaseSHA              string        `json:"base_sha"`
	HeadSHA              string        `json:"head_sha"`
	ChangedFiles         []string      `json:"changed_files,omitempty"`
	AddedFiles           []string      `json:"added_files,omitempty"`
	ModifiedFiles        []string      `json:"modified_files,omitempty"`
	DeletedFiles         []string      `json:"deleted_files,omitempty"`
	RenamedFiles         []RenamedFile `json:"renamed_files,omitempty"`
	ExistingChangedFiles []string      `json:"existing_changed_files,omitempty"`
	FilesChangedCount    int           `json:"files_changed_count"`
	AddedLines           int           `json:"added_lines"`
	DeletedLines         int           `json:"deleted_lines"`
	TotalDiffLines       int           `json:"total_diff_lines"`
	BinaryFiles          []string      `json:"binary_files,omitempty"`
	ChangedGoFiles       []string      `json:"changed_go_files,omitempty"`
	ChangedGoPackages    []string      `json:"changed_go_packages,omitempty"`
	ChangedTier0Packages []string      `json:"changed_tier0_packages,omitempty"`
	LanguagePack         string        `json:"language_pack,omitempty"`
	HasGitmodules        bool          `json:"has_gitmodules,omitempty"`
	HasSubmoduleGitlink  bool          `json:"has_submodule_gitlink,omitempty"`
	SymlinkCount         int           `json:"symlink_count"`
	Commits              []CommitInfo  `json:"commits,omitempty"`
	RawDiff              string        `json:"-"`
}

// GateRequest configures a full Tier-0/Tier-0.5 gate execution against a pristine repo clone.
type GateRequest struct {
	RunID              string                 `json:"run_id,omitempty"`
	RepoFullName       string                 `json:"repo_full_name,omitempty"`
	TaskID             string                 `json:"task_id,omitempty"`
	Lane               config.Lane            `json:"lane,omitempty"`
	RepoDir            string                 `json:"repo_dir"`
	BaseSHA            string                 `json:"base_sha"`
	HeadSHA            string                 `json:"head_sha,omitempty"`
	ChangeLabel        string                 `json:"change_label,omitempty"`
	RiskTier           string                 `json:"risk_tier,omitempty"`
	IsDependabotIntake bool                   `json:"is_dependabot_intake,omitempty"`
	HasAllowGateChange bool                   `json:"has_allow_gate_change,omitempty"`
	OwningPaths        []string               `json:"owning_paths,omitempty"`
	ActiveClaims       []workflow.ActiveClaim `json:"active_claims,omitempty"`
	Config             config.RepoConfig      `json:"config"`
	SandboxImage       string                 `json:"sandbox_image,omitempty"`
	GoModCacheDir      string                 `json:"gomodcache_dir,omitempty"`
	GoCacheSeedDir     string                 `json:"gocache_seed_dir,omitempty"`
	GoCacheDir         string                 `json:"gocache_dir,omitempty"`
	SecretLiterals     []string               `json:"-"`
	BaseConfigFiles    []string               `json:"base_config_files,omitempty"`
	Clock              func() time.Time       `json:"-"`

	Taint          workflow.TaintContext         `json:"taint,omitempty"`
	TaintApprovals []workflow.PrivilegedApproval `json:"taint_approvals,omitempty"`
}

// GateReport aggregates all ordered step outcomes, structured metrics, escalations, and verdicts.
type GateReport struct {
	Passed                    bool                   `json:"passed"`
	Verdict                   GateVerdict            `json:"verdict"`
	ErrorClass                workflow.ErrorClass    `json:"error_class,omitempty"`
	FailureCode               string                 `json:"failure_code,omitempty"`
	FailureMessage            string                 `json:"failure_message,omitempty"`
	FailedStep                int                    `json:"failed_step,omitempty"`
	Steps                     []StepOutcome          `json:"steps,omitempty"`
	Diff                      DiffSummary            `json:"diff"`
	OwningPaths               OwningPathsResult      `json:"owning_paths"`
	RedToGreen                RedToGreenStatus       `json:"red_to_green"`
	Mutation                  MutationReport         `json:"mutation"`
	TestIntegrity             TestIntegrityReport    `json:"test_integrity"`
	SAST                      SARIFSummary           `json:"sast"`
	Suppressions              []SuppressionFinding   `json:"suppressions,omitempty"`
	SecretFindings            []SecretFindingSummary `json:"secret_findings,omitempty"`
	EscalateArchitectureLens  bool                   `json:"escalate_architecture_lens,omitempty"`
	EscalateTestIntegrityLens bool                   `json:"escalate_test_integrity_lens,omitempty"`
	TestChangeCallouts        []string               `json:"test_change_callouts,omitempty"`
	OutOfScopeCallouts        []string               `json:"out_of_scope_callouts,omitempty"`
	Duration                  time.Duration          `json:"duration"`
}

// Err returns nil if the gate passed, or a classified *workflow.WorkflowError otherwise.
func (r GateReport) Err() error {
	if r.Verdict == VerdictPassed {
		return nil
	}
	class := r.Verdict.ErrorClass()
	if class == "" {
		class = workflow.ErrorClassTerminalPolicy
	}
	code := r.FailureCode
	if code == "" {
		code = "gate_failed"
	}
	return workflow.NewWorkflowError(class, code, r.FailureMessage, nil)
}

// Redact scrubs secrets (both built-in rules and per-run literals) from all
// human- and JSON-serialized text fields on r so verification receipts never leak credentials.
func (r *GateReport) Redact(literals []string) {
	if r == nil {
		return
	}
	c := newGateClassifier(literals)
	r.FailureMessage = c.Redact(r.FailureMessage)
	for i := range r.Steps {
		r.Steps[i].Message = c.Redact(r.Steps[i].Message)
	}
	for i := range r.Diff.Commits {
		r.Diff.Commits[i].Subject = c.Redact(r.Diff.Commits[i].Subject)
		r.Diff.Commits[i].Body = c.Redact(r.Diff.Commits[i].Body)
		redactStringSlice(c, r.Diff.Commits[i].Trailers)
		redactStringSlice(c, r.Diff.Commits[i].TestChangeReasons)
	}
	r.OwningPaths.PRBodyCallout = c.Redact(r.OwningPaths.PRBodyCallout)
	r.RedToGreen.Diagnostics = c.Redact(r.RedToGreen.Diagnostics)
	redactTestIntegrity(c, &r.TestIntegrity)
	for i := range r.SAST.Findings {
		r.SAST.Findings[i].Message = c.Redact(r.SAST.Findings[i].Message)
	}
	for i := range r.Suppressions {
		r.Suppressions[i].LineText = c.Redact(r.Suppressions[i].LineText)
	}
	redactStringSlice(c, r.TestChangeCallouts)
	redactStringSlice(c, r.OutOfScopeCallouts)
}

func newGateClassifier(literals []string) *secretclassifier.Classifier {
	c := secretclassifier.New()
	for i, lit := range literals {
		if strings.TrimSpace(lit) != "" {
			c.RegisterLiteral(fmt.Sprintf("gate_lit_%d", i), lit)
		}
	}
	return c
}

func redactStringSlice(c *secretclassifier.Classifier, items []string) {
	for i := range items {
		items[i] = c.Redact(items[i])
	}
}

func redactTestIntegrity(c *secretclassifier.Classifier, ti *TestIntegrityReport) {
	redactStringSlice(c, ti.TestChangeReasons)
	redactStringSlice(c, ti.TestChangeCallouts)
	for i := range ti.DeletedAssertions {
		ti.DeletedAssertions[i].Detail = c.Redact(ti.DeletedAssertions[i].Detail)
	}
	for i := range ti.AddedSkips {
		ti.AddedSkips[i].Detail = c.Redact(ti.AddedSkips[i].Detail)
	}
	for i := range ti.ModifiedAssertionsOnFix {
		ti.ModifiedAssertionsOnFix[i].Detail = c.Redact(ti.ModifiedAssertionsOnFix[i].Detail)
	}
}

// BaseConfigMount describes a host-materialized base-SHA config file or directory
// mounted strictly :ro into the Tier-0 container.
type BaseConfigMount struct {
	RelPath       string `json:"rel_path"`
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
}

// GateCommandSpec configures a single command run inside the --network=none :ro gate sandbox.
type GateCommandSpec struct {
	StepName         string            `json:"step_name"`
	RunID            string            `json:"run_id,omitempty"`
	Lane             config.Lane       `json:"lane,omitempty"`
	RepoDir          string            `json:"repo_dir"`
	WorkDir          string            `json:"work_dir,omitempty"`
	Image            string            `json:"image,omitempty"`
	Command          []string          `json:"command"`
	Env              map[string]string `json:"env,omitempty"`
	GoModCacheDir    string            `json:"gomodcache_dir,omitempty"`
	GoCacheSeedDir   string            `json:"gocache_seed_dir,omitempty"`
	GoCacheDir       string            `json:"gocache_dir,omitempty"`
	BaseConfigMounts []BaseConfigMount `json:"base_config_mounts,omitempty"`
	Timeout          time.Duration     `json:"timeout,omitempty"`
}

// GateCommandResult captures command exit code, stdout/stderr, and timeout metadata.
type GateCommandResult struct {
	ExitCode int           `json:"exit_code"`
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	Duration time.Duration `json:"duration"`
	TimedOut bool          `json:"timed_out,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
}

// GateCommandRunner executes Tier-0/0.5 commands against a repository tree.
// Production wires *DockerGateRunner; unit tests inject a deterministic fake.
type GateCommandRunner interface {
	Run(ctx context.Context, spec GateCommandSpec) (GateCommandResult, error)
}

// DockerGateConfig supplies default sandbox settings for DockerGateRunner.
type DockerGateConfig struct {
	DefaultImage          string
	DefaultGoModCacheDir  string
	DefaultGoCacheSeedDir string
	CPULimit              string
	MemoryLimit           string
	PIDsLimit             int
	DefaultTimeout        time.Duration
}

// DockerGateRunner executes Tier-0/0.5 commands via *agentruntime.DockerRunner.RunOneShot
// enforcing NetworkNone: true, WorkspaceReadOnly: true, GOWORK=off, :ro GOMODCACHE,
// seeded ephemeral GOCACHE, and base-SHA :ro linter config mounts.
type DockerGateRunner struct {
	docker *agentruntime.DockerRunner
	cfg    DockerGateConfig
	seq    atomic.Uint64
}

var _ GateCommandRunner = (*DockerGateRunner)(nil)

// NewDockerGateRunner constructs a DockerGateRunner wrapping docker and cfg.
func NewDockerGateRunner(docker *agentruntime.DockerRunner, cfg DockerGateConfig) (*DockerGateRunner, error) {
	if docker == nil {
		return nil, errors.New("docker runner is required")
	}
	return &DockerGateRunner{
		docker: docker,
		cfg:    cfg,
	}, nil
}

// Run executes spec in an isolated --network=none :ro container via DockerRunner.RunOneShot.
func (d *DockerGateRunner) Run(ctx context.Context, spec GateCommandSpec) (GateCommandResult, error) {
	if d == nil || d.docker == nil {
		return GateCommandResult{}, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"gate_docker_runner_nil",
			"docker gate runner is not initialized",
			nil,
		)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(spec.Command) == 0 {
		return GateCommandResult{}, errors.New("gate command must not be empty")
	}
	execSpec, cleanupFn, err := d.buildOneShotSpec(spec)
	if cleanupFn != nil {
		defer cleanupFn()
	}
	if err != nil {
		return GateCommandResult{}, err
	}

	res, runErr := d.docker.RunOneShot(ctx, execSpec)
	out := GateCommandResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		Duration: res.Duration,
		TimedOut: res.TimedOut,
		Warnings: res.Warnings,
	}
	if runErr != nil {
		return d.classifyRunError(ctx, out, runErr)
	}
	return out, nil
}

func (d *DockerGateRunner) classifyRunError(ctx context.Context, out GateCommandResult, runErr error) (GateCommandResult, error) {
	if ctx.Err() != nil {
		return out, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"gate_context_cancelled",
			"gate command cancelled by parent context",
			ctx.Err(),
		)
	}
	if out.TimedOut {
		out.ExitCode = -1
		return out, nil
	}
	if workflow.ClassifyError(runErr) == workflow.ErrorClassTerminalPolicy && isWorkflowError(runErr) {
		return out, runErr
	}
	return out, workflow.NewWorkflowError(
		workflow.ErrorClassTransientInfra,
		"gate_docker_exec_failed",
		"failed to execute gate command in sandbox container",
		runErr,
	)
}

func isWorkflowError(err error) bool {
	var wfErr *workflow.WorkflowError
	return errors.As(err, &wfErr)
}

func (d *DockerGateRunner) buildOneShotSpec(spec GateCommandSpec) (agentruntime.OneShotExecSpec, func(), error) {
	wsDir := strings.TrimSpace(spec.RepoDir)
	if wsDir == "" {
		wsDir = strings.TrimSpace(spec.WorkDir)
	}
	if wsDir == "" {
		return agentruntime.OneShotExecSpec{}, nil, errors.New("gate command workspace directory is required")
	}
	absWS, err := filepath.Abs(filepath.Clean(wsDir))
	if err != nil {
		return agentruntime.OneShotExecSpec{}, nil, fmt.Errorf("resolve gate workspace: %w", err)
	}

	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = strings.TrimSpace(d.cfg.DefaultImage)
	}
	runID := d.nextCanonicalRunID(spec.RunID, spec.StepName)

	cacheMounts, tempPaths, cleanupFn, err := d.prepareCacheMounts(spec)
	if err != nil {
		return agentruntime.OneShotExecSpec{}, nil, err
	}

	extraMounts, err := buildBaseConfigExtraMounts(spec.BaseConfigMounts)
	if err != nil {
		cleanupFn()
		return agentruntime.OneShotExecSpec{}, nil, err
	}

	env := cloneEnvMap(spec.Env)
	env["GOWORK"] = "off"
	env["GOTOOLCHAIN"] = "local"

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = d.cfg.DefaultTimeout
	}

	return agentruntime.OneShotExecSpec{
		RunID:             runID,
		Scope:             agentruntime.RunScopeWriter,
		Lane:              spec.Lane,
		Image:             image,
		WorkspaceDir:      absWS,
		WorkspaceReadOnly: true,
		CacheMounts:       cacheMounts,
		ExtraMounts:       extraMounts,
		NetworkNone:       true,
		CPULimit:          d.cfg.CPULimit,
		MemoryLimit:       d.cfg.MemoryLimit,
		PIDsLimit:         d.cfg.PIDsLimit,
		WorkDir:           agentruntime.DefaultWorkspaceMountPath,
		Command:           slicesClone(spec.Command),
		Env:               env,
		Timeout:           timeout,
		TempPaths:         tempPaths,
	}, cleanupFn, nil
}

func (d *DockerGateRunner) prepareCacheMounts(spec GateCommandSpec) (agentruntime.CacheMountSpec, []string, func(), error) {
	goModDir := strings.TrimSpace(spec.GoModCacheDir)
	if goModDir == "" {
		goModDir = strings.TrimSpace(d.cfg.DefaultGoModCacheDir)
	}
	if goModDir != "" {
		absMod, err := filepath.Abs(filepath.Clean(goModDir))
		if err != nil {
			return agentruntime.CacheMountSpec{}, nil, func() {}, fmt.Errorf("resolve gomodcache: %w", err)
		}
		goModDir = absMod
	}

	goCacheDir := strings.TrimSpace(spec.GoCacheDir)
	seedDir := strings.TrimSpace(spec.GoCacheSeedDir)
	if seedDir == "" {
		seedDir = strings.TrimSpace(d.cfg.DefaultGoCacheSeedDir)
	}

	var tempPaths []string
	cleanup := func() {}

	if goCacheDir == "" && seedDir != "" {
		ephemeralDir, err := os.MkdirTemp("", "factory-gate-gocache-*")
		if err != nil {
			return agentruntime.CacheMountSpec{}, nil, func() {}, fmt.Errorf("create ephemeral gocache: %w", err)
		}
		if _, _, err := cache.CopyTreeNormalized(seedDir, ephemeralDir); err != nil {
			_ = os.RemoveAll(ephemeralDir)
			return agentruntime.CacheMountSpec{}, nil, func() {}, fmt.Errorf("seed ephemeral gocache: %w", err)
		}
		goCacheDir = ephemeralDir
		tempPaths = append(tempPaths, ephemeralDir)
		cleanup = func() { _ = os.RemoveAll(ephemeralDir) }
	} else if goCacheDir != "" {
		absGoCache, err := filepath.Abs(filepath.Clean(goCacheDir))
		if err != nil {
			return agentruntime.CacheMountSpec{}, nil, func() {}, fmt.Errorf("resolve gocache: %w", err)
		}
		goCacheDir = absGoCache
	}

	return agentruntime.CacheMountSpec{
		GoModCacheDir:      goModDir,
		GoModCacheWritable: false,
		GoCacheDir:         goCacheDir,
		GoCacheReadOnly:    false,
	}, tempPaths, cleanup, nil
}

func buildBaseConfigExtraMounts(mounts []BaseConfigMount) ([]agentruntime.MountSpec, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	out := make([]agentruntime.MountSpec, 0, len(mounts))
	for _, m := range mounts {
		absHost, err := filepath.Abs(filepath.Clean(strings.TrimSpace(m.HostPath)))
		if err != nil {
			return nil, fmt.Errorf("resolve base config host path %q: %w", m.HostPath, err)
		}
		ms := agentruntime.MountSpec{
			Type:     agentruntime.MountTypeBind,
			Source:   absHost,
			Target:   strings.TrimSpace(m.ContainerPath),
			ReadOnly: true,
		}
		if err := ms.Validate(); err != nil {
			return nil, fmt.Errorf("invalid base config mount %q: %w", m.RelPath, err)
		}
		out = append(out, ms)
	}
	return out, nil
}

func (d *DockerGateRunner) nextCanonicalRunID(rawRunID, stepName string) agentruntime.CanonicalRunID {
	seq := d.seq.Add(1)
	prefix := sanitizeRunToken(rawRunID, 50)
	if prefix == "" {
		prefix = "gate"
	}
	step := sanitizeRunToken(stepName, 20)
	if step == "" {
		step = "step"
	}
	candidate := fmt.Sprintf("%s-%s-%d", prefix, step, seq)
	if len(candidate) > agentruntime.MaxCanonicalRunIDLen {
		candidate = candidate[:agentruntime.MaxCanonicalRunIDLen]
		candidate = strings.TrimRight(candidate, ".-_")
	}
	id, err := agentruntime.ParseCanonicalRunID(candidate)
	if err != nil {
		fallback, _ := agentruntime.ParseCanonicalRunID(fmt.Sprintf("gate-%d", seq))
		return fallback
	}
	return id
}

func sanitizeRunToken(raw string, maxLen int) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if isRunTokenByte(c) {
			b.WriteByte(c)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-_.")
}

func isRunTokenByte(c byte) bool {
	if c >= 'a' && c <= 'z' {
		return true
	}
	if c >= 'A' && c <= 'Z' {
		return true
	}
	return (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func cloneEnvMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src)+2)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func slicesClone(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

func redactReportText(raw string, literals []string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	c := secretclassifier.New()
	for i, lit := range literals {
		if strings.TrimSpace(lit) != "" {
			c.RegisterLiteral(fmt.Sprintf("gate_lit_%d", i), lit)
		}
	}
	return c.Redact(trimmed)
}
