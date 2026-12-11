package codeintel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestExtractRepoMap_ValidationAndCanceledContext(t *testing.T) {
	t.Parallel()

	if _, err := ExtractRepoMap(context.Background(), ExtractRequest{}); err == nil {
		t.Fatal("expected error when both Tree and RootDir are empty")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ExtractRepoMap(canceled, ExtractRequest{
		Tree: NewMemoryTreeReaderFromStrings(map[string]string{"go.mod": "module example.com/x\n"}),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestExtractRepoMap_GoRepoFullExtraction(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "host-secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("HOST_SECRET_DO_NOT_LEAK"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	rootDir := t.TempDir()
	files := buildSampleGoRepoFiles()
	for rel, content := range files {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	if err := os.Symlink(outsideSecret, filepath.Join(rootDir, "AGENTS_LEAK.md")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	commits := []CommitRecord{
		{
			SHA:     "1234567890abcdef",
			Subject: "feat(alpha): wire alpha with myutil and ports",
			Files:   []string{"pkg/alpha/alpha.go", "pkg/shared/types.go", "README.md"},
		},
		{
			SHA:     "fedcba0987654321",
			Subject: "fix(alpha): update alpha fixture",
			Files:   []string{"pkg/alpha/testdata/case1.json", "pkg/shared/types.go"},
		},
		{
			SHA:     "9988776655443322",
			Subject: "refactor(alpha): simplify engine runner",
			Files:   []string{"pkg/alpha/alpha.go", "pkg/shared/types.go"},
		},
		{
			SHA:     "5566778899aabbcc",
			Subject: "test(alpha): expand alpha unit tests",
			Files:   []string{"pkg/alpha/alpha_test.go"},
		},
		{
			SHA:     "aaaa1111bbbb2222",
			Subject: "chore(beta): unrelated change",
			Files:   []string{"pkg/beta/beta.go"},
		},
	}

	rm, err := ExtractRepoMap(context.Background(), ExtractRequest{
		RootDir:       rootDir,
		BaseSHA:       " deadbeef0001 ",
		OwningPaths:   []string{"pkg/alpha/**"},
		HistorySource: NewMemoryCommitHistorySource(commits),
		BuildContext:  BuildContext{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("ExtractRepoMap failed: %v", err)
	}

	assertSampleGoRepoMap(t, rm)

	// Verify seamless Tier-1 RepoMap -> Tier-0 BuildWriterPrompt integration.
	rendered, err := agentspecs.BuildWriterPrompt(agentspecs.WriterPromptRequest{
		Lane:    config.LaneWriter,
		Tier:    agentspecs.ModelTierStandard,
		RepoMap: rm,
		Task: agentspecs.TaskSpec{
			IssueNumber:        7,
			Title:              "Update pkg/alpha",
			OwningPaths:        []string{"pkg/alpha/**"},
			AcceptanceCriteria: []workflow.AcceptanceCriterion{{ID: "AC-1", Text: "Keep alpha clean"}},
		},
	})
	if err != nil {
		t.Fatalf("BuildWriterPrompt integration failed: %v", err)
	}
	if !strings.Contains(rendered.StaticPrefix, "pkg/alpha") || !strings.Contains(rendered.StaticPrefix, "ADR-0002") {
		t.Fatalf("rendered prompt missing RepoMap details")
	}
}

func buildSampleGoRepoFiles() map[string]string {
	return map[string]string{
		".git/config": "[core]\n",
		"go.mod":      "module example.com/factory // test module\n\ngo 1.27.4\n",
		"AGENTS.md":   "# Repo Rules\nFollow Tier 2 -> Tier 1 -> Tier 0.\n",
		"docs/decisions/0001-unrelated.md": strings.Join([]string{
			"# ADR-0001: Unrelated Storage",
			"",
			"## Context",
			"Beta storage needs persistence.",
			"",
			"## Decision",
			"1. Use local disk for pkg/beta only.",
		}, "\n"),
		"docs/decisions/0002-alpha-design.md": strings.Join([]string{
			"# ADR-0002: Alpha Engine Design",
			"",
			"## Context",
			"- pkg/alpha needs pure deterministic parsing.",
			"",
			"## Decision",
			"1. Route pkg/alpha calls through internal/my-util and gopkg.in/yaml.v3.",
		}, "\n"),
		"internal/my-util/helper.go": strings.Join([]string{
			"package myutil",
			"",
			"// Help formats a label.",
			"func Help(name string) string { return name }",
		}, "\n"),
		"pkg/alpha/alpha.go": strings.Join([]string{
			"package alpha",
			"",
			"import (",
			`	"fmt"`,
			`	"example.com/factory/internal/my-util"`,
			`	"gopkg.in/yaml.v3"`,
			")",
			"",
			"type Tier int",
			"",
			"const (",
			"	TierOne Tier = iota",
			"	TierTwo",
			"	UntypedAfter = 42",
			"	UntypedTwo",
			")",
			"",
			"// DefaultName is exported.",
			`var DefaultName = "alpha"`,
			"",
			"// Engine runs alpha workflows.",
			"type Engine struct {",
			"	FirstFieldWithLongName  string",
			"	SecondFieldWithLongName string",
			"	ThirdFieldWithLongName  string",
			"	FourthFieldWithLongName string",
			"}",
			"",
			"type Runner interface {",
			"	FirstLongMethodSignature(ctx string, payload []byte) error",
			"	SecondLongMethodSignature(ctx string, payload []byte) error",
			"}",
			"",
			"type Box[T any] struct{ V T }",
			"",
			"type AliasEngine = Engine",
			"",
			"// Run executes the engine.",
			"func (e *Engine) Run(in string) string {",
			`	_ = fmt.Sprintf("%s", in)`,
			"	var b yaml.Node",
			"	_ = b.Kind",
			"	return myutil.Help(in)",
			"}",
			"",
			"func (b Box[T]) Get() T { return b.V }",
			"",
			"type privateHelper struct{}",
			"func (p *privateHelper) HiddenMethod() {}",
			"",
			"// Decode decodes an item.",
			"func Decode[T any](v T) T { return v }",
		}, "\n"),
		"pkg/alpha/alpha_test.go":          "package alpha\n",
		"pkg/alpha/testdata/case1.json":    `{"ok":true}`,
		"cmd/consumer/main.go":             buildConsumerMainGo(),
		"pkg/beta/beta.go":                 "package beta\n\nfunc UnrelatedFunc() {}\n",
		"pkg/beta/beta_test.go":            "package beta\n",
		"pkg/ignored_only/ignored_test.go": "//go:build ignore\n\npackage ignored_only\n",
	}
}

func buildConsumerMainGo() string {
	return strings.Join([]string{
		"package main",
		"",
		"import (",
		`	"example.com/factory/pkg/alpha"`,
		`	a2 "example.com/factory/pkg/alpha"`,
		")",
		"",
		"type localShadow struct{}",
		"func (localShadow) Run(s string) string { return s }",
		"",
		"func main() {",
		`	e := &alpha.Engine{}`,
		`	_ = e.Run("ok")`,
		`	_ = a2.Decode[string]("x")`,
		`	_ = alpha.DefaultName`,
		"	shadowed := func() {",
		"		alpha := localShadow{}",
		`		_ = alpha.Run("shadowed")`,
		"	}",
		"	shadowed()",
		"}",
	}, "\n")
}

func assertSampleGoRepoMap(t *testing.T, rm agentspecs.RepoMap) {
	t.Helper()

	if rm.BaseSHA != "deadbeef0001" {
		t.Errorf("BaseSHA = %q, want deadbeef0001", rm.BaseSHA)
	}
	if rm.LanguagePack != "go" {
		t.Errorf("LanguagePack = %q, want go", rm.LanguagePack)
	}
	if !strings.Contains(rm.Summary, "example.com/factory") {
		t.Errorf("Summary missing module path: %q", rm.Summary)
	}
	if !strings.Contains(rm.AgentsMD, "Follow Tier 2 -> Tier 1 -> Tier 0.") {
		t.Errorf("AgentsMD mismatch: %q", rm.AgentsMD)
	}
	if slices.Contains(rm.Directories, ".git") {
		t.Errorf("Directories must exclude .git: %v", rm.Directories)
	}
	if len(rm.ADRs) != 2 || rm.ADRs[0].Path != "docs/decisions/0002-alpha-design.md" {
		t.Fatalf("expected ADR-0002 prioritized first, got %+v", rm.ADRs)
	}
	if !strings.Contains(rm.ADRs[0].Summary, "Decision:") {
		t.Errorf("expected Context + Decision summary, got %q", rm.ADRs[0].Summary)
	}

	assertExportedSymbols(t, rm.ExportedSymbols)
	assertImportersAndCallSites(t, rm)
	assertTestTargetsAndCoChange(t, rm)
}

func assertExportedSymbols(t *testing.T, syms []agentspecs.ExportedSymbol) {
	t.Helper()

	byName := indexSymbolsByName(syms)
	if _, leaked := byName["alpha.privateHelper.HiddenMethod"]; leaked {
		t.Fatal("method on unexported receiver must not appear in ExportedSymbols")
	}
	assertSymbolDeclContains(t, byName, "alpha.Box.Get", "Box[T]")
	assertSymbolDeclContains(t, byName, "alpha.Engine", "type Engine struct { ... }")
	assertSymbolDeclContains(t, byName, "alpha.Runner", "type Runner interface { ... }")
	assertSymbolDeclContains(t, byName, "alpha.TierTwo", "Tier")
	if c, ok := byName["alpha.UntypedTwo"]; !ok || strings.Contains(c.Decl, "Tier") {
		t.Errorf("expected UntypedTwo not to inherit Tier after UntypedAfter, got %+v", c)
	}
	assertExportedSymbolRankOrder(t, syms)
}

func indexSymbolsByName(syms []agentspecs.ExportedSymbol) map[string]agentspecs.ExportedSymbol {
	byName := make(map[string]agentspecs.ExportedSymbol, len(syms))
	for _, s := range syms {
		byName[s.Package+"."+s.Name] = s
	}
	return byName
}

func assertSymbolDeclContains(t *testing.T, byName map[string]agentspecs.ExportedSymbol, key, substr string) {
	t.Helper()
	sym, ok := byName[key]
	if !ok || !strings.Contains(sym.Decl, substr) {
		t.Errorf("symbol %q = %+v (found=%v), want Decl containing %q", key, sym, ok, substr)
	}
}

func assertExportedSymbolRankOrder(t *testing.T, syms []agentspecs.ExportedSymbol) {
	t.Helper()
	idxAlpha := slices.IndexFunc(syms, func(s agentspecs.ExportedSymbol) bool { return s.Package == "alpha" })
	idxUtil := slices.IndexFunc(syms, func(s agentspecs.ExportedSymbol) bool { return s.Package == "myutil" })
	idxBeta := slices.IndexFunc(syms, func(s agentspecs.ExportedSymbol) bool { return s.Package == "beta" })
	if idxAlpha < 0 || idxUtil < 0 || idxBeta < 0 || idxAlpha >= idxUtil || idxUtil >= idxBeta {
		t.Fatalf("unexpected symbol rank indices alpha=%d myutil=%d beta=%d", idxAlpha, idxUtil, idxBeta)
	}
}

func assertImportersAndCallSites(t *testing.T, rm agentspecs.RepoMap) {
	t.Helper()

	wantImporters := []agentspecs.PackageImporter{
		{ImporterPkg: "cmd/consumer", ImportedPkg: "pkg/alpha", File: "cmd/consumer/main.go"},
		{ImporterPkg: "pkg/alpha", ImportedPkg: "gopkg.in/yaml.v3", File: "pkg/alpha/alpha.go"},
		{ImporterPkg: "pkg/alpha", ImportedPkg: "internal/my-util", File: "pkg/alpha/alpha.go"},
	}
	if !reflect.DeepEqual(rm.Importers, wantImporters) {
		t.Fatalf("Importers = %+v, want %+v", rm.Importers, wantImporters)
	}

	var callKeys []string
	for _, cs := range rm.CallSites {
		callKeys = append(callKeys, cs.CallerPkg+"->"+cs.TargetPkg+"."+cs.Symbol)
		if strings.Contains(cs.Snippet, "shadowed") {
			t.Fatalf("shadowed local variable falsely recorded as CallSite: %+v", cs)
		}
	}
	for _, want := range []string{
		"alpha->myutil.Help",
		"alpha->yaml.Node",
		"main->alpha.Engine",
		"main->alpha.Decode",
		"main->alpha.DefaultName",
	} {
		if !slices.Contains(callKeys, want) {
			t.Errorf("CallSites missing %q in %v (full=%+v)", want, callKeys, rm.CallSites)
		}
	}
}

func assertTestTargetsAndCoChange(t *testing.T, rm agentspecs.RepoMap) {
	t.Helper()

	wantTargets := []agentspecs.TestTarget{
		{
			Package:  "./pkg/alpha",
			Command:  "go test ./pkg/alpha/...",
			Fixtures: []string{"pkg/alpha/testdata/case1.json"},
		},
	}
	if !reflect.DeepEqual(rm.TestTargets, wantTargets) {
		t.Fatalf("TestTargets = %+v, want %+v", rm.TestTargets, wantTargets)
	}
	if rm.ScopedTestCommand != "go test ./pkg/alpha/..." {
		t.Fatalf("ScopedTestCommand = %q, want %q", rm.ScopedTestCommand, "go test ./pkg/alpha/...")
	}
	if len(rm.CoChangedFiles) != 1 || rm.CoChangedFiles[0].Path != "pkg/shared/types.go" {
		t.Fatalf("unexpected CoChangedFiles: %+v", rm.CoChangedFiles)
	}
	if len(rm.CommitIdioms) != 2 {
		t.Fatalf("expected 2 CommitIdioms, got %+v", rm.CommitIdioms)
	}
}

func TestExtractRepoMap_BuildConstraintsAndFilenames(t *testing.T) {
	t.Parallel()

	tree := NewMemoryTreeReaderFromStrings(map[string]string{
		"go.mod":                   "module example.com/tags\n",
		"pkg/plat/common.go":       "package plat\n\nfunc Common() {}\n",
		"pkg/plat/ignored.go":      "//go:build ignore\n\npackage plat\n\nfunc Ignored() {}\n",
		"pkg/plat/win_tag.go":      "//go:build windows\n\npackage plat\n\nfunc WinTag() {}\n",
		"pkg/plat/unix_tag.go":     "//go:build unix\n\npackage plat\n\nfunc UnixTag() {}\n",
		"pkg/plat/custom.go":       "// +build customtag\n\npackage plat\n\nfunc Custom() {}\n",
		"pkg/plat/plat_windows.go": "package plat\n\nfunc WinFile() {}\n",
		"pkg/plat/plat_linux.go":   "package plat\n\nfunc LinuxFile() {}\n",
		"pkg/plat/linux.go":        "package plat\n\nfunc AlwaysNamedLinux() {}\n",
		"pkg/winonly/w_test.go":    "//go:build windows\n\npackage winonly\n",
	})

	cases := []struct {
		name         string
		buildCtx     BuildContext
		wantSyms     []string
		unwantedSyms []string
		wantTests    []string
	}{
		{
			name:         "linux_amd64",
			buildCtx:     BuildContext{GOOS: "linux", GOARCH: "amd64"},
			wantSyms:     []string{"Common", "UnixTag", "LinuxFile", "AlwaysNamedLinux"},
			unwantedSyms: []string{"Ignored", "WinTag", "Custom", "WinFile"},
		},
		{
			name:         "windows_with_customtag",
			buildCtx:     BuildContext{GOOS: "windows", GOARCH: "amd64", Tags: []string{"customtag"}},
			wantSyms:     []string{"Common", "WinTag", "Custom", "WinFile", "AlwaysNamedLinux"},
			unwantedSyms: []string{"Ignored", "UnixTag", "LinuxFile"},
			wantTests:    []string{"./pkg/winonly"},
		},
		{
			name:         "android_implies_linux_and_unix",
			buildCtx:     BuildContext{GOOS: "android", GOARCH: "arm64"},
			wantSyms:     []string{"Common", "UnixTag", "LinuxFile", "AlwaysNamedLinux"},
			unwantedSyms: []string{"Ignored", "WinTag", "Custom", "WinFile"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rm, err := ExtractRepoMap(context.Background(), ExtractRequest{
				Tree:         tree,
				BuildContext: tc.buildCtx,
			})
			if err != nil {
				t.Fatalf("ExtractRepoMap(%s): %v", tc.name, err)
			}
			assertBuildConstraintResult(t, rm, tc.wantSyms, tc.unwantedSyms, tc.wantTests)
		})
	}
}

func assertBuildConstraintResult(
	t *testing.T,
	rm agentspecs.RepoMap,
	wantSyms, unwantedSyms, wantTests []string,
) {
	t.Helper()
	gotSyms := symbolNameSet(rm.ExportedSymbols)
	for _, want := range wantSyms {
		if !gotSyms[want] {
			t.Errorf("missing expected symbol %q in %v", want, gotSyms)
		}
	}
	for _, unwanted := range unwantedSyms {
		if gotSyms[unwanted] {
			t.Errorf("unexpectedly included symbol %q", unwanted)
		}
	}
	var gotPkgs []string
	for _, tgt := range rm.TestTargets {
		gotPkgs = append(gotPkgs, tgt.Package)
	}
	if !slices.Equal(gotPkgs, wantTests) {
		t.Fatalf("test targets = %v, want %v", gotPkgs, wantTests)
	}
}

func symbolNameSet(syms []agentspecs.ExportedSymbol) map[string]bool {
	out := make(map[string]bool, len(syms))
	for _, s := range syms {
		out[s.Name] = true
	}
	return out
}

func TestExtractRepoMap_FileOwningPathsAndRootPackage(t *testing.T) {
	t.Parallel()

	tree := NewMemoryTreeReaderFromStrings(map[string]string{
		"go.mod":                  "module (\n\t\"example.com/quoted\"\n)\n",
		"main.go":                 "package main\n\nfunc RootFn() {}\n",
		"main_test.go":            "package main\n",
		"pkg/alpha/alpha.go":      "package alpha\n\nfunc AlphaFn() {}\n",
		"pkg/alpha/alpha_test.go": "package alpha\n",
		"pkg/beta/beta.go":        "package beta\n\nfunc BetaFn() {}\n",
		"pkg/beta/beta_test.go":   "package beta\n",
	})

	// Single existing file inside pkg/alpha must select ./pkg/alpha tests.
	existingFileMap, err := ExtractRepoMap(context.Background(), ExtractRequest{
		Tree:        tree,
		OwningPaths: []string{"pkg/alpha/alpha.go"},
	})
	if err != nil {
		t.Fatalf("ExtractRepoMap existing file: %v", err)
	}
	if existingFileMap.ScopedTestCommand != "go test ./pkg/alpha/..." {
		t.Fatalf("ScopedTestCommand = %q, want %q", existingFileMap.ScopedTestCommand, "go test ./pkg/alpha/...")
	}

	// Non-existent new file inside existing pkg/alpha must still scope ./pkg/alpha tests.
	newFileMap, err := ExtractRepoMap(context.Background(), ExtractRequest{
		Tree:        tree,
		OwningPaths: []string{"pkg/alpha/new_feature.go"},
	})
	if err != nil {
		t.Fatalf("ExtractRepoMap new file: %v", err)
	}
	if newFileMap.ScopedTestCommand != "go test ./pkg/alpha/..." {
		t.Fatalf("ScopedTestCommand = %q, want %q", newFileMap.ScopedTestCommand, "go test ./pkg/alpha/...")
	}

	// Root package test target formats as "." and "./...".
	rootMap, err := ExtractRepoMap(context.Background(), ExtractRequest{
		Tree:        tree,
		OwningPaths: []string{"main.go"},
	})
	if err != nil {
		t.Fatalf("ExtractRepoMap root file: %v", err)
	}
	if rootMap.ScopedTestCommand != "go test ./..." || len(rootMap.TestTargets) != 1 || rootMap.TestTargets[0].Package != "." {
		t.Fatalf("unexpected root test targets: cmd=%q targets=%+v", rootMap.ScopedTestCommand, rootMap.TestTargets)
	}
	if !strings.Contains(rootMap.Summary, "example.com/quoted") {
		t.Fatalf("expected quoted block module directive in summary, got %q", rootMap.Summary)
	}
}

func TestExtractRepoMap_NonGoLanguagePacks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		files    map[string]string
		wantLang string
		wantDirs []string
		wantSub  string
	}{
		{
			name: "node",
			files: map[string]string{
				"package.json": `{"name":"web-ui","scripts":{"test":"vitest","build":"vite build"}}`,
				"src/index.ts": "export const x = 1;",
			},
			wantLang: "node",
			wantDirs: []string{"src"},
			wantSub:  "package=web-ui scripts=[build,test]",
		},
		{
			name: "python",
			files: map[string]string{
				"pyproject.toml": "[project] # metadata\nname = \"py-svc\" # service name\n",
				"app/main.py":    "print('hi')",
			},
			wantLang: "python",
			wantDirs: []string{"app"},
			wantSub:  "package=py-svc",
		},
		{
			name: "rust",
			files: map[string]string{
				"Cargo.toml":  "[package]\nname = 'rust-worker'\nversion = '0.1.0'\n",
				"src/main.rs": "fn main() {}",
			},
			wantLang: "rust",
			wantDirs: []string{"src"},
			wantSub:  "package=rust-worker",
		},
		{
			name: "generic_root_only",
			files: map[string]string{
				"README.md": "# Generic Docs Repo",
				"Makefile":  "all:\n\techo ok\n",
			},
			wantLang: "generic",
			wantDirs: []string{"."},
			wantSub:  "manifests: Makefile",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rm, err := ExtractRepoMap(context.Background(), ExtractRequest{
				Tree: NewMemoryTreeReaderFromStrings(tc.files),
			})
			if err != nil {
				t.Fatalf("ExtractRepoMap(%s): %v", tc.name, err)
			}
			if rm.LanguagePack != tc.wantLang {
				t.Errorf("LanguagePack = %q, want %q", rm.LanguagePack, tc.wantLang)
			}
			if !reflect.DeepEqual(rm.Directories, tc.wantDirs) {
				t.Errorf("Directories = %v, want %v", rm.Directories, tc.wantDirs)
			}
			if !strings.Contains(rm.Summary, tc.wantSub) {
				t.Errorf("Summary = %q, want substring %q", rm.Summary, tc.wantSub)
			}
			if len(rm.ExportedSymbols) != 0 || len(rm.TestTargets) != 0 {
				t.Errorf("expected no Go symbols/tests in %s repo, got syms=%d tests=%d",
					tc.name, len(rm.ExportedSymbols), len(rm.TestTargets))
			}
		})
	}
}

func TestExtractRepoMap_NoGoModAndTestdataOwning(t *testing.T) {
	t.Parallel()

	tree := sampleNoGoModTree()
	commits := []CommitRecord{
		{SHA: "1111111", Subject: "recent", Files: []string{"pkg/svc/testdata/in.json", "other.go"}},
		{SHA: "2222222", Subject: "older", Files: []string{"pkg/svc/testdata/in.json", "stale.go"}},
	}

	rm, err := ExtractRepoMap(context.Background(), ExtractRequest{
		Tree:              tree,
		OwningPaths:       []string{"pkg/svc/testdata/in.json"},
		Commits:           commits,
		MaxHistoryCommits: 1,
	})
	if err != nil {
		t.Fatalf("ExtractRepoMap without go.mod: %v", err)
	}
	if rm.LanguagePack != "generic" || rm.ScopedTestCommand != "go test ./pkg/svc/..." {
		t.Fatalf("unexpected Lang=%q ScopedCmd=%q", rm.LanguagePack, rm.ScopedTestCommand)
	}
	if len(rm.ADRs) != 1 || rm.ADRs[0].Title != "0009" {
		t.Fatalf("expected fallback ADR title 0009, got %+v", rm.ADRs)
	}
	if len(rm.CoChangedFiles) != 1 || rm.CoChangedFiles[0].Path != "other.go" {
		t.Fatalf("expected only first commit scanned due to MaxHistoryCommits=1, got %+v", rm.CoChangedFiles)
	}
}

func TestExtractRepoMap_EmptyOwningAndInvalidNodeJSON(t *testing.T) {
	t.Parallel()

	allMap, err := ExtractRepoMap(context.Background(), ExtractRequest{Tree: sampleNoGoModTree()})
	if err != nil {
		t.Fatalf("ExtractRepoMap empty owning paths: %v", err)
	}
	if len(allMap.CallSites) != 1 || allMap.CallSites[0].TargetPkg != "codec" || !strings.Contains(allMap.CallSites[0].Snippet, "Pair[int, string]") {
		t.Fatalf("expected generic v2 CallSite codec.Pair[int, string], got %+v", allMap.CallSites)
	}

	nodeErrMap, err := ExtractRepoMap(context.Background(), ExtractRequest{
		Tree: NewMemoryTreeReaderFromStrings(map[string]string{
			"package.json": "{not-valid-json",
		}),
	})
	if err != nil || nodeErrMap.LanguagePack != "node" {
		t.Fatalf("expected graceful invalid package.json fallback, got lang=%q err=%v", nodeErrMap.LanguagePack, err)
	}
}

func sampleNoGoModTree() *MemoryTreeReader {
	return NewMemoryTreeReaderFromStrings(map[string]string{
		"cmd/app/main.go": strings.Join([]string{
			"package main",
			"",
			"import (",
			`	_ "C"`,
			`	"github.com/acme/codec/v2"`,
			")",
			"",
			`func Run() { _ = codec.Pair[int, string](1, "a") }`,
		}, "\n"),
		"pkg/svc/svc_test.go":      "package svc\n",
		"pkg/svc/testdata/in.json": "{}",
		"docs/decisions/0009.md":   "## Context\n\nNo title header here.\n",
	})
}
