# Modulex Kafka EventBus Adapter

This package provides a `modulex.EventBus` and `modulex.DurableConsumer`
backed by [Apache Kafka](https://kafka.apache.org/), using the pure-Go client
[franz-go](https://github.com/twmb/franz-go).

It is a separate Go module, `github.com/mediusfy/modulex/kafka`, so the core
`github.com/mediusfy/modulex` module does not depend on franz-go.

```bash
go get github.com/mediusfy/modulex/kafka
```

## Usage

```go
import (
    "github.com/twmb/franz-go/pkg/kgo"
    "github.com/mediusfy/modulex/kafka"
)

eb, err := kafka.NewEventBus([]string{"localhost:9092"},
    kafka.WithLogger(logger),
    kafka.WithClientOptions(kgo.ClientID("billing")), // TLS, SASL, ...
)
if err != nil {
    return err
}
manager, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger))
```

Durable consumption:

```go
err := eb.SubscribeDurable(ctx, "orders.created",
    func(ctx context.Context, msg modulex.DurableMessage) modulex.AckDecision {
        if err := handle(ctx, msg.Payload); err != nil {
            return modulex.Nack
        }
        return modulex.Ack
    },
    modulex.WithConsumerName("billing"),
    modulex.WithReplayPolicy(modulex.ReplayAll),
)
```

## Behavior

Unlike the `nats` and `rabbitmq` adapters, which wrap a connection you own,
the Kafka `EventBus` creates and owns its clients: one producer, and one
consumer client per subscription. `Close` closes them all.
`WithClientOptions` must not set `kgo.ConsumerGroup`; the bus picks each
subscription's group (`NewEventBus` returns `ErrConsumerGroupOption`).

- `Publish` writes the payload with no key and waits for the broker's
  acknowledgement (franz-go's defaults: idempotent, `acks=all`).
  `PublishWithKey` sets a record key; records with the same key keep their
  relative order. The trace context is carried in record headers.
- `Subscribe` is broadcast: every subscriber receives every message published
  after it subscribed. No consumer group, no committed offsets, and handler
  errors are only logged.
- `SubscribeWithOptions` is `Subscribe` with a bounded `workerpool`: up to
  `Workers` handlers run at once and up to `QueueCapacity` messages wait for a
  free worker; `Close` waits for accepted handlers.
- `SubscribeDurable` joins the consumer group named by `WithConsumerName`:
  - `Ack` marks the offset; marked offsets are committed in the background, on
    rebalance and on `Close` (at-least-once).
  - `Nack` retries the same record in place with exponential backoff
    (`WithDurableRetryBackoff`, default 500ms, capped at 30s) up to
    `WithDurableMaxDeliver` attempts (default 5), then dead-letters it. A
    retried record holds back the records behind it in its partition.
  - `DeadLetter` republishes the record to `<topic>.dlq`
    (`WithDurableDeadLetterSuffix`) with `modulex-original-topic`,
    `modulex-original-partition`, `modulex-original-offset` and
    `modulex-delivery-count` headers, then commits past it.
  - Nothing waits while rebalances are blocked: a record waiting for a
    retry or a dead-letter write rewinds its partition and the other
    partitions carry on, so a down dead-letter topic holds back only that
    partition. A poll is also cut off at half the rebalance timeout.
  - On stop, unfinished partitions are committed at their first unresolved
    record, so a restart resumes there.
  - `ReplayAll` starts a new group at the oldest retained record;
    `ReplayNew` at records published from the time of the call.

Topics are not created by the adapter. Create them (including the
dead-letter topics) ahead of time, or pass
`kafka.WithClientOptions(kgo.AllowAutoTopicCreation())` to a cluster that
allows it.

## Testing

The tests run against franz-go's in-process fake cluster (`kfake`), so they
need no broker:

```bash
cd kafka && go test -race ./...
```
