package reviewengine

import (
	"context"
	"errors"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// RefHEAD is the default git ref for verifying HEAD file snapshots.
	RefHEAD = "HEAD"
	// DefaultGroundingLineTolerance is the default +/- line search window for evidence quotes.
	DefaultGroundingLineTolerance = 5
)

// FileSnapshotReader provides pure, read-only access to repository file snapshots
// at a git ref (e.g. HEAD or base_sha). Tier-1 implementations back this with
// os.OpenRoot / git cat-file.
type FileSnapshotReader interface {
	ReadFile(ctx context.Context, ref, filePath string) ([]byte, error)
}

// GroundingConfig configures deterministic $0 finding verification.
type GroundingConfig struct {
	HeadRef        string
	BaseRef        string
	LineTolerance  int
	TouchedFiles   []string
	TouchedSymbols []string
}

// DroppedFinding records a finding removed by the $0 grounding verifier and why.
type DroppedFinding struct {
	Finding Finding `json:"finding"`
	Reason  string  `json:"reason"`
}

// GroundingResult holds the grounded findings to pass to the Critic and dropped hallucinations.
type GroundingResult struct {
	Grounded []Finding        `json:"grounded"`
	Dropped  []DroppedFinding `json:"dropped,omitempty"`
}

type snapshotCache struct {
	reader FileSnapshotReader
	data   map[string]cachedSnapshot
}

type cachedSnapshot struct {
	lines []string
	raw   string
	err   error
}

func (c *snapshotCache) get(ctx context.Context, ref, filePath string) (cachedSnapshot, error) {
	key := ref + "\x00" + filePath
	if snap, ok := c.data[key]; ok {
		return snap, snap.err
	}
	content, err := c.reader.ReadFile(ctx, ref, filePath)
	if err != nil {
		snap := cachedSnapshot{err: err}
		c.data[key] = snap
		return snap, err
	}
	norm := strings.ReplaceAll(string(content), "\r\n", "\n")
	snap := cachedSnapshot{
		lines: strings.Split(norm, "\n"),
		raw:   norm,
	}
	c.data[key] = snap
	return snap, nil
}

// VerifyGrounding deterministically verifies every raw finding at $0 LLM cost
// against HEAD (and base_sha for deleted-line findings or doc/ADR omission paths).
// Ungrounded findings are dropped with a machine-readable reason.
func VerifyGrounding(
	ctx context.Context,
	reader FileSnapshotReader,
	findings []Finding,
	cfg GroundingConfig,
) (GroundingResult, error) {
	if ctx == nil {
		return GroundingResult{}, errors.New("verify grounding: context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return GroundingResult{}, err
	}
	if reader == nil {
		return GroundingResult{}, errors.New("verify grounding: reader must not be nil")
	}

	headRef := strings.TrimSpace(cfg.HeadRef)
	if headRef == "" {
		headRef = RefHEAD
	}
	tol := cfg.LineTolerance
	if tol <= 0 {
		tol = DefaultGroundingLineTolerance
	}
	touchedFiles := buildNormalizedSet(cfg.TouchedFiles)
	touchedSymbols := buildLowerSet(cfg.TouchedSymbols)

	cache := &snapshotCache{reader: reader, data: make(map[string]cachedSnapshot)}
	v := &groundingVerifier{
		cache:          cache,
		headRef:        headRef,
		baseRef:        strings.TrimSpace(cfg.BaseRef),
		tol:            tol,
		touchedFiles:   touchedFiles,
		touchedSymbols: touchedSymbols,
	}

	res := GroundingResult{Grounded: make([]Finding, 0, len(findings))}
	for _, f := range findings {
		if err := ctx.Err(); err != nil {
			return GroundingResult{}, err
		}
		if reason := v.verifyOne(ctx, f); reason != "" {
			res.Dropped = append(res.Dropped, DroppedFinding{Finding: f, Reason: reason})
			continue
		}
		if f.FindingType == "" {
			f.FindingType = FindingTypeDefect
		}
		res.Grounded = append(res.Grounded, f)
	}
	return res, nil
}

type groundingVerifier struct {
	cache          *snapshotCache
	headRef        string
	baseRef        string
	tol            int
	touchedFiles   map[string]bool
	touchedSymbols map[string]bool
}

func (v *groundingVerifier) verifyOne(ctx context.Context, f Finding) string {
	normPath, ok := sanitizeSnapshotPath(f.File)
	if !ok {
		return "invalid_path"
	}
	ft := f.FindingType
	if ft == "" {
		ft = FindingTypeDefect
	}
	switch ft {
	case FindingTypeDefect:
		return v.verifyDefect(ctx, normPath, f)
	case FindingTypeOmission:
		return v.verifyOmission(ctx, normPath, f)
	default:
		return "invalid_finding_type"
	}
}

func (v *groundingVerifier) verifyDefect(ctx context.Context, normPath string, f Finding) string {
	quote := strings.TrimSpace(f.EvidenceQuote)
	if quote == "" {
		return "missing_evidence_quote"
	}
	if f.Line <= 0 {
		return "line_out_of_range"
	}

	headSnap, headErr := v.cache.get(ctx, v.headRef, normPath)
	if headErr == nil {
		if matchesWindow(headSnap.lines, f.Line, v.tol, quote) {
			return ""
		}
	}
	if v.baseRef != "" {
		baseSnap, baseErr := v.cache.get(ctx, v.baseRef, normPath)
		if baseErr == nil {
			if matchesWindow(baseSnap.lines, f.Line, v.tol, quote) {
				return ""
			}
			return "quote_mismatch"
		}
	}
	if headErr != nil {
		return "file_not_found"
	}
	if f.Line > len(headSnap.lines) {
		return "line_out_of_range"
	}
	return "quote_mismatch"
}

func (v *groundingVerifier) verifyOmission(ctx context.Context, normPath string, f Finding) string {
	if f.Line < 0 {
		return "line_out_of_range"
	}
	if reason, handled := v.verifyBaseDocOmission(ctx, normPath, f); handled {
		return reason
	}
	headSnap, err := v.cache.get(ctx, v.headRef, normPath)
	if err != nil {
		return "file_not_found"
	}
	return v.verifyHeadOmission(normPath, f, headSnap)
}

func (v *groundingVerifier) verifyBaseDocOmission(ctx context.Context, normPath string, f Finding) (string, bool) {
	if f.Line != 0 || v.baseRef == "" || !isDocOrADRPath(normPath) {
		return "", false
	}
	baseSnap, err := v.cache.get(ctx, v.baseRef, normPath)
	if err != nil {
		return "", false
	}
	if sym := strings.TrimSpace(f.Symbol); sym != "" && !v.symbolVerified(baseSnap.raw, sym) {
		return "symbol_not_found", true
	}
	return "", true
}

func (v *groundingVerifier) verifyHeadOmission(normPath string, f Finding, headSnap cachedSnapshot) string {
	if len(v.touchedFiles) > 0 && !v.touchedFiles[normPath] {
		return "omission_file_not_touched"
	}
	if f.Line > 0 && f.Line > len(headSnap.lines) {
		return "line_out_of_range"
	}
	if sym := strings.TrimSpace(f.Symbol); sym != "" && !v.symbolVerified(headSnap.raw, sym) {
		return "symbol_not_found"
	}
	if quote := strings.TrimSpace(f.EvidenceQuote); quote != "" && f.Line > 0 {
		if !matchesWindow(headSnap.lines, f.Line, v.tol, quote) {
			return "quote_mismatch"
		}
	}
	return ""
}

func isDocOrADRPath(normPath string) bool {
	return fileMatchesAny(normPath, docFreshnessPatterns)
}

func (v *groundingVerifier) symbolVerified(fileContent, sym string) bool {
	if len(v.touchedSymbols) > 0 && v.touchedSymbols[strings.ToLower(sym)] {
		return true
	}
	return strings.Contains(fileContent, sym)
}

func matchesWindow(lines []string, targetLine, tol int, quote string) bool {
	if len(lines) == 0 || targetLine <= 0 {
		return false
	}
	if targetLine > len(lines)+tol {
		return false
	}
	start := max(1, targetLine-tol)
	end := min(len(lines), targetLine+tol)
	if start > end {
		return false
	}
	window := normalizeWhitespace(strings.Join(lines[start-1:end], "\n"))
	needle := normalizeWhitespace(quote)
	if needle == "" {
		return false
	}
	return strings.Contains(window, needle)
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func sanitizeSnapshotPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", false
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") {
		return "", false
	}
	if strings.Contains(trimmed, "..") {
		for _, seg := range strings.Split(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
			if seg == ".." {
				return "", false
			}
		}
	}
	norm := workflow.NormalizeOwningPath(trimmed)
	if norm == "" {
		return "", false
	}
	return norm, true
}

func buildNormalizedSet(paths []string) map[string]bool {
	if len(paths) == 0 {
		return nil
	}
	out := make(map[string]bool, len(paths))
	for _, p := range paths {
		if norm := workflow.NormalizeOwningPath(p); norm != "" {
			out[norm] = true
		}
	}
	return out
}

func buildLowerSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for _, s := range items {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			out[t] = true
		}
	}
	return out
}
