package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

const githubNoreplyDomain = "users.noreply.github.com"

// ResolveCoAuthor resolves a GitHub login to an immutable
// `<id>+<login>@users.noreply.github.com` co-author identity.
func (c *Client) ResolveCoAuthor(ctx context.Context, login string) (forge.CoAuthor, error) {
	trimmed := strings.TrimSpace(login)
	if isBlank(trimmed) {
		return forge.CoAuthor{}, errors.New("resolve co-author: login is required")
	}

	endpoint := fmt.Sprintf("/users/%s", url.PathEscape(trimmed))
	var raw ghUserProfile
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw, nil, false); err != nil {
		return forge.CoAuthor{}, fmt.Errorf("resolve co-author %q: %w", trimmed, err)
	}

	if raw.ID <= 0 {
		return forge.CoAuthor{}, fmt.Errorf("resolve co-author %q: missing positive user id", trimmed)
	}

	resolvedLogin := strings.TrimSpace(raw.Login)
	if isBlank(resolvedLogin) {
		resolvedLogin = trimmed
	}

	name := strings.TrimSpace(raw.Name)
	if isBlank(name) {
		name = resolvedLogin
	}

	return forge.CoAuthor{
		ID:    raw.ID,
		Login: resolvedLogin,
		Name:  name,
		Email: fmt.Sprintf("%d+%s@%s", raw.ID, resolvedLogin, githubNoreplyDomain),
	}, nil
}

// FormatCoAuthorTrailer formats a git `Co-authored-by:` trailer line from a CoAuthor.
func FormatCoAuthorTrailer(ca forge.CoAuthor) string {
	name := strings.TrimSpace(ca.Name)
	if isBlank(name) {
		name = strings.TrimSpace(ca.Login)
	}
	return fmt.Sprintf("Co-authored-by: %s <%s>", name, strings.TrimSpace(ca.Email))
}

type ghUserProfile struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
	Email string `json:"email"`
}
