package connect

import (
	"net/http"

	connectrpc "connectrpc.com/connect"
)

// HandlerOptions returns the handler options every Connect handler hosting a
// Modulex-composed service should use: trace-context extraction and
// consistent error mapping through mapping (DefaultErrorMapping if nil).
// opts are passed to ServerErrorInterceptor.
//
//	path, handler := greetv1connect.NewGreetServiceHandler(svc,
//		modulexconnect.HandlerOptions(errorMapping,
//			modulexconnect.WithServerErrorLogger(logger))...)
func HandlerOptions(mapping ErrorMapping, opts ...ServerErrorOption) []connectrpc.HandlerOption {
	return []connectrpc.HandlerOption{
		connectrpc.WithInterceptors(TraceInterceptor(), ServerErrorInterceptor(mapping, opts...)),
	}
}

// ClientOptions returns the client options every Connect client created for a
// Modulex-composed service should use: trace-context injection and
// translation of received errors into this package's sentinel errors. Append
// protocol choices such as connect.WithGRPC() yourself.
//
//	client := greetv1connect.NewGreetServiceClient(http.DefaultClient, baseURL,
//		modulexconnect.ClientOptions()...)
func ClientOptions() []connectrpc.ClientOption {
	return []connectrpc.ClientOption{
		connectrpc.WithInterceptors(TraceInterceptor(), ClientErrorInterceptor()),
	}
}

// H2CProtocols returns the protocol set for an *http.Server that must accept
// both HTTP/1.1 and HTTP/2 without TLS (h2c). gRPC clients need HTTP/2, so
// set it on a plaintext server that serves them:
//
//	server := &http.Server{Addr: ":8080", Handler: mux, Protocols: modulexconnect.H2CProtocols()}
//
// Each call returns a new value. Servers behind TLS negotiate HTTP/2 on
// their own and do not need it. A client transport for h2c should enable
// only unencrypted HTTP/2: one that also allows HTTP/1 uses HTTP/1 for
// http:// URLs.
func H2CProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return p
}
