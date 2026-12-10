package agentspecs

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Priority constants define section retention order under constrained budgets.
// Lower values have higher retention priority.
const (
	PrioritySystem             = 10
	PriorityTaskContract       = 20
	PriorityAgentsMD           = 30
	PrioritySkills             = 40
	PriorityRepoMap            = 50
	PriorityADRs               = 60
	PriorityTestTargets        = 65
	PriorityExportedSymbols    = 70
	PriorityImportersCallSites = 75
	PriorityCoChange           = 80
)

const truncationSuffix = "\n... [truncated]"

// PromptSection represents a single named, priority-ranked section to pack under a budget.
type PromptSection struct {
	Name     string
	Priority int
	Order    int
	Content  string
	MaxCap   int
	Required bool
}

// PackResult describes the sections kept, truncated, and dropped during budget packing.
type PackResult struct {
	Included        []PromptSection
	DroppedSections []string
	Truncated       []string
	UsedBudget      int
}

// EstimateTokens deterministically estimates LLM token count using a ceiling 4-bytes/token rule.
func EstimateTokens(s string) int {
	return (len(s) + 3) / 4
}

// TruncateToTokens truncates text on a valid UTF-8 boundary so EstimateTokens(out) <= capLimit.
// It returns the resulting string and whether truncation occurred.
func TruncateToTokens(text string, capLimit int) (string, bool) {
	if capLimit <= 0 || EstimateTokens(text) <= capLimit {
		return text, false
	}
	maxBytes := capLimit * 4
	if maxBytes <= len(truncationSuffix)+16 {
		return trimValidUTF8(text, maxBytes), true
	}
	cutBudget := maxBytes - len(truncationSuffix)
	prefix := trimValidUTF8(text, cutBudget)
	if nl := strings.LastIndexByte(prefix, '\n'); nl > cutBudget/2 {
		prefix = prefix[:nl]
	}
	prefix = strings.TrimRight(prefix, "\n")
	if prefix == "" {
		return trimValidUTF8(text, maxBytes), true
	}
	return prefix + truncationSuffix, true
}

func trimValidUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

type rankedSection struct {
	section PromptSection
	cost    int
}

// PackSections enforces per-section MaxCap limits and packs non-empty sections by priority
// (lowest Priority first, preserving input order on ties) within budgetLimit (<= 0 means unlimited).
func PackSections(sections []PromptSection, budgetLimit int) PackResult {
	var res PackResult
	candidates := prepareRankedSections(sections, &res)
	slices.SortStableFunc(candidates, func(a, b rankedSection) int {
		return cmp.Compare(a.section.Priority, b.section.Priority)
	})

	for _, item := range candidates {
		if !item.section.Required && budgetLimit > 0 && res.UsedBudget+item.cost > budgetLimit {
			res.DroppedSections = append(res.DroppedSections, item.section.Name)
			continue
		}
		res.Included = append(res.Included, item.section)
		res.UsedBudget += item.cost
	}
	return res
}

func prepareRankedSections(sections []PromptSection, res *PackResult) []rankedSection {
	candidates := make([]rankedSection, 0, len(sections))
	for _, sec := range sections {
		if strings.TrimSpace(sec.Content) == "" {
			continue
		}
		if truncated, changed := TruncateToTokens(sec.Content, sec.MaxCap); changed {
			sec.Content = truncated
			res.Truncated = append(res.Truncated, sec.Name)
		}
		candidates = append(candidates, rankedSection{
			section: sec,
			cost:    EstimateTokens(sec.Content),
		})
	}
	return candidates
}
