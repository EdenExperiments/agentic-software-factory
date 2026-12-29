package factory

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// EvidenceReceiptMeta summarizes an emitted DSSE + in-toto Statement v1 receipt for PR rendering.
type EvidenceReceiptMeta struct {
	ArtifactName, KeyID, Digest string
	UnsignedLocal               bool
}

func resolveEvidenceSigner(cfg ServiceConfig) (ed25519.PrivateKey, string, error) {
	if n := len(cfg.EvidenceSigningKey); n > 0 {
		if n != ed25519.PrivateKeySize {
			return nil, "", fmt.Errorf("factory service: invalid EvidenceSigningKey length %d", n)
		}
		kid, err := evidence.JWKThumbprint(cfg.EvidenceSigningKey.Public().(ed25519.PublicKey))
		return slices.Clone(cfg.EvidenceSigningKey), kid, err
	}
	if keyPath := fallbackVal(cfg.EvidenceSigningKeyPath, cfg.DaemonConfig.Evidence.SigningKeyPath); keyPath != "" {
		priv, kid, err := loadEvidenceSigningKey(keyPath)
		if err != nil {
			return nil, "", fmt.Errorf("factory service: load evidence signing key: %w", err)
		}
		return priv, kid, nil
	}
	if cfg.RequireSignedEvidence {
		return nil, "", errors.New("factory service: signed evidence required but no Ed25519 signing key configured")
	}
	return nil, "", nil
}

func loadEvidenceSigningKey(keyPath string) (ed25519.PrivateKey, string, error) {
	clean := filepath.Clean(keyPath)
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, "", fmt.Errorf("signing key must be a regular non-symlink 0600 file (mode=%04o)", info.Mode().Perm())
	}
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(filepath.Base(clean))
	if err != nil {
		return nil, "", err
	}
	return evidence.ParsePrivateKey(raw)
}

func computeRepoSkillDigestsViaOpenRoot(repoDir string, includedSkills []string) []evidence.SkillDigest {
	root, err := os.OpenRoot(strings.TrimSpace(repoDir))
	if err != nil {
		return []evidence.SkillDigest{}
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), "skills")
	if err != nil {
		return []evidence.SkillDigest{}
	}
	includeSet := make(map[string]struct{}, len(includedSkills))
	for _, name := range includedSkills {
		if t := strings.TrimSpace(name); t != "" {
			includeSet[t] = struct{}{}
		}
	}
	digests := make([]evidence.SkillDigest, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || !skillDirMatchesIncluded(root, entry.Name(), includeSet) {
			continue
		}
		relDir := path.Join("skills", entry.Name())
		if sum, ok := hashSkillDirViaOpenRoot(root, relDir); ok {
			digests = append(digests, evidence.SkillDigest{Path: relDir, SHA256: sum})
		}
	}
	slices.SortFunc(digests, func(a, b evidence.SkillDigest) int { return strings.Compare(a.Path, b.Path) })
	return digests
}

func hashSkillDirViaOpenRoot(root *os.Root, relDir string) (string, bool) {
	files := make(map[string][]byte)
	_ = fs.WalkDir(root.FS(), relDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr == nil && !d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			if raw, rErr := root.ReadFile(p); rErr == nil {
				files[strings.TrimPrefix(p, relDir+"/")] = raw
			}
		}
		return nil
	})
	sum, err := evidence.ComputeSkillDirDigest(files)
	return sum, err == nil
}

func skillDirMatchesIncluded(root *os.Root, dirName string, includeSet map[string]struct{}) bool {
	if len(includeSet) == 0 {
		return true
	}
	if _, ok := includeSet[dirName]; ok {
		return true
	}
	raw, err := root.ReadFile(path.Join("skills", dirName, "SKILL.md"))
	if err != nil {
		return false
	}
	doc, err := agentspecs.ParseSkillMarkdown(string(raw))
	if err != nil {
		return false
	}
	_, ok := includeSet[strings.TrimSpace(doc.Name)]
	return ok
}

func computeFileSHA256ViaOpenRoot(filePath string) (string, error) {
	if strings.TrimSpace(filePath) == "" {
		return evidence.ComputeSHA256Hex(nil), nil
	}
	clean := filepath.Clean(filePath)
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(clean))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

func (s *Service) emitEvidenceReceipt(ctx context.Context, st *episodeState, payload episodeArtifactPayload, runID, headSHA string) (*EvidenceReceiptMeta, error) {
	if strings.TrimSpace(runID) == "" {
		runID = fmt.Sprintf("%s-e%d-r%d", fallbackVal(st.task.TaskID, "run"), st.args.ClaimEpoch, max(1, st.args.Round))
	}
	redactor := secretclassifier.New()
	for i, lit := range st.runCreds {
		if strings.TrimSpace(lit) != "" {
			redactor.RegisterLiteral(fmt.Sprintf("ev_lit_%d", i), lit)
		}
	}
	pred := evidence.ReceiptPredicate{
		RunID: redactor.Redact(runID), TaskID: redactor.Redact(st.task.TaskID),
		Repo: redactor.Redact(st.repo.String()), Lane: redactor.Redact(string(st.args.Lane)),
		BaseSHA: strings.TrimSpace(payload.BaseSHA), HeadSHA: strings.TrimSpace(headSHA),
		BundleDigest: fallbackVal(payload.BundleDigest, evidence.ComputeSHA256Hex(nil)), SkillDigests: payload.SkillDigests,
		Tier0Gate:           buildReceiptGateSummary(payload.GateReport, redactor),
		ReviewVerdictDigest: computeRedactedVerdictDigest(st, redactor),
		EventsSHA256:        evidence.ComputeEventsSHA256(s.collectReceiptEvents(ctx, st, payload, runID)),
	}
	var (
		raw           []byte
		kid           string
		unsignedLocal bool
		err           error
	)
	if len(s.evidenceKey) == ed25519.PrivateKeySize {
		_, raw, err = evidence.SignReceipt(pred, s.evidenceKey, s.clock, s.dataDir, payload.PristineDir)
		kid = s.evidenceKID
	} else {
		_, raw, err = evidence.BuildUnsignedLocalReceipt(pred, s.clock, s.dataDir, payload.PristineDir)
		unsignedLocal = true
	}
	if err != nil {
		return nil, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "evidence_receipt_failed", "failed to build evidence receipt", err)
	}
	if s.artifacts != nil {
		if err := s.artifacts.WriteArtifact(ctx, st.repo.String(), runID, evidence.ArtifactFilename, raw); err != nil {
			return nil, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "evidence_receipt_persist_failed", "failed to persist evidence receipt artifact", err)
		}
	}
	return &EvidenceReceiptMeta{ArtifactName: evidence.ArtifactFilename, KeyID: kid, Digest: evidence.ComputeSHA256Hex(raw), UnsignedLocal: unsignedLocal}, nil
}

func buildReceiptGateSummary(g gate.GateReport, r *secretclassifier.Classifier) evidence.GateSummary {
	steps := make([]evidence.GateStepSummary, 0, len(g.Steps))
	for _, st := range g.Steps {
		steps = append(steps, evidence.GateStepSummary{Step: st.Step, Name: r.Redact(st.Name), Status: r.Redact(string(st.Status))})
	}
	return evidence.GateSummary{
		Verdict: r.Redact(fallbackVal(string(g.Verdict), "unknown")), Passed: g.Passed, Steps: steps,
		RedToGreenVerified: g.RedToGreen.RedToGreenVerified, MutationEfficacy: g.Mutation.Efficacy,
		SASTErrors: g.SAST.ErrorCount, SASTWarnings: g.SAST.WarningCount,
	}
}

func computeRedactedVerdictDigest(st *episodeState, r *secretclassifier.Classifier) string {
	if st == nil || st.lastVerdict == nil {
		return ""
	}
	if raw, err := json.Marshal(st.lastVerdict); err == nil {
		return evidence.ComputeSHA256Hex([]byte(r.Redact(string(raw))))
	}
	return ""
}

func (s *Service) collectReceiptEvents(ctx context.Context, st *episodeState, payload episodeArtifactPayload, runID string) []evidence.EventStep {
	events := make([]evidence.EventStep, 0, 7)
	for _, name := range []string{durable.StepPrepareWorkspace, durable.StepLaunchAgent, durable.StepAwaitCompletion, durable.StepLaunchAndAwait, durable.StepCollectBundleAndArchive} {
		if rec, err := s.backend.GetStep(ctx, runID, name); err == nil {
			events = append(events, evidence.EventStep{Step: name, Status: string(rec.Status), Digest: evidence.ComputeSHA256Hex(rec.OutputJSON)})
		}
	}
	events = append(events, evidence.EventStep{Step: "tier0_gate", Status: fallbackVal(string(payload.GateReport.Verdict), "unknown"), Digest: evidence.ComputeSHA256Hex([]byte(payload.BaseSHA + ":" + payload.HeadSHA))})
	if st.lastVerdict != nil {
		events = append(events, evidence.EventStep{Step: "path_b_review", Status: string(st.lastVerdict.Decision), Digest: evidence.ComputeSHA256Hex([]byte(st.lastVerdict.IdempotencyKey))})
	}
	return events
}
