package factory_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

type captureReviewPort struct{ reqs []reviewengine.ReviewRequest }

func (c *captureReviewPort) Review(_ context.Context, r reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	c.reqs = append(c.reqs, r)
	return reviewengine.ReviewVerdict{Decision: reviewengine.DecisionApprove}, nil
}
func TestService_PerLaneAdapterRegistry_CrossVendorAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx, revPort := context.Background(), &captureReviewPort{}
	ocAdp, acpAdp, claudeAdp, codexAdp := agentfake.NewFakeAgentAdapter(agentfake.Config{}), agentfake.NewFakeAgentAdapter(agentfake.Config{}), agentfake.NewFakeAgentAdapter(agentfake.Config{}), agentfake.NewFakeAgentAdapter(agentfake.Config{})
	var repoCfg config.RepoConfig
	env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, dcfg *config.DaemonConfig) {
		dcfg.Models.Aliases["critic_alt"] = "openai/gpt-5.2"
		scfg.DefaultRepoConfig.Execution.ModelRouting.Enabled = false
		wTO := scfg.DefaultRepoConfig.Execution.Lanes[config.LaneWriter].Timeout
		scfg.DefaultRepoConfig.Execution.Lanes = map[config.Lane]config.LaneExecutionConfig{
			config.LaneWriter: {Adapter: config.AdapterClaudeCode, Model: "standard", Timeout: wTO}, config.LaneReviewer: {Adapter: config.AdapterCodex, Model: "critic_alt", Timeout: wTO},
			config.LanePRReview: {Adapter: config.AdapterACP, Model: "critic_alt", Timeout: wTO}, config.LaneCritic: {Adapter: config.AdapterLLMDirect, Model: "critic_alt", Timeout: wTO},
		}
		repoCfg, scfg.Agent, scfg.ReviewPort = scfg.DefaultRepoConfig, nil, revPort
		scfg.Adapters = map[config.AdapterType]agentruntime.AgentExecutionPort{config.AdapterOpenCode: ocAdp, config.AdapterACP: acpAdp, config.AdapterClaudeCode: claudeAdp, config.AdapterCodex: codexAdp}
	})
	claudeAdp.Enqueue(happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"))
	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Add Sub", validIssueBody("pkg/calc/**", ""), []string{"change:feat", workflow.LabelReady})
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss.Number, Label: workflow.LabelReady}); err != nil || len(claudeAdp.SubmittedRequests()) != 1 || len(ocAdp.SubmittedRequests()) != 0 || len(codexAdp.SubmittedRequests()) != 0 || len(revPort.reqs) != 1 || revPort.reqs[0].WriterModel != "anthropic/claude-sonnet-4-6" || revPort.reqs[0].LensModel != "openai/gpt-5.2" || revPort.reqs[0].CriticModel != "openai/gpt-5.2" {
		t.Fatalf("cross-vendor routing mismatch: err=%v claude=%d rev=%+v", err, len(claudeAdp.SubmittedRequests()), revPort.reqs)
	}
	badCfg := repoCfg
	badCfg.Execution.Lanes = map[config.Lane]config.LaneExecutionConfig{config.LaneWriter: {Adapter: config.AdapterAntigravity, Model: "standard", Timeout: repoCfg.Execution.Lanes[config.LaneWriter].Timeout}}
	snapBytes, _ := config.MarshalRepoConfigSnapshot(badCfg)
	iss2 := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Bad Adapter", validIssueBody("pkg/other/**", ""), []string{"change:feat", workflow.LabelReady})
	task2, _ := env.backend.UpsertTask(ctx, durable.Task{TaskID: "task-unreg-1", Repo: env.repo.String(), IssueNumber: iss2.Number, Status: workflow.StateWriting, OriginLane: workflow.OriginLaneWriter, PendingLane: workflow.OriginLaneWriter, ClaimEpoch: 1})
	_, _, resErr := env.svc.ResolveAdapterForLane(badCfg, config.LaneWriter)
	epErr := env.svc.RunEpisode(ctx, factory.EpisodeJobArgs{TaskID: task2.TaskID, Repo: env.repo.String(), IssueNumber: iss2.Number, ClaimEpoch: task2.ClaimEpoch, Lane: workflow.OriginLaneWriter, Round: 1, ConfigSnapshotJSON: json.RawMessage(snapBytes)})
	after2, _ := env.backend.GetTask(ctx, task2.TaskID)
	cmts, _ := env.forge.ListIssueComments(ctx, env.repo, iss2.Number)
	if !errors.Is(resErr, agentruntime.ErrAdapterNotRegistered) || workflow.ClassifyError(resErr) != workflow.ErrorClassTerminalPolicy || epErr != nil || after2.Status != workflow.StateFailed || len(cmts) == 0 || !strings.Contains(cmts[len(cmts)-1].Body, "not registered") || len(claudeAdp.SubmittedRequests()) != 1 {
		t.Fatalf("fail-closed check failed: resErr=%v epErr=%v status=%s cmts=%+v", resErr, epErr, after2.Status, cmts)
	}
}
