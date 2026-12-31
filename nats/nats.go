// Package nats provides a Modulex EventBus adapter backed by NATS.
package nats

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/busshutdown"
	"github.com/mediusfy/modulex/internal/handlerpanic"
	"github.com/mediusfy/modulex/internal/poolsub"
	"github.com/mediusfy/modulex/internal/subscope"
	"github.com/mediusfy/modulex/workerpool"
)

const (
	// logKeyTopic is the structured log key for the NATS subject/topic name.
	logKeyTopic = "topic"
	// logKeyError is the structured log key for an error value.
	logKeyError = "error"
)

// EventBus implements modulex.EventBus by wrapping a concrete NATS connection.
type EventBus struct {
	conn    *nats.Conn
	logger  *slog.Logger
	subsMu  sync.Mutex
	closing bool
	closed  bool
	subs    []*nats.Subscription
	cancels []context.CancelFunc

	// handlersWG tracks in-flight invocations of Subscribe handlers (one Add
	// per delivered message, for the duration of that message's handler
	// call) so Close can wait for them to finish instead of returning while
	// a handler is still running — matching the pattern the JetStream and
	// RabbitMQ EventBus adapters in this module already use (see
	// JetStreamEventBus.durableWG and rabbitmq.EventBus's active/stopped
	// bookkeeping).
	handlersWG sync.WaitGroup

	// processors are the worker pools of SubscribeWithOptions
	// subscriptions, closed by Close once every handler has finished.
	processors []*workerpool.Processor
}

// Option configures an EventBus during construction.
type Option func(*EventBus)

// WithLogger sets the logger used to report handler errors encountered while
// consuming messages. If not provided, or if nil, slog.Default() is used.
func WithLogger(logger *slog.Logger) Option {
	return func(n *EventBus) {
		n.logger = logger
	}
}

// NewEventBus instantiates the NATS event bus driver.
//
// The EventBus does not take ownership of conn: the caller creates and closes
// the underlying *nats.Conn, typically after modulex.Manager.StopModules has
// closed the EventBus. This lets a single connection be shared across
// multiple concerns outside the module lifecycle if desired.
func NewEventBus(conn *nats.Conn, opts ...Option) *EventBus {
	n := &EventBus{conn: conn, logger: slog.Default()}
	for _, opt := range opts {
		if opt != nil {
			opt(n)
		}
	}
	if n.logger == nil {
		n.logger = slog.Default()
	}
	return n
}

// Publish implements modulex.EventBus.
func (n *EventBus) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// The NATS connection is safe for concurrent use by multiple goroutines.
	msg := nats.NewMsg(topic)
	msg.Data = payload

	// Propagate the active trace context into NATS message headers so subscribers
	// can continue the span across process boundaries.
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(msg.Header))

	return n.conn.PublishMsg(msg)
}

// Subscribe implements modulex.EventBus. It registers a NATS subscription,
// adapting the incoming message to the generic EventHandler signature.
//
// The subscriber's context is propagated into the handler. If the incoming NATS
// message carries W3C trace context headers, they are extracted and merged so
// OpenTelemetry span continuity is preserved across the broker.
//
// NATS core has no acknowledgement semantics, so a failing handler cannot be
// redelivered or retried by the broker. The error is logged so failures are
// visible instead of silently discarded; this mirrors the acknowledge-and-log
// policy used by the other EventBus adapters in this module (see
// rabbitmq.EventBus.Subscribe and watermill.EventBus.Subscribe).
//
// Subscribe fails once Close has been called on this EventBus: registering a
// new subscription on an already-closed bus (for example one whose
// underlying *nats.Conn the caller has since torn down) would otherwise
// create a consumer Close has no further opportunity to wait for or clean
// up.
func (n *EventBus) Subscribe(ctx context.Context, topic string, handler modulex.EventHandler) error {
	return n.subscribe(ctx, topic, handler, nil)
}

// SubscribeWithOptions is Subscribe with opt-in bounded concurrent
// processing: up to options.Workers handlers run at once for this
// subscription, and up to options.QueueCapacity messages wait for a free
// worker. Processing order is not guaranteed when Workers is greater than
// one.
//
// Core NATS has no acknowledgement or redelivery, so the pool changes only
// where handlers run, not delivery semantics: handler errors and panics are
// logged as with Subscribe. When the pool is full, the subscription's
// delivery goroutine waits for room, and further messages accumulate in the
// NATS client's pending buffer for this subscription. Once that buffer's
// limits are reached the client drops messages and reports a slow consumer
// (nats.ErrSlowConsumer) through the connection's error handler, so size
// Workers and QueueCapacity for the expected rate.
//
// When the subscription ends (ctx is cancelled or Close is called), messages
// already accepted by the pool still run; Close waits for them, bounded by
// its ctx. See Subscribe for how ctx governs the subscription's lifetime.
func (n *EventBus) SubscribeWithOptions(ctx context.Context, topic string, handler modulex.EventHandler, options workerpool.Options) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe to %s: %w", topic, modulex.ErrHandlerNil)
	}
	return poolsub.Subscribe(ctx, options, fmt.Sprintf("failed to subscribe to %s", topic), func(processor *workerpool.Processor) error {
		return n.subscribe(ctx, topic, handler, processor)
	})
}

// subscribe registers the NATS subscription. A nil processor runs handler on
// the subscription's own delivery goroutine; a non-nil one runs it on the
// pool, which this EventBus closes once the subscription ends.
func (n *EventBus) subscribe(ctx context.Context, topic string, handler modulex.EventHandler, processor *workerpool.Processor) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe to %s: %w", topic, modulex.ErrHandlerNil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	n.subsMu.Lock()
	defer n.subsMu.Unlock()
	if n.closing || n.closed {
		return fmt.Errorf("failed to subscribe to %s: %w", topic, modulex.ErrEventBusClosed)
	}

	subCtx, cancel := context.WithCancel(ctx)
	sub, err := n.conn.Subscribe(topic, n.buildSubscribeCallback(subCtx, topic, handler, processor))
	if err != nil {
		cancel()
		return fmt.Errorf("failed to subscribe to %s: %w", topic, err)
	}

	n.subs = append(n.subs, sub)
	n.cancels = append(n.cancels, cancel)
	if processor != nil {
		n.processors = append(n.processors, processor)
	}

	// The subscription lives until Close or until ctx ends. Unsubscribe
	// when ctx ends, rather than keep delivering messages to handlers whose
	// context is already cancelled, and say so in the log.
	subscope.WarnIfBounded(ctx, n.logger, slog.String(logKeyTopic, topic))
	stop := n.watchSubscribeContext(ctx, topic, sub, processor)
	// Close unregisters the callback, so a closed bus is not kept reachable
	// by a long-lived ctx (stop's bool result is not needed).
	n.cancels = append(n.cancels, func() { stop() })
	return nil
}

func (n *EventBus) buildSubscribeCallback(subCtx context.Context, topic string, handler modulex.EventHandler, processor *workerpool.Processor) nats.MsgHandler {
	return func(msg *nats.Msg) {
		// Every invocation of the handler is tracked via handlersWG,
		// guarded by the same subsMu that Close takes before setting
		// closing and starting its wait, so that: (1) a message delivered
		// after Close has already set closing is dropped instead of
		// invoking the handler on what may be a torn-down subscription,
		// and (2) any Add that does happen is guaranteed to happen before
		// Close observes closing and calls handlersWG.Wait, satisfying
		// sync.WaitGroup's "Add before the relevant Wait" requirement.
		n.subsMu.Lock()
		if n.closing || n.closed {
			n.subsMu.Unlock()
			return
		}
		n.handlersWG.Add(1)
		n.subsMu.Unlock()

		if processor == nil {
			defer n.handlersWG.Done()
			n.handle(subCtx, topic, handler, msg)
			return
		}
		n.submit(subCtx, topic, handler, msg, processor)
	}
}

func (n *EventBus) watchSubscribeContext(ctx context.Context, topic string, sub *nats.Subscription, processor *workerpool.Processor) func() bool {
	return context.AfterFunc(ctx, func() {
		n.subsMu.Lock()
		closed := n.closing || n.closed
		if !closed {
			_ = sub.Unsubscribe()
		}
		n.subsMu.Unlock()
		if !closed {
			subscope.NoteStopped(ctx, n.logger, slog.String(logKeyTopic, topic))
			if processor != nil {
				// Let accepted handlers finish, then stop the workers.
				// A callback still in flight finds the pool closed and
				// logs the drop.
				_ = processor.Close(context.WithoutCancel(ctx))
			}
		}
	})
}

// handle runs handler for msg and logs its error or panic.
func (n *EventBus) handle(subCtx context.Context, topic string, handler modulex.EventHandler, msg *nats.Msg) {
	msgCtx := messageContext(subCtx, msg)
	// handlerpanic.Recover converts a panicking handler into an error so
	// it is reported through the same "handler error" log line as any
	// other handler failure, instead of a separate log shape — see the
	// package doc comment's acknowledge-and-log policy note.
	if err := handlerpanic.Recover(func() error { return handler(msgCtx, msg.Data) }); err != nil {
		n.logger.ErrorContext(msgCtx, "handler error",
			slog.String(logKeyTopic, topic),
			slog.Any(logKeyError, err),
		)
	}
}

// submit hands msg to processor, waiting for room. The handlersWG slot taken
// by the caller is released when the handler finishes, or at once if the pool
// does not accept msg (the subscription ended while waiting for room); core
// NATS cannot redeliver it, so that drop is logged.
func (n *EventBus) submit(subCtx context.Context, topic string, handler modulex.EventHandler, msg *nats.Msg, processor *workerpool.Processor) {
	_, err := processor.Submit(subCtx, func(context.Context) error {
		defer n.handlersWG.Done()
		n.handle(subCtx, topic, handler, msg)
		return nil
	})
	if err != nil {
		n.handlersWG.Done()
		n.logger.WarnContext(subCtx, "worker pool did not accept message; core NATS cannot redeliver it",
			slog.String(logKeyTopic, topic),
			slog.Any(logKeyError, err),
		)
	}
}

// messageContext returns the subscriber context enriched with any trace context
// carried by NATS message headers. The subscriber context is always used as the
// base so cancellation is respected even when no headers are present.
func messageContext(base context.Context, msg *nats.Msg) context.Context {
	if msg.Header == nil {
		return base
	}
	return otel.GetTextMapPropagator().Extract(base, propagation.HeaderCarrier(msg.Header))
}

// Close implements modulex.EventBus. It rejects any subsequent Subscribe
// call, unsubscribes all registered NATS subscriptions, and waits
// (bounded by ctx) for any handler invocations already in flight to finish
// before returning. It does not close the underlying *nats.Conn, which the
// caller owns.
func (n *EventBus) Close(ctx context.Context) error {
	n.subsMu.Lock()
	if n.closed {
		n.subsMu.Unlock()
		return nil
	}
	var (
		subs       []*nats.Subscription
		cancels    []context.CancelFunc
		processors []*workerpool.Processor
	)
	if !n.closing {
		n.closing = true
		subs = append([]*nats.Subscription(nil), n.subs...)
		cancels = append([]context.CancelFunc(nil), n.cancels...)
		processors = append([]*workerpool.Processor(nil), n.processors...)
		n.subs = nil
		n.cancels = nil
		n.processors = nil
	}
	n.subsMu.Unlock()

	for _, sub := range subs {
		_ = sub.Unsubscribe()
	}
	for _, cancel := range cancels {
		cancel()
	}

	err := busshutdown.WaitGroup(ctx, &n.handlersWG, "nats")
	// Close starts each pool's shutdown even when ctx has expired: the pool
	// then finishes its accepted tasks and stops its workers in the
	// background. Once the wait above succeeded every task is done, so
	// these return at once.
	for _, p := range processors {
		_ = p.Close(ctx)
	}
	if err == nil {
		n.subsMu.Lock()
		n.closed = true
		n.subsMu.Unlock()
	}
	return err
}

var (
	_ modulex.EventBus   = (*EventBus)(nil)
	_ modulex.Publisher  = (*EventBus)(nil)
	_ modulex.Subscriber = (*EventBus)(nil)
)
