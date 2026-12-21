package reviewservice_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestEvaluatePathATrust(t *testing.T) {
	ctx := context.Background()
	repo := forge.RepoID{Owner: "acme", Name: "app"}

	baseCfg := func() config.RepoConfig {
		cfg := config.DefaultRepoConfig()
		cfg.Review.ExternalPRs.Enabled = true
		cfg.Review.ExternalPRs.TrustPolicy = "collaborators_only"
		return cfg
	}

	tests := []struct {
		name             string
		visibility       forge.Visibility
		private          bool
		allowPublic      bool
		repoCfg          func() config.RepoConfig
		author           string
		authorPerm       forge.PermissionLevel
		triggerActor     string
		triggerPerm      forge.PermissionLevel
		prLabels         []string
		factoryBotLogins []string
		wantAllowed      bool
		wantErr          error
	}{
		{
			name:        "private repo write collaborator allowed",
			visibility:  forge.VisibilityPrivate,
			private:     true,
			repoCfg:     baseCfg,
			author:      "alice",
			authorPerm:  forge.PermissionWrite,
			wantAllowed: true,
		},
		{
			name:        "private repo maintain collaborator allowed",
			visibility:  forge.VisibilityPrivate,
			private:     true,
			repoCfg:     baseCfg,
			author:      "bob",
			authorPerm:  forge.PermissionMaintain,
			wantAllowed: true,
		},
		{
			name:        "private repo triage role rejected",
			visibility:  forge.VisibilityPrivate,
			private:     true,
			repoCfg:     baseCfg,
			author:      "triager",
			authorPerm:  forge.PermissionTriage,
			wantAllowed: false,
			wantErr:     reviewservice.ErrTrustPolicyDenied,
		},
		{
			name:        "private repo read role rejected",
			visibility:  forge.VisibilityPrivate,
			private:     true,
			repoCfg:     baseCfg,
			author:      "reader",
			authorPerm:  forge.PermissionRead,
			wantAllowed: false,
			wantErr:     reviewservice.ErrTrustPolicyDenied,
		},
		{
			name:        "public repo fail-closed when allow_public_repos=false",
			visibility:  forge.VisibilityPublic,
			private:     false,
			allowPublic: false,
			repoCfg:     baseCfg,
			author:      "alice",
			authorPerm:  forge.PermissionAdmin,
			wantAllowed: false,
			wantErr:     reviewservice.ErrPublicRepoDisabled,
		},
		{
			name:        "public repo with allow_public_repos=true still enforces write permission",
			visibility:  forge.VisibilityPublic,
			private:     false,
			allowPublic: true,
			repoCfg:     baseCfg,
			author:      "external",
			authorPerm:  forge.PermissionRead,
			wantAllowed: false,
			wantErr:     reviewservice.ErrTrustPolicyDenied,
		},
		{
			name:       "all_public policy fail-closed when allow_public_repos=false",
			visibility: forge.VisibilityPrivate,
			private:    true,
			repoCfg: func() config.RepoConfig {
				c := baseCfg()
				c.Review.ExternalPRs.TrustPolicy = "all_public"
				return c
			},
			author:      "alice",
			authorPerm:  forge.PermissionAdmin,
			wantAllowed: false,
			wantErr:     reviewservice.ErrPublicRepoDisabled,
		},
		{
			name:       "label_opt_in missing label denied",
			visibility: forge.VisibilityPrivate,
			private:    true,
			repoCfg: func() config.RepoConfig {
				c := baseCfg()
				c.Review.ExternalPRs.TrustPolicy = "label_opt_in"
				c.Review.ExternalPRs.OptInLabel = "factory:review"
				return c
			},
			author:       "external",
			authorPerm:   forge.PermissionRead,
			triggerActor: "alice",
			triggerPerm:  forge.PermissionWrite,
			wantAllowed:  false,
			wantErr:      reviewservice.ErrTrustPolicyDenied,
		},
		{
			name:       "label_opt_in allowed when opt-in actor has write permission",
			visibility: forge.VisibilityPrivate,
			private:    true,
			repoCfg: func() config.RepoConfig {
				c := baseCfg()
				c.Review.ExternalPRs.TrustPolicy = "label_opt_in"
				c.Review.ExternalPRs.OptInLabel = "factory:review"
				return c
			},
			author:       "external",
			authorPerm:   forge.PermissionRead,
			triggerActor: "alice",
			triggerPerm:  forge.PermissionWrite,
			prLabels:     []string{"factory:review"},
			wantAllowed:  true,
		},
		{
			name:       "label_opt_in rejected when opt-in actor is triage",
			visibility: forge.VisibilityPrivate,
			private:    true,
			repoCfg: func() config.RepoConfig {
				c := baseCfg()
				c.Review.ExternalPRs.TrustPolicy = "label_opt_in"
				return c
			},
			author:       "external",
			authorPerm:   forge.PermissionRead,
			triggerActor: "triager",
			triggerPerm:  forge.PermissionTriage,
			prLabels:     []string{"factory:review"},
			wantAllowed:  false,
			wantErr:      reviewservice.ErrTrustPolicyDenied,
		},
		{
			name:             "factory-authored PR skipped to prevent loop",
			visibility:       forge.VisibilityPrivate,
			private:          true,
			repoCfg:          baseCfg,
			author:           "factory-bot[bot]",
			authorPerm:       forge.PermissionAdmin,
			factoryBotLogins: []string{"factory-bot[bot]"},
			wantAllowed:      false,
			wantErr:          reviewservice.ErrFactoryAuthoredPR,
		},
		{
			name:       "external_prs disabled rejected",
			visibility: forge.VisibilityPrivate,
			private:    true,
			repoCfg: func() config.RepoConfig {
				c := baseCfg()
				c.Review.ExternalPRs.Enabled = false
				return c
			},
			author:      "alice",
			authorPerm:  forge.PermissionAdmin,
			wantAllowed: false,
			wantErr:     reviewservice.ErrTrustPolicyDenied,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ff := fake.New()
			ff.SeedRepository(forge.Repository{
				ID:            repo,
				FullName:      repo.String(),
				DefaultBranch: "main",
				Private:       tc.private,
				Visibility:    tc.visibility,
			})
			ff.SetUserPermission(repo, tc.author, tc.authorPerm)
			if tc.triggerActor != "" {
				ff.SetUserPermission(repo, tc.triggerActor, tc.triggerPerm)
			}
			pr := forge.PullRequest{
				Number: 42,
				Author: forge.User{Login: tc.author},
				Labels: tc.prLabels,
			}

			dec := reviewservice.EvaluatePathATrust(ctx, reviewservice.TrustPolicyInput{
				Forge:            ff,
				Repo:             repo,
				PR:               pr,
				RepoConfig:       tc.repoCfg(),
				TriggerActor:     tc.triggerActor,
				AllowPublicRepos: tc.allowPublic,
				FactoryBotLogins: tc.factoryBotLogins,
			})
			if dec.Allowed != tc.wantAllowed {
				t.Fatalf("Allowed=%v, want %v (reason=%q err=%v)", dec.Allowed, tc.wantAllowed, dec.Reason, dec.Err)
			}
			if tc.wantErr != nil && !errors.Is(dec.Err, tc.wantErr) {
				t.Fatalf("Err=%v, want %v", dec.Err, tc.wantErr)
			}
		})
	}
}

func TestCanExecutePathATests(t *testing.T) {
	defaultCfg := config.DefaultRepoConfig()
	enabledCfg := config.DefaultRepoConfig()
	enabledCfg.Review.ExternalPRs.RunTier0Tests = true

	tests := []struct {
		name        string
		allowGlobal bool
		runtime     string
		cfg         config.RepoConfig
		wantErr     error
	}{
		{
			name:        "default OFF repo config",
			allowGlobal: true,
			runtime:     "runsc",
			cfg:         defaultCfg,
			wantErr:     reviewservice.ErrPathATestsDisabled,
		},
		{
			name:        "default OFF daemon flag",
			allowGlobal: false,
			runtime:     "runsc",
			cfg:         enabledCfg,
			wantErr:     reviewservice.ErrPathATestsDisabled,
		},
		{
			name:        "docker runtime rejected",
			allowGlobal: true,
			runtime:     "docker",
			cfg:         enabledCfg,
			wantErr:     reviewservice.ErrPathATestsUnsafeRuntime,
		},
		{
			name:        "empty runtime rejected",
			allowGlobal: true,
			runtime:     "",
			cfg:         enabledCfg,
			wantErr:     reviewservice.ErrPathATestsUnsafeRuntime,
		},
		{
			name:        "explicitly enabled with runsc allowed",
			allowGlobal: true,
			runtime:     "runsc",
			cfg:         enabledCfg,
			wantErr:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := reviewservice.CanExecutePathATests(tc.allowGlobal, tc.runtime, tc.cfg)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestCheckPathAQuotas_ViaService(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	store := reviewservice.NewMemoryStore()

	// Seed 2 recent Path A verdicts totaling $3.50.
	for _, item := range []struct {
		id   string
		cost float64
		at   time.Time
	}{
		{"k1", 1.50, now.Add(-20 * time.Minute)},
		{"k2", 2.00, now.Add(-10 * time.Minute)},
		{"k3", 5.00, now.Add(-2 * time.Hour)}, // outside hourly window, inside UTC day
	} {
		created, err := store.SaveReviewBundle(ctx, reviewservice.PRReviewRecord{
			ReviewID:        "r-" + item.id,
			IdempotencyKey:  item.id,
			Repo:            "acme/app",
			HeadSHA:         "sha-" + item.id,
			OverallSeverity: "low",
			Decision:        "approve",
			CreatedAt:       item.at,
		}, reviewservice.VerdictRecord{
			VerdictID:       "v-" + item.id,
			ReviewID:        "r-" + item.id,
			IdempotencyKey:  item.id,
			Repo:            "acme/app",
			Mode:            "pr_only",
			HeadSHA:         "sha-" + item.id,
			RiskTier:        "low",
			OverallSeverity: "low",
			Decision:        "approve",
			CostUSD:         item.cost,
			CreatedAt:       item.at,
		}, nil)
		if err != nil || !created {
			t.Fatalf("SaveReviewBundle(%s): created=%v err=%v", item.id, created, err)
		}
	}

	cnt, err := store.CountReviewsSince(ctx, "acme/app", now.Add(-time.Hour))
	if err != nil || cnt != 2 {
		t.Fatalf("CountReviewsSince=%d err=%v, want 2", cnt, err)
	}
	dayStart := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	spend, err := store.SumSpendSince(ctx, "acme/app", dayStart)
	if err != nil || spend != 8.50 {
		t.Fatalf("SumSpendSince=%f err=%v, want 8.50", spend, err)
	}
}
