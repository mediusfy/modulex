package nats

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/workerpool"
)

// SubscribeDurableWithOptions is SubscribeDurable with opt-in bounded
// concurrent processing: up to options.Workers handlers run at once for this
// subscription, and up to options.QueueCapacity fetched messages wait for a
// free worker. Everything else (consumer identity, replay, ack decisions,
// nack backoff, dead-lettering, panic recovery and Close) behaves exactly as
// documented on SubscribeDurable.
//
// What changes is ordering. Messages of one subscription are no longer
// resolved in delivery order once Workers is greater than one: a later
// message can be acked before an earlier one that is still running, and a
// nacked message is redelivered behind messages that were fetched after it.
// Use this only for messages that are independent of each other; keep
// SubscribeDurable for streams whose consumers rely on order.
//
// No message is acknowledged before its handler returns. Every fetched
// message that is waiting for a worker, or running, is kept alive with
// in-progress acks every AckWait/2 (see WithDurableAckWait), so a full pool
// does not cause redelivery to a competing consumer. Because of that, the
// pull loop fetches its next batch only after the current one has been
// handed to the pool; WithDurableBatchSize at or above Workers keeps every
// worker busy.
//
// When the subscription ends (ctx is cancelled or Close is called), fetched
// messages whose handlers have not started are nacked at once so another
// consumer can take them; handlers already running finish, and Close waits
// for them. As with SubscribeDurable, a running handler sees its ctx
// cancelled at that point and should wind down promptly.
//
// A WithDurableBatchSize below options.Workers is accepted but logged as a
// warning, since such a subscription can never keep every worker busy.
func (j *JetStreamEventBus) SubscribeDurableWithOptions(ctx context.Context, topic string, handler modulex.DurableHandler,
	options workerpool.Options, opts ...modulex.DurableSubscribeOption) error {
	if handler == nil {
		return fmt.Errorf("failed to subscribe durably to %q: %w", topic, modulex.ErrHandlerNil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	processor, err := workerpool.New(options)
	if err != nil {
		return fmt.Errorf("failed to subscribe durably to %q: invalid worker options: %w", topic, err)
	}
	if j.durableBatchSize < options.Workers {
		j.logger.WarnContext(ctx, "durable batch size is below the worker count; some workers will stay idle",
			slog.String(logKeyTopic, topic),
			slog.Int(logKeyBatchSize, j.durableBatchSize),
			slog.Int(logKeyWorkers, options.Workers),
		)
	}
	if err := j.subscribeDurable(ctx, topic, handler, processor, opts); err != nil {
		// Nothing was ever submitted, so Close returns at once; WithoutCancel
		// keeps ctx's values without letting its cancellation cut that short.
		_ = processor.Close(context.WithoutCancel(ctx))
		return err
	}
	return nil
}

// concurrentDurableConsumeLoop is durableConsumeLoop for a subscription with
// a worker pool. It fetches a batch, hands each message to processor
// (blocking while the pool is full), and fetches again. On exit it waits for
// every accepted handler to finish before signalling durableWG, so Close
// still waits for in-flight handlers.
func (j *JetStreamEventBus) concurrentDurableConsumeLoop(ctx context.Context, stream, topic, consumerName string, sub *nats.Subscription,
	handler modulex.DurableHandler, processor *workerpool.Processor) {
	defer j.durableWG.Done()

	ka := j.startInflightKeepAlive(ctx, topic, consumerName)
	defer func() {
		// ctx is usually already cancelled here (that is why the loop
		// exited), so drain on a context that keeps its values but not its
		// cancellation. Handlers that have not started hand their message
		// back; running ones finish and resolve theirs.
		_ = processor.Close(context.WithoutCancel(ctx))
		ka.stop()
	}()

	backoff := initialDurableFetchBackoff
	for ctx.Err() == nil {
		// See durableConsumeLoop for why Fetch is bounded by MaxWait rather
		// than ctx.
		msgs, err := sub.Fetch(j.durableBatchSize, nats.MaxWait(j.durableFetchWait))
		if err != nil {
			next, stop := j.handleDurableFetchError(ctx, stream, topic, consumerName, err, backoff)
			if stop {
				return
			}
			backoff = next
			continue
		}
		backoff = initialDurableFetchBackoff

		ka.add(msgs)
		for i, msg := range msgs {
			// msgs[i] was not accepted, so it and every later message are
			// still pending and are handed back; earlier ones belong to
			// the pool, which resolves or hands back each of them.
			if !j.trySubmitDurableMessage(ctx, topic, consumerName, msg, handler, processor, ka) {
				ka.handBack(msgs[i:]...)
				return
			}
		}
	}
}

// trySubmitDurableMessage hands msg to processor and reports whether the
// pool accepted it. It reports false when the pool did not accept it (ctx ended while waiting for capacity, or the pool
// is closed); the caller then hands msg and the rest of its batch back.
func (j *JetStreamEventBus) trySubmitDurableMessage(ctx context.Context, topic, consumerName string, msg *nats.Msg,
	handler modulex.DurableHandler, processor *workerpool.Processor, ka *inflightKeepAlive) bool {
	_, err := processor.Submit(ctx, func(context.Context) error {
		// A task dequeued after the subscription ended never runs its
		// handler: the message goes straight back to the server, as the
		// ordered loop does for the unstarted rest of its batch.
		if ctx.Err() != nil {
			ka.handBack(msg)
			return nil
		}
		// handleDurableMessage recovers handler panics itself, so the
		// message is always resolved and workerpool never sees a panic.
		j.handleDurableMessage(ctx, topic, consumerName, msg, handler, func() { ka.resolve(msg) })
		return nil
	})
	return err == nil
}

// inflightKeepAlive is batchKeepAlive for concurrent subscriptions: it sends
// in-progress acks for every fetched message that has not been resolved yet,
// whichever batch it came from and whether it is queued or running.
type inflightKeepAlive struct {
	mu       sync.Mutex
	pending  map[*nats.Msg]struct{}
	onErr    func(action string, err error)
	done     chan struct{}
	finished chan struct{}
}

func (j *JetStreamEventBus) startInflightKeepAlive(ctx context.Context, topic, consumerName string) *inflightKeepAlive {
	ka := &inflightKeepAlive{
		pending: make(map[*nats.Msg]struct{}),
		onErr: func(action string, err error) {
			j.logger.WarnContext(ctx, "failed to "+action+" durable message",
				slog.String(logKeyTopic, topic),
				slog.String(logKeyConsumer, consumerName),
				slog.Any(logKeyError, err),
			)
		},
		done:     make(chan struct{}),
		finished: make(chan struct{}),
	}
	interval := j.durableKeepAliveInterval()
	go func() {
		defer close(ka.finished)
		if interval <= 0 {
			<-ka.done
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ka.done:
				return
			case <-ticker.C:
				ka.heartbeat()
			}
		}
	}()
	return ka
}

// add starts extending msgs.
func (ka *inflightKeepAlive) add(msgs []*nats.Msg) {
	ka.mu.Lock()
	defer ka.mu.Unlock()
	for _, msg := range msgs {
		ka.pending[msg] = struct{}{}
	}
}

// resolve stops extending msg; it must be called before msg is acked,
// nacked or dead-lettered, so a heartbeat can never follow the decision.
func (ka *inflightKeepAlive) resolve(msg *nats.Msg) {
	ka.mu.Lock()
	delete(ka.pending, msg)
	ka.mu.Unlock()
}

// handBack nacks each still-pending message in msgs so it is redelivered now
// rather than after AckWait. A message already resolved is left alone.
func (ka *inflightKeepAlive) handBack(msgs ...*nats.Msg) {
	ka.mu.Lock()
	defer ka.mu.Unlock()
	for _, msg := range msgs {
		if _, ok := ka.pending[msg]; !ok {
			continue
		}
		delete(ka.pending, msg)
		if err := msg.Nak(); err != nil {
			ka.onErr("hand back unprocessed", err)
		}
	}
}

// heartbeat sends InProgress for every unresolved message, holding mu so it
// cannot interleave with a resolve of the same message.
func (ka *inflightKeepAlive) heartbeat() {
	ka.mu.Lock()
	defer ka.mu.Unlock()
	for msg := range ka.pending {
		if err := msg.InProgress(); err != nil {
			ka.onErr("extend ack deadline of", err)
		}
	}
}

// stop ends the heartbeat goroutine and waits for it.
func (ka *inflightKeepAlive) stop() {
	close(ka.done)
	<-ka.finished
}
