package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// ErrAdapterNotRegistered is returned when a lane references an unregistered or unsupported adapter.
var ErrAdapterNotRegistered = errors.New("agent adapter not registered")

// AdapterRegistry maps configured AdapterTypes to live AgentExecutionPort implementations.
type AdapterRegistry struct {
	adapters map[config.AdapterType]AgentExecutionPort
}

func NewAdapterRegistry(adapters map[config.AdapterType]AgentExecutionPort) (*AdapterRegistry, error) {
	if len(adapters) == 0 {
		return nil, errors.New("adapter registry: at least one adapter is required")
	}
	copied := make(map[config.AdapterType]AgentExecutionPort, len(adapters))
	for rawKey, port := range adapters {
		key := config.AdapterType(strings.ToLower(strings.TrimSpace(string(rawKey))))
		if !config.IsValidAdapterType(key) || key == config.AdapterLLMDirect || port == nil {
			return nil, fmt.Errorf("adapter registry: invalid or nil execution adapter %q", rawKey)
		}
		copied[key] = port
	}
	return &AdapterRegistry{adapters: copied}, nil
}

func (r *AdapterRegistry) Get(at config.AdapterType) (AgentExecutionPort, error) {
	key := config.AdapterType(strings.ToLower(strings.TrimSpace(string(at))))
	if r != nil && key != "" && r.adapters[key] != nil {
		return r.adapters[key], nil
	}
	return nil, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "adapter_not_registered", fmt.Sprintf("execution adapter %q is not registered", at), ErrAdapterNotRegistered)
}

func (r *AdapterRegistry) ResolveForLane(execCfg config.ExecutionConfig, lane config.Lane) (config.AdapterType, AgentExecutionPort, error) {
	if !config.IsValidLane(lane) {
		lane = config.LaneWriter
	}
	at := execCfg.DefaultAdapter
	if lc, ok := execCfg.Lanes[lane]; ok && strings.TrimSpace(string(lc.Adapter)) != "" {
		at = lc.Adapter
	}
	key := config.AdapterType(strings.ToLower(strings.TrimSpace(string(at))))
	port, err := r.Get(key)
	if err != nil {
		return "", nil, fmt.Errorf("lane %q: %w", lane, err)
	}
	return key, port, nil
}

func (r *AdapterRegistry) CancelRun(ctx context.Context, runID string) error {
	if r == nil {
		return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	var lastErr error
	for _, adp := range r.adapters {
		if err := adp.Cancel(ctx, runID); err == nil {
			return nil
		} else if !errors.Is(err, ErrRunNotFound) {
			lastErr = err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
}
