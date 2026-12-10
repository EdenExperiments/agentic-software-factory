package workflow

import (
	"strings"
	"testing"
)

func FuzzParseTaskContract(f *testing.F) {
	f.Add(validFormIssueBody, "change:feat", "form")
	f.Add("Short natural language task", "change:fix", "lightweight")
	f.Add("### Summary\nTest\n### Scope & Owning Paths\n- pkg/core/**\n", "change:chore", "strict")
	f.Add("", "", "form")

	f.Fuzz(func(t *testing.T, body, label, mode string) {
		labels := strings.Split(label, ",")
		contract, err := ParseTaskContract(body, labels, ContractOptions{
			Mode: ContractMode(mode),
		})
		if err != nil {
			return
		}
		if contract == nil {
			t.Fatal("ParseTaskContract returned nil contract with nil error")
		}
		if contract.ChangeLabel == "" || contract.ChangeType == "" {
			t.Fatalf("valid contract missing change label/type: %+v", contract)
		}
		// Ensure SnapshotHash never panics on arbitrary fuzz inputs.
		_ = SnapshotHash(label, body)
	})
}

func FuzzOwningPathsOverlap(f *testing.F) {
	f.Add("./pkg/core/workflow/**", "pkg/core/workflow/state.go")
	f.Add("internal/forge/*.go", "internal/forge/client.go")
	f.Add("../escape", "pkg/core")
	f.Add("**/README.md", "cmd/factoryd/README.md")

	f.Fuzz(func(t *testing.T, a, b string) {
		overlapAB, listAB := OwningPathsOverlap([]string{a}, []string{b})
		overlapBA, listBA := OwningPathsOverlap([]string{b}, []string{a})
		if overlapAB != overlapBA {
			t.Fatalf("OwningPathsOverlap not symmetric for (%q, %q): %v vs %v", a, b, overlapAB, overlapBA)
		}
		if len(listAB) != len(listBA) {
			t.Fatalf("overlap count not symmetric for (%q, %q): %d vs %d", a, b, len(listAB), len(listBA))
		}
		_ = ClassifyTouchedPaths([]string{a}, []string{b})
	})
}
