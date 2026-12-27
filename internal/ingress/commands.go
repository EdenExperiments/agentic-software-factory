package ingress

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

// SlashCommandName identifies a core collaborator slash command.
type SlashCommandName string

const (
	SlashCommandApprove SlashCommandName = "approve"
	SlashCommandRetry   SlashCommandName = "retry"
	SlashCommandStop    SlashCommandName = "stop"
)

// IsValid reports whether n is one of the core Slice-3 slash commands.
func (n SlashCommandName) IsValid() bool {
	switch n {
	case SlashCommandApprove, SlashCommandRetry, SlashCommandStop:
		return true
	default:
		return false
	}
}

// ErrPermissionCheckerRequired is returned when trusted slash command parsing is called
// without a repository PermissionChecker.
var ErrPermissionCheckerRequired = errors.New("ingress: permission checker is required for trusted slash commands")

// PermissionChecker resolves a GitHub user's repository permission level.
// forge.GitForgePort satisfies this interface.
type PermissionChecker interface {
	GetUserPermission(ctx context.Context, repo forge.RepoID, login string) (forge.PermissionLevel, error)
}

// SlashCommand represents a parsed (and optionally authorized) core /factory command.
type SlashCommand struct {
	Name        SlashCommandName      `json:"name"`
	Args        []string              `json:"args,omitempty"`
	RawArgs     string                `json:"raw_args,omitempty"`
	RawLine     string                `json:"raw_line"`
	Repo        forge.RepoID          `json:"repo"`
	IssueNumber int64                 `json:"issue_number,omitempty"`
	PRNumber    int64                 `json:"pr_number,omitempty"`
	CommentID   int64                 `json:"comment_id,omitempty"`
	Actor       forge.User            `json:"actor"`
	Permission  forge.PermissionLevel `json:"permission,omitempty"`
	Source      EventSource           `json:"source,omitempty"`
	EventID     string                `json:"event_id,omitempty"`
	OccurredAt  time.Time             `json:"occurred_at,omitempty"`
}

// ToDomainEvent converts cmd into a standalone EventSlashCommand DomainEvent.
func (c SlashCommand) ToDomainEvent() DomainEvent {
	copied := c
	if len(c.Args) > 0 {
		copied.Args = append([]string(nil), c.Args...)
	}
	return DomainEvent{
		ID:          c.EventID,
		Type:        EventSlashCommand,
		Source:      c.Source,
		Repo:        c.Repo,
		IssueNumber: c.IssueNumber,
		PRNumber:    c.PRNumber,
		Actor:       c.Actor,
		CommentID:   c.CommentID,
		CommentBody: c.RawLine,
		OccurredAt:  c.OccurredAt,
		Command:     &copied,
	}
}

// SlashCommandSink receives authorized structured slash command events.
type SlashCommandSink interface {
	HandleSlashCommand(ctx context.Context, cmd SlashCommand) error
}

// ParseSlashCommand parses the first core /factory command (approve|retry|stop) found
// outside fenced code blocks, indented code blocks, blockquotes, and HTML comments.
// Trailing arguments after the command token are captured cleanly in Args and RawArgs.
func ParseSlashCommand(body string) (SlashCommand, bool) {
	line, ok := FindCommandLine(body, func(cmd string) bool {
		return SlashCommandName(cmd).IsValid()
	})
	if !ok {
		return SlashCommand{}, false
	}
	fields := strings.Fields(line)
	name := SlashCommandName(strings.ToLower(fields[1]))
	rawArgs := extractTrailingArgs(line)
	var args []string
	if len(fields) > 2 {
		args = append([]string(nil), fields[2:]...)
	}
	return SlashCommand{
		Name:    name,
		Args:    args,
		RawArgs: rawArgs,
		RawLine: line,
	}, true
}

// FindCommandLine scans Markdown text line by line, skipping fenced code blocks,
// indented code blocks, blockquotes, and HTML comments, and returns the first trimmed
// line matching "/factory <cmd> [args...]" where match(strings.ToLower(cmd)) is true.
func FindCommandLine(body string, match func(cmd string) bool) (string, bool) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	scanner := markdownLineScanner{}
	for _, rawLine := range strings.Split(normalized, "\n") {
		if scanner.skipLine(rawLine) {
			continue
		}
		trimmed := strings.TrimSpace(rawLine)
		if cmd, ok := parseCommandToken(trimmed); ok && (match == nil || match(cmd)) {
			return trimmed, true
		}
	}
	return "", false
}

// ParseTrustedSlashCommand parses a core /factory command and verifies that actor is not
// a bot and holds repository permission >= write (rejecting none, read, and triage).
func ParseTrustedSlashCommand(
	ctx context.Context,
	checker PermissionChecker,
	repo forge.RepoID,
	actor forge.User,
	body string,
) (SlashCommand, bool, error) {
	if checker == nil {
		return SlashCommand{}, false, ErrPermissionCheckerRequired
	}
	cmd, ok := ParseSlashCommand(body)
	if !ok {
		return SlashCommand{}, false, nil
	}
	login := strings.TrimSpace(actor.Login)
	if login == "" || strings.EqualFold(strings.TrimSpace(actor.Type), "Bot") {
		return SlashCommand{}, false, nil
	}
	perm, err := checker.GetUserPermission(ctx, repo, login)
	if err != nil {
		return SlashCommand{}, false, err
	}
	if !perm.HasWriteAccess() {
		return SlashCommand{}, false, nil
	}
	cmd.Repo = repo
	cmd.Actor = actor
	cmd.Permission = perm
	return cmd, true, nil
}

func attachAuthorizedCommand(ctx context.Context, checker PermissionChecker, ev *DomainEvent) error {
	if checker == nil || ev == nil || !isCommentEventType(ev.Type) {
		return nil
	}
	cmd, ok, err := ParseTrustedSlashCommand(ctx, checker, ev.Repo, ev.Actor, ev.CommentBody)
	if err != nil || !ok {
		return err
	}
	cmd.IssueNumber = ev.IssueNumber
	cmd.PRNumber = ev.PRNumber
	cmd.CommentID = ev.CommentID
	cmd.Source = ev.Source
	cmd.EventID = ev.ID
	cmd.OccurredAt = ev.OccurredAt
	ev.Command = &cmd
	return nil
}

func dispatchCommandSink(ctx context.Context, sink SlashCommandSink, cmd *SlashCommand) error {
	if sink == nil || cmd == nil {
		return nil
	}
	copied := *cmd
	if len(cmd.Args) > 0 {
		copied.Args = append([]string(nil), cmd.Args...)
	}
	return sink.HandleSlashCommand(ctx, copied)
}

func isCommentEventType(t EventType) bool {
	switch t {
	case EventIssueCommentCreated, EventIssueCommentEdited, EventPullRequestReviewCommentAdded:
		return true
	case EventIssueOpened, EventIssueEdited, EventIssueLabeled, EventIssueUnlabeled,
		EventIssueClosed, EventIssueReopened, EventPullRequestOpened, EventPullRequestSynchronize,
		EventPullRequestLabeled, EventPullRequestUnlabeled, EventPullRequestReadyForReview,
		EventPullRequestMerged, EventPullRequestClosedUnmerged, EventPullRequestReviewSubmitted,
		EventCheckRunCompleted, EventCommitStatusUpdated, EventMergeableStateUpdated,
		EventSlashCommand:
		return false
	default:
		return false
	}
}

func parseCommandToken(trimmedLine string) (string, bool) {
	if trimmedLine == "" || strings.HasPrefix(trimmedLine, ">") {
		return "", false
	}
	fields := strings.Fields(trimmedLine)
	if len(fields) < 2 || !strings.EqualFold(fields[0], "/factory") {
		return "", false
	}
	return strings.ToLower(fields[1]), true
}

func extractTrailingArgs(trimmedLine string) string {
	// Skip "/factory", whitespace, "<cmd>", and following whitespace while preserving raw arg text.
	s := trimmedLine
	if len(s) < len("/factory") {
		return ""
	}
	s = strings.TrimLeft(s[len("/factory"):], " \t")
	idx := strings.IndexAny(s, " \t")
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(s[idx:])
}

type markdownLineScanner struct {
	fenceChar rune
	fenceLen  int
	inComment bool
}

func (s *markdownLineScanner) skipLine(rawLine string) bool {
	if s.inComment {
		if end := strings.Index(rawLine, "-->"); end >= 0 {
			s.inComment = false
		}
		return true
	}
	if s.fenceLen > 0 {
		if isClosingFence(rawLine, s.fenceChar, s.fenceLen) {
			s.fenceChar = 0
			s.fenceLen = 0
		}
		return true
	}
	if ch, n := openingFence(rawLine); n > 0 {
		s.fenceChar = ch
		s.fenceLen = n
		return true
	}
	if isIndentedCodeLine(rawLine) {
		return true
	}
	trimmed := strings.TrimSpace(rawLine)
	if strings.HasPrefix(trimmed, "<!--") {
		if !strings.Contains(trimmed[4:], "-->") {
			s.inComment = true
		}
		return true
	}
	return strings.HasPrefix(trimmed, ">")
}

func openingFence(rawLine string) (rune, int) {
	s := stripUpToThreeSpaces(rawLine)
	if len(s) < 3 {
		return 0, 0
	}
	ch := rune(s[0])
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	count := countLeadingChar(s, byte(ch))
	if count < 3 {
		return 0, 0
	}
	// Backtick info strings cannot contain backticks per CommonMark.
	if ch == '`' && strings.ContainsRune(s[count:], '`') {
		return 0, 0
	}
	return ch, count
}

func isClosingFence(rawLine string, fenceChar rune, minLen int) bool {
	var b byte
	switch fenceChar {
	case '`':
		b = '`'
	case '~':
		b = '~'
	default:
		return false
	}
	s := stripUpToThreeSpaces(rawLine)
	count := countLeadingChar(s, b)
	if count < minLen {
		return false
	}
	return strings.TrimSpace(s[count:]) == ""
}

func isIndentedCodeLine(rawLine string) bool {
	return strings.HasPrefix(rawLine, "    ") || strings.HasPrefix(rawLine, "\t")
}

func stripUpToThreeSpaces(s string) string {
	i := 0
	for i < len(s) && i < 3 && s[i] == ' ' {
		i++
	}
	return s[i:]
}

func countLeadingChar(s string, b byte) int {
	i := 0
	for i < len(s) && s[i] == b {
		i++
	}
	return i
}
