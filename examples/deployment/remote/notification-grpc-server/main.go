// Package main runs the notification service as a standalone gRPC process.
//
// Unlike the HTTP notification-server example (which serves its HTTP server
// outside the Modulex lifecycle, in main itself), this example demonstrates
// the modulex/grpc package's server lifecycle helper: the gRPC listener is
// started and gracefully stopped by mgr.StartModules/mgr.StopModules, via
// notification.GRPCServerModule. The grpc-consumer process connects to this
// server using the gRPC client adapter.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/examples/deployment/notification"
)

func main() {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(logger); err != nil {
		logger.Error("notification grpc server failed", slog.Any("error", err))
		os.Exit(1)
	}
}

// run wires and serves the notification gRPC service until SIGINT/SIGTERM.
// Returning an error instead of exiting keeps every deferred cleanup.
func run(logger *slog.Logger) error {
	addr := os.Getenv("GRPC_ADDR")
	if addr == "" {
		addr = ":50051"
	}

	mgr, err := modulex.NewManager(modulex.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}
	if err := mgr.RegisterModule(notification.NewModule()); err != nil {
		return fmt.Errorf("registering notification module: %w", err)
	}
	if err := mgr.RegisterModule(notification.NewGRPCServerModule(addr)); err != nil {
		return fmt.Errorf("registering notification grpc server module: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := mgr.InitModules(ctx); err != nil {
		return fmt.Errorf("initializing modules: %w", err)
	}
	if err := mgr.StartModules(ctx); err != nil {
		return fmt.Errorf("starting modules: %w", err)
	}

	logger.InfoContext(ctx, "notification grpc server running", slog.String("addr", addr))
	<-ctx.Done()

	// Detach from the (now-canceled) signal context so StopModules' own
	// bounded graceful shutdown runs to completion.
	if err := mgr.StopModules(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("stopping modules: %w", err)
	}
	return nil
}
