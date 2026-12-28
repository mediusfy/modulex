module github.com/mediusfy/modulex/examples/hexagonal

go 1.26.0

require (
	github.com/go-chi/chi/v5 v5.5.0
	github.com/mediusfy/modulex v0.18.0
	github.com/mediusfy/modulex/watermill v0.0.0
)

require (
	github.com/ThreeDotsLabs/watermill v1.5.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/lithammer/shortuuid/v3 v3.0.7 // indirect
	github.com/oklog/ulid v1.3.1 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
)

replace github.com/mediusfy/modulex => ../..

replace github.com/mediusfy/modulex/watermill => ../../watermill
