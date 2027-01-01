package handlerpanic

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
)

func TestRecoverDurable(t *testing.T) {
	tests := []struct {
		name         string
		call         func() modulex.AckDecision
		wantDecision modulex.AckDecision
		wantPanicErr bool
	}{
		{
			name:         "returns decision when no panic",
			call:         func() modulex.AckDecision { return modulex.Ack },
			wantDecision: modulex.Ack,
		},
		{
			name:         "recovers panic into Nack and ErrHandlerPanic",
			call:         func() modulex.AckDecision { panic("boom") },
			wantDecision: modulex.Nack,
			wantPanicErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision, err := RecoverDurable(tt.call)
			assert.Equal(t, tt.wantDecision, decision)
			if tt.wantPanicErr {
				require.ErrorIs(t, err, ErrHandlerPanic)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
