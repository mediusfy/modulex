# Modulex Connect Adapter

`github.com/mediusfy/modulex/connect` is an optional adapter for
[Connect](https://connectrpc.com) (`connectrpc.com/connect`). It is the
Connect counterpart of the [`grpc`](../grpc) package and follows the same
contract: OpenTelemetry trace propagation, consistent domain-error-to-code
mapping that hides internal error text from callers, client-side sentinel
errors, and a `grpc.health.v1` health service backed by a
`modulex.Manager`'s real health and readiness checks.

It lives in its own Go module, so applications that don't use Connect never
download connect-go.

```bash
go get github.com/mediusfy/modulex/connect
```

## Usage

Connect handlers are plain `http.Handler`s, so there is no server type here:
serve them with `httpx.Serve`, which gives the Manager ownership of the
server's start and graceful shutdown.

```go
import (
    "net/http"
    "time"

    "github.com/mediusfy/modulex/httpx"
    modulexconnect "github.com/mediusfy/modulex/connect"
)

mux := http.NewServeMux()
mux.Handle(greetv1connect.NewGreetServiceHandler(svc,
    modulexconnect.HandlerOptions(errorMapping, modulexconnect.WithServerErrorLogger(logger))...))
mux.Handle(modulexconnect.NewHealthHandler(manager))

server := &http.Server{
    Addr:      ":8080",
    Handler:   mux,
    Protocols: modulexconnect.H2CProtocols(), // gRPC clients without TLS
}
handle, err := httpx.Serve(ctx, manager, "connect-server", server, 10*time.Second)
```

On the client side:

```go
client := greetv1connect.NewGreetServiceClient(http.DefaultClient, baseURL,
    modulexconnect.ClientOptions()...)

_, err := client.Greet(ctx, connect.NewRequest(&greetv1.GreetRequest{}))
if errors.Is(err, modulexconnect.ErrNotFound) {
    // ...
}
```

`httpx.Serve` closes connections still open when the shutdown timeout ends
(a long health `Watch`, for example) starting in `github.com/mediusfy/modulex`
v0.18.0; require v0.18.0 or later in your own `go.mod` to get that behavior.

An `ErrorMapping` maps a service's own errors to codes and falls back to
`DefaultErrorMapping`:

```go
func errorMapping(err error) connect.Code {
    if errors.Is(err, domain.ErrNoSuchUser) {
        return connect.CodeNotFound
    }
    return modulexconnect.DefaultErrorMapping(err)
}
```

## Behavior

- `ServerErrorInterceptor(mapping, opts...)` converts the error every unary
  and streaming handler returns into a `*connect.Error`. The caller sees the
  real text only for client-safe codes (`InvalidArgument`, `NotFound`,
  `AlreadyExists`, `PermissionDenied`, `Unauthenticated`, `Unavailable`,
  `DeadlineExceeded`, `Canceled`). Any other code is logged with its
  procedure and the caller gets `internal error`; `WithExposeInternalErrors()`
  turns that off. An error that already is a `*connect.Error` is sent
  unchanged. Without this interceptor Connect sends a plain handler error's
  text to the caller as `unknown`.
- `TranslateError` and `ClientErrorInterceptor()` turn a received
  `*connect.Error` into one of `ErrInvalidInput`, `ErrNotFound`,
  `ErrAlreadyExists`, `ErrPermissionDenied`, `ErrUnauthenticated`,
  `ErrUnavailable`, `ErrDeadlineExceeded`, `ErrCanceled` or `ErrInternal`.
  The result still unwraps to the original error, so `connect.CodeOf`,
  metadata and details keep working. Streaming calls are translated on
  `Send`, `Receive`, `CloseRequest` and `CloseResponse`; `io.EOF` is left
  alone.
- `TraceInterceptor()` injects the trace context into request headers on
  clients and extracts it into the handler's context on servers, using
  `otel.GetTextMapPropagator()`. **Call `otel.SetTextMapPropagator(...)` at
  startup**; the global default propagates nothing. It creates no spans: add
  `connectrpc.com/otelconnect` for spans and metrics.
- `HealthService` implements `grpchealth.Checker` and `grpchealth.Watcher`.
  The service name `""` runs the liveness checks, `"readiness"` runs the
  readiness checks, and any other name fails with `NotFound`. Each check is
  bounded by a timeout (5s, `WithCheckTimeout`), and `Watch` re-runs checks
  every 5s (`WithWatchInterval`), sending only changes. `NewHealthHandler`
  mounts it for Connect, gRPC and gRPC-Web clients.
- `HandlerOptions` and `ClientOptions` bundle the interceptors. Every
  interceptor ignores the side it doesn't apply to, so one
  `connect.WithInterceptors(...)` list can be shared.

## Testing

Tests run real Connect and gRPC-protocol round trips over loopback HTTP
(including h2c), with no external services:

```bash
cd connect && go test ./...
```

## Releases

This module is tagged separately from the root module, as `connect/vX.Y.Z`.
It needs a root release newer than v0.18.0, because it uses
`internal/rpc`, which v0.18.0 does not contain. See "Sub-package stability"
in [COMPATIBILITY.md](../COMPATIBILITY.md) for the release order and
`make check-nested-release MODULES=connect`, which checks the module builds
against the root version it requires before it is tagged.
