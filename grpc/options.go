package grpc

import (
	googlegrpc "google.golang.org/grpc"
)

// DialOptions returns the reusable grpc.DialOption set every client dial
// created for a Modulex-composed service should apply: trace-context
// propagation and consistent error translation, for unary and streaming
// RPCs. Callers append their own transport credentials and any
// service-specific options — DialOptions never sets credentials, since that
// is a security-sensitive choice the caller must make explicitly (e.g.
// insecure.NewCredentials() for a private network, or a real TLS
// configuration otherwise):
//
//	conn, err := grpc.NewClient(target, append(
//		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
//		modulexgrpc.DialOptions()...,
//	)...)
func DialOptions() []googlegrpc.DialOption {
	return []googlegrpc.DialOption{
		googlegrpc.WithChainUnaryInterceptor(TraceUnaryClientInterceptor(), UnaryClientErrorInterceptor()),
		googlegrpc.WithChainStreamInterceptor(TraceStreamClientInterceptor(), StreamClientErrorInterceptor()),
	}
}

// ServerOptions returns the reusable grpc.ServerOption set every server
// hosting a Modulex-composed service should apply: trace-context extraction
// and consistent error mapping, for unary and streaming RPCs, using mapping
// to convert domain errors to status codes. If mapping is nil,
// DefaultErrorMapping is used. opts are passed to both error interceptors;
// use WithServerErrorLogger to choose where the real text of hidden
// internal errors is logged (slog.Default() otherwise).
//
//	grpcServer := grpc.NewServer(modulexgrpc.ServerOptions(myErrorMapping,
//		modulexgrpc.WithServerErrorLogger(logger))...)
func ServerOptions(mapping ErrorMapping, opts ...ServerErrorInterceptorOption) []googlegrpc.ServerOption {
	return []googlegrpc.ServerOption{
		googlegrpc.ChainUnaryInterceptor(TraceUnaryServerInterceptor(), UnaryServerErrorInterceptor(mapping, opts...)),
		googlegrpc.ChainStreamInterceptor(TraceStreamServerInterceptor(), StreamServerErrorInterceptor(mapping, opts...)),
	}
}
