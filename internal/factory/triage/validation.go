package triage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const synthesizedSpecSchemaVersion = "1"

var acIDPattern = regexp.MustCompile(`^AC-([1-9]\d*)$`)

type rawPreWriteTriageResponse struct {
	Decision            *string  `json:"decision"`
	AmbiguityReasons    []string `json:"ambiguity_reasons"`
	ClarifyingQuestions []string `json:"clarifying_questions"`
	PredictedPaths      []string `json:"predicted_paths"`
	RiskTier            *string  `json:"risk_tier"`
	RiskReasons         []string `json:"risk_reasons"`
	Summary             *string  `json:"summary"`
}

type rawAcceptanceCriterion struct {
	ID   *string `json:"id"`
	Text *string `json:"text"`
}

type rawLightweightResponse struct {
	Decision            *string                  `json:"decision"`
	OwningPaths         []string                 `json:"owning_paths"`
	AcceptanceCriteria  []rawAcceptanceCriterion `json:"acceptance_criteria"`
	Verify              []string                 `json:"verify"`
	OutOfScope          []string                 `json:"out_of_scope"`
	RiskTier            *string                  `json:"risk_tier"`
	RiskReasons         []string                 `json:"risk_reasons"`
	ClarifyingQuestions []string                 `json:"clarifying_questions"`
	Summary             *string                  `json:"summary"`
}

func normalizeMode(raw string) string {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return agentspecs.TriageModeForm
	}
	return mode
}

func isSupportedMode(mode string) bool {
	switch mode {
	case agentspecs.TriageModeForm, agentspecs.TriageModeStrict, agentspecs.TriageModeLightweight:
		return true
	default:
		return false
	}
}

func riskRank(raw string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RiskLow:
		return 1, true
	case RiskMedium:
		return 2, true
	case RiskHigh:
		return 3, true
	case RiskCritical:
		return 4, true
	default:
		return 0, false
	}
}

func normalizeRiskTier(raw string) (string, bool) {
	tier := strings.ToLower(strings.TrimSpace(raw))
	_, ok := riskRank(tier)
	if !ok {
		return "", false
	}
	return tier, true
}

func riskAtLeast(risk, floor string) bool {
	rRank, rOK := riskRank(risk)
	if !rOK {
		return true
	}
	fRank, fOK := riskRank(floor)
	if !fOK {
		return rRank >= 2
	}
	return rRank >= fRank
}

func maxRiskTier(a, b string) string {
	aNorm, aOK := normalizeRiskTier(a)
	bNorm, bOK := normalizeRiskTier(b)
	if !aOK {
		return bNorm
	}
	if !bOK {
		return aNorm
	}
	ar, _ := riskRank(aNorm)
	br, _ := riskRank(bNorm)
	if br > ar {
		return bNorm
	}
	return aNorm
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: response must be a JSON object", ErrMalformedResponse)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing content after JSON object", ErrMalformedResponse)
	}
	return nil
}

func validateDecisionRiskSummary(decision, riskTier, summary *string, missingArray bool) error {
	if decision == nil || riskTier == nil || summary == nil {
		return fmt.Errorf("%w: missing required scalar fields", ErrMalformedResponse)
	}
	if missingArray {
		return fmt.Errorf("%w: missing required array fields", ErrMalformedResponse)
	}
	d := strings.ToLower(strings.TrimSpace(*decision))
	if d != string(DecisionProceed) && d != string(DecisionNeedsHumanInput) {
		return fmt.Errorf("%w: invalid decision %q", ErrMalformedResponse, *decision)
	}
	if _, ok := normalizeRiskTier(*riskTier); !ok {
		return fmt.Errorf("%w: invalid risk_tier %q", ErrMalformedResponse, *riskTier)
	}
	if strings.TrimSpace(*summary) == "" {
		return fmt.Errorf("%w: summary must not be empty", ErrMalformedResponse)
	}
	return nil
}

func decodePreWriteTriageResponse(raw json.RawMessage) (rawPreWriteTriageResponse, error) {
	var parsed rawPreWriteTriageResponse
	if err := decodeStrictJSON(raw, &parsed); err != nil {
		return rawPreWriteTriageResponse{}, err
	}
	missingArray := parsed.AmbiguityReasons == nil || parsed.ClarifyingQuestions == nil ||
		parsed.PredictedPaths == nil || parsed.RiskReasons == nil
	if err := validateDecisionRiskSummary(parsed.Decision, parsed.RiskTier, parsed.Summary, missingArray); err != nil {
		return rawPreWriteTriageResponse{}, err
	}
	return parsed, nil
}

func decodeLightweightResponse(raw json.RawMessage) (rawLightweightResponse, error) {
	var parsed rawLightweightResponse
	if err := decodeStrictJSON(raw, &parsed); err != nil {
		return rawLightweightResponse{}, err
	}
	missingArray := parsed.OwningPaths == nil || parsed.AcceptanceCriteria == nil || parsed.Verify == nil ||
		parsed.OutOfScope == nil || parsed.RiskReasons == nil || parsed.ClarifyingQuestions == nil
	if err := validateDecisionRiskSummary(parsed.Decision, parsed.RiskTier, parsed.Summary, missingArray); err != nil {
		return rawLightweightResponse{}, err
	}
	return parsed, nil
}

// EffectiveProtectedPaths merges built-in config.DefaultProtectedPaths() with
// repository-configured protected_paths, normalized and deduplicated.
func EffectiveProtectedPaths(repoPatterns []string) []string {
	defaults := config.DefaultProtectedPaths()
	seen := make(map[string]struct{}, len(defaults)+len(repoPatterns))
	out := make([]string, 0, len(defaults)+len(repoPatterns))
	for _, list := range [][]string{defaults, repoPatterns} {
		for _, raw := range list {
			norm := workflow.NormalizeOwningPath(raw)
			if norm == "" {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// FindProtectedPathViolation returns any proposed owning_paths entries that are
// invalid, unbounded root globs, or intersect protected patterns.
func FindProtectedPathViolation(owningPaths, protectedPatterns []string) (rejected []string, err error) {
	for _, raw := range owningPaths {
		norm := workflow.NormalizeOwningPath(raw)
		if norm == "" {
			return []string{raw}, fmt.Errorf("%w: invalid owning path %q", ErrInvalidContract, raw)
		}
		if isUnboundedRootGlob(norm) {
			rejected = append(rejected, norm)
			continue
		}
		for _, prot := range protectedPatterns {
			if owningPatternTouchesProtected(norm, prot) {
				rejected = append(rejected, norm)
				break
			}
		}
	}
	if len(rejected) > 0 {
		slices.Sort(rejected)
		rejected = slices.Compact(rejected)
		return rejected, fmt.Errorf("%w: %s", ErrProtectedPathViolation, strings.Join(rejected, ", "))
	}
	return nil, nil
}

func isUnboundedRootGlob(norm string) bool {
	switch norm {
	case "*", "**", "**/*", "**/**":
		return true
	}
	return strings.HasPrefix(norm, "**/") && !strings.Contains(strings.TrimPrefix(norm, "**/"), "/") && strings.ContainsAny(strings.TrimPrefix(norm, "**/"), "*?[")
}

func owningPatternTouchesProtected(normOwning, normProt string) bool {
	if matchesProtectedPattern(normProt, normOwning) {
		return true
	}
	if matchesProtectedPattern(normOwning, normProt) {
		return true
	}
	// Handle patterns like "**/build.rs" without falsely rejecting unrelated packages like "pkg/**".
	if strings.HasPrefix(normProt, "**/") {
		suffix := strings.TrimPrefix(normProt, "**/")
		if normOwning == suffix || strings.HasSuffix(normOwning, "/"+suffix) {
			return true
		}
		return false
	}
	ownRoot := staticGlobRoot(normOwning)
	protRoot := staticGlobRoot(normProt)
	if ownRoot == "" || protRoot == "" {
		return false
	}
	return hasSegPrefix(ownRoot, protRoot) || hasSegPrefix(protRoot, ownRoot)
}

func matchesProtectedPattern(normPat, normFile string) bool {
	if workflow.MatchesOwningPath(normPat, normFile) {
		return true
	}
	// Mirror internal/factory/gate: handle root wildcard patterns like ".semgrep*" or ".env*"
	// matching files inside ".semgrep/rules.yml" or ".env/local".
	if !strings.Contains(normPat, "/") && strings.HasSuffix(normPat, "*") {
		firstSeg, _, hasSlash := strings.Cut(normFile, "/")
		if hasSlash && workflow.MatchesOwningPath(normPat, firstSeg) {
			return true
		}
	}
	return false
}

func staticGlobRoot(pattern string) string {
	idx := strings.IndexAny(pattern, "*?[")
	if idx < 0 {
		return pattern
	}
	prefix := pattern[:idx]
	slash := strings.LastIndex(prefix, "/")
	if slash < 0 {
		return ""
	}
	return prefix[:slash]
}

func hasSegPrefix(candidate, prefix string) bool {
	return candidate == prefix || strings.HasPrefix(candidate, prefix+"/")
}

func validateAndNormalizeEnrichedSpec(
	parsed rawLightweightResponse,
	req Request,
	issueSnapshotHash string,
	effectiveRisk string,
) (contract *workflow.TaskContract, spec SynthesizedSpec, specJSON []byte, snapshotHash string, rejected []string, err error) {
	owning, badPaths, err := normalizeAndValidateOwningPaths(parsed.OwningPaths, EffectiveProtectedPaths(req.ProtectedPaths))
	if err != nil {
		return nil, SynthesizedSpec{}, nil, "", badPaths, err
	}

	acs, err := normalizeAndValidateACs(parsed.AcceptanceCriteria)
	if err != nil {
		return nil, SynthesizedSpec{}, nil, "", nil, err
	}

	verify := normalizeUniqueSorted(parsed.Verify)
	if len(verify) == 0 {
		return nil, SynthesizedSpec{}, nil, "", nil, fmt.Errorf("%w: enriched verify list must not be empty", ErrInvalidContract)
	}

	outOfScope := normalizeUniqueSorted(parsed.OutOfScope)
	if len(outOfScope) == 0 {
		return nil, SynthesizedSpec{}, nil, "", nil, fmt.Errorf("%w: enriched out_of_scope list must not be empty", ErrInvalidContract)
	}

	summary := strings.TrimSpace(*parsed.Summary)
	contract = &workflow.TaskContract{
		Mode:               workflow.ContractModeLightweight,
		ChangeLabel:        strings.TrimSpace(req.Task.ChangeLabel),
		ChangeType:         strings.TrimSpace(req.Task.ChangeType),
		Summary:            summary,
		OwningPaths:        slices.Clone(owning),
		AcceptanceCriteria: slices.Clone(acs),
		Verification:       slices.Clone(verify),
		OutOfScope:         slices.Clone(outOfScope),
	}

	spec = SynthesizedSpec{
		SchemaVersion:      synthesizedSpecSchemaVersion,
		BaseSHA:            strings.TrimSpace(req.RepoMap.BaseSHA),
		IssueSnapshotHash:  issueSnapshotHash,
		ChangeLabel:        contract.ChangeLabel,
		ChangeType:         contract.ChangeType,
		Summary:            summary,
		OwningPaths:        slices.Clone(owning),
		AcceptanceCriteria: slices.Clone(acs),
		Verify:             slices.Clone(verify),
		OutOfScope:         slices.Clone(outOfScope),
		RiskTier:           effectiveRisk,
		RiskReasons:        normalizeUniqueTrimmed(parsed.RiskReasons),
	}

	specJSON, err = json.Marshal(spec)
	if err != nil {
		return nil, SynthesizedSpec{}, nil, "", nil, fmt.Errorf("marshal synthesized spec: %w", err)
	}
	snapshotHash, err = EnrichedSpecSnapshotHash(issueSnapshotHash, spec.BaseSHA, contract, effectiveRisk)
	if err != nil {
		return nil, SynthesizedSpec{}, nil, "", nil, err
	}
	return contract, spec, specJSON, snapshotHash, nil, nil
}

func normalizeAndValidateOwningPaths(rawPaths, protectedPatterns []string) ([]string, []string, error) {
	if len(rawPaths) == 0 {
		return nil, nil, fmt.Errorf("%w: enriched owning_paths must not be empty", ErrInvalidContract)
	}
	if rejected, err := FindProtectedPathViolation(rawPaths, protectedPatterns); err != nil {
		return nil, rejected, err
	}
	seen := make(map[string]struct{}, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		norm := workflow.NormalizeOwningPath(raw)
		if norm == "" {
			return nil, []string{raw}, fmt.Errorf("%w: invalid owning path %q", ErrInvalidContract, raw)
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("%w: enriched owning_paths must not be empty", ErrInvalidContract)
	}
	slices.Sort(out)
	return out, nil, nil
}

func normalizeAndValidateACs(raw []rawAcceptanceCriterion) ([]workflow.AcceptanceCriterion, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: enriched acceptance_criteria must not be empty", ErrInvalidContract)
	}
	type numberedAC struct {
		num int
		ac  workflow.AcceptanceCriterion
	}
	seen := make(map[int]struct{}, len(raw))
	items := make([]numberedAC, 0, len(raw))
	for _, item := range raw {
		if item.ID == nil || item.Text == nil {
			return nil, fmt.Errorf("%w: acceptance criterion missing id or text", ErrMalformedResponse)
		}
		id := strings.ToUpper(strings.TrimSpace(*item.ID))
		m := acIDPattern.FindStringSubmatch(id)
		if m == nil {
			return nil, fmt.Errorf("%w: invalid acceptance criterion id %q (expected AC-1..N)", ErrInvalidContract, *item.ID)
		}
		num, err := strconv.Atoi(m[1])
		if err != nil || num <= 0 {
			return nil, fmt.Errorf("%w: invalid acceptance criterion id %q", ErrInvalidContract, *item.ID)
		}
		if _, dup := seen[num]; dup {
			return nil, fmt.Errorf("%w: duplicate acceptance criterion id %q", ErrInvalidContract, id)
		}
		text := strings.TrimSpace(*item.Text)
		if text == "" {
			return nil, fmt.Errorf("%w: acceptance criterion %s text must not be empty", ErrInvalidContract, id)
		}
		seen[num] = struct{}{}
		items = append(items, numberedAC{num: num, ac: workflow.AcceptanceCriterion{ID: id, Text: text}})
	}
	slices.SortFunc(items, func(a, b numberedAC) int {
		return a.num - b.num
	})
	out := make([]workflow.AcceptanceCriterion, len(items))
	for i, item := range items {
		out[i] = item.ac
	}
	return out, nil
}

// EnrichedSpecSnapshotHash computes a deterministic SHA-256 hex digest binding
// an issue snapshot hash, base SHA, risk tier, and normalized enriched TaskContract
// so /factory approve locks the exact approved proposal.
func EnrichedSpecSnapshotHash(issueSnapshotHash, baseSHA string, contract *workflow.TaskContract, riskTier string) (string, error) {
	if contract == nil {
		return "", fmt.Errorf("%w: contract must not be nil", ErrInvalidContract)
	}
	normRisk, ok := normalizeRiskTier(riskTier)
	if !ok {
		return "", fmt.Errorf("%w: invalid risk_tier %q", ErrInvalidContract, riskTier)
	}
	owning := normalizeUniqueSortedPaths(contract.OwningPaths)
	verify := normalizeUniqueSorted(contract.Verification)
	outOfScope := normalizeUniqueSorted(contract.OutOfScope)
	acs := slices.Clone(contract.AcceptanceCriteria)
	slices.SortFunc(acs, func(a, b workflow.AcceptanceCriterion) int {
		na := acSortKey(a.ID)
		nb := acSortKey(b.ID)
		if na != nb {
			return na - nb
		}
		return strings.Compare(strings.ToUpper(strings.TrimSpace(a.ID)), strings.ToUpper(strings.TrimSpace(b.ID)))
	})
	for i := range acs {
		acs[i].ID = strings.ToUpper(strings.TrimSpace(acs[i].ID))
		acs[i].Text = strings.TrimSpace(acs[i].Text)
	}

	canonical := struct {
		SchemaVersion      string                         `json:"schema_version"`
		IssueSnapshotHash  string                         `json:"issue_snapshot_hash"`
		BaseSHA            string                         `json:"base_sha"`
		ChangeLabel        string                         `json:"change_label"`
		ChangeType         string                         `json:"change_type"`
		Summary            string                         `json:"summary"`
		OwningPaths        []string                       `json:"owning_paths"`
		AcceptanceCriteria []workflow.AcceptanceCriterion `json:"acceptance_criteria"`
		Verify             []string                       `json:"verify"`
		OutOfScope         []string                       `json:"out_of_scope"`
		RiskTier           string                         `json:"risk_tier"`
	}{
		SchemaVersion:      synthesizedSpecSchemaVersion,
		IssueSnapshotHash:  strings.TrimSpace(issueSnapshotHash),
		BaseSHA:            strings.TrimSpace(baseSHA),
		ChangeLabel:        strings.TrimSpace(contract.ChangeLabel),
		ChangeType:         strings.TrimSpace(contract.ChangeType),
		Summary:            strings.TrimSpace(contract.Summary),
		OwningPaths:        owning,
		AcceptanceCriteria: acs,
		Verify:             verify,
		OutOfScope:         outOfScope,
		RiskTier:           normRisk,
	}
	payload, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("marshal canonical snapshot: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func acSortKey(id string) int {
	m := acIDPattern.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(id)))
	if m == nil {
		return int(^uint(0) >> 1)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return n
}

func normalizeUniquePaths(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, p := range raw {
		norm := workflow.NormalizeOwningPath(p)
		if norm == "" {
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

func normalizeUniqueSortedPaths(raw []string) []string {
	out := normalizeUniquePaths(raw)
	slices.Sort(out)
	return out
}

func normalizeUniqueTrimmed(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, s := range raw {
		t := strings.TrimSpace(s)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func normalizeUniqueSorted(raw []string) []string {
	out := normalizeUniqueTrimmed(raw)
	slices.Sort(out)
	return out
}

func formatPreWriteClarificationSummary(summary string, reasons, questions []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(summary))
	if len(reasons) > 0 {
		b.WriteString("\n\nAmbiguity reasons:")
		for _, r := range reasons {
			b.WriteString("\n- ")
			b.WriteString(r)
		}
	}
	if len(questions) > 0 {
		b.WriteString("\n\nPlease clarify:")
		for _, q := range questions {
			b.WriteString("\n- ")
			b.WriteString(q)
		}
	}
	return b.String()
}

func formatProposalClarificationSummary(spec SynthesizedSpec, snapshotHash string, questions []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Lightweight task enriched (risk_tier=%s) and paused for `/factory approve`.", spec.RiskTier)
	if len(spec.RiskReasons) > 0 {
		b.WriteString("\nRisk reasons: ")
		b.WriteString(strings.Join(spec.RiskReasons, "; "))
	}
	if spec.Summary != "" {
		b.WriteString("\nSummary: ")
		b.WriteString(spec.Summary)
	}
	b.WriteString("\n\nProposed `owning_paths`:")
	for _, p := range spec.OwningPaths {
		b.WriteString("\n- `")
		b.WriteString(p)
		b.WriteString("`")
	}
	b.WriteString("\n\nProposed acceptance criteria:")
	for _, ac := range spec.AcceptanceCriteria {
		fmt.Fprintf(&b, "\n- **%s:** %s", ac.ID, ac.Text)
	}
	b.WriteString("\n\nVerification:")
	for _, cmd := range spec.Verify {
		b.WriteString("\n- `")
		b.WriteString(cmd)
		b.WriteString("`")
	}
	b.WriteString("\n\nOut of scope:")
	for _, item := range spec.OutOfScope {
		b.WriteString("\n- ")
		b.WriteString(item)
	}
	if len(questions) > 0 {
		b.WriteString("\n\nOpen questions:")
		for _, q := range questions {
			b.WriteString("\n- ")
			b.WriteString(q)
		}
	}
	fmt.Fprintf(&b, "\n\nProposal snapshot hash: `%s`\nReply `/factory approve` to lock these `owning_paths` and proceed, or `/factory stop` to cancel.", snapshotHash)
	return b.String()
}
