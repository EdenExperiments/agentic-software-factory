package workflow

import (
	"errors"
	"reflect"
	"testing"
)

const validFormIssueBody = `### Summary
Implement the Task contract parser in pkg/core/workflow so that issues validate cleanly.

### Scope & Owning Paths
- ./pkg/core/workflow/contract.go
- pkg/core/workflow/contract_test.go
- ` + "`pkg/core/workflow/contract.go`" + `

### Acceptance Criteria
- AC-1: Parse form and lightweight modes deterministically.
- AC-2: Require exactly one valid change:* label.

### Verification
` + "```bash" + `
go test -race ./pkg/core/workflow/...
` + "```" + `

### Out of Scope
- Do not modify internal/factory/**

### Blocked By (Optional)
blocked by #12
blocked by org/other-repo#34
`

func TestParseTaskContract_FormValid(t *testing.T) {
	t.Parallel()

	c, err := ParseTaskContract(validFormIssueBody, []string{"factory:ready", "change:feat"}, ContractOptions{
		Mode: ContractModeForm,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Mode != ContractModeForm {
		t.Errorf("Mode = %q, want %q", c.Mode, ContractModeForm)
	}
	if c.ChangeLabel != "change:feat" || c.ChangeType != "feat" {
		t.Errorf("ChangeLabel=%q ChangeType=%q, want change:feat / feat", c.ChangeLabel, c.ChangeType)
	}
	wantPaths := []string{"pkg/core/workflow/contract.go", "pkg/core/workflow/contract_test.go"}
	if !reflect.DeepEqual(c.OwningPaths, wantPaths) {
		t.Errorf("OwningPaths = %v, want %v", c.OwningPaths, wantPaths)
	}
	if len(c.AcceptanceCriteria) != 2 || c.AcceptanceCriteria[0].ID != "AC-1" || c.AcceptanceCriteria[1].ID != "AC-2" {
		t.Errorf("AcceptanceCriteria = %+v, want 2 items AC-1..2", c.AcceptanceCriteria)
	}
	wantVerify := []string{"go test -race ./pkg/core/workflow/..."}
	if !reflect.DeepEqual(c.Verification, wantVerify) {
		t.Errorf("Verification = %v, want %v", c.Verification, wantVerify)
	}
	wantOut := []string{"Do not modify internal/factory/**"}
	if !reflect.DeepEqual(c.OutOfScope, wantOut) {
		t.Errorf("OutOfScope = %v, want %v", c.OutOfScope, wantOut)
	}
	wantBlockers := []ContractBlockerRef{{IssueNumber: 12}, {Repo: "org/other-repo", IssueNumber: 34}}
	if !reflect.DeepEqual(c.BlockedBy, wantBlockers) {
		t.Errorf("BlockedBy = %+v, want %+v", c.BlockedBy, wantBlockers)
	}
}

func TestParseTaskContract_Errors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		body     string
		labels   []string
		opts     ContractOptions
		wantCode string
	}{
		{
			name:     "invalid_mode",
			body:     validFormIssueBody,
			labels:   []string{"change:feat"},
			opts:     ContractOptions{Mode: "unknown"},
			wantCode: "contract_invalid_mode",
		},
		{
			name:     "missing_change_label",
			body:     validFormIssueBody,
			labels:   []string{"factory:ready"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_missing_change_label",
		},
		{
			name:     "multiple_change_labels",
			body:     validFormIssueBody,
			labels:   []string{"change:feat", "change:fix"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_multiple_change_labels",
		},
		{
			name:     "disallowed_change_label",
			body:     validFormIssueBody,
			labels:   []string{"change:security"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_disallowed_change_label",
		},
		{
			name: "missing_owning_paths_in_strict",
			body: `### Summary
Fix bug
### Acceptance Criteria
- AC-1: Fix it
### Verification
go test ./...
### Out of Scope
Nothing else`,
			labels:   []string{"change:fix"},
			opts:     ContractOptions{Mode: ContractModeStrict},
			wantCode: "contract_missing_owning_paths",
		},
		{
			name: "missing_numbered_ac",
			body: `### Summary
Fix bug
### Scope & Owning Paths
- pkg/core/**
### Acceptance Criteria
- Works well
### Verification
go test ./...
### Out of Scope
Nothing else`,
			labels:   []string{"change:fix"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_missing_ac",
		},
		{
			name: "missing_verification",
			body: `### Summary
Fix bug
### Scope & Owning Paths
- pkg/core/**
### Acceptance Criteria
- AC-1: Works
### Verification
_No response_
### Out of Scope
Nothing else`,
			labels:   []string{"change:fix"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_missing_verification",
		},
		{
			name: "missing_out_of_scope",
			body: `### Summary
Fix bug
### Scope & Owning Paths
- pkg/core/**
### Acceptance Criteria
- AC-1: Works
### Verification
go test ./...`,
			labels:   []string{"change:fix"},
			opts:     ContractOptions{Mode: ContractModeForm},
			wantCode: "contract_missing_out_of_scope",
		},
		{
			name:     "lightweight_empty_body",
			body:     "   \n  ",
			labels:   []string{"change:chore"},
			opts:     ContractOptions{Mode: ContractModeLightweight},
			wantCode: "contract_empty_body",
		},
		{
			name:     "required_section_missing",
			body:     validFormIssueBody,
			labels:   []string{"change:feat"},
			opts:     ContractOptions{Mode: ContractModeForm, RequiredSections: []string{"summary", "acceptance_criteria"}},
			wantCode: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseTaskContract(tc.body, tc.labels, tc.opts)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error code %q, got nil", tc.wantCode)
			}
			var wfErr *WorkflowError
			if !errors.As(err, &wfErr) {
				t.Fatalf("expected *WorkflowError, got %T: %v", err, err)
			}
			if wfErr.Code != tc.wantCode {
				t.Fatalf("error code = %q, want %q (err=%v)", wfErr.Code, tc.wantCode, err)
			}
			if wfErr.Class != ErrorClassDeterministicGate {
				t.Fatalf("error class = %q, want %q", wfErr.Class, ErrorClassDeterministicGate)
			}
		})
	}
}

func TestParseTaskContract_LightweightValid(t *testing.T) {
	t.Parallel()

	c, err := ParseTaskContract("Please add a healthcheck endpoint to ops.", []string{"change:feat", "factory:ready"}, ContractOptions{
		Mode: ContractModeLightweight,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Mode != ContractModeLightweight {
		t.Errorf("Mode = %q, want lightweight", c.Mode)
	}
	if len(c.OwningPaths) != 0 {
		t.Errorf("expected empty OwningPaths in lightweight mode, got %v", c.OwningPaths)
	}
	if c.Summary == "" {
		t.Fatal("expected non-empty Summary")
	}
}

func TestSnapshotHashAndBranchName(t *testing.T) {
	t.Parallel()

	h1 := SnapshotHash("Title", "Body")
	h2 := SnapshotHash("Title", "Body")
	h3 := SnapshotHash("Title", "Body edited")
	if h1 != h2 {
		t.Fatalf("SnapshotHash not deterministic: %q != %q", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("SnapshotHash collided on edited body")
	}
	if len(h1) != 64 {
		t.Fatalf("SnapshotHash length = %d, want 64", len(h1))
	}

	branch := BuildBranchName(42, "feat", "[Task]: Add 10-step Gate & State Machine!")
	if branch != "feat/42-add-10-step-gate-state-machine" {
		t.Fatalf("BuildBranchName = %q, want feat/42-add-10-step-gate-state-machine", branch)
	}
}
