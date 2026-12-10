package secretclassifier

import (
	"strings"
	"testing"
)

func syn(parts ...string) string {
	return strings.Join(parts, "")
}

func TestClassifierNamedRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		wantRule string
		wantSub  string
	}{
		{
			name:     "github_pat",
			input:    syn("token=", "ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"),
			wantRule: "github_pat",
			wantSub:  "token=[REDACTED:github_pat]",
		},
		{
			name:     "github_fine_grained_pat",
			input:    syn("token=", "github_pat_", "11ABCDEFG0123456789_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"),
			wantRule: "github_fine_grained_pat",
			wantSub:  "token=[REDACTED:github_fine_grained_pat]",
		},
		{
			name:     "github_oauth",
			input:    syn("oauth=", "gho_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"),
			wantRule: "github_oauth",
			wantSub:  "oauth=[REDACTED:github_oauth]",
		},
		{
			name:     "github_app_token",
			input:    syn("app=", "ghs_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"),
			wantRule: "github_app_token",
			wantSub:  "app=[REDACTED:github_app_token]",
		},
		{
			name:     "anthropic_api_key",
			input:    syn("ANTHROPIC_API_KEY=", "sk-ant-api03-", "abcdefghijklmnopqrstuvwxyz0123456789"),
			wantRule: "anthropic_api_key",
			wantSub:  "ANTHROPIC_API_KEY=[REDACTED:anthropic_api_key]",
		},
		{
			name:     "openai_api_key",
			input:    syn("OPENAI_API_KEY=", "sk-proj-", "abcdefghijklmnopqrstuvwxyz0123456789"),
			wantRule: "openai_api_key",
			wantSub:  "OPENAI_API_KEY=[REDACTED:openai_api_key]",
		},
		{
			name:     "google_api_key",
			input:    syn("key=", "AIza", "SyABCDEFGHIJKLMNOPQRSTUVWXYZ0123456"),
			wantRule: "google_api_key",
			wantSub:  "key=[REDACTED:google_api_key]",
		},
		{
			name:     "aws_access_key_id",
			input:    syn("AWS_ACCESS_KEY_ID=", "AKIA", "IOSFODNN7SYNTH99"),
			wantRule: "aws_access_key_id",
			wantSub:  "AWS_ACCESS_KEY_ID=[REDACTED:aws_access_key_id]",
		},
		{
			name:     "aws_secret_access_key",
			input:    syn("aws_secret_access_key=", "wJalrXUtnFEMI/K7MDENG/", "bPxRfiCY9kM4pQ7vZ2"),
			wantRule: "aws_secret_access_key",
			wantSub:  "aws_secret_access_key=[REDACTED:aws_secret_access_key]",
		},
		{
			name:     "private_key_pem",
			input:    syn("-----BEGIN RSA ", "PRIVATE KEY-----\nMIIEowIBAAKCAQEAtest\n-----END RSA ", "PRIVATE KEY-----"),
			wantRule: "private_key_pem",
			wantSub:  "[REDACTED:private_key_pem]",
		},
		{
			name:     "jwt",
			input:    syn("id=", "eyJhbGciOiJIUzI1NiJ9.", "eyJzdWIiOiIxMjM0NTY3ODkwIn0.", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"),
			wantRule: "jwt",
			wantSub:  "id=[REDACTED:jwt]",
		},
		{
			name:     "postgres_dsn_password",
			input:    syn("dsn=postgres://", "factory_role:", "s3cr3tP4ssw0rd99", "@db.internal:5432/factory"),
			wantRule: "postgres_dsn_password",
			wantSub:  "dsn=postgres://factory_role:[REDACTED:postgres_dsn_password]@db.internal:5432/factory",
		},
		{
			name:     "generic_bearer_token",
			input:    syn("Authorization: Bearer ", "tok_live_9f8e7d6c5b4a", "3210fedcba"),
			wantRule: "generic_bearer_token",
			wantSub:  "Authorization: Bearer [REDACTED:generic_bearer_token]",
		},
		{
			name:     "high_entropy_secret",
			input:    syn("webhook_secret=", "q9X7mK2pL8vR4zT1", "wN6yB3cF5jH0dG8s"),
			wantRule: "high_entropy_secret",
			wantSub:  "webhook_secret=[REDACTED:high_entropy_secret]",
		},
	}

	c := New()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			findings := c.Scan(tc.input)
			if len(findings) != 1 {
				t.Fatalf("Scan(%q) got %d findings, want 1: %+v", tc.name, len(findings), findings)
			}
			if findings[0].Rule != tc.wantRule {
				t.Fatalf("Rule = %q, want %q", findings[0].Rule, tc.wantRule)
			}
			got := c.Redact(tc.input)
			if got != tc.wantSub {
				t.Fatalf("Redact() = %q, want %q", got, tc.wantSub)
			}
		})
	}
}

func TestRegisterLiteralAndRedactBytes(t *testing.T) {
	t.Parallel()

	c := New()
	c.RegisterLiteral("opencode_pw", "ephemeral-pw-99887766")
	c.RegisterLiteral("empty_ignored", "")

	if c.MaxLiteralLen() != len("ephemeral-pw-99887766") {
		t.Fatalf("MaxLiteralLen() = %d, want %d", c.MaxLiteralLen(), len("ephemeral-pw-99887766"))
	}

	in := []byte("OPENCODE_SERVER_PASSWORD=ephemeral-pw-99887766\n")
	out := string(c.RedactBytes(in))
	want := "OPENCODE_SERVER_PASSWORD=[REDACTED:registered_literal]\n"
	if out != want {
		t.Fatalf("RedactBytes() = %q, want %q", out, want)
	}
}

func TestAllowlists(t *testing.T) {
	t.Parallel()

	allowlisted := []string{
		"github.com/pkg/errors v0.9.1 h1:FEBLx1zS214owpjy7qsBeixbURkuhQAwrK5UwLGTwt4=",
		"commit 0123456789abcdef0123456789abcdef01234567",
		"image: ghcr.io/org/sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		`"integrity": "sha512-9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08=="`,
		"dsn=postgres://user:${DB_PASSWORD}@localhost:5432/app",
		"dsn=postgres://migrator_role:migrator_local_dev@127.0.0.1:5432/factory",
		"token=replace-me-github-token",
		"api_key=your_api_key_placeholder_here",
	}

	c := New()
	for _, line := range allowlisted {
		if findings := c.Scan(line); len(findings) != 0 {
			t.Errorf("expected 0 findings for allowlisted line %q, got %+v", line, findings)
		}
	}
}

func TestScanFileAndScanDiff(t *testing.T) {
	t.Parallel()

	c := New()
	if got := c.ScanFile("go.sum", []byte("mod v1.0.0 h1:FEBLx1zS214owpjy7qsBeixbURkuhQAwrK5UwLGTwt4=\n")); len(got) != 0 {
		t.Fatalf("ScanFile(go.sum) got %d findings, want 0", len(got))
	}

	diff := strings.Join([]string{
		"commit 0123456789abcdef0123456789abcdef01234567",
		"diff --git a/cfg.go b/cfg.go",
		"index 1111111..2222222 100644",
		"--- a/cfg.go",
		"+++ b/cfg.go",
		"@@ -1,2 +1,2 @@",
		syn("-const old = \"", "ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\""),
		syn("+const key = \"", "ghp_", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\""),
	}, "\n")

	findings := c.ScanDiff(diff)
	if len(findings) != 1 {
		t.Fatalf("ScanDiff() got %d findings, want 1: %+v", len(findings), findings)
	}
	if findings[0].Rule != "github_pat" || findings[0].Line != 8 {
		t.Fatalf("unexpected finding: %+v", findings[0])
	}
}
