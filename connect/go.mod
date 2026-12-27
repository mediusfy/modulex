module github.com/mediusfy/modulex/connect

go 1.26.0

require (
	connectrpc.com/connect v1.21.1
	connectrpc.com/grpchealth v1.5.0
	github.com/mediusfy/modulex v0.17.2
	github.com/stretchr/testify v1.12.1
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	go.uber.org/goleak v1.3.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
)

replace github.com/mediusfy/modulex => ../
