// Package evidence implements pure Tier-0 signed DSSE + in-toto Statement v1
// evidence receipts, RFC 7638 Ed25519 JWK thumbprints, strict JSON decoding,
// and outbound local-path leak blocking (ADR-0009).
package evidence

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	InTotoStatementTypeV1  = "https://in-toto.io/Statement/v1"
	DSSEPayloadTypeInToto  = "application/vnd.in-toto+json"
	ReceiptPredicateTypeV1 = "https://agentic-software-factory.dev/evidence/v1"
	ArtifactFilename       = "evidence-receipt.dsse.json"
)

var (
	ErrInvalidReceipt        = errors.New("invalid evidence receipt")
	ErrLocalPathLeak         = errors.New("local host path leaked into evidence receipt")
	ErrUnsignedLocalRejected = errors.New("unsigned_local dev receipt rejected (pass --allow-unsigned or --local to opt in)")
	ErrMissingSignature      = errors.New("evidence receipt carries no signatures")
	ErrNoTrustedKeys         = errors.New("no trusted public keys provided")
	ErrUntrustedKeyID        = errors.New("no signature keyid matched a trusted public key")
	ErrInvalidSignature      = errors.New("invalid Ed25519 DSSE signature")
	ErrInvalidKey            = errors.New("invalid Ed25519 key")

	localPathLeakPattern = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])((?:/(?:home|users|root|tmp|var|etc|opt|private|mnt|proc|sys|dev|run|srv|usr|volumes)/|file://|[a-z]:[\\/]|\\\\[a-z0-9._-]+\\)[^\s"'<>|]*)`)
)

type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}
type Statement struct {
	Type          string               `json:"_type"`
	Subject       []ResourceDescriptor `json:"subject"`
	PredicateType string               `json:"predicateType"`
	Predicate     ReceiptPredicate     `json:"predicate"`
}
type ResourceDescriptor struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}
type ReceiptPredicate struct {
	RunID               string        `json:"run_id"`
	TaskID              string        `json:"task_id,omitempty"`
	Repo                string        `json:"repo"`
	Lane                string        `json:"lane,omitempty"`
	BaseSHA             string        `json:"base_sha"`
	HeadSHA             string        `json:"head_sha"`
	BundleDigest        string        `json:"bundle_digest"`
	SkillDigests        []SkillDigest `json:"skill_digests"`
	Tier0Gate           GateSummary   `json:"tier0_gate"`
	VerificationVerdict string        `json:"verification_verdict,omitempty"`
	ReviewVerdictDigest string        `json:"review_verdict_digest,omitempty"`
	EventsSHA256        string        `json:"events_sha256"`
	CreatedAt           string        `json:"created_at"`
	UnsignedLocal       bool          `json:"unsigned_local"`
}
type SkillDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}
type GateSummary struct {
	Verdict            string            `json:"verdict"`
	Passed             bool              `json:"passed"`
	Steps              []GateStepSummary `json:"steps,omitempty"`
	RedToGreenVerified bool              `json:"red_to_green_verified,omitempty"`
	MutationEfficacy   float64           `json:"mutation_efficacy,omitempty"`
	SASTErrors         int               `json:"sast_errors,omitempty"`
	SASTWarnings       int               `json:"sast_warnings,omitempty"`
}
type GateStepSummary struct {
	Step   int    `json:"step"`
	Name   string `json:"name"`
	Status string `json:"status"`
}
type EventStep struct{ Step, Status, Digest string }
type PublicKey struct {
	KeyID string
	Key   ed25519.PublicKey
}
type VerifyOptions struct {
	PublicKeys         []PublicKey
	AllowUnsignedLocal bool
	BlockedPrefixes    []string
}
type VerifyResult struct {
	Statement     Statement
	KeyID         string
	ReceiptSHA256 string
	UnsignedLocal bool
}

func ComputeSHA256Hex(data []byte) string { s := sha256.Sum256(data); return hex.EncodeToString(s[:]) }

func ComputeEventsSHA256(events []EventStep) string {
	prev := sha256.Sum256(nil)
	for _, ev := range events {
		h := sha256.New()
		_, _ = h.Write(prev[:])
		_, _ = fmt.Fprintf(h, "\x00%s\x00%s\x00%s", strings.TrimSpace(ev.Step), strings.TrimSpace(ev.Status), strings.TrimSpace(ev.Digest))
		copy(prev[:], h.Sum(nil))
	}
	return hex.EncodeToString(prev[:])
}

func ComputeSkillDirDigest(relFiles map[string][]byte) (string, error) {
	if len(relFiles) == 0 {
		return "", fmt.Errorf("%w: skill folder has no files", ErrInvalidReceipt)
	}
	names := make([]string, 0, len(relFiles))
	for name := range relFiles {
		if err := validateRelativePath(name); err != nil {
			return "", err
		}
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		_, _ = fmt.Fprintf(h, "%d:%s\x00%s\n", len(name), name, ComputeSHA256Hex(relFiles[name]))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func PAE(payloadType string, payload []byte) []byte {
	var b bytes.Buffer
	b.WriteString("DSSEv1 " + strconv.Itoa(len(payloadType)) + " " + payloadType + " " + strconv.Itoa(len(payload)) + " ")
	b.Write(payload)
	return b.Bytes()
}

func BuildStatement(pred ReceiptPredicate, clk core.Clock, blockedPrefixes ...string) (Statement, error) {
	if clk == nil {
		return Statement{}, fmt.Errorf("%w: clock is required", ErrInvalidReceipt)
	}
	for _, sp := range []*string{&pred.RunID, &pred.TaskID, &pred.Repo, &pred.Lane, &pred.BaseSHA, &pred.HeadSHA, &pred.BundleDigest, &pred.EventsSHA256, &pred.VerificationVerdict, &pred.ReviewVerdictDigest} {
		*sp = strings.TrimSpace(*sp)
	}
	pred.CreatedAt = clk.Now().UTC().Format(time.RFC3339)
	pred.SkillDigests = slices.Clone(pred.SkillDigests)
	if pred.SkillDigests == nil {
		pred.SkillDigests = []SkillDigest{}
	}
	slices.SortFunc(pred.SkillDigests, func(a, b SkillDigest) int { return strings.Compare(a.Path, b.Path) })
	stmt := Statement{
		Type: InTotoStatementTypeV1, PredicateType: ReceiptPredicateTypeV1, Predicate: pred,
		Subject: []ResourceDescriptor{
			{Name: pred.Repo, Digest: map[string]string{"gitCommit": pred.HeadSHA}},
			{Name: "git-bundle", Digest: map[string]string{"sha256": pred.BundleDigest}},
		},
	}
	return stmt, ValidateStatement(stmt, blockedPrefixes...)
}

func SignReceipt(pred ReceiptPredicate, priv ed25519.PrivateKey, clk core.Clock, blockedPrefixes ...string) (Envelope, []byte, error) {
	if pred.UnsignedLocal {
		return Envelope{}, nil, fmt.Errorf("%w: cannot sign an unsigned_local receipt", ErrInvalidReceipt)
	}
	if len(priv) != ed25519.PrivateKeySize {
		return Envelope{}, nil, fmt.Errorf("%w: expected %d-byte Ed25519 private key", ErrInvalidKey, ed25519.PrivateKeySize)
	}
	return buildEnvelope(pred, priv, clk, blockedPrefixes)
}

func BuildUnsignedLocalReceipt(pred ReceiptPredicate, clk core.Clock, blockedPrefixes ...string) (Envelope, []byte, error) {
	pred.UnsignedLocal = true
	return buildEnvelope(pred, nil, clk, blockedPrefixes)
}

func buildEnvelope(pred ReceiptPredicate, priv ed25519.PrivateKey, clk core.Clock, blockedPrefixes []string) (Envelope, []byte, error) {
	stmt, err := BuildStatement(pred, clk, blockedPrefixes...)
	if err != nil {
		return Envelope{}, nil, err
	}
	payloadBytes, err := json.Marshal(stmt)
	if err != nil {
		return Envelope{}, nil, err
	}
	sigs := []Signature{}
	if len(priv) == ed25519.PrivateKeySize {
		kid, err := JWKThumbprint(priv.Public().(ed25519.PublicKey))
		if err != nil {
			return Envelope{}, nil, err
		}
		sigs = []Signature{{KeyID: kid, Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, PAE(DSSEPayloadTypeInToto, payloadBytes)))}}
	}
	env := Envelope{PayloadType: DSSEPayloadTypeInToto, Payload: base64.StdEncoding.EncodeToString(payloadBytes), Signatures: sigs}
	raw, err := json.MarshalIndent(env, "", "  ")
	return env, raw, err
}

func VerifyReceipt(rawEnvelope []byte, opts VerifyOptions) (VerifyResult, error) {
	var env Envelope
	if err := strictDecodeJSON(rawEnvelope, &env); err != nil {
		return VerifyResult{}, fmt.Errorf("%w: decode DSSE envelope: %w", ErrInvalidReceipt, err)
	}
	if env.PayloadType != DSSEPayloadTypeInToto || env.Payload == "" {
		return VerifyResult{}, fmt.Errorf("%w: invalid payloadType or empty payload", ErrInvalidReceipt)
	}
	payloadBytes, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("%w: decode base64 payload: %w", ErrInvalidReceipt, err)
	}
	var stmt Statement
	if err := strictDecodeJSON(payloadBytes, &stmt); err != nil {
		return VerifyResult{}, fmt.Errorf("%w: decode in-toto statement: %w", ErrInvalidReceipt, err)
	}
	if err := ValidateStatement(stmt, opts.BlockedPrefixes...); err != nil {
		return VerifyResult{}, err
	}
	sum := ComputeSHA256Hex(rawEnvelope)
	if stmt.Predicate.UnsignedLocal {
		if len(env.Signatures) > 0 {
			return VerifyResult{}, fmt.Errorf("%w: unsigned_local receipt must not include signatures", ErrInvalidReceipt)
		}
		if !opts.AllowUnsignedLocal {
			return VerifyResult{}, ErrUnsignedLocalRejected
		}
		return VerifyResult{Statement: stmt, ReceiptSHA256: sum, UnsignedLocal: true}, nil
	}
	kid, err := verifyEnvelopeSignatures(env, payloadBytes, opts.PublicKeys)
	if err != nil {
		return VerifyResult{}, err
	}
	return VerifyResult{Statement: stmt, KeyID: kid, ReceiptSHA256: sum}, nil
}

func verifyEnvelopeSignatures(env Envelope, payloadBytes []byte, keys []PublicKey) (string, error) {
	if n := len(env.Signatures); n == 0 {
		return "", ErrMissingSignature
	}
	if len(keys) == 0 {
		return "", ErrNoTrustedKeys
	}
	keyMap, err := indexTrustedKeys(keys)
	if err != nil {
		return "", err
	}
	pae, matchedKID := PAE(env.PayloadType, payloadBytes), ""
	for _, entry := range env.Signatures {
		if entry.KeyID == "" {
			return "", fmt.Errorf("%w: signature entry missing keyid", ErrInvalidReceipt)
		}
		rawBytes, decErr := base64.StdEncoding.DecodeString(entry.Sig)
		if n := len(rawBytes); decErr != nil || n != ed25519.SignatureSize {
			return "", fmt.Errorf("%w: malformed Ed25519 signature", ErrInvalidSignature)
		}
		if pub, ok := keyMap[entry.KeyID]; ok {
			if !ed25519.Verify(pub, pae, rawBytes) {
				return "", fmt.Errorf("%w: verification failed for keyid %q", ErrInvalidSignature, entry.KeyID)
			}
			if matchedKID == "" {
				matchedKID = entry.KeyID
			}
		}
	}
	if matchedKID == "" {
		return "", ErrUntrustedKeyID
	}
	return matchedKID, nil
}

func indexTrustedKeys(keys []PublicKey) (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(keys))
	for _, pk := range keys {
		kid, err := JWKThumbprint(pk.Key)
		if err != nil || (pk.KeyID != "" && pk.KeyID != kid) {
			return nil, fmt.Errorf("%w: invalid trusted key or kid mismatch", ErrInvalidKey)
		}
		out[kid] = pk.Key
	}
	return out, nil
}

func ValidateStatement(stmt Statement, blockedPrefixes ...string) error {
	if stmt.Type != InTotoStatementTypeV1 || stmt.PredicateType != ReceiptPredicateTypeV1 {
		return fmt.Errorf("%w: unsupported statement _type or predicateType", ErrInvalidReceipt)
	}
	if err := CheckNoLocalPathLeaks(stmt, blockedPrefixes...); err != nil {
		return err
	}
	if err := validatePredicate(stmt.Predicate); err != nil {
		return err
	}
	return validateSubjectBindings(stmt.Subject, stmt.Predicate)
}

func validatePredicate(p ReceiptPredicate) error {
	if p.RunID == "" || p.Repo == "" || p.Tier0Gate.Verdict == "" {
		return fmt.Errorf("%w: run_id, repo, and tier0_gate.verdict are required", ErrInvalidReceipt)
	}
	if err := validateRepoName(p.Repo); err != nil {
		return err
	}
	if err := validatePredicateDigests(p); err != nil {
		return err
	}
	if _, err := time.Parse(time.RFC3339, p.CreatedAt); err != nil {
		return fmt.Errorf("%w: created_at must be RFC3339: %w", ErrInvalidReceipt, err)
	}
	return validateSkillDigests(p.SkillDigests)
}

func validateRepoName(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return fmt.Errorf("%w: repo must be owner/name", ErrInvalidReceipt)
	}
	return nil
}

func validatePredicateDigests(p ReceiptPredicate) error {
	if (!isHexLen(p.BaseSHA, 40) && !isHexLen(p.BaseSHA, 64)) || (!isHexLen(p.HeadSHA, 40) && !isHexLen(p.HeadSHA, 64)) {
		return fmt.Errorf("%w: base_sha and head_sha must be 40- or 64-char lowercase hex", ErrInvalidReceipt)
	}
	if !isHexLen(p.BundleDigest, 64) || !isHexLen(p.EventsSHA256, 64) || (p.ReviewVerdictDigest != "" && !isHexLen(p.ReviewVerdictDigest, 64)) {
		return fmt.Errorf("%w: digests must be 64-char lowercase hex", ErrInvalidReceipt)
	}
	return nil
}

func validateSkillDigests(digests []SkillDigest) error {
	if digests == nil {
		return fmt.Errorf("%w: skill_digests must be an array", ErrInvalidReceipt)
	}
	prev := ""
	for _, sk := range digests {
		if err := validateRelativePath(sk.Path); err != nil {
			return err
		}
		if !isHexLen(sk.SHA256, 64) || (prev != "" && sk.Path <= prev) {
			return fmt.Errorf("%w: invalid or unsorted skill_digests", ErrInvalidReceipt)
		}
		prev = sk.Path
	}
	return nil
}

func validateSubjectBindings(subjects []ResourceDescriptor, p ReceiptPredicate) error {
	if len(subjects) == 0 {
		return fmt.Errorf("%w: statement requires subjects", ErrInvalidReceipt)
	}
	var foundCommit, foundBundle bool
	for _, s := range subjects {
		if n := len(s.Digest); s.Name == "" || n == 0 {
			return fmt.Errorf("%w: subject requires name and digest", ErrInvalidReceipt)
		}
		foundCommit = foundCommit || subjectMatchesDigest(s, p.Repo, "gitCommit", p.HeadSHA)
		foundBundle = foundBundle || subjectMatchesDigest(s, "git-bundle", "sha256", p.BundleDigest)
	}
	if !foundCommit || !foundBundle {
		return fmt.Errorf("%w: subject missing matching gitCommit or git-bundle digest", ErrInvalidReceipt)
	}
	return nil
}

func subjectMatchesDigest(s ResourceDescriptor, wantName, alg, wantVal string) bool {
	got, ok := s.Digest[alg]
	return ok && s.Name == wantName && subtle.ConstantTimeCompare([]byte(got), []byte(wantVal)) == 1
}

func isHexLen(s string, want int) bool {
	if len(s) != want {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func CheckNoLocalPathLeaks(stmt Statement, blockedPrefixes ...string) error {
	norm := normalizeBlockedPrefixes(blockedPrefixes)
	for _, val := range collectStatementValues(stmt) {
		if val == "" {
			continue
		}
		if strings.HasPrefix(val, "/") || localPathLeakPattern.MatchString(val) {
			return fmt.Errorf("%w: host filesystem path detected", ErrLocalPathLeak)
		}
		for _, pref := range norm {
			if strings.Contains(val, pref) {
				return fmt.Errorf("%w: blocked host prefix detected", ErrLocalPathLeak)
			}
		}
	}
	return nil
}

func normalizeBlockedPrefixes(prefixes []string) []string {
	var norm []string
	for _, raw := range prefixes {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), `/\`)
		if trimmed == "" || trimmed == "." || trimmed == ".." {
			continue
		}
		norm = append(norm, trimmed)
		if slash := strings.ReplaceAll(trimmed, `\`, "/"); slash != trimmed {
			norm = append(norm, slash)
		}
	}
	return norm
}

func collectStatementValues(stmt Statement) []string {
	p := stmt.Predicate
	vals := []string{
		p.RunID, p.TaskID, p.Repo, p.Lane, p.BaseSHA, p.HeadSHA, p.BundleDigest,
		p.Tier0Gate.Verdict, p.VerificationVerdict, p.ReviewVerdictDigest, p.EventsSHA256, p.CreatedAt,
	}
	for _, s := range stmt.Subject {
		vals = append(vals, s.Name)
		for alg, val := range s.Digest {
			vals = append(vals, alg, val)
		}
	}
	for _, sk := range p.SkillDigests {
		vals = append(vals, sk.Path, sk.SHA256)
	}
	for _, st := range p.Tier0Gate.Steps {
		vals = append(vals, st.Name, st.Status)
	}
	return vals
}

func validateRelativePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.Contains(p, "\x00") {
		return fmt.Errorf("%w: invalid relative path %q", ErrLocalPathLeak, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid relative path segment in %q", ErrLocalPathLeak, p)
		}
	}
	return nil
}

func strictDecodeJSON(raw []byte, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("empty JSON payload")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}
