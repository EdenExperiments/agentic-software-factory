package secretclassifier

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type canaryCase struct {
	name      string
	payload   string
	secret    string
	fragments []string
	wantRule  string
}

func buildCanaryCases(c *Classifier) []canaryCase {
	ghPatCore := strings.Repeat("K7mN", 9)
	ghPat := syn("ghp_", ghPatCore)

	ghFGCore := strings.Repeat("9aZb", 8)
	ghFG := syn("github_pat_", "11CANARY_", ghFGCore)

	anthropicCore := strings.Repeat("cD4e", 12)
	anthropicKey := syn("sk-ant-api03-", anthropicCore)

	openAICore := strings.Repeat("pQ8r", 10)
	openAIKey := syn("sk-proj-", openAICore)

	pemBodyLine := strings.Repeat("MIIEvAIBAD", 4) + "\n"
	pemBody := strings.Repeat(pemBodyLine, 8)
	pemBlock := syn("-----BEGIN ", "PRIVATE KEY-----\n", pemBody, "-----END ", "PRIVATE KEY-----")

	pgPass := syn("PgC4n", strings.Repeat("W9x2", 4))
	pgDSN := syn("dsn=postgres://", "factory_role:", pgPass, "@db.internal:5432/factory?sslmode=require")

	gitURLTokCore := strings.Repeat("R5tY", 9)
	gitURLTok := syn("ghs_", gitURLTokCore)
	gitRemoteURL := syn("remote=https://x-access-token:", gitURLTok, "@github.com/org/repo.git")

	ephemCore := strings.Repeat("E7v3", 16)
	ephemLit := syn("ephem_", ephemCore)
	c.RegisterLiteral("canary_run_cred", ephemLit)

	bearerTok := syn("brk_", strings.Repeat("L2m9", 7))
	highEntVal := syn("q9X7mK2p", "L8vR4zT1", "wN6yB3cF")

	return []canaryCase{
		{
			name:      "github_pat",
			payload:   "git_auth=" + ghPat + " done",
			secret:    ghPat,
			fragments: []string{ghPat, "K7mNK7mN", ghPatCore[:12], ghPatCore[len(ghPatCore)-12:]},
			wantRule:  "github_pat",
		},
		{
			name:      "github_fine_grained_pat",
			payload:   "gh_fg=" + ghFG + " done",
			secret:    ghFG,
			fragments: []string{ghFG, "11CANARY_", "9aZb9aZb"},
			wantRule:  "github_fine_grained_pat",
		},
		{
			name:      "anthropic_api_key",
			payload:   "anthropic=" + anthropicKey + " done",
			secret:    anthropicKey,
			fragments: []string{anthropicKey, "cD4ecD4e", anthropicCore[:16], anthropicCore[len(anthropicCore)-16:]},
			wantRule:  "anthropic_api_key",
		},
		{
			name:      "openai_api_key",
			payload:   "openai=" + openAIKey + " done",
			secret:    openAIKey,
			fragments: []string{openAIKey, "pQ8rpQ8r", openAICore[:16], openAICore[len(openAICore)-16:]},
			wantRule:  "openai_api_key",
		},
		{
			name:      "private_key_pem",
			payload:   "cert_dump:\n" + pemBlock + "\ndone",
			secret:    pemBlock,
			fragments: []string{pemBlock, "MIIEvAIBAD", "PRIVATE KEY-----"},
			wantRule:  "private_key_pem",
		},
		{
			name:      "postgres_url_credentials",
			payload:   pgDSN,
			secret:    pgPass,
			fragments: []string{pgPass, "PgC4n", "W9x2W9x2"},
			wantRule:  "postgres_dsn_password",
		},
		{
			name:      "https_git_url_credentials",
			payload:   gitRemoteURL,
			secret:    gitURLTok,
			fragments: []string{gitURLTok, "R5tYR5tY", gitURLTokCore[:12]},
			wantRule:  "github_app_token",
		},
		{
			name:      "bearer_header_group1",
			payload:   syn("Authorization: ", "Bearer ", bearerTok, " ok"),
			secret:    bearerTok,
			fragments: []string{bearerTok, "L2m9L2m9"},
			wantRule:  "generic_bearer_token",
		},
		{
			name:      "high_entropy_group1",
			payload:   syn("webhook_", "secret=", highEntVal, " ok"),
			secret:    highEntVal,
			fragments: []string{highEntVal, "L8vR4zT1"},
			wantRule:  "high_entropy_secret",
		},
		{
			name:      "registered_ephemeral_literal",
			payload:   "proxy_auth=" + ephemLit + " done",
			secret:    ephemLit,
			fragments: []string{ephemLit, "E7v3E7v3"},
			wantRule:  "registered_literal",
		},
	}
}

func benignCanaryHashes() []string {
	return []string{
		"a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
		"commit 9f8e7d6c5b4a3210fedcba9876543210abcdef12",
		"github.com/pkg/errors v0.9.1 h1:FEBLx1zS214owpjy7qsBeixbURkuhQAwrK5UwLGTwt4=",
		"ghcr.io/org/sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
}

func writeChunked(t *testing.T, c *Classifier, input string, chunkSize int) string {
	t.Helper()
	var dst bytes.Buffer
	w := NewRedactingWriter(&dst, c)
	raw := []byte(input)
	for off := 0; off < len(raw); off += chunkSize {
		end := min(off+chunkSize, len(raw))
		if _, err := w.Write(raw[off:end]); err != nil {
			t.Fatalf("Write(chunk=%d, off=%d): %v", chunkSize, off, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close(chunk=%d): %v", chunkSize, err)
	}
	return dst.String()
}

func assertCanaryRedacted(t *testing.T, label, got string, tc canaryCase, benign []string) {
	t.Helper()
	wantMarker := "[REDACTED:" + tc.wantRule + "]"
	if !strings.Contains(got, wantMarker) {
		t.Fatalf("%s: missing expected marker %q", label, wantMarker)
	}
	for _, frag := range tc.fragments {
		if strings.Contains(got, frag) {
			t.Fatalf("%s: canary bytes survived in output (rule=%s)", label, tc.wantRule)
		}
	}
	for _, h := range benign {
		if !strings.Contains(got, h) {
			t.Fatalf("%s: benign hash %q was unexpectedly modified or dropped", label, h)
		}
	}
}

func TestCanaryClassifierRedactAndBenignHashes(t *testing.T) {
	t.Parallel()

	c := New()
	cases := buildCanaryCases(c)
	benign := benignCanaryHashes()
	benignBlock := strings.Join(benign, "\n")

	if findings := c.Scan(benignBlock); len(findings) != 0 {
		t.Fatalf("benign hash corpus produced unexpected findings: %+v", findings)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := benignBlock + "\n" + tc.payload + "\n" + benignBlock

			redactedStr := c.Redact(input)
			assertCanaryRedacted(t, "Classifier.Redact", redactedStr, tc, benign)

			redactedBytes := string(c.RedactBytes([]byte(input)))
			assertCanaryRedacted(t, "Classifier.RedactBytes", redactedBytes, tc, benign)
		})
	}
}

func TestCanaryRedactingWriterChunkBoundaries(t *testing.T) {
	t.Parallel()

	c := New()
	cases := buildCanaryCases(c)
	benign := benignCanaryHashes()
	benignBlock := strings.Join(benign, "\n")
	// Pad beyond MinOverlapBytes so drainSafe flushes sliding windows during writes.
	pad := strings.Repeat("pad_012345 ", 26)
	chunkSizes := []int{1, 7, 19}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := pad + "\n" + tc.payload + "\n" + benignBlock + "\n" + pad
			for _, sz := range chunkSizes {
				got := writeChunked(t, c, stream, sz)
				assertCanaryRedacted(t, "RedactingWriter", got, tc, benign)
			}
		})
	}
}

func TestCanaryCombinedInterleavedStreamAcrossChunkSizes(t *testing.T) {
	t.Parallel()

	c := New()
	cases := buildCanaryCases(c)
	benign := benignCanaryHashes()

	var b strings.Builder
	b.WriteString(strings.Repeat("pad_012345 ", 26))
	b.WriteString("\n")
	for i, tc := range cases {
		b.WriteString(benign[i%len(benign)])
		b.WriteString("\n")
		b.WriteString(tc.payload)
		b.WriteString("\n")
	}
	b.WriteString(strings.Repeat("pad_012345 ", 26))
	b.WriteString("\n")
	combined := b.String()

	for _, sz := range []int{1, 7, 19} {
		got := writeChunked(t, c, combined, sz)
		for _, tc := range cases {
			assertCanaryRedacted(t, "combined_stream", got, tc, benign)
		}
	}
}

func TestCanaryRedactingWriterNestedPrefixSecretOverlap(t *testing.T) {
	t.Parallel()

	c := New()
	awsID := syn("AKIA", strings.Repeat("Z7Q9", 4))
	pgPass := syn("NestP4s", strings.Repeat("V3x8", 4))
	nestedDSN := syn("postgres://", awsID, ":", pgPass, "@db.internal:5432/factory")

	// Prefix padding crosses MinOverlapBytes so safeLimit steps through every byte
	// of "postgres://", the embedded AWS key, and the DSN password.
	pad := strings.Repeat("pad_012345 ", 26)
	stream := pad + "\n" + nestedDSN + "\n" + pad

	for _, sz := range []int{1, 7, 19} {
		got := writeChunked(t, c, stream, sz)
		for _, leaked := range []string{awsID, "Z7Q9Z7Q9", pgPass, "NestP4s", "V3x8V3x8"} {
			if strings.Contains(got, leaked) {
				t.Fatalf("chunk=%d leaked secret bytes from nested prefix DSN", sz)
			}
		}
		if !strings.Contains(got, "[REDACTED:aws_access_key_id]") {
			t.Fatalf("chunk=%d missing [REDACTED:aws_access_key_id] marker", sz)
		}
		if !strings.Contains(got, "[REDACTED:postgres_dsn_password]") {
			t.Fatalf("chunk=%d missing [REDACTED:postgres_dsn_password] marker", sz)
		}
	}
}

type failingWriter struct {
	failAfterWrites int
	writes          int
	zeroWrite       bool
	shortByOne      bool
	buf             bytes.Buffer
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.zeroWrite {
		return 0, nil
	}
	if f.failAfterWrites > 0 && f.writes >= f.failAfterWrites {
		return 0, errors.New("injected write error")
	}
	if f.shortByOne && len(p) > 1 {
		f.buf.Write(p[:1])
		return 1, nil
	}
	return f.buf.Write(p)
}

func TestCanaryRedactingWriterErrorPropagationAndShortWrites(t *testing.T) {
	t.Parallel()

	c := New()
	ghPat := syn("ghp_", strings.Repeat("T5v9", 9))
	// Secret at offset 0 (cursor == f.Start) and secret after prefix (f.Start > cursor).
	payload := ghPat + " middle " + ghPat + " " + strings.Repeat("x", MinOverlapBytes+32)

	// Short-write loop (1 byte per dst.Write) must produce complete redacted output.
	shortDst := &failingWriter{shortByOne: true}
	wShort := NewRedactingWriter(shortDst, c)
	if _, err := wShort.Write([]byte(payload)); err != nil {
		t.Fatalf("Write(shortDst): %v", err)
	}
	if err := wShort.Close(); err != nil {
		t.Fatalf("Close(shortDst): %v", err)
	}
	if strings.Contains(shortDst.buf.String(), ghPat) || strings.Count(shortDst.buf.String(), "[REDACTED:github_pat]") != 2 {
		t.Fatalf("unexpected short-write output: %q", shortDst.buf.String())
	}

	// Zero-byte write must return io.ErrShortWrite.
	wZero := NewRedactingWriter(&failingWriter{zeroWrite: true}, c)
	if _, err := wZero.Write([]byte(payload)); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("expected io.ErrShortWrite on zero-byte dst write, got %v", err)
	}

	// Inject errors at write #1 (first marker), #2 (middle prefix), #3 (second marker), #4 (trailing safeLimit).
	for failAt := 1; failAt <= 4; failAt++ {
		wErr := NewRedactingWriter(&failingWriter{failAfterWrites: failAt}, c)
		if _, err := wErr.Write([]byte(payload)); err == nil {
			t.Fatalf("expected Write error when dst fails at write #%d", failAt)
		}
	}
}
