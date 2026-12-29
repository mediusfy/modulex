package rabbitmq

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/poolsub"
	"github.com/mediusfy/modulex/workerpool"
)

// SubscribeDurableWithOptions is SubscribeDurable with opt-in bounded
// concurrent processing: up to options.Workers handlers run at once for this
// subscription, and up to options.QueueCapacity delivered messages wait for a
// free worker. The consumer's prefetch is Workers plus QueueCapacity, so the
// broker never hands this subscription more messages than the pool can hold.
// Everything else (queue naming, consumer identity, replay, ack decisions,
// retry backoff, delivery limit, dead-lettering, panic recovery and Close)
// behaves exactly as documented on SubscribeDurable.
//
// What changes is ordering. Messages of one subscription are no longer
// resolved in delivery order once Workers is greater than one: a later
// message can be acked before an earlier one that is still running, and a
// Nacked message goes back to the queue behind messages delivered after it.
// Use this only for messages that are independent of each other; keep
// SubscribeDurable for queues whose consumers rely on order.
//
// No message is acknowledged before its handler returns. A Nacked message
// holds its worker for the retry backoff before it is returned, so long
// backoffs with many failing messages reduce throughput rather than
// reordering further.
//
// When the subscription ends (ctx is cancelled or Close is called), the
// consumer is cancelled at the broker and every delivered message whose
// handler has not started is returned to the queue at once, without waiting
// for running handlers, so another consumer can take it; handlers already
// running finish, and Close waits for them.
func (r *EventBus) SubscribeDurableWithOptions(ctx context.Context, topic string, handler modulex.DurableHandler,
	options workerpool.Options, opts ...modulex.DurableSubscribeOption) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, modulex.ErrHandlerNil)
	}
	return poolsub.Subscribe(ctx, options, fmt.Sprintf("failed to subscribe durably to %q", topic), func(processor *workerpool.Processor) error {
		return r.subscribeDurable(ctx, topic, handler, processor, options.Workers+options.QueueCapacity, opts)
	})
}

// submitDurableDelivery hands d to processor and records it in pending
// until a worker claims it. A task the pool dequeues after the subscription
// ended never runs its handler, and a delivery the pool does not accept at
// all is returned to the queue too.
func (r *EventBus) submitDurableDelivery(ctx context.Context, queue string, handler modulex.DurableHandler, d *amqp.Delivery,
	processor *workerpool.Processor, pending *pendingDeliveries) {
	pending.add(d)
	_, err := processor.Submit(ctx, func(context.Context) error {
		// The loop hands back every unclaimed delivery when the
		// subscription ends, so a delivery it already returned is skipped.
		if !pending.claim(d) {
			return nil
		}
		if ctx.Err() != nil {
			r.handBack(ctx, queue, d)
			return nil
		}
		// handleDurableDelivery recovers handler panics itself, so d is
		// always resolved and workerpool never sees a panic.
		r.handleDurableDelivery(ctx, queue, handler, d)
		return nil
	})
	// claim fails when a worker or handBackAll already took d; then d is
	// resolved by that owner and must not be handed back a second time.
	if err != nil && pending.claim(d) {
		r.handBack(ctx, queue, d)
	}
}

// handBack returns d, whose handler never ran, to its queue. It uses Nack,
// not Reject: from RabbitMQ 4.3 a basic.nack requeue does not raise a quorum
// queue's x-delivery-count, so a message handed back at shutdown keeps its
// attempts.
func (r *EventBus) handBack(ctx context.Context, queue string, d *amqp.Delivery) {
	if err := d.Nack(false, true); err != nil {
		r.logger.ErrorContext(ctx, "failed to return unprocessed durable message to its queue",
			slog.String(logKeyQueue, queue), slog.Any(logKeyError, err))
	}
}

// pendingDeliveries holds the deliveries a concurrent durable subscription
// has handed to its pool whose handlers have not started. Exactly one of a
// worker (claim) and the loop's shutdown (handBackAll) takes each one, so
// every delivery is resolved once.
type pendingDeliveries struct {
	mu   sync.Mutex
	byID map[uint64]*amqp.Delivery
}

func newPendingDeliveries() *pendingDeliveries {
	return &pendingDeliveries{byID: make(map[uint64]*amqp.Delivery)}
}

func (p *pendingDeliveries) add(d *amqp.Delivery) {
	p.mu.Lock()
	p.byID[d.DeliveryTag] = d
	p.mu.Unlock()
}

// claim removes d and reports whether it was still pending.
func (p *pendingDeliveries) claim(d *amqp.Delivery) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byID[d.DeliveryTag]; !ok {
		return false
	}
	delete(p.byID, d.DeliveryTag)
	return true
}

// handBackAll returns every unclaimed delivery to its queue at once, so
// messages waiting behind running handlers need not wait for them.
func (p *pendingDeliveries) handBackAll(ctx context.Context, r *EventBus, queue string) {
	p.mu.Lock()
	unclaimed := make([]*amqp.Delivery, 0, len(p.byID))
	for tag, d := range p.byID {
		delete(p.byID, tag)
		unclaimed = append(unclaimed, d)
	}
	p.mu.Unlock()
	// Nack outside the lock: a slow broker must not hold up a worker's
	// claim, and each delivery is already owned by this call.
	for _, d := range unclaimed {
		r.handBack(ctx, queue, d)
	}
}
