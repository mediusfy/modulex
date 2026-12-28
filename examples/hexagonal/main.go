package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	gochi "github.com/go-chi/chi/v5"

	"github.com/mediusfy/modulex"
	modulexchi "github.com/mediusfy/modulex/chi"
	"github.com/mediusfy/modulex/examples/hexagonal/incident"
	watermilladapter "github.com/mediusfy/modulex/watermill"
)

func main() {
	logger := slog.Default()
	if err := run(logger); err != nil {
		logger.Error("hexagonal example failed", slog.Any("error", err))
		os.Exit(1)
	}
}

// run wires the incident service, serves it on :8080 until SIGINT/SIGTERM,
// then shuts down. Returning an error instead of exiting keeps every
// deferred cleanup.
func run(logger *slog.Logger) error {
	router := gochi.NewRouter()

	// Configuration loader stub
	configLoader := func(target any) error {
		return nil
	}

	// Initialize Watermill in-memory (Go Channel)
	watermillBus := watermilladapter.NewEventBus(100, false, false)

	// Create manager
	mgr, err := modulex.NewManager(modulex.WithEventBus(watermillBus), modulex.WithLogger(logger), modulex.WithConfigLoader(configLoader))
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	// Register the Chi router as a typed service so modules can resolve it
	if err := modulexchi.RegisterRouter(mgr, router); err != nil {
		return fmt.Errorf("registering router: %w", err)
	}

	// Register our business module
	if err := mgr.RegisterModule(incident.NewModule()); err != nil {
		return fmt.Errorf("registering module: %w", err)
	}

	// Boot process
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger.InfoContext(ctx, "bootstrapping modules...")
	if err := mgr.InitModules(ctx); err != nil {
		return fmt.Errorf("initializing modules: %w", err)
	}

	if err := mgr.StartModules(ctx); err != nil {
		return fmt.Errorf("starting modules: %w", err)
	}

	// Start HTTP Server
	server := &http.Server{
		Addr:    ":8080",
		Handler: router,
	}

	go func() {
		logger.InfoContext(ctx, "HTTP server running on :8080")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorContext(ctx, "HTTP server error", slog.Any("error", err))
		}
	}()

	// Graceful shutdown
	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, os.Interrupt, syscall.SIGTERM)
	<-stopChan

	logger.InfoContext(ctx, "shutting down gracefully...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.ErrorContext(ctx, "HTTP server shutdown error", slog.Any("error", err))
	}

	if err := mgr.StopModules(shutdownCtx); err != nil {
		logger.ErrorContext(ctx, "error during module teardown", slog.Any("error", err))
	}

	logger.InfoContext(ctx, "teardown complete.")
	return nil
}
