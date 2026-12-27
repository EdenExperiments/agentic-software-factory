package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// ContractMode identifies the task issue contract validation mode.
type ContractMode string

const (
	// ContractModeForm enforces the structured GitHub Issue Form sections.
	ContractModeForm ContractMode = "form"
	// ContractModeStrict is an alias for strict structured Issue Form enforcement.
	ContractModeStrict ContractMode = "strict"
	// ContractModeLightweight allows concise natural-language issues enriched by Pre-Write Triage.
	ContractModeLightweight ContractMode = "lightweight"
)

var defaultAllowedChangeLabels = []string{
	"change:feat",
	"change:fix",
	"change:chore",
	"change:refactor",
	"change:test",
	"change:docs",
}

var (
	headingPattern = regexp.MustCompile(`^(?:#{2,3})\s+(.+?)\s*$`)
	acPattern      = regexp.MustCompile(`^(?:[-*]\s*|\d+\.\s*)?(AC-\d+)\s*[:.\-]\s*(.+)$`)
	blockerPattern = regexp.MustCompile(`(?i)(?:blocked\s+by\s+)?(?:([a-z0-9_.-]+/[a-z0-9_.-]+))?#(\d+)`)
	nonSlugPattern = regexp.MustCompile(`[^a-z0-9]+`)
)

// AcceptanceCriterion represents a numbered acceptance criterion (AC-1..N).
type AcceptanceCriterion struct {
	ID   string
	Text string
}

// ContractBlockerRef represents a parsed `blocked by` issue reference from the issue body.
type ContractBlockerRef struct {
	Repo        string // empty means same repository
	IssueNumber int
}

// TaskContract holds the parsed and validated Task issue contract.
type TaskContract struct {
	Mode               ContractMode
	ChangeLabel        string
	ChangeType         string
	Summary            string
	OwningPaths        []string
	AcceptanceCriteria []AcceptanceCriterion
	Verification       []string
	OutOfScope         []string
	BlockedBy          []ContractBlockerRef
}

// ContractOptions configures Task issue contract parsing.
// Fields mirror config.IssueContractConfig and are wired directly from it.
type ContractOptions struct {
	Mode                ContractMode
	RequiredSections    []string
	AllowedChangeLabels []string
}

// ContractOptionsFromConfig converts config.IssueContractConfig into ContractOptions.
func ContractOptionsFromConfig(cfg config.IssueContractConfig) ContractOptions {
	return ContractOptions{
		Mode:                ContractMode(cfg.Mode),
		RequiredSections:    cfg.RequiredSections,
		AllowedChangeLabels: cfg.AllowedChangeLabels,
	}
}

// SnapshotHash computes the canonical SHA-256 hex digest of an issue's (title + body)
// for TOCTOU verification.
func SnapshotHash(title, body string) string {
	sum := sha256.Sum256([]byte(title + "\n" + body))
	return hex.EncodeToString(sum[:])
}

// BuildBranchName formats the canonical `<change-type>/<task-num>-<slug>` branch name.
func BuildBranchName(taskNum int, changeType, title string) string {
	ct := strings.TrimSpace(changeType)
	if ct == "" {
		ct = "task"
	}
	slug := slugifyTitle(title)
	if slug == "" {
		slug = "task"
	}
	return fmt.Sprintf("%s/%d-%s", ct, taskNum, slug)
}

func slugifyTitle(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = strings.TrimPrefix(s, "[task]:")
	s = strings.TrimPrefix(s, "[feature]:")
	s = nonSlugPattern.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "-")
	}
	return s
}

// ParseTaskContract parses and validates a GitHub issue body and labels according to opts.
func ParseTaskContract(body string, labels []string, opts ContractOptions) (*TaskContract, error) {
	mode := normalizeContractMode(opts.Mode)
	if err := validateContractMode(mode); err != nil {
		return nil, err
	}

	changeLabel, changeType, err := resolveChangeLabel(labels, opts.AllowedChangeLabels)
	if err != nil {
		return nil, err
	}

	sections := splitMarkdownSections(body)
	contract := &TaskContract{
		Mode:        mode,
		ChangeLabel: changeLabel,
		ChangeType:  changeType,
	}

	if mode == ContractModeLightweight {
		return parseLightweightContract(contract, body, sections)
	}
	return parseStructuredContract(contract, sections, opts.RequiredSections)
}

func normalizeContractMode(mode ContractMode) ContractMode {
	if mode == "" {
		return ContractModeForm
	}
	return ContractMode(strings.ToLower(strings.TrimSpace(string(mode))))
}

func validateContractMode(mode ContractMode) error {
	switch mode {
	case ContractModeForm, ContractModeStrict, ContractModeLightweight:
		return nil
	default:
		return NewWorkflowError(ErrorClassDeterministicGate, "contract_invalid_mode", fmt.Sprintf("unsupported issue_contract.mode %q", mode), nil)
	}
}

func resolveChangeLabel(labels, allowed []string) (string, string, error) {
	if len(allowed) == 0 {
		allowed = defaultAllowedChangeLabels
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, lbl := range allowed {
		allowedSet[strings.ToLower(strings.TrimSpace(lbl))] = struct{}{}
	}

	var matched []string
	for _, raw := range labels {
		lbl := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := allowedSet[lbl]; ok {
			matched = append(matched, lbl)
			continue
		}
		if strings.HasPrefix(lbl, "change:") {
			return "", "", NewWorkflowError(ErrorClassDeterministicGate, "contract_disallowed_change_label", fmt.Sprintf("label %q is not in allowed_change_labels", raw), nil)
		}
	}

	if len(matched) == 0 {
		return "", "", NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_change_label", "issue must have exactly one allowed change:* label", nil)
	}
	if len(matched) > 1 {
		return "", "", NewWorkflowError(ErrorClassDeterministicGate, "contract_multiple_change_labels", fmt.Sprintf("issue has multiple change:* labels: %s", strings.Join(matched, ", ")), nil)
	}
	ct := strings.TrimPrefix(matched[0], "change:")
	return matched[0], ct, nil
}

func parseLightweightContract(contract *TaskContract, body string, sections map[string]string) (*TaskContract, error) {
	summary := strings.TrimSpace(sections["summary"])
	if summary == "" {
		summary = strings.TrimSpace(body)
	}
	if summary == "" {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_empty_body", "lightweight issue body must not be empty", nil)
	}
	contract.Summary = summary
	contract.OwningPaths = parseOwningPathsSection(sections["scope_owning_paths"])
	contract.AcceptanceCriteria = parseACSection(sections["acceptance_criteria"])
	contract.Verification = parseListOrCommands(sections["verification"])
	contract.OutOfScope = parseListOrCommands(sections["out_of_scope"])
	contract.BlockedBy = parseBlockedBySection(sections["blocked_by"])
	return contract, nil
}

func parseStructuredContract(contract *TaskContract, sections map[string]string, required []string) (*TaskContract, error) {
	if err := checkRequiredSections(sections, required); err != nil {
		return nil, err
	}

	contract.Summary = strings.TrimSpace(sections["summary"])
	if contract.Summary == "" {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_summary", "Summary section is required and must be non-empty", nil)
	}

	contract.OwningPaths = parseOwningPathsSection(sections["scope_owning_paths"])
	if len(contract.OwningPaths) == 0 {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_owning_paths", "Scope & Owning Paths section must list at least one owning_paths entry", nil)
	}

	contract.AcceptanceCriteria = parseACSection(sections["acceptance_criteria"])
	if len(contract.AcceptanceCriteria) == 0 {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_ac", "Acceptance Criteria section must include numbered AC-1..N items", nil)
	}

	contract.Verification = parseListOrCommands(sections["verification"])
	if len(contract.Verification) == 0 {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_verification", "Verification section must include at least one verification command", nil)
	}

	contract.OutOfScope = parseListOrCommands(sections["out_of_scope"])
	if len(contract.OutOfScope) == 0 {
		return nil, NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_out_of_scope", "Out of Scope section must be non-empty", nil)
	}

	contract.BlockedBy = parseBlockedBySection(sections["blocked_by"])
	return contract, nil
}

func checkRequiredSections(sections map[string]string, required []string) error {
	for _, req := range required {
		key := canonicalSectionKey(req)
		if key == "" {
			continue
		}
		if strings.TrimSpace(sections[key]) == "" {
			return NewWorkflowError(ErrorClassDeterministicGate, "contract_missing_section", fmt.Sprintf("required section %q is missing or empty", req), nil)
		}
	}
	return nil
}

func splitMarkdownSections(body string) map[string]string {
	sections := make(map[string]string)
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var currentKey string
	var buf []string
	flush := func() {
		if currentKey != "" {
			sections[currentKey] = strings.TrimSpace(strings.Join(buf, "\n"))
		}
	}

	for _, line := range lines {
		if m := headingPattern.FindStringSubmatch(line); m != nil {
			if key := canonicalSectionKey(m[1]); key != "" {
				flush()
				currentKey = key
				buf = nil
				continue
			}
		}
		if currentKey != "" {
			buf = append(buf, line)
		}
	}
	flush()
	return sections
}

var sectionKeyAliases = map[string]string{
	"summary":               "summary",
	"goal":                  "summary",
	"scope_owning_paths":    "scope_owning_paths",
	"scope & owning paths":  "scope_owning_paths",
	"owning paths":          "scope_owning_paths",
	"owning_paths":          "scope_owning_paths",
	"acceptance_criteria":   "acceptance_criteria",
	"acceptance criteria":   "acceptance_criteria",
	"verification":          "verification",
	"verification command":  "verification",
	"verification commands": "verification",
	"out_of_scope":          "out_of_scope",
	"out of scope":          "out_of_scope",
}

func canonicalSectionKey(heading string) string {
	h := strings.ToLower(strings.TrimSpace(heading))
	if key, ok := sectionKeyAliases[h]; ok {
		return key
	}
	if strings.HasPrefix(h, "summary /") {
		return "summary"
	}
	if strings.HasPrefix(h, "blocked_by") || strings.HasPrefix(h, "blocked by") {
		return "blocked_by"
	}
	return ""
}

func parseOwningPathsSection(raw string) []string {
	items := parseListOrCommands(raw)
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, item := range items {
		norm := NormalizeOwningPath(item)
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

func parseACSection(raw string) []AcceptanceCriterion {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []AcceptanceCriterion
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if m := acPattern.FindStringSubmatch(trimmed); m != nil {
			text := strings.TrimSpace(m[2])
			if text != "" {
				out = append(out, AcceptanceCriterion{ID: strings.ToUpper(m[1]), Text: text})
			}
		}
	}
	return out
}

func parseListOrCommands(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "```") {
			continue
		}
		if isNoResponseSentinel(trimmed) {
			continue
		}
		trimmed = strings.TrimPrefix(trimmed, "- ")
		trimmed = strings.TrimPrefix(trimmed, "* ")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isNoResponseSentinel(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "_No response_")
}

func parseBlockedBySection(raw string) []ContractBlockerRef {
	if strings.TrimSpace(raw) == "" || isNoResponseSentinel(raw) {
		return nil
	}
	matches := blockerPattern.FindAllStringSubmatch(raw, -1)
	var out []ContractBlockerRef
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		num, err := strconv.Atoi(m[2])
		if err != nil || num <= 0 {
			continue
		}
		repo := strings.TrimSpace(m[1])
		key := fmt.Sprintf("%s#%d", repo, num)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, ContractBlockerRef{Repo: repo, IssueNumber: num})
	}
	return out
}
