package workflow

import (
	"reflect"
	"testing"
)

func TestNormalizeOwningPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "whitespace_only", raw: "   \t  ", want: ""},
		{name: "dot", raw: ".", want: ""},
		{name: "dot_slash", raw: "./", want: ""},
		{name: "parent_escape", raw: "../secret", want: ""},
		{name: "backticks_and_leading_dot_slash", raw: " `./pkg/core/workflow/**` ", want: "pkg/core/workflow/**"},
		{name: "leading_slash", raw: "/internal/forge/client.go", want: "internal/forge/client.go"},
		{name: "windows_slashes", raw: `pkg\core\workflow\state.go`, want: "pkg/core/workflow/state.go"},
		{name: "trailing_slash_becomes_recursive", raw: "pkg/core/workflow/", want: "pkg/core/workflow/**"},
		{name: "double_slash_cleaned", raw: "pkg//core///config.go", want: "pkg/core/config.go"},
		{name: "trailing_slash_with_glob", raw: "pkg/core/*/", want: "pkg/core/*"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NormalizeOwningPath(tc.raw)
			if got != tc.want {
				t.Fatalf("NormalizeOwningPath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestOwningPathsOverlap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		a           []string
		b           []string
		wantOverlap bool
		wantCount   int
	}{
		{
			name:        "disjoint_files_same_dir",
			a:           []string{"pkg/core/workflow/contract.go"},
			b:           []string{"pkg/core/workflow/state.go"},
			wantOverlap: false,
		},
		{
			name:        "disjoint_sibling_prefixes_no_false_positive",
			a:           []string{"pkg/core"},
			b:           []string{"pkg/core_extra/file.go"},
			wantOverlap: false,
		},
		{
			name:        "exact_match_after_normalization",
			a:           []string{"./pkg/core/workflow/state.go"},
			b:           []string{"/pkg/core/workflow/state.go"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "recursive_glob_contains_file",
			a:           []string{"pkg/core/**"},
			b:           []string{"pkg/core/workflow/state.go"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "file_contained_by_recursive_glob_symmetric",
			a:           []string{"pkg/core/workflow/state.go"},
			b:           []string{"pkg/core/**"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "directory_prefix_contains_nested_glob",
			a:           []string{"pkg/core/"},
			b:           []string{"pkg/core/workflow/*.go"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "glob_root_intersection_same_dir",
			a:           []string{"pkg/core/workflow/*.go"},
			b:           []string{"pkg/core/workflow/state_test.go"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "root_level_glob_overlaps_anything",
			a:           []string{"**/*.go"},
			b:           []string{"internal/forge/client.go"},
			wantOverlap: true,
			wantCount:   1,
		},
		{
			name:        "empty_inputs_never_overlap",
			a:           []string{"", "./"},
			b:           []string{"pkg/core/**"},
			wantOverlap: false,
		},
		{
			name:        "multiple_overlaps_recorded",
			a:           []string{"pkg/core/**", "internal/ops/**"},
			b:           []string{"pkg/core/a.go", "internal/ops/b.go"},
			wantOverlap: true,
			wantCount:   2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, overlaps := OwningPathsOverlap(tc.a, tc.b)
			if got != tc.wantOverlap {
				t.Fatalf("OwningPathsOverlap() = %v, want %v (overlaps=%+v)", got, tc.wantOverlap, overlaps)
			}
			if len(overlaps) != tc.wantCount {
				t.Fatalf("len(overlaps) = %d, want %d (%+v)", len(overlaps), tc.wantCount, overlaps)
			}
		})
	}
}

func TestClassifyTouchedPaths(t *testing.T) {
	t.Parallel()

	owning := []string{
		"pkg/core/workflow/**",
		"docs/architecture/domain-and-config.md",
		"internal/ops/*.go",
		"**/README.md",
	}
	touched := []string{
		"./pkg/core/workflow/state.go",
		"pkg/core/workflow/sub/deep.go",
		"docs/architecture/domain-and-config.md",
		"internal/ops/server.go",
		"internal/ops/sub/nested.go",
		"internal/forge/client.go",
		"cmd/factoryd/README.md",
		"",
	}

	got := ClassifyTouchedPaths(owning, touched)
	wantIn := []string{
		"pkg/core/workflow/state.go",
		"pkg/core/workflow/sub/deep.go",
		"docs/architecture/domain-and-config.md",
		"internal/ops/server.go",
		"cmd/factoryd/README.md",
	}
	wantOut := []string{
		"internal/ops/sub/nested.go",
		"internal/forge/client.go",
	}

	if !reflect.DeepEqual(got.InScope, wantIn) {
		t.Fatalf("InScope = %v, want %v", got.InScope, wantIn)
	}
	if !reflect.DeepEqual(got.OutOfScope, wantOut) {
		t.Fatalf("OutOfScope = %v, want %v", got.OutOfScope, wantOut)
	}
	if got.AllInScope() {
		t.Fatalf("AllInScope() = true, want false")
	}

	clean := ClassifyTouchedPaths(owning, []string{"pkg/core/workflow/state.go"})
	if !clean.AllInScope() {
		t.Fatalf("clean.AllInScope() = false, want true")
	}
}

func TestMatchesOwningPathEdgeCases(t *testing.T) {
	t.Parallel()

	if MatchesOwningPath("", "a.go") {
		t.Fatal("expected empty pattern not to match")
	}
	if MatchesOwningPath("a.go", "") {
		t.Fatal("expected empty filePath not to match")
	}
	if !MatchesOwningPath("pkg/**/**/state.go", "pkg/core/workflow/state.go") {
		t.Fatal("expected consecutive ** to match nested path")
	}
	if MatchesOwningPath("pkg/**/state.go", "pkg") {
		t.Fatal("expected trailing segment not to match shorter path")
	}
	if MatchesOwningPath("[invalid", "a.go") {
		t.Fatal("expected malformed glob not to match")
	}
}
