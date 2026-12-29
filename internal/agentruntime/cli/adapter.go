// Package cli implements headless containerized CLI AgentExecutionPort adapters (claude_code, codex).
package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type Harness string

const (
	HarnessClaudeCode Harness = "claude_code"
	HarnessCodex      Harness = "codex"
)

var _ agentruntime.AgentExecutionPort = (*Adapter)(nil)

type Adapter struct {
	*agentruntime.StdioAdapterBase
	harness Harness
	binary  string
}

func NewClaudeCodeAdapter(opts agentruntime.StdioAdapterOptions) (*Adapter, error) {
	return newAdapter(HarnessClaudeCode, opts)
}
func NewCodexAdapter(opts agentruntime.StdioAdapterOptions) (*Adapter, error) {
	return newAdapter(HarnessCodex, opts)
}

func newAdapter(h Harness, opts agentruntime.StdioAdapterOptions) (*Adapter, error) {
	bin := map[Harness]string{HarnessClaudeCode: "claude", HarnessCodex: "codex"}[h]
	if len(opts.Command) > 0 {
		bin = cmp.Or(strings.TrimSpace(opts.Command[0]), bin)
	}
	opts.UsageSource = string(h) + "_stream"
	if len(opts.DefaultModels) == 0 {
		opts.DefaultModels = []agentruntime.ModelInfo{map[Harness]agentruntime.ModelInfo{
			HarnessClaudeCode: {ID: "anthropic/claude-sonnet-4-6", Alias: "standard", Provider: "anthropic", Name: "Claude Sonnet 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
			HarnessCodex:      {ID: "openai/gpt-5.2", Alias: "standard", Provider: "openai", Name: "GPT-5.2", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
		}[h]}
	}
	base, err := agentruntime.NewStdioAdapterBase(opts)
	if err != nil {
		return nil, fmt.Errorf("%s adapter: %w", h, err)
	}
	return &Adapter{StdioAdapterBase: base, harness: h, binary: bin}, nil
}
func (a *Adapter) Submit(ctx context.Context, req agentruntime.RunRequest) (agentruntime.RunHandle, error) {
	saved := ""
	if req.ResumeSession {
		saved = a.SavedSession(cmp.Or(strings.TrimSpace(req.SessionScope), strings.TrimSpace(req.SessionDir)))
	}
	cmd := buildCLICommand(a.harness, a.binary, req, agentruntime.IsReadOnlyRequest(req), saved)
	return a.Launch(ctx, req, "factory-"+strings.ReplaceAll(string(a.harness), "_", "-"), cmd, false, func(runCtx context.Context, run *agentruntime.StdioRun) error {
		sc := agentruntime.NewNDJSONScanner(run.Proc.Stdout, 0)
		for sc.Scan() {
			if err := runCtx.Err(); err != nil {
				return err
			}
			if line := bytes.TrimSpace(sc.Bytes()); len(line) > 0 {
				if err := handleCLILine(a.harness, run, line); err != nil {
					return err
				}
			}
		}
		return sc.Err()
	})
}
func buildCLICommand(h Harness, bin string, req agentruntime.RunRequest, ro bool, saved string) []string {
	modelID := strings.TrimSpace(req.Model)
	if _, m, ok := strings.Cut(modelID, "/"); ok {
		modelID = cmp.Or(strings.TrimSpace(m), modelID)
	}
	if h == HarnessCodex {
		cmd := []string{bin, "exec", "--json", "--cd", agentruntime.DefaultWorkspaceMountPath}
		if modelID != "" {
			cmd = append(cmd, "--model", modelID)
		}
		prompt := req.Prompt
		if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
			prompt = sp + "\n\n" + prompt
		}
		return append(cmd, "--sandbox", map[bool]string{true: "read-only", false: "workspace-write"}[ro], "--ask-for-approval", "never", "--", prompt)
	}
	cmd := []string{bin, "--print", "--output-format", "stream-json", "--verbose"}
	for _, kv := range [][2]string{{"--model", modelID}, {"--append-system-prompt", req.SystemPrompt}, {"--resume", saved}} {
		if v := strings.TrimSpace(kv[1]); v != "" {
			cmd = append(cmd, kv[0], v)
		}
	}
	if ro {
		return append(cmd, "--permission-mode", "plan", "--allowedTools", "Read,Glob,Grep,LS", "--disallowedTools", "Edit,Write,MultiEdit,NotebookEdit,Bash,WebFetch,WebSearch", "--", req.Prompt)
	}
	return append(cmd, "--permission-mode", "bypassPermissions", "--allowedTools", "Read,Glob,Grep,LS,Edit,Write,MultiEdit,Bash", "--disallowedTools", "WebFetch,WebSearch", "--", req.Prompt)
}

type cliUsage struct {
	InputTokens              int64   `json:"input_tokens"`
	OutputTokens             int64   `json:"output_tokens"`
	CachedInputTokens        int64   `json:"cached_input_tokens"`
	CacheReadInputTokens     int64   `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64   `json:"cache_creation_input_tokens"`
	CostUSD                  float64 `json:"cost_usd"`
}

func (u *cliUsage) toCore(cost float64) core.LLMUsage {
	if u == nil {
		return core.LLMUsage{CostUSD: cost}
	}
	return core.LLMUsage{InputTokens: max(u.InputTokens-u.CachedInputTokens, 0), OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadInputTokens + u.CachedInputTokens, CacheWriteTokens: u.CacheCreationInputTokens, CostUSD: cmp.Or(cost, u.CostUSD)}
}

type cliFrame struct {
	Type, Subtype, Result, Command, Output string
	SessionID                              string  `json:"session_id"`
	ThreadID                               string  `json:"thread_id"`
	IsError                                bool    `json:"is_error"`
	TotalCostUSD                           float64 `json:"total_cost_usd"`
	ExitCode                               int     `json:"exit_code"`
	Usage                                  *cliUsage
	Error                                  *struct{ Message string }
	Message                                json.RawMessage
	Item                                   *struct {
		Type, Text, Path, Command, Tool string
		AggregatedOutput                string `json:"aggregated_output"`
		ExitCode                        int    `json:"exit_code"`
	}
}

func handleCLILine(h Harness, run *agentruntime.StdioRun, line []byte) error {
	var f cliFrame
	if line[0] != '{' || json.Unmarshal(line, &f) != nil {
		run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventOutput, Content: string(line)})
		return nil
	}
	run.SetSessionID(cmp.Or(f.SessionID, f.ThreadID))
	if h == HarnessCodex {
		return handleCodexFrame(run, &f)
	}
	return handleClaudeFrame(run, &f)
}
func handleClaudeFrame(run *agentruntime.StdioRun, f *cliFrame) error {
	switch f.Type {
	case "system":
		run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventStatus, Content: cmp.Or(f.Subtype, "init")})
	case "assistant":
		return handleClaudeAssistant(run, f.Message)
	case "tool_result":
		return run.HandleTool("", "", f.Command, f.Output, f.ExitCode, true)
	case "result":
		if f.Usage != nil || f.TotalCostUSD > 0 {
			run.RecordUsage(f.Usage.toCore(f.TotalCostUSD))
		}
		if f.IsError || (f.Subtype != "" && !strings.EqualFold(f.Subtype, "success")) {
			return fmt.Errorf("claude_code run failed: %s", cmp.Or(f.Result, f.Subtype, "error"))
		}
	}
	return nil
}
func handleClaudeAssistant(run *agentruntime.StdioRun, raw json.RawMessage) error {
	var msg struct {
		Content []struct {
			Type, Text, Name string
			Input            map[string]any
		}
		Usage *cliUsage
	}
	if json.Unmarshal(raw, &msg) != nil {
		return nil
	}
	for _, b := range msg.Content {
		if b.Type == "text" && b.Text != "" {
			run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventOutput, Content: b.Text})
		} else if b.Type == "tool_use" {
			fp1, _ := b.Input["file_path"].(string)
			fp2, _ := b.Input["path"].(string)
			cmd, _ := b.Input["command"].(string)
			if err := run.HandleTool(b.Name, cmp.Or(fp1, fp2), cmd, "", 0, false); err != nil {
				return err
			}
		}
	}
	if msg.Usage != nil {
		run.RecordUsage(msg.Usage.toCore(0))
	}
	return nil
}
func handleCodexFrame(run *agentruntime.StdioRun, f *cliFrame) error {
	switch f.Type {
	case "thread.started":
		run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventStatus, Content: "thread_started"})
	case "item.started", "item.completed":
		if f.Item == nil {
			return nil
		}
		if f.Item.Type == "agent_message" || f.Item.Type == "reasoning" {
			run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventOutput, Content: f.Item.Text})
			return nil
		}
		return run.HandleTool(cmp.Or(f.Item.Tool, f.Item.Type), f.Item.Path, f.Item.Command, f.Item.AggregatedOutput, f.Item.ExitCode, f.Type == "item.completed" && f.Item.Type == "command_execution")
	case "turn.completed":
		if f.Usage != nil {
			run.RecordUsage(f.Usage.toCore(0))
		}
	case "turn.failed", "error":
		var msg string
		_ = json.Unmarshal(f.Message, &msg)
		if f.Error != nil {
			msg = cmp.Or(f.Error.Message, msg)
		}
		return fmt.Errorf("codex run failed: %s", cmp.Or(msg, "error"))
	}
	return nil
}
