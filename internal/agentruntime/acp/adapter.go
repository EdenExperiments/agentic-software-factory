// Package acp implements AcpAdapter (Agent Client Protocol JSON-RPC 2.0 NDJSON over stdio).
package acp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var _ agentruntime.AgentExecutionPort = (*Adapter)(nil)

type Adapter struct {
	*agentruntime.StdioAdapterBase
	command []string
}
type rpcEnvelope struct {
	ID, Params, Result json.RawMessage
	Method             string
	Error              *struct {
		Code    int
		Message string
	}
}
type acpUsage struct {
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64
	CostUSD                                                      float64 `json:"costUsd"`
}

func NewAdapter(opts agentruntime.StdioAdapterOptions) (*Adapter, error) {
	opts.UsageSource = "acp_stream"
	if len(opts.DefaultModels) == 0 {
		opts.DefaultModels = []agentruntime.ModelInfo{{ID: "anthropic/claude-sonnet-4-6", Alias: "standard", Provider: "anthropic", Name: "Claude Sonnet 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true}}
	}
	base, err := agentruntime.NewStdioAdapterBase(opts)
	if err != nil {
		return nil, fmt.Errorf("acp adapter: %w", err)
	}
	cmd := slices.Clone(opts.Command)
	if len(cmd) == 0 {
		cmd = []string{"opencode", "acp"}
	}
	return &Adapter{StdioAdapterBase: base, command: cmd}, nil
}
func (a *Adapter) Submit(ctx context.Context, req agentruntime.RunRequest) (agentruntime.RunHandle, error) {
	saved := ""
	if req.ResumeSession {
		saved = a.SavedSession(cmp.Or(strings.TrimSpace(req.SessionScope), strings.TrimSpace(req.SessionDir)))
	}
	return a.Launch(ctx, req, "factory-acp", a.command, true, func(runCtx context.Context, run *agentruntime.StdioRun) error { return driveACP(runCtx, run, saved) })
}
func driveACP(ctx context.Context, run *agentruntime.StdioRun, saved string) error {
	sc := agentruntime.NewNDJSONScanner(run.Proc.Stdout, 0)
	if _, err := rpcCall(ctx, run, sc, 1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": true, "writeTextFile": !run.ReadOnly}, "terminal": !run.ReadOnly}}); err != nil {
		return fmt.Errorf("acp initialize: %w", err)
	}
	var sr struct{ SessionID string }
	if saved != "" {
		if res, err := rpcCall(ctx, run, sc, 2, "session/load", map[string]any{"sessionId": saved, "cwd": agentruntime.DefaultWorkspaceMountPath}); err == nil {
			_ = json.Unmarshal(res, &sr)
			sr.SessionID = cmp.Or(strings.TrimSpace(sr.SessionID), saved)
		}
	}
	if sr.SessionID == "" {
		res, err := rpcCall(ctx, run, sc, 3, "session/new", map[string]any{"cwd": agentruntime.DefaultWorkspaceMountPath, "mcpServers": []any{}})
		if err != nil {
			return fmt.Errorf("acp session/new: %w", err)
		}
		_ = json.Unmarshal(res, &sr)
		if strings.TrimSpace(sr.SessionID) == "" {
			return errors.New("acp session/new returned empty sessionId")
		}
	}
	run.SetSessionID(sr.SessionID)
	run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventStatus, Content: "session_ready"})
	res, err := rpcCall(ctx, run, sc, 4, "session/prompt", map[string]any{"sessionId": sr.SessionID, "model": run.Req.Model, "systemPrompt": run.Req.SystemPrompt, "prompt": []map[string]any{{"type": "text", "text": run.Req.Prompt}}})
	if err != nil {
		return err
	}
	var pRes struct{ Usage *acpUsage }
	if json.Unmarshal(res, &pRes) == nil && pRes.Usage != nil {
		run.RecordUsage(core.LLMUsage{InputTokens: pRes.Usage.InputTokens, OutputTokens: pRes.Usage.OutputTokens, CacheReadTokens: pRes.Usage.CacheReadTokens, CacheWriteTokens: pRes.Usage.CacheWriteTokens, CostUSD: pRes.Usage.CostUSD})
	}
	return nil
}
func rpcCall(ctx context.Context, run *agentruntime.StdioRun, sc *bufio.Scanner, id int, method string, params any) (json.RawMessage, error) {
	if err := run.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for wantID := fmt.Sprintf("%d", id); sc.Scan(); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var env rpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return nil, fmt.Errorf("invalid acp json-rpc: %w", err)
		}
		if env.Method != "" {
			if err := handleIncoming(run, env); err != nil {
				return nil, err
			}
			continue
		}
		if strings.Trim(strings.TrimSpace(string(env.ID)), "\"") != wantID {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("acp %s error (%d): %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
	return nil, cmp.Or(sc.Err(), io.EOF)
}
func handleIncoming(run *agentruntime.StdioRun, env rpcEnvelope) error {
	if len(env.ID) > 0 && string(bytes.TrimSpace(env.ID)) != "null" {
		if env.Method != "session/request_permission" {
			return run.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "error": map[string]any{"code": -32601, "message": "unsupported: " + env.Method}})
		}
		var p struct {
			Kind, Tool string
			ToolCall   struct{ Kind, Name, Title string }
			Options    []struct{ OptionID, Kind string }
		}
		_ = json.Unmarshal(env.Params, &p)
		action := cmp.Or(p.ToolCall.Kind, p.Kind, p.ToolCall.Name, p.Tool, p.ToolCall.Title)
		allowed := agentruntime.IsActionPermitted(action, run.ReadOnly)
		want := map[bool]string{true: "allow", false: "reject"}[allowed]
		optID := want + "_once"
		for _, o := range p.Options {
			if strings.HasPrefix(strings.ToLower(cmp.Or(o.Kind, o.OptionID)), want) {
				optID = o.OptionID
				break
			}
		}
		_ = run.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optID}, "granted": allowed}})
		if !allowed && run.ReadOnly {
			return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "readonly_policy_violation", fmt.Sprintf("acp read-only lane denied %q", action), nil)
		}
		return nil
	}
	if env.Method == "session/update" {
		return handleUpdate(run, env.Params)
	}
	return nil
}
func handleUpdate(run *agentruntime.StdioRun, raw json.RawMessage) error {
	var w struct {
		Update struct {
			SessionUpdate, Type, Text, Kind, Tool, Title, Path, FilePath, Command, Output string
			Content                                                                       struct{ Text string }
			ExitCode                                                                      int
			Usage                                                                         *acpUsage
		}
	}
	if json.Unmarshal(raw, &w) != nil {
		return nil
	}
	u := w.Update
	switch kind := strings.ToLower(cmp.Or(u.SessionUpdate, u.Type)); kind {
	case "agent_message_chunk", "agent_thought_chunk", "output":
		if txt := cmp.Or(u.Content.Text, u.Text); txt != "" {
			run.Append(agentruntime.StreamEvent{Type: agentruntime.StreamEventOutput, Content: txt})
		}
	case "tool_call", "tool_call_update":
		return run.HandleTool(cmp.Or(u.Kind, u.Tool, u.Title), cmp.Or(u.FilePath, u.Path), u.Command, u.Output, u.ExitCode, kind == "tool_call_update")
	case "usage", "token_usage":
		if u.Usage != nil {
			run.RecordUsage(core.LLMUsage{InputTokens: u.Usage.InputTokens, OutputTokens: u.Usage.OutputTokens, CacheReadTokens: u.Usage.CacheReadTokens, CacheWriteTokens: u.Usage.CacheWriteTokens, CostUSD: u.Usage.CostUSD})
		}
	}
	return nil
}
