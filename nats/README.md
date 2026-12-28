# Modulex NATS EventBus Adapter

This package provides a `modulex.EventBus` implementation backed by
[NATS](https://nats.io/).

## Usage

```go
import (
    "github.com/nats-io/nats.go"
    natsadapter "github.com/mediusfy/modulex/nats"
)

conn, err := nats.Connect(nats.DefaultURL)
if err != nil {
    return err
}
defer conn.Close()

eb := natsadapter.NewEventBus(conn)
manager, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger))
if err != nil {
    return err
}
```

## Behavior

- `Publish` maps directly to `conn.Publish(topic, payload)`.
- `Subscribe` creates a NATS subscription and adapts incoming messages to the
  generic `modulex.EventHandler` signature.
- `SubscribeWithOptions` is `Subscribe` with a bounded `workerpool`: up to
  `Workers` handlers run at once and `QueueCapacity` messages wait; order is
  not guaranteed with more than one worker. When the pool is full the
  subscription's pending buffer fills, and past its limits the NATS client
  drops messages and reports a slow consumer.
- `Close` unsubscribes all registered subscriptions and waits for running
  handlers, including those accepted by a worker pool.

## JetStream (`JetStreamEventBus`)

`NewJetStreamEventBus(js, opts...)` wraps a `nats.JetStreamContext` to provide
acknowledged `Publish` and durable consumption via `modulex.DurableConsumer`:

```go
js, err := conn.JetStream()
if err != nil {
    return err
}

eb := natsadapter.NewJetStreamEventBus(js,
    natsadapter.WithJetStreamLogger(logger),
    natsadapter.WithDurableMaxDeliver(5),
)

err = eb.SubscribeDurable(ctx, "orders.created",
    func(ctx context.Context, msg modulex.DurableMessage) modulex.AckDecision {
        if err := handle(ctx, msg.Payload); err != nil {
            return modulex.Nack
        }
        return modulex.Ack
    },
    modulex.WithConsumerName("billing"),
)
```

- `Subscribe` returns `ErrJetStreamSubscribeUnsupported`; use `nats.EventBus`
  for fire-and-forget subscriptions or `SubscribeDurable` for durable ones.
- `JetStreamEventBus` does not implement `PublishBatch` (`modulex.BatchPublisher`).
- `SubscribeDurable` creates or resumes a JetStream pull consumer named by
  `WithConsumerName` (required; `ErrDurableConsumerNameRequired` if empty) and
  processes each fetched batch in order before fetching the next.
- `SubscribeDurableWithOptions` runs fetched messages through a bounded
  `workerpool` (`Workers`, `QueueCapacity`), relaxing ordering while keeping
  in-progress acks and post-handler ack/nack/dead-letter semantics.
- JetStream options:
  - `WithJetStreamLogger(logger)` sets the structured logger.
  - `WithDurableMaxDeliver(n)` sets max delivery attempts (default `5`).
  - `WithDurableAckWait(d)` sets how long JetStream waits for ack/nack/term
    before redelivering (default `30s`).
  - `WithDurableBatchSize(n)` sets messages fetched per pull (default `10`).
  - `WithDurableFetchWait(d)` sets max wait per pull request (default `5s`).
  - `WithDurableDeadLetterSuffix(suffix)` sets the subject suffix for
    `DeadLetter` republishes (default `.DEAD`; pass `""` to disable
    republishing and only terminate the original message).

## Testing

The adapter tests start an embedded NATS server using
`github.com/nats-io/nats-server/v2/test`. Run them with:

```bash
go test ./nats/...
```
