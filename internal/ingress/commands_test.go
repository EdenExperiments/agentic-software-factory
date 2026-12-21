package ingress_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type stubPermissionChecker struct {
	mu    sync.Mutex
	perms map[string]forge.PermissionLevel
	err   error
	calls int
}

func (s *stubPermissionChecker) GetUserPermission(_ context.Context, _ forge.RepoID, login string) (forge.PermissionLevel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return forge.PermissionNone, s.err
	}
	return s.perms[login], nil
}

func (s *stubPermissionChecker) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type recordingCommandSink struct {
	mu   sync.Mutex
	cmds []ingress.SlashCommand
}

func (r *recordingCommandSink) HandleSlashCommand(_ context.Context, cmd ingress.SlashCommand) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cmds = append(r.cmds, cmd)
	return nil
}

func (r *recordingCommandSink) Commands() []ingress.SlashCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.cmds)
}

func TestParseSlashCommand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		body        string
		wantOK      bool
		wantName    ingress.SlashCommandName
		wantArgs    []string
		wantRawArgs string
	}{
		{
			name:     "approve_simple",
			body:     "/factory approve",
			wantOK:   true,
			wantName: ingress.SlashCommandApprove,
		},
		{
			name:     "retry_simple",
			body:     "/factory retry",
			wantOK:   true,
			wantName: ingress.SlashCommandRetry,
		},
		{
			name:     "stop_simple",
			body:     "/factory stop",
			wantOK:   true,
			wantName: ingress.SlashCommandStop,
		},
		{
			name:        "case_insensitive_with_trailing_args",
			body:        "  /FACTORY  Approve   LGTM,  ship it!  ",
			wantOK:      true,
			wantName:    ingress.SlashCommandApprove,
			wantArgs:    []string{"LGTM,", "ship", "it!"},
			wantRawArgs: "LGTM,  ship it!",
		},
		{
			name:        "crlf_multiline_with_prose",
			body:        "Looks good.\r\n/factory retry after-flake\r\nThanks!",
			wantOK:      true,
			wantName:    ingress.SlashCommandRetry,
			wantArgs:    []string{"after-flake"},
			wantRawArgs: "after-flake",
		},
		{
			name:        "stop_with_flag_reason",
			body:        "/factory stop --reason=\"superseded\"",
			wantOK:      true,
			wantName:    ingress.SlashCommandStop,
			wantArgs:    []string{`--reason="superseded"`},
			wantRawArgs: `--reason="superseded"`,
		},
		{
			name:   "ignores_backtick_fenced_block",
			body:   "Example:\n```markdown\n/factory stop\n```\nDone.",
			wantOK: false,
		},
		{
			name:     "parses_command_after_fenced_block",
			body:     "````\n/factory stop\n```\nstill inside\n````\n/factory retry",
			wantOK:   true,
			wantName: ingress.SlashCommandRetry,
		},
		{
			name:   "ignores_tilde_fenced_block",
			body:   "~~~sh\n/factory approve\n~~~",
			wantOK: false,
		},
		{
			name:   "ignores_indented_code_block_spaces",
			body:   "    /factory stop",
			wantOK: false,
		},
		{
			name:   "ignores_indented_code_block_tab",
			body:   "\t/factory retry",
			wantOK: false,
		},
		{
			name:   "ignores_blockquote",
			body:   "> /factory approve\n > /factory stop",
			wantOK: false,
		},
		{
			name:   "ignores_inline_code",
			body:   "`/factory stop`",
			wantOK: false,
		},
		{
			name:   "ignores_html_comment_single_and_multiline",
			body:   "<!-- /factory stop -->\n<!--\n/factory approve\n-->",
			wantOK: false,
		},
		{
			name:        "parses_command_after_html_comment",
			body:        "<!-- note\n/factory stop\n-->\n/factory approve now",
			wantOK:      true,
			wantName:    ingress.SlashCommandApprove,
			wantArgs:    []string{"now"},
			wantRawArgs: "now",
		},
		{
			name:   "ignores_embedded_in_prose",
			body:   "Maybe we should run /factory approve later.",
			wantOK: false,
		},
		{
			name:   "ignores_non_core_commands",
			body:   "/factory review\n/factory rebase\n/factory unknown\n/factory",
			wantOK: false,
		},
		{
			name:     "skips_unknown_line_and_finds_core_command",
			body:     "/factory unknown\n/factory stop",
			wantOK:   true,
			wantName: ingress.SlashCommandStop,
		},
		{
			name:   "empty_body",
			body:   "   \n\t\n",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ingress.ParseSlashCommand(tc.body)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (cmd=%+v)", ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Name != tc.wantName {
				t.Fatalf("name = %q, want %q", got.Name, tc.wantName)
			}
			if !slices.Equal(got.Args, tc.wantArgs) {
				t.Fatalf("args = %v, want %v", got.Args, tc.wantArgs)
			}
			if got.RawArgs != tc.wantRawArgs {
				t.Fatalf("rawArgs = %q, want %q", got.RawArgs, tc.wantRawArgs)
			}
			ev := got.ToDomainEvent()
			if ev.Type != ingress.EventSlashCommand || ev.Command == nil || ev.Command.Name != tc.wantName {
				t.Fatalf("unexpected ToDomainEvent: %+v", ev)
			}
		})
	}
}

func TestParseTrustedSlashCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := forge.RepoID{Owner: "org", Name: "app"}

	cases := []struct {
		name      string
		checker   ingress.PermissionChecker
		actor     forge.User
		body      string
		wantOK    bool
		wantPerm  forge.PermissionLevel
		wantErr   error
		wantCalls int
	}{
		{
			name:    "nil_checker_fails_closed",
			checker: nil,
			actor:   forge.User{Login: "alice"},
			body:    "/factory approve",
			wantErr: ingress.ErrPermissionCheckerRequired,
		},
		{
			name:      "non_command_skips_permission_lookup",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"alice": forge.PermissionWrite}},
			actor:     forge.User{Login: "alice"},
			body:      "just a comment",
			wantOK:    false,
			wantCalls: 0,
		},
		{
			name:      "write_allowed",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"alice": forge.PermissionWrite}},
			actor:     forge.User{Login: "alice"},
			body:      "/factory approve",
			wantOK:    true,
			wantPerm:  forge.PermissionWrite,
			wantCalls: 1,
		},
		{
			name:      "maintain_allowed",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"mod": forge.PermissionMaintain}},
			actor:     forge.User{Login: "mod"},
			body:      "/factory retry",
			wantOK:    true,
			wantPerm:  forge.PermissionMaintain,
			wantCalls: 1,
		},
		{
			name:      "admin_allowed",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"owner": forge.PermissionAdmin}},
			actor:     forge.User{Login: "owner"},
			body:      "/factory stop",
			wantOK:    true,
			wantPerm:  forge.PermissionAdmin,
			wantCalls: 1,
		},
		{
			name:      "triage_rejected",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"triager": forge.PermissionTriage}},
			actor:     forge.User{Login: "triager"},
			body:      "/factory stop",
			wantOK:    false,
			wantCalls: 1,
		},
		{
			name:      "read_rejected",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"reader": forge.PermissionRead}},
			actor:     forge.User{Login: "reader"},
			body:      "/factory retry",
			wantOK:    false,
			wantCalls: 1,
		},
		{
			name:      "none_rejected",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{}},
			actor:     forge.User{Login: "outsider"},
			body:      "/factory approve",
			wantOK:    false,
			wantCalls: 1,
		},
		{
			name:      "bot_rejected_even_with_admin",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{"bot[bot]": forge.PermissionAdmin}},
			actor:     forge.User{Login: "bot[bot]", Type: "Bot"},
			body:      "/factory approve",
			wantOK:    false,
			wantCalls: 0,
		},
		{
			name:      "empty_login_rejected",
			checker:   &stubPermissionChecker{perms: map[string]forge.PermissionLevel{}},
			actor:     forge.User{Login: "   "},
			body:      "/factory stop",
			wantOK:    false,
			wantCalls: 0,
		},
		{
			name:      "checker_error_propagated",
			checker:   &stubPermissionChecker{err: errors.New("github 503")},
			actor:     forge.User{Login: "alice"},
			body:      "/factory retry",
			wantCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd, ok, err := ingress.ParseTrustedSlashCommand(ctx, tc.checker, repo, tc.actor, tc.body)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.name == "checker_error_propagated" {
				if err == nil {
					t.Fatal("expected error from permission checker")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && (cmd.Permission != tc.wantPerm || cmd.Repo != repo || cmd.Actor.Login != tc.actor.Login) {
				t.Fatalf("unexpected cmd metadata: %+v", cmd)
			}
			if st, isStub := tc.checker.(*stubPermissionChecker); isStub && st.Calls() != tc.wantCalls {
				t.Fatalf("checker calls = %d, want %d", st.Calls(), tc.wantCalls)
			}
		})
	}
}

func TestPoller_SurfacesTrustedSlashCommandsOnly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	perms := &stubPermissionChecker{
		perms: map[string]forge.PermissionLevel{
			"alice":   forge.PermissionWrite,
			"triager": forge.PermissionTriage,
		},
	}
	client := &fakePollerClient{
		issueCommentResp: forge.ConditionalResponse[forge.Comment]{
			ETag:         `"etag-ic"`,
			MaxUpdatedAt: &now,
			Items: []forge.Comment{
				{ID: 1, IssueNumber: 10, Author: forge.User{Login: "alice"}, Body: "/factory approve LGTM", CreatedAt: now, UpdatedAt: now},
				{ID: 2, IssueNumber: 10, Author: forge.User{Login: "triager"}, Body: "/factory stop", CreatedAt: now, UpdatedAt: now},
				{ID: 3, IssueNumber: 10, Author: forge.User{Login: "alice"}, Body: "```\n/factory stop\n```", CreatedAt: now, UpdatedAt: now},
			},
		},
		prCommentResp: forge.ConditionalResponse[forge.Comment]{
			ETag:         `"etag-pc"`,
			MaxUpdatedAt: &now,
			Items: []forge.Comment{
				{ID: 4, PRNumber: 20, Author: forge.User{Login: "alice"}, Body: "/factory retry", CreatedAt: now, UpdatedAt: now},
			},
		},
	}
	sink := ingress.NewMemoryEventSink()
	cmdSink := &recordingCommandSink{}
	etagCache := ingress.NewMemoryETagCacheStore()
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:       []forge.RepoID{repo},
		Client:      client,
		ETagCache:   etagCache,
		Sink:        sink,
		CommandSink: cmdSink,
		Permissions: perms,
		Clock:       core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce: %v", err)
	}
	events := sink.Events()
	if len(events) != 4 {
		t.Fatalf("expected 4 comment events, got %d", len(events))
	}
	if events[0].Command == nil || events[0].Command.Name != ingress.SlashCommandApprove || events[0].Command.RawArgs != "LGTM" {
		t.Fatalf("expected authorized approve command on events[0], got %+v", events[0].Command)
	}
	if events[1].Command != nil {
		t.Fatalf("expected untrusted triage command stripped, got %+v", events[1].Command)
	}
	if events[2].Command != nil {
		t.Fatalf("expected fenced code block ignored, got %+v", events[2].Command)
	}
	if events[3].Command == nil || events[3].Command.Name != ingress.SlashCommandRetry || events[3].Command.PRNumber != 20 {
		t.Fatalf("expected authorized retry command on events[3], got %+v", events[3].Command)
	}
	cmds := cmdSink.Commands()
	if len(cmds) != 2 || cmds[0].Name != ingress.SlashCommandApprove || cmds[1].Name != ingress.SlashCommandRetry {
		t.Fatalf("expected 2 commands dispatched to CommandSink, got %+v", cmds)
	}
}

func TestPoller_PermissionErrorSkipsETagPersist(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	etagCache := ingress.NewMemoryETagCacheStore()
	client := &fakePollerClient{
		issueCommentResp: forge.ConditionalResponse[forge.Comment]{
			ETag:         `"etag-ic-new"`,
			MaxUpdatedAt: &now,
			Items: []forge.Comment{
				{ID: 9, IssueNumber: 10, Author: forge.User{Login: "alice"}, Body: "/factory stop", CreatedAt: now, UpdatedAt: now},
			},
		},
	}
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:       []forge.RepoID{repo},
		Client:      client,
		ETagCache:   etagCache,
		Sink:        ingress.NewMemoryEventSink(),
		Permissions: &stubPermissionChecker{err: errors.New("api down")},
		Clock:       core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	if _, err := poller.PollRepoOnce(context.Background(), repo); err == nil {
		t.Fatal("expected error from permission checker")
	}
	if _, ok, _ := etagCache.Get(context.Background(), "org/app:issue_comments"); ok {
		t.Fatal("etagCache must not persist when slash command authorization fails")
	}
}

func TestWebhookHandler_SurfacesTrustedSlashCommandsOnly(t *testing.T) {
	t.Parallel()
	const whSecret = "wh-secret-32b"
	perms := &stubPermissionChecker{
		perms: map[string]forge.PermissionLevel{
			"alice":   forge.PermissionWrite,
			"triager": forge.PermissionTriage,
			"reader":  forge.PermissionRead,
		},
	}
	sink := ingress.NewMemoryEventSink()
	cmdSink := &recordingCommandSink{}
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret:      whSecret,
		Sink:        sink,
		CommandSink: cmdSink,
		Permissions: perms,
		Clock:       core.FixedClock{Time: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	cases := []struct {
		ev       string
		delivery string
		body     string
		wantCmd  bool
		wantName ingress.SlashCommandName
	}{
		{"issue_comment", "sc-1", `{"action":"created","issue":{"number":5},"comment":{"id":1,"body":"/factory retry"},"repository":{"full_name":"org/app"},"sender":{"id":1,"login":"alice"}}`, true, ingress.SlashCommandRetry},
		{"issue_comment", "sc-2", `{"action":"edited","issue":{"number":5},"comment":{"id":2,"body":"/factory stop now"},"repository":{"full_name":"org/app"},"sender":{"id":1,"login":"alice"}}`, true, ingress.SlashCommandStop},
		{"issue_comment", "sc-3", `{"action":"created","issue":{"number":5},"comment":{"id":3,"body":"/factory approve"},"repository":{"full_name":"org/app"},"sender":{"id":2,"login":"triager"}}`, false, ""},
		{"issue_comment", "sc-4", `{"action":"created","issue":{"number":5},"comment":{"id":4,"body":"/factory retry"},"repository":{"full_name":"org/app"},"sender":{"id":3,"login":"reader"}}`, false, ""},
		{"issue_comment", "sc-5", `{"action":"created","issue":{"number":5},"comment":{"id":5,"body":"> /factory approve"},"repository":{"full_name":"org/app"},"sender":{"id":1,"login":"alice"}}`, false, ""},
		{"pull_request_review_comment", "sc-6", `{"action":"created","pull_request":{"number":8},"comment":{"id":6,"body":"/factory stop"},"repository":{"full_name":"org/app"},"sender":{"id":1,"login":"alice"}}`, true, ingress.SlashCommandStop},
	}

	for _, tc := range cases {
		rec := sendSignedWebhook(t, h, whSecret, tc.ev, tc.delivery, []byte(tc.body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d, want 200", tc.delivery, rec.Code)
		}
	}

	events := sink.Events()
	if len(events) != len(cases) {
		t.Fatalf("expected %d events, got %d", len(cases), len(events))
	}
	for i, tc := range cases {
		if (events[i].Command != nil) != tc.wantCmd {
			t.Fatalf("case %s: command present = %v, want %v", tc.delivery, events[i].Command != nil, tc.wantCmd)
		}
		if tc.wantCmd && events[i].Command.Name != tc.wantName {
			t.Fatalf("case %s: command = %q, want %q", tc.delivery, events[i].Command.Name, tc.wantName)
		}
	}
	cmds := cmdSink.Commands()
	if len(cmds) != 3 {
		t.Fatalf("expected 3 authorized commands in CommandSink, got %d: %+v", len(cmds), cmds)
	}
}

func TestWebhookHandler_SlashCommandPermissionErrorReturns500(t *testing.T) {
	t.Parallel()
	const whSecret = "wh-secret-err"
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret:      whSecret,
		Sink:        ingress.NewMemoryEventSink(),
		Permissions: &stubPermissionChecker{err: errors.New("boom")},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	rec := sendSignedWebhook(t, h, whSecret, "issue_comment", "err-1", []byte(`{"action":"created","issue":{"number":5},"comment":{"id":1,"body":"/factory stop"},"repository":{"full_name":"org/app"},"sender":{"id":1,"login":"alice"}}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on permission check failure, got %d", rec.Code)
	}
}
