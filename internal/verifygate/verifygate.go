// Package verifygate runs verification check specs while gating mutating,
// destructive, and approval-required commands through the repository's
// approval store.
package verifygate

import (
	"context"

	"github.com/mediusfy/modulex/approval"
	"github.com/mediusfy/modulex/discovery"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/verify"
)

// Run classifies each spec with discovery.ClassifyCommand, gates blocked
// command classes against root's approval store via DryRunCheck, runs the
// remaining specs via verify.Run, and returns the combined results alongside
// each blocked check's approval status (nil when no check was blocked).
func Run(
	ctx context.Context,
	root string,
	specs []verify.CheckSpec,
	tools []discovery.ToolStatus,
	allowNetwork bool,
) ([]provenance.VerificationResult, map[string]provenance.Status) {
	broker, err := approval.NewFileStore(approval.DefaultStorePath(root)).Load()
	if err != nil {
		// Approval status is an enrichment, not a hard dependency; fall back
		// to an empty broker if the store is missing or unreadable.
		broker = approval.NewBroker()
	}

	results := make([]provenance.VerificationResult, len(specs))
	var approvalStatus map[string]provenance.Status
	var runnable []verify.CheckSpec
	var runnableIdx []int
	for i, s := range specs {
		class, reason := discovery.ClassifyCommand(s.Command)
		if class == provenance.ClassMutating || class == provenance.ClassDestructive || class == provenance.ClassApprovalRequired {
			results[i] = provenance.VerificationResult{
				Name:     s.Name,
				Category: s.Category,
				Status:   provenance.StatusApprovalRequired,
				Reason:   reason,
			}
			if approvalStatus == nil {
				approvalStatus = make(map[string]provenance.Status, len(specs))
			}
			approvalStatus[s.Name] = broker.DryRunCheck(approval.Scope{Action: s.Name})
			continue
		}
		if s.Dir == "" {
			s.Dir = root
		}
		runnable = append(runnable, s)
		runnableIdx = append(runnableIdx, i)
	}

	for i, r := range verify.Run(ctx, runnable, tools, allowNetwork) {
		results[runnableIdx[i]] = r
	}
	return results, approvalStatus
}
