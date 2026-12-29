package workflow

import (
	"context"
	"errors"
	"testing"
)

func TestTaintContextAndPrivilegedActionMatrix(t *testing.T) {
	t.Parallel()

	trusted := NewTaintContext(
		TaintSource{Origin: "issue_body", AuthorLogin: "alice", AuthorPermission: ActorPermissionWrite},
		TaintSource{Origin: "comment", AuthorLogin: "bob", AuthorPermission: ActorPermissionAdmin},
	)
	if trusted.Tainted || trusted.HasOutsideText() || len(trusted.Sources) != 0 || len(trusted.Kinds) != 0 {
		t.Fatalf("expected untainted context, got %+v", trusted)
	}

	tainted := NewTaintContext(
		TaintSource{Origin: "issue_body", AuthorLogin: "ext", AuthorPermission: ActorPermissionRead},
		TaintSource{Kind: TaintKind(" OUTSIDE_TEXT "), Origin: "pr_comment", AuthorLogin: "triager", AuthorPermission: ActorPermissionTriage},
		TaintSource{Kind: TaintOutsideText, Origin: "dep_changelog", AuthorLogin: "alice", AuthorPermission: ActorPermissionWrite, Untrusted: true},
	)
	if !tainted.Tainted || !tainted.HasOutsideText() || len(tainted.Sources) != 3 || len(tainted.Kinds) != 1 || tainted.Kinds[0] != TaintOutsideText {
		t.Fatalf("unexpected tainted context: %+v", tainted)
	}
	if other := NewTaintContext(TaintSource{Kind: TaintKind("custom"), Untrusted: true}); !other.Tainted || other.HasOutsideText() {
		t.Fatalf("custom taint must not report HasOutsideText: %+v", other)
	}

	cases := []struct {
		name      string
		tc        TaintContext
		action    PrivilegedAction
		approvals []PrivilegedApproval
		wantCode  string
	}{
		{"untainted_allows", TaintContext{}, PrivilegedActionAllowGateChange, nil, ""},
		{"unknown_action", tainted, PrivilegedAction("bogus"), nil, "gate_tainted_unknown_action"},
		{"missing_approval", tainted, PrivilegedActionAllowNewDeps, nil, "gate_tainted_privilege_denied"},
		{"triage_denied", tainted, PrivilegedActionAllowGateChange, []PrivilegedApproval{{Action: PrivilegedActionAllowGateChange, ActorLogin: "t", Permission: ActorPermissionTriage}}, "gate_tainted_privilege_denied"},
		{"app_self_approval_denied", tainted, PrivilegedActionAllowGateChange, []PrivilegedApproval{{Action: PrivilegedActionAllowGateChange, ActorLogin: "bot", Permission: ActorPermissionAdmin, IsFactoryApp: true}}, "gate_tainted_privilege_denied"},
		{"empty_login_denied", tainted, PrivilegedActionPolicyOverride, []PrivilegedApproval{{Action: PrivilegedActionPolicyOverride, ActorLogin: "  ", Permission: ActorPermissionWrite}}, "gate_tainted_privilege_denied"},
		{"mismatched_action_denied", tainted, PrivilegedActionAllowNewDeps, []PrivilegedApproval{{Action: PrivilegedActionAllowGateChange, ActorLogin: "a", Permission: ActorPermissionWrite}}, "gate_tainted_privilege_denied"},
		{"write_allows_new_deps", tainted, PrivilegedActionAllowNewDeps, []PrivilegedApproval{{Action: PrivilegedActionAllowNewDeps, ActorLogin: "a", Permission: ActorPermissionWrite}}, ""},
		{"gate_change_covers_protected", tainted, PrivilegedActionProtectedPathEdit, []PrivilegedApproval{{Action: PrivilegedActionAllowGateChange, ActorLogin: "m", Permission: ActorPermissionMaintain}}, ""},
		{"admin_allows_override", tainted, PrivilegedActionPolicyOverride, []PrivilegedApproval{{Action: PrivilegedActionPolicyOverride, ActorLogin: "adm", Permission: ActorPermissionAdmin}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := CheckTaintedPrivilegedAction(tc.tc, tc.action, tc.approvals)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var wfErr *WorkflowError
			if !errors.As(err, &wfErr) || wfErr.Class != ErrorClassTerminalPolicy || wfErr.Code != tc.wantCode {
				t.Fatalf("got %v, want terminal_policy:%s", err, tc.wantCode)
			}
		})
	}
}

func TestEvaluateDispatchGate_TaintEnforcement(t *testing.T) {
	t.Parallel()

	// 1. Trusted write author remains untainted; external author marks outside_text taint.
	inTrusted := validDispatchInput()
	inTrusted.Issue.AuthorLogin, inTrusted.Issue.AuthorPermission = "alice", ActorPermissionWrite
	if res, err := EvaluateDispatchGate(context.Background(), inTrusted); err != nil || !res.Allowed || res.Taint.HasOutsideText() {
		t.Fatalf("trusted write author should remain untainted: allowed=%v taint=%+v err=%v", res.Allowed, res.Taint, err)
	}
	in1 := validDispatchInput()
	in1.Issue.AuthorLogin, in1.Issue.AuthorPermission = "ext", ActorPermissionNone
	if res, err := EvaluateDispatchGate(context.Background(), in1); err != nil || !res.Allowed || !res.Taint.HasOutsideText() {
		t.Fatalf("tainted non-privileged task: allowed=%v taint=%+v err=%v", res.Allowed, res.Taint, err)
	}

	// 2. Tainted factory:allow-gate-change applied by Factory App fails closed at step 9.
	in2 := validDispatchInput()
	in2.Issue.AuthorLogin, in2.Issue.AuthorPermission = "ext", ActorPermissionRead
	in2.Issue.Labels = append(in2.Issue.Labels, LabelAllowGateChange)
	in2.LabelActors = append(in2.LabelActors, LabelActorEvent{Label: LabelAllowGateChange, ActorLogin: "factory-app", IsFactoryApp: true})
	var wfErr *WorkflowError
	if res, err := EvaluateDispatchGate(context.Background(), in2); err == nil || res.Allowed || res.FailedStep != 9 || !res.Taint.HasOutsideText() || !errors.As(err, &wfErr) || wfErr.Code != "gate_tainted_privilege_denied" {
		t.Fatalf("expected step 9 gate_tainted_privilege_denied, got allowed=%v step=%d taint=%+v err=%v", res.Allowed, res.FailedStep, res.Taint, err)
	}

	// 3. Tainted repo config sandbox.allow_new_deps fails without write approval, passes with write label actor.
	in3 := validDispatchInput()
	in3.TaintSources = []TaintSource{{Kind: TaintOutsideText, Origin: "external_comment", Untrusted: true}}
	in3.RepoConfig.Sandbox.AllowNewDeps = true
	if res, err := EvaluateDispatchGate(context.Background(), in3); err == nil || res.FailedStep != 9 {
		t.Fatalf("expected step 9 rejection for tainted allow_new_deps, got step=%d err=%v", res.FailedStep, err)
	}
	in3.Issue.Labels = append(in3.Issue.Labels, LabelAllowNewDeps)
	in3.LabelActors = append(in3.LabelActors, LabelActorEvent{Label: LabelAllowNewDeps, ActorLogin: "alice", Permission: ActorPermissionWrite})
	if res, err := EvaluateDispatchGate(context.Background(), in3); err != nil || !res.Allowed {
		t.Fatalf("expected write approval to allow tainted allow_new_deps, got allowed=%v err=%v", res.Allowed, err)
	}

	// 4. Tainted protected_path_edit fails without approval and passes with admin approval.
	in4 := validDispatchInput()
	in4.Issue.AuthorUntrusted = true
	in4.PrivilegedActions = []PrivilegedAction{PrivilegedActionProtectedPathEdit}
	if res, err := EvaluateDispatchGate(context.Background(), in4); err == nil || res.FailedStep != 9 {
		t.Fatalf("expected step 9 denial, got step=%d err=%v", res.FailedStep, err)
	}
	in4.PrivilegedApprovals = []PrivilegedApproval{{Action: PrivilegedActionProtectedPathEdit, ActorLogin: "bob", Permission: ActorPermissionAdmin}}
	if res, err := EvaluateDispatchGate(context.Background(), in4); err != nil || !res.Allowed {
		t.Fatalf("expected admin approval to allow protected_path_edit, got allowed=%v err=%v", res.Allowed, err)
	}
}
