// Package kafka provides a Modulex EventBus adapter backed by Apache Kafka,
// using the pure-Go client github.com/twmb/franz-go.
//
// The adapter lives in its own Go module (github.com/mediusfy/modulex/kafka)
// so that applications that do not use Kafka never download or link its
// client library.
package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/busshutdown"
	"github.com/mediusfy/modulex/internal/handlerpanic"
	"github.com/mediusfy/modulex/internal/poolsub"
	"github.com/mediusfy/modulex/internal/subscope"
	"github.com/mediusfy/modulex/workerpool"
)

// Errors returned by the EventBus.
const (
	// ErrClosed is returned by Publish and the Subscribe methods once Close
	// has started. It is modulex.ErrEventBusClosed, as for the other
	// adapters.
	ErrClosed = modulex.ErrEventBusClosed
	// ErrConsumerGroupOption is returned by NewEventBus when
	// WithClientOptions includes kgo.ConsumerGroup: the bus sets each
	// subscription's group itself (none for Subscribe, the consumer name
	// for SubscribeDurable).
	ErrConsumerGroupOption apperrors.Error = "kafka: WithClientOptions must not set kgo.ConsumerGroup; use modulex.WithConsumerName with SubscribeDurable"
	// ErrConsumeTopicsOption is returned by NewEventBus when
	// WithClientOptions includes kgo.ConsumeTopics: topics are passed to
	// Subscribe or SubscribeDurable, so the producer client must not consume.
	ErrConsumeTopicsOption apperrors.Error = "kafka: WithClientOptions must not set kgo.ConsumeTopics; pass topics to Subscribe or SubscribeDurable"
	// ErrNoSeeds is returned by NewEventBus when no seed brokers are given.
	ErrNoSeeds apperrors.Error = "kafka: at least one seed broker is required"
	// ErrEmptyTopic is returned when a topic name is empty.
	ErrEmptyTopic apperrors.Error = "kafka: topic must not be empty"
	// ErrNilHandler is returned by Subscribe and SubscribeDurable when the
	// handler is nil.
	ErrNilHandler apperrors.Error = "kafka: handler must not be nil"
	// ErrConsumerNameRequired is returned by SubscribeDurable when opts do
	// not include modulex.WithConsumerName.
	ErrConsumerNameRequired apperrors.Error = "kafka: SubscribeDurable requires modulex.WithConsumerName"
	// ErrClientCreate is returned when constructing a franz-go client fails.
	ErrClientCreate apperrors.Error = "kafka: create client failed"
	// ErrPublishFailed is returned when producing a record to Kafka fails.
	ErrPublishFailed apperrors.Error = "kafka: publish failed"
	// ErrOffsetCommit is returned when committing consumer offsets fails.
	ErrOffsetCommit apperrors.Error = "kafka: commit offsets failed"
)

// Header keys added to a record republished to a dead-letter topic.
const (
	// HeaderOriginalTopic holds the topic the record was consumed from.
	HeaderOriginalTopic = "modulex-original-topic"
	// HeaderOriginalPartition holds the record's partition, in decimal.
	HeaderOriginalPartition = "modulex-original-partition"
	// HeaderOriginalOffset holds the record's offset, in decimal.
	HeaderOriginalOffset = "modulex-original-offset"
	// HeaderDeliveryCount holds how many times the handler was given the
	// record before it was dead-lettered, in decimal.
	HeaderDeliveryCount = "modulex-delivery-count"
)

const (
	logKeyTopic      = "topic"
	logKeyGroup      = "group"
	logKeyPartition  = "partition"
	logKeyPartitions = "partitions"
	logKeyOffset     = "offset"
	logKeyAttempt    = "attempt"
	logKeyDecision   = "decision"
	logKeyError      = "error"

	defaultMaxDeliver       = 5
	defaultRetryBackoff     = 500 * time.Millisecond
	maxRetryBackoff         = 30 * time.Second
	defaultDeadLetterSuffix = ".dlq"

	// defaultRebalanceTimeout is franz-go's default kgo.RebalanceTimeout,
	// used if the client does not report one.
	defaultRebalanceTimeout = 60 * time.Second

	// finalCommitTimeout bounds the commit of marked offsets a durable
	// subscription makes as it stops.
	finalCommitTimeout = 10 * time.Second
)

// EventBus implements modulex.EventBus and modulex.DurableConsumer on top of
// Kafka.
//
// Unlike the nats and rabbitmq adapters, which wrap a connection the caller
// owns, EventBus creates and owns its Kafka clients: one producer client,
// created by NewEventBus, and one consumer client per subscription, because
// a franz-go client's consumer group and topics are fixed when the client is
// created. Close closes all of them. Pass connection settings (TLS, SASL,
// client ID, and so on) with WithClientOptions; they apply to every client
// the bus creates.
type EventBus struct {
	seeds      []string
	clientOpts []kgo.Opt
	producer   *kgo.Client
	logger     *slog.Logger

	maxDeliver       int
	retryBackoff     time.Duration
	deadLetterSuffix string
	// batchBudget bounds how long a durable subscription handles one poll
	// while blocking rebalances; 0 means half the rebalance timeout. See
	// durableLoop.
	batchBudget time.Duration

	mu sync.Mutex
	// closing is set as soon as Close starts and rejects new publishes and
	// subscriptions; closed is set once Close has finished waiting for the
	// subscription loops to exit.
	closing bool
	closed  bool
	// subs holds the running subscriptions, keyed by an ID from nextSub.
	// Each removes itself when its loop exits.
	subs    map[uint64]subscription
	nextSub uint64
	// wg tracks running subscription loops; publishes tracks in-flight
	// Publish calls. Neither gains members once closing is set.
	wg        sync.WaitGroup
	publishes sync.WaitGroup
	// stopErrs collects the final-commit errors of durable subscriptions
	// that stopped; Close returns them.
	stopErrs []error
}

// subscription holds the cancel functions of one running subscription:
// cancel stops its loop; handlerCancel cancels its handler context, which
// Close does only once its own ctx is done (see start).
type subscription struct {
	cancel        context.CancelFunc
	handlerCancel context.CancelFunc
}

// Option configures an EventBus during construction.
type Option func(*EventBus)

// WithLogger sets the logger used to report handler and broker errors. If
// not provided, or if nil, slog.Default() is used.
func WithLogger(logger *slog.Logger) Option {
	return func(e *EventBus) {
		e.logger = logger
	}
}

// WithClientOptions adds franz-go client options to every client the bus
// creates, for settings such as TLS (kgo.DialTLSConfig), SASL (kgo.SASL),
// or kgo.AllowAutoTopicCreation. Options that select what a client consumes
// (kgo.ConsumeTopics, kgo.ConsumeResetOffset and the commit options) are
// set by the bus itself and override the same options given here.
// kgo.ConsumerGroup is rejected by NewEventBus (ErrConsumerGroupOption).
// kgo.RebalanceTimeout is honored: a durable subscription never blocks a
// rebalance for more than half of it (see SubscribeDurable).
func WithClientOptions(opts ...kgo.Opt) Option {
	return func(e *EventBus) {
		e.clientOpts = append(e.clientOpts, opts...)
	}
}

// WithDurableMaxDeliver sets the maximum number of delivery attempts
// (including the first) a SubscribeDurable subscription makes for a message
// its handler Nacks, before it routes the message to the dead-letter topic.
// n must be positive; non-positive values are ignored and the default (5) is
// used.
func WithDurableMaxDeliver(n int) Option {
	return func(e *EventBus) {
		if n > 0 {
			e.maxDeliver = n
		}
	}
}

// WithDurableRetryBackoff sets the delay before the first redelivery of a
// Nacked message. The delay doubles on each further attempt; every delay,
// the first included, is capped at 30s. d
// must be positive; non-positive values are ignored and the default (500ms)
// is used.
func WithDurableRetryBackoff(d time.Duration) Option {
	return func(e *EventBus) {
		if d > 0 {
			e.retryBackoff = min(d, maxRetryBackoff)
		}
	}
}

// WithDurableDeadLetterSuffix sets the suffix appended to a topic to form
// the topic a dead-lettered message is republished to. The dead-letter
// topic must exist, or the cluster must allow automatic topic creation.
//
// Pass an empty suffix to disable republishing: a dead-lettered message is
// then only committed past, and so dropped. The default suffix is ".dlq".
func WithDurableDeadLetterSuffix(suffix string) Option {
	return func(e *EventBus) {
		e.deadLetterSuffix = suffix
	}
}

// NewEventBus creates an EventBus that connects to the Kafka cluster reached
// through seeds. It creates the producer client immediately; franz-go
// connects lazily, so an unreachable cluster surfaces as an error from the
// first Publish rather than from NewEventBus.
//
// The producer uses franz-go's defaults: idempotent writes acknowledged by
// all in-sync replicas, so a nil error from Publish means the record is
// durably stored.
func NewEventBus(seeds []string, opts ...Option) (*EventBus, error) {
	if len(seeds) == 0 {
		return nil, ErrNoSeeds
	}
	e := &EventBus{
		seeds:            append([]string(nil), seeds...),
		maxDeliver:       defaultMaxDeliver,
		retryBackoff:     defaultRetryBackoff,
		deadLetterSuffix: defaultDeadLetterSuffix,
		subs:             make(map[uint64]subscription),
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	producer, err := e.newClient()
	if err != nil {
		return nil, fmt.Errorf("%w (producer): %w", ErrClientCreate, err)
	}
	if group, _ := producer.OptValue(kgo.ConsumerGroup).(string); group != "" {
		producer.Close()
		return nil, ErrConsumerGroupOption
	}
	if len(producer.GetConsumeTopics()) > 0 {
		producer.Close()
		return nil, ErrConsumeTopicsOption
	}
	e.producer = producer
	return e, nil
}

// newClient creates a franz-go client with the bus's seeds and client
// options, followed by extra (which therefore take precedence).
func (e *EventBus) newClient(extra ...kgo.Opt) (*kgo.Client, error) {
	opts := make([]kgo.Opt, 0, len(e.clientOpts)+len(extra)+1)
	opts = append(opts, kgo.SeedBrokers(e.seeds...))
	opts = append(opts, e.clientOpts...)
	opts = append(opts, extra...)
	return kgo.NewClient(opts...)
}

// Publish implements modulex.EventBus. It writes payload to topic with no
// key, so the client's partitioner picks the partition, and waits for the
// broker to acknowledge it. Use PublishWithKey when related messages must
// keep their relative order.
//
// The trace context in ctx is propagated in the record's headers.
func (e *EventBus) Publish(ctx context.Context, topic string, payload []byte) error {
	return e.PublishWithKey(ctx, topic, nil, payload)
}

// PublishWithKey writes payload to topic under key and waits for the broker
// to acknowledge it. Records with the same key go to the same partition,
// which is what keeps their relative order for consumers.
func (e *EventBus) PublishWithKey(ctx context.Context, topic string, key, payload []byte) error {
	if topic == "" {
		return ErrEmptyTopic
	}
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return ErrClosed
	}
	// Close waits for in-flight publishes before closing the producer.
	e.publishes.Add(1)
	e.mu.Unlock()
	defer e.publishes.Done()

	rec := &kgo.Record{Topic: topic, Key: key, Value: payload}
	otel.GetTextMapPropagator().Inject(ctx, (*headerCarrier)(rec))
	if err := e.producer.ProduceSync(ctx, rec).FirstErr(); err != nil {
		return fmt.Errorf("%w to %q: %w", ErrPublishFailed, topic, err)
	}
	return nil
}

// Subscribe implements modulex.EventBus with broadcast semantics: every
// Subscribe call, in this process or any other, receives every message
// published to topic after the call returns. It does not join a consumer
// group and commits no offsets, so nothing published while no subscription
// is running is ever delivered; use SubscribeDurable for that.
//
// The start position is the first record whose timestamp is at or after the
// time of the call. With producer-assigned timestamps (Kafka's default), a
// producer whose clock runs behind the consumer's by more than the delay
// between Subscribe and Publish can have its record skipped.
//
// Handler errors and panics are logged; the message is not redelivered.
// Messages are handled one at a time, in partition order.
func (e *EventBus) Subscribe(ctx context.Context, topic string, handler modulex.EventHandler) error {
	return e.subscribeBroadcast(ctx, topic, handler, nil)
}

// SubscribeWithOptions is Subscribe with opt-in bounded concurrent
// processing: up to options.Workers handlers run at once for this
// subscription, and up to options.QueueCapacity messages wait for a free
// worker. Processing order is not guaranteed when Workers is greater than
// one.
//
// Broadcast subscriptions have no consumer group or committed offsets, so the
// pool changes only where handlers run, not delivery semantics: handler
// errors and panics are logged as with Subscribe. When the pool is full,
// the poll loop waits for room before submitting further records.
//
// When the subscription ends (ctx is cancelled or Close is called), messages
// already accepted by the pool still run; Close waits for them, bounded by
// its ctx.
func (e *EventBus) SubscribeWithOptions(ctx context.Context, topic string, handler modulex.EventHandler, options workerpool.Options) error {
	if err := e.checkSubscribe(topic, handler == nil); err != nil {
		return err
	}
	return poolsub.Subscribe(ctx, options, fmt.Sprintf("kafka: subscribe to %q", topic), func(processor *workerpool.Processor) error {
		return e.subscribeBroadcast(ctx, topic, handler, processor)
	})
}

func (e *EventBus) subscribeBroadcast(ctx context.Context, topic string, handler modulex.EventHandler, processor *workerpool.Processor) error {
	if err := e.checkSubscribe(topic, handler == nil); err != nil {
		return err
	}
	cl, err := e.newClient(
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AfterMilli(time.Now().UnixMilli())),
	)
	if err != nil {
		return fmt.Errorf("%w (consumer for %q): %w", ErrClientCreate, topic, err)
	}
	attrs := []slog.Attr{slog.String(logKeyTopic, topic)}
	return e.start(ctx, cl, attrs, func(loopCtx, handlerCtx context.Context) {
		e.broadcastLoop(loopCtx, handlerCtx, cl, handler, processor)
		if processor != nil {
			// Close cancelling its ctx cancels handlerCtx so stuck handlers
			// unwind, while WithoutCancel keeps this goroutine (and e.wg)
			// waiting until the pool's workers actually exit so a follow-up
			// Close does not return while handlers are still running.
			_ = processor.Close(context.WithoutCancel(handlerCtx))
		}
	}, nil)
}

// SubscribeDurable implements modulex.DurableConsumer using a Kafka consumer
// group named by modulex.WithConsumerName:
//
//   - Acknowledgement: Ack marks the record's offset for commit. Marked
//     offsets are committed in the background, when partitions are revoked
//     in a rebalance, and when the subscription stops, so delivery is
//     at-least-once: a crash can redeliver records acked since the last
//     commit.
//
//   - Consumer identity: subscriptions sharing a ConsumerName, in any
//     process, form one group and split the topic's partitions between
//     them.
//
//   - Replay: a group with no committed offsets starts at the oldest
//     retained record (modulex.ReplayAll) or at records published from the
//     time of the call on (modulex.ReplayNew).
//
//   - Retry: Kafka cannot redeliver a single record, so a Nacked record is
//     retried in place, after a backoff (WithDurableRetryBackoff), up to
//     WithDurableMaxDeliver attempts in all; then it is dead-lettered.
//     DurableMessage.DeliveryCount counts attempts within this process; a
//     record redelivered after a restart or rebalance starts again at 1.
//
//   - Ordering: records are handled one at a time, and a record is resolved
//     before the next one is handled, so partition order is preserved. A
//     record being retried holds back the records behind it.
//
//   - Dead-letter: DeadLetter, or running out of attempts, republishes the
//     record (key, value and headers, plus HeaderOriginalTopic,
//     HeaderOriginalPartition, HeaderOriginalOffset and HeaderDeliveryCount)
//     to the topic plus WithDurableDeadLetterSuffix, then marks it. If the
//     republish fails, it is retried with backoff until it succeeds or the
//     subscription stops, so a dead-lettered record is never lost.
//
//   - Rebalances: nothing waits while the client blocks rebalances. A
//     record waiting for a retry or a dead-letter write has its partition
//     rewound to it and the other partitions carry on; a poll whose
//     handlers run long is cut off at half the rebalance timeout the same
//     way. The record is fetched again with its attempt count, if this
//     member still owns the partition. A slow or unavailable dead-letter
//     topic therefore holds back only the partition of the record.
//
//   - Stopping: unfinished partitions are committed at their first
//     unresolved record, so a restart resumes there (also for a new
//     modulex.ReplayNew group).
//
// A handler panic counts as Nack.
func (e *EventBus) SubscribeDurable(ctx context.Context, topic string, handler modulex.DurableHandler, opts ...modulex.DurableSubscribeOption) error {
	if err := e.checkSubscribe(topic, handler == nil); err != nil {
		return err
	}
	var o modulex.DurableSubscribeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.ConsumerName == "" {
		return ErrConsumerNameRequired
	}
	start := kgo.NewOffset().AtStart()
	if o.Replay == modulex.ReplayNew {
		start = kgo.NewOffset().AfterMilli(time.Now().UnixMilli())
	}
	cl, err := e.newClient(
		kgo.ConsumeTopics(topic),
		kgo.ConsumerGroup(o.ConsumerName),
		kgo.ConsumeResetOffset(start),
		kgo.AutoCommitMarks(),
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsRevoked(func(ctx context.Context, cl *kgo.Client, _ map[string][]int32) {
			if err := cl.CommitMarkedOffsets(ctx); err != nil {
				e.logger.ErrorContext(ctx, "failed to commit offsets on partition revoke",
					slog.String(logKeyTopic, topic),
					slog.String(logKeyGroup, o.ConsumerName),
					slog.Any(logKeyError, err),
				)
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("%w (consumer for %q): %w", ErrClientCreate, topic, err)
	}
	attrs := []slog.Attr{slog.String(logKeyTopic, topic), slog.String(logKeyGroup, o.ConsumerName)}
	return e.start(ctx, cl, attrs, func(loopCtx, handlerCtx context.Context) {
		e.durableLoop(loopCtx, handlerCtx, cl, o.ConsumerName, handler)
	}, func() error {
		commitCtx, cancel := context.WithTimeout(context.Background(), finalCommitTimeout)
		defer cancel()
		if err := cl.CommitMarkedOffsets(commitCtx); err != nil {
			e.logger.ErrorContext(commitCtx, "failed to commit offsets as subscription stopped",
				slog.String(logKeyTopic, topic),
				slog.String(logKeyGroup, o.ConsumerName),
				slog.Any(logKeyError, err),
			)
			return fmt.Errorf("%w of %q for group %q: %w", ErrOffsetCommit, topic, o.ConsumerName, err)
		}
		return nil
	})
}

// start registers a subscription and runs loop in its own goroutine. When
// loop returns, beforeClose (if any) runs and then cl is closed.
//
// loop gets two contexts. loopCtx ends with ctx or Close and stops the
// subscription. handlerCtx, the base of every handler invocation, keeps
// ctx's values but not its cancellation: the end of ctx (often the
// application's signal context, which ends before Close runs) must not
// cancel a handler that is already running. Close cancels handlerCtx only
// once its own ctx is done. See the rabbitmq adapter for the full
// rationale.
func (e *EventBus) start(ctx context.Context, cl *kgo.Client, attrs []slog.Attr, loop func(loopCtx, handlerCtx context.Context), beforeClose func() error) error {
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		cl.Close()
		return ErrClosed
	}
	loopCtx, cancel := context.WithCancel(ctx)
	handlerCtx, handlerCancel := context.WithCancel(context.WithoutCancel(ctx))
	id := e.nextSub
	e.nextSub++
	e.subs[id] = subscription{cancel: cancel, handlerCancel: handlerCancel}
	e.wg.Add(1)
	e.mu.Unlock()

	subscope.WarnIfBounded(ctx, e.logger, attrs...)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.mu.Lock()
			delete(e.subs, id)
			e.mu.Unlock()
		}()
		defer cancel()
		defer handlerCancel()
		loop(loopCtx, handlerCtx)
		if beforeClose != nil {
			if err := beforeClose(); err != nil {
				e.mu.Lock()
				e.stopErrs = append(e.stopErrs, err)
				e.mu.Unlock()
			}
		}
		// A durable loop that stopped mid-poll has not allowed the pending
		// rebalance; CloseAllowingRebalance lets the client leave its
		// group instead of waiting on it.
		cl.CloseAllowingRebalance()
		subscope.NoteStopped(ctx, e.logger, attrs...)
	}()
	return nil
}

// checkSubscribe validates a subscription's arguments, and rejects it if the
// bus is closing, before any client is created.
func (e *EventBus) checkSubscribe(topic string, nilHandler bool) error {
	switch {
	case topic == "":
		return ErrEmptyTopic
	case nilHandler:
		return ErrNilHandler
	}
	return e.checkClosed()
}

func (e *EventBus) checkClosed() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return ErrClosed
	}
	return nil
}

// poll returns the next fetches, logging fetch errors, and reports false once
// the subscription should stop.
func (e *EventBus) poll(ctx context.Context, cl *kgo.Client, attrs ...any) (kgo.Fetches, bool) {
	fetches := cl.PollFetches(ctx)
	if fetches.IsClientClosed() || ctx.Err() != nil {
		return fetches, false
	}
	fetches.EachError(func(topic string, partition int32, err error) {
		if errors.Is(err, context.Canceled) {
			return
		}
		args := append([]any{
			slog.String(logKeyTopic, topic),
			slog.Int(logKeyPartition, int(partition)),
			slog.Any(logKeyError, err),
		}, attrs...)
		e.logger.ErrorContext(ctx, "kafka fetch error", args...)
	})
	return fetches, true
}

func (e *EventBus) broadcastLoop(ctx, handlerCtx context.Context, cl *kgo.Client, handler modulex.EventHandler, processor *workerpool.Processor) {
	for {
		fetches, ok := e.poll(ctx, cl)
		if !ok {
			return
		}
		for rec := range fetches.RecordsAll() {
			// handlerCtx outlives ctx, so check ctx before each record:
			// once the subscription stops, only the in-flight handler
			// finishes.
			if ctx.Err() != nil {
				return
			}
			if processor == nil {
				e.handleBroadcastRecord(handlerCtx, rec, handler)
				continue
			}
			if _, err := processor.Submit(ctx, func(context.Context) error {
				e.handleBroadcastRecord(handlerCtx, rec, handler)
				return nil
			}); err != nil {
				return
			}
		}
	}
}

func (e *EventBus) handleBroadcastRecord(handlerCtx context.Context, rec *kgo.Record, handler modulex.EventHandler) {
	msgCtx := recordContext(handlerCtx, rec)
	err := handlerpanic.Recover(func() error { return handler(msgCtx, rec.Value) })
	if err != nil {
		e.logger.ErrorContext(msgCtx, "handler error",
			slog.String(logKeyTopic, rec.Topic),
			slog.Int(logKeyPartition, int(rec.Partition)),
			slog.Int64(logKeyOffset, rec.Offset),
			slog.Any(logKeyError, err),
		)
	}
}

// recordContext builds a handler's context: base, plus the trace context
// carried in rec's headers.
func recordContext(base context.Context, rec *kgo.Record) context.Context {
	return otel.GetTextMapPropagator().Extract(base, (*headerCarrier)(rec))
}

// sleep waits for d, and reports false if ctx ends first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Close implements modulex.EventBus. It stops every subscription, waits for
// their loops to exit (bounded by ctx), commits durable subscriptions'
// marked offsets and closes their clients. It then waits for in-flight
// Publish calls, also bounded by ctx, and finally closes the producer.
//
// In-flight handlers keep running under their own context until ctx is
// done; then that context is canceled too, bounding how long a stuck
// handler can keep Close waiting.
//
// Close returns an error if a durable subscription could not commit its
// final offsets (its acked records may then be redelivered after a
// restart); the bus is closed all the same.
//
// Close is idempotent. A Close whose ctx expires before those waits end
// returns the timeout error without closing the producer, so a later Close
// with a fresh ctx waits again.
func (e *EventBus) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closing = true
	subs := make([]subscription, 0, len(e.subs))
	for _, sub := range e.subs {
		subs = append(subs, sub)
	}
	e.mu.Unlock()

	for _, sub := range subs {
		sub.cancel()
	}
	cancelHandlers := func() {
		for _, sub := range subs {
			sub.handlerCancel()
		}
	}
	stop := context.AfterFunc(ctx, cancelHandlers)
	defer stop()

	// On a timeout, cancel the handlers here too: stop can win the race
	// with AfterFunc's callback once ctx is done.
	if err := busshutdown.WaitGroup(ctx, &e.wg, "kafka"); err != nil {
		cancelHandlers()
		return err
	}
	if err := busshutdown.WaitGroup(ctx, &e.publishes, "kafka"); err != nil {
		cancelHandlers()
		return err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		e.producer.Close()
	}
	// Report, once, any durable subscription whose final commit failed:
	// its acked records may be delivered again after a restart.
	err := errors.Join(e.stopErrs...)
	e.stopErrs = nil
	return err
}

// headerCarrier adapts a record's headers to OpenTelemetry's
// propagation.TextMapCarrier.
type headerCarrier kgo.Record

func (c *headerCarrier) Get(key string) string {
	for _, h := range c.Headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	return ""
}

func (c *headerCarrier) Set(key, value string) {
	for i, h := range c.Headers {
		if h.Key == key {
			c.Headers[i].Value = []byte(value)
			return
		}
	}
	c.Headers = append(c.Headers, kgo.RecordHeader{Key: key, Value: []byte(value)})
}

func (c *headerCarrier) Keys() []string {
	keys := make([]string, 0, len(c.Headers))
	for _, h := range c.Headers {
		keys = append(keys, h.Key)
	}
	return keys
}

var (
	_ modulex.EventBus        = (*EventBus)(nil)
	_ modulex.Publisher       = (*EventBus)(nil)
	_ modulex.Subscriber      = (*EventBus)(nil)
	_ modulex.DurableConsumer = (*EventBus)(nil)
)
