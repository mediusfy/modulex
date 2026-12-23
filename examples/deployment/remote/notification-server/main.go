// Package main runs the notification service as a standalone process.
// The consumer process connects to this server using the HTTP client adapter.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	gochi "github.com/go-chi/chi/v5"

	"github.com/mediusfy/modulex"
	modulexchi "github.com/mediusfy/modulex/chi"
	"github.com/mediusfy/modulex/examples/deployment/notification"
)

func main() {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(logger); err != nil {
		logger.Error("notification server failed", slog.Any("error", err))
		os.Exit(1)
	}
}

// run wires and serves the notification service until SIGINT/SIGTERM.
// Returning an error instead of exiting keeps every deferred cleanup.
func run(logger *slog.Logger) error {
	router := gochi.NewRouter()

	mgr, err := modulex.NewManager(modulex.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}
	if err := modulexchi.RegisterRouter(mgr, router); err != nil {
		return fmt.Errorf("registering router: %w", err)
	}
	if err := mgr.RegisterModule(notification.NewModule()); err != nil {
		return fmt.Errorf("registering notification module: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := mgr.InitModules(ctx); err != nil {
		return fmt.Errorf("initializing modules: %w", err)
	}
	if err := mgr.StartModules(ctx); err != nil {
		return fmt.Errorf("starting modules: %w", err)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	server := &http.Server{Addr: ":" + port, Handler: router}
	go func() {
		logger.InfoContext(ctx, "starting notification server", slog.String("port", port))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorContext(ctx, "server exited", slog.Any("error", err))
		}
	}()

	<-ctx.Done()
	logger.InfoContext(ctx, "shutdown signal received, stopping server and modules")

	// Detach from the (now-canceled) signal context so the shutdown below
	// runs to completion instead of being cancelled by the same signal.
	shutdownCtx := context.WithoutCancel(ctx)
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.ErrorContext(ctx, "failed to shut down server", slog.Any("error", err))
	}
	if err := mgr.StopModules(shutdownCtx); err != nil {
		logger.ErrorContext(ctx, "failed to stop modules", slog.Any("error", err))
	}
	return nil
}
