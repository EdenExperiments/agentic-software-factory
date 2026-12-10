package agentspecs

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"gopkg.in/yaml.v3"
)

type skillFrontmatter struct {
	Name           string   `yaml:"name"`
	Description    string   `yaml:"description"`
	AppliesToTiers []string `yaml:"applies_to_tiers"`
	AppliesToLanes []string `yaml:"applies_to_lanes"`
}

// ParseSkillMarkdown parses a SKILL.md document with YAML frontmatter (--- ... ---),
// validates known frontmatter fields and tier/lane enums, computes EstimateTokens(body),
// and rejects skills exceeding MaxSkillTokens (2000).
func ParseSkillMarkdown(raw string) (SkillDoc, error) {
	fmText, body, err := splitFrontmatter(raw)
	if err != nil {
		return SkillDoc{}, err
	}

	var fm skillFrontmatter
	if err := decodeSkillFrontmatter(fmText, &fm); err != nil {
		return SkillDoc{}, err
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		return SkillDoc{}, errors.New("skill frontmatter missing required \"name\"")
	}
	tiers, err := normalizeAndValidateTiers(fm.AppliesToTiers)
	if err != nil {
		return SkillDoc{}, err
	}
	lanes, err := normalizeAndValidateLanes(fm.AppliesToLanes)
	if err != nil {
		return SkillDoc{}, err
	}

	cleanBody := strings.TrimSpace(body)
	estCount := EstimateTokens(cleanBody)
	if estCount > MaxSkillTokens {
		return SkillDoc{}, fmt.Errorf("skill %q exceeds %d-token ceiling (estimated %d)", name, MaxSkillTokens, estCount)
	}

	return SkillDoc{
		Name:           name,
		Description:    strings.TrimSpace(fm.Description),
		AppliesToTiers: tiers,
		AppliesToLanes: lanes,
		Body:           cleanBody,
		TokenCount:     estCount,
	}, nil
}

func splitFrontmatter(raw string) (string, string, error) {
	normalized := strings.TrimPrefix(raw, "\uFEFF")
	normalized = strings.ReplaceAll(normalized, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed != "---" {
			return "", "", errors.New("skill markdown missing opening YAML frontmatter \"---\"")
		}
		start = i
		break
	}
	if start < 0 {
		return "", "", errors.New("skill markdown is empty")
	}

	for j := start + 1; j < len(lines); j++ {
		if strings.TrimSpace(lines[j]) == "---" {
			fmText := strings.Join(lines[start+1:j], "\n")
			body := strings.Join(lines[j+1:], "\n")
			return fmText, body, nil
		}
	}
	return "", "", errors.New("skill markdown has unterminated YAML frontmatter")
}

func decodeSkillFrontmatter(fmText string, dst *skillFrontmatter) error {
	dec := yaml.NewDecoder(strings.NewReader(fmText))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("skill YAML frontmatter must not be empty")
		}
		return fmt.Errorf("decode skill frontmatter: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing YAML document in skill frontmatter")
		}
		return fmt.Errorf("trailing skill frontmatter YAML: %w", err)
	}
	return nil
}

func normalizeAndValidateTiers(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		norm := NormalizeModelTier(entry)
		if !IsValidModelTier(norm) {
			return nil, fmt.Errorf("invalid applies_to_tiers value %q", entry)
		}
		key := string(norm)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

func normalizeAndValidateLanes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		norm := config.Lane(strings.ToLower(strings.TrimSpace(entry)))
		if !config.IsValidLane(norm) {
			return nil, fmt.Errorf("invalid applies_to_lanes value %q", entry)
		}
		key := string(norm)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

// FilterSkills deterministically filters SkillDocs by include/exclude lists,
// applies_to_tiers (empty matches all tiers), and applies_to_lanes (empty matches all lanes),
// returning matches in stable name-sorted order.
func FilterSkills(docs []SkillDoc, tier ModelTier, lane config.Lane, include, exclude []string) []SkillDoc {
	includeSet := normalizeNameSet(include)
	excludeSet := normalizeNameSet(exclude)
	normTier := NormalizeModelTier(string(tier))
	normLane := config.Lane(strings.ToLower(strings.TrimSpace(string(lane))))

	var matched []SkillDoc
	for _, doc := range docs {
		if !skillMatches(doc, normTier, normLane, includeSet, excludeSet) {
			continue
		}
		cloned := doc
		cloned.AppliesToTiers = slices.Clone(doc.AppliesToTiers)
		cloned.AppliesToLanes = slices.Clone(doc.AppliesToLanes)
		matched = append(matched, cloned)
	}

	slices.SortStableFunc(matched, func(a, b SkillDoc) int {
		la := strings.ToLower(strings.TrimSpace(a.Name))
		lb := strings.ToLower(strings.TrimSpace(b.Name))
		if cmp := strings.Compare(la, lb); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Name, b.Name)
	})
	return matched
}

func skillMatches(
	doc SkillDoc,
	normTier ModelTier,
	normLane config.Lane,
	includeSet, excludeSet map[string]struct{},
) bool {
	key := strings.ToLower(strings.TrimSpace(doc.Name))
	if key == "" {
		return false
	}
	if _, excluded := excludeSet[key]; excluded {
		return false
	}
	if len(includeSet) > 0 {
		if _, included := includeSet[key]; !included {
			return false
		}
	}
	if normTier != "" && !matchesStringFilter(doc.AppliesToTiers, string(normTier)) {
		return false
	}
	if normLane != "" && !matchesStringFilter(doc.AppliesToLanes, string(normLane)) {
		return false
	}
	return true
}

func normalizeNameSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		key := strings.ToLower(strings.TrimSpace(n))
		if key != "" {
			set[key] = struct{}{}
		}
	}
	return set
}

func matchesStringFilter(allowed []string, target string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, entry := range allowed {
		if strings.ToLower(strings.TrimSpace(entry)) == target {
			return true
		}
	}
	return false
}
