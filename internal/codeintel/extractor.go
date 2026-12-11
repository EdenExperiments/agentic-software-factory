package codeintel

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/format"
	"go/parser"
	"go/token"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
)

const (
	maxADRSummaryLen  = 240
	maxDeclLen        = 120
	maxDocLineLen     = 200
	maxCallSnippetLen = 100
)

// BuildContext configures Go build-tag evaluation during pure AST extraction.
type BuildContext struct {
	GOOS   string
	GOARCH string
	Tags   []string
}

// ExtractRequest configures ExtractRepoMap for a target repository tree and task.
type ExtractRequest struct {
	Tree              TreeReader
	RootDir           string
	BaseSHA           string
	OwningPaths       []string
	HistorySource     CommitHistorySource
	Commits           []CommitRecord
	MaxHistoryCommits int
	CoChangeCap       int
	BuildContext      BuildContext
}

type repoTreeInventory struct {
	allFiles      []string
	fileSet       map[string]struct{}
	dirSet        map[string]struct{}
	directories   []string
	adrFiles      []string
	goProdFiles   []string
	goTestFiles   []string
	testdataByPkg map[string][]string
}

type importedSpec struct {
	localAlias       string
	hasExplicitAlias bool
	rawPath          string
	resolvedPath     string
	shortPkg         string
	isInternal       bool
	isStdlib         bool
}

type parsedGoFile struct {
	relPath string
	pkgDir  string
	pkgName string
	fset    *token.FileSet
	file    *ast.File
	imports []importedSpec
}

// ExtractRepoMap extracts pure repository intelligence (AGENTS.md, prioritized ADRs,
// directory/language summary, Go exported symbols, importers, syntactic call sites,
// scoped test targets, and $0 git co-change context) using TreeReader without invoking
// go/packages or os/exec.
func ExtractRepoMap(ctx context.Context, req ExtractRequest) (agentspecs.RepoMap, error) {
	if err := contextErr(ctx); err != nil {
		return agentspecs.RepoMap{}, err
	}
	reader, err := resolveTreeReader(req)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	inv, err := collectInventory(ctx, reader)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	langPack := detectLanguagePack(inv.fileSet)
	agentsMD, err := readOptionalFileText(ctx, reader, inv.fileSet, "AGENTS.md")
	if err != nil {
		return agentspecs.RepoMap{}, err
	}
	modulePath, err := readGoModModulePath(ctx, reader, inv.fileSet)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	buildCtx := normalizeBuildContext(req.BuildContext)
	parsedFiles, err := parseGoProdFiles(ctx, reader, inv.goProdFiles, modulePath, buildCtx)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}
	enrichInternalImports(parsedFiles)
	activeTestPkgs, err := findActiveTestPackages(ctx, reader, inv.goTestFiles, buildCtx)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	normOwning := normalizeOwningPatterns(req.OwningPaths)
	touchedPkgs := resolveTouchedPackages(normOwning, inv)
	relatedPkgs := resolveRelatedPackages(parsedFiles, touchedPkgs)

	adrs, err := extractPrioritizedADRs(ctx, reader, inv.adrFiles, normOwning, touchedPkgs)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	symbols := extractExportedSymbols(parsedFiles, normOwning, touchedPkgs, relatedPkgs)
	importers := extractPackageImporters(parsedFiles, normOwning, touchedPkgs, modulePath)
	callSites := extractSyntacticCallSites(parsedFiles, normOwning, touchedPkgs, relatedPkgs.importers, modulePath)
	testTargets, scopedCmd := buildTestTargets(activeTestPkgs, inv.testdataByPkg, normOwning, touchedPkgs)

	commits, err := resolveHistoryCommits(ctx, req)
	if err != nil {
		return agentspecs.RepoMap{}, err
	}
	coChanged, commitIdioms := ExtractCoChangeContext(req.OwningPaths, commits, req.CoChangeCap)

	summary, err := buildRepoSummary(ctx, reader, inv, langPack, modulePath, len(symbols))
	if err != nil {
		return agentspecs.RepoMap{}, err
	}

	return agentspecs.RepoMap{
		BaseSHA:           strings.TrimSpace(req.BaseSHA),
		LanguagePack:      langPack,
		Summary:           summary,
		Directories:       inv.directories,
		ExportedSymbols:   symbols,
		Importers:         importers,
		CallSites:         callSites,
		ADRs:              adrs,
		AgentsMD:          agentsMD,
		CoChangedFiles:    coChanged,
		CommitIdioms:      commitIdioms,
		TestTargets:       testTargets,
		ScopedTestCommand: scopedCmd,
	}, nil
}

func resolveTreeReader(req ExtractRequest) (TreeReader, error) {
	if req.Tree != nil {
		return req.Tree, nil
	}
	if strings.TrimSpace(req.RootDir) != "" {
		return OpenRootTreeReader(req.RootDir)
	}
	return nil, errors.New("extract request requires Tree or RootDir")
}

func collectInventory(ctx context.Context, reader TreeReader) (repoTreeInventory, error) {
	inv := repoTreeInventory{
		fileSet:       make(map[string]struct{}),
		dirSet:        make(map[string]struct{}),
		testdataByPkg: make(map[string][]string),
	}

	err := reader.WalkFiles(ctx, func(relPath string) error {
		norm, ok := normalizeTreeRelPath(relPath)
		if !ok || norm == ".git" || strings.HasPrefix(norm, ".git/") {
			return nil
		}
		if _, seen := inv.fileSet[norm]; seen {
			return nil
		}
		inv.fileSet[norm] = struct{}{}
		inv.allFiles = append(inv.allFiles, norm)
		classifyInventoryPath(norm, &inv, inv.dirSet)
		return nil
	})
	if err != nil {
		return repoTreeInventory{}, err
	}

	slices.Sort(inv.allFiles)
	slices.Sort(inv.adrFiles)
	slices.Sort(inv.goProdFiles)
	slices.Sort(inv.goTestFiles)

	inv.directories = make([]string, 0, len(inv.dirSet))
	for d := range inv.dirSet {
		inv.directories = append(inv.directories, d)
	}
	slices.Sort(inv.directories)
	if len(inv.directories) == 0 && len(inv.allFiles) > 0 {
		inv.directories = []string{"."}
	}
	for pkgDir, fixtures := range inv.testdataByPkg {
		slices.Sort(fixtures)
		inv.testdataByPkg[pkgDir] = fixtures
	}
	return inv, nil
}

func classifyInventoryPath(norm string, inv *repoTreeInventory, dirSet map[string]struct{}) {
	dir := path.Dir(norm)
	if dir != "." {
		dirSet[dir] = struct{}{}
	}
	if strings.HasPrefix(norm, "docs/decisions/") && strings.HasSuffix(norm, ".md") {
		inv.adrFiles = append(inv.adrFiles, norm)
	}
	if pkgDir, isTD := testdataOwnerPackage(norm); isTD {
		inv.testdataByPkg[pkgDir] = append(inv.testdataByPkg[pkgDir], norm)
		return
	}
	if strings.HasSuffix(norm, "_test.go") {
		inv.goTestFiles = append(inv.goTestFiles, norm)
		return
	}
	if strings.HasSuffix(norm, ".go") {
		inv.goProdFiles = append(inv.goProdFiles, norm)
	}
}

func testdataOwnerPackage(relPath string) (string, bool) {
	if strings.HasPrefix(relPath, "testdata/") {
		return ".", true
	}
	if idx := strings.Index(relPath, "/testdata/"); idx >= 0 {
		return relPath[:idx], true
	}
	return "", false
}

func detectLanguagePack(fileSet map[string]struct{}) string {
	switch {
	case hasInventoryFile(fileSet, "go.mod"):
		return "go"
	case hasInventoryFile(fileSet, "package.json"):
		return "node"
	case hasInventoryFile(fileSet, "pyproject.toml"):
		return "python"
	case hasInventoryFile(fileSet, "Cargo.toml"):
		return "rust"
	default:
		return "generic"
	}
}

func hasInventoryFile(fileSet map[string]struct{}, name string) bool {
	_, ok := fileSet[name]
	return ok
}

func readOptionalFileText(ctx context.Context, reader TreeReader, fileSet map[string]struct{}, relPath string) (string, error) {
	if !hasInventoryFile(fileSet, relPath) {
		return "", nil
	}
	raw, err := reader.ReadFile(ctx, relPath)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", relPath, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func readGoModModulePath(ctx context.Context, reader TreeReader, fileSet map[string]struct{}) (string, error) {
	raw, err := readOptionalFileText(ctx, reader, fileSet, "go.mod")
	if err != nil {
		return "", err
	}
	if raw == "" {
		return "", nil
	}
	return parseGoModModuleDirective(raw), nil
}

func parseGoModModuleDirective(content string) string {
	inModuleBlock := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := stripLineComment(rawLine)
		if line == "" {
			continue
		}
		if inModuleBlock {
			if strings.HasPrefix(line, ")") {
				inModuleBlock = false
				continue
			}
			return trimGoModToken(line)
		}
		if rest, ok := strings.CutPrefix(line, "module"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			val := strings.TrimSpace(rest)
			if val == "(" {
				inModuleBlock = true
				continue
			}
			return trimGoModToken(val)
		}
	}
	return ""
}

func stripLineComment(line string) string {
	if idx := strings.Index(line, "//"); idx >= 0 {
		line = line[:idx]
	}
	return strings.TrimSpace(line)
}

func trimGoModToken(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[0]
	if unquoted, err := strconv.Unquote(tok); err == nil {
		return unquoted
	}
	return tok
}

type scoredADR struct {
	doc   agentspecs.ADRDoc
	score int
}

func extractPrioritizedADRs(
	ctx context.Context,
	reader TreeReader,
	adrFiles []string,
	normOwning []string,
	touchedPkgs map[string]struct{},
) ([]agentspecs.ADRDoc, error) {
	if len(adrFiles) == 0 {
		return nil, nil
	}
	terms := buildADRRelevanceTerms(normOwning, touchedPkgs)
	scored := make([]scoredADR, 0, len(adrFiles))
	for _, p := range adrFiles {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		raw, err := reader.ReadFile(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("read ADR %q: %w", p, err)
		}
		text := string(raw)
		doc := parseADRMarkdown(p, text)
		scored = append(scored, scoredADR{
			doc:   doc,
			score: scoreADRRelevance(p, text, terms),
		})
	}
	slices.SortFunc(scored, func(a, b scoredADR) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.doc.Path, b.doc.Path)
	})
	out := make([]agentspecs.ADRDoc, len(scored))
	for i, item := range scored {
		out[i] = item.doc
	}
	return out, nil
}

func parseADRMarkdown(relPath, content string) agentspecs.ADRDoc {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var title, contextSummary, decisionSummary, section string

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if title == "" && strings.HasPrefix(line, "# ") {
			title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
			continue
		}
		if heading, isH2 := strings.CutPrefix(line, "## "); isH2 {
			section = strings.ToLower(strings.TrimSpace(heading))
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if section == "context" && contextSummary == "" {
			contextSummary = cleanMarkdownSummaryLine(line)
		} else if section == "decision" && decisionSummary == "" {
			decisionSummary = cleanMarkdownSummaryLine(line)
		}
	}

	if title == "" {
		title = strings.TrimSuffix(path.Base(relPath), ".md")
	}
	summary := combineADRSummary(contextSummary, decisionSummary)
	return agentspecs.ADRDoc{
		Path:    relPath,
		Title:   title,
		Summary: summary,
	}
}

func cleanMarkdownSummaryLine(line string) string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "- ")
	s = strings.TrimPrefix(s, "* ")
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			if i > 0 && i+1 < len(s) && s[i] == '.' && s[i+1] == ' ' {
				s = strings.TrimSpace(s[i+2:])
			}
			break
		}
	}
	return strings.TrimSpace(s)
}

func combineADRSummary(contextLine, decisionLine string) string {
	var combined string
	switch {
	case contextLine != "" && decisionLine != "":
		combined = contextLine + " Decision: " + decisionLine
	case contextLine != "":
		combined = contextLine
	default:
		combined = decisionLine
	}
	return compactSingleLine(combined, maxADRSummaryLen)
}

type adrTerm struct {
	needle string
	weight int
}

func buildADRRelevanceTerms(normOwning []string, touchedPkgs map[string]struct{}) []adrTerm {
	seen := make(map[string]int)
	addTerm := func(raw string, weight int) {
		k := strings.ToLower(strings.TrimSpace(raw))
		if len(k) < 3 || isGenericPathSegment(k) {
			return
		}
		if prev, ok := seen[k]; !ok || weight > prev {
			seen[k] = weight
		}
	}

	for _, pat := range normOwning {
		staticRoot := stripGlobSuffix(pat)
		addTerm(staticRoot, 10)
		for _, seg := range strings.Split(staticRoot, "/") {
			addTerm(seg, 3)
		}
	}
	for pkgDir := range touchedPkgs {
		if pkgDir != "." {
			addTerm(pkgDir, 10)
			for _, seg := range strings.Split(pkgDir, "/") {
				addTerm(seg, 3)
			}
		}
	}

	terms := make([]adrTerm, 0, len(seen))
	for needle, weight := range seen {
		terms = append(terms, adrTerm{needle: needle, weight: weight})
	}
	slices.SortFunc(terms, func(a, b adrTerm) int {
		return cmp.Compare(a.needle, b.needle)
	})
	return terms
}

func stripGlobSuffix(pattern string) string {
	idx := strings.IndexAny(pattern, "*?[")
	if idx < 0 {
		return pattern
	}
	return strings.TrimSuffix(pattern[:idx], "/")
}

func isGenericPathSegment(seg string) bool {
	switch seg {
	case "pkg", "internal", "cmd", "src", "docs", "test", "tests", "testdata":
		return true
	default:
		return false
	}
}

func scoreADRRelevance(relPath, content string, terms []adrTerm) int {
	if len(terms) == 0 {
		return 0
	}
	haystack := strings.ToLower(relPath + "\n" + content)
	score := 0
	for _, term := range terms {
		if strings.Contains(haystack, term.needle) {
			score += term.weight
		}
	}
	return score
}

func normalizeBuildContext(ctx BuildContext) BuildContext {
	goos := strings.ToLower(strings.TrimSpace(ctx.GOOS))
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.ToLower(strings.TrimSpace(ctx.GOARCH))
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	tags := make([]string, 0, len(ctx.Tags))
	for _, t := range ctx.Tags {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			tags = append(tags, trimmed)
		}
	}
	return BuildContext{GOOS: goos, GOARCH: goarch, Tags: tags}
}

func evalBuildConstraints(relPath string, src []byte, ctx BuildContext) bool {
	tagActive := buildTagEvaluator(ctx)
	if !goodOSArchFilename(relPath, tagActive) {
		return false
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, relPath, src, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		return false
	}
	goBuildLines, plusBuildLines := collectBuildConstraintLines(pf)
	if len(goBuildLines) > 0 {
		return evalConstraintLines(goBuildLines, tagActive)
	}
	if len(plusBuildLines) > 0 {
		return evalConstraintLines(plusBuildLines, tagActive)
	}
	return true
}

func collectBuildConstraintLines(pf *ast.File) (goBuildLines, plusBuildLines []string) {
	for _, cg := range pf.Comments {
		if cg.Pos() >= pf.Package {
			continue
		}
		for _, c := range cg.List {
			if constraint.IsGoBuild(c.Text) {
				goBuildLines = append(goBuildLines, c.Text)
			} else if constraint.IsPlusBuild(c.Text) {
				plusBuildLines = append(plusBuildLines, c.Text)
			}
		}
	}
	return goBuildLines, plusBuildLines
}

func goodOSArchFilename(relPath string, tagActive func(string) bool) bool {
	name, _, _ := strings.Cut(path.Base(relPath), ".")
	idx := strings.IndexByte(name, '_')
	if idx < 0 {
		return true
	}
	parts := strings.Split(name[idx+1:], "_")
	if n := len(parts); n > 0 && parts[n-1] == "test" {
		parts = parts[:n-1]
	}
	n := len(parts)
	if n >= 2 && isKnownOS(parts[n-2]) && isKnownArch(parts[n-1]) {
		return tagActive(parts[n-2]) && tagActive(parts[n-1])
	}
	if n >= 1 && (isKnownOS(parts[n-1]) || isKnownArch(parts[n-1])) {
		return tagActive(parts[n-1])
	}
	return true
}

func evalConstraintLines(lines []string, tagActive func(string) bool) bool {
	for _, line := range lines {
		expr, err := constraint.Parse(line)
		if err != nil || !expr.Eval(tagActive) {
			return false
		}
	}
	return true
}

func buildTagEvaluator(ctx BuildContext) func(string) bool {
	active := map[string]bool{
		ctx.GOOS:   true,
		ctx.GOARCH: true,
		"gc":       true,
	}
	applyPlatformImpliedTags(active, ctx.GOOS)
	for minor := 1; minor <= 27; minor++ {
		active[fmt.Sprintf("go1.%d", minor)] = true
	}
	for _, t := range ctx.Tags {
		active[t] = true
	}
	return func(tag string) bool {
		return active[tag]
	}
}

func applyPlatformImpliedTags(active map[string]bool, goos string) {
	if isUnixGOOS(goos) {
		active["unix"] = true
	}
	switch goos {
	case "android":
		active["linux"] = true
	case "illumos":
		active["solaris"] = true
	case "ios":
		active["darwin"] = true
	}
}

func isUnixGOOS(goos string) bool {
	switch goos {
	case "aix", "android", "darwin", "dragonfly", "freebsd",
		"hurd", "illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	default:
		return false
	}
}

func isKnownOS(s string) bool {
	switch s {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd",
		"illumos", "ios", "js", "linux", "nacl", "netbsd", "openbsd",
		"plan9", "solaris", "wasip1", "windows", "zos":
		return true
	default:
		return false
	}
}

func isKnownArch(s string) bool {
	switch s {
	case "386", "amd64", "amd64p32", "arm", "armbe", "arm64", "arm64be",
		"loong64", "mips", "mipsle", "mips64", "mips64le", "mips64p32",
		"mips64p32le", "ppc", "ppc64", "ppc64le", "riscv", "riscv64",
		"s390", "s390x", "sparc", "sparc64", "wasm":
		return true
	default:
		return false
	}
}

func parseGoProdFiles(
	ctx context.Context,
	reader TreeReader,
	goProdFiles []string,
	modulePath string,
	buildCtx BuildContext,
) ([]parsedGoFile, error) {
	if len(goProdFiles) == 0 {
		return nil, nil
	}
	parsed := make([]parsedGoFile, 0, len(goProdFiles))
	for _, relPath := range goProdFiles {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		src, err := reader.ReadFile(ctx, relPath)
		if err != nil {
			return nil, fmt.Errorf("read Go source %q: %w", relPath, err)
		}
		if !evalBuildConstraints(relPath, src, buildCtx) {
			continue
		}
		fset := token.NewFileSet()
		astFile, err := parser.ParseFile(fset, relPath, src, parser.ParseComments)
		if err != nil {
			continue
		}
		parsed = append(parsed, parsedGoFile{
			relPath: relPath,
			pkgDir:  path.Dir(relPath),
			pkgName: astFile.Name.Name,
			fset:    fset,
			file:    astFile,
			imports: resolveFileImports(astFile, modulePath),
		})
	}
	return parsed, nil
}

func enrichInternalImports(parsedFiles []parsedGoFile) {
	if len(parsedFiles) == 0 {
		return
	}
	pkgNamesByDir := make(map[string]string, len(parsedFiles))
	for _, pf := range parsedFiles {
		if _, exists := pkgNamesByDir[pf.pkgDir]; !exists && pf.pkgName != "" {
			pkgNamesByDir[pf.pkgDir] = pf.pkgName
		}
	}
	for i := range parsedFiles {
		for j := range parsedFiles[i].imports {
			imp := &parsedFiles[i].imports[j]
			if !imp.isInternal {
				continue
			}
			pkgName, ok := pkgNamesByDir[imp.resolvedPath]
			if !ok {
				continue
			}
			imp.shortPkg = pkgName
			if !imp.hasExplicitAlias {
				imp.localAlias = pkgName
			}
		}
	}
}

func findActiveTestPackages(
	ctx context.Context,
	reader TreeReader,
	goTestFiles []string,
	buildCtx BuildContext,
) ([]string, error) {
	if len(goTestFiles) == 0 {
		return nil, nil
	}
	pkgSet := make(map[string]struct{})
	for _, relPath := range goTestFiles {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		src, err := reader.ReadFile(ctx, relPath)
		if err != nil {
			return nil, fmt.Errorf("read Go test %q: %w", relPath, err)
		}
		if !evalBuildConstraints(relPath, src, buildCtx) {
			continue
		}
		pkgSet[path.Dir(relPath)] = struct{}{}
	}
	out := make([]string, 0, len(pkgSet))
	for pkgDir := range pkgSet {
		out = append(out, pkgDir)
	}
	slices.Sort(out)
	return out, nil
}

func resolveFileImports(astFile *ast.File, modulePath string) []importedSpec {
	specs := make([]importedSpec, 0, len(astFile.Imports))
	for _, imp := range astFile.Imports {
		rawPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || rawPath == "" {
			continue
		}
		resolved, isInternal := resolveImportPath(modulePath, rawPath)
		localAlias := defaultImportAlias(rawPath)
		hasExplicitAlias := imp.Name != nil
		if hasExplicitAlias {
			localAlias = imp.Name.Name
		}
		specs = append(specs, importedSpec{
			localAlias:       localAlias,
			hasExplicitAlias: hasExplicitAlias,
			rawPath:          rawPath,
			resolvedPath:     resolved,
			shortPkg:         defaultImportAlias(rawPath),
			isInternal:       isInternal,
			isStdlib:         isStdlibImport(rawPath),
		})
	}
	return specs
}

func resolveImportPath(modulePath, rawImport string) (string, bool) {
	if modulePath == "" {
		return rawImport, false
	}
	if rawImport == modulePath {
		return ".", true
	}
	if strings.HasPrefix(rawImport, modulePath+"/") {
		return strings.TrimPrefix(rawImport, modulePath+"/"), true
	}
	return rawImport, false
}

func defaultImportAlias(importPath string) string {
	base := path.Base(importPath)
	if isMajorVersionSegment(base) {
		parent := path.Dir(importPath)
		if parent != "." && parent != "/" {
			return path.Base(parent)
		}
	}
	if idx := strings.LastIndex(base, ".v"); idx > 0 && isAllDigits(base[idx+2:]) {
		return base[:idx]
	}
	return base
}

func isMajorVersionSegment(seg string) bool {
	return len(seg) >= 2 && seg[0] == 'v' && isAllDigits(seg[1:])
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isStdlibImport(importPath string) bool {
	if importPath == "C" {
		return true
	}
	firstSeg, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(firstSeg, ".")
}

func resolveTouchedPackages(normOwning []string, inv repoTreeInventory) map[string]struct{} {
	touched := make(map[string]struct{})
	if len(normOwning) == 0 {
		return touched
	}
	for _, relPath := range inv.allFiles {
		if matchesAnyOwningPattern(normOwning, relPath) {
			if pkgDir, isTD := testdataOwnerPackage(relPath); isTD {
				touched[pkgDir] = struct{}{}
				continue
			}
			touched[path.Dir(relPath)] = struct{}{}
		}
	}
	for _, pat := range normOwning {
		addTouchedPatternDir(touched, pat, inv)
	}
	return touched
}

func addTouchedPatternDir(touched map[string]struct{}, pat string, inv repoTreeInventory) {
	if pkgDir, isTD := testdataOwnerPackage(pat); isTD {
		if hasGoOrTestPackage(pkgDir, inv) {
			touched[pkgDir] = struct{}{}
		}
		return
	}
	if !strings.ContainsAny(pat, "*?[") && hasSetEntry(inv.dirSet, pat) {
		touched[pat] = struct{}{}
		return
	}
	dir := path.Dir(pat)
	if dir == "." {
		if (strings.HasSuffix(pat, ".go") || pat == "go.mod") && hasGoOrTestPackage(".", inv) {
			touched["."] = struct{}{}
		}
		return
	}
	if !strings.ContainsAny(dir, "*?[") && hasSetEntry(inv.dirSet, dir) {
		touched[dir] = struct{}{}
	}
}

func hasGoOrTestPackage(pkgDir string, inv repoTreeInventory) bool {
	for _, f := range inv.goProdFiles {
		if path.Dir(f) == pkgDir {
			return true
		}
	}
	for _, f := range inv.goTestFiles {
		if path.Dir(f) == pkgDir {
			return true
		}
	}
	return false
}

type relatedPkgSets struct {
	importers map[string]struct{}
	imported  map[string]struct{}
}

func resolveRelatedPackages(parsedFiles []parsedGoFile, touchedPkgs map[string]struct{}) relatedPkgSets {
	sets := relatedPkgSets{
		importers: make(map[string]struct{}),
		imported:  make(map[string]struct{}),
	}
	if len(touchedPkgs) == 0 {
		return sets
	}
	for _, pf := range parsedFiles {
		_, isTouched := touchedPkgs[pf.pkgDir]
		for _, imp := range pf.imports {
			if !imp.isInternal {
				continue
			}
			if _, targetTouched := touchedPkgs[imp.resolvedPath]; targetTouched && !isTouched {
				sets.importers[pf.pkgDir] = struct{}{}
			}
			if isTouched {
				sets.imported[imp.resolvedPath] = struct{}{}
			}
		}
	}
	return sets
}

type rankedSymbol struct {
	sym  agentspecs.ExportedSymbol
	rank int
}

func extractExportedSymbols(
	parsedFiles []parsedGoFile,
	normOwning []string,
	touchedPkgs map[string]struct{},
	related relatedPkgSets,
) []agentspecs.ExportedSymbol {
	var ranked []rankedSymbol
	for _, pf := range parsedFiles {
		tier := packageSymbolRank(pf.pkgDir, normOwning, touchedPkgs, related)
		for _, decl := range pf.file.Decls {
			for _, sym := range extractDeclSymbols(pf, decl) {
				ranked = append(ranked, rankedSymbol{sym: sym, rank: tier})
			}
		}
	}
	slices.SortFunc(ranked, func(a, b rankedSymbol) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		if c := cmp.Compare(a.sym.Package, b.sym.Package); c != 0 {
			return c
		}
		if c := cmp.Compare(a.sym.File, b.sym.File); c != 0 {
			return c
		}
		if c := cmp.Compare(a.sym.Kind, b.sym.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.sym.Name, b.sym.Name)
	})
	out := make([]agentspecs.ExportedSymbol, len(ranked))
	for i, item := range ranked {
		out[i] = item.sym
	}
	return out
}

func packageSymbolRank(pkgDir string, normOwning []string, touchedPkgs map[string]struct{}, related relatedPkgSets) int {
	if len(normOwning) == 0 {
		return 0
	}
	if _, ok := touchedPkgs[pkgDir]; ok {
		return 0
	}
	if _, ok := related.imported[pkgDir]; ok {
		return 1
	}
	if _, ok := related.importers[pkgDir]; ok {
		return 1
	}
	return 2
}

func extractDeclSymbols(pf parsedGoFile, decl ast.Decl) []agentspecs.ExportedSymbol {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if sym, ok := extractFuncSymbol(pf, d); ok {
			return []agentspecs.ExportedSymbol{sym}
		}
		return nil
	case *ast.GenDecl:
		return extractGenDeclSymbols(pf, d)
	default:
		return nil
	}
}

func extractFuncSymbol(pf parsedGoFile, fn *ast.FuncDecl) (agentspecs.ExportedSymbol, bool) {
	if fn == nil || fn.Name == nil || !fn.Name.IsExported() {
		return agentspecs.ExportedSymbol{}, false
	}
	kind := "func"
	name := fn.Name.Name
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recvName := receiverBaseName(fn.Recv.List[0].Type)
		if recvName == "" || !ast.IsExported(recvName) {
			return agentspecs.ExportedSymbol{}, false
		}
		kind = "method"
		name = recvName + "." + fn.Name.Name
	}

	declCopy := &ast.FuncDecl{
		Recv: fn.Recv,
		Name: fn.Name,
		Type: fn.Type,
	}
	return agentspecs.ExportedSymbol{
		Package: pf.pkgName,
		File:    pf.relPath,
		Name:    name,
		Kind:    kind,
		Decl:    formatASTSingleLine(pf.fset, declCopy, maxDeclLen),
		Doc:     firstDocSummaryLine(fn.Doc.Text()),
	}, true
}

func receiverBaseName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverBaseName(t.X)
	case *ast.IndexExpr:
		return receiverBaseName(t.X)
	case *ast.IndexListExpr:
		return receiverBaseName(t.X)
	case *ast.Ident:
		return t.Name
	default:
		return ""
	}
}

func extractGenDeclSymbols(pf parsedGoFile, gd *ast.GenDecl) []agentspecs.ExportedSymbol {
	if gd.Tok == token.TYPE {
		return extractTypeSymbols(pf, gd)
	}
	if gd.Tok == token.CONST || gd.Tok == token.VAR {
		return extractValueSymbols(pf, gd)
	}
	return nil
}

func extractTypeSymbols(pf parsedGoFile, gd *ast.GenDecl) []agentspecs.ExportedSymbol {
	var out []agentspecs.ExportedSymbol
	for _, spec := range gd.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || !ts.Name.IsExported() {
			continue
		}
		docText := ts.Doc.Text()
		if docText == "" && len(gd.Specs) == 1 {
			docText = gd.Doc.Text()
		}
		out = append(out, agentspecs.ExportedSymbol{
			Package: pf.pkgName,
			File:    pf.relPath,
			Name:    ts.Name.Name,
			Kind:    "type",
			Decl:    formatTypeDecl(pf.fset, ts),
			Doc:     firstDocSummaryLine(docText),
		})
	}
	return out
}

func formatTypeDecl(fset *token.FileSet, ts *ast.TypeSpec) string {
	shallow := &ast.GenDecl{
		Tok: token.TYPE,
		Specs: []ast.Spec{&ast.TypeSpec{
			Name:       ts.Name,
			TypeParams: ts.TypeParams,
			Assign:     ts.Assign,
			Type:       ts.Type,
		}},
	}
	formatted := formatASTSingleLine(fset, shallow, 0)
	if len(formatted) <= maxDeclLen {
		return formatted
	}
	typeParams := ""
	if ts.TypeParams != nil {
		typeParams = formatASTSingleLine(fset, ts.TypeParams, 0)
	}
	switch ts.Type.(type) {
	case *ast.StructType:
		return fmt.Sprintf("type %s%s struct { ... }", ts.Name.Name, typeParams)
	case *ast.InterfaceType:
		return fmt.Sprintf("type %s%s interface { ... }", ts.Name.Name, typeParams)
	default:
		return compactSingleLine(formatted, maxDeclLen)
	}
}

func extractValueSymbols(pf parsedGoFile, gd *ast.GenDecl) []agentspecs.ExportedSymbol {
	kind := "var"
	if gd.Tok == token.CONST {
		kind = "const"
	}
	var out []agentspecs.ExportedSymbol
	var prevType ast.Expr
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		effectiveType := vs.Type
		if gd.Tok == token.CONST {
			if len(vs.Values) > 0 {
				prevType = vs.Type
			} else if effectiveType == nil {
				effectiveType = prevType
			}
		}
		out = append(out, valueSpecSymbols(pf, gd, vs, effectiveType, kind)...)
	}
	return out
}

func valueSpecSymbols(
	pf parsedGoFile,
	gd *ast.GenDecl,
	vs *ast.ValueSpec,
	effectiveType ast.Expr,
	kind string,
) []agentspecs.ExportedSymbol {
	docText := vs.Doc.Text()
	if docText == "" && len(gd.Specs) == 1 {
		docText = gd.Doc.Text()
	}
	docLine := firstDocSummaryLine(docText)

	var out []agentspecs.ExportedSymbol
	for idx, ident := range vs.Names {
		if !ident.IsExported() {
			continue
		}
		var val ast.Expr
		if idx < len(vs.Values) {
			val = vs.Values[idx]
		}
		singleSpec := &ast.GenDecl{
			Tok: gd.Tok,
			Specs: []ast.Spec{&ast.ValueSpec{
				Names:  []*ast.Ident{ident},
				Type:   effectiveType,
				Values: singleExprSlice(val),
			}},
		}
		out = append(out, agentspecs.ExportedSymbol{
			Package: pf.pkgName,
			File:    pf.relPath,
			Name:    ident.Name,
			Kind:    kind,
			Decl:    formatASTSingleLine(pf.fset, singleSpec, maxDeclLen),
			Doc:     docLine,
		})
	}
	return out
}

func singleExprSlice(e ast.Expr) []ast.Expr {
	if e == nil {
		return nil
	}
	return []ast.Expr{e}
}

func formatASTSingleLine(fset *token.FileSet, node any, maxChars int) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return ""
	}
	return compactSingleLine(buf.String(), maxChars)
}

func firstDocSummaryLine(docText string) string {
	for _, raw := range strings.Split(strings.ReplaceAll(docText, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return compactSingleLine(trimmed, maxDocLineLen)
		}
	}
	return ""
}

func extractPackageImporters(
	parsedFiles []parsedGoFile,
	normOwning []string,
	touchedPkgs map[string]struct{},
	modulePath string,
) []agentspecs.PackageImporter {
	hasInternalAny := hasAnyInternalImport(parsedFiles)
	seen := make(map[agentspecs.PackageImporter]struct{})
	var importers []agentspecs.PackageImporter

	for _, pf := range parsedFiles {
		for _, imp := range pf.imports {
			if !shouldIncludeImporter(pf.pkgDir, imp, normOwning, touchedPkgs, modulePath, hasInternalAny) {
				continue
			}
			rec := agentspecs.PackageImporter{
				ImporterPkg: pf.pkgDir,
				ImportedPkg: imp.resolvedPath,
				File:        pf.relPath,
			}
			if _, exists := seen[rec]; exists {
				continue
			}
			seen[rec] = struct{}{}
			importers = append(importers, rec)
		}
	}

	slices.SortFunc(importers, func(a, b agentspecs.PackageImporter) int {
		if c := cmp.Compare(a.ImporterPkg, b.ImporterPkg); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ImportedPkg, b.ImportedPkg); c != 0 {
			return c
		}
		return cmp.Compare(a.File, b.File)
	})
	return importers
}

func hasAnyInternalImport(parsedFiles []parsedGoFile) bool {
	for _, pf := range parsedFiles {
		for _, imp := range pf.imports {
			if imp.isInternal {
				return true
			}
		}
	}
	return false
}

func shouldIncludeImporter(
	pkgDir string,
	imp importedSpec,
	normOwning []string,
	touchedPkgs map[string]struct{},
	modulePath string,
	hasInternalAny bool,
) bool {
	if len(normOwning) > 0 {
		_, importerTouched := touchedPkgs[pkgDir]
		_, importedTouched := touchedPkgs[imp.resolvedPath]
		if importerTouched {
			return modulePath == "" || imp.isInternal || !imp.isStdlib
		}
		return imp.isInternal && importedTouched
	}
	if modulePath == "" {
		return true
	}
	if imp.isInternal {
		return true
	}
	return !hasInternalAny && !imp.isStdlib
}

type callSiteKey struct {
	file      string
	line      int
	callerPkg string
	targetPkg string
	symbol    string
}

func extractSyntacticCallSites(
	parsedFiles []parsedGoFile,
	normOwning []string,
	touchedPkgs map[string]struct{},
	importingPkgs map[string]struct{},
	modulePath string,
) []agentspecs.CallSite {
	hasInternalAny := hasAnyInternalImport(parsedFiles)
	seen := make(map[callSiteKey]struct{})
	var calls []agentspecs.CallSite

	for _, pf := range parsedFiles {
		inTouched := hasSetEntry(touchedPkgs, pf.pkgDir)
		inImporting := hasSetEntry(importingPkgs, pf.pkgDir)
		if len(normOwning) > 0 && !inTouched && !inImporting {
			continue
		}
		aliases := buildFileCallAliasMap(pf.imports, normOwning, touchedPkgs, inTouched, modulePath, hasInternalAny)
		if len(aliases) == 0 {
			continue
		}
		fileCalls := scanFileCallSites(pf, aliases, seen)
		calls = append(calls, fileCalls...)
	}

	slices.SortFunc(calls, func(a, b agentspecs.CallSite) int {
		if c := cmp.Compare(a.File, b.File); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.TargetPkg, b.TargetPkg); c != 0 {
			return c
		}
		return cmp.Compare(a.Symbol, b.Symbol)
	})
	return calls
}

func buildFileCallAliasMap(
	imports []importedSpec,
	normOwning []string,
	touchedPkgs map[string]struct{},
	inTouched bool,
	modulePath string,
	hasInternalAny bool,
) map[string]importedSpec {
	aliases := make(map[string]importedSpec)
	for _, imp := range imports {
		if imp.localAlias == "" || imp.localAlias == "_" || imp.localAlias == "." {
			continue
		}
		if !shouldIncludeCallTarget(imp, normOwning, touchedPkgs, inTouched, modulePath, hasInternalAny) {
			continue
		}
		aliases[imp.localAlias] = imp
	}
	return aliases
}

func shouldIncludeCallTarget(
	imp importedSpec,
	normOwning []string,
	touchedPkgs map[string]struct{},
	inTouched bool,
	modulePath string,
	hasInternalAny bool,
) bool {
	if len(normOwning) > 0 {
		if !inTouched {
			return imp.isInternal && hasSetEntry(touchedPkgs, imp.resolvedPath)
		}
		return modulePath == "" || imp.isInternal || !imp.isStdlib
	}
	if modulePath == "" {
		return true
	}
	if imp.isInternal {
		return true
	}
	return !hasInternalAny && !imp.isStdlib
}

func scanFileCallSites(
	pf parsedGoFile,
	aliases map[string]importedSpec,
	seen map[callSiteKey]struct{},
) []agentspecs.CallSite {
	var out []agentspecs.CallSite
	var stack []ast.Node

	ast.Inspect(pf.file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)

		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Obj != nil || !sel.Sel.IsExported() {
			return true
		}
		target, exists := aliases[ident.Name]
		if !exists {
			return true
		}
		line := pf.fset.Position(sel.Pos()).Line
		key := callSiteKey{
			file:      pf.relPath,
			line:      line,
			callerPkg: pf.pkgName,
			targetPkg: target.shortPkg,
			symbol:    sel.Sel.Name,
		}
		if _, dup := seen[key]; dup {
			return true
		}
		seen[key] = struct{}{}

		snippet := formatCallSnippet(pf.fset, sel, enclosingCallExpr(stack, sel))
		out = append(out, agentspecs.CallSite{
			File:      pf.relPath,
			Line:      line,
			CallerPkg: pf.pkgName,
			TargetPkg: target.shortPkg,
			Symbol:    sel.Sel.Name,
			Snippet:   snippet,
		})
		return true
	})
	return out
}

func enclosingCallExpr(stack []ast.Node, sel *ast.SelectorExpr) *ast.CallExpr {
	if len(stack) < 2 {
		return nil
	}
	if call, ok := stack[len(stack)-2].(*ast.CallExpr); ok && call.Fun == sel {
		return call
	}
	if len(stack) >= 3 && isTypeArgNode(stack[len(stack)-2], sel) {
		if call, ok := stack[len(stack)-3].(*ast.CallExpr); ok && call.Fun == stack[len(stack)-2] {
			return call
		}
	}
	return nil
}

func isTypeArgNode(n ast.Node, sel *ast.SelectorExpr) bool {
	switch expr := n.(type) {
	case *ast.IndexExpr:
		return expr.X == sel
	case *ast.IndexListExpr:
		return expr.X == sel
	default:
		return false
	}
}

func formatCallSnippet(fset *token.FileSet, sel *ast.SelectorExpr, call *ast.CallExpr) string {
	var node any = sel
	if call != nil {
		node = call
	}
	return formatASTSingleLine(fset, node, maxCallSnippetLen)
}

func buildTestTargets(
	activeTestPkgs []string,
	testdataByPkg map[string][]string,
	normOwning []string,
	touchedPkgs map[string]struct{},
) ([]agentspecs.TestTarget, string) {
	if len(activeTestPkgs) == 0 {
		return nil, ""
	}
	var targets []agentspecs.TestTarget
	var scopedPatterns []string

	for _, pkgDir := range activeTestPkgs {
		if len(normOwning) > 0 && !hasSetEntry(touchedPkgs, pkgDir) && !packageMatchesOwning(normOwning, pkgDir, testdataByPkg[pkgDir]) {
			continue
		}
		pkgRef, pkgPattern := formatScopedTestPattern(pkgDir)
		targets = append(targets, agentspecs.TestTarget{
			Package:  pkgRef,
			Command:  "go test " + pkgPattern,
			Fixtures: slices.Clone(testdataByPkg[pkgDir]),
		})
		scopedPatterns = append(scopedPatterns, pkgPattern)
	}
	if len(targets) == 0 {
		return nil, ""
	}
	return targets, "go test " + strings.Join(scopedPatterns, " ")
}

func packageMatchesOwning(normOwning []string, pkgDir string, fixtures []string) bool {
	if pkgDir == "." {
		if matchesAnyOwningPattern(normOwning, "x_test.go") {
			return true
		}
	} else if matchesAnyOwningPattern(normOwning, pkgDir) || matchesAnyOwningPattern(normOwning, pkgDir+"/x_test.go") {
		return true
	}
	for _, f := range fixtures {
		if matchesAnyOwningPattern(normOwning, f) {
			return true
		}
	}
	return false
}

func formatScopedTestPattern(pkgDir string) (pkgRef, pkgPattern string) {
	if pkgDir == "." {
		return ".", "./..."
	}
	return "./" + pkgDir, "./" + pkgDir + "/..."
}

func resolveHistoryCommits(ctx context.Context, req ExtractRequest) ([]CommitRecord, error) {
	limit := req.MaxHistoryCommits
	if limit <= 0 {
		limit = DefaultMaxHistoryCommits
	}
	if len(req.Commits) > 0 {
		if limit < len(req.Commits) {
			return req.Commits[:limit], nil
		}
		return req.Commits, nil
	}
	if req.HistorySource == nil {
		return nil, nil
	}
	return req.HistorySource.RecentCommits(ctx, limit)
}

func buildRepoSummary(
	ctx context.Context,
	reader TreeReader,
	inv repoTreeInventory,
	langPack string,
	modulePath string,
	symbolCount int,
) (string, error) {
	manifests := collectKeyManifests(inv.fileSet)
	dirCount := len(inv.directories)
	fileCount := len(inv.allFiles)

	if langPack == "go" {
		if modulePath != "" {
			return fmt.Sprintf("Go module %s: %d directories, %d files, %d exported symbols.",
				modulePath, dirCount, fileCount, symbolCount), nil
		}
		return fmt.Sprintf("Go repository: %d directories, %d files, %d exported symbols.",
			dirCount, fileCount, symbolCount), nil
	}

	manifestDesc := strings.Join(manifests, ", ")
	if manifestDesc == "" {
		manifestDesc = "none"
	}
	meta, err := extractNonGoManifestNote(ctx, reader, inv.fileSet, langPack)
	if err != nil {
		return "", err
	}
	base := fmt.Sprintf("Repository (%s): %d directories, %d files; manifests: %s.",
		langPack, dirCount, fileCount, manifestDesc)
	if meta != "" {
		return base + " " + meta, nil
	}
	return base, nil
}

func collectKeyManifests(fileSet map[string]struct{}) []string {
	candidates := []string{
		"go.mod", "package.json", "tsconfig.json", "pyproject.toml",
		"requirements.txt", "Cargo.toml", "Makefile", "AGENTS.md",
	}
	var found []string
	for _, name := range candidates {
		if hasInventoryFile(fileSet, name) {
			found = append(found, name)
		}
	}
	return found
}

func extractNonGoManifestNote(
	ctx context.Context,
	reader TreeReader,
	fileSet map[string]struct{},
	langPack string,
) (string, error) {
	switch langPack {
	case "node":
		return summarizePackageJSON(ctx, reader, fileSet)
	case "python":
		return summarizeTOMLPackageName(ctx, reader, fileSet, "pyproject.toml")
	case "rust":
		return summarizeTOMLPackageName(ctx, reader, fileSet, "Cargo.toml")
	default:
		return "", nil
	}
}

func summarizePackageJSON(ctx context.Context, reader TreeReader, fileSet map[string]struct{}) (string, error) {
	raw, err := readOptionalFileText(ctx, reader, fileSet, "package.json")
	if err != nil || raw == "" {
		return "", err
	}
	var pkg struct {
		Name    string            `json:"name"`
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal([]byte(raw), &pkg) != nil {
		return "", nil
	}
	var parts []string
	if name := strings.TrimSpace(pkg.Name); name != "" {
		parts = append(parts, "package="+name)
	}
	if len(pkg.Scripts) > 0 {
		keys := make([]string, 0, len(pkg.Scripts))
		for k := range pkg.Scripts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if len(keys) > 6 {
			keys = keys[:6]
		}
		parts = append(parts, "scripts=["+strings.Join(keys, ",")+"]")
	}
	return strings.Join(parts, " "), nil
}

func summarizeTOMLPackageName(
	ctx context.Context,
	reader TreeReader,
	fileSet map[string]struct{},
	manifest string,
) (string, error) {
	raw, err := readOptionalFileText(ctx, reader, fileSet, manifest)
	if err != nil || raw == "" {
		return "", err
	}
	inTargetSection := false
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if sec, isSec := parseTOMLSectionHeader(trimmed); isSec {
			inTargetSection = sec == "project" || sec == "package"
			continue
		}
		if !inTargetSection {
			continue
		}
		if key, val, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(key) == "name" {
			if name := parseTOMLStringValue(val); name != "" {
				return "package=" + name, nil
			}
		}
	}
	return "", nil
}

func parseTOMLSectionHeader(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	end := strings.IndexByte(trimmed, ']')
	if end <= 1 {
		return "", true
	}
	return strings.TrimSpace(trimmed[1:end]), true
}

func parseTOMLStringValue(raw string) string {
	val := strings.TrimSpace(raw)
	if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
		q := val[0]
		if end := strings.IndexByte(val[1:], q); end >= 0 {
			return strings.TrimSpace(val[1 : 1+end])
		}
	}
	if idx := strings.IndexByte(val, '#'); idx >= 0 {
		val = val[:idx]
	}
	return strings.Trim(strings.TrimSpace(val), `"'`)
}

func hasSetEntry(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}
