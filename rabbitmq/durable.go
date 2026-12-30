package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/apperrors"
	"github.com/mediusfy/modulex/internal/subscope"
	"github.com/mediusfy/modulex/workerpool"
)

// Durable subscription errors.
const (
	// ErrExchangeRequired is returned by SubscribeDurable on an EventBus
	// built without WithExchange. The default exchange delivers a message
	// to exactly one queue, the one named after the topic, so it cannot
	// give each consumer name its own copy of a topic's messages.
	ErrExchangeRequired apperrors.Error = "rabbitmq: SubscribeDurable requires an EventBus built with WithExchange"
	// ErrConsumerNameRequired is returned by SubscribeDurable when no
	// consumer name was given with modulex.WithConsumerName.
	ErrConsumerNameRequired apperrors.Error = "rabbitmq: SubscribeDurable requires modulex.WithConsumerName"
	// ErrInvalidConsumerName is returned by SubscribeDurable for a consumer
	// name that could make two subscriptions share a queue or hide in a
	// queue list: one containing a dot or whitespace, or one whose queue
	// name would end with the dead-letter suffix.
	ErrInvalidConsumerName apperrors.Error = "rabbitmq: consumer name must not contain '.' or whitespace, or make the queue name end with the dead-letter suffix"
)

const (
	defaultMaxDeliver       = 5
	defaultRetryBackoff     = 500 * time.Millisecond
	maxRetryBackoff         = 30 * time.Second
	defaultDeadLetterSuffix = ".dlq"

	// durablePrefetch keeps one unacknowledged message per durable
	// consumer, so a Nacked message is redelivered before any later one
	// and the subscription keeps its order.
	durablePrefetch = 1

	// headerDeliveryCount is the header a quorum queue sets on a message
	// it delivers again: the number of earlier delivery attempts.
	headerDeliveryCount = "x-delivery-count"

	// Quorum queue arguments amqp091-go has no constants for.
	argDeliveryLimit      = "x-delivery-limit"
	argDeadLetterExchange = "x-dead-letter-exchange"
	argDeadLetterRoute    = "x-dead-letter-routing-key"

	logKeyConsumer      = "consumer"
	logKeyDecision      = "decision"
	logKeyDeliveryCount = "delivery_count"
	logKeyPanic         = "panic"
)

// WithExchange makes the EventBus route every message through the durable
// direct exchange name instead of RabbitMQ's default exchange. Publish and
// PublishBatch send to name with the topic as routing key, Subscribe and
// SubscribeWithOptions bind their queue (still named after the topic) to it,
// and SubscribeDurable becomes available: it binds one queue per consumer
// name, so each consumer name receives its own copy of every message.
//
// The exchange is declared on first use. Declaring an exchange that already
// exists with another type or durability is a channel error that closes
// the channel, so name must not be an existing non-direct exchange. An
// empty name keeps the default exchange.
func WithExchange(name string) Option {
	return func(r *EventBus) {
		r.exchange = name
	}
}

// WithDurableMaxDeliver sets the maximum number of delivery attempts
// (including the first) a SubscribeDurable subscription makes for a message
// its handler Nacks, before the message is dead-lettered. n must be
// positive; non-positive values are ignored and the default (5) is used.
//
// The limit is also set on the consumer's queue as its x-delivery-limit, so
// it holds when a consumer dies holding a message. Queue arguments are
// fixed when a queue is first declared: changing this value for an
// existing consumer name makes RabbitMQ reject the declaration and close
// the channel. Delete the queue, or use a new consumer name, to change it.
func WithDurableMaxDeliver(n int) Option {
	return func(r *EventBus) {
		if n > 0 {
			r.maxDeliver = n
		}
	}
}

// WithDurableRetryBackoff sets the delay before the first redelivery of a
// Nacked message. The delay doubles on each further attempt; every delay,
// the first included, is capped at 30s. The subscription holds the message
// for the delay before returning it, so the delay also holds back the
// messages behind it. d must be positive; non-positive values are ignored
// and the default (500ms) is used.
func WithDurableRetryBackoff(d time.Duration) Option {
	return func(r *EventBus) {
		if d > 0 {
			r.retryBackoff = min(d, maxRetryBackoff)
		}
	}
}

// WithDurableDeadLetterSuffix sets the suffix appended to a consumer's
// queue name to form its dead-letter queue. A durable subscription for
// topic "orders" and consumer "billing" consumes queue "orders.billing" and,
// with the default suffix ".dlq", dead-letters into "orders.billing.dlq".
//
// Pass an empty suffix to discard dead-lettered messages instead. Like
// WithDurableMaxDeliver, the suffix becomes a queue argument, so changing
// it for an existing consumer name is rejected by RabbitMQ.
func WithDurableDeadLetterSuffix(suffix string) Option {
	return func(r *EventBus) {
		r.deadLetterSuffix = suffix
	}
}

// SubscribeDurable implements modulex.DurableConsumer. It needs an EventBus
// built with WithExchange (see ErrExchangeRequired).
//
// Each consumer name gets a durable quorum queue named topic + "." +
// consumer name, bound to the exchange with topic as its routing key. So
// that two subscriptions never share a queue by accident, a consumer name
// must not contain a dot or whitespace, and the queue name must not end with the
// dead-letter suffix (ErrInvalidConsumerName).
//
//   - Acknowledgement: Ack acks the message. Nack returns it to the queue
//     after the retry backoff (see WithDurableRetryBackoff). DeadLetter
//     rejects it, and the broker moves it to the dead-letter queue.
//   - Consumer identity: the queue keeps unacknowledged messages across
//     restarts, and subscriptions sharing a consumer name compete for its
//     messages.
//   - Replay: a queue only holds messages published after it was bound, so
//     ReplayAll and ReplayNew both start a new consumer name at the
//     messages published from then on.
//   - Retry: a message is delivered at most WithDurableMaxDeliver times
//     (default 5). A Nack on the last attempt dead-letters it, and the
//     queue's x-delivery-limit does the same if a consumer dies holding it.
//     DurableMessage.DeliveryCount comes from the quorum queue's
//     x-delivery-count header.
//   - Ordering: each subscription holds one unacknowledged message at a
//     time and resolves it before the next is delivered.
//   - Dead-letter: rejected messages go through the default exchange to the
//     queue named by WithDurableDeadLetterSuffix (default ".dlq"), which
//     SubscribeDurable declares; with an empty suffix they are dropped.
//
// A handler that panics is recovered and treated as a Nack. Handlers run on
// the same context as Subscribe's handlers: it is not cancelled by ctx, only
// when Close runs out of time.
//
// SubscribeDurable sets the channel's per-consumer prefetch to 1, so, as
// after SubscribeWithOptions, a later plain Subscribe on this EventBus is
// rejected with ErrPrefetchChanged.
func (r *EventBus) SubscribeDurable(ctx context.Context, topic string, handler modulex.DurableHandler, opts ...modulex.DurableSubscribeOption) error {
	return r.subscribeDurable(ctx, topic, handler, nil, durablePrefetch, opts)
}

// subscribeDurable validates a durable subscription, declares its queues and
// starts its consume loop. processor is nil for SubscribeDurable, which
// resolves one message at a time; prefetch is the consumer's Qos.
func (r *EventBus) subscribeDurable(ctx context.Context, topic string, handler modulex.DurableHandler, processor *workerpool.Processor,
	prefetch int, opts []modulex.DurableSubscribeOption) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, modulex.ErrHandlerNil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var o modulex.DurableSubscribeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if strings.TrimSpace(o.ConsumerName) == "" {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, ErrConsumerNameRequired)
	}
	queue := topic + "." + o.ConsumerName
	// A dot in the consumer name would make the queue name ambiguous:
	// topic "a.b" with consumer "c" and topic "a" with consumer "b.c" would
	// share queue "a.b.c". Whitespace would make queue names hard to spot
	// and type. A queue name ending in the dead-letter suffix
	// could be another consumer's dead-letter queue.
	if strings.Contains(o.ConsumerName, ".") || strings.ContainsFunc(o.ConsumerName, unicode.IsSpace) || (r.deadLetterSuffix != "" && strings.HasSuffix(queue, r.deadLetterSuffix)) {
		return fmt.Errorf("failed to subscribe durably to %q as %q: %w", topic, o.ConsumerName, ErrInvalidConsumerName)
	}
	if r.exchange == "" {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, ErrExchangeRequired)
	}
	if err := r.checkClosed(); err != nil {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, err)
	}
	if err := r.ensureExchange(); err != nil {
		return err
	}

	if err := r.declareDurableQueue(queue); err != nil {
		return err
	}
	if err := r.bindQueue(queue, topic); err != nil {
		return err
	}

	tag, msgs, err := r.startConsumer(ctx, queue, prefetch)
	if err != nil {
		return err
	}
	subCtx, cancel := context.WithCancel(ctx)
	stopped, err := r.registerConsumer(tag, cancel)
	if err != nil {
		cancel()
		_ = r.ch.Cancel(tag, false)
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, err)
	}

	attrs := []slog.Attr{slog.String(logKeyQueue, queue), slog.String(logKeyConsumer, o.ConsumerName)}
	subscope.WarnIfBounded(ctx, r.logger, attrs...)
	go func() {
		r.durableConsumeLoop(subCtx, durableLoopConfig{
			tag: tag, queue: queue, handler: handler, msgs: msgs,
			cancel: cancel, stopped: stopped, processor: processor,
		})
		subscope.NoteStopped(ctx, r.logger, attrs...)
	}()
	return nil
}

type durableLoopConfig struct {
	tag       string
	queue     string
	handler   modulex.DurableHandler
	msgs      <-chan amqp.Delivery
	cancel    context.CancelFunc
	stopped   chan struct{}
	processor *workerpool.Processor
}

// durableConsumeLoop handles msgs until ctx ends or msgs closes: one at a
// time without a processor, otherwise by handing each to the pool.
func (r *EventBus) durableConsumeLoop(ctx context.Context, cfg durableLoopConfig) {
	defer r.finishConsumer(ctx, cfg.tag, cfg.msgs, cfg.cancel, cfg.stopped, cfg.processor)
	var pending *pendingDeliveries
	if cfg.processor != nil {
		pending = newPendingDeliveries()
		// Runs before finishConsumer, which waits for the pool: queued
		// deliveries go back to the queue first.
		defer pending.handBackAll(context.WithoutCancel(ctx), r, cfg.queue)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-cfg.msgs:
			if !ok {
				return
			}
			if cfg.processor == nil {
				r.handleDurableDelivery(ctx, cfg.queue, cfg.handler, &d)
			} else {
				r.submitDurableDelivery(ctx, cfg.queue, cfg.handler, &d, cfg.processor, pending)
			}
		}
	}
}

// ensureExchange declares the WithExchange exchange once. It does nothing
// without WithExchange.
func (r *EventBus) ensureExchange() error {
	if r.exchange == "" {
		return nil
	}
	r.exchangeMu.Lock()
	defer r.exchangeMu.Unlock()
	if r.exchangeReady {
		return nil
	}
	if err := r.ch.ExchangeDeclare(r.exchange, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
		return fmt.Errorf("failed to declare exchange %q: %w", r.exchange, err)
	}
	r.exchangeReady = true
	return nil
}

// bindQueue binds queue to the WithExchange exchange under routing key
// topic. It does nothing without WithExchange, where the default exchange
// already routes topic to the queue of that name.
func (r *EventBus) bindQueue(queue, topic string) error {
	if r.exchange == "" {
		return nil
	}
	if err := r.ensureExchange(); err != nil {
		return err
	}
	if err := r.ch.QueueBind(queue, topic, r.exchange, false, nil); err != nil {
		return fmt.Errorf("failed to bind queue %q to exchange %q: %w", queue, r.exchange, err)
	}
	return nil
}

// declareDurableQueue declares a durable consumer's quorum queue and, when
// a dead-letter suffix is set, its dead-letter queue.
func (r *EventBus) declareDurableQueue(queue string) error {
	// The broker dead-letters a message returned more than x-delivery-limit
	// times, so a limit of maxDeliver-1 allows maxDeliver deliveries. It is
	// a backstop for a consumer that dies holding a message:
	// handleDurableDelivery dead-letters a Nack itself once deliveryCount
	// (x-delivery-count + 1) reaches maxDeliver, so the broker limit is not
	// reached on the normal path.
	args := amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
		argDeliveryLimit:  int64(r.maxDeliver - 1),
	}
	if r.deadLetterSuffix != "" {
		dlq := queue + r.deadLetterSuffix
		if _, err := r.ch.QueueDeclare(dlq, true, false, false, false, nil); err != nil {
			return fmt.Errorf("failed to declare dead-letter queue %q: %w", dlq, err)
		}
		args[argDeadLetterExchange] = ""
		args[argDeadLetterRoute] = dlq
	}
	if _, err := r.ch.QueueDeclare(queue, true, false, false, false, args); err != nil {
		var amqpErr *amqp.Error
		if errors.As(err, &amqpErr) && amqpErr.Code == amqp.PreconditionFailed {
			return fmt.Errorf("failed to declare queue %q: it already exists with other arguments, so RabbitMQ closed the channel; "+
				"delivery limit and dead-letter suffix are fixed when a consumer name's queue is created: delete the queue or use a new consumer name: %w", queue, err)
		}
		return fmt.Errorf("failed to declare queue %q: %w", queue, err)
	}
	return nil
}

// handleDurableDelivery runs handler for d and resolves d by its decision.
// ctx is the subscription's context: it only cuts a retry backoff short.
func (r *EventBus) handleDurableDelivery(ctx context.Context, queue string, handler modulex.DurableHandler, d *amqp.Delivery) {
	msgCtx := r.deliveryContext(d)
	count := deliveryCount(d)
	msg := modulex.DurableMessage{Payload: d.Body, Redelivered: d.Redelivered || count > 1, DeliveryCount: count}
	decision := r.invokeDurableHandler(msgCtx, queue, handler, msg)

	var err error
	switch decision {
	case modulex.Ack:
		err = d.Ack(false)
	case modulex.DeadLetter:
		err = d.Reject(false)
	default:
		if decision != modulex.Nack {
			r.logger.ErrorContext(msgCtx, "durable handler returned an unknown decision, treating it as nack",
				slog.String(logKeyQueue, queue), slog.Int(logKeyDecision, int(decision)))
		}
		if count >= r.maxDeliver {
			r.logger.ErrorContext(msgCtx, "message reached its delivery limit, dead-lettering",
				slog.String(logKeyQueue, queue), slog.Int(logKeyDeliveryCount, count))
			err = d.Reject(false)
			break
		}
		r.waitBackoff(ctx, count)
		// Reject, not Nack: from RabbitMQ 4.3 a requeue by basic.nack no
		// longer raises x-delivery-count, so the message would never reach
		// the delivery limit. basic.reject counts as a failed delivery.
		err = d.Reject(true)
	}
	if err != nil {
		r.logger.ErrorContext(msgCtx, "failed to resolve durable message",
			slog.String(logKeyQueue, queue), slog.String(logKeyDecision, decision.String()), slog.Any(logKeyError, err))
	}
}

// invokeDurableHandler calls handler, treating a panic as a Nack.
func (r *EventBus) invokeDurableHandler(ctx context.Context, queue string, handler modulex.DurableHandler, msg modulex.DurableMessage) (decision modulex.AckDecision) {
	defer func() {
		if p := recover(); p != nil {
			r.logger.ErrorContext(ctx, "durable handler panicked, nacking for retry",
				slog.String(logKeyQueue, queue), slog.Any(logKeyPanic, p))
			decision = modulex.Nack
		}
	}()
	return handler(ctx, msg)
}

// waitBackoff waits before the redelivery that follows attempt number
// count, or until ctx ends.
func (r *EventBus) waitBackoff(ctx context.Context, count int) {
	delay := r.retryBackoff
	for i := 1; i < count && delay < maxRetryBackoff; i++ {
		delay *= 2
	}
	timer := time.NewTimer(min(delay, maxRetryBackoff))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// deliveryCount is the attempt number of d, starting at 1: one more than
// the quorum queue's x-delivery-count header, which counts earlier
// attempts and is absent on the first.
func deliveryCount(d *amqp.Delivery) int {
	switch v := d.Headers[headerDeliveryCount].(type) {
	case int64:
		return int(v) + 1
	case int32:
		return int(v) + 1
	case int:
		return v + 1
	default:
		return 1
	}
}
