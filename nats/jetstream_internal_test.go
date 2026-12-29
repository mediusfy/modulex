package nats

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"

	"github.com/mediusfy/modulex"
)

// TestIsTerminalFetchError locks in the fix for M3: durableConsumeLoop must
// recognize a connection-closed or consumer-gone error as terminal (stop
// retrying immediately) rather than retrying forever, while a generic
// transient error must NOT be treated as terminal (it should instead go
// through the backoff-and-retry path).
func TestIsTerminalFetchError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"connection closed is terminal", nats.ErrConnectionClosed, true},
		{"consumer not found is terminal", nats.ErrConsumerNotFound, true},
		{"consumer deleted is terminal", nats.ErrConsumerDeleted, true},
		{"bad subscription is terminal", nats.ErrBadSubscription, true},
		{"subscription closed is terminal", nats.ErrSubscriptionClosed, true},
		{"no responders is not terminal (transient leader election must not end the subscription)", nats.ErrNoResponders, false},
		{"wrapped connection closed is terminal", fmt.Errorf("fetch failed: %w", nats.ErrConnectionClosed), true},
		{"literal consumer not found string is terminal", errors.New("consumer not found"), true},
		{"literal consumer deleted string is terminal", errors.New("consumer deleted"), true},
		{"generic transient error is not terminal", errors.New("temporary network blip"), false},
		{"nats timeout is not terminal (handled separately)", nats.ErrTimeout, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matched, _ := isTerminalFetchErrorMatch(tt.err)
			assert.Equal(t, tt.want, matched)
		})
	}
}

// TestNextDurableFetchBackoff locks in the fix for M3: the retry delay after
// a non-terminal, non-timeout Fetch error must grow (so the loop does not
// hot-spin retrying as fast as possible) and must be capped at
// maxDurableFetchBackoff (so it does not grow unboundedly either).
func TestNextDurableFetchBackoff(t *testing.T) {
	tests := []struct {
		name  string
		start time.Duration
		steps int
	}{
		{name: "grows monotonically and caps from initial backoff", start: initialDurableFetchBackoff, steps: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backoff := tt.start
			seen := []time.Duration{backoff}
			for i := 0; i < tt.steps; i++ {
				backoff = nextDurableFetchBackoff(backoff)
				seen = append(seen, backoff)
			}

			for i := 1; i < len(seen); i++ {
				assert.GreaterOrEqual(t, seen[i], seen[i-1], "backoff must never shrink")
			}
			assert.Equal(t, maxDurableFetchBackoff, seen[len(seen)-1], "backoff must eventually cap at maxDurableFetchBackoff")
			assert.LessOrEqual(t, seen[1], maxDurableFetchBackoff)
		})
	}
}

// TestJetStreamEventBus_NakDelay locks in the fix for M4: the delay passed
// to msg.NakWithDelay must grow with the message's delivery count (starting
// at the configured AckWait) instead of nacking immediately, and must be
// capped at maxDurableNakDelay.
func TestJetStreamEventBus_NakDelay(t *testing.T) {
	tests := []struct {
		name          string
		deliveryCount int
		want          time.Duration
	}{
		{"deliveryCount < 1 must be treated as 1", 0, 1 * time.Second},
		{"first delivery", 1, 1 * time.Second},
		{"second delivery", 2, 2 * time.Second},
		{"third delivery", 3, 4 * time.Second},
		{"fourth delivery", 4, 8 * time.Second},
		// A very large delivery count must still cap at maxDurableNakDelay,
		// rather than overflowing time.Duration via repeated doubling.
		{"very large delivery count caps at maxDurableNakDelay", 1000, maxDurableNakDelay},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := &JetStreamEventBus{durableAckWait: 1 * time.Second}
			assert.Equal(t, tt.want, j.nakDelay(tt.deliveryCount))
		})
	}
}

type stubConsumerInfoJS struct {
	nats.JetStreamContext
	err error
}

func (s stubConsumerInfoJS) ConsumerInfo(_, _ string, _ ...nats.JSOpt) (*nats.ConsumerInfo, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &nats.ConsumerInfo{}, nil
}

// TestJetStreamEventBus_IsDurableConsumerGone verifies how durableConsumeLoop
// disambiguates nats.ErrNoResponders from sub.Fetch: only an explicit
// ErrConsumerNotFound or ErrStreamNotFound from ConsumerInfo is treated as
// terminal (consumer deleted), whereas a live consumer or a transient lookup
// failure (such as another ErrNoResponders or timeout during a JetStream RAFT
// leader election) returns false so the consume loop backs off and retries.
func TestJetStreamEventBus_IsDurableConsumerGone(t *testing.T) {
	tests := []struct {
		name string
		js   nats.JetStreamContext
		str  string
		want bool
	}{
		{"nil JetStreamContext is not terminal", nil, "EVENTS", false},
		{"empty stream is not terminal", stubConsumerInfoJS{err: nats.ErrConsumerNotFound}, "", false},
		{"consumer still exists is not terminal", stubConsumerInfoJS{err: nil}, "EVENTS", false},
		{"consumer not found is terminal", stubConsumerInfoJS{err: nats.ErrConsumerNotFound}, "EVENTS", true},
		{"stream not found is terminal", stubConsumerInfoJS{err: nats.ErrStreamNotFound}, "EVENTS", true},
		{"no responders during leader election is not terminal", stubConsumerInfoJS{err: nats.ErrNoResponders}, "EVENTS", false},
		{"timeout during leader election is not terminal", stubConsumerInfoJS{err: nats.ErrTimeout}, "EVENTS", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := &JetStreamEventBus{
				js:               tt.js,
				durableFetchWait: 100 * time.Millisecond,
			}
			assert.Equal(t, tt.want, j.isDurableConsumerGone(context.Background(), tt.str, "c1"))
		})
	}
}

// TestJetStreamEventBusCloseRetryAfterTimeoutStillWaits locks in the fix for
// #187: Close must mark the bus closed only after its wait has actually
// completed. A Close whose ctx expired while a durable pull loop was still
// running must not leave the bus looking closed, otherwise the retry that a
// caller makes with a fresh context returns nil immediately while the
// handler is still in flight.
func TestJetStreamEventBusCloseRetryAfterTimeoutStillWaits(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "retried close keeps waiting while a durable loop is still running",
			run: func(t *testing.T) {
				j := &JetStreamEventBus{}
				j.durableWG.Add(1)

				timedOut, cancel := context.WithCancel(context.Background())
				cancel()

				err := j.Close(timedOut)
				assert.ErrorIs(t, err, context.Canceled, "first Close must report the timeout")

				// The retry must report the same timeout, not nil: the pull
				// loop has not returned yet.
				err = j.Close(timedOut)
				assert.ErrorIs(t, err, context.Canceled,
					"retried Close must not report the bus closed while a handler is still running")

				// Once the loop really exits, a retry with a live context
				// succeeds and the bus is then closed for good.
				j.durableWG.Done()
				assert.NoError(t, j.Close(context.Background()), "Close after the loop exited must succeed")

				j.mu.Lock()
				closed := j.closed
				j.mu.Unlock()
				assert.True(t, closed, "closed must be set once Close completed its wait")

				assert.NoError(t, j.Close(timedOut), "Close on a fully closed bus must be a no-op")
			},
		},
		{
			name: "close rejects new durable subscriptions from the moment it starts",
			run: func(t *testing.T) {
				j := &JetStreamEventBus{}
				j.durableWG.Add(1)
				t.Cleanup(j.durableWG.Done)

				timedOut, cancel := context.WithCancel(context.Background())
				cancel()
				_ = j.Close(timedOut)

				handler := func(context.Context, modulex.DurableMessage) modulex.AckDecision {
					return modulex.Ack
				}
				err := j.SubscribeDurable(context.Background(), "topic", handler, modulex.WithConsumerName("c1"))
				assert.ErrorContains(t, err, "event bus is closed",
					"SubscribeDurable must be rejected while Close is in progress")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}
