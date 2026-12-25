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

## Testing

The adapter tests start an embedded NATS server using
`github.com/nats-io/nats-server/v2/test`. Run them with:

```bash
go test ./nats/...
```
