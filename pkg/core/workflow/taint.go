package workflow

import (
	"fmt"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// TaintKind classifies untrusted provenance attached to workflow inputs.
type TaintKind string

const (
	// TaintOutsideText marks workflow contexts that ingested untrusted external text
	// (external issue/PR bodies, untrusted comments, dependency changelogs, or untrusted diffs).
	TaintOutsideText TaintKind = "outside_text"
)

// TaintSource records a single input provenance contributing to a run's taint state.
type TaintSource struct {
	Kind             TaintKind
	Origin           string
	AuthorLogin      string
	AuthorPermission ActorPermission
	Untrusted        bool
}

// TaintContext summarizes the immutable taint provenance of a workflow evaluation.
type TaintContext struct {
	Tainted bool
	Kinds   []TaintKind
	Sources []TaintSource
}

// PrivilegedAction identifies a privileged workflow transition or capability escalation
// that requires explicit >= write human approval whenever outside_text taint is present.
type PrivilegedAction string

const (
	PrivilegedActionAllowGateChange   PrivilegedAction = "factory:allow-gate-change"
	PrivilegedActionAllowNewDeps      PrivilegedAction = "allow_new_deps"
	PrivilegedActionProtectedPathEdit PrivilegedAction = "protected_path_edit"
	PrivilegedActionPolicyOverride    PrivilegedAction = "policy_override"
)

// PrivilegedApproval records an explicit collaborator approval for a privileged action.
type PrivilegedApproval struct {
	Action       PrivilegedAction
	ActorLogin   string
	Permission   ActorPermission
	IsFactoryApp bool
}

// NewTaintContext derives a deterministic TaintContext from sources.
// Any source marked Untrusted or lacking >= write permission taints the context.
func NewTaintContext(sources ...TaintSource) TaintContext {
	var tc TaintContext
	for _, src := range sources {
		if !src.Untrusted && src.AuthorPermission.HasWriteAccess() {
			continue
		}
		kind := TaintKind(strings.ToLower(strings.TrimSpace(string(src.Kind))))
		if kind == "" {
			kind = TaintOutsideText
		}
		src.Kind = kind
		tc.Tainted = true
		tc.Sources = append(tc.Sources, src)
		if !slices.Contains(tc.Kinds, kind) {
			tc.Kinds = append(tc.Kinds, kind)
		}
	}
	return tc
}

// HasOutsideText reports whether tc carries outside_text taint.
func (tc TaintContext) HasOutsideText() bool {
	return tc.Tainted && slices.Contains(tc.Kinds, TaintOutsideText)
}

// IsValidPrivilegedAction reports whether a is a recognized PrivilegedAction.
func IsValidPrivilegedAction(a PrivilegedAction) bool {
	switch a {
	case PrivilegedActionAllowGateChange, PrivilegedActionAllowNewDeps,
		PrivilegedActionProtectedPathEdit, PrivilegedActionPolicyOverride:
		return true
	default:
		return false
	}
}

// IsValidCollaboratorApproval reports whether a represents an explicit human collaborator
// approval with >= write permission (rejecting Triage/Read/None and Factory App self-approval).
func (a PrivilegedApproval) IsValidCollaboratorApproval() bool {
	return !a.IsFactoryApp && strings.TrimSpace(a.ActorLogin) != "" && a.Permission.HasWriteAccess()
}

// CheckTaintedPrivilegedAction fails closed when tc carries outside_text taint and
// action lacks an explicit >= write human collaborator approval.
func CheckTaintedPrivilegedAction(tc TaintContext, action PrivilegedAction, approvals []PrivilegedApproval) error {
	if !tc.HasOutsideText() {
		return nil
	}
	if !IsValidPrivilegedAction(action) {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_tainted_unknown_action",
			fmt.Sprintf("outside_text taint blocks unrecognized privileged action %q", action), nil)
	}
	for _, ap := range approvals {
		if ap.IsValidCollaboratorApproval() && approvalCoversAction(ap.Action, action) {
			return nil
		}
	}
	return NewWorkflowError(ErrorClassTerminalPolicy, "gate_tainted_privilege_denied",
		fmt.Sprintf("outside_text taint blocks privileged action %q without explicit >= write collaborator approval", action), nil)
}

// CheckTaintedPrivilegedActions verifies every requested privileged action against tc and approvals.
func CheckTaintedPrivilegedActions(tc TaintContext, actions []PrivilegedAction, approvals []PrivilegedApproval) error {
	if !tc.HasOutsideText() {
		return nil
	}
	for _, action := range actions {
		if err := CheckTaintedPrivilegedAction(tc, action, approvals); err != nil {
			return err
		}
	}
	return nil
}

func approvalCoversAction(approved, requested PrivilegedAction) bool {
	return approved == requested ||
		(requested == PrivilegedActionProtectedPathEdit && approved == PrivilegedActionAllowGateChange)
}

func collectDispatchTaintContext(in DispatchGateInput) TaintContext {
	sources := slices.Clone(in.TaintSources)
	if in.Issue.AuthorUntrusted || (in.Issue.AuthorPermission != "" && !in.Issue.AuthorPermission.HasWriteAccess()) {
		sources = append(sources, TaintSource{
			Kind: TaintOutsideText, Origin: "issue_body",
			AuthorLogin: in.Issue.AuthorLogin, AuthorPermission: in.Issue.AuthorPermission, Untrusted: true,
		})
	}
	return NewTaintContext(sources...)
}

func collectDispatchPrivilegedActions(in DispatchGateInput, cfg config.RepoConfig) []PrivilegedAction {
	var actions []PrivilegedAction
	add := func(a PrivilegedAction) {
		if !slices.Contains(actions, a) {
			actions = append(actions, a)
		}
	}
	for _, raw := range in.Issue.Labels {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case LabelAllowGateChange:
			add(PrivilegedActionAllowGateChange)
		case LabelAllowNewDeps:
			add(PrivilegedActionAllowNewDeps)
		}
	}
	if cfg.Sandbox.AllowNewDeps {
		add(PrivilegedActionAllowNewDeps)
	}
	for _, a := range in.PrivilegedActions {
		add(a)
	}
	return actions
}

func collectDispatchPrivilegedApprovals(in DispatchGateInput) []PrivilegedApproval {
	var approvals []PrivilegedApproval
	for _, ev := range in.LabelActors {
		switch strings.ToLower(strings.TrimSpace(ev.Label)) {
		case LabelAllowGateChange:
			approvals = append(approvals, PrivilegedApproval{PrivilegedActionAllowGateChange, ev.ActorLogin, ev.Permission, ev.IsFactoryApp})
		case LabelAllowNewDeps:
			approvals = append(approvals, PrivilegedApproval{PrivilegedActionAllowNewDeps, ev.ActorLogin, ev.Permission, ev.IsFactoryApp})
		}
	}
	return append(approvals, in.PrivilegedApprovals...)
}
