package reviewservice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// TrustDecision captures the outcome of evaluating Path A trust_policy and safety gates.
type TrustDecision struct {
	Allowed bool
	Reason  string
	Err     error
}

// TrustPolicyInput collects inputs needed to evaluate Path A authorization fail-closed.
type TrustPolicyInput struct {
	Forge            forge.GitForgePort
	Repo             forge.RepoID
	PR               forge.PullRequest
	RepoConfig       config.RepoConfig
	TriggerActor     string
	AllowPublicRepos bool
	FactoryBotLogins []string
}

// EvaluatePathATrust enforces loop prevention, public-repo fail-closed gating,
// external_prs.enabled, and permission >= write trust_policy checks for Path A PRs.
func EvaluatePathATrust(ctx context.Context, in TrustPolicyInput) TrustDecision {
	if isFactoryAuthoredPR(in.PR, in.FactoryBotLogins) {
		return denyDecision("skipping factory-authored PR to prevent review loop", ErrFactoryAuthoredPR)
	}
	if !in.RepoConfig.Review.ExternalPRs.Enabled {
		return denyDecision("review.external_prs.enabled is false", ErrTrustPolicyDenied)
	}
	if in.Forge == nil {
		return denyDecision("forge client is required for trust_policy verification", ErrTrustPolicyDenied)
	}

	repoMeta, err := in.Forge.GetRepository(ctx, in.Repo)
	if err != nil {
		return denyDecision(fmt.Sprintf("fetch repository visibility: %v", err), fmt.Errorf("%w: %w", ErrTrustPolicyDenied, err))
	}
	if isPublicRepo(repoMeta) && !in.AllowPublicRepos {
		return denyDecision("public repository reviews blocked until allow_public_repos=true (Tasks 6.3a-6.3b)", ErrPublicRepoDisabled)
	}

	policy := normalizeTrustPolicy(in.RepoConfig.Review.ExternalPRs.TrustPolicy)
	return evaluatePolicyByMode(ctx, in, policy)
}

func evaluatePolicyByMode(ctx context.Context, in TrustPolicyInput, policy string) TrustDecision {
	switch policy {
	case "collaborators_only":
		return checkWritePermission(ctx, in.Forge, in.Repo, in.PR.Author.Login, "PR author")
	case "label_opt_in":
		return evaluateLabelOptIn(ctx, in)
	case "all_public":
		if !in.AllowPublicRepos {
			return denyDecision("trust_policy all_public requires allow_public_repos=true (Tasks 6.3a-6.3b)", ErrPublicRepoDisabled)
		}
		// Until Slice 6.3a/6.3b TOCTOU & runsc hardening land, require write permission even here.
		return checkWritePermission(ctx, in.Forge, in.Repo, in.PR.Author.Login, "PR author")
	default:
		return denyDecision(fmt.Sprintf("unknown trust_policy %q", policy), ErrTrustPolicyDenied)
	}
}

func evaluateLabelOptIn(ctx context.Context, in TrustPolicyInput) TrustDecision {
	optInLabel := strings.TrimSpace(in.RepoConfig.Review.ExternalPRs.OptInLabel)
	if optInLabel == "" {
		optInLabel = DefaultOptInLabel
	}
	if !hasLabelFold(in.PR.Labels, optInLabel) {
		return denyDecision(fmt.Sprintf("PR #%d missing opt-in label %q", in.PR.Number, optInLabel), ErrTrustPolicyDenied)
	}
	actor := strings.TrimSpace(in.TriggerActor)
	if actor == "" {
		actor = strings.TrimSpace(in.PR.Author.Login)
	}
	return checkWritePermission(ctx, in.Forge, in.Repo, actor, "opt-in actor")
}

func checkWritePermission(ctx context.Context, fg forge.GitForgePort, repo forge.RepoID, login, role string) TrustDecision {
	trimmed := strings.TrimSpace(login)
	if trimmed == "" {
		return denyDecision(role+" login is empty", ErrTrustPolicyDenied)
	}
	perm, err := fg.GetUserPermission(ctx, repo, trimmed)
	if err != nil {
		return denyDecision(fmt.Sprintf("check permission for %s %q: %v", role, trimmed, err), fmt.Errorf("%w: %w", ErrTrustPolicyDenied, err))
	}
	if !perm.HasWriteAccess() {
		return denyDecision(fmt.Sprintf("%s %q has permission %q (requires >= write)", role, trimmed, perm), ErrTrustPolicyDenied)
	}
	return TrustDecision{Allowed: true, Reason: fmt.Sprintf("%s %q verified with permission %q", role, trimmed, perm)}
}

// CanExecutePathATests enforces default-OFF Path A test execution and blocks
// untrusted execution on the standard "docker" runtime.
func CanExecutePathATests(allowGlobal bool, pathARuntime string, repoCfg config.RepoConfig) error {
	if !repoCfg.Review.ExternalPRs.RunTier0Tests {
		return ErrPathATestsDisabled
	}
	if !allowGlobal {
		return fmt.Errorf("%w: daemon allow_path_a_tests is false", ErrPathATestsDisabled)
	}
	rt := strings.ToLower(strings.TrimSpace(pathARuntime))
	if rt == "" || rt == DefaultPathARuntime {
		return fmt.Errorf("%w: got %q", ErrPathATestsUnsafeRuntime, rt)
	}
	return nil
}

func checkPathAQuotas(
	ctx context.Context,
	store Store,
	now time.Time,
	repo string,
	maxPerHour int,
	maxCostPerDay float64,
) error {
	if maxPerHour > 0 {
		count, err := store.CountReviewsSince(ctx, repo, now.Add(-time.Hour))
		if err != nil {
			return fmt.Errorf("count hourly reviews: %w", err)
		}
		if count >= int64(maxPerHour) {
			return fmt.Errorf("%w: %d/%d reviews in last hour for %s", ErrHourlyLimitExceeded, count, maxPerHour, repo)
		}
	}
	if maxCostPerDay > 0 {
		dayStart := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
		spend, err := store.SumSpendSince(ctx, repo, dayStart)
		if err != nil {
			return fmt.Errorf("sum daily review spend: %w", err)
		}
		if spend >= maxCostPerDay {
			return fmt.Errorf("%w: $%.4f/$%.4f spent today for %s", ErrDailyBudgetExceeded, spend, maxCostPerDay, repo)
		}
	}
	return nil
}

func effectivePathACaps(repoCfg config.RepoConfig, cfgMaxPerHour int, cfgMaxCostPerDay float64) (int, float64) {
	maxHour := cfgMaxPerHour
	if maxHour <= 0 {
		maxHour = DefaultMaxReviewsPerHour
	}
	if repoCfg.Review.ExternalPRs.MaxReviewsPerHour > 0 && repoCfg.Review.ExternalPRs.MaxReviewsPerHour < maxHour {
		maxHour = repoCfg.Review.ExternalPRs.MaxReviewsPerHour
	}

	maxDay := cfgMaxCostPerDay
	if maxDay <= 0 {
		maxDay = DefaultMaxCostUSDPerDay
	}
	if repoCfg.Review.ExternalPRs.MaxCostUSDPerDay > 0 && repoCfg.Review.ExternalPRs.MaxCostUSDPerDay < maxDay {
		maxDay = repoCfg.Review.ExternalPRs.MaxCostUSDPerDay
	}
	return maxHour, maxDay
}

func isFactoryAuthoredPR(pr forge.PullRequest, botLogins []string) bool {
	author := strings.TrimSpace(pr.Author.Login)
	if author == "" {
		return false
	}
	for _, bot := range botLogins {
		trimmed := strings.TrimSpace(bot)
		if trimmed != "" && strings.EqualFold(author, trimmed) {
			return true
		}
	}
	return false
}

func isPublicRepo(repo forge.Repository) bool {
	if repo.Visibility == forge.VisibilityPublic {
		return true
	}
	if repo.Visibility == forge.VisibilityPrivate || repo.Visibility == forge.VisibilityInternal {
		return false
	}
	return !repo.Private
}

func normalizeTrustPolicy(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "collaborators_only"
	}
	return p
}

func hasLabelFold(labels []string, target string) bool {
	for _, lbl := range labels {
		if strings.EqualFold(strings.TrimSpace(lbl), target) {
			return true
		}
	}
	return false
}

func denyDecision(reason string, err error) TrustDecision {
	return TrustDecision{Allowed: false, Reason: reason, Err: err}
}
