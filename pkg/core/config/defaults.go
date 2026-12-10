package config

import "time"

// DefaultProtectedPaths returns the built-in protected path patterns that
// cannot be removed by per-repo /factory.yml configuration.
func DefaultProtectedPaths() []string {
	return []string{
		".github/**",
		".golangci.*",
		".arch-lint.yml",
		".go-arch-lint.yml",
		".gremlins.yaml",
		".semgrep*",
		"factory.yml",
		"AGENTS.md",
		"skills/**",
		".agents/skills/**",
		"Makefile",
		"Dockerfile*",
		".gitmodules",
		".gitattributes",
		".pre-commit*",
		"go.work",
		"go.work.sum",
		".npmrc",
		".yarnrc*",
		"pip.conf",
		".cargo/config.toml",
		".env*",
		"**/build.rs",
		"setup.py",
		"conftest.py",
		"eslint.config.*",
		"jest.config.*",
		"vitest.config.*",
		"tsconfig.json",
		"ruff.toml",
		".ruff.toml",
	}
}

// DefaultLaneConfigs returns the default execution configuration for all 8 lanes.
func DefaultLaneConfigs() map[Lane]LaneExecutionConfig {
	return map[Lane]LaneExecutionConfig{
		LaneWriter:   {Adapter: AdapterOpenCode, Model: "standard", Timeout: Duration(15 * time.Minute)},
		LaneReviewer: {Adapter: AdapterOpenCode, Model: "standard", Timeout: Duration(8 * time.Minute)},
		LanePRReview: {Adapter: AdapterOpenCode, Model: "standard", Timeout: Duration(8 * time.Minute)},
		LaneCritic:   {Adapter: AdapterLLMDirect, Model: "critic_alt", Timeout: Duration(5 * time.Minute)},
		LaneIntake:   {Adapter: AdapterOpenCode, Model: "fast", Timeout: Duration(5 * time.Minute)},
		LaneRevise:   {Adapter: AdapterOpenCode, Model: "standard", Timeout: Duration(10 * time.Minute)},
		LaneCIFix:    {Adapter: AdapterOpenCode, Model: "standard", Timeout: Duration(10 * time.Minute)},
		LaneRebase:   {Adapter: AdapterOpenCode, Model: "fast", Timeout: Duration(5 * time.Minute)},
	}
}

// DefaultRepoConfig returns the conservative baseline /factory.yml configuration
// used when a repository has no /factory.yml or as the overlay base.
func DefaultRepoConfig() RepoConfig {
	return RepoConfig{
		Version: 1,
		Branching: BranchingConfig{
			Mode:            "direct",
			AutoRebaseClean: true,
		},
		IssueContract: IssueContractConfig{
			Mode: "form",
			RequiredSections: []string{
				"summary",
				"scope_owning_paths",
				"acceptance_criteria",
				"verification",
				"out_of_scope",
			},
			AllowedChangeLabels: []string{
				"change:feat",
				"change:fix",
				"change:chore",
				"change:refactor",
				"change:test",
				"change:docs",
			},
		},
		Sandbox: RepoSandboxConfig{
			NetworkMode: "proxy_only",
			CPULimit:    "2.0",
			MemoryLimit: "4g",
		},
		Execution: ExecutionConfig{
			DefaultAdapter: AdapterOpenCode,
			DefaultModel:   "standard",
			DryRun:         false,
			PreWriteTriage: PreWriteTriageConfig{
				Enabled:   true,
				RiskFloor: "medium",
				Model:     "fast",
			},
			ModelRouting: ModelRoutingConfig{
				Enabled:          true,
				TrivialDocsDeps:  "fast",
				Standard:         "standard",
				HighRiskSecurity: "frontier",
			},
			Lanes:                           DefaultLaneConfigs(),
			MaxCIFixRetries:                 2,
			MaxRebaseRetries:                1,
			MaxReviseRounds:                 3,
			ReviseTriggerOnChangesRequested: true,
			ReviseCommentDebounce:           Duration(2 * time.Minute),
			TrajectoryWatchdog: TrajectoryWatchdogConfig{
				Enabled:                   true,
				MaxIdenticalCheckFailures: 3,
				MaxZeroEditTokenRatio:     0.50,
				EscalateModelOnce:         true,
			},
			Budgets: RepoBudgetsConfig{
				MaxCostUSDPerTask: RiskTieredBudget{Low: 2.00, Medium: 5.00, High: 12.00},
				MaxCostUSDPerDay:  25.00,
				MaxTokensPerRun:   500000,
			},
		},
		Quality: QualityConfig{
			AutoDetect:             true,
			LanguagePack:           "go",
			OwningPathsEnforcement: "advisory",
			AutoFixers: AutoFixersConfig{
				Enabled:  true,
				Commands: []string{"gofmt -w ."},
			},
			MaxTier0Retries:     2,
			MaxFilesChanged:     25,
			MaxDiffLines:        1500,
			DisallowBinaryFiles: true,
			ProtectedPaths:      DefaultProtectedPaths(),
			GuardedManifests:    GuardedManifestsConfig{Enabled: true},
			Commands: QualityCommandsConfig{
				Verify:    "go test ./...",
				RaceFlake: "go test -race -shuffle=on -count=2 {{changed_pkgs}}",
				Lint:      "golangci-lint run --new-from-rev={{base_sha}}",
				DeadCode:  "deadcode ./...",
				SAST:      "semgrep --config /opt/semgrep-rules --metrics=off --sarif {{changed_files}}",
				Mutation:  "gremlins unleash --diff {{base_sha}}",
			},
			RedToGreenOnFix:       true,
			MutationMinEfficacy:   75,
			MutationMinMutants:    5,
			MutationTimeout:       Duration(120 * time.Second),
			DiffCoverageMin:       0,
			DisallowTestWeakening: true,
			CodeQuality:           RepoCodeQualityConfig{Provider: "github"},
		},
		Review: ReviewConfig{
			Enabled:          true,
			SendBack:         SendBackConfig{Level: "high"},
			MaxRounds:        3,
			SkipLLMOnLowRisk: false,
			ExternalPRs: ExternalPRsConfig{
				Enabled:           true,
				TrustPolicy:       "collaborators_only",
				OptInLabel:        "factory:review",
				RunTier0Tests:     false,
				MaxReviewsPerHour: 10,
				MaxCostUSDPerDay:  10.00,
			},
		},
		Intake: IntakeConfig{
			Dependabot: DependabotIntakeConfig{
				Enabled:             false,
				MinSeverity:         "high",
				Grouping:            "manifest",
				DebounceWindow:      Duration(15 * time.Minute),
				AutoDispatch:        false,
				DependencyOnlyGuard: true,
			},
		},
		CoAuthor: CoAuthorConfig{
			Enabled: true,
			Format:  "noreply",
		},
		Skills: SkillsConfig{
			Calibrate: SkillsCalibrateConfig{
				ExtractorModel: "frontier",
			},
		},
	}
}
