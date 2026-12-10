package agentspecs

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEstimateTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  int
	}{
		{"", 0},
		{"a", 1},
		{"abc", 1},
		{"abcd", 1},
		{"abcde", 2},
		{"abcdefgh", 2},
		{"abcdefghi", 3},
	}
	for _, tc := range tests {
		got := EstimateTokens(tc.input)
		if got != tc.want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}

func TestTruncateToTokens_NoOpWithinLimit(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("a", 16) // 4 units
	for _, limit := range []int{0, -1, 4, 10} {
		got, changed := TruncateToTokens(exact, limit)
		if changed || got != exact {
			t.Fatalf("limit=%d: got (%q, %v), want (%q, false)", limit, got, changed, exact)
		}
	}
}

func TestTruncateToTokens_OneByteOverAndSmallCapBoundaries(t *testing.T) {
	t.Parallel()

	over := strings.Repeat("a", 17) // 5 units > 4
	got, changed := TruncateToTokens(over, 4)
	if !changed || got != strings.Repeat("a", 16) {
		t.Fatalf("got (%q, %v), want 16 'a's", got, changed)
	}
	if est := EstimateTokens(got); est > 4 {
		t.Fatalf("truncated estimate %d exceeds cap 4", est)
	}

	// truncationSuffix is 16 bytes; 16 + 16 = 32 bytes => cap=8 omits suffix, cap=9 includes suffix.
	src := strings.Repeat("x", 60)
	got8, ch8 := TruncateToTokens(src, 8)
	if !ch8 || len(got8) != 32 || strings.Contains(got8, truncationSuffix) {
		t.Fatalf("cap=8 got (%q, len=%d, changed=%v), want 32-byte raw prefix", got8, len(got8), ch8)
	}

	got9, ch9 := TruncateToTokens(src, 9)
	if !ch9 || !strings.HasSuffix(got9, truncationSuffix) || EstimateTokens(got9) > 9 {
		t.Fatalf("cap=9 got (%q, changed=%v), want suffix within cap 9", got9, ch9)
	}
}

func TestTruncateToTokens_NewlineSnapping(t *testing.T) {
	t.Parallel()

	// cap=20 -> maxBytes=80, cutBudget=64, half=32.
	withLateNL := strings.Repeat("a", 45) + "\n" + strings.Repeat("b", 60)
	gotLate, chLate := TruncateToTokens(withLateNL, 20)
	if !chLate || gotLate != strings.Repeat("a", 45)+truncationSuffix {
		t.Fatalf("late newline snap = %q (changed=%v)", gotLate, chLate)
	}

	withEarlyNL := strings.Repeat("a", 32) + "\n" + strings.Repeat("b", 60)
	gotEarly, chEarly := TruncateToTokens(withEarlyNL, 20)
	wantEarly := strings.Repeat("a", 32) + "\n" + strings.Repeat("b", 31) + truncationSuffix
	if !chEarly || gotEarly != wantEarly {
		t.Fatalf("early newline got %q, want %q", gotEarly, wantEarly)
	}

	// Leading newlines causing empty trimmed prefix must fall back cleanly to raw maxBytes.
	leading := strings.Repeat("\n", 51) + strings.Repeat("z", 60)
	gotFallback, chFallback := TruncateToTokens(leading, 20)
	if !chFallback || len(gotFallback) != 80 {
		t.Fatalf("fallback len=%d changed=%v, want len=80 changed=true", len(gotFallback), chFallback)
	}
}

func TestTruncateToTokens_UTF8Boundaries(t *testing.T) {
	t.Parallel()

	// Multi-byte UTF-8 rune preservation with 1-byte offset so cutBudget lands mid-rune.
	src := "a" + strings.Repeat("世", 30)
	gotUTF8, chUTF8 := TruncateToTokens(src, 10)
	if !chUTF8 || !utf8.ValidString(gotUTF8) || EstimateTokens(gotUTF8) > 10 {
		t.Fatalf("invalid UTF-8 or over budget: valid=%v est=%d", utf8.ValidString(gotUTF8), EstimateTokens(gotUTF8))
	}
	if exact := trimValidUTF8("abc", 3); exact != "abc" {
		t.Fatalf("trimValidUTF8 exact len = %q, want abc", exact)
	}
	if mid := trimValidUTF8("世", 2); mid != "" {
		t.Fatalf("trimValidUTF8 mid-rune at 0 = %q, want empty", mid)
	}
	if invalid := trimValidUTF8("\x80\x80", 1); invalid != "" {
		t.Fatalf("trimValidUTF8 invalid leading byte = %q, want empty", invalid)
	}
}

func TestPackSections_OrderingAndUnlimited(t *testing.T) {
	t.Parallel()

	secs := []PromptSection{
		{Name: "blank", Priority: 1, Content: "   \n\t  "},
		{Name: "low", Priority: PriorityCoChange, Content: strings.Repeat("c", 20)},
		{Name: "tie_first", Priority: PrioritySkills, Content: "first"},
		{Name: "tie_second", Priority: PrioritySkills, Content: "second"},
		{Name: "high", Priority: PrioritySystem, Content: "sys", Required: true},
	}

	res := PackSections(secs, 0)
	if len(res.DroppedSections) != 0 {
		t.Fatalf("expected zero drops on unlimited budget, got %v", res.DroppedSections)
	}
	gotNames := make([]string, len(res.Included))
	for i, s := range res.Included {
		gotNames[i] = s.Name
	}
	wantNames := []string{"high", "tie_first", "tie_second", "low"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("Included order = %v, want %v", gotNames, wantNames)
	}
	wantBudget := EstimateTokens("sys") + EstimateTokens("first") + EstimateTokens("second") + EstimateTokens(strings.Repeat("c", 20))
	if res.UsedBudget != wantBudget {
		t.Fatalf("UsedBudget = %d, want %d", res.UsedBudget, wantBudget)
	}
}

func TestPackSections_CapsAndBoundaryDrops(t *testing.T) {
	t.Parallel()

	bigCoChange := strings.Repeat("file.go\n", 400)
	secs := []PromptSection{
		{Name: "co_change", Priority: PriorityCoChange, Content: bigCoChange, MaxCap: DefaultCoChangeTokenCap},
		{Name: "system", Priority: PrioritySystem, Content: strings.Repeat("s", 40), Required: true},
		{Name: "task_contract", Priority: PriorityTaskContract, Content: strings.Repeat("t", 40), Required: true},
		{Name: "agents_md", Priority: PriorityAgentsMD, Content: strings.Repeat("k", 20)},
		{Name: "adrs", Priority: PriorityADRs, Content: strings.Repeat("d", 4)},
		{Name: "exported_symbols", Priority: PriorityExportedSymbols, Content: strings.Repeat("e", 20)},
	}

	// Budget = 25 fits system(10) + task(10) + agents_md(5) == 25 exactly.
	res := PackSections(secs, 25)
	if res.UsedBudget != 25 {
		t.Fatalf("UsedBudget = %d, want 25", res.UsedBudget)
	}
	if !reflect.DeepEqual(res.Truncated, []string{"co_change"}) {
		t.Fatalf("Truncated = %v, want [co_change]", res.Truncated)
	}
	wantDropped := []string{"adrs", "exported_symbols", "co_change"}
	if !reflect.DeepEqual(res.DroppedSections, wantDropped) {
		t.Fatalf("DroppedSections = %v, want %v", res.DroppedSections, wantDropped)
	}

	// Generous budget includes co_change capped at DefaultCoChangeTokenCap.
	resBig := PackSections([]PromptSection{
		{Name: "co_change", Priority: PriorityCoChange, Content: bigCoChange, MaxCap: DefaultCoChangeTokenCap},
	}, 1000)
	if len(resBig.Included) != 1 || EstimateTokens(resBig.Included[0].Content) > DefaultCoChangeTokenCap {
		t.Fatalf("expected co_change capped <= %d, got len=%d", DefaultCoChangeTokenCap, len(resBig.Included))
	}
}

func TestPackSections_RequiredRetainedOverTightBudget(t *testing.T) {
	t.Parallel()

	secs := []PromptSection{
		{Name: "system", Priority: PrioritySystem, Content: strings.Repeat("a", 40), Required: true},
		{Name: "task_contract", Priority: PriorityTaskContract, Content: strings.Repeat("b", 40), Required: true},
		{Name: "optional", Priority: PriorityRepoMap, Content: "x"},
	}
	res := PackSections(secs, 5)
	if len(res.Included) != 2 || res.UsedBudget != 20 {
		t.Fatalf("got included=%d used=%d, want 2 included and used=20", len(res.Included), res.UsedBudget)
	}
	if !reflect.DeepEqual(res.DroppedSections, []string{"optional"}) {
		t.Fatalf("DroppedSections = %v, want [optional]", res.DroppedSections)
	}
}
