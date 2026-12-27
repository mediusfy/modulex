// Package connect provides an optional Connect (connectrpc.com/connect)
// adapter for Modulex: OpenTelemetry trace propagation, consistent
// domain-error-to-code mapping that hides internal error text from callers,
// client-side translation of received errors into sentinel errors, and a
// grpc.health.v1 health service backed by a modulex.Manager's real
// registered health and readiness checks.
//
// It is the Connect counterpart of the grpc package and follows the same
// contract, so a service can move between the two without changing how its
// errors, traces or health look to callers.
//
// # Module boundary
//
// The adapter lives in its own Go module (github.com/mediusfy/modulex/connect)
// so applications that do not use Connect never download or link
// connectrpc.com/connect. The core github.com/mediusfy/modulex package does
// not import it.
//
// # Serving
//
// Connect handlers are plain net/http handlers, so this package has no server
// type of its own: mount the handlers on an http.ServeMux and run the
// *http.Server with httpx.Serve, which already gives the Manager ownership of
// its start and graceful shutdown. Set the server's Protocols to
// H2CProtocols() when gRPC clients must reach it without TLS.
//
// # What this package provides
//
//   - TraceInterceptor injects the active trace context into outgoing
//     request headers on clients, and extracts it into the handler's context
//     on servers, for unary and streaming RPCs, using
//     otel.GetTextMapPropagator(). It only propagates context; for spans and
//     metrics use connectrpc.com/otelconnect alongside it.
//   - ServerErrorInterceptor maps the error a handler returns to a
//     *connect.Error through an ErrorMapping. For CodeInternal and
//     CodeUnknown the caller gets a generic "internal error" message and the
//     real error is logged, unless WithExposeInternalErrors is set.
//   - TranslateError and ClientErrorInterceptor turn a received
//     *connect.Error back into one of this package's sentinel errors (for
//     errors.Is) while keeping connect.CodeOf working on the result.
//   - HealthService implements grpchealth.Checker by running a
//     HealthChecker's checks on every call; NewHealthHandler mounts it.
//   - HandlerOptions and ClientOptions bundle the interceptors.
package connect
