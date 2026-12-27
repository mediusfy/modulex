package connect

import (
	"context"

	connectrpc "connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// traceInterceptor implements connect.Interceptor for TraceInterceptor.
type traceInterceptor struct{}

// TraceInterceptor returns an interceptor that propagates the OpenTelemetry
// trace context through HTTP request headers using
// otel.GetTextMapPropagator(), the same propagator the grpc, nats and
// rabbitmq adapters use. On a client it injects the caller's trace context
// into the request headers of every unary call and stream; on a handler it
// extracts the trace context from the request headers into the context the
// handler runs with, so a span started there continues the caller's trace.
//
// For a stream, the trace context is the caller's at the time the stream is
// opened. The composition root must call otel.SetTextMapPropagator at
// startup (for example with propagation.TraceContext{}); the global default
// propagates nothing.
//
// TraceInterceptor creates no spans. Use connectrpc.com/otelconnect for
// spans and metrics.
func TraceInterceptor() connectrpc.Interceptor {
	return traceInterceptor{}
}

func (traceInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, req connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		carrier := propagation.HeaderCarrier(req.Header())
		if req.Spec().IsClient {
			otel.GetTextMapPropagator().Inject(ctx, carrier)
		} else {
			ctx = otel.GetTextMapPropagator().Extract(ctx, carrier)
		}
		return next(ctx, req)
	}
}

func (traceInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
		conn := next(ctx, spec)
		// Request headers go out with the first message, so setting them
		// here, before the caller can Send, reaches the server.
		otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(conn.RequestHeader()))
		return conn
	}
}

func (traceInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return func(ctx context.Context, conn connectrpc.StreamingHandlerConn) error {
		ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(conn.RequestHeader()))
		return next(ctx, conn)
	}
}
