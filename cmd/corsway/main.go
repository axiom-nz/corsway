package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/axiom-nz/corsway/internal/config"
	"github.com/axiom-nz/corsway/internal/proxy"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Load config with defaults
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		log.Fatalf("Failed to load config: %v", err)
	}

	logger := log.New(os.Stdout, "", log.LstdFlags|log.Lshortfile)

	// Start server
	handler := proxy.NewProxy(cfg, logger, ctx.Done())
	logger.Printf("Starting server:\n  Port: %d\n  Rate limit: %d\n  Window: %v\n  Max request size: %d\n  Max response size: %d (0 = unlimited)\n  Origin Whitelist: %v\n  Trust proxy: %v\n  Allow private: %v\n  User agents: %v",
		cfg.Port, cfg.RateLimit, cfg.RateLimitWindow, cfg.MaxRequestBytes, cfg.MaxResponseBytes, cfg.OriginWhitelist, cfg.TrustProxy, cfg.AllowPrivate, handler.UserAgents)

	server := http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		// WriteTimeout is intentionally unset so streaming responses are not cut off.
		IdleTimeout: 90 * time.Second,
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Listen: %s\n", err)
		}
	}()

	// Handle termination & shutdown
	<-ctx.Done()
	stop()
	log.Printf("Shutting down server on port %d", cfg.Port)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	}
}
