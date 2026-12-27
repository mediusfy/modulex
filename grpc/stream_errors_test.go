package grpc_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	grpcadapter "github.com/mediusfy/modulex/grpc"
)

// fakeServerStream is the minimal grpc.ServerStream the stream server
// interceptor needs: only Context is called.
type fakeServerStream struct {
	googlegrpc.ServerStream
}

func (fakeServerStream) Context() context.Context { return context.Background() }

func TestStreamServerErrorInterceptor(t *testing.T) {
	tests := []struct {
		name       string
		handlerErr error
		opts       []grpcadapter.ServerErrorInterceptorOption
		wantCode   codes.Code
		wantMsg    string
		wantLogged bool
	}{
		{name: "nil error passes through", handlerErr: nil, wantCode: codes.OK},
		{name: "domain error is mapped", handlerErr: errDomainNotFound, wantCode: codes.NotFound, wantMsg: errDomainNotFound.Error()},
		{name: "existing status is kept", handlerErr: status.Error(codes.Unavailable, "upstream down"), wantCode: codes.Unavailable, wantMsg: "upstream down"},
		{name: "internal error message is hidden and logged", handlerErr: errors.New("dial postgres://secret@db"), wantCode: codes.Internal, wantMsg: "internal error", wantLogged: true},
		{
			name: "internal error exposed when asked", handlerErr: errors.New("dial postgres://secret@db"),
			opts:     []grpcadapter.ServerErrorInterceptorOption{grpcadapter.WithExposeInternalErrors()},
			wantCode: codes.Internal, wantMsg: "dial postgres://secret@db",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			opts := append([]grpcadapter.ServerErrorInterceptorOption{grpcadapter.WithServerErrorLogger(logger)}, tt.opts...)
			interceptor := grpcadapter.StreamServerErrorInterceptor(widgetMapping, opts...)
			handler := func(any, googlegrpc.ServerStream) error { return tt.handlerErr }

			err := interceptor(nil, fakeServerStream{}, &googlegrpc.StreamServerInfo{FullMethod: "/svc/Watch"}, handler)

			if tt.wantCode == codes.OK {
				require.NoError(t, err)
				return
			}
			st, ok := status.FromError(err)
			require.True(t, ok)
			assert.Equal(t, tt.wantCode, st.Code())
			assert.Equal(t, tt.wantMsg, st.Message())
			if tt.wantLogged {
				assert.Contains(t, logs.String(), "/svc/Watch")
				assert.Contains(t, logs.String(), "postgres://secret@db")
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

// fakeClientStream returns fixed errors from each method the
// translating wrapper overrides.
type fakeClientStream struct {
	googlegrpc.ClientStream
	sendErr, recvErr, closeErr, headerErr error
}

func (f *fakeClientStream) SendMsg(any) error            { return f.sendErr }
func (f *fakeClientStream) RecvMsg(any) error            { return f.recvErr }
func (f *fakeClientStream) CloseSend() error             { return f.closeErr }
func (f *fakeClientStream) Header() (metadata.MD, error) { return metadata.MD{"k": {"v"}}, f.headerErr }
func (f *fakeClientStream) Context() context.Context     { return context.Background() }

func TestStreamClientErrorInterceptorTranslatesStreamErrors(t *testing.T) {
	notFound := status.Error(codes.NotFound, "widget missing")
	inner := &fakeClientStream{sendErr: notFound, recvErr: notFound, closeErr: notFound, headerErr: notFound}
	interceptor := grpcadapter.StreamClientErrorInterceptor()
	streamer := func(context.Context, *googlegrpc.StreamDesc, *googlegrpc.ClientConn, string, ...googlegrpc.CallOption) (googlegrpc.ClientStream, error) {
		return inner, nil
	}

	cs, err := interceptor(context.Background(), &googlegrpc.StreamDesc{}, nil, "/svc/Watch", streamer)
	require.NoError(t, err)

	tests := []struct {
		name string
		call func() error
	}{
		{"SendMsg", func() error { return cs.SendMsg(nil) }},
		{"RecvMsg", func() error { return cs.RecvMsg(nil) }},
		{"CloseSend", cs.CloseSend},
		{"Header", func() error {
			md, err := cs.Header()
			assert.Equal(t, []string{"v"}, md.Get("k"))
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			require.ErrorIs(t, err, grpcadapter.ErrNotFound)
			assert.Equal(t, codes.NotFound, status.Code(err))
		})
	}
}

func TestStreamClientErrorInterceptorPassesEOFAndOpenErrors(t *testing.T) {
	interceptor := grpcadapter.StreamClientErrorInterceptor()

	t.Run("io.EOF from RecvMsg is unchanged", func(t *testing.T) {
		streamer := func(context.Context, *googlegrpc.StreamDesc, *googlegrpc.ClientConn, string, ...googlegrpc.CallOption) (googlegrpc.ClientStream, error) {
			return &fakeClientStream{recvErr: io.EOF}, nil
		}
		cs, err := interceptor(context.Background(), &googlegrpc.StreamDesc{}, nil, "/svc/Watch", streamer)
		require.NoError(t, err)
		assert.Same(t, io.EOF, cs.RecvMsg(nil)) //nolint:testifylint // identity, not equality, is the point
	})

	t.Run("error opening the stream is translated", func(t *testing.T) {
		streamer := func(context.Context, *googlegrpc.StreamDesc, *googlegrpc.ClientConn, string, ...googlegrpc.CallOption) (googlegrpc.ClientStream, error) {
			return nil, status.Error(codes.Unavailable, "no backend")
		}
		cs, err := interceptor(context.Background(), &googlegrpc.StreamDesc{}, nil, "/svc/Watch", streamer)
		assert.Nil(t, cs)
		require.ErrorIs(t, err, grpcadapter.ErrUnavailable)
	})
}

// failingWatchServer is a health server whose server-streaming Watch RPC
// fails with a domain error, used to exercise the streaming interceptors
// end to end through ServerOptions and DialOptions.
type failingWatchServer struct {
	healthpb.UnimplementedHealthServer
	err error
}

func (s failingWatchServer) Watch(*healthpb.HealthCheckRequest, healthpb.Health_WatchServer) error {
	return s.err
}

func TestStreamErrorInterceptorsRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		watchErr  error
		wantIs    error
		wantCode  codes.Code
		wantInMsg string
		wantLog   bool
	}{
		{name: "domain error reaches client as sentinel", watchErr: errDomainNotFound, wantIs: grpcadapter.ErrNotFound, wantCode: codes.NotFound, wantInMsg: errDomainNotFound.Error()},
		{name: "unmapped error is hidden and logged to the given logger", watchErr: errors.New("dial postgres://secret@db"), wantIs: grpcadapter.ErrInternal, wantCode: codes.Internal, wantInMsg: "internal error", wantLog: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs syncBuffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			lis := bufconn.Listen(1024 * 1024)
			srv := googlegrpc.NewServer(grpcadapter.ServerOptions(widgetMapping, grpcadapter.WithServerErrorLogger(logger))...)
			healthpb.RegisterHealthServer(srv, failingWatchServer{err: tt.watchErr})
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			conn := dialBufconn(t, lis, grpcadapter.DialOptions()...)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			stream, err := healthpb.NewHealthClient(conn).Watch(ctx, &healthpb.HealthCheckRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()

			require.ErrorIs(t, err, tt.wantIs)
			assert.Equal(t, tt.wantCode, status.Code(err))
			assert.Contains(t, err.Error(), tt.wantInMsg)
			assert.NotContains(t, err.Error(), "secret")
			if tt.wantLog {
				assert.Contains(t, logs.String(), "postgres://secret@db")
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

// syncBuffer is a bytes.Buffer safe for the server goroutine to write while
// the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
