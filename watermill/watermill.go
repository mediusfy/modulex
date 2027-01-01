// Package watermill provides a Modulex EventBus adapter backed by
// Watermill, bridging its Publisher/Subscriber pairs to the EventBus
// interface.
package watermill

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/pubsub/gochannel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/busshutdown"
	"github.com/mediusfy/modulex/internal/handlerpanic"
	"github.com/mediusfy/modulex/internal/poolsub"
	"github.com/mediusfy/modulex/internal/subscope"
	"github.com/mediusfy/modulex/workerpool"
)

// EventBus implements modulex.EventBus using Watermill's Channel.
type EventBus struct {
	pubSub *gochannel.GoChannel
	logger watermill.LoggerAdapter

	mu        sync.Mutex
	wg        sync.WaitGroup
	closeOnce sync.Once
	closed    bool
	nextSubID uint64
	subs      map[uint64]subscription
}

type subscription struct {
	cancel    context.CancelFunc
	processor *workerpool.Processor
}

// NewEventBus creates a configured in-memory Channel PubSub.
func NewEventBus(bufferSize int64, persistent, debug bool) *EventBus {
	logger := watermill.NewStdLogger(debug, debug)

	pubSub := gochannel.NewGoChannel(
		gochannel.Config{
			OutputChannelBuffer: bufferSize,
			Persistent:          persistent,
		},
		logger,
	)

	return &EventBus{
		pubSub: pubSub,
		logger: logger,
		subs:   make(map[uint64]subscription),
	}
}

// Publish generates a Watermill-compatible message and sends it.
//
// It deliberately does not attach ctx to the outgoing message via
// msg.SetContext: with the in-process GoChannel pubsub this EventBus wraps,
// a handler may run well after Publish's caller has already returned (e.g.
// an HTTP request whose context is cancelled the moment its response is
// written), so propagating that ctx verbatim would hand the handler a
// context that can carry an unrelated deadline, values, or an unexpected
// early cancellation, and one this EventBus's own Close never cancels.
// Instead, only trace/span context is carried across, injected into the
// message's Metadata the same way the NATS and RabbitMQ EventBus adapters
// in this module propagate otel context via message headers (see
// nats/jetstream.go's Inject/Extract). The handler instead runs under a
// context derived from its own subscription's lifetime; see subscribe.
func (w *EventBus) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return fmt.Errorf("watermill publish failed: %w", modulex.ErrEventBusClosed)
	}

	msg := message.NewMessage(watermill.NewUUID(), payload)
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(msg.Metadata))

	if err := w.pubSub.Publish(topic, msg); err != nil {
		return fmt.Errorf("watermill publish failed: %w", err)
	}
	return nil
}

// Subscribe listens to a topic and handles messages in the background.
//
// ctx governs the subscription's lifetime as well as this call: cancelling
// ctx stops the subscription and releases its goroutine, exactly like
// calling EventBus.Close would for it. This means a bounded or per-call
// context (e.g. one scoped only to a module's Init phase, cancelled via a
// deferred cancel() shortly after Subscribe returns) will silently end the
// subscription early. Pass a context whose lifetime you intend the
// subscription to share — typically the same long-lived context used for
// the surrounding Manager's InitModules/StartModules call, or
// context.Background() paired with relying on EventBus.Close() alone to
// stop it.
func (w *EventBus) Subscribe(ctx context.Context, topic string, handler modulex.EventHandler) error {
	return w.subscribe(ctx, topic, handler, nil)
}

// SubscribeWithOptions subscribes with an opt-in bounded processor. Handler
// errors retain Watermill's existing acknowledge-and-log policy. Messages are
// acknowledged only after the handler returns. Processing order is not
// guaranteed when Workers is greater than one. See Subscribe's doc comment
// for how ctx governs this subscription's lifetime, including after this
// call returns.
func (w *EventBus) SubscribeWithOptions(ctx context.Context, topic string, handler modulex.EventHandler, options workerpool.Options) error {
	if handler == nil {
		return fmt.Errorf("watermill subscription failed: %w", modulex.ErrHandlerNil)
	}
	return poolsub.Subscribe(ctx, options, "watermill subscription failed", func(processor *workerpool.Processor) error {
		return w.subscribe(ctx, topic, handler, processor)
	})
}

func (w *EventBus) subscribe(ctx context.Context, topic string, handler modulex.EventHandler, processor *workerpool.Processor) error {
	if handler == nil {
		return fmt.Errorf("watermill subscription failed: %w", modulex.ErrHandlerNil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("watermill subscription failed: %w", modulex.ErrEventBusClosed)
	}
	w.mu.Unlock()

	messages, err := w.pubSub.Subscribe(ctx, topic)
	if err != nil {
		return fmt.Errorf("watermill subscription failed: %w", err)
	}

	// Derive the subscription context from the caller so cancellation
	// propagates correctly through the subscription lifecycle. The stored
	// cancel func is still invoked by Close() to speed up shutdown.
	subCtx, cancel := context.WithCancel(ctx)

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		cancel()
		return fmt.Errorf("watermill subscription failed: %w", modulex.ErrEventBusClosed)
	}
	subID := w.nextSubID
	w.nextSubID++
	w.subs[subID] = subscription{cancel: cancel, processor: processor}
	w.wg.Add(1)
	w.mu.Unlock()

	if endsIn, bounded := subscope.Bounded(ctx); bounded {
		w.logger.Info(subscope.BoundedMessage, watermill.LogFields{"topic": topic, "ends_in": endsIn.String()})
	}
	go func() {
		w.consume(subCtx, subID, cancel, messages, handler, processor)
		if err := ctx.Err(); err != nil {
			w.logger.Error(subscope.StoppedMessage, err, watermill.LogFields{"topic": topic})
		}
	}()

	return nil
}

// consume is the per-subscription loop started by subscribe. It reads
// messages until subCtx is done or messages is closed, then releases the
// subscription's resources.
func (w *EventBus) consume(subCtx context.Context, subID uint64, cancel context.CancelFunc, messages <-chan *message.Message,
	handler modulex.EventHandler, processor *workerpool.Processor) {
	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.subs, subID)
		w.mu.Unlock()
		if processor != nil {
			// subCtx is usually already cancelled here (that is why the loop
			// exited), so drain in-flight messages on a context that keeps
			// its values but not its cancellation.
			_ = processor.Close(context.WithoutCancel(subCtx))
		}
		w.wg.Done()
	}()

	for {
		select {
		case <-subCtx.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if processor == nil {
				w.handleMessage(subCtx, handler, msg)
			} else {
				w.submitMessage(subCtx, handler, msg, processor)
			}
		}
	}
}

// extractMessageContext derives a handler context from subCtx (this
// subscription's own lifetime, cancelled by Close), not from the publisher's
// original ctx (see Publish's doc comment for why that ctx must not reach the
// handler directly). Only trace/span context, carried via msg.Metadata, is
// layered on top.
func extractMessageContext(subCtx context.Context, msg *message.Message) context.Context {
	return otel.GetTextMapPropagator().Extract(subCtx, propagation.MapCarrier(msg.Metadata))
}

// handleMessage runs handler for msg on the consume loop's own goroutine and
// always acknowledges msg, whether the handler succeeded, failed or panicked.
func (w *EventBus) handleMessage(subCtx context.Context, handler modulex.EventHandler, msg *message.Message) {
	msgCtx := extractMessageContext(subCtx, msg)
	if err := handlerpanic.Recover(func() error { return handler(msgCtx, msg.Payload) }); err != nil {
		w.logger.Error("handler error, message acknowledged to prevent redelivery", err, nil)
	}
	msg.Ack()
}

// submitMessage hands msg to processor. subCtx is submitted so that a Submit
// call blocked waiting for pool capacity is released by EventBus.Close()
// (which cancels subCtx). If the pool rejects the message, it is nacked for
// redelivery.
func (w *EventBus) submitMessage(subCtx context.Context, handler modulex.EventHandler, msg *message.Message, processor *workerpool.Processor) {
	_, err := processor.Submit(subCtx, func(context.Context) (herr error) {
		// This defer guarantees msg.Ack() always runs, even if
		// handler panics: workerpool.runTask's own recover
		// happens after this closure has already unwound, which
		// would otherwise leave msg permanently unresolved. The
		// panic is re-thrown after acking so workerpool still
		// records it as a failed task via its own recovery.
		defer func() {
			if p := recover(); p != nil {
				msg.Ack()
				panic(p)
			}
			if herr != nil {
				w.logger.Error("handler error, message acknowledged to prevent redelivery", herr, nil)
			}
			msg.Ack()
		}()
		return handler(extractMessageContext(subCtx, msg), msg.Payload)
	})
	if err != nil {
		w.logger.Error("worker pool rejected message, nacking for redelivery", err, nil)
		msg.Nack()
	}
}

// Close cancels all active subscriptions, waits for running handlers to exit,
// and shuts down the underlying Channel.
func (w *EventBus) Close(ctx context.Context) error {
	var closeErr error

	w.closeOnce.Do(func() {
		// Snapshot and clear cancels under lock, and mark closed before
		// WaitGroup.Wait can run so no concurrent subscribe can Add(1)
		// after Close has begun waiting.
		w.mu.Lock()
		w.closed = true
		cancels := make([]context.CancelFunc, 0, len(w.subs))
		for _, sub := range w.subs {
			cancels = append(cancels, sub.cancel)
		}
		w.subs = make(map[uint64]subscription)
		w.mu.Unlock()

		// Signal all loops to stop
		for _, cancel := range cancels {
			cancel()
		}

		// Close channel to unblock any receivers sitting on <-messages
		if err := w.pubSub.Close(); err != nil {
			closeErr = fmt.Errorf("failed to close watermill pubsub: %w", err)
		}
	})

	// Wait for background worker goroutines to finish with context timeout
	// support even if pubSub.Close returned an error.
	waitErr := busshutdown.WaitGroup(ctx, &w.wg, "watermill eventbus")
	return errors.Join(closeErr, waitErr)
}

var (
	_ modulex.EventBus   = (*EventBus)(nil)
	_ modulex.Publisher  = (*EventBus)(nil)
	_ modulex.Subscriber = (*EventBus)(nil)
)
