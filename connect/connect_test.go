package connect_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connectrpc "connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/goleak"
	"google.golang.org/protobuf/types/known/wrapperspb"

	modulexconnect "github.com/mediusfy/modulex/connect"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

const (
	unaryProcedure  = "/test.v1.TestService/Unary"
	serverProcedure = "/test.v1.TestService/ServerStream"
	bidiProcedure   = "/test.v1.TestService/Bidi"

	secretText = "dial tcp db.internal:5432: password=hunter2"
)

var errMissing = errors.New("widget missing")

// testMapping maps errMissing to CodeNotFound and everything else through
// DefaultErrorMapping.
func testMapping(err error) connectrpc.Code {
	if errors.Is(err, errMissing) {
		return connectrpc.CodeNotFound
	}
	return modulexconnect.DefaultErrorMapping(err)
}

// handlerError picks the error a test handler returns from the request text.
func handlerError(msg string) error {
	switch msg {
	case "missing":
		return errMissing
	case "secret":
		return errors.New(secretText)
	case "exists":
		return connectrpc.NewError(connectrpc.CodeAlreadyExists, errors.New("widget exists"))
	default:
		return nil
	}
}

// traceRecorder records the trace ID each handler saw in its context.
type traceRecorder struct {
	traceIDs chan trace.TraceID
}

func newTraceRecorder() *traceRecorder {
	return &traceRecorder{traceIDs: make(chan trace.TraceID, 8)}
}

func (r *traceRecorder) record(ctx context.Context) {
	r.traceIDs <- trace.SpanContextFromContext(ctx).TraceID()
}

// newMux registers unary, server-streaming and bidi test procedures.
func newMux(rec *traceRecorder, opts ...connectrpc.HandlerOption) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(unaryProcedure, connectrpc.NewUnaryHandler(unaryProcedure,
		func(ctx context.Context, req *connectrpc.Request[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
			rec.record(ctx)
			if err := handlerError(req.Msg.GetValue()); err != nil {
				return nil, err
			}
			return connectrpc.NewResponse(wrapperspb.String("ok")), nil
		}, opts...))
	mux.Handle(serverProcedure, connectrpc.NewServerStreamHandler(serverProcedure,
		func(ctx context.Context, req *connectrpc.Request[wrapperspb.StringValue], stream *connectrpc.ServerStream[wrapperspb.StringValue]) error {
			rec.record(ctx)
			if err := stream.Send(wrapperspb.String("first")); err != nil {
				return err
			}
			return handlerError(req.Msg.GetValue())
		}, opts...))
	mux.Handle(bidiProcedure, connectrpc.NewBidiStreamHandler(bidiProcedure,
		func(ctx context.Context, stream *connectrpc.BidiStream[wrapperspb.StringValue, wrapperspb.StringValue]) error {
			rec.record(ctx)
			for {
				msg, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				if err := handlerError(msg.GetValue()); err != nil {
					return err
				}
				if err := stream.Send(msg); err != nil {
					return err
				}
			}
		}, opts...))
	return mux
}

// withTraceContext installs the W3C trace-context propagator for one test.
func withTraceContext(t *testing.T) {
	t.Helper()
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
}

// tracedContext returns a context carrying a fixed remote span context.
func tracedContext(t *testing.T) (context.Context, trace.TraceID) {
	t.Helper()
	traceID := trace.TraceID{0x0a, 0x0b, 0x0c, 0x0d, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x10, 0x11, 0x12}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     trace.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	return trace.ContextWithRemoteSpanContext(t.Context(), sc), traceID
}

// capturingLogger returns a logger that writes into the returned buffer.
func capturingLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func newServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func unaryClient(srv *httptest.Server, opts ...connectrpc.ClientOption) *connectrpc.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
	return connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](srv.Client(), srv.URL+unaryProcedure, opts...)
}

func TestUnaryDomainErrorIsMappedAndTranslated(t *testing.T) {
	srv := newServer(t, newMux(newTraceRecorder(), modulexconnect.HandlerOptions(testMapping)...))
	client := unaryClient(srv, modulexconnect.ClientOptions()...)

	_, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("missing")))

	require.Error(t, err)
	require.ErrorIs(t, err, modulexconnect.ErrNotFound)
	assert.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err))
	assert.Contains(t, err.Error(), "widget missing")
}

func TestUnaryInternalErrorTextIsHidden(t *testing.T) {
	logger, logs := capturingLogger()
	srv := newServer(t, newMux(newTraceRecorder(),
		modulexconnect.HandlerOptions(testMapping, modulexconnect.WithServerErrorLogger(logger))...))
	client := unaryClient(srv, modulexconnect.ClientOptions()...)

	_, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("secret")))

	require.ErrorIs(t, err, modulexconnect.ErrInternal)
	assert.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err))
	assert.NotContains(t, err.Error(), "hunter2")
	assert.Contains(t, err.Error(), "internal error")
	assert.Contains(t, logs.String(), "hunter2", "the real error is logged server-side")
	assert.Contains(t, logs.String(), unaryProcedure)
}

func TestUnaryExposeInternalErrors(t *testing.T) {
	srv := newServer(t, newMux(newTraceRecorder(),
		modulexconnect.HandlerOptions(testMapping, modulexconnect.WithExposeInternalErrors())...))
	client := unaryClient(srv)

	_, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("secret")))

	require.Error(t, err)
	assert.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err))
	assert.Contains(t, err.Error(), "hunter2")
}

func TestUnaryWithoutInterceptorLeaksErrorText(t *testing.T) {
	// Documents why ServerErrorInterceptor exists: plain Connect sends the
	// text of a handler's plain error to the caller.
	srv := newServer(t, newMux(newTraceRecorder()))
	client := unaryClient(srv)

	_, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("secret")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "hunter2")
}

func TestUnaryConnectErrorPassesThrough(t *testing.T) {
	srv := newServer(t, newMux(newTraceRecorder(), modulexconnect.HandlerOptions(nil)...))
	client := unaryClient(srv, modulexconnect.ClientOptions()...)

	_, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("exists")))

	require.ErrorIs(t, err, modulexconnect.ErrAlreadyExists)
	assert.Equal(t, connectrpc.CodeAlreadyExists, connectrpc.CodeOf(err))
	assert.Contains(t, err.Error(), "widget exists")
}

func TestUnarySuccess(t *testing.T) {
	srv := newServer(t, newMux(newTraceRecorder(), modulexconnect.HandlerOptions(testMapping)...))
	client := unaryClient(srv, modulexconnect.ClientOptions()...)

	resp, err := client.CallUnary(t.Context(), connectrpc.NewRequest(wrapperspb.String("hi")))

	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Msg.GetValue())
}

func TestUnaryTracePropagation(t *testing.T) {
	withTraceContext(t)
	rec := newTraceRecorder()
	srv := newServer(t, newMux(rec, modulexconnect.HandlerOptions(testMapping)...))
	client := unaryClient(srv, modulexconnect.ClientOptions()...)
	ctx, traceID := tracedContext(t)

	_, err := client.CallUnary(ctx, connectrpc.NewRequest(wrapperspb.String("hi")))

	require.NoError(t, err)
	assert.Equal(t, traceID, <-rec.traceIDs)
}

func TestServerStreamErrorIsMappedAndTranslated(t *testing.T) {
	withTraceContext(t)
	logger, logs := capturingLogger()
	rec := newTraceRecorder()
	srv := newServer(t, newMux(rec,
		modulexconnect.HandlerOptions(testMapping, modulexconnect.WithServerErrorLogger(logger))...))
	client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
		srv.Client(), srv.URL+serverProcedure, modulexconnect.ClientOptions()...)
	ctx, traceID := tracedContext(t)

	for _, tc := range []struct {
		msg      string
		sentinel error
		hidden   bool
	}{
		{msg: "missing", sentinel: modulexconnect.ErrNotFound},
		{msg: "secret", sentinel: modulexconnect.ErrInternal, hidden: true},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			stream, err := client.CallServerStream(ctx, connectrpc.NewRequest(wrapperspb.String(tc.msg)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = stream.Close() })

			require.True(t, stream.Receive())
			assert.Equal(t, "first", stream.Msg().GetValue())
			require.False(t, stream.Receive())
			require.ErrorIs(t, stream.Err(), tc.sentinel)
			if tc.hidden {
				assert.NotContains(t, stream.Err().Error(), "hunter2")
				assert.Contains(t, logs.String(), serverProcedure)
			}
			assert.Equal(t, traceID, <-rec.traceIDs)
		})
	}
}

func TestServerStreamEndsWithEOFUntranslated(t *testing.T) {
	srv := newServer(t, newMux(newTraceRecorder(), modulexconnect.HandlerOptions(testMapping)...))
	client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
		srv.Client(), srv.URL+serverProcedure, modulexconnect.ClientOptions()...)

	stream, err := client.CallServerStream(t.Context(), connectrpc.NewRequest(wrapperspb.String("hi")))
	require.NoError(t, err)
	require.True(t, stream.Receive())
	require.False(t, stream.Receive())
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
}

// newH2CServer serves handler over plaintext HTTP/2 using H2CProtocols and
// returns its base URL and a client that speaks h2c.
func newH2CServer(t *testing.T, handler http.Handler) (string, *http.Client) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{Handler: handler, Protocols: modulexconnect.H2CProtocols()} //nolint:gosec // test server
	go func() { _ = server.Serve(lis) }()
	// A client transport that allows HTTP/1 uses it for http:// URLs, so
	// the client enables unencrypted HTTP/2 only.
	clientProtocols := new(http.Protocols)
	clientProtocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: clientProtocols}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = server.Close()
	})
	return "http://" + lis.Addr().String(), &http.Client{Transport: transport}
}

func TestBidiOverGRPCWithSharedInterceptors(t *testing.T) {
	withTraceContext(t)
	rec := newTraceRecorder()
	logger, _ := capturingLogger()
	// One interceptor list on both sides: each interceptor ignores the side
	// it does not apply to.
	shared := connectrpc.WithInterceptors(
		modulexconnect.TraceInterceptor(),
		modulexconnect.ServerErrorInterceptor(testMapping, modulexconnect.WithServerErrorLogger(logger)),
		modulexconnect.ClientErrorInterceptor(),
	)
	baseURL, httpClient := newH2CServer(t, newMux(rec, shared))
	client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
		httpClient, baseURL+bidiProcedure, shared, connectrpc.WithGRPC())
	ctx, traceID := tracedContext(t)

	stream := client.CallBidiStream(ctx)
	require.NoError(t, stream.Send(wrapperspb.String("echo")))
	msg, err := stream.Receive()
	require.NoError(t, err)
	assert.Equal(t, "echo", msg.GetValue())

	require.NoError(t, stream.Send(wrapperspb.String("secret")))
	_, err = stream.Receive()
	require.ErrorIs(t, err, modulexconnect.ErrInternal)
	assert.NotContains(t, err.Error(), "hunter2")
	assert.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err))
	require.NoError(t, stream.CloseRequest())
	require.NoError(t, stream.CloseResponse())
	assert.Equal(t, traceID, <-rec.traceIDs)

	// A unary call over the same shared list exercises the unary
	// side checks too.
	unary := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
		httpClient, baseURL+unaryProcedure, shared, connectrpc.WithGRPC())
	_, err = unary.CallUnary(ctx, connectrpc.NewRequest(wrapperspb.String("missing")))
	require.ErrorIs(t, err, modulexconnect.ErrNotFound)
	assert.Equal(t, traceID, <-rec.traceIDs)
}

func TestTranslateError(t *testing.T) {
	plain := errors.New("dial failed")

	tests := []struct {
		name string
		in   error
		want error
	}{
		{name: "nil", in: nil, want: nil},
		{name: "not a connect error", in: plain, want: plain},
		{name: "eof", in: io.EOF, want: io.EOF},
		{name: "invalid", in: connectrpc.NewError(connectrpc.CodeInvalidArgument, plain), want: modulexconnect.ErrInvalidInput},
		{name: "not found", in: connectrpc.NewError(connectrpc.CodeNotFound, plain), want: modulexconnect.ErrNotFound},
		{name: "exists", in: connectrpc.NewError(connectrpc.CodeAlreadyExists, plain), want: modulexconnect.ErrAlreadyExists},
		{name: "denied", in: connectrpc.NewError(connectrpc.CodePermissionDenied, plain), want: modulexconnect.ErrPermissionDenied},
		{name: "unauthenticated", in: connectrpc.NewError(connectrpc.CodeUnauthenticated, plain), want: modulexconnect.ErrUnauthenticated},
		{name: "unavailable", in: connectrpc.NewError(connectrpc.CodeUnavailable, plain), want: modulexconnect.ErrUnavailable},
		{name: "deadline", in: connectrpc.NewError(connectrpc.CodeDeadlineExceeded, plain), want: modulexconnect.ErrDeadlineExceeded},
		{name: "canceled", in: connectrpc.NewError(connectrpc.CodeCanceled, plain), want: modulexconnect.ErrCanceled},
		{name: "other code", in: connectrpc.NewError(connectrpc.CodeResourceExhausted, plain), want: modulexconnect.ErrInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := modulexconnect.TranslateError(tc.in)
			if tc.want == nil {
				require.NoError(t, got)
				return
			}
			require.ErrorIs(t, got, tc.want)
			if _, isConnect := errors.AsType[*connectrpc.Error](tc.in); isConnect {
				assert.Equal(t, connectrpc.CodeOf(tc.in), connectrpc.CodeOf(got), "code survives translation")
				assert.True(t, strings.HasPrefix(got.Error(), "dial failed: "), got.Error())
			}
		})
	}
}

func TestTranslateErrorIsIdempotent(t *testing.T) {
	once := modulexconnect.TranslateError(connectrpc.NewError(connectrpc.CodeNotFound, errors.New("gone")))
	assert.Same(t, once, modulexconnect.TranslateError(once))
}

func TestTranslateErrorMapsOuterCodeOverTranslatedCause(t *testing.T) {
	inner := modulexconnect.TranslateError(connectrpc.NewError(connectrpc.CodeNotFound, errors.New("gone")))
	outer := connectrpc.NewError(connectrpc.CodeUnavailable, inner)

	got := modulexconnect.TranslateError(outer)

	require.ErrorIs(t, got, modulexconnect.ErrUnavailable)
	assert.Equal(t, connectrpc.CodeUnavailable, connectrpc.CodeOf(got))
}

func TestTranslateErrorKeepsMetadata(t *testing.T) {
	in := connectrpc.NewError(connectrpc.CodeNotFound, errors.New("gone"))
	in.Meta().Set("x-request-id", "abc")

	got := modulexconnect.TranslateError(in)

	connectErr, ok := errors.AsType[*connectrpc.Error](got)
	require.True(t, ok)
	assert.Equal(t, "abc", connectErr.Meta().Get("x-request-id"))
}

func TestDefaultErrorMapping(t *testing.T) {
	assert.Equal(t, connectrpc.CodeCanceled, modulexconnect.DefaultErrorMapping(context.Canceled))
	assert.Equal(t, connectrpc.CodeDeadlineExceeded, modulexconnect.DefaultErrorMapping(context.DeadlineExceeded))
	assert.Equal(t, connectrpc.CodeInternal, modulexconnect.DefaultErrorMapping(errors.New("boom")))
}

func TestH2CProtocols(t *testing.T) {
	p := modulexconnect.H2CProtocols()
	assert.True(t, p.HTTP1())
	assert.True(t, p.UnencryptedHTTP2())
	assert.False(t, p.HTTP2())
	assert.NotSame(t, p, modulexconnect.H2CProtocols())
}
