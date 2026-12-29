# Modulex RabbitMQ EventBus Adapter

This package provides a `modulex.EventBus` implementation backed by
[RabbitMQ](https://www.rabbitmq.com/) via `github.com/rabbitmq/amqp091-go`.

## Usage

```go
import (
    amqp "github.com/rabbitmq/amqp091-go"
    rabbitadapter "github.com/mediusfy/modulex/rabbitmq"
)

conn, err := amqp.Dial("amqp://guest:guest@localhost:5672/")
if err != nil {
    return err
}
defer conn.Close()

ch, err := conn.Channel()
if err != nil {
    return err
}
defer ch.Close()

eb := rabbitadapter.NewEventBus(ch,
    rabbitadapter.WithPublisherConfirms(),
    rabbitadapter.WithExchange("events"),
)
manager, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger))
if err != nil {
    return err
}
```

Durable consumption (requires `WithExchange`):

```go
err := eb.SubscribeDurable(ctx, "orders.created",
    func(ctx context.Context, msg modulex.DurableMessage) modulex.AckDecision {
        if err := handle(ctx, msg.Payload); err != nil {
            return modulex.Nack
        }
        return modulex.Ack
    },
    modulex.WithConsumerName("billing"),
)
```

## Behavior

- `Publish` publishes a message to the default exchange using the topic as the
  routing key (or to the durable direct exchange configured via
  `WithExchange`). With `WithPublisherConfirms()`, `Publish` waits for the
  broker's confirmation before returning.
- `PublishBatch` publishes a slice of payloads to the topic in order and, when
  `WithPublisherConfirms()` is enabled, waits for all confirms at once.
- `Subscribe` starts a consumer on the named queue (bound to the `WithExchange`
  exchange when configured) and invokes the handler for each delivered message.
- `SubscribeWithOptions` is `Subscribe` with a bounded `workerpool`: up to
  `Workers` handlers run at once and `QueueCapacity` messages wait; order is
  not guaranteed with more than one worker.
- `SubscribeDurable` implements `modulex.DurableConsumer` when built with
  `WithExchange` (otherwise returning `ErrExchangeRequired`). Each consumer
  name gets a durable quorum queue `<topic>.<consumer>` with prefetch 1:
  - `Ack` acknowledges the message.
  - `Nack` retries the message after `WithDurableRetryBackoff` (default `500ms`,
    doubling, capped at `30s`) up to `WithDurableMaxDeliver` attempts (default
    `5`).
  - `DeadLetter` (or exhausting `WithDurableMaxDeliver`) routes the message to
    `<topic>.<consumer>` plus `WithDurableDeadLetterSuffix` (default `.dlq`;
    pass `""` to discard instead).
- `SubscribeDurableWithOptions` is `SubscribeDurable` with a bounded
  `workerpool`: prefetch is `Workers + QueueCapacity`, up to `Workers`
  handlers run at once, and every message is still resolved only after its
  handler returns, with the same retry, delivery limit and dead-letter
  handling. Order is not kept with more than one worker. When the
  subscription ends, delivered messages whose handlers have not started go
  back to the queue at once.
- `Close` cancels the internal consumer goroutines and waits for running
  handlers, including those accepted by a worker pool.

## Testing

The adapter tests connect to a live RabbitMQ broker. By default they target
`amqp://guest:guest@localhost:5672/`. Set `RABBITMQ_URL` to use a different
broker. Tests skip gracefully when no broker is available.

```bash
RABBITMQ_URL=amqp://guest:guest@localhost:5672/ go test ./rabbitmq/...
```
