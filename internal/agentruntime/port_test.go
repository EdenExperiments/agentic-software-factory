package agentruntime

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestCanonicalRunID_ValidationAndFormatting(t *testing.T) {
	t.Parallel()

	assertValidAndInvalidCanonicalRunIDs(t)
	id := assertCanonicalRunIDFormattingAndNames(t)
	assertCanonicalRunIDErrors(t, id)
}

func assertValidAndInvalidCanonicalRunIDs(t *testing.T) {
	t.Helper()
	validCases := []string{
		"r1",
		"run-1",
		"Acme_Repo-i42-e1-r1-writer-a1",
		strings.Repeat("a", MaxCanonicalRunIDLen),
	}
	for _, tc := range validCases {
		id, err := ParseCanonicalRunID(tc)
		if err != nil {
			t.Fatalf("ParseCanonicalRunID(%q) unexpected error: %v", tc, err)
		}
		if id.String() != tc {
			t.Fatalf("expected %q, got %q", tc, id.String())
		}
		if err := ValidateCanonicalRunID(tc); err != nil {
			t.Fatalf("ValidateCanonicalRunID(%q) unexpected error: %v", tc, err)
		}
	}

	invalidCases := []string{
		"", "a", " ", " run-1", "run-1 ", "-leading-dash", ".leading-dot", "_leading-underscore",
		"trailing-dot.", "double..dot", "..", "org/repo#1:e1:r1:writer:a1", "org/repo",
		`org\repo`, "run:1", "run#1", "run 1", "run$(id)", strings.Repeat("a", MaxCanonicalRunIDLen+1),
	}
	for _, tc := range invalidCases {
		if _, err := ParseCanonicalRunID(tc); !errors.Is(err, ErrInvalidRunID) {
			t.Fatalf("ParseCanonicalRunID(%q) expected ErrInvalidRunID, got %v", tc, err)
		}
	}
}

func assertCanonicalRunIDFormattingAndNames(t *testing.T) CanonicalRunID {
	t.Helper()
	id, err := FormatCanonicalRunID("Acme/My.Repo", 42, 1, 2, config.LaneWriter, 3)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID failed: %v", err)
	}
	if err := id.Validate(); err != nil {
		t.Fatalf("formatted id %q invalid: %v", id, err)
	}
	if !strings.Contains(id.String(), "-i42-e1-r2-writer-a3") {
		t.Fatalf("expected episode coordinates in %q", id)
	}

	// Collision check: "org-a/b" vs "org/a-b" must remain distinct.
	idA, err := FormatCanonicalRunID("org-a/b", 1, 0, 1, config.LaneWriter, 1)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID A failed: %v", err)
	}
	idB, err := FormatCanonicalRunID("org/a-b", 1, 0, 1, config.LaneWriter, 1)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID B failed: %v", err)
	}
	if idA == idB {
		t.Fatalf("expected distinct run IDs for distinct repos, got %q", idA)
	}

	longRepo := strings.Repeat("orgname/", 8) + strings.Repeat("reponame-", 8)
	longID, err := FormatCanonicalRunID(longRepo, 999, 2, 3, config.LaneCIFix, 4)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID long repo failed: %v", err)
	}
	if len(longID) > MaxCanonicalRunIDLen {
		t.Fatalf("expected length <= %d, got %d (%q)", MaxCanonicalRunIDLen, len(longID), longID)
	}
	return id
}

func assertCanonicalRunIDErrors(t *testing.T, id CanonicalRunID) {
	t.Helper()
	cname, err := id.ContainerName("factory-oc")
	if err != nil {
		t.Fatalf("ContainerName failed: %v", err)
	}
	if !strings.HasPrefix(cname, "factory-oc-") {
		t.Fatalf("unexpected container name %q", cname)
	}
	vname, err := id.SessionVolumeName()
	if err != nil {
		t.Fatalf("SessionVolumeName failed: %v", err)
	}
	if !strings.HasPrefix(vname, "factory-session-") {
		t.Fatalf("unexpected volume name %q", vname)
	}

	if _, err := FormatCanonicalRunID("", 1, 0, 1, config.LaneWriter, 1); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID for empty repo, got %v", err)
	}
	if _, err := FormatCanonicalRunID("org/repo", 1, 0, 1, config.LaneWriter, 0); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID for attempt 0, got %v", err)
	}
	if _, err := FormatSessionScope("org/repo", 0, 0, 1, config.LaneWriter); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID for issue 0, got %v", err)
	}
	if _, err := id.ContainerName(strings.Repeat("x", MaxDockerNameLen)); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID for oversized container name, got %v", err)
	}
}

func TestCanonicalRunScope_AndLaneMapping(t *testing.T) {
	t.Parallel()

	assertCanonicalRunScopeParsing(t)
	assertRunScopeForLaneMappings(t)
}

func assertCanonicalRunScopeParsing(t *testing.T) {
	t.Helper()
	assertWriterScopeParsing(t)
	assertUntrustedScopeParsing(t)
	if _, err := ParseCanonicalRunScope("unknown"); !errors.Is(err, ErrInvalidRunScope) {
		t.Fatalf("expected ErrInvalidRunScope, got %v", err)
	}
}

func assertWriterScopeParsing(t *testing.T) {
	t.Helper()
	scopeW, err := ParseCanonicalRunScope("writer")
	if err != nil || !scopeW.IsWriter() || scopeW.IsUntrusted() || scopeW.ExecutionPath() != "path_b" {
		t.Fatalf("unexpected writer scope result: %q, err=%v", scopeW, err)
	}
	scopeB, err := ParseCanonicalRunScope("path_b")
	if err != nil || scopeB != RunScopeWriter {
		t.Fatalf("expected path_b -> writer, got %q, err=%v", scopeB, err)
	}
}

func assertUntrustedScopeParsing(t *testing.T) {
	t.Helper()
	scopeU, err := ParseCanonicalRunScope("UNTRUSTED")
	if err != nil || !scopeU.IsUntrusted() || scopeU.IsWriter() || scopeU.ExecutionPath() != "path_a" {
		t.Fatalf("unexpected untrusted scope result: %q, err=%v", scopeU, err)
	}
	scopeA, err := ParseCanonicalRunScope("path-a")
	if err != nil || scopeA != RunScopeUntrusted {
		t.Fatalf("expected path-a -> untrusted, got %q, err=%v", scopeA, err)
	}
}

func assertRunScopeForLaneMappings(t *testing.T) {
	t.Helper()
	if RunScopeForLane(config.LanePRReview, false) != RunScopeUntrusted {
		t.Fatal("expected LanePRReview -> untrusted")
	}
	if RunScopeForLane(config.LaneWriter, true) != RunScopeUntrusted {
		t.Fatal("expected external PR -> untrusted")
	}
	if RunScopeForLane(config.LaneWriter, false) != RunScopeWriter {
		t.Fatal("expected internal Writer -> writer")
	}
	if RunScopeForLane(config.LaneReviewer, false) != RunScopeWriter {
		t.Fatal("expected Path B internal Reviewer -> writer")
	}
}

func TestRunRequest_AndMountValidation(t *testing.T) {
	t.Parallel()

	assertRunRequestValidationAndStates(t)
	assertMountAndSessionSpecs(t)
}

func assertRunRequestValidationAndStates(t *testing.T) {
	t.Helper()
	validReq := RunRequest{
		RunID:        "run-writer-1",
		RepoFullName: "org/repo",
		Lane:         config.LaneWriter,
		Scope:        RunScopeWriter,
		WorkspaceDir: "/var/lib/factoryd/ws/run-1",
	}
	if err := validReq.Validate(); err != nil {
		t.Fatalf("valid RunRequest failed validation: %v", err)
	}

	untrustedWithRegProxy := validReq
	untrustedWithRegProxy.Scope = RunScopeUntrusted
	untrustedWithRegProxy.RegProxyURL = DefaultWriterRegProxyURL
	err := untrustedWithRegProxy.Validate()
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy error for regproxy on untrusted scope, got %v", err)
	}

	badID := validReq
	badID.RunID = "bad/id"
	if !errors.Is(badID.Validate(), ErrInvalidRunID) {
		t.Fatalf("expected ErrInvalidRunID, got %v", badID.Validate())
	}

	if !RunStateSucceeded.IsTerminal() || !RunStateFailed.IsTerminal() || !RunStateCancelled.IsTerminal() || !RunStateTimedOut.IsTerminal() {
		t.Fatal("expected terminal RunStates to report IsTerminal() == true")
	}
	if RunStatePending.IsTerminal() || RunStateStarting.IsTerminal() || RunStateRunning.IsTerminal() {
		t.Fatal("expected active RunStates to report IsTerminal() == false")
	}
}

func assertMountAndSessionSpecs(t *testing.T) {
	t.Helper()
	m := MountSpec{
		Type:     MountTypeBind,
		Source:   "/var/lib/factoryd/cache",
		Target:   "/go/pkg/mod",
		ReadOnly: true,
	}
	arg, err := m.DockerMountArg()
	if err != nil {
		t.Fatalf("DockerMountArg failed: %v", err)
	}
	if arg != "type=bind,src=/var/lib/factoryd/cache,dst=/go/pkg/mod,readonly" {
		t.Fatalf("unexpected mount arg %q", arg)
	}

	for _, badMount := range []MountSpec{
		{Type: MountTypeBind, Source: "relative/path", Target: "/workspace"},
		{Type: MountTypeBind, Source: "/abs/path,readonly", Target: "/workspace"},
		{Type: MountTypeBind, Source: "/abs/path:bad", Target: "/workspace"},
		{Type: MountTypeBind, Source: "/abs/path", Target: "relative"},
		{Type: MountTypeVolume, Source: "-bad-vol", Target: "/session"},
		{Type: MountType("tmpfs"), Source: "/tmp", Target: "/tmp"},
	} {
		if err := badMount.Validate(); err == nil {
			t.Fatalf("expected validation error for %+v", badMount)
		}
	}

	sess := SessionVolumeSpec{Source: "factory-session-acme-1"}
	sm, err := sess.ToMountSpec()
	if err != nil {
		t.Fatalf("SessionVolumeSpec.ToMountSpec failed: %v", err)
	}
	if sm.Type != MountTypeVolume || sm.Target != DefaultSessionMountPath || sm.ReadOnly {
		t.Fatalf("unexpected session mount %+v", sm)
	}
}

func TestRunHandle_ServerAuthExcludedFromJSON(t *testing.T) {
	t.Parallel()

	testVal := "ephemeral-oc-" + "never-persist"
	h := RunHandle{
		RunID:      "run-json-1",
		Scope:      RunScopeWriter,
		Endpoint:   "http://10.200.28.50:4096",
		ServerAuth: testVal,
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal(RunHandle): %v", err)
	}
	if strings.Contains(string(raw), testVal) || strings.Contains(string(raw), "server_auth") || strings.Contains(string(raw), "ServerAuth") {
		t.Fatalf("RunHandle JSON leaked ServerAuth: %s", string(raw))
	}
}
