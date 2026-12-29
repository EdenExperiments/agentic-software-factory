package factory_test

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestFactoryEpisode_EmitsSignedAndUnsignedLocalDSSEEvidenceReceipts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = 42 + byte(i)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	kid, _ := evidence.JWKThumbprint(pub)
	privJWK, _ := evidence.MarshalPrivateJWK(priv)
	keyPath := filepath.Join(t.TempDir(), "evidence-ed25519.key")
	_ = os.WriteFile(keyPath, privJWK, 0o600)

	env := newSkeletonEnv(t, func(_ *factory.ServiceConfig, dcfg *config.DaemonConfig) { dcfg.Evidence.SigningKeyPath = keyPath })
	issue := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Add Sub", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	env.agent.Enqueue(happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a, b int) int { return a - b }\n", "pkg/calc/sub_test.go", "package calc\nimport \"testing\"\nfunc TestSub(t *testing.T) { if Sub(5, 2) != 3 { t.Fatal(\"bad\") } }\n"))
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: issue.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	task, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), issue.Number)
	if err != nil || task.PRNumber == nil || task.LastPushedSHA == nil {
		t.Fatalf("unexpected task: %+v err=%v", task, err)
	}
	pr, err := env.forge.GetPullRequest(ctx, env.repo, *task.PRNumber)
	if err != nil || !strings.Contains(pr.Body, "Signed Evidence Receipt") || !strings.Contains(pr.Body, kid) {
		t.Fatalf("expected signed receipt kid %q in PR body (err=%v)", kid, err)
	}
	runID, _ := agentruntime.FormatCanonicalRunID(env.repo.String(), issue.Number, int(task.ClaimEpoch), 1, config.LaneWriter, 1)
	rawReceipt, err := env.artifacts.ReadArtifact(ctx, env.repo.String(), runID.String(), evidence.ArtifactFilename)
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	res, err := evidence.VerifyReceipt(rawReceipt, evidence.VerifyOptions{PublicKeys: []evidence.PublicKey{{KeyID: kid, Key: pub}}, BlockedPrefixes: []string{env.dataDir}})
	if err != nil || res.KeyID != kid || res.UnsignedLocal {
		t.Fatalf("VerifyReceipt: %+v err=%v", res, err)
	}
	p := res.Statement.Predicate
	if p.Repo != env.repo.String() || p.TaskID != task.TaskID || p.BaseSHA != env.baseSHA || len(p.SkillDigests) == 0 || p.SkillDigests[0].Path != "skills/go-test" ||
		subtle.ConstantTimeCompare([]byte(p.HeadSHA), []byte(*task.LastPushedSHA)) != 1 || subtle.ConstantTimeCompare([]byte(p.BundleDigest), []byte(evidence.ComputeSHA256Hex(nil))) == 1 {
		t.Fatalf("unexpected predicate: %+v", p)
	}

	// Open permissions (0644) and RequireSignedEvidence without key must fail closed.
	badPermPath := filepath.Join(t.TempDir(), "open.key")
	_ = os.WriteFile(badPermPath, privJWK, 0o644)
	devEnv := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.DefaultRepoConfig.Skills.Exclude = []string{"go-test"}
	})
	baseCfg := factory.ServiceConfig{Backend: devEnv.backend, GitForge: devEnv.forge, WorkTracker: devEnv.forge, Agent: devEnv.agent, Budget: devEnv.budget, OpsState: devEnv.opsState, Artifacts: devEnv.artifacts, GateRunner: noopGateRunner{}, DataDir: devEnv.dataDir}
	openCfg, reqCfg := baseCfg, baseCfg
	openCfg.DaemonConfig.Evidence.SigningKeyPath, reqCfg.RequireSignedEvidence = badPermPath, true
	if _, err := factory.NewService(openCfg); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected 0644 key rejection, got %v", err)
	}
	if _, err := factory.NewService(reqCfg); err == nil || !strings.Contains(err.Error(), "signed evidence required") {
		t.Fatalf("expected RequireSignedEvidence failure, got %v", err)
	}

	// Default dev mode (no key) with all skills excluded emits unsigned_local=true receipt and zero attested skills.
	issue2 := createIssueAsAlice(t, devEnv.forge, devEnv.repo, "[Task]: Add Mul", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	devEnv.agent.Enqueue(happyBundleScript("pkg/calc/mul.go", "package calc\nfunc Mul(a, b int) int { return a * b }\n", "pkg/calc/mul_test.go", "package calc\nimport \"testing\"\nfunc TestMul(t *testing.T) { if Mul(2, 3) != 6 { t.Fatal(\"bad\") } }\n"))
	if err := devEnv.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: devEnv.repo, IssueNumber: issue2.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit dev: %v", err)
	}
	task2, _ := devEnv.backend.GetTaskByIssue(ctx, devEnv.repo.String(), issue2.Number)
	runID2, _ := agentruntime.FormatCanonicalRunID(devEnv.repo.String(), issue2.Number, int(task2.ClaimEpoch), 1, config.LaneWriter, 1)
	rawDev, err := devEnv.artifacts.ReadArtifact(ctx, devEnv.repo.String(), runID2.String(), evidence.ArtifactFilename)
	if err != nil {
		t.Fatalf("ReadArtifact dev: %v", err)
	}
	if _, err := evidence.VerifyReceipt(rawDev, evidence.VerifyOptions{}); !errors.Is(err, evidence.ErrUnsignedLocalRejected) {
		t.Fatalf("expected ErrUnsignedLocalRejected, got %v", err)
	}
	if devRes, err := evidence.VerifyReceipt(rawDev, evidence.VerifyOptions{AllowUnsignedLocal: true}); err != nil || !devRes.UnsignedLocal || len(devRes.Statement.Predicate.SkillDigests) != 0 {
		t.Fatalf("expected unsigned_local pass with 0 attested skills, got %+v err=%v", devRes, err)
	}
}
