package evidence_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
)

func testClock() core.Clock {
	return core.FixedClock{Time: time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)}
}

func deterministicKey(seedByte byte) (ed25519.PublicKey, ed25519.PrivateKey) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = seedByte + byte(i)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return priv.Public().(ed25519.PublicKey), priv
}

func samplePredicate() evidence.ReceiptPredicate {
	skillSum, _ := evidence.ComputeSkillDirDigest(map[string][]byte{"SKILL.md": []byte("# test\n")})
	return evidence.ReceiptPredicate{
		RunID: "org-app-i42-e0-r1-writer-a1", TaskID: "task-42", Repo: "org/app", Lane: "writer",
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), BundleDigest: evidence.ComputeSHA256Hex([]byte("bundle")),
		SkillDigests:        []evidence.SkillDigest{{Path: "skills/z-skill", SHA256: skillSum}, {Path: "skills/a-skill", SHA256: skillSum}},
		Tier0Gate:           evidence.GateSummary{Verdict: "passed", Passed: true, Steps: []evidence.GateStepSummary{{Step: 1, Name: "diff_policy", Status: "passed"}}, RedToGreenVerified: true, MutationEfficacy: 96.5},
		VerificationVerdict: "VERIFIED", ReviewVerdictDigest: evidence.ComputeSHA256Hex([]byte(`{"decision":"approve"}`)),
		EventsSHA256: evidence.ComputeEventsSHA256([]evidence.EventStep{{Step: "prepare_workspace", Status: "completed", Digest: "abc"}, {Step: "collect_bundle", Status: "completed", Digest: "def"}}),
	}
}

func TestPAE_And_RFC7638JWKKeys(t *testing.T) {
	t.Parallel()
	if got := string(evidence.PAE("http://example.com/HelloWorld", []byte("hello world"))); got != "DSSEv1 29 http://example.com/HelloWorld 11 hello world" {
		t.Fatalf("PAE mismatch: %q", got)
	}
	vecPub, _ := base64.RawURLEncoding.DecodeString("11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo")
	gotKID, err := evidence.JWKThumbprint(ed25519.PublicKey(vecPub))
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}`))
	if err != nil || gotKID != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("RFC7638 thumbprint mismatch: got=%q err=%v", gotKID, err)
	}
	_, err = evidence.JWKThumbprint(ed25519.PublicKey("short"))
	mustErrIs(t, err, evidence.ErrInvalidKey)
	_, err = evidence.MarshalPrivateJWK(ed25519.PrivateKey("short"))
	mustErrIs(t, err, evidence.ErrInvalidKey)
	pub1, priv1 := deterministicKey(1)
	pub2, _ := deterministicKey(2)
	pub1JWK, _ := evidence.MarshalPublicJWK(pub1)
	pub2JWK, _ := evidence.MarshalPublicJWK(pub2)
	priv1JWK, _ := evidence.MarshalPrivateJWK(priv1)
	pubs, err := evidence.ParsePublicKeys(pub1JWK)
	if err != nil || len(pubs) != 1 || subtle.ConstantTimeCompare(pubs[0].Key, pub1) != 1 {
		t.Fatalf("ParsePublicKeys: %+v err=%v", pubs, err)
	}
	_, err = evidence.ParsePublicKeys(priv1JWK)
	mustErrIs(t, err, evidence.ErrInvalidKey)
	pPriv, pKID, err := evidence.ParsePrivateKey(priv1JWK)
	if err != nil || pKID != pubs[0].KeyID || subtle.ConstantTimeCompare(pPriv, priv1) != 1 {
		t.Fatalf("ParsePrivateKey: kid=%q err=%v", pKID, err)
	}
	var j1, j2 evidence.PublicJWK
	_ = json.Unmarshal(pub1JWK, &j1)
	_ = json.Unmarshal(pub2JWK, &j2)
	setRaw, _ := json.Marshal(map[string]any{"keys": []evidence.PublicJWK{j1, j2}})
	if ks, err := evidence.ParsePublicKeys(setRaw); err != nil || len(ks) != 2 {
		t.Fatalf("ParsePublicKeys set: len=%d err=%v", len(ks), err)
	}
	dupSet, _ := json.Marshal(map[string]any{"keys": []evidence.PublicJWK{j1, j1}})
	for _, bad := range [][]byte{
		[]byte(" "), []byte("{"), append(pub1JWK, []byte(" {}")...),
		[]byte(`{"kty":"OKP","crv":"Ed25519","x":"` + j1.X + `","extra":1}`), []byte(`{"kty":"EC","crv":"Ed25519","x":"` + j1.X + `"}`),
		[]byte(`{"kty":"OKP","crv":"Ed25519","x":"` + j1.X + `","use":"enc"}`), []byte(`{"kty":"OKP","crv":"Ed25519","x":"` + j1.X + `","alg":"RS256"}`),
		[]byte(`{"kty":"OKP","crv":"Ed25519","x":""}`), []byte(`{"kty":"OKP","crv":"Ed25519","x":"!!!"}`),
		[]byte(`{"kty":"OKP","crv":"Ed25519","x":"AAAA"}`), []byte(`{"kty":"OKP","crv":"Ed25519","x":"` + j1.X + `","kid":"wrong"}`),
		[]byte(`{"keys":[]}`), dupSet, []byte(`{"keys":[],"extra":1}`),
	} {
		if ks, err := evidence.ParsePublicKeys(bad); ks != nil || !errors.Is(err, evidence.ErrInvalidKey) {
			t.Fatalf("ParsePublicKeys: ks=%v err=%v", ks, err)
		}
	}
	seedB64 := base64.RawURLEncoding.EncodeToString(priv1.Seed())
	for _, bad := range [][]byte{
		nil, []byte("{"),
		[]byte(`{"kty":"OKP","crv":"Ed25519","d":"` + seedB64 + `","x":"` + j2.X + `"}`),
		[]byte(`{"kty":"OKP","crv":"Ed25519","d":"` + seedB64 + `","x":"` + j1.X + `","kid":"wrong"}`),
		[]byte(`{"kty":"OKP","crv":"Ed25519","d":"","x":"` + j1.X + `"}`),
	} {
		_, _, err := evidence.ParsePrivateKey(bad)
		mustErrIs(t, err, evidence.ErrInvalidKey)
	}
}

func mustErrIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got err=%v want %v", err, want)
	}
}

func TestSignVerify_TamperStrictAndUnsignedLocal(t *testing.T) {
	t.Parallel()
	pub1, priv1 := deterministicKey(3)
	pub2, _ := deterministicKey(4)
	kid1, _ := evidence.JWKThumbprint(pub1)
	kid2, _ := evidence.JWKThumbprint(pub2)
	env, raw, err := evidence.SignReceipt(samplePredicate(), priv1, testClock())
	if err != nil {
		t.Fatalf("SignReceipt: %v", err)
	}
	res, err := evidence.VerifyReceipt(raw, evidence.VerifyOptions{
		PublicKeys:      []evidence.PublicKey{{KeyID: kid2, Key: pub2}, {KeyID: kid1, Key: pub1}},
		BlockedPrefixes: []string{".", "..", "./", "in-toto.io"},
	})
	if err != nil || res.KeyID != kid1 || res.UnsignedLocal || res.Statement.Predicate.SkillDigests[0].Path != "skills/a-skill" {
		t.Fatalf("VerifyReceipt: %+v err=%v", res, err)
	}
	makeEnv := func(pt, pl string, sigs []evidence.Signature) []byte {
		b, _ := json.Marshal(evidence.Envelope{PayloadType: pt, Payload: pl, Signatures: sigs})
		return b
	}
	rawStmt, _ := base64.StdEncoding.DecodeString(env.Payload)
	unknownStmt := []byte(strings.TrimSuffix(string(rawStmt), "}") + `,"extra":1}`)
	k1 := evidence.VerifyOptions{PublicKeys: []evidence.PublicKey{{KeyID: kid1, Key: pub1}}}
	for _, tc := range []struct {
		raw  []byte
		opts evidence.VerifyOptions
		want error
	}{
		{raw, evidence.VerifyOptions{PublicKeys: []evidence.PublicKey{{KeyID: kid2, Key: pub2}}}, evidence.ErrUntrustedKeyID},
		{raw, evidence.VerifyOptions{}, evidence.ErrNoTrustedKeys},
		{makeEnv(env.PayloadType, env.Payload, []evidence.Signature{{KeyID: kid1, Sig: base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))}}), k1, evidence.ErrInvalidSignature},
		{makeEnv(env.PayloadType, env.Payload, []evidence.Signature{{KeyID: kid1, Sig: "!!!"}}), k1, evidence.ErrInvalidSignature},
		{makeEnv(env.PayloadType, env.Payload, []evidence.Signature{{KeyID: kid1, Sig: base64.StdEncoding.EncodeToString([]byte("short"))}}), k1, evidence.ErrInvalidSignature},
		{makeEnv(env.PayloadType, env.Payload, []evidence.Signature{{KeyID: "", Sig: env.Signatures[0].Sig}}), k1, evidence.ErrInvalidReceipt},
		{[]byte(strings.TrimSuffix(string(raw), "}") + `,"extra":1}`), k1, evidence.ErrInvalidReceipt},
		{makeEnv(env.PayloadType, base64.StdEncoding.EncodeToString(unknownStmt), []evidence.Signature{{KeyID: kid1, Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(priv1, evidence.PAE(env.PayloadType, unknownStmt)))}}), k1, evidence.ErrInvalidReceipt},
		{makeEnv("text/plain", env.Payload, env.Signatures), k1, evidence.ErrInvalidReceipt},
		{makeEnv(env.PayloadType, env.Payload, []evidence.Signature{}), evidence.VerifyOptions{AllowUnsignedLocal: true}, evidence.ErrMissingSignature},
		{raw, evidence.VerifyOptions{PublicKeys: []evidence.PublicKey{{KeyID: "bad", Key: pub1}}}, evidence.ErrInvalidKey},
	} {
		if got, err := evidence.VerifyReceipt(tc.raw, tc.opts); !errors.Is(err, tc.want) || got.Statement.Type != "" || got.KeyID != "" || got.ReceiptSHA256 != "" {
			t.Fatalf("VerifyReceipt: got=%+v err=%v want=%v", got, err, tc.want)
		}
	}
	inU := samplePredicate()
	inU.UnsignedLocal = true
	_, _, err = evidence.SignReceipt(inU, priv1, testClock())
	mustErrIs(t, err, evidence.ErrInvalidReceipt)
	uEnv, uRaw, err := evidence.BuildUnsignedLocalReceipt(samplePredicate(), testClock())
	if err != nil || len(uEnv.Signatures) > 0 {
		t.Fatalf("BuildUnsignedLocalReceipt: %v", err)
	}
	_, err = evidence.VerifyReceipt(uRaw, evidence.VerifyOptions{})
	mustErrIs(t, err, evidence.ErrUnsignedLocalRejected)
	if uRes, err := evidence.VerifyReceipt(uRaw, evidence.VerifyOptions{AllowUnsignedLocal: true}); err != nil || !uRes.UnsignedLocal || uRes.KeyID != "" {
		t.Fatalf("unsigned_local opt-in: %+v err=%v", uRes, err)
	}
	_, err = evidence.VerifyReceipt(makeEnv(uEnv.PayloadType, uEnv.Payload, env.Signatures), evidence.VerifyOptions{AllowUnsignedLocal: true})
	mustErrIs(t, err, evidence.ErrInvalidReceipt)
}

func TestLocalPathLeakBlocker_And_StatementValidation(t *testing.T) {
	t.Parallel()
	_, priv := deterministicKey(6)
	h64 := strings.Repeat("a", 64)
	for _, tc := range []struct {
		mutate   func(*evidence.ReceiptPredicate)
		prefixes []string
	}{
		{func(p *evidence.ReceiptPredicate) { p.RunID = "run-/home/alice/repo" }, nil},
		{func(p *evidence.ReceiptPredicate) { p.TaskID = "/Users/bob/work" }, nil},
		{func(p *evidence.ReceiptPredicate) { p.Lane = "path=/tmp/factory" }, nil},
		{func(p *evidence.ReceiptPredicate) { p.VerificationVerdict = "file:///etc/passwd" }, nil},
		{func(p *evidence.ReceiptPredicate) { p.TaskID = `C:\Users\dev\repo` }, nil},
		{func(p *evidence.ReceiptPredicate) { p.TaskID = `\\fileserver\share\x` }, nil},
		{func(p *evidence.ReceiptPredicate) { p.RunID = "err custom/data/r1" }, []string{"", "/", `\`, `custom\data`}},
		{func(p *evidence.ReceiptPredicate) {
			p.SkillDigests = []evidence.SkillDigest{{Path: "../etc", SHA256: h64}}
		}, nil},
	} {
		p := samplePredicate()
		tc.mutate(&p)
		_, _, err := evidence.SignReceipt(p, priv, testClock(), tc.prefixes...)
		mustErrIs(t, err, evidence.ErrLocalPathLeak)
	}
	_, err := evidence.ComputeSkillDirDigest(nil)
	mustErrIs(t, err, evidence.ErrInvalidReceipt)
	for _, badRel := range []string{"", "/abs", `a\b`, "a\x00b", "a//b", "./a", "../a"} {
		_, err := evidence.ComputeSkillDirDigest(map[string][]byte{badRel: []byte("x")})
		mustErrIs(t, err, evidence.ErrLocalPathLeak)
	}
	d1, _ := evidence.ComputeSkillDirDigest(map[string][]byte{"b.md": []byte("2"), "a.md": []byte("1")})
	d2, _ := evidence.ComputeSkillDirDigest(map[string][]byte{"a.md": []byte("1"), "b.md": []byte("2")})
	e1 := evidence.ComputeEventsSHA256([]evidence.EventStep{{Step: "a", Status: "ok"}, {Step: "b", Status: "ok"}})
	e2 := evidence.ComputeEventsSHA256([]evidence.EventStep{{Step: "b", Status: "ok"}, {Step: "a", Status: "ok"}})
	if subtle.ConstantTimeCompare([]byte(d1), []byte(d2)) != 1 || subtle.ConstantTimeCompare([]byte(e1), []byte(e2)) == 1 {
		t.Fatalf("digest determinism/order failed")
	}
	_, err = evidence.BuildStatement(samplePredicate(), nil)
	mustErrIs(t, err, evidence.ErrInvalidReceipt)
	sha64 := samplePredicate()
	sha64.BaseSHA, sha64.HeadSHA = strings.Repeat("0", 64), strings.Repeat("9", 64)
	if _, err := evidence.BuildStatement(sha64, testClock(), "", "/", `\`, `custom\data`); err != nil {
		t.Fatalf("valid 64-char SHA: %v", err)
	}
	for _, mutate := range []func(*evidence.ReceiptPredicate){
		func(p *evidence.ReceiptPredicate) { p.RunID = "" }, func(p *evidence.ReceiptPredicate) { p.Repo = "" },
		func(p *evidence.ReceiptPredicate) { p.Tier0Gate.Verdict = "" }, func(p *evidence.ReceiptPredicate) { p.Repo = "no-slash" },
		func(p *evidence.ReceiptPredicate) { p.HeadSHA = strings.Repeat("A", 40) }, func(p *evidence.ReceiptPredicate) { p.HeadSHA = strings.Repeat("g", 40) },
		func(p *evidence.ReceiptPredicate) { p.HeadSHA = "0" + strings.Repeat("/", 39) }, func(p *evidence.ReceiptPredicate) { p.HeadSHA = "0" + strings.Repeat(":", 39) },
		func(p *evidence.ReceiptPredicate) { p.ReviewVerdictDigest = "short" },
		func(p *evidence.ReceiptPredicate) {
			p.SkillDigests = []evidence.SkillDigest{{Path: "skills/a", SHA256: "bad"}}
		},
		func(p *evidence.ReceiptPredicate) {
			p.SkillDigests = []evidence.SkillDigest{{Path: "skills/a", SHA256: h64}, {Path: "skills/a", SHA256: h64}}
		},
	} {
		p := samplePredicate()
		mutate(&p)
		_, err := evidence.BuildStatement(p, testClock())
		mustErrIs(t, err, evidence.ErrInvalidReceipt)
	}
	stmt, _ := evidence.BuildStatement(samplePredicate(), testClock())
	for _, mutate := range []func(*evidence.Statement){
		func(s *evidence.Statement) { s.Type = "bad" }, func(s *evidence.Statement) { s.PredicateType = "bad" },
		func(s *evidence.Statement) { s.Predicate.CreatedAt = "bad" }, func(s *evidence.Statement) { s.Predicate.SkillDigests = nil },
		func(s *evidence.Statement) {
			s.Predicate.SkillDigests = []evidence.SkillDigest{{Path: "skills/z", SHA256: h64}, {Path: "skills/a", SHA256: h64}}
		},
		func(s *evidence.Statement) { s.Subject = nil }, func(s *evidence.Statement) { s.Subject = []evidence.ResourceDescriptor{{Name: "org/app"}} },
		func(s *evidence.Statement) { s.Subject[0].Digest["gitCommit"] = strings.Repeat("c", 40) },
	} {
		cp := stmt
		cp.Subject = append([]evidence.ResourceDescriptor(nil), stmt.Subject...)
		cp.Subject[0].Digest = map[string]string{"gitCommit": stmt.Predicate.HeadSHA}
		mutate(&cp)
		mustErrIs(t, evidence.ValidateStatement(cp), evidence.ErrInvalidReceipt)
	}
}
