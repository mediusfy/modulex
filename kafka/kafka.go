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
	"strconv"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/busshutdown"
	"github.com/mediusfy/modulex/internal/handlerpanic"
	"github.com/mediusfy/modulex/internal/subscope"
)

// Errors returned by the EventBus.
const (
	// ErrClosed is returned by Publish and the Subscribe methods once Close
	// has started.
	ErrClosed apperrors.Error = "kafka event bus is closed"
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
	logKeyTopic     = "topic"
	logKeyGroup     = "group"
	logKeyPartition = "partition"
	logKeyOffset    = "offset"
	logKeyAttempt   = "attempt"
	logKeyError     = "error"

	defaultMaxDeliver       = 5
	defaultRetryBackoff     = 500 * time.Millisecond
	maxRetryBackoff         = 30 * time.Second
	defaultDeadLetterSuffix = ".dlq"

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
// (kgo.ConsumeTopics, kgo.ConsumerGroup, kgo.ConsumeResetOffset and the
// commit options) are set by the bus itself and override the same options
// given here.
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
		return nil, fmt.Errorf("kafka: create producer client: %w", err)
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
		return fmt.Errorf("kafka: publish to %q: %w", topic, err)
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
	if err := e.checkSubscribe(topic, handler == nil); err != nil {
		return err
	}
	cl, err := e.newClient(
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AfterMilli(time.Now().UnixMilli())),
	)
	if err != nil {
		return fmt.Errorf("kafka: create consumer client for %q: %w", topic, err)
	}
	attrs := []slog.Attr{slog.String(logKeyTopic, topic)}
	return e.start(ctx, cl, attrs, func(loopCtx, handlerCtx context.Context) {
		e.broadcastLoop(loopCtx, handlerCtx, cl, handler)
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
//   - Consumer identity: subscriptions sharing a ConsumerName, in any
//     process, form one group and split the topic's partitions between
//     them.
//   - Replay: a group with no committed offsets starts at the oldest
//     retained record (modulex.ReplayAll) or at records published from the
//     time of the call on (modulex.ReplayNew).
//   - Retry: Kafka cannot redeliver a single record, so a Nacked record is
//     retried in place, after a backoff (WithDurableRetryBackoff), up to
//     WithDurableMaxDeliver attempts in all; then it is dead-lettered.
//     DurableMessage.DeliveryCount counts attempts within this process; a
//     record redelivered after a restart or rebalance starts again at 1.
//   - Ordering: records are handled one at a time, and a record is resolved
//     before the next one is handled, so partition order is preserved. A
//     record being retried holds back the records behind it.
//   - Dead-letter: DeadLetter, or running out of attempts, republishes the
//     record (key, value and headers, plus HeaderOriginalTopic,
//     HeaderOriginalPartition, HeaderOriginalOffset and HeaderDeliveryCount)
//     to the topic plus WithDurableDeadLetterSuffix, then marks it. If the
//     republish fails, it is retried with backoff until it succeeds or the
//     subscription stops, so a dead-lettered record is never lost.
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
		return fmt.Errorf("kafka: create consumer client for %q: %w", topic, err)
	}
	attrs := []slog.Attr{slog.String(logKeyTopic, topic), slog.String(logKeyGroup, o.ConsumerName)}
	return e.start(ctx, cl, attrs, func(loopCtx, handlerCtx context.Context) {
		e.durableLoop(loopCtx, handlerCtx, cl, o.ConsumerName, handler)
	}, func() {
		commitCtx, cancel := context.WithTimeout(context.Background(), finalCommitTimeout)
		defer cancel()
		if err := cl.CommitMarkedOffsets(commitCtx); err != nil {
			e.logger.ErrorContext(commitCtx, "failed to commit offsets as subscription stopped",
				slog.String(logKeyTopic, topic),
				slog.String(logKeyGroup, o.ConsumerName),
				slog.Any(logKeyError, err),
			)
		}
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
func (e *EventBus) start(ctx context.Context, cl *kgo.Client, attrs []slog.Attr, loop func(loopCtx, handlerCtx context.Context), beforeClose func()) error {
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
			beforeClose()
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

func (e *EventBus) broadcastLoop(ctx, handlerCtx context.Context, cl *kgo.Client, handler modulex.EventHandler) {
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
	}
}

func (e *EventBus) durableLoop(ctx, handlerCtx context.Context, cl *kgo.Client, group string, handler modulex.DurableHandler) {
	for {
		fetches, ok := e.poll(ctx, cl, slog.String(logKeyGroup, group))
		if !ok {
			return
		}
		for rec := range fetches.RecordsAll() {
			// As in broadcastLoop; an unhandled record stays unmarked and
			// is redelivered.
			if ctx.Err() != nil {
				return
			}
			if !e.resolve(ctx, handlerCtx, cl, group, rec, handler) {
				return
			}
		}
		cl.AllowRebalance()
	}
}

// resolve runs handler on rec until it is acked or dead-lettered, then marks
// rec for commit. It returns false, leaving rec unmarked so that it is
// redelivered later, if ctx ends first.
func (e *EventBus) resolve(ctx, handlerCtx context.Context, cl *kgo.Client, group string, rec *kgo.Record, handler modulex.DurableHandler) bool {
	backoff := e.retryBackoff
	for attempt := 1; ; attempt++ {
		msgCtx := recordContext(handlerCtx, rec)
		decision := e.runDurable(msgCtx, handler, modulex.DurableMessage{
			Payload:       rec.Value,
			Redelivered:   attempt > 1,
			DeliveryCount: attempt,
		})
		switch {
		case decision == modulex.Ack:
			cl.MarkCommitRecords(rec)
			return true
		case decision == modulex.DeadLetter || attempt >= e.maxDeliver:
			if !e.deadLetter(ctx, group, rec, attempt) {
				return false
			}
			cl.MarkCommitRecords(rec)
			return true
		}
		e.logger.WarnContext(msgCtx, "message nacked, retrying",
			slog.String(logKeyTopic, rec.Topic),
			slog.String(logKeyGroup, group),
			slog.Int(logKeyPartition, int(rec.Partition)),
			slog.Int64(logKeyOffset, rec.Offset),
			slog.Int(logKeyAttempt, attempt),
		)
		if !sleep(ctx, backoff) {
			return false
		}
		backoff = min(backoff*2, maxRetryBackoff)
	}
}

// runDurable calls handler, treating a panic or an out-of-range decision as
// Nack.
func (e *EventBus) runDurable(ctx context.Context, handler modulex.DurableHandler, msg modulex.DurableMessage) modulex.AckDecision {
	decision := modulex.Nack
	err := handlerpanic.Recover(func() error {
		decision = handler(ctx, msg)
		return nil
	})
	if err != nil {
		e.logger.ErrorContext(ctx, "durable handler panicked, treating as nack", slog.Any(logKeyError, err))
		return modulex.Nack
	}
	switch decision {
	case modulex.Ack, modulex.Nack, modulex.DeadLetter:
		return decision
	default:
		e.logger.ErrorContext(ctx, "durable handler returned an unknown decision, treating as nack",
			slog.Int("decision", int(decision)))
		return modulex.Nack
	}
}

// deadLetter republishes rec to its dead-letter topic, retrying until it
// succeeds. It returns false if ctx ends first.
func (e *EventBus) deadLetter(ctx context.Context, group string, rec *kgo.Record, attempts int) bool {
	attrs := []any{
		slog.String(logKeyTopic, rec.Topic),
		slog.String(logKeyGroup, group),
		slog.Int(logKeyPartition, int(rec.Partition)),
		slog.Int64(logKeyOffset, rec.Offset),
		slog.Int(logKeyAttempt, attempts),
	}
	if e.deadLetterSuffix == "" {
		e.logger.WarnContext(ctx, "message dead-lettered and dropped (no dead-letter topic)", attrs...)
		return true
	}
	backoff := e.retryBackoff
	for {
		// A fresh record each attempt: producing sets fields such as the
		// partition and timestamp on the record it is given.
		dlq := e.deadLetterRecord(rec, attempts)
		err := e.producer.ProduceSync(ctx, dlq).FirstErr()
		if err == nil {
			e.logger.WarnContext(ctx, "message dead-lettered", append(attrs, slog.String("dead_letter_topic", dlq.Topic))...)
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		e.logger.ErrorContext(ctx, "failed to publish to dead-letter topic, retrying",
			append(attrs, slog.String("dead_letter_topic", dlq.Topic), slog.Any(logKeyError, err))...)
		if !sleep(ctx, backoff) {
			return false
		}
		backoff = min(backoff*2, maxRetryBackoff)
	}
}

// deadLetterRecord builds the record that dead-letters rec: its key, value
// and headers, plus headers naming where it came from.
func (e *EventBus) deadLetterRecord(rec *kgo.Record, attempts int) *kgo.Record {
	return &kgo.Record{
		Topic: rec.Topic + e.deadLetterSuffix,
		Key:   rec.Key,
		Value: rec.Value,
		Headers: append(append([]kgo.RecordHeader(nil), rec.Headers...),
			kgo.RecordHeader{Key: HeaderOriginalTopic, Value: []byte(rec.Topic)},
			kgo.RecordHeader{Key: HeaderOriginalPartition, Value: []byte(strconv.Itoa(int(rec.Partition)))},
			kgo.RecordHeader{Key: HeaderOriginalOffset, Value: []byte(strconv.FormatInt(rec.Offset, 10))},
			kgo.RecordHeader{Key: HeaderDeliveryCount, Value: []byte(strconv.Itoa(attempts))},
		),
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
	stop := context.AfterFunc(ctx, func() {
		for _, sub := range subs {
			sub.handlerCancel()
		}
	})
	defer stop()

	if err := busshutdown.WaitGroup(ctx, &e.wg, "kafka"); err != nil {
		return err
	}
	if err := busshutdown.WaitGroup(ctx, &e.publishes, "kafka publishes"); err != nil {
		return err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		e.producer.Close()
	}
	return nil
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
