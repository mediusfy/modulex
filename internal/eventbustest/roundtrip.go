package eventbustest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
)

func RunPublishSubscribeTests(t *testing.T, newBus func() modulex.EventBus, topic string, timeout time.Duration) {
	t.Helper()

	tests := []struct {
		name       string
		payloads   [][]byte
		handlerErr error
	}{
		{
			name:     "single message round-trip",
			payloads: [][]byte{[]byte("hello")},
		},
		{
			name:     "multiple messages round-trip",
			payloads: [][]byte{[]byte("first"), []byte("second")},
		},
		{
			name:       "handler error is tolerated",
			payloads:   [][]byte{[]byte("payload")},
			handlerErr: errHandlerFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eb := newBus()
			t.Cleanup(func() { _ = eb.Close(context.Background()) })
			runPublishSubscribeCase(t, eb, topic, timeout, tt.payloads, tt.handlerErr)
		})
	}
}

func runPublishSubscribeCase(t *testing.T, eb modulex.EventBus, topic string, timeout time.Duration, payloads [][]byte, handlerErr error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	received := make(chan []byte, len(payloads))
	var handlerOnce sync.Once
	handlerInvoked := make(chan struct{})

	err := eb.Subscribe(ctx, topic, func(_ context.Context, data []byte) error {
		handlerOnce.Do(func() { close(handlerInvoked) })
		received <- data
		return handlerErr
	})
	require.NoError(t, err)

	for _, p := range payloads {
		require.NoError(t, eb.Publish(ctx, topic, p))
	}

	select {
	case <-handlerInvoked:
	case <-ctx.Done():
		t.Fatal("timed out waiting for handler invocation")
	}

	for _, want := range payloads {
		select {
		case got := <-received:
			assert.Equal(t, want, got)
		case <-ctx.Done():
			t.Fatal("timed out waiting for message")
		}
	}
}
