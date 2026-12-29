package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
)

func TestReviewctlVerify_SignedAndFailClosedMatrix(t *testing.T) {
	t.Parallel()
	dir, clk := t.TempDir(), core.FixedClock{Time: time.Date(2026, 12, 28, 22, 30, 0, 0, time.UTC)}
	mkKey := func(b byte) (ed25519.PublicKey, ed25519.PrivateKey) {
		s := make([]byte, ed25519.SeedSize)
		for i := range s {
			s[i] = b + byte(i)
		}
		k := ed25519.NewKeyFromSeed(s)
		return k.Public().(ed25519.PublicKey), k
	}
	pub1, priv1 := mkKey(11)
	pub2, _ := mkKey(22)
	kid1, _ := evidence.JWKThumbprint(pub1)
	writeF := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, b, 0o600)
		return p
	}
	pub1JWK, _ := evidence.MarshalPublicJWK(pub1)
	pub2JWK, _ := evidence.MarshalPublicJWK(pub2)
	pub1Path, pub2Path := writeF("pub1.jwk.json", pub1JWK), writeF("pub2.jwk.json", pub2JWK)
	pred := evidence.ReceiptPredicate{
		RunID: "org-app-i9-e0-r1-writer-a1", TaskID: "task-9", Repo: "org/app", Lane: "writer",
		BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("2", 40), BundleDigest: evidence.ComputeSHA256Hex([]byte("bundle")),
		SkillDigests: []evidence.SkillDigest{{Path: "skills/go-tier-purity-and-testing", SHA256: evidence.ComputeSHA256Hex([]byte("skill"))}},
		Tier0Gate:    evidence.GateSummary{Verdict: "passed", Passed: true},
		EventsSHA256: evidence.ComputeEventsSHA256([]evidence.EventStep{{Step: "tier0_gate", Status: "passed"}}),
	}
	_, signedRaw, err := evidence.SignReceipt(pred, priv1, clk)
	if err != nil {
		t.Fatalf("SignReceipt: %v", err)
	}
	_, unsignedRaw, err := evidence.BuildUnsignedLocalReceipt(pred, clk)
	if err != nil {
		t.Fatalf("BuildUnsignedLocalReceipt: %v", err)
	}
	var strippedEnv evidence.Envelope
	_ = json.Unmarshal(signedRaw, &strippedEnv)
	strippedEnv.Signatures = []evidence.Signature{}
	strippedRaw, _ := json.Marshal(strippedEnv)
	signedPath, unsignedPath := writeF("signed.dsse.json", signedRaw), writeF("unsigned.dsse.json", unsignedRaw)
	unknownPath, strippedPath := writeF("unknown.dsse.json", []byte(strings.TrimSuffix(string(signedRaw), "}")+`,"bogus":1}`)), writeF("stripped.dsse.json", strippedRaw)

	for _, tc := range []struct {
		name, wantOut, wantErr string
		args                   []string
		wantCode               int
	}{
		{"signed_text_ok", "VERIFIED (signed)", "", []string{"verify", "--receipt", signedPath, "--pub-key", pub2Path, "--pub-key", pub1Path, "--expect-repo", "org/app", "--expect-head-sha", strings.Repeat("2", 40), "--expect-kid", kid1}, 0},
		{"signed_json_ok", `"verified": true`, "", []string{"verify", "--receipt", signedPath, "--pub-key", pub1Path, "--format", "json"}, 0},
		{"wrong_pub_key", "", "no signature keyid matched", []string{"verify", "--receipt", signedPath, "--pub-key", pub2Path}, 1},
		{"unknown_field", "", "unknown field", []string{"verify", "--receipt", unknownPath, "--pub-key", pub1Path}, 1},
		{"unsigned_rejected_default", "", "unsigned_local dev receipt rejected", []string{"verify", "--receipt", unsignedPath, "--pub-key", pub1Path}, 1},
		{"unsigned_allow_flag", "VERIFIED (unsigned_local)", "", []string{"verify", "--receipt", unsignedPath, "--allow-unsigned"}, 0},
		{"unsigned_local_alias", "VERIFIED (unsigned_local)", "", []string{"verify", "--receipt", unsignedPath, "--local"}, 0},
		{"stripped_sig_rejected", "", "carries no signatures", []string{"verify", "--receipt", strippedPath, "--allow-unsigned"}, 1},
		{"expect_repo_mismatch", "", "repo mismatch", []string{"verify", "--receipt", signedPath, "--pub-key", pub1Path, "--expect-repo", "other/repo"}, 1},
		{"expect_sha_mismatch", "", "head_sha mismatch", []string{"verify", "--receipt", signedPath, "--pub-key", pub1Path, "--expect-head-sha", strings.Repeat("3", 40)}, 1},
		{"expect_kid_mismatch", "", "kid mismatch", []string{"verify", "--receipt", signedPath, "--pub-key", pub1Path, "--expect-kid", "wrong"}, 1},
		{"missing_receipt_flag", "", "--receipt is required", []string{"verify", "--pub-key", pub1Path}, 2},
		{"invalid_format_flag", "", "unsupported --format", []string{"verify", "--receipt", signedPath, "--format", "yaml"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			if code := runCLI(tc.args, &outBuf, &errBuf); code != tc.wantCode || (tc.wantOut != "" && !strings.Contains(outBuf.String(), tc.wantOut)) || (tc.wantErr != "" && !strings.Contains(errBuf.String(), tc.wantErr)) {
				t.Fatalf("code=%d want=%d out=%s err=%s", code, tc.wantCode, outBuf.String(), errBuf.String())
			}
		})
	}
}
