package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// LabelActorVerification records the resolved actor and permission for a privileged label.
type LabelActorVerification struct {
	Label        string
	ActorLogin   string
	Permission   forge.PermissionLevel
	IsFactoryApp bool
}

// ListIssueTimeline fetches all timeline events for an issue using Link pagination.
func (c *Client) ListIssueTimeline(ctx context.Context, repo forge.RepoID, number int64) ([]forge.TimelineEvent, error) {
	nextURL := fmt.Sprintf("/repos/%s/%s/issues/%d/timeline?per_page=100",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var out []forge.TimelineEvent
	for !isBlank(nextURL) {
		var page []ghTimelineEvent
		hdr, _, err := c.doJSON(ctx, http.MethodGet, nextURL, nil, &page, nil, false)
		if err != nil {
			return nil, fmt.Errorf("list issue timeline #%d: %w", number, err)
		}
		for _, ev := range page {
			out = append(out, ev.toForge())
		}
		nextURL = parseLinkNext(hdr.Get("Link"))
	}
	return out, nil
}

// GetIssueTimeline is an alias for ListIssueTimeline for on-demand timeline callers.
func (c *Client) GetIssueTimeline(ctx context.Context, repo forge.RepoID, number int64) ([]forge.TimelineEvent, error) {
	return c.ListIssueTimeline(ctx, repo, number)
}

// GetCollaboratorPermission fetches a collaborator's permission level on a repository.
// Blank usernames return PermissionNone without making an API request.
func (c *Client) GetCollaboratorPermission(
	ctx context.Context,
	repo forge.RepoID,
	username string,
) (forge.PermissionLevel, error) {
	trimmed := strings.TrimSpace(username)
	if isBlank(trimmed) {
		return forge.PermissionNone, nil
	}
	return c.GetUserPermission(ctx, repo, trimmed)
}

// VerifyTrustedLabels verifies via the issue timeline that every privileged label
// (`factory:ready`, `change:*`, `factory:allow-gate-change`, `factory:allow-new-deps`)
// was applied by a trusted Factory App or a collaborator with permission >= write
// (explicitly rejecting PermissionTriage).
func (c *Client) VerifyTrustedLabels(
	ctx context.Context,
	repo forge.RepoID,
	issueNumber int64,
	labels []string,
	trustedAppLogins ...string,
) ([]LabelActorVerification, error) {
	privileged := filterPrivilegedLabels(labels)
	if len(privileged) == 0 {
		return nil, nil
	}

	timeline, err := c.ListIssueTimeline(ctx, repo, issueNumber)
	if err != nil {
		return nil, err
	}

	latestByLabel := indexLatestLabeledEvents(timeline)
	trustedApps := buildTrustedLoginSet(trustedAppLogins)
	permCache := make(map[string]forge.PermissionLevel)

	results := make([]LabelActorVerification, 0, len(privileged))
	for _, rawLabel := range privileged {
		verification, err := c.verifySingleLabelActor(ctx, repo, rawLabel, latestByLabel, trustedApps, permCache)
		if err != nil {
			return nil, err
		}
		results = append(results, verification)
	}
	return results, nil
}

func (c *Client) verifySingleLabelActor(
	ctx context.Context,
	repo forge.RepoID,
	rawLabel string,
	latestByLabel map[string]forge.TimelineEvent,
	trustedApps map[string]struct{},
	permCache map[string]forge.PermissionLevel,
) (LabelActorVerification, error) {
	key := strings.ToLower(strings.TrimSpace(rawLabel))
	ev, ok := latestByLabel[key]
	if !ok {
		return LabelActorVerification{}, fmt.Errorf("missing timeline labeled event for privileged label %q", rawLabel)
	}

	actorLogin := strings.TrimSpace(ev.Actor.Login)
	if isBlank(actorLogin) {
		return LabelActorVerification{}, fmt.Errorf("privileged label %q has empty actor login", rawLabel)
	}

	if _, isApp := trustedApps[strings.ToLower(actorLogin)]; isApp {
		return LabelActorVerification{
			Label:        rawLabel,
			ActorLogin:   actorLogin,
			Permission:   forge.PermissionWrite,
			IsFactoryApp: true,
		}, nil
	}

	perm, err := c.cachedCollaboratorPermission(ctx, repo, actorLogin, permCache)
	if err != nil {
		return LabelActorVerification{}, err
	}
	if !perm.HasWriteAccess() {
		return LabelActorVerification{}, fmt.Errorf(
			"privileged label %q applied by %q with insufficient permission %q (requires >= write)",
			rawLabel, actorLogin, perm,
		)
	}

	return LabelActorVerification{
		Label:        rawLabel,
		ActorLogin:   actorLogin,
		Permission:   perm,
		IsFactoryApp: false,
	}, nil
}

func (c *Client) cachedCollaboratorPermission(
	ctx context.Context,
	repo forge.RepoID,
	login string,
	cache map[string]forge.PermissionLevel,
) (forge.PermissionLevel, error) {
	cacheKey := strings.ToLower(login)
	if perm, ok := cache[cacheKey]; ok {
		return perm, nil
	}
	perm, err := c.GetCollaboratorPermission(ctx, repo, login)
	if err != nil {
		return forge.PermissionNone, fmt.Errorf("check collaborator permission for %q: %w", login, err)
	}
	cache[cacheKey] = perm
	return perm, nil
}

// ComputeIssueSnapshotHash computes the canonical SHA-256 hex digest of an issue's
// (title + body) for TOCTOU verification, matching workflow.SnapshotHash.
func ComputeIssueSnapshotHash(title, body string) string {
	return workflow.SnapshotHash(title, body)
}

func filterPrivilegedLabels(labels []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(labels))
	for _, raw := range labels {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if !isPrivilegedForgeLabel(norm) {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, raw)
	}
	return out
}

func isPrivilegedForgeLabel(norm string) bool {
	if strings.HasPrefix(norm, "change:") {
		return true
	}
	switch norm {
	case workflow.LabelReady, workflow.LabelAllowGateChange, workflow.LabelAllowNewDeps:
		return true
	default:
		return false
	}
}

func indexLatestLabeledEvents(timeline []forge.TimelineEvent) map[string]forge.TimelineEvent {
	out := make(map[string]forge.TimelineEvent)
	for _, ev := range timeline {
		if ev.Event != "labeled" {
			continue
		}
		lbl := strings.ToLower(strings.TrimSpace(ev.Label))
		if isBlank(lbl) {
			continue
		}
		out[lbl] = ev
	}
	return out
}

func buildTrustedLoginSet(logins []string) map[string]struct{} {
	out := make(map[string]struct{}, len(logins))
	for _, login := range logins {
		norm := strings.ToLower(strings.TrimSpace(login))
		if isBlank(norm) {
			continue
		}
		out[norm] = struct{}{}
	}
	return out
}

type ghTimelineEvent struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	Actor     ghUser    `json:"actor"`
	Label     *ghLabel  `json:"label"`
	CommitID  string    `json:"commit_id"`
	CreatedAt time.Time `json:"created_at"`
}

func (e ghTimelineEvent) toForge() forge.TimelineEvent {
	var labelName string
	if e.Label != nil {
		labelName = e.Label.Name
	}
	return forge.TimelineEvent{
		ID:        e.ID,
		Event:     e.Event,
		Actor:     e.Actor.toForge(),
		Label:     labelName,
		CommitID:  e.CommitID,
		CreatedAt: e.CreatedAt,
	}
}
