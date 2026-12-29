package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mediusfy/modulex/agentplan"
)

// InspectRepositoryIn is inspect_repository's input.
type InspectRepositoryIn struct {
	Root string `json:"root,omitempty" jsonschema:"repository root to inspect; defaults to \".\" (the server's working directory) if empty"`
}

// InspectRepositoryOut is inspect_repository's output.
type InspectRepositoryOut struct {
	Report agentplan.InspectReport `json:"report"`
}

// inspectRepository wraps agentplan.Inspect, the same function
// `modulex agent inspect` calls. A broken contract is reported in
// Report.ContractError, not as a tool error.
func inspectRepository(ctx context.Context, root string) (InspectRepositoryOut, error) {
	rep, err := agentplan.Inspect(ctx, resolveRoot(root))
	if err != nil {
		return InspectRepositoryOut{}, fmt.Errorf("inspect_repository: %w", err)
	}
	return InspectRepositoryOut{Report: rep}, nil
}

func inspectRepositoryHandler(ctx context.Context, _ *mcp.CallToolRequest, in InspectRepositoryIn) (*mcp.CallToolResult, InspectRepositoryOut, error) {
	out, err := inspectRepository(ctx, in.Root)
	return nil, out, err
}

// PlanChangeIn is plan_change's input.
type PlanChangeIn struct {
	Root   string   `json:"root,omitempty" jsonschema:"repository root; defaults to \".\" (the server's working directory) if empty"`
	Intent string   `json:"intent,omitempty" jsonschema:"one-line statement of what the change is for"`
	Files  []string `json:"files" jsonschema:"intended files, relative to root"`
}

// PlanChangeOut is plan_change's output.
type PlanChangeOut struct {
	Plan agentplan.PlanRecord `json:"plan"`
}

// planChange wraps agentplan.Plan, the same function `modulex agent plan`
// calls. It reads the repository and writes nothing.
func planChange(ctx context.Context, in PlanChangeIn) (PlanChangeOut, error) {
	rec, err := agentplan.Plan(ctx, resolveRoot(in.Root), in.Intent, in.Files)
	if err != nil {
		return PlanChangeOut{}, fmt.Errorf("plan_change: %w", err)
	}
	return PlanChangeOut{Plan: rec}, nil
}

func planChangeHandler(ctx context.Context, _ *mcp.CallToolRequest, in PlanChangeIn) (*mcp.CallToolResult, PlanChangeOut, error) {
	out, err := planChange(ctx, in)
	return nil, out, err
}
