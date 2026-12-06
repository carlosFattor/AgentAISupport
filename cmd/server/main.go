// Command server runs the AI Observability Agent: a remote MCP endpoint with
// per-user Google sign-in, backed by PostgreSQL.
//
// TLS is expected to be terminated in front of this process (reverse proxy or
// platform ingress); BASE_URL must be the public HTTPS URL.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/server"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	accessTTL, err := parseOptionalDuration("ACCESS_TOKEN_TTL")
	if err != nil {
		return err
	}
	refreshTTL, err := parseOptionalDuration("REFRESH_TOKEN_TTL")
	if err != nil {
		return err
	}
	dbTimeout, err := parseOptionalDuration("DB_TIMEOUT")
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(ctx, server.Config{
		BaseURL:            os.Getenv("BASE_URL"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		DBTimeout:          dbTimeout,
		GoogleIssuer:       getenv("GOOGLE_ISSUER", "https://accounts.google.com"),
		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		AdminSubjects:      splitList(os.Getenv("ADMIN_SUBJECTS")),
		SigningKey:         []byte(os.Getenv("SIGNING_KEY")),
		AccessTokenTTL:     accessTTL,
		RefreshTokenTTL:    refreshTTL,
		Logger:             logger,
	})
	if err != nil {
		return fmt.Errorf("configuring server: %w", err)
	}
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              getenv("LISTEN_ADDR", ":8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
		}
	}()

	logger.Info("listening", "addr", httpServer.Addr, "base_url", os.Getenv("BASE_URL"))
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseOptionalDuration(key string) (time.Duration, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("parsing %s: %w", key, err)
	}
	return d, nil
}

func splitList(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
