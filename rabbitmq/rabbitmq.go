// Package rabbitmq provides a Modulex EventBus adapter backed by RabbitMQ
// (amqp091).
package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/busshutdown"
	"github.com/mediusfy/modulex/internal/handlerpanic"
	"github.com/mediusfy/modulex/internal/poolsub"
	"github.com/mediusfy/modulex/internal/subscope"
	"github.com/mediusfy/modulex/workerpool"
)

// Publish and subscribe errors.
const (
	// ErrPublishNacked is returned by Publish when the broker nacks the
	// message.
	ErrPublishNacked apperrors.Error = "broker nacked publish"
	// ErrPrefetchChanged is returned by Subscribe after a
	// SubscribeWithOptions or SubscribeDurable call has changed the
	// channel's default prefetch.
	ErrPrefetchChanged apperrors.Error = "a SubscribeWithOptions or SubscribeDurable call has already changed this channel's default prefetch"
	// ErrPublishFailed is returned when publishing a message to RabbitMQ fails.
	ErrPublishFailed apperrors.Error = "rabbitmq: publish failed"
	// ErrConfirmFailed is returned when enabling or waiting for publisher confirms fails.
	ErrConfirmFailed apperrors.Error = "rabbitmq: publisher confirm failed"
	// ErrSubscribeFailed is returned when setting up a RabbitMQ subscription fails.
	ErrSubscribeFailed apperrors.Error = "rabbitmq: subscribe failed"
	// ErrQueueDeclare is returned when declaring a RabbitMQ queue fails.
	ErrQueueDeclare apperrors.Error = "rabbitmq: declare queue failed"
	// ErrConsumeFailed is returned when starting or configuring a RabbitMQ consumer fails.
	ErrConsumeFailed apperrors.Error = "rabbitmq: consume failed"
)

const (
	// logKeyQueue is the structured log key for the RabbitMQ queue/topic name.
	logKeyQueue = "queue"
	// logKeyError is the structured log key for an error value.
	logKeyError = "error"
	// logKeyRequeue is the structured log key for whether a nack requeues.
	logKeyRequeue = "requeue"
	// logKeyConsumerTag is the structured log key for an AMQP consumer tag.
	logKeyConsumerTag = "consumer_tag"
)

// EventBus implements modulex.EventBus by wrapping a RabbitMQ channel.

type amqpHeadersCarrier map[string]any

func (c amqpHeadersCarrier) Get(key string) string {
	if v, ok := c[key].(string); ok {
		return v
	}
	return ""
}

func (c amqpHeadersCarrier) Set(key, value string) {
	c[key] = value
}

func (c amqpHeadersCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

type EventBus struct {
	ch     *amqp.Channel
	logger *slog.Logger
	mu     sync.Mutex
	// closing is set as soon as Close starts and is what rejects new
	// publishes and subscriptions; closed is set only once Close has
	// finished waiting for the consume loops to exit (see Close).
	closing bool
	closed  bool
	active  int
	stopped chan struct{}
	nextTag int
	tags    []string
	cancels []context.CancelFunc // tracks consumer cancellation contexts

	// handlerCtx is the base context passed to every delivered message's
	// handler invocation, instead of deriving the handler's context from
	// that subscription's own (Subscribe-call-supplied) context. The
	// subscription context is frequently the caller's own long-lived
	// shutdown/signal context (e.g. cancelled on SIGTERM, before
	// Manager.StopModules/EventBus.Close ever runs) rather than something
	// scoped to this one call; deriving the handler's context from it would
	// make a well-behaved handler that checks ctx.Err() see cancellation
	// before Close has even started, return a context-cancellation error,
	// and get nacked without requeue -- losing the message with no DLX
	// configured. handlerCancel is instead only ever invoked from Close,
	// bounded by Close's own ctx (see Close), so in-flight handlers are
	// only cut off once this EventBus's own shutdown is actually underway
	// and out of patience, not whenever an unrelated subscription-scoped
	// context happens to cancel.
	handlerCtx    context.Context
	handlerCancel context.CancelFunc

	// publisherConfirms records whether WithPublisherConfirms was supplied:
	// Publish then enables RabbitMQ publisher-confirm mode (lazily, via
	// confirmOnce) and waits for the broker's per-message ack/nack instead
	// of returning as soon as the message is written to the socket. See
	// WithPublisherConfirms's doc comment for the at-most-once behavior
	// this changes.
	publisherConfirms bool
	confirmOnce       sync.Once
	confirmErr        error

	// consumeMu serializes each consumer's Qos+Consume pair on the shared
	// channel, so a SubscribeWithOptions call's pooled prefetch can never be
	// interleaved with (and leak onto) a concurrent plain Subscribe call's
	// consumer, or vice versa. It is a buffered channel used as a
	// context-cancellable mutex (acquire = send, release = receive) rather
	// than a sync.Mutex, so a Subscribe call waiting for it can still be
	// unblocked by its own ctx instead of hanging until the lock holder's
	// (potentially stalled) broker RPC returns.
	consumeMu chan struct{}

	// qosOwnedByPool records that a SubscribeWithOptions call has changed
	// this channel's per-consumer prefetch default (Channel.Qos with
	// global=false applies to every consumer created after the call, not
	// just the one immediately following it, and there is no API to read a
	// channel's current Qos value back in order to restore it). Once set,
	// a later plain Subscribe on this EventBus is rejected instead of
	// silently creating a consumer bound by the pool's prefetch: only
	// accessed while holding consumeMu, alongside the Qos/Consume pair it
	// guards.
	qosOwnedByPool bool

	// exchange is the durable direct exchange set by WithExchange; "" keeps
	// the default exchange. exchangeReady records that it has been
	// declared; it is guarded by exchangeMu, not mu, so a slow declare
	// never holds up Close, and a failed declare is retried next time.
	exchange      string
	exchangeMu    sync.Mutex
	exchangeReady bool

	// Durable subscription settings; see the WithDurable* options.
	maxDeliver       int
	retryBackoff     time.Duration
	deadLetterSuffix string
}

// Option configures an EventBus during construction.
type Option func(*EventBus)

// WithLogger sets the logger used to report handler errors encountered while
// consuming messages. If not provided, or if nil, slog.Default() is used.
func WithLogger(logger *slog.Logger) Option {
	return func(r *EventBus) {
		r.logger = logger
	}
}

// WithPublisherConfirms enables RabbitMQ publisher-confirm mode for this
// EventBus's Publish calls. The underlying channel is switched into confirm
// mode (via (*amqp.Channel).Confirm) lazily, just before the first Publish,
// and every Publish thereafter waits for the broker's ack/nack of that
// specific message (via PublishWithDeferredConfirmWithContext) before
// returning, rather than returning as soon as the message has been written
// to the TCP connection.
//
// Without this option (the default), Publish is at-most-once from the
// caller's point of view even though published messages are marked
// persistent and queues are declared durable: a successful return only
// means the message was handed to the client library, not that the broker
// actually persisted it, so a broker crash or connection loss between that
// write and the broker's disk fsync can silently lose the message. Set
// WithPublisherConfirms when a caller needs Publish's successful return to
// mean the broker has confirmed the message.
//
// Each confirmed Publish costs one broker round trip before it returns, so
// a caller publishing many messages from one goroutine is bounded by
// latency; use PublishBatch to wait for many confirms at once.
func WithPublisherConfirms() Option {
	return func(r *EventBus) {
		r.publisherConfirms = true
	}
}

// NewEventBus instantiates the RabbitMQ event bus driver.
//
// The EventBus does not take ownership of ch: the caller creates and closes
// the underlying *amqp.Channel (and its connection), typically after
// modulex.Manager.StopModules has closed the EventBus. This lets a single
// channel or connection be shared across multiple concerns outside the
// module lifecycle if desired. Because a consumer's goroutine issues
// basic.cancel RPCs on ch when its subscription ends, call EventBus.Close
// (which waits for those goroutines) before closing ch: amqp091-go matches
// synchronous replies per channel, not per request, so a concurrent
// Channel.Close can be handed another RPC's reply and block forever.
func NewEventBus(ch *amqp.Channel, opts ...Option) *EventBus {
	stopped := make(chan struct{})
	close(stopped)
	handlerCtx, handlerCancel := context.WithCancel(context.Background())
	r := &EventBus{
		ch:            ch,
		logger:        slog.Default(),
		stopped:       stopped,
		consumeMu:     make(chan struct{}, 1),
		handlerCtx:    handlerCtx,
		handlerCancel: handlerCancel,

		maxDeliver:       defaultMaxDeliver,
		retryBackoff:     defaultRetryBackoff,
		deadLetterSuffix: defaultDeadLetterSuffix,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	return r
}

// Publish implements modulex.EventBus.
//
// Publishing uses the RabbitMQ default exchange (""), where the routing key is
// interpreted as the target queue name. Therefore the topic parameter is the
// queue to which the message is delivered. With WithExchange, Publish sends
// to that exchange with topic as the routing key instead, which reaches the
// queue named topic and every SubscribeDurable consumer's queue for topic.
//
// Published messages set DeliveryMode to amqp.Persistent so they survive a
// broker restart, matching the durable queues Subscribe/SubscribeWithOptions
// declare (amqp.Transient, the AMQP default, is dropped from memory on
// restart regardless of the queue's own durability). This alone does not
// guarantee the broker has actually persisted a given message before
// Publish returns -- see WithPublisherConfirms for that guarantee.
func (r *EventBus) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkClosed(); err != nil {
		return err
	}
	if err := r.enableConfirms(topic); err != nil {
		return err
	}
	if err := r.ensureExchange(); err != nil {
		return err
	}

	if !r.publisherConfirms {
		return r.ch.PublishWithContext(ctx,
			r.exchange, // "" (default exchange) unless WithExchange is set
			topic,      // routing key: the queue name on the default exchange
			false,      // mandatory
			false,      // immediate
			r.publishing(ctx, payload),
		)
	}

	confirmation, err := r.ch.PublishWithDeferredConfirmWithContext(ctx,
		r.exchange, // "" (default exchange) unless WithExchange is set
		topic,      // routing key: the queue name on the default exchange
		false,      // mandatory
		false,      // immediate
		r.publishing(ctx, payload),
	)
	if err != nil {
		return fmt.Errorf("%w on queue %q: %w", ErrPublishFailed, topic, err)
	}
	return waitConfirm(ctx, topic, confirmation)
}

// PublishBatch publishes payloads to topic in order, with the same message
// properties as Publish.
//
// With WithPublisherConfirms, it is much faster than calling Publish in a
// loop: Publish waits one broker round trip per message for its confirm,
// while PublishBatch writes every message first and then waits for all of
// their confirms, so the whole batch costs about one round trip. It
// returns nil only when the broker has confirmed every message. If a
// publish fails, later messages are not sent; the earlier ones were sent
// and their confirms are still awaited, and each one the broker did not
// confirm is listed in the returned error by index. A message whose
// confirm wait itself failed (for example ctx expired) may or may not
// have been delivered. Without confirms, it behaves like Publish in a loop
// and stops at the first error.
func (r *EventBus) PublishBatch(ctx context.Context, topic string, payloads [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkClosed(); err != nil {
		return err
	}
	if len(payloads) == 0 {
		return nil
	}
	if err := r.enableConfirms(topic); err != nil {
		return err
	}
	if err := r.ensureExchange(); err != nil {
		return err
	}

	if !r.publisherConfirms {
		for i, payload := range payloads {
			if err := r.ch.PublishWithContext(ctx, r.exchange, topic, false, false, r.publishing(ctx, payload)); err != nil {
				return fmt.Errorf("%w (message %d of %d on queue %q): %w", ErrPublishFailed, i, len(payloads), topic, err)
			}
		}
		return nil
	}

	confirmations := make([]*amqp.DeferredConfirmation, 0, len(payloads))
	var errs []error
	for i, payload := range payloads {
		c, err := r.ch.PublishWithDeferredConfirmWithContext(ctx, r.exchange, topic, false, false, r.publishing(ctx, payload))
		if err != nil {
			errs = append(errs, fmt.Errorf("%w (message %d of %d on queue %q; later messages not sent): %w", ErrPublishFailed, i, len(payloads), topic, err))
			break
		}
		confirmations = append(confirmations, c)
	}
	for i, c := range confirmations {
		if err := waitConfirm(ctx, topic, c); err != nil {
			errs = append(errs, fmt.Errorf("message %d of %d: %w", i, len(payloads), err))
		}
	}
	return errors.Join(errs...)
}

// enableConfirms switches the channel into confirm mode once, before the
// first publish, when WithPublisherConfirms is set.
func (r *EventBus) enableConfirms(topic string) error {
	if !r.publisherConfirms {
		return nil
	}
	r.confirmOnce.Do(func() {
		r.confirmErr = r.ch.Confirm(false)
	})
	if r.confirmErr != nil {
		return fmt.Errorf("%w for queue %q: %w", ErrConfirmFailed, topic, r.confirmErr)
	}
	return nil
}

// publishing builds the AMQP message for payload, carrying ctx's trace
// context in its headers.
func (r *EventBus) publishing(ctx context.Context, payload []byte) amqp.Publishing {
	headers := make(amqp.Table)
	otel.GetTextMapPropagator().Inject(ctx, amqpHeadersCarrier(headers))
	return amqp.Publishing{
		ContentType:  "application/octet-stream",
		DeliveryMode: amqp.Persistent,
		Headers:      headers,
		Body:         payload,
	}
}

// waitConfirm waits for the broker's ack or nack of one published message.
func waitConfirm(ctx context.Context, topic string, confirmation *amqp.DeferredConfirmation) error {
	ok, err := confirmation.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("%w on queue %q: %w", ErrConfirmFailed, topic, err)
	}
	if !ok {
		return fmt.Errorf("%w to queue %q", ErrPublishNacked, topic)
	}
	return nil
}

// Subscribe implements modulex.EventBus. It declares the target queue and then
// consumes messages from it in a background routine. The queue is declared as
// durable and non-exclusive so the adapter works out of the box. If the caller
// cancels the supplied context, the consumer goroutine exits.
//
// Messages are acknowledged manually: a successful handler call acks the
// message, and a failing handler call nacks it and logs the error. The nack
// does not request requeue unless the handler's error is (or wraps)
// context.Canceled or context.DeadlineExceeded -- in that case the handler
// did not actually fail to process the message, it aborted because its
// context ended, so the message is requeued for a future attempt instead of
// being treated as a poison message. Requeuing is otherwise deliberately
// not attempted since a persistently failing handler would otherwise
// redeliver the same message forever; this matches the acknowledge-and-log
// policy used by the other EventBus adapters in this module (see
// watermill.EventBus.Subscribe).
//
// Subscribe fails if SubscribeWithOptions has already been called on this
// EventBus: RabbitMQ's per-consumer Qos default is scoped to the whole
// channel and stays changed for every consumer created afterward, so a
// plain consumer created after a pooled one would silently inherit the
// pool's prefetch instead of the channel's original value. Use a dedicated
// *amqp.Channel (and EventBus) for plain subscriptions made after any
// SubscribeWithOptions call.
func (r *EventBus) Subscribe(ctx context.Context, topic string, handler modulex.EventHandler) error {
	return r.subscribe(ctx, topic, handler, nil, 0)
}

// SubscribeWithOptions enables opt-in bounded concurrent processing. RabbitMQ
// prefetch is set to Workers plus QueueCapacity, messages are acknowledged or
// nacked only after their handler completes, and processing order is not
// guaranteed when Workers is greater than one.
//
// Calling SubscribeWithOptions changes this channel's default prefetch for
// every consumer created afterward, for the rest of this EventBus's
// lifetime; see Subscribe's doc comment for why a plain Subscribe call made
// after this one is rejected.
func (r *EventBus) SubscribeWithOptions(ctx context.Context, topic string, handler modulex.EventHandler, options workerpool.Options) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe to queue %q: %w", topic, modulex.ErrHandlerNil)
	}
	if err := r.checkClosed(); err != nil {
		return fmt.Errorf("%w to queue %q: %w", ErrSubscribeFailed, topic, err)
	}
	return poolsub.Subscribe(ctx, options, fmt.Sprintf("failed to subscribe to queue %q", topic), func(processor *workerpool.Processor) error {
		return r.subscribe(ctx, topic, handler, processor, options.Workers+options.QueueCapacity)
	})
}

// subscribe declares topic and starts consuming it. prefetch configures the
// channel's Qos immediately before the consumer is created; 0 (used by plain
// Subscribe) leaves the channel's existing prefetch untouched entirely,
// since the channel may be shared with code outside this EventBus that
// depends on its own Qos setting (see NewEventBus's doc comment) and plain
// Subscribe must not silently override it. If prefetch is 0 but a prior
// call with prefetch > 0 already changed the channel's default (see
// qosOwnedByPool), startConsumer rejects the call instead of silently
// creating a consumer bound by that leaked prefetch. See consumeMu's doc
// comment for why the Qos call, when made, must happen atomically with
// Consume.
func (r *EventBus) subscribe(ctx context.Context, topic string, handler modulex.EventHandler, processor *workerpool.Processor, prefetch int) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe to queue %q: %w", topic, modulex.ErrHandlerNil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkClosed(); err != nil {
		return fmt.Errorf("%w to queue %q: %w", ErrSubscribeFailed, topic, err)
	}

	if _, err := r.ch.QueueDeclare(
		topic, // name
		true,  // durable
		false, // autoDelete
		false, // exclusive
		false, // noWait
		nil,   // args
	); err != nil {
		return fmt.Errorf("%w %q: %w", ErrQueueDeclare, topic, err)
	}
	if err := r.bindQueue(topic, topic); err != nil {
		return err
	}

	tag, msgs, err := r.startConsumer(ctx, topic, prefetch)
	if err != nil {
		return err
	}

	subCtx, cancel := context.WithCancel(ctx)
	stopped, err := r.registerConsumer(tag, cancel)
	if err != nil {
		cancel()
		_ = r.ch.Cancel(tag, false)
		return fmt.Errorf("%w to queue %q: %w", ErrSubscribeFailed, topic, err)
	}

	subscope.WarnIfBounded(ctx, r.logger, slog.String(logKeyQueue, topic))
	go func() {
		r.consumeLoop(subCtx, consumeLoopConfig{
			tag:       tag,
			topic:     topic,
			handler:   handler,
			msgs:      msgs,
			cancel:    cancel,
			stopped:   stopped,
			processor: processor,
		})
		subscope.NoteStopped(ctx, r.logger, slog.String(logKeyQueue, topic))
	}()
	return nil
}

func (r *EventBus) checkClosed() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return modulex.ErrEventBusClosed
	}
	return nil
}

func (r *EventBus) nextConsumerTag() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The tag includes this *EventBus's own pointer address, not just a
	// per-instance counter: a documented supported pattern is multiple
	// EventBus instances sharing one *amqp.Channel, and a bare
	// "modulex-consumer-N" tag would then collide across instances (every
	// instance's own nextTag starts at 0). A duplicate consumer tag is a
	// channel-level AMQP protocol error that closes the entire shared
	// channel -- not just rejects the one Consume call -- so this must be
	// unique per instance, not merely per call on one instance.
	tag := fmt.Sprintf("modulex-consumer-%p-%d", r, r.nextTag)
	r.nextTag++
	return tag
}

// configureConsumerQoS applies or validates channel prefetch while holding
// r.consumeMu.
func (r *EventBus) configureConsumerQoS(topic string, prefetch int) error {
	if prefetch > 0 {
		if err := r.ch.Qos(prefetch, 0, false); err != nil {
			return fmt.Errorf("%w (prefetch for queue %q): %w", ErrConsumeFailed, topic, err)
		}
		// Recorded only on success: this Qos call has now changed the
		// channel's default prefetch for every consumer created after it,
		// for the remaining lifetime of this EventBus. There is no way to
		// read the prior value back in order to restore it once this
		// subscription stops, so the leaked default is treated as
		// permanent for this channel.
		r.qosOwnedByPool = true
		return nil
	}
	if r.qosOwnedByPool {
		return fmt.Errorf("%w on queue %q: %w; a plain Subscribe consumer created now would silently inherit it "+
			"instead of the channel's original prefetch. Use a dedicated *amqp.Channel for plain Subscribe calls made after "+
			"SubscribeWithOptions on this EventBus", ErrConsumeFailed, topic, ErrPrefetchChanged)
	}
	return nil
}

func (r *EventBus) startConsumer(ctx context.Context, topic string, prefetch int) (string, <-chan amqp.Delivery, error) {
	tag := r.nextConsumerTag()

	// Qos and Consume must be applied atomically with respect to other
	// Subscribe/SubscribeWithOptions calls on this shared channel: Qos with
	// global=false takes effect for every consumer created after the call
	// (not only the one immediately following it), so an interleaved Qos
	// call from another goroutine here would leak its prefetch onto this
	// consumer (or vice versa). consumeMu is acquired via select so a
	// caller's ctx can still interrupt the wait instead of blocking forever
	// behind a stalled Qos/Consume broker round trip held by another
	// goroutine.
	select {
	case r.consumeMu <- struct{}{}:
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	defer func() { <-r.consumeMu }()

	if err := r.configureConsumerQoS(topic, prefetch); err != nil {
		return "", nil, err
	}

	msgs, err := r.ch.Consume(
		topic, // queue
		tag,   // consumer name
		false, // auto-ack (messages are acked/nacked manually below)
		false, // exclusive
		false, // no-local
		false, // no-wait
		nil,   // args
	)
	if err != nil {
		return "", nil, fmt.Errorf("%w on queue %q: %w", ErrConsumeFailed, topic, err)
	}
	return tag, msgs, nil
}

func (r *EventBus) registerConsumer(tag string, cancel context.CancelFunc) (chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return nil, modulex.ErrEventBusClosed
	}
	if r.active == 0 {
		r.stopped = make(chan struct{})
	}
	r.active++
	r.tags = append(r.tags, tag)
	r.cancels = append(r.cancels, cancel)
	return r.stopped, nil
}

type consumeLoopConfig struct {
	tag       string
	topic     string
	handler   modulex.EventHandler
	msgs      <-chan amqp.Delivery
	cancel    context.CancelFunc
	stopped   chan struct{}
	processor *workerpool.Processor
}

func (r *EventBus) consumeLoop(ctx context.Context, cfg consumeLoopConfig) {
	defer r.finishConsumer(ctx, cfg.tag, cfg.msgs, cfg.cancel, cfg.stopped, cfg.processor)
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-cfg.msgs:
			if !ok {
				return
			}
			if cfg.processor == nil {
				r.handleDelivery(cfg.topic, cfg.handler, &d)
			} else {
				r.submitDelivery(ctx, cfg.topic, cfg.handler, &d, cfg.processor)
			}
		}
	}
}

// finishConsumer tears down one consumer when its loop exits: it cancels the
// consumer at the broker, returns deliveries the loop never read, drains
// processor (if any), and marks the consumer stopped.
func (r *EventBus) finishConsumer(ctx context.Context, tag string, msgs <-chan amqp.Delivery, cancel context.CancelFunc, stopped chan struct{},
	processor *workerpool.Processor) {
	cancel()
	// Cancel this consumer at the broker whenever this loop exits, for
	// any reason: ctx cancellation (including Close's own cancel, or an
	// unrelated subscription-scoped context such as the caller's
	// SIGTERM ctx being cancelled before Close ever runs), or msgs
	// being closed because the channel/connection died. Without this,
	// the broker keeps the consumer (and its prefetched, unacked
	// messages) registered and pinned indefinitely after this goroutine
	// has already stopped reading from msgs. This is the only place
	// that cancels tag -- Close no longer does it directly -- so a tag
	// is never cancelled twice (RabbitMQ returns a channel-level error
	// for cancelling an already-cancelled/unknown consumer tag, which
	// -- like the duplicate-tag problem this adapter's unique tags
	// already guard against -- would take down the whole shared
	// channel).
	if err := r.ch.Cancel(tag, false); err == nil {
		r.requeueUnread(ctx, tag, msgs)
	}
	if processor != nil {
		// ctx is usually already cancelled here (that is why the loop
		// exited), so drain in-flight deliveries on a context that keeps
		// its values but not its cancellation.
		_ = processor.Close(context.WithoutCancel(ctx))
	}
	r.mu.Lock()
	r.active--
	if r.active == 0 {
		close(stopped)
	}
	r.mu.Unlock()
}

// requeueUnread returns to their queues the deliveries the broker sent tag
// that its loop never read. Without it they stay unacknowledged, invisible to
// every other consumer, until the channel closes, which on a long-lived
// shared channel can be never. After a successful Cancel the client closes
// msgs once its buffer is drained, so this returns.
func (r *EventBus) requeueUnread(ctx context.Context, tag string, msgs <-chan amqp.Delivery) {
	for d := range msgs {
		if err := d.Nack(false, true); err != nil {
			r.logger.ErrorContext(ctx, "failed to requeue unread message",
				slog.String(logKeyConsumerTag, tag), slog.Any(logKeyError, err))
		}
	}
}

// isContextDoneErr reports whether err is (or wraps) context.Canceled or
// context.DeadlineExceeded. handleDelivery and submitDelivery use this to
// requeue a message whose handler failed because its context ended, rather
// than nacking it without requeue: a well-behaved handler that aborts and
// returns ctx.Err() when its context ends did not actually fail to process
// the message, and without requeuing (and with no dead-letter exchange
// configured) the message would otherwise be lost rather than redelivered
// once a consumer is available to actually run it to completion.
func isContextDoneErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (r *EventBus) submitDelivery(ctx context.Context, topic string, handler modulex.EventHandler, d *amqp.Delivery, processor *workerpool.Processor) {
	// ctx (the consume loop's subscription-scoped context) is submitted to
	// the pool only to schedule/bound the Submit call itself; the handler
	// invocation below instead uses r.handlerCtx as its base (see
	// handlerCtx's doc comment) so that cancelling the subscription's own
	// context does not, by itself, cancel a handler that is already
	// running. Header extraction is deferred to the worker goroutine below
	// so it runs in parallel across workers instead of serializing on this
	// single consume-loop goroutine.
	_, err := processor.Submit(ctx, func(context.Context) (herr error) {
		msgCtx := r.deliveryContext(d)

		// This defer guarantees the delivery is always resolved (acked or
		// nacked) exactly once, even if handler panics: workerpool.runTask's
		// own recover happens after this closure has already unwound, which
		// would otherwise skip the Ack/Nack below entirely. The panic is
		// re-thrown after nacking so workerpool still records it as a failed
		// task via its own panic recovery.
		defer func() {
			if p := recover(); p != nil {
				if nackErr := d.Nack(false, false); nackErr != nil {
					r.logger.ErrorContext(msgCtx, "failed to nack message after handler panic",
						slog.String(logKeyQueue, topic),
						slog.Any(logKeyError, nackErr),
					)
				}
				panic(p)
			}
			r.resolveDelivery(msgCtx, topic, d, herr)
		}()

		return handler(msgCtx, d.Body)
	})
	if err != nil {
		// The handler never ran here (the pool rejected the submission
		// itself, e.g. because the subscription is shutting down), so the
		// message is requeued for redelivery rather than dropped.
		r.logger.ErrorContext(ctx, "worker pool rejected message, requeuing for redelivery",
			slog.String(logKeyQueue, topic),
			slog.Any(logKeyError, err),
		)
		if nackErr := d.Nack(false, true); nackErr != nil {
			r.logger.ErrorContext(ctx, "failed to nack rejected message",
				slog.String(logKeyQueue, topic),
				slog.Any(logKeyError, nackErr),
			)
		}
	}
}

func (r *EventBus) handleDelivery(topic string, handler modulex.EventHandler, d *amqp.Delivery) {
	msgCtx := r.deliveryContext(d)
	err := handlerpanic.Recover(func() error { return handler(msgCtx, d.Body) })
	r.resolveDelivery(msgCtx, topic, d, err)
}

// deliveryContext builds the context a handler runs under for d. r.handlerCtx
// (not the consume loop's subscription-scoped context) is the base, so
// cancelling the subscription's own context does not cancel a handler
// invocation out from under it; see handlerCtx's doc comment. Trace context
// carried in d's headers is layered on top.
func (r *EventBus) deliveryContext(d *amqp.Delivery) context.Context {
	headers := d.Headers
	if headers == nil {
		headers = make(amqp.Table)
	}
	return otel.GetTextMapPropagator().Extract(r.handlerCtx, amqpHeadersCarrier(headers))
}

// resolveDelivery acknowledges d when the handler succeeded (herr == nil) and
// otherwise logs herr and nacks it, requeuing only when herr is a context
// ending error (see isContextDoneErr).
func (r *EventBus) resolveDelivery(msgCtx context.Context, topic string, d *amqp.Delivery, herr error) {
	if herr != nil {
		requeue := isContextDoneErr(herr)
		r.logger.ErrorContext(msgCtx, "handler error, message nacked",
			slog.String(logKeyQueue, topic),
			slog.Any(logKeyError, herr),
			slog.Bool(logKeyRequeue, requeue),
		)
		if nackErr := d.Nack(false, requeue); nackErr != nil {
			r.logger.ErrorContext(msgCtx, "failed to nack message",
				slog.String(logKeyQueue, topic),
				slog.Any(logKeyError, nackErr),
			)
		}
		return
	}
	if ackErr := d.Ack(false); ackErr != nil {
		r.logger.ErrorContext(msgCtx, "failed to ack message",
			slog.String(logKeyQueue, topic),
			slog.Any(logKeyError, ackErr),
		)
	}
}

// Close implements modulex.EventBus. It cancels all active queue consumers
// (each consumeLoop goroutine cancels its own consumer tag at the broker as
// it exits; see consumeLoop) and waits for their goroutines to exit, bounded
// by ctx, before returning. It does not close the underlying *amqp.Channel
// or its connection, which the caller owns.
//
// In-flight handler invocations are given a separate context (see
// handlerCtx) that is not tied to any individual subscription's own
// context, so they are not cancelled merely because Close has started;
// instead, if ctx itself is done before those handlers finish, handlerCtx
// is cancelled too, bounding how long a stuck handler can keep Close
// waiting.
//
// Close is idempotent, but only a Close that completed its wait returns
// early on a later call: a Close whose ctx expired while handlers were
// still in flight returns the timeout error without marking the bus
// closed, so a retry with a fresh ctx waits again on the same consume
// loops rather than reporting success while those handlers still run. The
// teardown side effects (cancelling the subscription contexts) happen only
// on the first call; every call rejects new publishes/subscriptions from
// the moment it starts.
func (r *EventBus) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	var cancels []context.CancelFunc
	if !r.closing {
		r.closing = true
		cancels = append([]context.CancelFunc(nil), r.cancels...)
		r.tags = nil
		r.cancels = nil
	}
	stopped := r.stopped
	r.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	if r.handlerCancel != nil {
		// Cancel handlerCtx (and so any in-flight handler invocation using
		// it) once ctx itself is done, without tying it to any individual
		// subscription's context. context.AfterFunc runs the function
		// immediately if ctx is already done, and the returned stop is
		// safe to call even after that has already happened.
		stop := context.AfterFunc(ctx, r.handlerCancel)
		defer stop()
	}

	if stopped != nil {
		if err := busshutdown.Wait(ctx, stopped, "rabbitmq"); err != nil {
			return err
		}
	}

	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

var (
	_ modulex.EventBus        = (*EventBus)(nil)
	_ modulex.Publisher       = (*EventBus)(nil)
	_ modulex.Subscriber      = (*EventBus)(nil)
	_ modulex.DurableConsumer = (*EventBus)(nil)
)
