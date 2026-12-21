// Package review implements Task 3.4: the pre-push local Path B review
// coordinator (calling pkg/reviewengine.ReviewServicePort on the pristine clone
// with incremental round >= 2 diffing and deterministic convergence checks) and
// the full 2-Minute Human Review PR Body renderer with secret redaction.
//
// This package intentionally NEVER imports internal/reviewservice; cross-service
// calls flow strictly through pkg/reviewengine.ReviewServicePort wired by the caller.
package review

import (
	"context"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

// DefaultMaxRounds is the default cap on Path B pre-push review rounds before
// escalating to needs_attention (Draft PR + factory:needs-attention).
const DefaultMaxRounds = 3

// DefaultMaxSnapshotBytes caps individual file reads from the pristine clone
// during $0 grounding snapshot collection.
const DefaultMaxSnapshotBytes = 1 << 20 // 1 MiB

// Outcome classifies the deterministic routing decision produced by Coordinator.ReviewRound.
type Outcome string

const (
	// OutcomeApproved clears the task for host push and Ready PR creation.
	OutcomeApproved Outcome = "approved"
	// OutcomeSendBack returns actionable feedback for the next Writer retry round.
	OutcomeSendBack Outcome = "send_back"
	// OutcomeNeedsAttention halts the loop on non-convergence or max rounds,
	// instructing the caller to push a Draft PR labeled factory:needs-attention.
	OutcomeNeedsAttention Outcome = "needs_attention"
)

// DiffFunc extracts the git unified diff and touched file paths between fromSHA and toSHA.
type DiffFunc func(ctx context.Context, repoDir, fromSHA, toSHA string) (diff string, touchedFiles []string, err error)

// SnapshotFunc reads pristine HEAD file contents keyed by repo-relative path for $0 grounding.
type SnapshotFunc func(ctx context.Context, repoDir, headSHA string, touchedFiles []string) (map[string]string, error)

// CoordinatorConfig configures a pre-push local Path B review Coordinator.
type CoordinatorConfig struct {
	Port             reviewengine.ReviewServicePort
	DiffFn           DiffFunc
	SnapshotFn       SnapshotFunc
	DefaultMaxRounds int
}

// RoundRequest carries the pristine-clone and task context for one pre-push review round.
type RoundRequest struct {
	RepoFullName           string
	IssueNumber            int
	PRNumber               int
	RepoDir                string
	BaseSHA                string
	PrevHeadSHA            string
	HeadSHA                string
	Round                  int
	ClaimEpoch             int64
	RunID                  string
	TaskContractText       string
	OwningPaths            []string
	ChangeLabel            string
	Gate                   gate.GateReport
	SkillsText             string
	AgentsMD               string
	RepoMap                string
	UntrustedComments      []string
	ReviewConfig           config.ReviewConfig
	WriterModel            string
	LensModel              string
	CriticModel            string
	CriticAltModel         string
	ConfiguredProviders    map[string]bool
	PriorFindings          []reviewengine.Finding
	ModelCacheMinTokens    int
	GroundingLineTolerance int
	DeepTraceEligible      bool
}

// RoundResult reports the deterministic verdict, convergence decision, PR routing
// directives, and structured Writer feedback for one pre-push review round.
type RoundResult struct {
	Outcome              Outcome
	Round                int
	MaxRounds            int
	DiffFromSHA          string
	DiffToSHA            string
	Incremental          bool
	Verdict              reviewengine.ReviewVerdict
	RepeatedFingerprints []string
	NonConverged         bool
	MaxRoundsReached     bool
	FeedbackSummary      string
	Reason               string
	MarkDraft            bool
	ReadyToPush          bool
	AddLabels            []string
	RemoveLabels         []string
}
