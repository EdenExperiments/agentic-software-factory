package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	if t := strings.TrimSpace(val); t != "" {
		*s = append(*s, t)
		return nil
	}
	return errors.New("value must not be empty")
}

type verifyOptions struct {
	receiptPath, expectRepo, expectHeadSHA, expectKID, format string
	pubKeyPaths                                               stringSliceFlag
	allowUnsigned, localMode                                  bool
}

func runVerifyCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseVerifyFlags(args, stderr)
	if err != nil {
		return 2
	}
	res, err := executeVerify(opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl verify: %v\n", err)
		return 1
	}
	if err := writeVerifyOutput(res, opts.format, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl verify: %v\n", err)
		return 1
	}
	return 0
}

func parseVerifyFlags(args []string, stderr io.Writer) (verifyOptions, error) {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts verifyOptions
	fs.StringVar(&opts.receiptPath, "receipt", "", "path to DSSE + in-toto Statement v1 receipt JSON")
	fs.Var(&opts.pubKeyPaths, "pub-key", "path to Ed25519 public JWK or JWK Set (repeatable)")
	fs.BoolVar(&opts.allowUnsigned, "allow-unsigned", false, "allow verifying --local unsigned_local dev receipts")
	fs.BoolVar(&opts.localMode, "local", false, "alias for --allow-unsigned")
	fs.StringVar(&opts.expectRepo, "expect-repo", "", "expected predicate.repo")
	fs.StringVar(&opts.expectHeadSHA, "expect-head-sha", "", "expected predicate.head_sha")
	fs.StringVar(&opts.expectKID, "expect-kid", "", "expected RFC 7638 signing keyid")
	fs.StringVar(&opts.format, "format", "text", "output format: text or json")
	if err := fs.Parse(args); err != nil {
		return verifyOptions{}, err
	}
	opts.receiptPath, opts.format = strings.TrimSpace(opts.receiptPath), strings.ToLower(strings.TrimSpace(opts.format))
	opts.expectRepo, opts.expectHeadSHA, opts.expectKID = strings.TrimSpace(opts.expectRepo), strings.TrimSpace(opts.expectHeadSHA), strings.TrimSpace(opts.expectKID)
	if err := checkVerifyArgs(fs.Args(), opts.receiptPath, opts.format); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl verify: %v\n", err)
		return verifyOptions{}, err
	}
	return opts, nil
}

func checkVerifyArgs(pos []string, receipt, format string) error {
	switch {
	case len(pos) > 0:
		return fmt.Errorf("unexpected positional arguments: %v", pos)
	case receipt == "":
		return errors.New("--receipt is required")
	case format != "text" && format != "json":
		return fmt.Errorf("unsupported --format %q (want text or json)", format)
	default:
		return nil
	}
}

func executeVerify(opts verifyOptions) (evidence.VerifyResult, error) {
	rawReceipt, err := readFileSafely(opts.receiptPath)
	if err != nil {
		return evidence.VerifyResult{}, fmt.Errorf("read --receipt %q: %w", opts.receiptPath, err)
	}
	var pubKeys []evidence.PublicKey
	for _, keyPath := range opts.pubKeyPaths {
		rawKey, rErr := readFileSafely(keyPath)
		if rErr != nil {
			return evidence.VerifyResult{}, fmt.Errorf("read --pub-key %q: %w", keyPath, rErr)
		}
		parsed, pErr := evidence.ParsePublicKeys(rawKey)
		if pErr != nil {
			return evidence.VerifyResult{}, fmt.Errorf("parse --pub-key %q: %w", keyPath, pErr)
		}
		pubKeys = append(pubKeys, parsed...)
	}
	res, err := evidence.VerifyReceipt(rawReceipt, evidence.VerifyOptions{PublicKeys: pubKeys, AllowUnsignedLocal: opts.allowUnsigned || opts.localMode})
	if err != nil {
		return evidence.VerifyResult{}, err
	}
	return res, checkVerifyExpectations(res, opts)
}

func checkVerifyExpectations(res evidence.VerifyResult, opts verifyOptions) error {
	p := res.Statement.Predicate
	switch {
	case opts.expectRepo != "" && p.Repo != opts.expectRepo:
		return fmt.Errorf("repo mismatch: got %q want %q", p.Repo, opts.expectRepo)
	case opts.expectHeadSHA != "" && subtle.ConstantTimeCompare([]byte(p.HeadSHA), []byte(opts.expectHeadSHA)) != 1:
		return fmt.Errorf("head_sha mismatch: got %q want %q", p.HeadSHA, opts.expectHeadSHA)
	case opts.expectKID != "" && res.KeyID != opts.expectKID:
		return fmt.Errorf("kid mismatch: got %q want %q", res.KeyID, opts.expectKID)
	default:
		return nil
	}
}

func writeVerifyOutput(res evidence.VerifyResult, format string, w io.Writer) error {
	if format == "json" {
		raw, err := json.MarshalIndent(map[string]any{
			"verified": true, "unsigned_local": res.UnsignedLocal, "kid": res.KeyID,
			"receipt_sha256": res.ReceiptSHA256, "statement": res.Statement,
		}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	p, mode := res.Statement.Predicate, "signed"
	if res.UnsignedLocal {
		mode = "unsigned_local"
	}
	_, err := fmt.Fprintf(w, "VERIFIED (%s)\n  kid: %s\n  receipt_sha256: %s\n  repo: %s\n  run_id: %s\n  head_sha: %s\n  bundle_digest: %s\n  skills: %d\n  events_sha256: %s\n  tier0_gate: %s\n",
		mode, res.KeyID, res.ReceiptSHA256, p.Repo, p.RunID, p.HeadSHA, p.BundleDigest, len(p.SkillDigests), p.EventsSHA256, p.Tier0Gate.Verdict)
	return err
}
