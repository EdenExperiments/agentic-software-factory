package secretclassifier

import "testing"

type corpusSample struct {
	name     string
	input    string
	positive bool
	wantRule string
}

func TestPrecisionRecallCorpus(t *testing.T) {
	t.Parallel()

	c := New()
	c.RegisterLiteral("ephemeral_proxy_tok", "fp_run_9f8e7d6c5b4a3210")

	samples := []corpusSample{
		// Positives (all 15 rules)
		{name: "pos_github_pat", input: "GH_TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", positive: true, wantRule: "github_pat"},
		{name: "pos_github_fg_pat", input: "PAT=github_pat_11ABCDEFG0123456789_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", positive: true, wantRule: "github_fine_grained_pat"},
		{name: "pos_github_oauth", input: "OAUTH=gho_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", positive: true, wantRule: "github_oauth"},
		{name: "pos_github_app", input: "APP=ghs_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", positive: true, wantRule: "github_app_token"},
		{name: "pos_anthropic", input: "ANTHROPIC_API_KEY=sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789", positive: true, wantRule: "anthropic_api_key"},
		{name: "pos_openai", input: "OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz0123456789", positive: true, wantRule: "openai_api_key"},
		{name: "pos_google", input: "GEMINI_API_KEY=AIzaSyABCDEFGHIJKLMNOPQRSTUVWXYZ0123456", positive: true, wantRule: "google_api_key"},
		{name: "pos_aws_id", input: "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", positive: true, wantRule: "aws_access_key_id"},
		{name: "pos_aws_secret", input: "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", positive: true, wantRule: "aws_secret_access_key"},
		{name: "pos_pem", input: "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIPtest\n-----END EC PRIVATE KEY-----", positive: true, wantRule: "private_key_pem"},
		{name: "pos_jwt", input: "token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZG1pbiJ9.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c", positive: true, wantRule: "jwt"},
		{name: "pos_pg_dsn", input: "DATABASE_URL=postgresql://migrator_role:Sup3rS3cretDBPass!@127.0.0.1:5432/factory", positive: true, wantRule: "postgres_dsn_password"},
		{name: "pos_bearer", input: "Authorization: Bearer mySecretTokenValue_1234567890", positive: true, wantRule: "generic_bearer_token"},
		{name: "pos_entropy", input: "signing_secret=Kx9mP2vR7zT4wN8yB3cF6jH1dG5sQ0aL", positive: true, wantRule: "high_entropy_secret"},
		{name: "pos_literal", input: "header=fp_run_9f8e7d6c5b4a3210", positive: true, wantRule: "registered_literal"},

		// Negatives (lockfiles, SHAs, digests, headers, example configs, code)
		{name: "neg_go_sum_1", input: "github.com/jackc/pgx/v5 v5.7.1 h1:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG="},
		{name: "neg_go_sum_2", input: "golang.org/x/crypto v0.31.0/go.mod h1:0123456789abcdefghijklmnopqrstuvwxyzABCDEFG="},
		{name: "neg_git_sha", input: "base_sha: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"},
		{name: "neg_commit_hdr", input: "commit 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"},
		{name: "neg_docker_digest", input: "image: golang:1.27@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{name: "neg_npm_lock", input: `"integrity": "sha512-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ=="`},
		{name: "neg_pnpm_lock", input: `resolution: {integrity: sha512-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ==}`},
		{name: "neg_yarn_lock", input: `integrity sha512-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ==`},
		{name: "neg_cargo_lock", input: `checksum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`},
		{name: "neg_poetry_lock", input: `{file = "pkg-1.0.tar.gz", hash = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`},
		{name: "neg_uv_lock", input: `sdist = { url = "https://files.pythonhosted.org/pkg.tar.gz", hash = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" }`},
		{name: "neg_example_env", input: "ANTHROPIC_API_KEY=${ANTHROPIC_API_KEY}\nDATABASE_URL=postgres://user:changeme@localhost:5432/db"},
		{name: "neg_example_yaml", input: "token: your_github_token_here\nwebhook_secret: example_webhook_secret_value"},
		{name: "neg_go_code", input: `func New() *Classifier { return &Classifier{rules: buildDefaultRules()} }`},
	}

	tp, fp, fn := 0, 0, 0
	for _, s := range samples {
		findings := c.Scan(s.input)
		if s.positive {
			if len(findings) == 0 {
				fn++
				t.Errorf("false negative on %s", s.name)
				continue
			}
			tp++
			if s.wantRule != "" && findings[0].Rule != s.wantRule {
				t.Errorf("%s: got rule %q, want %q", s.name, findings[0].Rule, s.wantRule)
			}
		} else if len(findings) > 0 {
			fp++
			t.Errorf("false positive on %s: %+v", s.name, findings)
		}
	}

	recall := float64(tp) / float64(tp+fn)
	precision := float64(tp) / float64(tp+fp)
	if recall < 1.0 {
		t.Fatalf("recall = %.4f, want 1.0000 (tp=%d fn=%d)", recall, tp, fn)
	}
	if precision < 0.98 {
		t.Fatalf("precision = %.4f, want >= 0.9800 (tp=%d fp=%d)", precision, tp, fp)
	}
}
