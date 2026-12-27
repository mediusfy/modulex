package rabbitmq_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	rabbitadapter "github.com/mediusfy/modulex/rabbitmq"
)

const durableWait = 10 * time.Second

// durableFixture is one broker connection, a unique exchange and topic, and
// cleanup that deletes the queues the test names.
type durableFixture struct {
	conn     *amqp.Connection
	exchange string
	topic    string
}

func newDurableFixture(t *testing.T) *durableFixture {
	t.Helper()
	conn, _ := connectRabbitMQ(t)
	id := time.Now().UnixNano()
	f := &durableFixture{conn: conn, exchange: fmt.Sprintf("test.exchange.%d", id), topic: fmt.Sprintf("test.durable.%d", id)}
	t.Cleanup(func() {
		ch, err := conn.Channel()
		if err != nil {
			return
		}
		defer func() { _ = ch.Close() }()
		_ = ch.ExchangeDelete(f.exchange, false, false)
	})
	return f
}

// bus returns an EventBus on its own channel, closed at test cleanup before
// the channel.
func (f *durableFixture) bus(t *testing.T, opts ...rabbitadapter.Option) *rabbitadapter.EventBus {
	t.Helper()
	ch, err := f.conn.Channel()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	opts = append([]rabbitadapter.Option{rabbitadapter.WithExchange(f.exchange), rabbitadapter.WithDurableRetryBackoff(time.Millisecond)}, opts...)
	eb := rabbitadapter.NewEventBus(ch, opts...)
	t.Cleanup(func() { _ = eb.Close(context.Background()) })
	return eb
}

// queue registers queue for deletion at cleanup and returns it.
func (f *durableFixture) queue(t *testing.T, queue string) string {
	t.Helper()
	t.Cleanup(func() {
		ch, err := f.conn.Channel()
		if err != nil {
			return
		}
		defer func() { _ = ch.Close() }()
		_, _ = ch.QueueDelete(queue, false, false, false)
	})
	return queue
}

// getOne polls queue until it holds a message, and returns its body.
func (f *durableFixture) getOne(t *testing.T, queue string) []byte {
	t.Helper()
	ch, err := f.conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	var body []byte
	require.Eventually(t, func() bool {
		d, ok, err := ch.Get(queue, true)
		if err != nil || !ok {
			return false
		}
		body = d.Body
		return true
	}, durableWait, 20*time.Millisecond, "no message in %s", queue)
	return body
}

func TestSubscribeDurable_RejectsInvalidCalls(t *testing.T) {
	ok := func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack }
	tests := []struct {
		name    string
		opts    []rabbitadapter.Option
		handler modulex.DurableHandler
		subOpts []modulex.DurableSubscribeOption
		want    error
	}{
		{
			name:    "nil handler",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    modulex.ErrHandlerNil,
		},
		{
			name:    "missing consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			want:    rabbitadapter.ErrConsumerNameRequired,
		},
		{
			name:    "dot in consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("created.billing")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "whitespace in consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName(" svc ")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "tab in consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("bill\ting")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "unicode space in consumer name",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("bill\u00a0ing")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "queue name ends with dead-letter suffix",
			opts:    []rabbitadapter.Option{rabbitadapter.WithExchange("x"), rabbitadapter.WithDurableDeadLetterSuffix("-dead")},
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("billing-dead")},
			want:    rabbitadapter.ErrInvalidConsumerName,
		},
		{
			name:    "no exchange",
			handler: ok,
			subOpts: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")},
			want:    rabbitadapter.ErrExchangeRequired,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil channel proves each call fails before touching the broker.
			eb := rabbitadapter.NewEventBus(nil, tt.opts...)
			err := eb.SubscribeDurable(context.Background(), "topic", tt.handler, tt.subOpts...)
			require.ErrorIs(t, err, tt.want)
		})
	}
}

func TestSubscribeDurable_AckDeliversOnce(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t)
	f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	got := make(chan modulex.DurableMessage, 4)
	require.NoError(t, eb.SubscribeDurable(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		got <- m
		return modulex.Ack
	}, modulex.WithConsumerName("svc")))
	require.NoError(t, eb.Publish(ctx, f.topic, []byte("hello")))

	select {
	case m := <-got:
		assert.Equal(t, []byte("hello"), m.Payload)
		assert.Equal(t, 1, m.DeliveryCount)
		assert.False(t, m.Redelivered)
	case <-ctx.Done():
		t.Fatal("message not delivered")
	}
	select {
	case m := <-got:
		t.Fatalf("acked message delivered again: %+v", m)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSubscribeDurable_FailedMessagesReachDeadLetterQueue(t *testing.T) {
	tests := []struct {
		name       string
		decide     func(n int) modulex.AckDecision
		wantCounts []int
	}{
		{
			name:       "nack until max deliver",
			decide:     func(int) modulex.AckDecision { return modulex.Nack },
			wantCounts: []int{1, 2, 3},
		},
		{
			name:       "dead letter at once",
			decide:     func(int) modulex.AckDecision { return modulex.DeadLetter },
			wantCounts: []int{1},
		},
		{
			name: "panic counts as nack",
			decide: func(int) modulex.AckDecision {
				panic("boom")
			},
			wantCounts: []int{1, 2, 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDurableFixture(t)
			eb := f.bus(t, rabbitadapter.WithDurableMaxDeliver(3))
			f.queue(t, f.topic+".svc")
			dlq := f.queue(t, f.topic+".svc.dlq")
			ctx, cancel := context.WithTimeout(context.Background(), durableWait)
			defer cancel()

			var mu sync.Mutex
			var counts []int
			require.NoError(t, eb.SubscribeDurable(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
				mu.Lock()
				counts = append(counts, m.DeliveryCount)
				n := len(counts)
				mu.Unlock()
				return tt.decide(n)
			}, modulex.WithConsumerName("svc")))
			require.NoError(t, eb.Publish(ctx, f.topic, []byte("poison")))

			assert.Equal(t, []byte("poison"), f.getOne(t, dlq))
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantCounts, counts)
		})
	}
}

func TestSubscribeDurable_ConsumerNames(t *testing.T) {
	f := newDurableFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()
	for _, name := range []string{"a", "b"} {
		f.queue(t, f.topic+"."+name)
		f.queue(t, f.topic+"."+name+".dlq")
	}

	// Two subscriptions share "a" and one uses "b": "b" sees every message
	// and the two "a" subscriptions split them.
	var a1, a2, b atomic.Int32
	counter := func(c *atomic.Int32) modulex.DurableHandler {
		return func(context.Context, modulex.DurableMessage) modulex.AckDecision {
			c.Add(1)
			return modulex.Ack
		}
	}
	require.NoError(t, f.bus(t).SubscribeDurable(ctx, f.topic, counter(&a1), modulex.WithConsumerName("a")))
	require.NoError(t, f.bus(t).SubscribeDurable(ctx, f.topic, counter(&a2), modulex.WithConsumerName("a")))
	require.NoError(t, f.bus(t).SubscribeDurable(ctx, f.topic, counter(&b), modulex.WithConsumerName("b")))

	pub := f.bus(t)
	const n = 20
	for i := range n {
		require.NoError(t, pub.Publish(ctx, f.topic, fmt.Appendf(nil, "m%d", i)))
	}
	require.Eventually(t, func() bool {
		return b.Load() == n && a1.Load()+a2.Load() == n
	}, durableWait, 20*time.Millisecond)
	assert.Positive(t, a1.Load())
	assert.Positive(t, a2.Load())
}

func TestSubscribeDurable_ResumesAfterRestart(t *testing.T) {
	f := newDurableFixture(t)
	f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	// The first subscription creates the queue and stops.
	first := f.bus(t)
	require.NoError(t, first.SubscribeDurable(ctx, f.topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		return modulex.Ack
	}, modulex.WithConsumerName("svc")))
	require.NoError(t, first.Close(ctx))

	// Published while nobody consumes, so the queue must keep it.
	pub := f.bus(t)
	require.NoError(t, pub.Publish(ctx, f.topic, []byte("while down")))

	got := make(chan []byte, 1)
	require.NoError(t, f.bus(t).SubscribeDurable(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		got <- m.Payload
		return modulex.Ack
	}, modulex.WithConsumerName("svc")))
	select {
	case p := <-got:
		assert.Equal(t, []byte("while down"), p)
	case <-ctx.Done():
		t.Fatal("message published while stopped was not delivered after restart")
	}
}

func TestSubscribeDurable_PlainSubscribeStillWorksWithExchange(t *testing.T) {
	f := newDurableFixture(t)
	f.queue(t, f.topic)
	f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	plain := make(chan []byte, 1)
	durable := make(chan []byte, 1)
	require.NoError(t, f.bus(t).Subscribe(ctx, f.topic, func(_ context.Context, p []byte) error {
		plain <- p
		return nil
	}))
	require.NoError(t, f.bus(t).SubscribeDurable(ctx, f.topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		durable <- m.Payload
		return modulex.Ack
	}, modulex.WithConsumerName("svc")))
	require.NoError(t, f.bus(t).PublishBatch(ctx, f.topic, [][]byte{[]byte("both")}))

	for name, c := range map[string]chan []byte{"plain": plain, "durable": durable} {
		select {
		case p := <-c:
			assert.Equal(t, []byte("both"), p, name)
		case <-ctx.Done():
			t.Fatalf("%s subscriber got nothing", name)
		}
	}
}

func TestSubscribeDurable_EmptyDeadLetterSuffixDropsMessage(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t, rabbitadapter.WithDurableDeadLetterSuffix(""))
	queue := f.queue(t, f.topic+".svc")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	calls := make(chan struct{}, 4)
	require.NoError(t, eb.SubscribeDurable(ctx, f.topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		calls <- struct{}{}
		return modulex.DeadLetter
	}, modulex.WithConsumerName("svc")))
	require.NoError(t, eb.Publish(ctx, f.topic, []byte("drop me")))
	<-calls
	require.NoError(t, eb.Close(ctx))

	ch, err := f.conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	_, err = ch.QueueDeclarePassive(f.topic+".svc.dlq", true, false, false, false, nil)
	require.Error(t, err, "no dead-letter queue is declared with an empty suffix")

	ch2, err := f.conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch2.Close() }()
	q, err := ch2.QueueDeclarePassive(queue, true, false, false, false, nil)
	require.NoError(t, err)
	assert.Zero(t, q.Messages, "dropped message must not stay in the queue")
	assert.Len(t, calls, 0, "dropped message must not be redelivered")
}

func TestSubscribeDurable_CloseCutsBackoffShortAndRequeues(t *testing.T) {
	f := newDurableFixture(t)
	eb := f.bus(t, rabbitadapter.WithDurableRetryBackoff(30*time.Second))
	queue := f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()

	delivered := make(chan struct{}, 1)
	require.NoError(t, eb.SubscribeDurable(ctx, f.topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		delivered <- struct{}{}
		return modulex.Nack
	}, modulex.WithConsumerName("svc")))
	require.NoError(t, eb.Publish(ctx, f.topic, []byte("retry later")))
	<-delivered

	start := time.Now()
	closeCtx, closeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer closeCancel()
	require.NoError(t, eb.Close(closeCtx))
	assert.Less(t, time.Since(start), 5*time.Second, "Close waited out the retry backoff")

	assert.Equal(t, []byte("retry later"), f.getOne(t, queue), "message held in backoff must be requeued, not lost")
}

func TestSubscribeDurable_ChangedQueueArgumentsGiveActionableError(t *testing.T) {
	f := newDurableFixture(t)
	f.queue(t, f.topic+".svc")
	f.queue(t, f.topic+".svc.dlq")
	ctx, cancel := context.WithTimeout(context.Background(), durableWait)
	defer cancel()
	ack := func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack }

	first := f.bus(t, rabbitadapter.WithDurableMaxDeliver(3))
	require.NoError(t, first.SubscribeDurable(ctx, f.topic, ack, modulex.WithConsumerName("svc")))

	err := f.bus(t, rabbitadapter.WithDurableMaxDeliver(4)).SubscribeDurable(ctx, f.topic, ack, modulex.WithConsumerName("svc"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists with other arguments")
}
