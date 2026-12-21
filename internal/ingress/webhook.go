package ingress

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	maxWebhookBodyBytes       = 5 << 20 // 5 MiB
	defaultWebhookDedupTTL    = 24 * time.Hour
	defaultServerReadHeaderTO = 5 * time.Second
	defaultServerReadTO       = 15 * time.Second
	defaultServerWriteTO      = 15 * time.Second
	defaultServerIdleTO       = 60 * time.Second
)

// WebhookHandlerConfig configures the GitHub HMAC-SHA256 webhook HTTP handler.
type WebhookHandlerConfig struct {
	Secret          string
	Dedup           WebhookDedupStore
	ProcessedEvents ProcessedEventStore
	Sink            EventSink
	CommandSink     SlashCommandSink
	Permissions     PermissionChecker
	Wakeup          BlockedTaskWakeup
	Clock           core.Clock
	DedupTTL        time.Duration
}

// WebhookHandler verifies GitHub HMAC-SHA256 webhook signatures, deduplicates deliveries,
// and emits normalized DomainEvents.
type WebhookHandler struct {
	secret          string
	dedup           WebhookDedupStore
	processedEvents ProcessedEventStore
	sink            EventSink
	commandSink     SlashCommandSink
	permissions     PermissionChecker
	wakeup          BlockedTaskWakeup
	clock           core.Clock
	dedupTTL        time.Duration
}

// NewWebhookHandler constructs a GitHub webhook handler.
func NewWebhookHandler(cfg WebhookHandlerConfig) (*WebhookHandler, error) {
	if isBlank(cfg.Secret) {
		return nil, errors.New("webhook handler: secret is required")
	}
	if cfg.Sink == nil {
		return nil, errors.New("webhook handler: event sink is required")
	}
	clk := cfg.Clock
	if clk == nil {
		clk = wallClock{}
	}
	dedup := cfg.Dedup
	if dedup == nil {
		dedup = NewMemoryWebhookDedupStore(clk.Now)
	}
	processed := cfg.ProcessedEvents
	if processed == nil {
		processed = NewMemoryProcessedEventStore(clk.Now)
	}
	ttl := cfg.DedupTTL
	if ttl <= 0 {
		ttl = defaultWebhookDedupTTL
	}
	return &WebhookHandler{
		secret:          cfg.Secret,
		dedup:           dedup,
		processedEvents: processed,
		sink:            cfg.Sink,
		commandSink:     cfg.CommandSink,
		permissions:     cfg.Permissions,
		wakeup:          cfg.Wakeup,
		clock:           clk,
		dedupTTL:        ttl,
	}, nil
}

// NewWebhookServer constructs an http.Server with explicit Slowloris-safe timeouts.
func NewWebhookServer(listenAddr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: defaultServerReadHeaderTO,
		ReadTimeout:       defaultServerReadTO,
		WriteTimeout:      defaultServerWriteTO,
		IdleTimeout:       defaultServerIdleTO,
	}
}

// ServeHTTP handles incoming GitHub webhook POST requests.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	if !verifyGitHubSignature(h.secret, r.Header.Get("X-Hub-Signature-256"), body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	eventName := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	deliveryID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if isBlank(eventName) || isBlank(deliveryID) {
		http.Error(w, "missing github event or delivery header", http.StatusBadRequest)
		return
	}

	if h.isDuplicateDelivery(r.Context(), w, deliveryID, eventName) {
		return
	}

	h.dispatchWebhook(r.Context(), w, eventName, deliveryID, body)
}

func (h *WebhookHandler) isDuplicateDelivery(ctx context.Context, w http.ResponseWriter, deliveryID, eventName string) bool {
	dup, err := h.dedup.RecordDelivery(ctx, deliveryID, eventName, h.clock.Now().UTC().Add(h.dedupTTL))
	if err != nil {
		http.Error(w, "dedup check failed", http.StatusInternalServerError)
		return true
	}
	if dup {
		w.WriteHeader(http.StatusAccepted)
		return true
	}
	return false
}

func (h *WebhookHandler) dispatchWebhook(ctx context.Context, w http.ResponseWriter, eventName, deliveryID string, body []byte) {
	events, err := h.normalizeWebhook(eventName, deliveryID, body)
	if err != nil {
		http.Error(w, "invalid webhook payload", http.StatusBadRequest)
		return
	}
	for i := range events {
		if err := h.emitIfNotProcessed(ctx, events[i]); err != nil {
			http.Error(w, "failed to process webhook event", http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *WebhookHandler) emitIfNotProcessed(ctx context.Context, ev DomainEvent) error {
	if h.processedEvents != nil && !isBlank(ev.ID) {
		dup, err := h.processedEvents.MarkProcessed(ctx, ev.ID, SourceWebhook, h.clock.Now().UTC().Add(h.dedupTTL))
		if err != nil {
			return err
		}
		if dup {
			return nil
		}
	}
	if err := attachAuthorizedCommand(ctx, h.permissions, &ev); err != nil {
		return err
	}
	if err := h.sink.Emit(ctx, ev); err != nil {
		return err
	}
	if err := dispatchCommandSink(ctx, h.commandSink, ev.Command); err != nil {
		return err
	}
	if h.wakeup != nil && (ev.Type == EventIssueClosed || ev.Type == EventPullRequestMerged) {
		num := ev.IssueNumber
		if ev.Type == EventPullRequestMerged {
			num = ev.PRNumber
		}
		return h.wakeup.WakeBlockedBy(ctx, ev.Repo, num, ev.Type)
	}
	return nil
}

func verifyGitHubSignature(secretKey, sigHeader string, body []byte) bool {
	if isBlank(secretKey) || isBlank(sigHeader) {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(sigHeader, prefix) {
		return false
	}
	providedHex := strings.TrimPrefix(sigHeader, prefix)
	providedMAC, err := hex.DecodeString(providedHex)
	if err != nil || len(providedMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secretKey))
	_, _ = mac.Write(body)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(expectedMAC, providedMAC)
}

func (h *WebhookHandler) normalizeWebhook(eventName, deliveryID string, body []byte) ([]DomainEvent, error) {
	switch eventName {
	case "issues":
		return h.normalizeIssuesWebhook(deliveryID, body)
	case "issue_comment":
		return h.normalizeIssueCommentWebhook(deliveryID, body)
	case "pull_request":
		return h.normalizePullRequestWebhook(deliveryID, body)
	case "pull_request_review":
		return h.normalizePullRequestReviewWebhook(deliveryID, body)
	case "pull_request_review_comment":
		return h.normalizePRReviewCommentWebhook(deliveryID, body)
	case "check_run":
		return h.normalizeCheckRunWebhook(deliveryID, body)
	case "status":
		return h.normalizeStatusWebhook(deliveryID, body)
	default:
		return nil, nil
	}
}

type whRepository struct {
	FullName string `json:"full_name"`
}

type whUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

func (u whUser) toForge() forge.User {
	return forge.User{ID: u.ID, Login: u.Login, Type: u.Type}
}

type whLabel struct {
	Name string `json:"name"`
}

type whIssue struct {
	ID        int64      `json:"id"`
	NodeID    string     `json:"node_id"`
	Number    int64      `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	User      whUser     `json:"user"`
	Labels    []whLabel  `json:"labels"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	HTMLURL   string     `json:"html_url"`
}

func (i whIssue) toForge() forge.Issue {
	labels := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		labels = append(labels, l.Name)
	}
	return forge.Issue{
		ID:        i.ID,
		NodeID:    i.NodeID,
		Number:    i.Number,
		Title:     i.Title,
		Body:      i.Body,
		State:     i.State,
		Author:    i.User.toForge(),
		Labels:    labels,
		CreatedAt: i.CreatedAt,
		UpdatedAt: i.UpdatedAt,
		ClosedAt:  i.ClosedAt,
		HTMLURL:   i.HTMLURL,
	}
}

type whIssuesPayload struct {
	Action     string       `json:"action"`
	Issue      whIssue      `json:"issue"`
	Label      *whLabel     `json:"label"`
	Repository whRepository `json:"repository"`
	Sender     whUser       `json:"sender"`
}

func (h *WebhookHandler) normalizeIssuesWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whIssuesPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	evType, ok := mapIssueAction(p.Action)
	if !ok {
		return nil, nil
	}
	issue := p.Issue.toForge()
	var label string
	if p.Label != nil {
		label = p.Label.Name
	}
	return []DomainEvent{{
		ID:          fmt.Sprintf("wh:%s:%s#%d:%s", deliveryID, repo.String(), p.Issue.Number, evType),
		Type:        evType,
		Source:      SourceWebhook,
		Repo:        repo,
		IssueNumber: p.Issue.Number,
		DeliveryID:  deliveryID,
		Actor:       p.Sender.toForge(),
		Label:       label,
		OccurredAt:  nonZeroTime(p.Issue.UpdatedAt, h.clock.Now().UTC()),
		Issue:       &issue,
	}}, nil
}

func mapIssueAction(action string) (EventType, bool) {
	switch action {
	case "opened":
		return EventIssueOpened, true
	case "edited":
		return EventIssueEdited, true
	case "labeled":
		return EventIssueLabeled, true
	case "unlabeled":
		return EventIssueUnlabeled, true
	case "closed":
		return EventIssueClosed, true
	case "reopened":
		return EventIssueReopened, true
	default:
		return "", false
	}
}

type whComment struct {
	ID        int64     `json:"id"`
	NodeID    string    `json:"node_id"`
	User      whUser    `json:"user"`
	Body      string    `json:"body"`
	Path      string    `json:"path"`
	Line      int       `json:"line"`
	Side      string    `json:"side"`
	CommitID  string    `json:"commit_id"`
	InReplyTo int64     `json:"in_reply_to_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	HTMLURL   string    `json:"html_url"`
}

func (c whComment) toForge(issueNum, prNum int64) forge.Comment {
	return forge.Comment{
		ID:          c.ID,
		NodeID:      c.NodeID,
		IssueNumber: issueNum,
		PRNumber:    prNum,
		Author:      c.User.toForge(),
		Body:        c.Body,
		Path:        c.Path,
		Line:        c.Line,
		Side:        c.Side,
		CommitID:    c.CommitID,
		InReplyTo:   c.InReplyTo,
		CreatedAt:   c.CreatedAt,
		UpdatedAt:   c.UpdatedAt,
		HTMLURL:     c.HTMLURL,
	}
}

type whIssueCommentPayload struct {
	Action     string       `json:"action"`
	Issue      whIssue      `json:"issue"`
	Comment    whComment    `json:"comment"`
	Repository whRepository `json:"repository"`
	Sender     whUser       `json:"sender"`
}

func (h *WebhookHandler) normalizeIssueCommentWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whIssueCommentPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	var evType EventType
	switch p.Action {
	case "created":
		evType = EventIssueCommentCreated
	case "edited":
		evType = EventIssueCommentEdited
	default:
		return nil, nil
	}
	cm := p.Comment.toForge(p.Issue.Number, 0)
	return []DomainEvent{{
		ID:          fmt.Sprintf("wh:%s:comment:%d:%s", deliveryID, p.Comment.ID, evType),
		Type:        evType,
		Source:      SourceWebhook,
		Repo:        repo,
		IssueNumber: p.Issue.Number,
		DeliveryID:  deliveryID,
		Actor:       p.Sender.toForge(),
		CommentID:   p.Comment.ID,
		CommentBody: p.Comment.Body,
		OccurredAt:  nonZeroTime(p.Comment.UpdatedAt, h.clock.Now().UTC()),
		Comment:     &cm,
	}}, nil
}

type whGitRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type whPullRequest struct {
	ID             int64      `json:"id"`
	NodeID         string     `json:"node_id"`
	Number         int64      `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	State          string     `json:"state"`
	Draft          bool       `json:"draft"`
	Merged         bool       `json:"merged"`
	MergeableState string     `json:"mergeable_state"`
	Head           whGitRef   `json:"head"`
	Base           whGitRef   `json:"base"`
	User           whUser     `json:"user"`
	Labels         []whLabel  `json:"labels"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at"`
	MergedAt       *time.Time `json:"merged_at"`
	HTMLURL        string     `json:"html_url"`
}

func (pr whPullRequest) toForge() forge.PullRequest {
	labels := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, l.Name)
	}
	return forge.PullRequest{
		ID:             pr.ID,
		NodeID:         pr.NodeID,
		Number:         pr.Number,
		Title:          pr.Title,
		Body:           pr.Body,
		State:          pr.State,
		Draft:          pr.Draft,
		Merged:         pr.Merged,
		MergeableState: pr.MergeableState,
		HeadRef:        pr.Head.Ref,
		HeadSHA:        pr.Head.SHA,
		BaseRef:        pr.Base.Ref,
		BaseSHA:        pr.Base.SHA,
		Author:         pr.User.toForge(),
		Labels:         labels,
		CreatedAt:      pr.CreatedAt,
		UpdatedAt:      pr.UpdatedAt,
		ClosedAt:       pr.ClosedAt,
		MergedAt:       pr.MergedAt,
		HTMLURL:        pr.HTMLURL,
	}
}

type whPullRequestPayload struct {
	Action      string        `json:"action"`
	Number      int64         `json:"number"`
	PullRequest whPullRequest `json:"pull_request"`
	Label       *whLabel      `json:"label"`
	Repository  whRepository  `json:"repository"`
	Sender      whUser        `json:"sender"`
}

func (h *WebhookHandler) normalizePullRequestWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whPullRequestPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	evType, ok := mapPullRequestAction(p.Action, p.PullRequest.Merged)
	if !ok {
		return nil, nil
	}
	pr := p.PullRequest.toForge()
	var label string
	if p.Label != nil {
		label = p.Label.Name
	}
	return []DomainEvent{{
		ID:          fmt.Sprintf("wh:%s:%s#pr-%d:%s", deliveryID, repo.String(), pr.Number, evType),
		Type:        evType,
		Source:      SourceWebhook,
		Repo:        repo,
		PRNumber:    pr.Number,
		DeliveryID:  deliveryID,
		Actor:       p.Sender.toForge(),
		Label:       label,
		HeadSHA:     pr.HeadSHA,
		BaseRef:     pr.BaseRef,
		Draft:       pr.Draft,
		OccurredAt:  nonZeroTime(pr.UpdatedAt, h.clock.Now().UTC()),
		PullRequest: &pr,
	}}, nil
}

func mapPullRequestAction(action string, merged bool) (EventType, bool) {
	switch action {
	case "opened":
		return EventPullRequestOpened, true
	case "synchronize":
		return EventPullRequestSynchronize, true
	case "labeled":
		return EventPullRequestLabeled, true
	case "unlabeled":
		return EventPullRequestUnlabeled, true
	case "ready_for_review":
		return EventPullRequestReadyForReview, true
	case "closed":
		if merged {
			return EventPullRequestMerged, true
		}
		return EventPullRequestClosedUnmerged, true
	default:
		return "", false
	}
}

type whReview struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id"`
	User        whUser    `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
	HTMLURL     string    `json:"html_url"`
}

type whPRReviewPayload struct {
	Action      string        `json:"action"`
	PullRequest whPullRequest `json:"pull_request"`
	Review      whReview      `json:"review"`
	Repository  whRepository  `json:"repository"`
	Sender      whUser        `json:"sender"`
}

func (h *WebhookHandler) normalizePullRequestReviewWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whPRReviewPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Action != "submitted" {
		return nil, nil
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	rev := forge.Review{
		ID:          p.Review.ID,
		NodeID:      p.Review.NodeID,
		PRNumber:    p.PullRequest.Number,
		Author:      p.Review.User.toForge(),
		State:       p.Review.State,
		Body:        p.Review.Body,
		CommitID:    p.Review.CommitID,
		SubmittedAt: p.Review.SubmittedAt,
		HTMLURL:     p.Review.HTMLURL,
	}
	return []DomainEvent{{
		ID:          fmt.Sprintf("wh:%s:review:%d", deliveryID, rev.ID),
		Type:        EventPullRequestReviewSubmitted,
		Source:      SourceWebhook,
		Repo:        repo,
		PRNumber:    p.PullRequest.Number,
		DeliveryID:  deliveryID,
		Actor:       p.Sender.toForge(),
		HeadSHA:     p.Review.CommitID,
		ReviewState: p.Review.State,
		CommentBody: p.Review.Body,
		OccurredAt:  nonZeroTime(p.Review.SubmittedAt, h.clock.Now().UTC()),
		Review:      &rev,
	}}, nil
}

type whPRReviewCommentPayload struct {
	Action      string        `json:"action"`
	PullRequest whPullRequest `json:"pull_request"`
	Comment     whComment     `json:"comment"`
	Repository  whRepository  `json:"repository"`
	Sender      whUser        `json:"sender"`
}

func (h *WebhookHandler) normalizePRReviewCommentWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whPRReviewCommentPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Action != "created" {
		return nil, nil
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	cm := p.Comment.toForge(0, p.PullRequest.Number)
	return []DomainEvent{{
		ID:          fmt.Sprintf("wh:%s:pr_comment:%d", deliveryID, cm.ID),
		Type:        EventPullRequestReviewCommentAdded,
		Source:      SourceWebhook,
		Repo:        repo,
		PRNumber:    p.PullRequest.Number,
		DeliveryID:  deliveryID,
		Actor:       p.Sender.toForge(),
		HeadSHA:     p.Comment.CommitID,
		CommentID:   cm.ID,
		CommentBody: cm.Body,
		OccurredAt:  nonZeroTime(cm.UpdatedAt, h.clock.Now().UTC()),
		Comment:     &cm,
	}}, nil
}

type whCheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	HeadSHA     string     `json:"head_sha"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	CompletedAt *time.Time `json:"completed_at"`
}

type whCheckRunPayload struct {
	Action     string       `json:"action"`
	CheckRun   whCheckRun   `json:"check_run"`
	Repository whRepository `json:"repository"`
	Sender     whUser       `json:"sender"`
}

func (h *WebhookHandler) normalizeCheckRunWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whCheckRunPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.Action != "completed" {
		return nil, nil
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	cr := forge.CheckRun{
		ID:          p.CheckRun.ID,
		Name:        p.CheckRun.Name,
		HeadSHA:     p.CheckRun.HeadSHA,
		Status:      p.CheckRun.Status,
		Conclusion:  p.CheckRun.Conclusion,
		CompletedAt: p.CheckRun.CompletedAt,
	}
	occurred := h.clock.Now().UTC()
	if p.CheckRun.CompletedAt != nil {
		occurred = *p.CheckRun.CompletedAt
	}
	return []DomainEvent{{
		ID:              fmt.Sprintf("wh:%s:check_run:%d", deliveryID, cr.ID),
		Type:            EventCheckRunCompleted,
		Source:          SourceWebhook,
		Repo:            repo,
		DeliveryID:      deliveryID,
		Actor:           p.Sender.toForge(),
		HeadSHA:         cr.HeadSHA,
		CheckName:       cr.Name,
		CheckConclusion: cr.Conclusion,
		OccurredAt:      occurred,
		CheckRun:        &cr,
	}}, nil
}

type whStatusPayload struct {
	ID          int64        `json:"id"`
	SHA         string       `json:"sha"`
	State       string       `json:"state"`
	Context     string       `json:"context"`
	Description string       `json:"description"`
	TargetURL   string       `json:"target_url"`
	UpdatedAt   time.Time    `json:"updated_at"`
	Repository  whRepository `json:"repository"`
	Sender      whUser       `json:"sender"`
}

func (h *WebhookHandler) normalizeStatusWebhook(deliveryID string, body []byte) ([]DomainEvent, error) {
	var p whStatusPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	repo, err := forge.ParseRepoID(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	st := forge.CommitStatus{
		ID:          p.ID,
		State:       p.State,
		Context:     p.Context,
		Description: p.Description,
		TargetURL:   p.TargetURL,
		UpdatedAt:   p.UpdatedAt,
	}
	return []DomainEvent{{
		ID:                fmt.Sprintf("wh:%s:status:%d", deliveryID, p.ID),
		Type:              EventCommitStatusUpdated,
		Source:            SourceWebhook,
		Repo:              repo,
		DeliveryID:        deliveryID,
		Actor:             p.Sender.toForge(),
		HeadSHA:           p.SHA,
		CommitStatusState: p.State,
		OccurredAt:        nonZeroTime(p.UpdatedAt, h.clock.Now().UTC()),
		CommitStatus:      &st,
	}}, nil
}

func nonZeroTime(t, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback
	}
	return t
}
