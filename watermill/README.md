# Modulex Watermill EventBus Adapter

This package provides a `modulex.EventBus` implementation backed by
[Watermill](https://watermill.io/) via its in-memory `gochannel.GoChannel`
Pub/Sub.

## Usage

```go
import (
    watermilladapter "github.com/mediusfy/modulex/watermill"
)

eb := watermilladapter.NewEventBus(64, false, false)
manager, err := modulex.NewManager(modulex.WithEventBus(eb), modulex.WithLogger(logger))
if err != nil {
    return err
}
```

## Behavior

- `NewEventBus(bufferSize, persistent, debug)` creates an in-memory
  `gochannel.GoChannel` Pub/Sub with the given output channel buffer size,
  persistence flag, and debug logging toggle.
- `Publish` wraps the payload in a Watermill message, injects OpenTelemetry
  trace context into `msg.Metadata`, and publishes it to the topic.
- `Subscribe` registers a background consumer on the topic. The caller's
  `ctx` governs the subscription's lifetime. Handler errors and panics are
  logged and the message is acknowledged to prevent redelivery.
- `SubscribeWithOptions` is `Subscribe` with a bounded `workerpool`: up to
  `Workers` handlers run at once and `QueueCapacity` messages wait; order is
  not guaranteed with more than one worker. Messages are acknowledged only
  after the handler returns (or panics), and messages rejected by the pool
  are nacked for redelivery.
- `Close` cancels all active subscriptions, waits for running handlers
  (including those accepted by a worker pool), and closes the underlying
  `GoChannel`.

## Testing

The adapter tests run in memory with no external broker:

```bash
go test ./watermill/...
```
