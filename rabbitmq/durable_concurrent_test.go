package rabbitmq_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	rabbitadapter "github.com/mediusfy/modulex/rabbitmq"
	"github.com/mediusfy/modulex/workerpool"
)

func TestSubscribeDurableWithOptions_RejectsInvalidCalls(t *testing.T) {
	ok := func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack }
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name    string
		ctx     context.Context
		opts    []rabbitadapter.Option
		handler modulex.DurableHandler
		workers workerpool.Options
		subOpts []modulex.DurableSubscribeOption
		want    error
	}{
		{
			name:    "nil handler",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			workers: workerpool.Options{Workers: 1},
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    modulex.ErrHandlerNil,
		},
		{
			name:    "invalid worker options",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    workerpool.ErrInvalidOptions,
		},
		{
			name:    "cancelled context",
			ctx:     cancelled,
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			workers: workerpool.Options{Workers: 1},
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    context.Canceled,
		},
		{
			name:    "missing consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			workers: workerpool.Options{Workers: 1},
			want:    rabbitadapter.ErrConsumerNameRequired,
		},
		{
			name:    "invalid consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			workers: workerpool.Options{Workers: 1},
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("a.b")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "no exchange",
			handler: ok,
			workers: workerpool.Options{Workers: 1},
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    rabbitadapter.ErrExchangeRequired,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			// A nil channel proves each call fails before touching the broker.
			eb := rabbitadapter.NewEventBus(nil, tt.opts...)
			err := eb.SubscribeDurableWithOptions(ctx, "topic", tt.handler, tt.workers, tt.subOpts...)
			require.ErrorIs(t, err, tt.want)
		})
	}
}

func TestSubscribeDurableWithOptions_RunsHandlersConcurrently(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t)
	f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	const workers = 4
	var running, peak atomic.Int32
	release := make(chan struct{})
	var done atomic.Int32
	require.NoError(t, eb.SubscribeDurableWithOptions(ctx, f.topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		done.Add(1)
		return modulex.Ack
	}, workerpool.Options{Workers: workers, QueueCapacity: workers}, modulex.WithConsumerName("svc")))

	for i := range workers * 2 {
		require.NoError(t, eb.Publish(ctx, f.topic, fmt.Appendf(nil, "m%d", i)))
	}
	require.Eventually(t, func() bool { return running.Load() == workers }, durableWait, 10*time.Millisecond,
		"want %d handlers running at once", workers)
	close(release)
	require.Eventually(t, func() bool { return done.Load() == workers*2 }, durableWait, 10*time.Millisecond)
	assert.Equal(t, int32(workers), peak.Load(), "pool must never exceed Workers")
}

func TestSubscribeDurableWithOptions_AckDecisions(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t, rabbitadapter.WithDurableMaxDeliver(3))
	f.queue(t, f.topic+".svc")
	dlq := f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	acked := make(chan modulex.DurableMessage, 8)
	require.NoError(t, eb.SubscribeDurableWithOptions(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		switch string(m.Payload) {
		case "retry-once":
			if m.DeliveryCount == 1 {
				return modulex.Nack
			}
		case "dead":
			return modulex.DeadLetter
		case "panic":
			panic("boom")
		}
		acked <- m
		return modulex.Ack
	}, workerpool.Options{Workers: 3, QueueCapacity: 1}, modulex.WithConsumerName("svc")))

	for _, p := range []string{"retry-once", "dead", "panic"} {
		require.NoError(t, eb.Publish(ctx, f.topic, []byte(p)))
	}

	select {
	case m := <-acked:
		assert.Equal(t, []byte("retry-once"), m.Payload)
		assert.Equal(t, 2, m.DeliveryCount)
		assert.True(t, m.Redelivered)
	case <-ctx.Done():
		t.Fatal("nacked message was not redelivered")
	}
	got := map[string]bool{string(f.getOne(t, dlq)): true, string(f.getOne(t, dlq)): true}
	assert.Equal(t, map[string]bool{"dead": true, "panic": true}, got,
		"DeadLetter and a handler that keeps panicking must both reach the dead-letter queue")
}

func TestSubscribeDurableWithOptions_HandsBackUnstartedOnCancel(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t)
	queue := f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()
	subCtx, subCancel := context.WithCancel(ctx)

	started := make(chan string, 4)
	release := make(chan struct{})
	require.NoError(t, eb.SubscribeDurableWithOptions(subCtx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		started <- string(m.Payload)
		<-release
		return modulex.Ack
	}, workerpool.Options{Workers: 1, QueueCapacity: 2}, modulex.WithConsumerName("svc")))

	for _, p := range []string{"a", "b", "c"} {
		require.NoError(t, eb.Publish(ctx, f.topic, []byte(p)))
	}
	first := <-started
	// With a prefetch of 3, the other two messages are delivered and wait
	// in the pool behind the running handler.
	require.Eventually(t, func() bool {
		ch, err := f.conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		return err == nil && q.Messages == 0
	}, durableWait, 20*time.Millisecond, "all three messages should be delivered to the subscription")

	subCancel()
	// Unstarted messages go back to the queue while the first handler is
	// still running: they must not wait for it, or for the channel to close.
	got := map[string]bool{string(f.getOne(t, queue)): true, string(f.getOne(t, queue)): true}
	close(release)
	want := map[string]bool{"a": true, "b": true, "c": true}
	delete(want, first)
	assert.Equal(t, want, got)
	select {
	case p := <-started:
		t.Fatalf("handler started for %q after the subscription ended", p)
	default:
	}
	require.NoError(t, eb.Close(ctx))
}

func TestSubscribeDurableWithOptions_CloseHandsBackQueuedAndWaitsForRunning(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t)
	queue := f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	started := make(chan string, 4)
	release := make(chan struct{})
	var finished atomic.Bool
	require.NoError(t, eb.SubscribeDurableWithOptions(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		started <- string(m.Payload)
		<-release
		finished.Store(true)
		return modulex.Ack
	}, workerpool.Options{Workers: 1, QueueCapacity: 1}, modulex.WithConsumerName("svc")))

	for _, p := range []string{"a", "b"} {
		require.NoError(t, eb.Publish(ctx, f.topic, []byte(p)))
	}
	first := <-started

	closed := make(chan error, 1)
	go func() { closed <- eb.Close(ctx) }()
	// The queued message comes back while the running handler still holds
	// Close open.
	queued := string(f.getOne(t, queue))
	assert.ElementsMatch(t, []string{"a", "b"}, []string{first, queued})
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a handler was still running", err)
	default:
	}

	close(release)
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("Close did not return after the running handler finished")
	}
	assert.True(t, finished.Load(), "Close must wait for the running handler")
}
