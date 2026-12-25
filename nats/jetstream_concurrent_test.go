package nats_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/eventbustest"
	natsadapter "github.com/mediusfy/modulex/nats"
	"github.com/mediusfy/modulex/workerpool"
)

// subscribeConcurrent subscribes with a worker pool, a consumer name and a
// cancel-at-cleanup context.
func subscribeConcurrent(t *testing.T, eb *natsadapter.JetStreamEventBus, topic, consumer string, opts workerpool.Options, h modulex.DurableHandler) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, eb.SubscribeDurableWithOptions(ctx, topic, h, opts, modulex.WithConsumerName(consumer)))
	return cancel
}

// waitAckFloor waits until consumer has acknowledged n stream messages.
func waitAckFloor(t *testing.T, js nats.JetStreamContext, topic, consumer string, n int) {
	t.Helper()
	stream, err := js.StreamNameBySubject(topic)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(stream, consumer)
		return err == nil && info.AckFloor.Stream >= uint64(n)
	}, 15*time.Second, 50*time.Millisecond)
}

func TestJetStreamEventBus_SubscribeDurableWithOptions_Rejects(t *testing.T) {
	js := newJetStream(t)
	eb := newDurableBus(t, js)
	topic := durableTestSubject(t, js)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		handler modulex.DurableHandler
		opts    workerpool.Options
		durable []modulex.DurableSubscribeOption
		wantErr error
	}{
		{name: "nil handler", ctx: context.Background(), opts: workerpool.Options{Workers: 1},
			durable: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")}, wantErr: modulex.ErrHandlerNil},
		{name: "zero workers", ctx: context.Background(), handler: ackHandler,
			durable: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")}, wantErr: workerpool.ErrInvalidOptions},
		{name: "negative queue", ctx: context.Background(), handler: ackHandler, opts: workerpool.Options{Workers: 1, QueueCapacity: -1},
			durable: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")}, wantErr: workerpool.ErrInvalidOptions},
		{name: "missing consumer name", ctx: context.Background(), handler: ackHandler, opts: workerpool.Options{Workers: 1},
			wantErr: natsadapter.ErrDurableConsumerNameRequired},
		{name: "cancelled context", ctx: cancelled, handler: ackHandler, opts: workerpool.Options{Workers: 1},
			durable: []modulex.DurableSubscribeOption{modulex.WithConsumerName("c")}, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := eb.SubscribeDurableWithOptions(tt.ctx, topic, tt.handler, tt.opts, tt.durable...)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}

	t.Run("closed bus", func(t *testing.T) {
		closed := natsadapter.NewJetStreamEventBus(js)
		require.NoError(t, closed.Close(context.Background()))
		err := closed.SubscribeDurableWithOptions(context.Background(), topic, ackHandler, workerpool.Options{Workers: 1}, modulex.WithConsumerName("c"))
		require.ErrorIs(t, err, modulex.ErrEventBusClosed)
	})
}

// Handlers of one subscription run in parallel, up to Workers at once, and
// every message is acknowledged once its handler returns.
func TestJetStreamEventBus_SubscribeDurableWithOptions_RunsHandlersConcurrently(t *testing.T) {
	const workers = 3
	js := newJetStream(t)
	topic := durableTestSubject(t, js)
	eb := newDurableBus(t, js, natsadapter.WithDurableBatchSize(workers*2), natsadapter.WithDurableFetchWait(200*time.Millisecond))
	for i := range workers * 2 {
		require.NoError(t, eb.Publish(context.Background(), topic, []byte(fmt.Sprint(i))))
	}

	var (
		running, peak atomic.Int32
		allIn         = make(chan struct{})
		once          sync.Once
	)
	subscribeConcurrent(t, eb, topic, "parallel", workerpool.Options{Workers: workers}, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n == workers {
			once.Do(func() { close(allIn) })
		}
		select {
		case <-allIn:
		case <-time.After(5 * time.Second):
		}
		return modulex.Ack
	})

	recvMsg(t, allIn, "all workers to be busy at once")
	waitAckFloor(t, js, topic, "parallel", workers*2)
	assert.Equal(t, int32(workers), peak.Load(), "more handlers ran at once than Workers allows")
}

// Ack decisions keep their meaning in concurrent mode: a nacked message is
// redelivered and a dead-lettered one is republished and not redelivered.
func TestJetStreamEventBus_SubscribeDurableWithOptions_AckDecisions(t *testing.T) {
	js := newJetStream(t)
	topic := durableTestSubject(t, js)
	eb := newDurableBus(t, js, natsadapter.WithDurableAckWait(200*time.Millisecond), natsadapter.WithDurableFetchWait(100*time.Millisecond))
	require.NoError(t, eb.Publish(context.Background(), topic, []byte("retry")))
	require.NoError(t, eb.Publish(context.Background(), topic, []byte("dead")))

	got := make(chan string, 16)
	subscribeConcurrent(t, eb, topic, "decisions", workerpool.Options{Workers: 2}, func(_ context.Context, dm modulex.DurableMessage) modulex.AckDecision {
		got <- fmt.Sprintf("%s#%d", dm.Payload, dm.DeliveryCount)
		switch {
		case string(dm.Payload) == "dead":
			return modulex.DeadLetter
		case dm.DeliveryCount == 1:
			return modulex.Nack
		default:
			return modulex.Ack
		}
	})

	want := map[string]bool{"retry#1": true, "retry#2": true, "dead#1": true}
	deadline := time.After(10 * time.Second)
	for len(want) > 0 {
		select {
		case s := <-got:
			assert.True(t, want[s], "unexpected delivery %s", s)
			delete(want, s)
		case <-deadline:
			t.Fatalf("missing deliveries %v", want)
		}
	}
	expectNoMsg(t, got, 500*time.Millisecond, "delivery after resolution")
	assert.Equal(t, []byte("dead"), fetchAndAck(t, js, topic+".DEAD", "dl", 2*time.Second).Data)
}

// Messages fetched while every worker is busy wait in the batch without
// being redelivered, however long they wait: each handler outlives AckWait,
// and the last queued message waits several AckWait periods.
func TestJetStreamEventBus_SubscribeDurableWithOptions_NoRedeliveryWhileQueued(t *testing.T) {
	const ackWait = 500 * time.Millisecond
	tests := []struct {
		name     string
		workers  int
		payloads []string
	}{
		{name: "one worker, two messages queued behind it", workers: 1, payloads: []string{"a", "b", "c"}},
		{name: "two workers, two messages queued behind them", workers: 2, payloads: []string{"a", "b", "c", "d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			js := newJetStream(t)
			topic := durableTestSubject(t, js)
			eb := newDurableBus(t, js, natsadapter.WithDurableAckWait(ackWait), natsadapter.WithDurableBatchSize(len(tt.payloads)))
			for _, p := range tt.payloads {
				require.NoError(t, eb.Publish(context.Background(), topic, []byte(p)))
			}

			var (
				mu   sync.Mutex
				seen []string
			)
			handler := func(_ context.Context, dm modulex.DurableMessage) modulex.AckDecision {
				mu.Lock()
				seen = append(seen, fmt.Sprintf("%s#%d", dm.Payload, dm.DeliveryCount))
				mu.Unlock()
				time.Sleep(3 * ackWait / 2)
				return modulex.Ack
			}
			subscribeConcurrent(t, eb, topic, "queued", workerpool.Options{Workers: tt.workers}, handler)
			// A competing loop gives an expired message somewhere to go.
			subscribeDurable(t, eb, topic, "queued", handler)

			waitAckFloor(t, js, topic, "queued", len(tt.payloads))
			time.Sleep(2 * ackWait)

			stream, err := js.StreamNameBySubject(topic)
			require.NoError(t, err)
			info, err := js.ConsumerInfo(stream, "queued")
			require.NoError(t, err)
			assert.Zero(t, info.NumRedelivered, "messages were redelivered while still owned")
			mu.Lock()
			defer mu.Unlock()
			for _, s := range seen {
				assert.True(t, strings.HasSuffix(s, "#1"), "redelivered: %v", seen)
			}
			assert.Len(t, seen, len(tt.payloads))
		})
	}
}

// When the subscription ends, messages whose handlers never started go back
// to the server at once, and Close waits for the handler still running.
func TestJetStreamEventBus_SubscribeDurableWithOptions_HandsBackOnCancel(t *testing.T) {
	const ackWait = 5 * time.Second
	js := newJetStream(t)
	topic := durableTestSubject(t, js)
	eb := newDurableBus(t, js, natsadapter.WithDurableAckWait(ackWait), natsadapter.WithDurableBatchSize(3))
	for _, p := range []string{"a", "b", "c"} {
		require.NoError(t, eb.Publish(context.Background(), topic, []byte(p)))
	}

	started := make(chan string, 3)
	var finished atomic.Bool
	cancelFirst := subscribeConcurrent(t, eb, topic, "handback", workerpool.Options{Workers: 1, QueueCapacity: 1},
		func(ctx context.Context, dm modulex.DurableMessage) modulex.AckDecision {
			started <- string(dm.Payload)
			<-ctx.Done()
			time.Sleep(ackWait / 10)
			finished.Store(true)
			return modulex.Ack
		})
	first := recvMsg(t, started, "first handler to start")
	cancelFirst()

	got := make(chan string, 8)
	eb2 := newDurableBus(t, js, natsadapter.WithDurableAckWait(ackWait))
	subscribeDurable(t, eb2, topic, "handback", func(_ context.Context, dm modulex.DurableMessage) modulex.AckDecision {
		got <- string(dm.Payload)
		return modulex.Ack
	})

	want := map[string]bool{"a": true, "b": true, "c": true}
	delete(want, first)
	deadline := time.After(ackWait / 2)
	for len(want) > 0 {
		select {
		case p := <-got:
			delete(want, p)
		case <-deadline:
			t.Fatalf("messages %v were not handed back before AckWait", want)
		}
	}
	expectNoMsg(t, started, 50*time.Millisecond, "second handler start on the cancelled subscription")

	closeWithin(t, eb, 5*time.Second, "Close must not time out while a handler is in flight")
	assert.True(t, finished.Load(), "Close must wait for the running handler")
}

// A batch size below the worker count is allowed but logged, since such a
// subscription can never keep every worker busy.
func TestJetStreamEventBus_SubscribeDurableWithOptions_WarnsOnSmallBatch(t *testing.T) {
	tests := []struct {
		name      string
		batchSize int
		workers   int
		wantWarn  bool
	}{
		{name: "batch below workers", batchSize: 2, workers: 4, wantWarn: true},
		{name: "batch equal to workers", batchSize: 4, workers: 4},
		{name: "batch above workers", batchSize: 8, workers: 4},
	}
	js := newJetStream(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf eventbustest.SyncBuffer
			eb := newDurableBus(t, js,
				natsadapter.WithJetStreamLogger(slog.New(slog.NewTextHandler(&logBuf, nil))),
				natsadapter.WithDurableBatchSize(tt.batchSize),
			)
			topic := durableTestSubject(t, js)
			subscribeConcurrent(t, eb, topic, "warn", workerpool.Options{Workers: tt.workers}, ackHandler)
			assert.Equal(t, tt.wantWarn, strings.Contains(logBuf.String(), "batch size is below the worker count"), logBuf.String())
		})
	}
}
