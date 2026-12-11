package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	LanguagePackGo      = "go"
	LanguagePackNode    = "node"
	LanguagePackPython  = "python"
	LanguagePackRust    = "rust"
	LanguagePackGeneric = "generic"
)

var defaultBaseLinterConfigs = []string{
	".golangci.yml",
	".golangci.yaml",
	".arch-lint.yml",
	".go-arch-lint.yml",
}

type suppressionRule struct {
	name string
	re   *regexp.Regexp
}

var suppressionRules = []suppressionRule{
	{name: "//nolint", re: regexp.MustCompile(`(?i)//\s*nolint\b`)},
	{name: "#nosec", re: regexp.MustCompile(`(?i)#nosec\b`)},
	{name: "eslint-disable", re: regexp.MustCompile(`(?i)eslint-disable(?:-next-line|-line)?\b`)},
	{name: "nosemgrep", re: regexp.MustCompile(`(?i)\bnosemgrep\b`)},
	{name: "//go:build", re: regexp.MustCompile(`^//go:build\s+(?:.*\s)?(?:ignore\b|false\b|![A-Za-z0-9_])`)},
	{name: "noqa", re: regexp.MustCompile(`(?i)#\s*(?:ruff:\s*)?noqa\b`)},
	{name: "@ts-ignore", re: regexp.MustCompile(`@ts-ignore\b`)},
	{name: "@ts-expect-error", re: regexp.MustCompile(`@ts-expect-error\b`)},
	{name: "@ts-nocheck", re: regexp.MustCompile(`@ts-nocheck\b`)},
	{name: "#[allow(...)]", re: regexp.MustCompile(`#\[allow\([^\]]*\)\]`)},
}

// DetectLanguagePack selects the repository language pack from root marker files
// when quality.auto_detect is true, or honors quality.language_pack otherwise.
func DetectLanguagePack(ctx context.Context, req GateRequest, diff DiffSummary) (string, error) {
	cfg := effectiveQualityConfig(req.Config)
	if !cfg.AutoDetect {
		pack := strings.ToLower(strings.TrimSpace(cfg.LanguagePack))
		if pack == "" {
			return LanguagePackGeneric, nil
		}
		return pack, nil
	}

	markers := []struct {
		file string
		pack string
	}{
		{file: "go.mod", pack: LanguagePackGo},
		{file: "package.json", pack: LanguagePackNode},
		{file: "pyproject.toml", pack: LanguagePackPython},
		{file: "Cargo.toml", pack: LanguagePackRust},
	}

	ref := strings.TrimSpace(diff.HeadSHA)
	if ref == "" {
		ref = "HEAD"
	}
	for _, m := range markers {
		exists, err := repoFileExistsAtRef(ctx, req.RepoDir, ref, m.file)
		if err != nil {
			return "", err
		}
		if exists {
			return m.pack, nil
		}
	}
	return LanguagePackGeneric, nil
}

func repoFileExistsAtRef(ctx context.Context, repoDir, ref, relPath string) (bool, error) {
	_, found, err := readGitBlobAtRef(ctx, repoDir, ref, relPath)
	if err != nil {
		return false, err
	}
	return found, nil
}

// IsGoLanguagePack reports whether pack is the Go language pack.
func IsGoLanguagePack(pack string) bool {
	return strings.EqualFold(strings.TrimSpace(pack), LanguagePackGo)
}

// DetectAddedSuppressions inspects unified diff hunks for newly added linter,
// SAST, typecheck, or Go build-tag suppression directives.
func DetectAddedSuppressions(rawDiff string) []SuppressionFinding {
	if strings.TrimSpace(rawDiff) == "" {
		return nil
	}
	var findings []SuppressionFinding
	curFile := ""
	newLine := 0
	inHunk := false

	for _, rawLine := range strings.Split(strings.ReplaceAll(rawDiff, "\r\n", "\n"), "\n") {
		if nextFile, handled := parseDiffFileHeader(rawLine); handled {
			curFile = nextFile
			inHunk = false
			continue
		}
		if start, ok := parseHunkNewStart(rawLine); ok {
			newLine = start
			inHunk = true
			continue
		}
		if !inHunk || curFile == "" {
			continue
		}
		findings, newLine = scanHunkLineForSuppressions(rawLine, curFile, newLine, findings)
	}
	return findings
}

func parseDiffFileHeader(line string) (string, bool) {
	if strings.HasPrefix(line, "diff --git ") {
		return "", true
	}
	if strings.HasPrefix(line, "+++ ") {
		target := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		if target == "/dev/null" {
			return "", true
		}
		target = strings.TrimPrefix(target, "b/")
		return normalizeRepoPath(target), true
	}
	return "", false
}

func parseHunkNewStart(line string) (int, bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, false
	}
	_, afterPlus, ok := strings.Cut(line, "+")
	if !ok {
		return 0, false
	}
	span, _, ok := strings.Cut(afterPlus, " ")
	if !ok {
		return 0, false
	}
	startStr, _, _ := strings.Cut(span, ",")
	n, err := strconv.Atoi(startStr)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func scanHunkLineForSuppressions(line, curFile string, newLine int, findings []SuppressionFinding) ([]SuppressionFinding, int) {
	switch {
	case strings.HasPrefix(line, "+"):
		content := line[1:]
		for _, rule := range suppressionRules {
			if rule.re.MatchString(content) {
				findings = append(findings, SuppressionFinding{
					File:      curFile,
					Line:      newLine,
					Directive: rule.name,
					LineText:  strings.TrimSpace(content),
				})
				break
			}
		}
		return findings, newLine + 1
	case strings.HasPrefix(line, "-"), strings.HasPrefix(line, `\`):
		return findings, newLine
	default:
		return findings, newLine + 1
	}
}

// EvaluateStep4StaticAndLint runs Step 4: added suppression check, gofmt -l,
// base-SHA :ro config materialization, and diff-scoped golangci-lint.
func EvaluateStep4StaticAndLint(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
) ([]SuppressionFinding, StepOutcome, error) {
	suppressions := DetectAddedSuppressions(diff.RawDiff)
	if len(suppressions) > 0 {
		first := suppressions[0]
		return suppressions, *failStep(4, "static_lint", VerdictDeterministicGate, "gate_suppression_directive_added",
			fmt.Sprintf("newly added suppression %s at %s:%d", first.Directive, first.File, first.Line)), nil
	}

	if !IsGoLanguagePack(pack) {
		return nil, StepOutcome{
			Step:    4,
			Name:    "static_lint",
			Status:  StepSkipped,
			Message: fmt.Sprintf("skipped Go format/lint checks for language pack %q", pack),
		}, nil
	}
	if len(diff.ChangedGoFiles) == 0 {
		return nil, StepOutcome{
			Step:    4,
			Name:    "static_lint",
			Status:  StepSkipped,
			Message: "no changed Go files",
		}, nil
	}
	if runner == nil {
		return nil, StepOutcome{}, errors.New("gate command runner is required for step 4")
	}

	if fmtOutcome, err := runGofmtCheck(ctx, runner, req, diff); err != nil || fmtOutcome != nil {
		if err != nil {
			return nil, StepOutcome{}, err
		}
		return nil, *fmtOutcome, nil
	}

	if lintOutcome, err := runBaseConfigLint(ctx, runner, req, diff); err != nil || lintOutcome != nil {
		if err != nil {
			return nil, StepOutcome{}, err
		}
		return nil, *lintOutcome, nil
	}

	return nil, StepOutcome{
		Step:   4,
		Name:   "static_lint",
		Status: StepPassed,
	}, nil
}

func runGofmtCheck(ctx context.Context, runner GateCommandRunner, req GateRequest, diff DiffSummary) (*StepOutcome, error) {
	args := append([]string{"gofmt", "-l"}, diff.ChangedGoFiles...)
	spec := newGateCommandSpec("gofmt", req, args, nil)
	res, err := runner.Run(ctx, spec)
	if err != nil {
		return nil, err
	}
	unformatted := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || unformatted != "" {
		detail := unformatted
		if detail == "" {
			detail = strings.TrimSpace(res.Stderr)
		}
		return failStep(4, "static_lint", VerdictDeterministicGate, "gate_gofmt_unclean",
			redactReportText("gofmt -l failed:\n"+detail, req.SecretLiterals)), nil
	}
	return nil, nil
}

func runBaseConfigLint(ctx context.Context, runner GateCommandRunner, req GateRequest, diff DiffSummary) (*StepOutcome, error) {
	cfg := effectiveQualityConfig(req.Config)
	lintTmpl := strings.TrimSpace(cfg.Commands.Lint)
	if lintTmpl == "" {
		return nil, nil
	}

	mat, err := materializeBaseConfigs(ctx, req, diff)
	if err != nil {
		return nil, err
	}
	defer mat.cleanup()

	args, err := expandCommandTemplate(lintTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ChangedGoFiles,
	})
	if err != nil {
		return failStep(4, "static_lint", VerdictTerminalPolicy, "gate_invalid_lint_command", err.Error()), nil
	}
	if mat.deletedLintConfig != "" {
		args = append(args, "--config", path.Join(BaseConfigContainerDir, mat.deletedLintConfig))
	}

	spec := newGateCommandSpec("lint", req, args, mat.mounts)
	res, err := runner.Run(ctx, spec)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		combined := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		return failStep(4, "static_lint", VerdictDeterministicGate, "gate_lint_failed",
			redactReportText("lint failed:\n"+combined, req.SecretLiterals)), nil
	}
	return nil, nil
}

type materializedConfigs struct {
	tempDir           string
	mounts            []BaseConfigMount
	deletedLintConfig string
}

func (m materializedConfigs) cleanup() {
	if m.tempDir != "" {
		_ = os.RemoveAll(m.tempDir)
	}
}

func materializeBaseConfigs(ctx context.Context, req GateRequest, diff DiffSummary) (materializedConfigs, error) {
	tempDir, err := os.MkdirTemp("", "factory-basecfg-*")
	if err != nil {
		return materializedConfigs{}, fmt.Errorf("create base config dir: %w", err)
	}
	if err := setDirReadableViaParentRoot(tempDir); err != nil {
		_ = os.RemoveAll(tempDir)
		return materializedConfigs{}, fmt.Errorf("chmod base config dir: %w", err)
	}

	root, err := os.OpenRoot(tempDir)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return materializedConfigs{}, fmt.Errorf("open base config root: %w", err)
	}
	defer func() { _ = root.Close() }()

	files := collectBaseConfigList(req.BaseConfigFiles)
	out := materializedConfigs{
		tempDir: tempDir,
		mounts: []BaseConfigMount{
			{
				RelPath:       ".",
				HostPath:      tempDir,
				ContainerPath: BaseConfigContainerDir,
			},
		},
	}

	for _, rel := range files {
		if err := materializeSingleBaseConfig(ctx, root, req, diff, rel, &out); err != nil {
			out.cleanup()
			return materializedConfigs{}, err
		}
	}
	return out, nil
}

func setDirReadableViaParentRoot(absDir string) error {
	parent, err := os.OpenRoot(filepath.Dir(absDir))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Chmod(filepath.Base(absDir), cache.CacheDirPerm)
}

func materializeSingleBaseConfig(
	ctx context.Context,
	root *os.Root,
	req GateRequest,
	diff DiffSummary,
	rel string,
	out *materializedConfigs,
) error {
	content, found, err := readGitBlobAtRef(ctx, req.RepoDir, diff.BaseSHA, rel)
	if err != nil || !found {
		return err
	}
	if err := root.WriteFile(rel, content, cache.CacheFilePerm); err != nil {
		return fmt.Errorf("write base config %s: %w", rel, err)
	}

	headExists, err := repoFileExistsAtRef(ctx, req.RepoDir, diff.HeadSHA, rel)
	if err != nil {
		return err
	}
	if headExists {
		out.mounts = append(out.mounts, BaseConfigMount{
			RelPath:       rel,
			HostPath:      filepath.Join(out.tempDir, filepath.FromSlash(rel)),
			ContainerPath: path.Join(agentruntime.DefaultWorkspaceMountPath, rel),
		})
	} else if isGolangciConfig(rel) && out.deletedLintConfig == "" {
		out.deletedLintConfig = rel
	}
	return nil
}

func isGolangciConfig(rel string) bool {
	return rel == ".golangci.yml" || rel == ".golangci.yaml"
}

func collectBaseConfigList(extra []string) []string {
	seen := make(map[string]struct{}, len(defaultBaseLinterConfigs)+len(extra))
	var out []string
	for _, raw := range append(slicesClone(defaultBaseLinterConfigs), extra...) {
		norm := normalizeRepoPath(raw)
		if norm == "" || strings.Contains(norm, "/") {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// EvaluateStep6SASTAndDeadCode runs Step 6: Go deadcode analysis (Go pack only)
// and offline pinned Semgrep SARIF scanning with SARIFSummary parsing.
func EvaluateStep6SASTAndDeadCode(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
) (SARIFSummary, StepOutcome, error) {
	cfg := effectiveQualityConfig(req.Config)
	if runner == nil {
		return SARIFSummary{}, StepOutcome{}, errors.New("gate command runner is required for step 6")
	}

	if outcome, err := runDeadCodeCheck(ctx, runner, req, diff, cfg, pack); err != nil || outcome != nil {
		if err != nil {
			return SARIFSummary{}, StepOutcome{}, err
		}
		return SARIFSummary{}, *outcome, nil
	}

	summary, outcome, err := runSASTCheck(ctx, runner, req, diff, cfg)
	if err != nil {
		return summary, StepOutcome{}, err
	}
	if outcome != nil {
		return summary, *outcome, nil
	}

	return summary, StepOutcome{
		Step:   6,
		Name:   "sast_deadcode",
		Status: StepPassed,
	}, nil
}

func runDeadCodeCheck(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
	pack string,
) (*StepOutcome, error) {
	deadTmpl := strings.TrimSpace(cfg.Commands.DeadCode)
	if !IsGoLanguagePack(pack) || deadTmpl == "" {
		return nil, nil
	}
	args, err := expandCommandTemplate(deadTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ChangedGoFiles,
	})
	if err != nil {
		return failStep(6, "sast_deadcode", VerdictTerminalPolicy, "gate_invalid_deadcode_command", err.Error()), nil
	}

	res, err := runner.Run(ctx, newGateCommandSpec("dead_code", req, args, nil))
	if err != nil {
		return nil, err
	}
	deadHits := findDeadcodeInChangedFiles(res.Stdout, diff.ChangedGoFiles)
	if res.ExitCode != 0 || len(deadHits) > 0 {
		msg := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		if len(deadHits) > 0 {
			msg = strings.Join(deadHits, "\n")
		}
		return failStep(6, "sast_deadcode", VerdictDeterministicGate, "gate_deadcode_failed",
			redactReportText("deadcode failed:\n"+msg, req.SecretLiterals)), nil
	}
	return nil, nil
}

func findDeadcodeInChangedFiles(stdout string, changedGoFiles []string) []string {
	if strings.TrimSpace(stdout) == "" || len(changedGoFiles) == 0 {
		return nil
	}
	changedSet := make(map[string]struct{}, len(changedGoFiles))
	for _, f := range changedGoFiles {
		changedSet[f] = struct{}{}
	}
	var hits []string
	for _, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		filePart, _, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		if _, match := changedSet[normalizeRepoPath(filePart)]; match {
			hits = append(hits, trimmed)
		}
	}
	return hits
}

func runSASTCheck(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
) (SARIFSummary, *StepOutcome, error) {
	sastTmpl := strings.TrimSpace(cfg.Commands.SAST)
	if sastTmpl == "" || len(diff.ExistingChangedFiles) == 0 {
		return SARIFSummary{}, nil, nil
	}
	args, err := expandCommandTemplate(sastTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ExistingChangedFiles,
	})
	if err != nil {
		return SARIFSummary{}, failStep(6, "sast_deadcode", VerdictTerminalPolicy, "gate_invalid_sast_command", err.Error()), nil
	}

	spec := newGateCommandSpec("sast", req, args, nil)
	spec.Env["SEMGREP_SEND_METRICS"] = "off"
	spec.Env["SEMGREP_ENABLE_VERSION_CHECK"] = "0"

	res, err := runner.Run(ctx, spec)
	if err != nil {
		return SARIFSummary{}, nil, err
	}

	summary, parseErr := ParseSARIF([]byte(res.Stdout))
	if res.ExitCode != 0 || summary.ErrorCount > 0 {
		detail := strings.TrimSpace(res.Stderr)
		if summary.ErrorCount > 0 {
			detail = fmt.Sprintf("SAST reported %d error finding(s)", summary.ErrorCount)
		} else if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		return summary, failStep(6, "sast_deadcode", VerdictDeterministicGate, "gate_sast_failed",
			redactReportText("sast failed: "+detail, req.SecretLiterals)), nil
	}
	if parseErr != nil && strings.TrimSpace(res.Stdout) != "" {
		return summary, failStep(6, "sast_deadcode", VerdictDeterministicGate, "gate_sast_invalid_sarif",
			fmt.Sprintf("parse semgrep SARIF: %v", parseErr)), nil
	}
	return summary, nil, nil
}

type sarifReport struct {
	Runs []struct {
		Tool struct {
			Driver struct {
				Name string `json:"name"`
			} `json:"driver"`
		} `json:"tool"`
		Results []struct {
			RuleID  string `json:"ruleId"`
			Level   string `json:"level"`
			Message struct {
				Text string `json:"text"`
			} `json:"message"`
			Locations []struct {
				PhysicalLocation struct {
					ArtifactLocation struct {
						URI string `json:"uri"`
					} `json:"artifactLocation"`
					Region struct {
						StartLine int `json:"startLine"`
					} `json:"region"`
				} `json:"physicalLocation"`
			} `json:"locations"`
		} `json:"results"`
	} `json:"runs"`
}

// ParseSARIF parses SARIF 2.1.0 JSON output into a structured SARIFSummary.
func ParseSARIF(raw []byte) (SARIFSummary, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return SARIFSummary{}, nil
	}
	var doc sarifReport
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return SARIFSummary{}, err
	}

	var summary SARIFSummary
	for _, run := range doc.Runs {
		if summary.ToolName == "" && run.Tool.Driver.Name != "" {
			summary.ToolName = run.Tool.Driver.Name
		}
		for _, res := range run.Results {
			finding := SARIFFinding{
				RuleID:  res.RuleID,
				Level:   normalizeSARIFLevel(res.Level),
				Message: res.Message.Text,
			}
			if len(res.Locations) > 0 {
				loc := res.Locations[0].PhysicalLocation
				finding.File = normalizeRepoPath(loc.ArtifactLocation.URI)
				finding.StartLine = loc.Region.StartLine
			}
			summary.TotalResults++
			tallySARIFLevel(&summary, finding.Level)
			summary.Findings = append(summary.Findings, finding)
		}
	}
	return summary, nil
}

func normalizeSARIFLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "error":
		return "error"
	case "note", "none":
		return "note"
	default:
		return "warning"
	}
}

func tallySARIFLevel(summary *SARIFSummary, level string) {
	switch level {
	case "error":
		summary.ErrorCount++
	case "note":
		summary.NoteCount++
	default:
		summary.WarningCount++
	}
}

type templateVars struct {
	BaseSHA      string
	HeadSHA      string
	ChangedPkgs  []string
	ChangedFiles []string
}

func expandCommandTemplate(tmpl string, vars templateVars) ([]string, error) {
	tokens, err := splitCommandTokens(tmpl)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, tok := range tokens {
		switch tok {
		case "{{changed_pkgs}}":
			if err := validateNoFlagInjection(vars.ChangedPkgs); err != nil {
				return nil, err
			}
			out = append(out, vars.ChangedPkgs...)
		case "{{changed_files}}":
			if err := validateNoFlagInjection(vars.ChangedFiles); err != nil {
				return nil, err
			}
			out = append(out, vars.ChangedFiles...)
		default:
			replaced := strings.ReplaceAll(tok, "{{base_sha}}", vars.BaseSHA)
			replaced = strings.ReplaceAll(replaced, "{{head_sha}}", vars.HeadSHA)
			out = append(out, replaced)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("expanded command is empty")
	}
	return out, nil
}

func splitCommandTokens(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("command template must not be empty")
	}
	forbidden := []string{"&&", "||", ";", "|", "`", "$(", ">", "<", "\n", "\r"}
	for _, op := range forbidden {
		if strings.Contains(trimmed, op) {
			return nil, fmt.Errorf("command template %q contains forbidden shell operator %q", raw, op)
		}
	}
	return parseQuotedFields(trimmed)
}

func parseQuotedFields(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	var quote byte
	inTok := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inTok = true
			continue
		}
		if c == ' ' || c == '\t' {
			if inTok {
				args = append(args, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		cur.WriteByte(c)
		inTok = true
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote in command template")
	}
	if inTok {
		args = append(args, cur.String())
	}
	return args, nil
}

func validateNoFlagInjection(items []string) error {
	for _, item := range items {
		if strings.HasPrefix(strings.TrimSpace(item), "-") {
			return fmt.Errorf("target path %q must not start with '-'", item)
		}
	}
	return nil
}

func newGateCommandSpec(stepName string, req GateRequest, args []string, mounts []BaseConfigMount) GateCommandSpec {
	image := strings.TrimSpace(req.SandboxImage)
	if image == "" {
		image = strings.TrimSpace(req.Config.Sandbox.Image)
	}
	return GateCommandSpec{
		StepName:         stepName,
		RunID:            req.RunID,
		Lane:             req.Lane,
		RepoDir:          req.RepoDir,
		WorkDir:          req.RepoDir,
		Image:            image,
		Command:          args,
		GoModCacheDir:    req.GoModCacheDir,
		GoCacheSeedDir:   req.GoCacheSeedDir,
		GoCacheDir:       req.GoCacheDir,
		BaseConfigMounts: mounts,
		Env: map[string]string{
			"GOWORK":      "off",
			"GOTOOLCHAIN": "local",
		},
	}
}
