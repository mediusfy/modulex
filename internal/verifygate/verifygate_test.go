package verifygate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex/approval"
	"github.com/mediusfy/modulex/discovery"
	"github.com/mediusfy/modulex/provenance"
	"github.com/mediusfy/modulex/verify"
)

func TestRun(t *testing.T) {
	t.Run("gates mutating checks and runs safe checks", func(t *testing.T) {
		root := t.TempDir()
		store := approval.NewFileStore(approval.DefaultStorePath(root))
		broker := approval.NewBroker()
		_, err := broker.Grant(approval.Scope{Action: "fmt-write"}, "tester", time.Minute)
		require.NoError(t, err)
		require.NoError(t, store.Save(broker))

		specs := []verify.CheckSpec{
			{Name: "fmt-write", Command: "gofmt -s -w .", Category: provenance.VerificationFocused},
			{Name: "vet-check", Command: "go vet ./...", Category: provenance.VerificationFocused, RequiredTool: "go"},
		}
		results, approvalStatus := Run(context.Background(), root, specs, []discovery.ToolStatus(nil), false)
		require.Len(t, results, 2)
		require.Equal(t, provenance.StatusApprovalRequired, results[0].Status)
		require.Equal(t, provenance.StatusPass, approvalStatus["fmt-write"])
		require.Equal(t, provenance.StatusUnavailable, results[1].Status)
	})

	t.Run("returns nil approvalStatus when no checks are gated", func(t *testing.T) {
		root := t.TempDir()
		specs := []verify.CheckSpec{
			{Name: "vet-check", Command: "go vet ./...", Category: provenance.VerificationFocused, RequiredTool: "go"},
		}
		results, approvalStatus := Run(context.Background(), root, specs, []discovery.ToolStatus(nil), false)
		require.Len(t, results, 1)
		require.Equal(t, provenance.StatusUnavailable, results[0].Status)
		require.Nil(t, approvalStatus)
	})
}
