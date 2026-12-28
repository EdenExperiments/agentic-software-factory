package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	defaultAPIVersion    = "2022-11-28"
	defaultUserAgent     = "agentic-software-factory"
	maxAPIErrorBodyBytes = 4096
	highWaterTieMargin   = 2 * time.Second
)

// ClientConfig configures the GitHub REST and GraphQL client.
type ClientConfig struct {
	Auth       TokenProvider
	BaseURL    string
	GraphQLURL string
	HTTPClient *http.Client
	Throttler  *WriteThrottler
	Clock      core.Clock
}

// Client implements GitHub REST and GraphQL operations for the split forge ports.
type Client struct {
	auth       TokenProvider
	baseURL    string
	graphQLURL string
	httpClient *http.Client
	throttler  *WriteThrottler
	clock      core.Clock
}

// APIError represents a non-2xx HTTP response from the GitHub API.
type APIError struct {
	StatusCode int
	Message    string
	Body       string
}

// Error formats the APIError for logging and error chains.
func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("github api error (status %d): %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("github api error (status %d)", e.StatusCode)
}

func isStatus(err error, code int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == code
}

// NewClient constructs a GitHub API client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Auth == nil {
		return nil, errors.New("github client: auth provider is required")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGitHubAPIBaseURL
	}

	graphQLURL := strings.TrimSpace(cfg.GraphQLURL)
	if graphQLURL == "" {
		graphQLURL = baseURL + "/graphql"
	}

	httpClient := buildNoRedirectHTTPClient(cfg.HTTPClient)

	clock := cfg.Clock
	if clock == nil {
		clock = wallClock{}
	}

	throttler := cfg.Throttler
	if throttler == nil {
		throttler = NewWriteThrottler(ThrottlerConfig{Clock: clock})
	}

	return &Client{
		auth:       cfg.Auth,
		baseURL:    baseURL,
		graphQLURL: graphQLURL,
		httpClient: httpClient,
		throttler:  throttler,
		clock:      clock,
	}, nil
}

func (c *Client) resolveURL(rawURL string) string {
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		return rawURL
	}
	if strings.HasPrefix(rawURL, "/") {
		return c.baseURL + rawURL
	}
	return c.baseURL + "/" + rawURL
}

type repoScopeCtxKey struct{}

func withRepoScope(ctx context.Context, repo forge.RepoID) context.Context {
	if isBlank(repo.Owner) || isBlank(repo.Name) {
		return ctx
	}
	return context.WithValue(ctx, repoScopeCtxKey{}, repo)
}

func extractRepoFromAPIURL(rawURL string) (forge.RepoID, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return forge.RepoID{}, false
	}
	rest, ok := strings.CutPrefix(strings.TrimPrefix(parsed.EscapedPath(), "/"), "repos/")
	parts := strings.SplitN(rest, "/", 3)
	if !ok || len(parts) < 2 {
		return forge.RepoID{}, false
	}
	owner, err1 := url.PathUnescape(parts[0])
	name, err2 := url.PathUnescape(parts[1])
	if err1 != nil || err2 != nil || isBlank(owner) || isBlank(name) {
		return forge.RepoID{}, false
	}
	return forge.RepoID{Owner: owner, Name: name}, true
}

func (c *Client) resolveRequestAuth(ctx context.Context, rawURL string) (string, int64, error) {
	if rtp, ok := c.auth.(RepoTokenProvider); ok {
		repo, hasRepo := ctx.Value(repoScopeCtxKey{}).(forge.RepoID)
		if !hasRepo || isBlank(repo.Owner) || isBlank(repo.Name) {
			repo, hasRepo = extractRepoFromAPIURL(rawURL)
		}
		if hasRepo {
			return rtp.TokenForRepo(ctx, repo)
		}
	}
	cred, err := c.auth.Token(ctx)
	return cred, c.auth.InstallationID(), err
}

func (c *Client) doRequest(
	ctx context.Context,
	method string,
	rawURL string,
	reqBody any,
	headers map[string]string,
	mutating bool,
) (*http.Response, error) {
	cred, instID, err := c.resolveRequestAuth(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("resolve github credential: %w", err)
	}

	if mutating && c.throttler != nil {
		if err := c.throttler.Wait(ctx, instID); err != nil {
			return nil, fmt.Errorf("write throttler wait: %w", err)
		}
	}

	bodyReader, hasBody, err := encodeRequestBody(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, c.resolveURL(rawURL), bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build github request: %w", err)
	}

	applyStandardHeaders(req, cred, hasBody, headers)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("execute github request: %w", sanitizeHTTPClientError(err))
	}

	c.recordRateLimitHint(resp, instID)
	return resp, nil
}

func encodeRequestBody(reqBody any) (io.Reader, bool, error) {
	if reqBody == nil {
		return nil, false, nil
	}
	encoded, err := json.Marshal(reqBody)
	if err != nil {
		return nil, false, fmt.Errorf("marshal request body: %w", err)
	}
	return bytes.NewReader(encoded), true, nil
}

func applyStandardHeaders(req *http.Request, cred string, hasBody bool, extra map[string]string) {
	req.Header.Set("Authorization", "Bearer "+cred)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", defaultAPIVersion)
	req.Header.Set("User-Agent", defaultUserAgent)
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
}

func (c *Client) recordRateLimitHint(resp *http.Response, instID int64) {
	if c.throttler == nil {
		return
	}
	if resp.StatusCode != http.StatusTooManyRequests &&
		resp.StatusCode != http.StatusForbidden &&
		resp.StatusCode != http.StatusServiceUnavailable {
		return
	}
	if d, ok := ParseRetryAfter(resp.Header.Get("Retry-After"), c.clock.Now().UTC()); ok {
		c.throttler.RecordRetryAfter(instID, d)
	}
}

func (c *Client) doJSON(
	ctx context.Context,
	method string,
	rawURL string,
	reqBody any,
	dst any,
	headers map[string]string,
	mutating bool,
) (http.Header, int, error) {
	resp, err := c.doRequest(ctx, method, rawURL, reqBody, headers, mutating)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		return resp.Header, resp.StatusCode, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, resp.StatusCode, readAPIError(resp)
	}

	if dst != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			return resp.Header, resp.StatusCode, fmt.Errorf("decode github response: %w", err)
		}
	}
	return resp.Header, resp.StatusCode, nil
}

func readAPIError(resp *http.Response) *APIError {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorBodyBytes))
	raw := strings.TrimSpace(string(snippet))
	var parsed struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(snippet, &parsed)
	msg := parsed.Message
	if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(raw), "own pull request") && !strings.Contains(strings.ToLower(msg), "own pull request") {
		msg = strings.TrimSpace(msg + ": " + raw)
	}
	return &APIError{
		StatusCode: resp.StatusCode,
		Message:    msg,
		Body:       raw,
	}
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphQLError struct {
	Message string `json:"message"`
}

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

func (c *Client) doGraphQL(
	ctx context.Context,
	query string,
	variables map[string]any,
	dst any,
	mutating bool,
) error {
	payload := graphQLRequest{
		Query:     query,
		Variables: variables,
	}
	var resp graphQLResponse
	if _, _, err := c.doJSON(ctx, http.MethodPost, c.graphQLURL, payload, &resp, nil, mutating); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("github graphql error: %s", strings.Join(msgs, "; "))
	}
	if dst != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, dst); err != nil {
			return fmt.Errorf("decode graphql data: %w", err)
		}
	}
	return nil
}

func parseLinkNext(linkHeader string) string {
	for _, part := range strings.Split(linkHeader, ",") {
		segments := strings.Split(strings.TrimSpace(part), ";")
		if len(segments) < 2 {
			continue
		}
		rawURL := strings.TrimSpace(segments[0])
		if !strings.HasPrefix(rawURL, "<") || !strings.HasSuffix(rawURL, ">") {
			continue
		}
		if hasRelNext(segments[1:]) {
			return strings.TrimSuffix(strings.TrimPrefix(rawURL, "<"), ">")
		}
	}
	return ""
}

func hasRelNext(params []string) bool {
	for _, p := range params {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "rel") && strings.Trim(strings.TrimSpace(v), `"`) == "next" {
			return true
		}
	}
	return false
}

func parsePollInterval(hdr http.Header) int {
	raw := strings.TrimSpace(hdr.Get("X-Poll-Interval"))
	if raw == "" {
		return 0
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs < 0 {
		return 0
	}
	return secs
}

// GetRepository fetches normalized repository metadata.
func (c *Client) GetRepository(ctx context.Context, repo forge.RepoID) (forge.Repository, error) {
	var raw ghRepository
	path := fmt.Sprintf("/repos/%s/%s", url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	if _, _, err := c.doJSON(ctx, http.MethodGet, path, nil, &raw, nil, false); err != nil {
		return forge.Repository{}, err
	}
	return raw.toForge(repo), nil
}

// GetUserPermission fetches a collaborator's permission level on a repository.
func (c *Client) GetUserPermission(ctx context.Context, repo forge.RepoID, username string) (forge.PermissionLevel, error) {
	var raw struct {
		Permission string `json:"permission"`
	}
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(username))
	if _, _, err := c.doJSON(ctx, http.MethodGet, path, nil, &raw, nil, false); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return forge.PermissionNone, nil
		}
		return forge.PermissionNone, err
	}
	return forge.PermissionLevel(strings.ToLower(strings.TrimSpace(raw.Permission))), nil
}

// GetFileContent fetches and decodes a file at a specific git ref.
func (c *Client) GetFileContent(ctx context.Context, repo forge.RepoID, path string, ref string) ([]byte, error) {
	escapedPath := escapeRepoFilePath(path)
	endpoint := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), escapedPath)
	if ref != "" {
		endpoint += "?ref=" + url.QueryEscape(ref)
	}
	var raw struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw, nil, false); err != nil {
		return nil, err
	}
	if raw.Encoding != "" && raw.Encoding != "base64" {
		return nil, fmt.Errorf("unsupported content encoding %q", raw.Encoding)
	}
	cleaned := strings.ReplaceAll(raw.Content, "\n", "")
	decoded, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("decode base64 file content: %w", err)
	}
	return decoded, nil
}

func escapeRepoFilePath(path string) string {
	trimmed := strings.TrimPrefix(path, "/")
	parts := strings.Split(trimmed, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// ListOpenPullRequestsConditional polls open PRs using ETag and high-water pagination.
func (c *Client) ListOpenPullRequestsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.PullRequest], error) {
	firstURL := fmt.Sprintf("/repos/%s/%s/pulls?state=open&sort=updated&direction=desc&per_page=50",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	return fetchConditional(ctx, c, firstURL, req,
		func(g ghPullRequest) forge.PullRequest { return g.toForge() },
		func(p forge.PullRequest) time.Time { return p.UpdatedAt },
	)
}

// GetPullRequest fetches a single pull request by number.
func (c *Client) GetPullRequest(ctx context.Context, repo forge.RepoID, number int64) (forge.PullRequest, error) {
	var raw ghPullRequest
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	if _, _, err := c.doJSON(ctx, http.MethodGet, path, nil, &raw, nil, false); err != nil {
		return forge.PullRequest{}, err
	}
	return raw.toForge(), nil
}

// FindOpenPullRequestByHead looks up an open pull request by head branch ("owner:branch" or "branch").
func (c *Client) FindOpenPullRequestByHead(ctx context.Context, repo forge.RepoID, head string) (*forge.PullRequest, error) {
	qualifiedHead := head
	if !strings.Contains(qualifiedHead, ":") {
		qualifiedHead = repo.Owner + ":" + qualifiedHead
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls?state=open&head=%s",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.QueryEscape(qualifiedHead))
	var items []ghPullRequest
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &items, nil, false); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	pr := items[0].toForge()
	return &pr, nil
}

// CreatePullRequest idempotently creates a pull request by pre-querying head and
// re-querying on 422 Unprocessable Entity.
func (c *Client) CreatePullRequest(ctx context.Context, repo forge.RepoID, input forge.CreatePRInput) (forge.PullRequest, error) {
	if existing, err := c.FindOpenPullRequestByHead(ctx, repo, input.Head); err != nil {
		return forge.PullRequest{}, err
	} else if existing != nil {
		return *existing, nil
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	var created ghPullRequest
	if _, _, err := c.doJSON(ctx, http.MethodPost, endpoint, input, &created, nil, true); err != nil {
		if isStatus(err, http.StatusUnprocessableEntity) {
			if existing, lookupErr := c.FindOpenPullRequestByHead(ctx, repo, input.Head); lookupErr == nil && existing != nil {
				return *existing, nil
			}
		}
		return forge.PullRequest{}, err
	}
	return created.toForge(), nil
}

// UpdatePullRequest updates mutable fields on a pull request.
func (c *Client) UpdatePullRequest(
	ctx context.Context,
	repo forge.RepoID,
	number int64,
	title, body, base *string,
) (forge.PullRequest, error) {
	payload := make(map[string]string)
	if title != nil {
		payload["title"] = *title
	}
	if body != nil {
		payload["body"] = *body
	}
	if base != nil {
		payload["base"] = *base
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var updated ghPullRequest
	if _, _, err := c.doJSON(ctx, http.MethodPatch, endpoint, payload, &updated, nil, true); err != nil {
		return forge.PullRequest{}, err
	}
	return updated.toForge(), nil
}

// MarkPRReadyForReview marks a draft pull request ready for review via GraphQL in App mode,
// or posts a fallback marker comment in PAT mode.
func (c *Client) MarkPRReadyForReview(ctx context.Context, repo forge.RepoID, number int64, nodeID string) error {
	if c.auth.Mode().IsPAT() {
		_, err := c.UpsertMarkerComment(ctx, repo, number, "<!-- factory-ready:v1 -->",
			"<!-- factory-ready:v1 -->\nMarked ready for review (PAT dry-run/dev fallback).")
		return err
	}

	const mutation = `mutation MarkReady($id: ID!) {
		markPullRequestReadyForReview(input: {pullRequestId: $id}) {
			pullRequest { id isDraft }
		}
	}`
	return c.doGraphQL(withRepoScope(ctx, repo), mutation, map[string]any{"id": nodeID}, nil, true)
}

// ClosePullRequest closes a pull request.
func (c *Client) ClosePullRequest(ctx context.Context, repo forge.RepoID, number int64) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	payload := map[string]string{"state": "closed"}
	_, _, err := c.doJSON(ctx, http.MethodPatch, endpoint, payload, nil, nil, true)
	return err
}

// DeleteBranch deletes a branch ref, treating 404 as already deleted.
func (c *Client) DeleteBranch(ctx context.Context, repo forge.RepoID, branch string) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), escapeRepoFilePath(branch))
	if _, _, err := c.doJSON(ctx, http.MethodDelete, endpoint, nil, nil, nil, true); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// ListPRReviews lists all reviews on a pull request.
func (c *Client) ListPRReviews(ctx context.Context, repo forge.RepoID, number int64) ([]forge.Review, error) {
	nextURL := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var out []forge.Review
	for nextURL != "" {
		var page []ghReview
		hdr, _, err := c.doJSON(ctx, http.MethodGet, nextURL, nil, &page, nil, false)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			out = append(out, r.toForge(number))
		}
		nextURL = parseLinkNext(hdr.Get("Link"))
	}
	return out, nil
}

// ListPRReviewCommentsConditional polls PR review comments using ETag and high-water pagination.
func (c *Client) ListPRReviewCommentsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Comment], error) {
	firstURL := fmt.Sprintf("/repos/%s/%s/pulls/comments?sort=updated&direction=desc&per_page=50",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	return fetchConditional(ctx, c, firstURL, req,
		func(g ghComment) forge.Comment { return g.toForge() },
		func(cm forge.Comment) time.Time { return cm.UpdatedAt },
	)
}

const (
	reviewMarkerComment   = "<!-- factory-review:v1 -->"
	labelChangesRequested = "factory:changes-requested"
	labelReviewApproved   = "factory:review-approved"
)

// SubmitPRReview submits a pull request review, falling back to folding inline
// comments into the summary body when GitHub returns 422, or falling back to an
// idempotent <!-- factory-review:v1 --> PR comment + label when GitHub rejects
// self-review (REQUEST_CHANGES/APPROVE on a PAT-authored PR) in PAT mode.
func (c *Client) SubmitPRReview(ctx context.Context, repo forge.RepoID, number int64, input forge.PRReviewInput) (forge.Review, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	payload := buildReviewPayload(input, true)

	var created ghReview
	_, _, err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &created, nil, true)
	if err == nil {
		return created.toForge(number), nil
	}
	if isSelfReviewRejection(err) {
		if c.auth.Mode().IsPAT() && isSelfReviewActionEvent(input.Event) {
			return c.submitPATSelfReviewFallback(ctx, repo, number, input)
		}
		return forge.Review{}, err
	}

	if !isStatus(err, http.StatusUnprocessableEntity) || len(input.Comments) == 0 {
		return forge.Review{}, err
	}

	fallback := input
	fallback.Body = foldInlineComments(input.Body, input.Comments)
	fallback.Comments = nil

	var retried ghReview
	if _, _, retryErr := c.doJSON(ctx, http.MethodPost, endpoint, buildReviewPayload(fallback, false), &retried, nil, true); retryErr != nil {
		if c.auth.Mode().IsPAT() && isSelfReviewRejection(retryErr) && isSelfReviewActionEvent(input.Event) {
			return c.submitPATSelfReviewFallback(ctx, repo, number, input)
		}
		return forge.Review{}, retryErr
	}
	return retried.toForge(number), nil
}

func isSelfReviewActionEvent(event string) bool {
	ev := strings.ToUpper(strings.TrimSpace(event))
	return ev == "REQUEST_CHANGES" || ev == "APPROVE"
}

func isSelfReviewRejection(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(apiErr.Message+" "+apiErr.Body), "own pull request")
}

func (c *Client) submitPATSelfReviewFallback(ctx context.Context, repo forge.RepoID, number int64, input forge.PRReviewInput) (forge.Review, error) {
	body := input.Body
	if len(input.Comments) > 0 {
		body = foldInlineComments(body, input.Comments)
	}
	event := strings.ToUpper(strings.TrimSpace(input.Event))
	note := fmt.Sprintf("_PAT self-review fallback (`%s`): GitHub disallows reviewing your own PR with a single PAT._", event)
	if !isBlank(body) {
		note = strings.TrimRight(body, "\n") + "\n\n" + note
	}
	cm, err := c.UpsertMarkerComment(ctx, repo, number, reviewMarkerComment, note)
	if err != nil {
		return forge.Review{}, fmt.Errorf("pat self-review fallback comment: %w", err)
	}
	addLbl, remLbl, state := labelReviewApproved, labelChangesRequested, "APPROVED"
	if event == "REQUEST_CHANGES" {
		addLbl, remLbl, state = labelChangesRequested, labelReviewApproved, "CHANGES_REQUESTED"
	}
	if err := c.AddLabels(ctx, repo, number, []string{addLbl}); err != nil {
		return forge.Review{}, fmt.Errorf("pat self-review fallback add label: %w", err)
	}
	_ = c.RemoveLabel(ctx, repo, number, remLbl)
	return forge.Review{ID: cm.ID, PRNumber: number, Author: cm.Author, State: state, Body: cm.Body, CommitID: input.CommitID, SubmittedAt: cm.UpdatedAt, HTMLURL: cm.HTMLURL}, nil
}

func buildReviewPayload(input forge.PRReviewInput, includeComments bool) map[string]any {
	payload := map[string]any{
		"event": input.Event,
		"body":  input.Body,
	}
	if input.CommitID != "" {
		payload["commit_id"] = input.CommitID
	}
	if includeComments && len(input.Comments) > 0 {
		comments := make([]forge.InlineComment, len(input.Comments))
		for i, cm := range input.Comments {
			if isBlank(cm.Side) {
				cm.Side = "RIGHT"
			}
			comments[i] = cm
		}
		payload["comments"] = comments
	}
	return payload
}

func foldInlineComments(body string, comments []forge.InlineComment) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, "\n"))
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString("### Inline Findings (Fallback)\n")
	for _, cm := range comments {
		fmt.Fprintf(&b, "- `%s:%d`: %s\n", cm.Path, cm.Line, cm.Body)
	}
	return b.String()
}

// GetPRDiff fetches the unified diff for a pull request.
func (c *Client) GetPRDiff(ctx context.Context, repo forge.RepoID, number int64) (string, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	resp, err := c.doRequest(ctx, http.MethodGet, endpoint, nil, map[string]string{
		"Accept": "application/vnd.github.v3.diff",
	}, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", readAPIError(resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read pr diff: %w", err)
	}
	return string(raw), nil
}

// ListCheckRuns lists check runs for a commit ref.
func (c *Client) ListCheckRuns(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CheckRun, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(ref))
	var payload struct {
		CheckRuns []ghCheckRun `json:"check_runs"`
	}
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &payload, nil, false); err != nil {
		return nil, err
	}
	out := make([]forge.CheckRun, 0, len(payload.CheckRuns))
	for _, cr := range payload.CheckRuns {
		out = append(out, cr.toForge())
	}
	return out, nil
}

// UpsertCheckRun creates or updates a check run in App mode, or falls back to
// Commit Status API in PAT mode.
func (c *Client) UpsertCheckRun(ctx context.Context, repo forge.RepoID, input forge.CheckRunInput) (forge.CheckRun, error) {
	if c.auth.Mode().IsPAT() {
		return c.upsertCheckRunViaCommitStatus(ctx, repo, input)
	}

	existing, err := c.ListCheckRuns(ctx, repo, input.HeadSHA)
	if err == nil {
		for _, cr := range existing {
			if cr.Name == input.Name {
				return c.patchCheckRun(ctx, repo, cr.ID, input)
			}
		}
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/check-runs", url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	var created ghCheckRun
	if _, _, err := c.doJSON(ctx, http.MethodPost, endpoint, buildCheckRunPayload(input), &created, nil, true); err != nil {
		return forge.CheckRun{}, err
	}
	return created.toForge(), nil
}

func (c *Client) patchCheckRun(ctx context.Context, repo forge.RepoID, checkRunID int64, input forge.CheckRunInput) (forge.CheckRun, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/check-runs/%d",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), checkRunID)
	var updated ghCheckRun
	if _, _, err := c.doJSON(ctx, http.MethodPatch, endpoint, buildCheckRunPayload(input), &updated, nil, true); err != nil {
		return forge.CheckRun{}, err
	}
	return updated.toForge(), nil
}

func buildCheckRunPayload(input forge.CheckRunInput) map[string]any {
	payload := map[string]any{
		"name":     input.Name,
		"head_sha": input.HeadSHA,
		"status":   input.Status,
	}
	if input.Conclusion != "" {
		payload["conclusion"] = input.Conclusion
	}
	if input.DetailsURL != "" {
		payload["details_url"] = input.DetailsURL
	}
	if input.ExternalID != "" {
		payload["external_id"] = input.ExternalID
	}
	if input.Title != "" || input.Summary != "" || input.Text != "" {
		payload["output"] = map[string]string{
			"title":   input.Title,
			"summary": input.Summary,
			"text":    input.Text,
		}
	}
	return payload
}

func (c *Client) upsertCheckRunViaCommitStatus(ctx context.Context, repo forge.RepoID, input forge.CheckRunInput) (forge.CheckRun, error) {
	state := mapCheckRunToCommitState(input.Status, input.Conclusion)
	desc := input.Title
	if desc == "" {
		desc = input.Summary
	}
	cs, err := c.CreateCommitStatus(ctx, repo, forge.CommitStatusInput{
		SHA:         input.HeadSHA,
		State:       state,
		Context:     input.Name,
		Description: desc,
		TargetURL:   input.DetailsURL,
	})
	if err != nil {
		return forge.CheckRun{}, err
	}
	return forge.CheckRun{
		ID:         cs.ID,
		Name:       input.Name,
		HeadSHA:    input.HeadSHA,
		Status:     input.Status,
		Conclusion: input.Conclusion,
		Title:      input.Title,
		Summary:    input.Summary,
		DetailsURL: input.DetailsURL,
	}, nil
}

func mapCheckRunToCommitState(status, conclusion string) string {
	if status != "completed" {
		return "pending"
	}
	switch conclusion {
	case "success", "neutral", "skipped":
		return "success"
	case "timed_out", "action_required":
		return "error"
	default:
		return "failure"
	}
}

// ListCommitStatuses lists commit statuses for a ref.
func (c *Client) ListCommitStatuses(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CommitStatus, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/commits/%s/status",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(ref))
	var payload struct {
		Statuses []ghCommitStatus `json:"statuses"`
	}
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &payload, nil, false); err != nil {
		return nil, err
	}
	out := make([]forge.CommitStatus, 0, len(payload.Statuses))
	for _, s := range payload.Statuses {
		out = append(out, s.toForge())
	}
	return out, nil
}

// CreateCommitStatus creates a commit status on a SHA.
func (c *Client) CreateCommitStatus(ctx context.Context, repo forge.RepoID, input forge.CommitStatusInput) (forge.CommitStatus, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/statuses/%s",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), url.PathEscape(input.SHA))
	payload := map[string]string{
		"state":   input.State,
		"context": input.Context,
	}
	if input.Description != "" {
		payload["description"] = input.Description
	}
	if input.TargetURL != "" {
		payload["target_url"] = input.TargetURL
	}
	var created ghCommitStatus
	if _, _, err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &created, nil, true); err != nil {
		return forge.CommitStatus{}, err
	}
	return created.toForge(), nil
}

// ListIssuesConditional polls issues using ETag and high-water pagination.
func (c *Client) ListIssuesConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Issue], error) {
	firstURL := fmt.Sprintf("/repos/%s/%s/issues?state=all&sort=updated&direction=desc&per_page=50",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	return fetchConditional(ctx, c, firstURL, req,
		func(g ghIssue) forge.Issue { return g.toForge() },
		func(is forge.Issue) time.Time { return is.UpdatedAt },
	)
}

// ListIssueCommentsConditional polls issue comments using ETag and high-water pagination.
func (c *Client) ListIssueCommentsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Comment], error) {
	firstURL := fmt.Sprintf("/repos/%s/%s/issues/comments?sort=updated&direction=desc&per_page=50",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	return fetchConditional(ctx, c, firstURL, req,
		func(g ghComment) forge.Comment { return g.toForge() },
		func(cm forge.Comment) time.Time { return cm.UpdatedAt },
	)
}

// GetIssue fetches a single issue by number.
func (c *Client) GetIssue(ctx context.Context, repo forge.RepoID, number int64) (forge.Issue, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var raw ghIssue
	if _, _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw, nil, false); err != nil {
		return forge.Issue{}, err
	}
	return raw.toForge(), nil
}

// CreateIssue creates a new issue.
func (c *Client) CreateIssue(ctx context.Context, repo forge.RepoID, title, body string, labels []string) (forge.Issue, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/issues", url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	payload := map[string]any{
		"title": title,
		"body":  body,
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	var created ghIssue
	if _, _, err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &created, nil, true); err != nil {
		return forge.Issue{}, err
	}
	return created.toForge(), nil
}

// CloseIssue closes an issue.
func (c *Client) CloseIssue(ctx context.Context, repo forge.RepoID, number int64) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	_, _, err := c.doJSON(ctx, http.MethodPatch, endpoint, map[string]string{"state": "closed"}, nil, nil, true)
	return err
}

// ListIssueComments lists all comments on an issue or pull request.
func (c *Client) ListIssueComments(ctx context.Context, repo forge.RepoID, number int64) ([]forge.Comment, error) {
	nextURL := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var out []forge.Comment
	for nextURL != "" {
		var page []ghComment
		hdr, _, err := c.doJSON(ctx, http.MethodGet, nextURL, nil, &page, nil, false)
		if err != nil {
			return nil, err
		}
		for _, cm := range page {
			out = append(out, cm.toForge())
		}
		nextURL = parseLinkNext(hdr.Get("Link"))
	}
	return out, nil
}

// UpsertMarkerComment updates an existing comment containing marker in-place, or creates a new one.
func (c *Client) UpsertMarkerComment(
	ctx context.Context,
	repo forge.RepoID,
	number int64,
	marker string,
	body string,
) (forge.Comment, error) {
	if !strings.Contains(body, marker) {
		body = marker + "\n" + body
	}

	comments, err := c.ListIssueComments(ctx, repo, number)
	if err != nil {
		return forge.Comment{}, err
	}

	for _, cm := range comments {
		if strings.Contains(cm.Body, marker) {
			endpoint := fmt.Sprintf("/repos/%s/%s/issues/comments/%d",
				url.PathEscape(repo.Owner), url.PathEscape(repo.Name), cm.ID)
			var updated ghComment
			if _, _, err := c.doJSON(ctx, http.MethodPatch, endpoint, map[string]string{"body": body}, &updated, nil, true); err != nil {
				return forge.Comment{}, err
			}
			return updated.toForge(), nil
		}
	}

	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	var created ghComment
	if _, _, err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]string{"body": body}, &created, nil, true); err != nil {
		return forge.Comment{}, err
	}
	return created.toForge(), nil
}

// AddLabels adds labels to an issue or pull request.
func (c *Client) AddLabels(ctx context.Context, repo forge.RepoID, number int64, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/labels",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number)
	_, _, err := c.doJSON(ctx, http.MethodPost, endpoint, map[string][]string{"labels": labels}, nil, nil, true)
	return err
}

// RemoveLabel removes a label from an issue or pull request, ignoring 404.
func (c *Client) RemoveLabel(ctx context.Context, repo forge.RepoID, number int64, label string) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name), number, url.PathEscape(label))
	if _, _, err := c.doJSON(ctx, http.MethodDelete, endpoint, nil, nil, nil, true); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// ListDependabotAlertsConditional polls Dependabot alerts using ETag and cursor-based Link pagination.
func (c *Client) ListDependabotAlertsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.DependabotAlert], error) {
	firstURL := fmt.Sprintf("/repos/%s/%s/dependabot/alerts?per_page=50",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	return fetchConditional(ctx, c, firstURL, req,
		func(g ghDependabotAlert) forge.DependabotAlert { return g.toForge() },
		func(a forge.DependabotAlert) time.Time { return a.UpdatedAt },
	)
}

// ListCodeQualityAlerts lists code scanning alerts for a repository.
func (c *Client) ListCodeQualityAlerts(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CodeQualityAlert, error) {
	nextURL := fmt.Sprintf("/repos/%s/%s/code-scanning/alerts?per_page=100",
		url.PathEscape(repo.Owner), url.PathEscape(repo.Name))
	if ref != "" {
		nextURL += "&ref=" + url.QueryEscape(ref)
	}
	var out []forge.CodeQualityAlert
	for nextURL != "" {
		var page []ghCodeScanningAlert
		hdr, _, err := c.doJSON(ctx, http.MethodGet, nextURL, nil, &page, nil, false)
		if err != nil {
			return nil, err
		}
		for _, a := range page {
			out = append(out, a.toForge())
		}
		nextURL = parseLinkNext(hdr.Get("Link"))
	}
	return out, nil
}

func fetchConditional[G any, T any](
	ctx context.Context,
	c *Client,
	firstURL string,
	req forge.ConditionalRequest,
	mapFn func(G) T,
	updatedAtFn func(T) time.Time,
) (forge.ConditionalResponse[T], error) {
	var out forge.ConditionalResponse[T]
	nextURL := firstURL
	for pageNum := 1; nextURL != ""; pageNum++ {
		hdrs := conditionalHeaders(pageNum, req.ETag)
		var rawPage []G
		respHdr, status, err := c.doJSON(ctx, http.MethodGet, nextURL, nil, &rawPage, hdrs, false)
		if err != nil {
			return forge.ConditionalResponse[T]{}, err
		}
		if pageNum == 1 {
			out.ETag = respHdr.Get("ETag")
			out.PollInterval = parsePollInterval(respHdr)
		}
		if status == http.StatusNotModified {
			out.NotModified = true
			return out, nil
		}
		stop := appendMappedPage(&out, rawPage, req.HighWaterAt, mapFn, updatedAtFn)
		if stop {
			break
		}
		nextURL = parseLinkNext(respHdr.Get("Link"))
	}
	return out, nil
}

func conditionalHeaders(pageNum int, etag string) map[string]string {
	if pageNum == 1 && !isBlank(etag) {
		return map[string]string{"If-None-Match": etag}
	}
	return nil
}

func appendMappedPage[G any, T any](
	out *forge.ConditionalResponse[T],
	rawPage []G,
	highWaterAt *time.Time,
	mapFn func(G) T,
	updatedAtFn func(T) time.Time,
) bool {
	if len(rawPage) == 0 {
		return true
	}
	var cutoff time.Time
	if highWaterAt != nil {
		cutoff = highWaterAt.Add(-highWaterTieMargin)
	}
	for _, g := range rawPage {
		item := mapFn(g)
		ts := updatedAtFn(item)
		if out.MaxUpdatedAt == nil || ts.After(*out.MaxUpdatedAt) {
			t := ts
			out.MaxUpdatedAt = &t
		}
		out.Items = append(out.Items, item)
	}
	if highWaterAt != nil {
		lastTS := updatedAtFn(out.Items[len(out.Items)-1])
		if lastTS.Before(cutoff) {
			return true
		}
	}
	return false
}

// --- GitHub JSON wire structs ---

type ghUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
	Email string `json:"email"`
}

func (u ghUser) toForge() forge.User {
	return forge.User{ID: u.ID, Login: u.Login, Type: u.Type, Email: u.Email}
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghRepository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Visibility    string `json:"visibility"`
	Archived      bool   `json:"archived"`
	CloneURL      string `json:"clone_url"`
}

func (r ghRepository) toForge(repo forge.RepoID) forge.Repository {
	vis := forge.Visibility(strings.ToLower(strings.TrimSpace(r.Visibility)))
	if vis == "" {
		if r.Private {
			vis = forge.VisibilityPrivate
		} else {
			vis = forge.VisibilityPublic
		}
	}
	fullName := r.FullName
	if fullName == "" {
		fullName = repo.String()
	}
	return forge.Repository{
		ID:            repo,
		FullName:      fullName,
		DefaultBranch: r.DefaultBranch,
		Private:       r.Private,
		Visibility:    vis,
		Archived:      r.Archived,
		CloneURL:      r.CloneURL,
	}
}

type ghIssue struct {
	ID          int64           `json:"id"`
	NodeID      string          `json:"node_id"`
	Number      int64           `json:"number"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	State       string          `json:"state"`
	User        ghUser          `json:"user"`
	Labels      []ghLabel       `json:"labels"`
	Assignees   []ghUser        `json:"assignees"`
	PullRequest json.RawMessage `json:"pull_request"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	ClosedAt    *time.Time      `json:"closed_at"`
	HTMLURL     string          `json:"html_url"`
}

func (i ghIssue) toForge() forge.Issue {
	labels := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		labels = append(labels, l.Name)
	}
	assignees := make([]forge.User, 0, len(i.Assignees))
	for _, a := range i.Assignees {
		assignees = append(assignees, a.toForge())
	}
	isPR := len(bytes.TrimSpace(i.PullRequest)) > 0 && string(bytes.TrimSpace(i.PullRequest)) != "null"
	return forge.Issue{
		ID:            i.ID,
		NodeID:        i.NodeID,
		Number:        i.Number,
		Title:         i.Title,
		Body:          i.Body,
		State:         i.State,
		Author:        i.User.toForge(),
		Labels:        labels,
		Assignees:     assignees,
		IsPullRequest: isPR,
		CreatedAt:     i.CreatedAt,
		UpdatedAt:     i.UpdatedAt,
		ClosedAt:      i.ClosedAt,
		HTMLURL:       i.HTMLURL,
	}
}

type ghGitRef struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type ghPullRequest struct {
	ID             int64      `json:"id"`
	NodeID         string     `json:"node_id"`
	Number         int64      `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	State          string     `json:"state"`
	Draft          bool       `json:"draft"`
	Merged         bool       `json:"merged"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Mergeable      *bool      `json:"mergeable"`
	MergeableState string     `json:"mergeable_state"`
	Head           ghGitRef   `json:"head"`
	Base           ghGitRef   `json:"base"`
	User           ghUser     `json:"user"`
	Labels         []ghLabel  `json:"labels"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at"`
	MergedAt       *time.Time `json:"merged_at"`
	HTMLURL        string     `json:"html_url"`
}

func (p ghPullRequest) toForge() forge.PullRequest {
	labels := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		labels = append(labels, l.Name)
	}
	var headRepo string
	if p.Head.Repo != nil {
		headRepo = p.Head.Repo.FullName
	}
	return forge.PullRequest{
		ID:             p.ID,
		NodeID:         p.NodeID,
		Number:         p.Number,
		Title:          p.Title,
		Body:           p.Body,
		State:          p.State,
		Draft:          p.Draft,
		Merged:         p.Merged,
		MergeCommitSHA: p.MergeCommitSHA,
		Mergeable:      p.Mergeable,
		MergeableState: p.MergeableState,
		HeadRef:        p.Head.Ref,
		HeadSHA:        p.Head.SHA,
		HeadRepo:       headRepo,
		BaseRef:        p.Base.Ref,
		BaseSHA:        p.Base.SHA,
		Author:         p.User.toForge(),
		Labels:         labels,
		CreatedAt:      p.CreatedAt,
		UpdatedAt:      p.UpdatedAt,
		ClosedAt:       p.ClosedAt,
		MergedAt:       p.MergedAt,
		HTMLURL:        p.HTMLURL,
	}
}

type ghComment struct {
	ID             int64     `json:"id"`
	NodeID         string    `json:"node_id"`
	User           ghUser    `json:"user"`
	Body           string    `json:"body"`
	Path           string    `json:"path"`
	Line           int       `json:"line"`
	Side           string    `json:"side"`
	CommitID       string    `json:"commit_id"`
	InReplyTo      int64     `json:"in_reply_to_id"`
	IssueURL       string    `json:"issue_url"`
	PullRequestURL string    `json:"pull_request_url"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	HTMLURL        string    `json:"html_url"`
}

func (cm ghComment) toForge() forge.Comment {
	return forge.Comment{
		ID:          cm.ID,
		NodeID:      cm.NodeID,
		IssueNumber: parseTrailingNumber(cm.IssueURL),
		PRNumber:    parseTrailingNumber(cm.PullRequestURL),
		Author:      cm.User.toForge(),
		Body:        cm.Body,
		Path:        cm.Path,
		Line:        cm.Line,
		Side:        cm.Side,
		CommitID:    cm.CommitID,
		InReplyTo:   cm.InReplyTo,
		CreatedAt:   cm.CreatedAt,
		UpdatedAt:   cm.UpdatedAt,
		HTMLURL:     cm.HTMLURL,
	}
}

func parseTrailingNumber(rawURL string) int64 {
	if rawURL == "" {
		return 0
	}
	idx := strings.LastIndex(rawURL, "/")
	if idx < 0 || idx+1 >= len(rawURL) {
		return 0
	}
	n, err := strconv.ParseInt(rawURL[idx+1:], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

type ghReview struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id"`
	User        ghUser    `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
	HTMLURL     string    `json:"html_url"`
}

func (r ghReview) toForge(prNumber int64) forge.Review {
	return forge.Review{
		ID:          r.ID,
		NodeID:      r.NodeID,
		PRNumber:    prNumber,
		Author:      r.User.toForge(),
		State:       r.State,
		Body:        r.Body,
		CommitID:    r.CommitID,
		SubmittedAt: r.SubmittedAt,
		HTMLURL:     r.HTMLURL,
	}
}

type ghCheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	HeadSHA     string     `json:"head_sha"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	DetailsURL  string     `json:"details_url"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	Output      struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

func (cr ghCheckRun) toForge() forge.CheckRun {
	return forge.CheckRun{
		ID:          cr.ID,
		Name:        cr.Name,
		HeadSHA:     cr.HeadSHA,
		Status:      cr.Status,
		Conclusion:  cr.Conclusion,
		Title:       cr.Output.Title,
		Summary:     cr.Output.Summary,
		DetailsURL:  cr.DetailsURL,
		StartedAt:   cr.StartedAt,
		CompletedAt: cr.CompletedAt,
	}
}

type ghCommitStatus struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"`
	Context     string    `json:"context"`
	Description string    `json:"description"`
	TargetURL   string    `json:"target_url"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (s ghCommitStatus) toForge() forge.CommitStatus {
	return forge.CommitStatus{
		ID:          s.ID,
		State:       s.State,
		Context:     s.Context,
		Description: s.Description,
		TargetURL:   s.TargetURL,
		CreatedAt:   s.CreatedAt,
		UpdatedAt:   s.UpdatedAt,
	}
}

type ghDependabotAlert struct {
	Number     int64     `json:"number"`
	State      string    `json:"state"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	HTMLURL    string    `json:"html_url"`
	Dependency struct {
		Package struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		ManifestPath string `json:"manifest_path"`
	} `json:"dependency"`
	SecurityAdvisory struct {
		GHSAID   string `json:"ghsa_id"`
		CVEID    string `json:"cve_id"`
		Summary  string `json:"summary"`
		Severity string `json:"severity"`
	} `json:"security_advisory"`
	SecurityVulnerability struct {
		Severity               string `json:"severity"`
		VulnerableVersionRange string `json:"vulnerable_version_range"`
		FirstPatchedVersion    *struct {
			Identifier string `json:"identifier"`
		} `json:"first_patched_version"`
	} `json:"security_vulnerability"`
}

func (a ghDependabotAlert) toForge() forge.DependabotAlert {
	sev := a.SecurityVulnerability.Severity
	if sev == "" {
		sev = a.SecurityAdvisory.Severity
	}
	var patched string
	if a.SecurityVulnerability.FirstPatchedVersion != nil {
		patched = a.SecurityVulnerability.FirstPatchedVersion.Identifier
	}
	return forge.DependabotAlert{
		Number:          a.Number,
		State:           a.State,
		Severity:        sev,
		Ecosystem:       a.Dependency.Package.Ecosystem,
		PackageName:     a.Dependency.Package.Name,
		ManifestPath:    a.Dependency.ManifestPath,
		CVE:             a.SecurityAdvisory.CVEID,
		GHSA:            a.SecurityAdvisory.GHSAID,
		Summary:         a.SecurityAdvisory.Summary,
		VulnerableRange: a.SecurityVulnerability.VulnerableVersionRange,
		PatchedVersion:  patched,
		CreatedAt:       a.CreatedAt,
		UpdatedAt:       a.UpdatedAt,
		HTMLURL:         a.HTMLURL,
	}
}

type ghCodeScanningAlert struct {
	Number    int64     `json:"number"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	HTMLURL   string    `json:"html_url"`
	Rule      struct {
		ID          string `json:"id"`
		Severity    string `json:"severity"`
		Description string `json:"description"`
	} `json:"rule"`
	Tool struct {
		Name string `json:"name"`
	} `json:"tool"`
	MostRecentInstance struct {
		Location struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		} `json:"location"`
	} `json:"most_recent_instance"`
}

func (a ghCodeScanningAlert) toForge() forge.CodeQualityAlert {
	loc := a.MostRecentInstance.Location
	return forge.CodeQualityAlert{
		Number:      a.Number,
		RuleID:      a.Rule.ID,
		Severity:    a.Rule.Severity,
		State:       a.State,
		ToolName:    a.Tool.Name,
		Description: a.Rule.Description,
		FilePath:    loc.Path,
		StartLine:   loc.StartLine,
		EndLine:     loc.EndLine,
		CreatedAt:   a.CreatedAt,
		UpdatedAt:   a.UpdatedAt,
		HTMLURL:     a.HTMLURL,
	}
}
