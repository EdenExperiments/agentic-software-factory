package reviewservice_test

import (
	"context"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

const sampleUnifiedDiff = `diff --git a/internal/auth/token.go b/internal/auth/token.go
--- a/internal/auth/token.go
+++ b/internal/auth/token.go
@@ -10,4 +10,5 @@ func verify(sig, want []byte) bool {
 	if len(sig) == 0 {
 		return false
 	}
-	return bytes.Equal(sig, want)
+	return compareBytes(sig, want)
+	// trailing note
 }
diff --git a/internal/old.go b/internal/old.go
--- a/internal/old.go
+++ /dev/null
@@ -1,2 +0,0 @@
-package old
-var dead = true
`

func TestParseDiffRightLinesAndPartition(t *testing.T) {
	lines := reviewservice.ParseDiffRightLines(sampleUnifiedDiff)
	tokenLines := lines["internal/auth/token.go"]
	for _, want := range []int{10, 11, 12, 13, 14, 15} {
		if !tokenLines[want] {
			t.Errorf("expected line %d in token.go RIGHT lines, got %+v", want, tokenLines)
		}
	}
	if _, exists := lines["internal/old.go"]; exists {
		t.Fatalf("deleted file /dev/null should not have RIGHT lines")
	}

	inline, folded := reviewservice.PartitionInlineComments(sampleUnifiedDiff, []reviewengine.Finding{
		{
			ID:           "F-01",
			FindingType:  reviewengine.FindingTypeDefect,
			Fingerprint:  "sec-timing:token.go",
			Lens:         reviewengine.LensSecurity,
			Severity:     reviewengine.SeverityHigh,
			File:         "./internal/auth/token.go",
			Line:         13,
			Title:        "Non-constant-time comparison",
			Evidence:     "compareBytes is not constant-time",
			SuggestedFix: "Use hmac.Equal",
		},
		{
			ID:          "F-02",
			FindingType: reviewengine.FindingTypeOmission,
			Fingerprint: "docs-missing:adr",
			Lens:        reviewengine.LensDocsADRFreshness,
			Severity:    reviewengine.SeverityLow,
			File:        "docs/decisions/0001.md",
			Line:        0,
			Title:       "ADR needs update",
		},
		{
			ID:          "F-03",
			FindingType: reviewengine.FindingTypeDefect,
			Fingerprint: "oob:token.go",
			Lens:        reviewengine.LensCorrectness,
			Severity:    reviewengine.SeverityMedium,
			File:        "internal/auth/token.go",
			Line:        999,
			Title:       "Outside hunk line",
		},
	})
	if len(inline) != 1 || inline[0].Line != 13 || inline[0].Side != "RIGHT" {
		t.Fatalf("unexpected inline comments: %+v", inline)
	}
	if len(folded) != 2 {
		t.Fatalf("unexpected folded findings count: got %d (%+v)", len(folded), folded)
	}
}

func TestReviewPublisher_CheckRunInlineAndIdempotentMarker(t *testing.T) {
	ctx := context.Background()
	repo := forge.RepoID{Owner: "acme", Name: "app"}
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Private:       true,
		Visibility:    forge.VisibilityPrivate,
	})
	pr := ff.SeedPullRequest(repo, forge.PullRequest{
		Number:  7,
		Title:   "Update token compare",
		State:   "open",
		HeadRef: "feat/token",
		HeadSHA: "abc1234567890",
		BaseRef: "main",
		BaseSHA: "base000",
		Author:  forge.User{Login: "alice"},
	})

	pub := reviewservice.NewReviewPublisher(reviewservice.PublisherConfig{
		Forge:   ff,
		Tracker: ff,
	})

	fakeSecret := "ghp_123456789012345678901234567890123456"
	verdict := reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		IdempotencyKey:  reviewengine.PathAIdempotencyKey(repo.String(), int(pr.Number), pr.HeadSHA),
		Mode:            reviewengine.ReviewModePROnly,
		Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierHigh, Score: 72, Triggers: []string{"sensitive:auth"}},
		OverallSeverity: reviewengine.SeverityHigh,
		Decision:        reviewengine.DecisionSendBack,
		SameFamily:      true,
		LensesRun:       []reviewengine.Lens{reviewengine.LensCorrectness, reviewengine.LensSecurity},
		Findings: []reviewengine.Finding{
			{
				ID:           "F-01",
				FindingType:  reviewengine.FindingTypeDefect,
				Fingerprint:  "sec-timing:token.go",
				Lens:         reviewengine.LensSecurity,
				Severity:     reviewengine.SeverityHigh,
				File:         "internal/auth/token.go",
				Line:         13,
				Title:        "Timing leak",
				Evidence:     "leaked secret " + fakeSecret,
				SuggestedFix: "Use hmac.Equal",
			},
			{
				ID:          "F-02",
				FindingType: reviewengine.FindingTypeOmission,
				Fingerprint: "docs-missing",
				Lens:        reviewengine.LensDocsADRFreshness,
				Severity:    reviewengine.SeverityLow,
				File:        "docs/arch.md",
				Line:        0,
				Title:       "Update living doc",
			},
		},
		Usage: reviewengine.UsageSummary{InputTokens: 1000, CachedTokens: 4000, OutputTokens: 300, CostUSD: 0.12},
	}

	res1, err := pub.PublishVerdict(ctx, repo, pr.Number, pr.HeadSHA, sampleUnifiedDiff, verdict)
	if err != nil {
		t.Fatalf("PublishVerdict #1: %v", err)
	}
	if res1.CheckRunConclusion != "neutral" || res1.UsedCommitStatusFallback {
		t.Fatalf("expected neutral Check Run, got %+v", res1)
	}
	if res1.InlineCommentsPosted != 1 || res1.FoldedFindingsCount != 1 || res1.UsedInline422Fallback {
		t.Fatalf("unexpected inline/folded counts: %+v", res1)
	}
	if strings.Contains(res1.SummaryBody, fakeSecret) {
		t.Fatalf("secret leaked in summary body: %s", res1.SummaryBody)
	}

	// Verify inline comment was redacted too.
	comments, err := ff.ListPRReviewCommentsConditional(ctx, repo, forge.ConditionalRequest{})
	if err != nil || len(comments.Items) != 1 {
		t.Fatalf("expected 1 inline comment, got %d (err=%v)", len(comments.Items), err)
	}
	if strings.Contains(comments.Items[0].Body, fakeSecret) {
		t.Fatalf("secret leaked in inline comment: %s", comments.Items[0].Body)
	}

	// Re-publishing updates the SAME <!-- factory-review:v1 --> marker comment in place.
	res2, err := pub.PublishVerdict(ctx, repo, pr.Number, pr.HeadSHA, sampleUnifiedDiff, verdict)
	if err != nil {
		t.Fatalf("PublishVerdict #2: %v", err)
	}
	if res2.MarkerCommentID != res1.MarkerCommentID {
		t.Fatalf("expected marker comment upsert ID %d, got %d", res1.MarkerCommentID, res2.MarkerCommentID)
	}
	issueCmts, err := ff.ListIssueComments(ctx, repo, pr.Number)
	if err != nil || len(issueCmts) != 1 {
		t.Fatalf("expected exactly 1 marker comment after re-publish, got %d (err=%v)", len(issueCmts), err)
	}
	if !strings.HasPrefix(issueCmts[0].Body, reviewservice.ReviewMarker) {
		t.Fatalf("marker comment missing prefix: %s", issueCmts[0].Body)
	}
}

func TestReviewPublisher_422InlineFallbackAndCommitStatusFallback(t *testing.T) {
	ctx := context.Background()
	repo := forge.RepoID{Owner: "acme", Name: "app"}
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Private:       true,
		Visibility:    forge.VisibilityPrivate,
	})
	pr := ff.SeedPullRequest(repo, forge.PullRequest{
		Number:  12,
		State:   "open",
		HeadRef: "feat/x",
		HeadSHA: "sha12",
		BaseRef: "main",
		Author:  forge.User{Login: "alice"},
	})

	// Force GitHub 403 on Check Run (PAT mode unsupported) and 422 on inline line 13.
	ff.SetFaultHook(fake.OpUpsertCheckRun, func(context.Context, fake.Operation, forge.RepoID) error {
		return fake.NewAPIError(403, "Resource not accessible by personal access token")
	})
	ff.InjectInlineReview422(repo, pr.Number, "internal/auth/token.go", 13, false)

	pub := reviewservice.NewReviewPublisher(reviewservice.PublisherConfig{
		Forge:   ff,
		Tracker: ff,
	})
	verdict := reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		IdempotencyKey:  reviewengine.PathAIdempotencyKey(repo.String(), int(pr.Number), pr.HeadSHA),
		Mode:            reviewengine.ReviewModePROnly,
		Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierMedium, Score: 45},
		OverallSeverity: reviewengine.SeverityMedium,
		Decision:        reviewengine.DecisionApprove,
		Findings: []reviewengine.Finding{
			{
				ID:          "F-01",
				FindingType: reviewengine.FindingTypeDefect,
				Fingerprint: "fp-1",
				Lens:        reviewengine.LensCorrectness,
				Severity:    reviewengine.SeverityMedium,
				File:        "internal/auth/token.go",
				Line:        13,
				Title:       "Unplaceable inline finding",
				Evidence:    "should fold on 422",
			},
		},
	}

	res, err := pub.PublishVerdict(ctx, repo, pr.Number, pr.HeadSHA, sampleUnifiedDiff, verdict)
	if err != nil {
		t.Fatalf("PublishVerdict fallback: %v", err)
	}
	if !res.UsedCommitStatusFallback || res.CommitStatusID == 0 {
		t.Fatalf("expected Commit Status fallback, got %+v", res)
	}
	statuses, err := ff.ListCommitStatuses(ctx, repo, pr.HeadSHA)
	if err != nil || len(statuses) != 1 || statuses[0].Context != reviewservice.DefaultCommitStatusContext {
		t.Fatalf("unexpected commit statuses: %+v (err=%v)", statuses, err)
	}
	if !res.UsedInline422Fallback || res.InlineCommentsPosted != 0 || res.FoldedFindingsCount != 1 {
		t.Fatalf("expected 422 inline fallback folding 1 finding, got %+v", res)
	}
	if !strings.Contains(res.SummaryBody, "422 Fallback") || !strings.Contains(res.SummaryBody, "Unplaceable inline finding") {
		t.Fatalf("expected folded finding in summary body, got:\n%s", res.SummaryBody)
	}
}
