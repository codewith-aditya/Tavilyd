// Command chatproxy is an OpenAI-compatible chat gateway that gives any model
// three local tools - search, news and crawl - answered by tavilyd.
//
// It is a separate binary on purpose. The search API stays a search API, and a
// deployment that does not need a chat gateway ships neither the code nor the
// dependency. It uses the Go standard library only.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// buildVersion is overridden at build time via -ldflags "-X main.buildVersion=...".
var buildVersion = "dev"

// shutdownTimeout is how long a SIGTERM waits for in-flight chat requests
// before the process exits. A streaming answer may still be running.
const shutdownTimeout = 20 * time.Second

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "-healthcheck" || os.Args[1] == "--healthcheck") {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

// healthcheck is the distroless-compatible container probe: it calls /healthz
// on the local listener and exits 0 or 1.
func healthcheck() int {
	port := ""
	if _, p, err := net.SplitHostPort(envOr("CHATPROXY_ADDR", defaultAddr)); err == nil {
		port = p
	}
	if port == "" {
		port = "8091"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<12))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: /healthz answered %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func run() error {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()}))
	gateway := newProxy(cfg, log)

	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           gateway.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: a streaming answer legitimately runs for the whole
		// CHATPROXY_TIMEOUT budget, and the request context already bounds it.
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	log.Info("chatproxy starting",
		"version", buildVersion,
		"addr", cfg.Addr,
		"upstream", cfg.redact(cfg.UpstreamBaseURL),
		"model", cfg.UpstreamModel,
		"upstream_auth", cfg.UpstreamAPIKey != "",
		"tavily", cfg.redact(cfg.TavilyURL),
		"tavily_auth", cfg.TavilyAPIKey != "",
		"gateway_keys", len(cfg.AuthKeys),
		"max_rounds", cfg.MaxRounds,
		"timeout", cfg.Timeout.String(),
		"tool_timeout", cfg.ToolTimeout.String(),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		listener, err := net.Listen("tcp", cfg.Addr)
		if err != nil {
			errCh <- err
			return
		}
		log.Info("chatproxy listening", "addr", cfg.Addr)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	log.Info("shutdown signal received, draining", "timeout", shutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("chatproxy stopped")
	return nil
}

// logLevel reads LOG_LEVEL; an unknown value falls back to info rather than
// refusing to start.
func logLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOG_LEVEL"))) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func envOr(key, def string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return def
}
