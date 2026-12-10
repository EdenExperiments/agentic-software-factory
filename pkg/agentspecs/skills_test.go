package agentspecs

import (
	"reflect"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestParseSkillMarkdown_ValidAndBoundaries(t *testing.T) {
	t.Parallel()

	raw := "\uFEFF\r\n  \r\n---   \r\nname:  go-tier-purity-and-testing \r\n" +
		"description:  Enforce Tier-0 purity.  \r\n" +
		"applies_to_tiers:\r\n  - Standard\r\n  - fast\r\n  - standard\r\n" +
		"applies_to_lanes:\r\n  - Writer\r\n  - reviewer\r\n  - writer\r\n" +
		"---\r\n\r\n# Heading\r\n\r\nRule body\r\n---\r\nHorizontal rule inside body.\r\n"

	doc, err := ParseSkillMarkdown(raw)
	if err != nil {
		t.Fatalf("ParseSkillMarkdown() unexpected error: %v", err)
	}
	if doc.Name != "go-tier-purity-and-testing" {
		t.Errorf("Name = %q, want go-tier-purity-and-testing", doc.Name)
	}
	if doc.Description != "Enforce Tier-0 purity." {
		t.Errorf("Description = %q, want trimmed description", doc.Description)
	}
	if !reflect.DeepEqual(doc.AppliesToTiers, []string{"standard", "fast"}) {
		t.Errorf("AppliesToTiers = %v, want [standard fast]", doc.AppliesToTiers)
	}
	if !reflect.DeepEqual(doc.AppliesToLanes, []string{"writer", "reviewer"}) {
		t.Errorf("AppliesToLanes = %v, want [writer reviewer]", doc.AppliesToLanes)
	}
	if !strings.Contains(doc.Body, "Horizontal rule inside body.") {
		t.Errorf("Body missing content after internal ---: %q", doc.Body)
	}
	wantCount := EstimateTokens(doc.Body)
	gotCount := doc.TokenCount
	if gotCount != wantCount {
		t.Errorf("count = %d, want %d", gotCount, wantCount)
	}

	// Exact MaxSkillTokens (2000 * 4 = 8000 bytes) must pass; 8001 bytes must fail.
	exactCeiling := "---\nname: exact-ceiling\n---\n" + strings.Repeat("a", MaxSkillTokens*4)
	ceilingDoc, err := ParseSkillMarkdown(exactCeiling)
	if err != nil {
		t.Fatalf("expected exact %d-token body to pass, got: %v", MaxSkillTokens, err)
	}
	ceilingCount := ceilingDoc.TokenCount
	if ceilingCount != MaxSkillTokens {
		t.Fatalf("ceiling count = %d, want %d", ceilingCount, MaxSkillTokens)
	}

	overCeiling := "---\nname: over-ceiling\n---\n" + strings.Repeat("a", MaxSkillTokens*4+1)
	if _, err := ParseSkillMarkdown(overCeiling); err == nil {
		t.Fatalf("expected body exceeding %d ceiling to error", MaxSkillTokens)
	}
}

func TestParseSkillMarkdown_Errors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{
			name:    "empty",
			raw:     "   \n\t ",
			wantSub: "empty",
		},
		{
			name:    "missing_opening_delimiter",
			raw:     "# No frontmatter\nbody",
			wantSub: "opening YAML frontmatter",
		},
		{
			name:    "unterminated_frontmatter",
			raw:     "---\nname: x\nbody without close",
			wantSub: "unterminated",
		},
		{
			name:    "empty_frontmatter_yaml",
			raw:     "---\n---\nbody",
			wantSub: "must not be empty",
		},
		{
			name:    "invalid_yaml_syntax",
			raw:     "---\nname: [unclosed\n---\nbody",
			wantSub: "decode skill frontmatter",
		},
		{
			name:    "unknown_frontmatter_field",
			raw:     "---\nname: x\nunknown_field: 1\n---\nbody",
			wantSub: "decode skill frontmatter",
		},
		{
			name:    "trailing_yaml_doc",
			raw:     "---\nname: x\n...\n--- second\n---\nbody",
			wantSub: "trailing YAML document",
		},
		{
			name:    "trailing_invalid_yaml_doc",
			raw:     "---\nname: x\n...\n[invalid\n---\nbody",
			wantSub: "trailing skill frontmatter YAML",
		},
		{
			name:    "missing_name",
			raw:     "---\ndescription: only desc\n---\nbody",
			wantSub: "missing required \"name\"",
		},
		{
			name:    "invalid_tier",
			raw:     "---\nname: x\napplies_to_tiers: [ultra]\n---\nbody",
			wantSub: "invalid applies_to_tiers",
		},
		{
			name:    "invalid_lane",
			raw:     "---\nname: x\napplies_to_lanes: [planner]\n---\nbody",
			wantSub: "invalid applies_to_lanes",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseSkillMarkdown(tc.raw)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestFilterSkills(t *testing.T) {
	t.Parallel()

	docs := []SkillDoc{
		{Name: ""}, // blank name ignored
		{Name: "Zeta", AppliesToTiers: []string{"frontier"}, AppliesToLanes: []string{"writer"}},
		{Name: "alpha", AppliesToTiers: []string{"standard"}, AppliesToLanes: []string{"writer"}},
		{Name: "Alpha", AppliesToTiers: nil, AppliesToLanes: nil},
		{Name: "beta", AppliesToTiers: []string{"fast", "standard"}, AppliesToLanes: []string{"writer", "revise"}},
		{Name: "gamma", AppliesToTiers: []string{"standard"}, AppliesToLanes: []string{"reviewer"}},
	}

	t.Run("tier_lane_and_sorted_order", func(t *testing.T) {
		t.Parallel()
		got := FilterSkills(docs, " Standard ", config.LaneWriter, nil, nil)
		want := []string{"Alpha", "alpha", "beta"}
		if names := skillNames(got); !reflect.DeepEqual(names, want) {
			t.Fatalf("FilterSkills() = %v, want %v", names, want)
		}
		// Mutating returned slice must not mutate caller input docs.
		got[2].AppliesToTiers[0] = "mutated"
		if docs[4].AppliesToTiers[0] != "fast" {
			t.Fatalf("FilterSkills aliased AppliesToTiers slice")
		}
	})

	t.Run("include_allowlist_and_exclude_override", func(t *testing.T) {
		t.Parallel()
		got := FilterSkills(docs, ModelTierStandard, config.LaneWriter, []string{"alpha", "beta", "gamma"}, []string{"beta"})
		want := []string{"Alpha", "alpha"}
		if names := skillNames(got); !reflect.DeepEqual(names, want) {
			t.Fatalf("FilterSkills(include/exclude) = %v, want %v", names, want)
		}
	})

	t.Run("blank_include_acts_as_unfiltered_and_empty_tier_lane_wildcards", func(t *testing.T) {
		t.Parallel()
		got := FilterSkills(docs, "", "", []string{"  "}, []string{"gamma"})
		want := []string{"Alpha", "alpha", "beta", "Zeta"}
		if names := skillNames(got); !reflect.DeepEqual(names, want) {
			t.Fatalf("FilterSkills(wildcard) = %v, want %v", names, want)
		}
	})
}

func skillNames(docs []SkillDoc) []string {
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = d.Name
	}
	return out
}
