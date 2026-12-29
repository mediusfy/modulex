package agentcli

import (
	"context"
	"fmt"

	"github.com/mediusfy/modulex/agentplan"
	"github.com/mediusfy/modulex/discovery"
)

// Discover runs discovery over root: step 1 of ADR-0032's standard agent
// workflow (`modulex agent discover`). It reports the same Repository the
// MCP server's discover_repository tool returns.
func Discover(ctx context.Context, root string) (discovery.Repository, error) {
	repo, err := discoverRepo(ctx, root)
	if err != nil {
		return discovery.Repository{}, fmt.Errorf("discovering %q: %w", root, err)
	}
	return repo, nil
}

// Inspect is `modulex agent inspect` (workflow step 2): agentplan.Inspect,
// shared with the MCP server's inspect_repository tool.
func Inspect(ctx context.Context, root string) (agentplan.InspectReport, error) {
	return agentplan.Inspect(ctx, root)
}

// Plan is `modulex agent plan` (workflow step 3): agentplan.Plan, shared
// with the MCP server's plan_change tool.
func Plan(ctx context.Context, root, intent string, files []string) (agentplan.PlanRecord, error) {
	return agentplan.Plan(ctx, root, intent, files)
}

// Plan's argument errors, re-exported so CLI callers need one import.
var (
	ErrNoPlannedFiles  = agentplan.ErrNoPlannedFiles
	ErrInvalidPlanPath = agentplan.ErrInvalidPlanPath
	ErrInvalidContract = agentplan.ErrInvalidContract
)
