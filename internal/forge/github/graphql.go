package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

const maxGraphQLBlockerBatchSize = 20

// ListBlockedBy queries native GitHub GraphQL `blockedBy` dependencies for a batch
// of issues, defaulting empty Repo fields to repo.
func (c *Client) ListBlockedBy(
	ctx context.Context,
	repo forge.RepoID,
	issues []forge.BlockerRef,
) (map[forge.BlockerRef][]forge.BlockerRef, error) {
	return c.BatchGetBlockers(ctx, repo, issues)
}

// BatchGetBlockers resolves native GitHub GraphQL `blockedBy` dependencies for the
// given issues in bounded GraphQL batches, supporting cross-repo blockers.
func (c *Client) BatchGetBlockers(
	ctx context.Context,
	defaultRepo forge.RepoID,
	issues []forge.BlockerRef,
) (map[forge.BlockerRef][]forge.BlockerRef, error) {
	normalized, err := normalizeBlockerRefs(defaultRepo, issues)
	if err != nil {
		return nil, err
	}
	result := make(map[forge.BlockerRef][]forge.BlockerRef, len(normalized))
	if len(normalized) == 0 {
		return result, nil
	}

	scopedCtx := withRepoScope(ctx, defaultRepo)
	for start := 0; start < len(normalized); start += maxGraphQLBlockerBatchSize {
		end := start + maxGraphQLBlockerBatchSize
		if end > len(normalized) {
			end = len(normalized)
		}
		if err := c.fetchBlockerBatch(scopedCtx, normalized[start:end], result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func normalizeBlockerRefs(defaultRepo forge.RepoID, issues []forge.BlockerRef) ([]forge.BlockerRef, error) {
	if len(issues) == 0 {
		return nil, nil
	}
	seen := make(map[forge.BlockerRef]struct{}, len(issues))
	out := make([]forge.BlockerRef, 0, len(issues))
	for _, ref := range issues {
		repo := ref.Repo
		if isBlank(repo.Owner) {
			repo.Owner = defaultRepo.Owner
		}
		if isBlank(repo.Name) {
			repo.Name = defaultRepo.Name
		}
		if isBlank(repo.Owner) || isBlank(repo.Name) {
			return nil, fmt.Errorf("batch get blockers: repository owner and name are required for issue #%d", ref.IssueNumber)
		}
		if ref.IssueNumber <= 0 {
			return nil, fmt.Errorf("batch get blockers: issue number must be positive, got %d", ref.IssueNumber)
		}
		key := forge.BlockerRef{
			Repo:        repo,
			IssueNumber: ref.IssueNumber,
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

func (c *Client) fetchBlockerBatch(
	ctx context.Context,
	batch []forge.BlockerRef,
	dst map[forge.BlockerRef][]forge.BlockerRef,
) error {
	query, vars := buildBatchBlockersQuery(batch)
	var rawData map[string]json.RawMessage
	if err := c.doGraphQL(ctx, query, vars, &rawData, false); err != nil {
		return fmt.Errorf("batch get blockers: %w", err)
	}

	for i, ref := range batch {
		alias := blockerQueryAlias(i)
		rawNode, ok := rawData[alias]
		if !ok || len(rawNode) == 0 || string(rawNode) == "null" {
			dst[ref] = nil
			continue
		}
		blockers, err := decodeBlockerRepoNode(ref.Repo, rawNode)
		if err != nil {
			return fmt.Errorf("decode blockers for %s#%d: %w", ref.Repo.String(), ref.IssueNumber, err)
		}
		dst[ref] = blockers
	}
	return nil
}

func blockerQueryAlias(idx int) string {
	return fmt.Sprintf("issue_%d", idx)
}

func buildBatchBlockersQuery(batch []forge.BlockerRef) (string, map[string]any) {
	var decls strings.Builder
	var body strings.Builder
	vars := make(map[string]any, len(batch)*3)

	for i, ref := range batch {
		if i > 0 {
			decls.WriteString(", ")
		}
		fmt.Fprintf(&decls, "$owner%d: String!, $name%d: String!, $num%d: Int!", i, i, i)
		fmt.Fprintf(&body,
			"  %s: repository(owner: $owner%d, name: $name%d) {\n"+
				"    issue(number: $num%d) {\n"+
				"      blockedBy(first: 100) {\n"+
				"        nodes {\n"+
				"          number\n"+
				"          state\n"+
				"          title\n"+
				"          repository {\n"+
				"            owner { login }\n"+
				"            name\n"+
				"          }\n"+
				"        }\n"+
				"      }\n"+
				"    }\n"+
				"  }\n",
			blockerQueryAlias(i), i, i, i,
		)
		vars[fmt.Sprintf("owner%d", i)] = ref.Repo.Owner
		vars[fmt.Sprintf("name%d", i)] = ref.Repo.Name
		vars[fmt.Sprintf("num%d", i)] = ref.IssueNumber
	}

	query := fmt.Sprintf("query BatchGetBlockers(%s) {\n%s}", decls.String(), body.String())
	return query, vars
}

type ghBlockerRepoNode struct {
	Issue *struct {
		BlockedBy struct {
			Nodes []ghBlockerIssueNode `json:"nodes"`
		} `json:"blockedBy"`
	} `json:"issue"`
}

type ghBlockerIssueNode struct {
	Number     int64  `json:"number"`
	State      string `json:"state"`
	Title      string `json:"title"`
	Repository struct {
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
		Name string `json:"name"`
	} `json:"repository"`
}

func decodeBlockerRepoNode(fallbackRepo forge.RepoID, raw json.RawMessage) ([]forge.BlockerRef, error) {
	var parsed ghBlockerRepoNode
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	if parsed.Issue == nil {
		return nil, nil
	}
	nodes := parsed.Issue.BlockedBy.Nodes
	if len(nodes) == 0 {
		return nil, nil
	}
	out := make([]forge.BlockerRef, 0, len(nodes))
	for _, n := range nodes {
		if n.Number <= 0 {
			return nil, errors.New("blocker node missing positive issue number")
		}
		repo := forge.RepoID{
			Owner: strings.TrimSpace(n.Repository.Owner.Login),
			Name:  strings.TrimSpace(n.Repository.Name),
		}
		if isBlank(repo.Owner) {
			repo.Owner = fallbackRepo.Owner
		}
		if isBlank(repo.Name) {
			repo.Name = fallbackRepo.Name
		}
		out = append(out, forge.BlockerRef{
			Repo:        repo,
			IssueNumber: n.Number,
			State:       strings.ToLower(strings.TrimSpace(n.State)),
			Title:       n.Title,
		})
	}
	return out, nil
}
