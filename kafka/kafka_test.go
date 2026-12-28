package kafka_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/goleak"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/eventbustest"
	"github.com/mediusfy/modulex/kafka"
)

const testTimeout = 20 * time.Second

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// newCluster starts an in-process fake Kafka cluster (franz-go's kfake),
// so the tests need no broker. Topics are created on first use with one
// partition, which keeps ordering assertions deterministic.
func newCluster(t *testing.T) []string {
	t.Helper()
	c, err := kfake.NewCluster(
		kfake.NumBrokers(1),
		kfake.AllowAutoTopicCreation(),
		kfake.DefaultNumPartitions(1),
	)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c.ListenAddrs()
}

func newBus(t *testing.T, seeds []string, opts ...kafka.Option) *kafka.EventBus {
	t.Helper()
	opts = append([]kafka.Option{
		kafka.WithClientOptions(kgo.AllowAutoTopicCreation()),
		kafka.WithDurableRetryBackoff(10 * time.Millisecond),
	}, opts...)
	eb, err := kafka.NewEventBus(seeds, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		assert.NoError(t, eb.Close(ctx))
	})
	return eb
}

// topicName returns a topic unique to the running test.
func topicName(t *testing.T) string {
	return strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
}

// createTopic creates topic (through auto-creation) by writing one empty
// record to it, so that a subscription that starts at "now" does not race
// the topic's creation.
func createTopic(t *testing.T, seeds []string, topic string) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.AllowAutoTopicCreation())
	require.NoError(t, err)
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, cl.ProduceSync(ctx, &kgo.Record{Topic: topic}).FirstErr())
}

func TestNewEventBusRequiresSeeds(t *testing.T) {
	_, err := kafka.NewEventBus(nil)
	require.ErrorIs(t, err, kafka.ErrNoSeeds)
}

func TestPublishSubscribe(t *testing.T) {
	seeds := newCluster(t)
	topic := "orders"
	createTopic(t, seeds, topic)
	eventbustest.RunPublishSubscribeTests(t, func() modulex.EventBus {
		return newBus(t, seeds)
	}, topic, testTimeout)
}

func TestHandlerErrorLogging(t *testing.T) {
	seeds := newCluster(t)
	topic := "logged"
	createTopic(t, seeds, topic)
	eventbustest.RunHandlerErrorLoggingTests(t, func(logger *slog.Logger) modulex.EventBus {
		return newBus(t, seeds, kafka.WithLogger(logger))
	}, topic, testTimeout, testTimeout)
}

func TestSubscribeBroadcastsToEverySubscriber(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	eb := newBus(t, seeds)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := make(chan string, 2)
	for i := range 2 {
		require.NoError(t, eb.Subscribe(ctx, topic, func(_ context.Context, p []byte) error {
			got <- fmt.Sprintf("%d:%s", i, p)
			return nil
		}))
	}
	require.NoError(t, eb.Publish(ctx, topic, []byte("hi")))

	var seen []string
	for range 2 {
		select {
		case s := <-got:
			seen = append(seen, s)
		case <-time.After(testTimeout):
			t.Fatal("timed out waiting for broadcast delivery")
		}
	}
	assert.ElementsMatch(t, []string{"0:hi", "1:hi"}, seen)
}

func TestSubscribeRecoversHandlerPanic(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	var logBuf eventbustest.SyncBuffer
	eb := newBus(t, seeds, kafka.WithLogger(slog.New(slog.NewTextHandler(&logBuf, nil))))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := make(chan string, 2)
	require.NoError(t, eb.Subscribe(ctx, topic, func(_ context.Context, p []byte) error {
		if string(p) == "boom" {
			panic("boom")
		}
		got <- string(p)
		return nil
	}))
	require.NoError(t, eb.Publish(ctx, topic, []byte("boom")))
	require.NoError(t, eb.Publish(ctx, topic, []byte("after")))

	select {
	case s := <-got:
		assert.Equal(t, "after", s)
	case <-time.After(testTimeout):
		t.Fatal("subscription stopped after a handler panic")
	}
	assert.Contains(t, logBuf.String(), "handler panic")
}

func TestPublishWithKeyRoundTrip(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	eb := newBus(t, seeds)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	require.NoError(t, eb.PublishWithKey(ctx, topic, []byte("k1"), []byte("v1")))

	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer cl.Close()
	fetches := cl.PollFetches(ctx)
	require.NoError(t, fetches.Err())
	recs := fetches.Records()
	require.Len(t, recs, 1)
	assert.Equal(t, "k1", string(recs[0].Key))
	assert.Equal(t, "v1", string(recs[0].Value))
}

func TestRejectsEmptyTopic(t *testing.T) {
	seeds := newCluster(t)
	eb := newBus(t, seeds)
	ctx := context.Background()
	require.ErrorIs(t, eb.Publish(ctx, "", nil), kafka.ErrEmptyTopic)
	require.ErrorIs(t, eb.Subscribe(ctx, "", nil), kafka.ErrEmptyTopic)
	require.ErrorIs(t, eb.SubscribeDurable(ctx, "", nil, modulex.WithConsumerName("g")), kafka.ErrEmptyTopic)
}

func TestRejectsNilHandler(t *testing.T) {
	seeds := newCluster(t)
	eb := newBus(t, seeds)
	ctx := context.Background()
	require.ErrorIs(t, eb.Subscribe(ctx, "t", nil), kafka.ErrNilHandler)
	require.ErrorIs(t, eb.SubscribeDurable(ctx, "t", nil, modulex.WithConsumerName("g")), kafka.ErrNilHandler)
}

func TestClosedBusRejectsWork(t *testing.T) {
	seeds := newCluster(t)
	eb := newBus(t, seeds)
	ctx := context.Background()
	require.NoError(t, eb.Close(ctx))
	require.NoError(t, eb.Close(ctx), "Close is idempotent")

	require.ErrorIs(t, eb.Publish(ctx, "t", []byte("x")), kafka.ErrClosed)
	require.ErrorIs(t, eb.Subscribe(ctx, "t", func(context.Context, []byte) error { return nil }), kafka.ErrClosed)
	require.ErrorIs(t, eb.SubscribeDurable(ctx, "t",
		func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack },
		modulex.WithConsumerName("g")), kafka.ErrClosed)
}

func TestSubscribeDurableRequiresConsumerName(t *testing.T) {
	seeds := newCluster(t)
	eb := newBus(t, seeds)
	err := eb.SubscribeDurable(context.Background(), "t",
		func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack })
	require.ErrorIs(t, err, kafka.ErrConsumerNameRequired)
}

// subscribeDurable subscribes durably and returns a channel of every message handed
// to handler, after handler's decision.
func subscribeDurable(t *testing.T, eb *kafka.EventBus, topic, group string, replay modulex.ReplayPolicy,
	decide func(modulex.DurableMessage) modulex.AckDecision) <-chan modulex.DurableMessage {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	got := make(chan modulex.DurableMessage, 100)
	require.NoError(t, eb.SubscribeDurable(ctx, topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		got <- m
		return decide(m)
	}, modulex.WithConsumerName(group), modulex.WithReplayPolicy(replay)))
	return got
}

func receive(t *testing.T, ch <-chan modulex.DurableMessage) modulex.DurableMessage {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for durable delivery")
		return modulex.DurableMessage{}
	}
}

func ackAll(modulex.DurableMessage) modulex.AckDecision { return modulex.Ack }

func TestSubscribeDurableReplayAllAndResume(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	first := newBus(t, seeds)
	for _, p := range []string{"a", "b", "c"} {
		require.NoError(t, first.Publish(ctx, topic, []byte(p)))
	}

	got := subscribeDurable(t, first, topic, "workers", modulex.ReplayAll, ackAll)
	for _, want := range []string{"a", "b", "c"} {
		m := receive(t, got)
		assert.Equal(t, want, string(m.Payload), "ReplayAll delivers retained messages in order")
		assert.Equal(t, 1, m.DeliveryCount)
		assert.False(t, m.Redelivered)
	}
	require.NoError(t, first.Close(ctx), "Close commits acked offsets")

	second := newBus(t, seeds)
	require.NoError(t, second.Publish(ctx, topic, []byte("d")))
	got = subscribeDurable(t, second, topic, "workers", modulex.ReplayAll, ackAll)
	assert.Equal(t, "d", string(receive(t, got).Payload), "the group resumes after its committed offset")
	select {
	case m := <-got:
		t.Fatalf("unexpected redelivery of %q", m.Payload)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSubscribeDurableReplayNew(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds)
	require.NoError(t, eb.Publish(ctx, topic, []byte("old")))
	got := subscribeDurable(t, eb, topic, "fresh", modulex.ReplayNew, ackAll)
	require.NoError(t, eb.Publish(ctx, topic, []byte("new")))
	assert.Equal(t, "new", string(receive(t, got).Payload))
}

func TestSubscribeDurableNackRetriesInPlace(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds)
	require.NoError(t, eb.Publish(ctx, topic, []byte("flaky")))
	require.NoError(t, eb.Publish(ctx, topic, []byte("next")))

	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
		if string(m.Payload) == "flaky" && m.DeliveryCount < 3 {
			return modulex.Nack
		}
		return modulex.Ack
	})
	for attempt := 1; attempt <= 3; attempt++ {
		m := receive(t, got)
		assert.Equal(t, "flaky", string(m.Payload), "a retried message holds back the next one")
		assert.Equal(t, attempt, m.DeliveryCount)
		assert.Equal(t, attempt > 1, m.Redelivered)
	}
	assert.Equal(t, "next", string(receive(t, got).Payload))
}

func readDeadLetters(t *testing.T, seeds []string, topic string, n int) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var recs []*kgo.Record
	for len(recs) < n {
		fetches := cl.PollFetches(ctx)
		require.NoError(t, ctx.Err(), "timed out reading %s", topic)
		recs = append(recs, fetches.Records()...)
	}
	return recs
}

func header(rec *kgo.Record, key string) string {
	for _, h := range rec.Headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	return ""
}

func TestSubscribeDurableDeadLetter(t *testing.T) {
	tests := []struct {
		name         string
		decide       func(modulex.DurableMessage) modulex.AckDecision
		wantAttempts int
	}{
		{
			name:         "DeadLetter decision",
			decide:       func(modulex.DurableMessage) modulex.AckDecision { return modulex.DeadLetter },
			wantAttempts: 1,
		},
		{
			name:         "max deliveries exhausted",
			decide:       func(modulex.DurableMessage) modulex.AckDecision { return modulex.Nack },
			wantAttempts: 2,
		},
		{
			name: "panicking handler counts as Nack",
			decide: func(modulex.DurableMessage) modulex.AckDecision {
				panic("boom")
			},
			wantAttempts: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seeds := newCluster(t)
			topic := topicName(t)
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			eb := newBus(t, seeds, kafka.WithDurableMaxDeliver(2))
			require.NoError(t, eb.PublishWithKey(ctx, topic, []byte("key"), []byte("poison")))
			require.NoError(t, eb.Publish(ctx, topic, []byte("ok")))

			got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
				if string(m.Payload) == "ok" {
					return modulex.Ack
				}
				return tt.decide(m)
			})
			for range tt.wantAttempts {
				assert.Equal(t, "poison", string(receive(t, got).Payload))
			}
			assert.Equal(t, "ok", string(receive(t, got).Payload), "processing continues after dead-lettering")

			dl := readDeadLetters(t, seeds, topic+".dlq", 1)
			require.Len(t, dl, 1)
			assert.Equal(t, "poison", string(dl[0].Value))
			assert.Equal(t, "key", string(dl[0].Key))
			assert.Equal(t, topic, header(dl[0], kafka.HeaderOriginalTopic))
			assert.Equal(t, "0", header(dl[0], kafka.HeaderOriginalPartition))
			assert.Equal(t, "0", header(dl[0], kafka.HeaderOriginalOffset))
			assert.Equal(t, fmt.Sprint(tt.wantAttempts), header(dl[0], kafka.HeaderDeliveryCount))
		})
	}
}

func TestSubscribeDurableGroupSharesPartitions(t *testing.T) {
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(4, "shared"))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	seeds := c.ListenAddrs()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds)
	var mu sync.Mutex
	seen := map[string]int{}
	var total atomic.Int32
	for range 2 {
		require.NoError(t, eb.SubscribeDurable(ctx, "shared", func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
			mu.Lock()
			seen[string(m.Payload)]++
			mu.Unlock()
			total.Add(1)
			return modulex.Ack
		}, modulex.WithConsumerName("pool")))
	}
	const n = 40
	for i := range n {
		require.NoError(t, eb.PublishWithKey(ctx, "shared", []byte(fmt.Sprint(i)), []byte(fmt.Sprint(i))))
	}
	require.Eventually(t, func() bool { return total.Load() >= n }, testTimeout, 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, seen, n)
	for p, count := range seen {
		assert.Equal(t, 1, count, "message %s delivered once across the group", p)
	}
}

func TestCloseStopsSubscriptions(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	eb, err := kafka.NewEventBus(seeds, kafka.WithClientOptions(kgo.AllowAutoTopicCreation()))
	require.NoError(t, err)

	require.NoError(t, eb.Subscribe(context.Background(), topic, func(context.Context, []byte) error { return nil }))
	require.NoError(t, eb.SubscribeDurable(context.Background(), topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision { return modulex.Ack }, modulex.WithConsumerName("g")))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, eb.Close(ctx))
	// goleak in TestMain verifies the subscription goroutines exited.
}

func TestSubscriptionStopsWhenContextEnds(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	var logBuf eventbustest.SyncBuffer
	eb := newBus(t, seeds, kafka.WithLogger(slog.New(slog.NewTextHandler(&logBuf, nil))))

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, eb.Subscribe(ctx, topic, func(context.Context, []byte) error { return nil }))
	cancel()
	require.Eventually(t, func() bool {
		return strings.Contains(logBuf.String(), "subscription stopped because the context passed to Subscribe ended")
	}, testTimeout, 10*time.Millisecond)
}

func TestSubscribeDurableEmptyDeadLetterSuffixDrops(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds, kafka.WithDurableDeadLetterSuffix(""))
	require.NoError(t, eb.Publish(ctx, topic, []byte("poison")))
	require.NoError(t, eb.Publish(ctx, topic, []byte("ok")))

	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
		if string(m.Payload) == "poison" {
			return modulex.DeadLetter
		}
		return modulex.Ack
	})
	assert.Equal(t, "poison", string(receive(t, got).Payload))
	assert.Equal(t, "ok", string(receive(t, got).Payload), "the dropped record is committed past")

	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...))
	require.NoError(t, err)
	defer cl.Close()
	topics, err := kadm.NewClient(cl).ListTopics(ctx)
	require.NoError(t, err)
	assert.False(t, topics.Has(topic+".dlq"), "no dead-letter topic is written")
}

func TestSubscribeDurableUnknownDecisionIsNack(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds, kafka.WithDurableMaxDeliver(2))
	require.NoError(t, eb.Publish(ctx, topic, []byte("x")))
	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(modulex.DurableMessage) modulex.AckDecision {
		return modulex.AckDecision(99)
	})
	assert.Equal(t, 1, receive(t, got).DeliveryCount)
	assert.Equal(t, 2, receive(t, got).DeliveryCount, "an unknown decision is retried like Nack")
	dl := readDeadLetters(t, seeds, topic+".dlq", 1)
	assert.Equal(t, "x", string(dl[0].Value))
}

func TestSubscribeDurableStopsBetweenRecords(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	first := newBus(t, seeds)
	for _, p := range []string{"a", "b", "c"} {
		require.NoError(t, first.Publish(ctx, topic, []byte(p)))
	}

	subCtx, stopSub := context.WithCancel(context.Background())
	defer stopSub()
	started := make(chan struct{})
	release := make(chan struct{})
	var handled []string
	var mu sync.Mutex
	require.NoError(t, first.SubscribeDurable(subCtx, topic, func(_ context.Context, m modulex.DurableMessage) modulex.AckDecision {
		mu.Lock()
		handled = append(handled, string(m.Payload))
		mu.Unlock()
		if string(m.Payload) == "a" {
			close(started)
			<-release
		}
		return modulex.Ack
	}, modulex.WithConsumerName("g")))

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the first record")
	}
	stopSub()
	close(release)
	require.NoError(t, first.Close(ctx))
	mu.Lock()
	assert.Equal(t, []string{"a"}, handled, "no record is started after the subscription stops")
	mu.Unlock()

	second := newBus(t, seeds)
	got := subscribeDurable(t, second, topic, "g", modulex.ReplayAll, ackAll)
	assert.Equal(t, "b", string(receive(t, got).Payload), "unhandled records are redelivered")
	assert.Equal(t, "c", string(receive(t, got).Payload))
}

func TestCloseWaitsForInFlightPublishes(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	eb, err := kafka.NewEventBus(seeds)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	const n = 50
	errs := make(chan error, n)
	var started sync.WaitGroup
	started.Add(n)
	for range n {
		go func() {
			started.Done()
			errs <- eb.Publish(ctx, topic, []byte("x"))
		}()
	}
	started.Wait()
	require.NoError(t, eb.Close(ctx))
	for range n {
		err := <-errs
		if err != nil {
			assert.ErrorIs(t, err, kafka.ErrClosed, "a publish either completes or is rejected, never cut off")
		}
	}
}

func TestNewEventBusRejectsConsumerGroupOption(t *testing.T) {
	_, err := kafka.NewEventBus([]string{"localhost:9092"}, kafka.WithClientOptions(kgo.ConsumerGroup("shared")))
	require.ErrorIs(t, err, kafka.ErrConsumerGroupOption)
}

func TestClosedErrorIsSharedSentinel(t *testing.T) {
	require.ErrorIs(t, kafka.ErrClosed, modulex.ErrEventBusClosed)
}

// TestSubscribeDurableYieldsWhileDeadLetterTopicIsDown checks that a record
// whose dead-letter write cannot complete keeps its place: the partition is
// rewound to it between polls, and once the dead-letter topic exists the
// record is dead-lettered without calling the handler again and the next
// record is handled.
func TestSubscribeDurableYieldsWhileDeadLetterTopicIsDown(t *testing.T) {
	topic := "orders"
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	seeds := c.ListenAddrs()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	var logBuf eventbustest.SyncBuffer
	eb, err := kafka.NewEventBus(seeds,
		kafka.WithLogger(slog.New(slog.NewTextHandler(&logBuf, nil))),
		kafka.WithDurableRetryBackoff(10*time.Millisecond),
		kafka.WithBatchBudget(200*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, eb.Close(context.Background())) })

	require.NoError(t, eb.Publish(ctx, topic, []byte("poison")))
	require.NoError(t, eb.Publish(ctx, topic, []byte("ok")))

	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
		if string(m.Payload) == "poison" {
			return modulex.DeadLetter
		}
		return modulex.Ack
	})
	assert.Equal(t, "poison", string(receive(t, got).Payload))
	// Let the subscription go round a few polls while the write cannot
	// succeed: each poll rewinds the partition and allows rebalances.
	time.Sleep(500 * time.Millisecond)

	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...))
	require.NoError(t, err)
	defer cl.Close()
	_, err = kadm.NewClient(cl).CreateTopic(ctx, 1, 1, nil, topic+".dlq")
	require.NoError(t, err)

	assert.Equal(t, "ok", string(receive(t, got).Payload), "the handler is not called again for the dead-lettered record")
	dl := readDeadLetters(t, seeds, topic+".dlq", 1)
	assert.Equal(t, "poison", string(dl[0].Value))
}

func TestSubscribeDurableBackoffLongerThanBudgetKeepsAttemptCount(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	eb := newBus(t, seeds,
		kafka.WithDurableRetryBackoff(150*time.Millisecond),
		kafka.WithBatchBudget(50*time.Millisecond),
		kafka.WithDurableMaxDeliver(3),
	)
	require.NoError(t, eb.Publish(ctx, topic, []byte("x")))
	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(modulex.DurableMessage) modulex.AckDecision {
		return modulex.Nack
	})
	for want := 1; want <= 3; want++ {
		assert.Equal(t, want, receive(t, got).DeliveryCount, "the count survives rewinds")
	}
	dl := readDeadLetters(t, seeds, topic+".dlq", 1)
	assert.Equal(t, "3", header(dl[0], kafka.HeaderDeliveryCount))
}

// produceTo writes value to an explicit partition of topic.
func produceTo(t *testing.T, seeds []string, topic string, partition int32, value string, headers ...kgo.RecordHeader) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	require.NoError(t, err)
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, cl.ProduceSync(ctx, &kgo.Record{Topic: topic, Partition: partition, Value: []byte(value), Headers: headers}).FirstErr())
}

// TestSubscribeDurableWaitingPartitionDoesNotStallOthers checks that a
// record waiting on an unavailable dead-letter topic holds back only its
// own partition.
func TestSubscribeDurableWaitingPartitionDoesNotStallOthers(t *testing.T) {
	topic := "orders"
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(2, topic))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	seeds := c.ListenAddrs()

	eb, err := kafka.NewEventBus(seeds, kafka.WithDurableRetryBackoff(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, eb.Close(context.Background())) })

	produceTo(t, seeds, topic, 0, "poison")
	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
		if string(m.Payload) == "poison" {
			return modulex.DeadLetter
		}
		return modulex.Ack
	})
	assert.Equal(t, "poison", string(receive(t, got).Payload))
	for i := range 3 {
		produceTo(t, seeds, topic, 1, fmt.Sprint("ok", i))
		select {
		case m := <-got:
			assert.Equal(t, fmt.Sprint("ok", i), string(m.Payload))
		case <-time.After(5 * time.Second):
			t.Fatal("partition 1 stalled behind partition 0's dead-letter retries")
		}
	}
}

// TestSubscribeDurableStopKeepsUnresolvedRecordForReplayNew checks that a
// brand-new ReplayNew group that stops while a record is unresolved resumes
// at that record, rather than at a new "now".
func TestSubscribeDurableStopKeepsUnresolvedRecordForReplayNew(t *testing.T) {
	topic := "orders"
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	seeds := c.ListenAddrs()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	deadLetter := func(m modulex.DurableMessage) modulex.AckDecision { return modulex.DeadLetter }
	first, err := kafka.NewEventBus(seeds, kafka.WithDurableRetryBackoff(10*time.Millisecond))
	require.NoError(t, err)
	got := subscribeDurable(t, first, topic, "fresh", modulex.ReplayNew, deadLetter)
	require.NoError(t, first.Publish(ctx, topic, []byte("poison")))
	assert.Equal(t, "poison", string(receive(t, got).Payload))
	require.NoError(t, first.Close(ctx), "the dead-letter topic does not exist, so the record stays unresolved")

	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...))
	require.NoError(t, err)
	defer cl.Close()
	_, err = kadm.NewClient(cl).CreateTopic(ctx, 1, 1, nil, topic+".dlq")
	require.NoError(t, err)

	second := newBus(t, seeds)
	got = subscribeDurable(t, second, topic, "fresh", modulex.ReplayNew, deadLetter)
	assert.Equal(t, "poison", string(receive(t, got).Payload), "the restart resumes at the unresolved record")
	assert.Equal(t, "poison", string(readDeadLetters(t, seeds, topic+".dlq", 1)[0].Value))
}

func TestDeadLetterHeadersCannotBeSpoofed(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	eb := newBus(t, seeds)
	produceTo(t, seeds, topic, 0, "poison", kgo.RecordHeader{Key: kafka.HeaderOriginalTopic, Value: []byte("forged")},
		kgo.RecordHeader{Key: "trace", Value: []byte("kept")})

	got := subscribeDurable(t, eb, topic, "g", modulex.ReplayAll, func(m modulex.DurableMessage) modulex.AckDecision {
		if string(m.Payload) == "poison" {
			return modulex.DeadLetter
		}
		return modulex.Ack
	})
	for string(receive(t, got).Payload) != "poison" {
	}
	dl := readDeadLetters(t, seeds, topic+".dlq", 1)
	var origins []string
	for _, h := range dl[0].Headers {
		if h.Key == kafka.HeaderOriginalTopic {
			origins = append(origins, string(h.Value))
		}
	}
	assert.Equal(t, []string{topic}, origins)
	assert.Equal(t, "kept", header(dl[0], "trace"))
}

// TestSubscribeDurableStopDuringRetrySleepKeepsRecordForReplayNew checks
// that a new ReplayNew group stopped while its only record waits out a Nack
// backoff resumes at that record.
func TestSubscribeDurableStopDuringRetrySleepKeepsRecordForReplayNew(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	first, err := kafka.NewEventBus(seeds, kafka.WithDurableRetryBackoff(time.Minute))
	require.NoError(t, err)
	got := subscribeDurable(t, first, topic, "fresh", modulex.ReplayNew, func(modulex.DurableMessage) modulex.AckDecision {
		return modulex.Nack
	})
	require.NoError(t, first.Publish(ctx, topic, []byte("retry-me")))
	assert.Equal(t, "retry-me", string(receive(t, got).Payload))
	// The record is refetched and found waiting with nothing else to do,
	// so the loop sleeps until its backoff ends.
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, first.Close(ctx))

	second := newBus(t, seeds)
	got = subscribeDurable(t, second, topic, "fresh", modulex.ReplayNew, ackAll)
	assert.Equal(t, "retry-me", string(receive(t, got).Payload), "the restart resumes at the waiting record")
}

// TestSubscribeDurableFullProducerBufferDoesNotBlockRebalance checks that
// dead-letter writes never block the poll on a full producer buffer: with
// room for one buffered record and the dead-letter topic missing, a second
// member joining the group still gets partitions well within the rebalance
// timeout.
func TestSubscribeDurableFullProducerBufferDoesNotBlockRebalance(t *testing.T) {
	topic := "orders"
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(4, topic))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	seeds := c.ListenAddrs()
	opts := kafka.WithClientOptions(
		kgo.MaxBufferedRecords(1),
		kgo.UnknownTopicRetries(-1), // the first dead-letter write stays buffered
		kgo.RebalanceTimeout(30*time.Second),
	)
	deadLetter := func(modulex.DurableMessage) modulex.AckDecision { return modulex.DeadLetter }

	for p := range int32(4) {
		produceTo(t, seeds, topic, p, fmt.Sprint("poison", p))
	}
	first, err := kafka.NewEventBus(seeds, opts, kafka.WithDurableRetryBackoff(50*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close(context.Background()) })
	got := subscribeDurable(t, first, topic, "g", modulex.ReplayAll, deadLetter)
	seen := map[string]bool{}
	for len(seen) < 4 {
		seen[string(receive(t, got).Payload)] = true
	}

	second, err := kafka.NewEventBus(seeds, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close(context.Background()) })
	got2 := subscribeDurable(t, second, topic, "g", modulex.ReplayAll, deadLetter)
	select {
	case <-got2:
	case <-time.After(10 * time.Second):
		t.Fatal("the first member held the rebalance")
	}
}

func TestNewEventBusRejectsConsumeTopicsOption(t *testing.T) {
	_, err := kafka.NewEventBus([]string{"localhost:9092"}, kafka.WithClientOptions(kgo.ConsumeTopics("orders")))
	require.ErrorIs(t, err, kafka.ErrConsumeTopicsOption)
}

func TestSubscribeDurableHandlerBoundedByBatchBudget(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	eb := newBus(t, seeds, kafka.WithBatchBudget(100*time.Millisecond), kafka.WithDurableRetryBackoff(20*time.Millisecond))
	require.NoError(t, eb.Publish(context.Background(), topic, []byte("slow")))

	cancelled := make(chan struct{})
	var once sync.Once
	var acked atomic.Bool
	require.NoError(t, eb.SubscribeDurable(context.Background(), topic, func(ctx context.Context, _ modulex.DurableMessage) modulex.AckDecision {
		select {
		case <-ctx.Done():
			once.Do(func() { close(cancelled) })
			return modulex.Nack
		case <-time.After(5 * time.Second):
			acked.Store(true)
			return modulex.Ack
		}
	}, modulex.WithConsumerName("budget-bound"), modulex.WithReplayPolicy(modulex.ReplayAll)))

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler context was not cancelled when batch budget elapsed")
	}
	require.False(t, acked.Load())
}

func TestSubscribeDurableReplayNewPreservesWaitingOffsetOnRebalance(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	first := newBus(t, seeds, kafka.WithDurableRetryBackoff(200*time.Millisecond), kafka.WithDurableMaxDeliver(5))
	var firstCalls atomic.Int32
	firstGot := make(chan struct{})
	var once sync.Once
	require.NoError(t, first.SubscribeDurable(context.Background(), topic, func(context.Context, modulex.DurableMessage) modulex.AckDecision {
		firstCalls.Add(1)
		once.Do(func() { close(firstGot) })
		return modulex.Nack
	}, modulex.WithConsumerName("replay-new-rebalance"), modulex.WithReplayPolicy(modulex.ReplayNew)))

	require.NoError(t, first.Publish(context.Background(), topic, []byte("keep-me")))
	select {
	case <-firstGot:
	case <-time.After(10 * time.Second):
		t.Fatal("first consumer never received record")
	}

	// Second consumer joins with ReplayNew after the record was published,
	// then first closes and hands over the partition. Because first marked
	// the waiting offset before AllowRebalance/Close, second must still
	// receive "keep-me".
	second := newBus(t, seeds, kafka.WithDurableRetryBackoff(20*time.Millisecond))
	acked := make(chan string, 1)
	require.NoError(t, second.SubscribeDurable(context.Background(), topic, func(_ context.Context, msg modulex.DurableMessage) modulex.AckDecision {
		select {
		case acked <- string(msg.Payload):
		default:
		}
		return modulex.Ack
	}, modulex.WithConsumerName("replay-new-rebalance"), modulex.WithReplayPolicy(modulex.ReplayNew)))

	require.NoError(t, first.Close(context.Background()))
	select {
	case got := <-acked:
		require.Equal(t, "keep-me", got)
	case <-time.After(10 * time.Second):
		t.Fatal("second ReplayNew consumer skipped the waiting record after rebalance")
	}
	require.GreaterOrEqual(t, firstCalls.Load(), int32(1))
}
