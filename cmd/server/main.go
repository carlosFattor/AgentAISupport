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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/investigation"
	"github.com/carlosFattor/AgentAISupport/internal/llm"
	"github.com/carlosFattor/AgentAISupport/internal/queue"
	"github.com/carlosFattor/AgentAISupport/internal/secrets"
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
	pollInterval, err := parseOptionalDuration("WORKER_POLL_INTERVAL")
	if err != nil {
		return err
	}
	shutdownGrace, err := parseOptionalDuration("WORKER_SHUTDOWN_GRACE")
	if err != nil {
		return err
	}
	concurrency, err := parseOptionalInt("WORKER_CONCURRENCY")
	if err != nil {
		return err
	}

	encryptionKey, err := secrets.ParseKey(os.Getenv("ENCRYPTION_KEY"))
	if err != nil {
		return fmt.Errorf("parsing ENCRYPTION_KEY: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	analyst, err := newAnalyst(ctx, logger)
	if err != nil {
		return err
	}

	srv, err := server.New(ctx, server.Config{
		BaseURL:            os.Getenv("BASE_URL"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		DBTimeout:          dbTimeout,
		GoogleIssuer:       getenv("GOOGLE_ISSUER", "https://accounts.google.com"),
		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		AdminSubjects:      splitList(os.Getenv("ADMIN_SUBJECTS")),
		SigningKey:         []byte(os.Getenv("SIGNING_KEY")),
		EncryptionKey:      encryptionKey,
		Analyst:            analyst,
		GrafanaLogLabel:    os.Getenv("GRAFANA_LOG_LABEL"),
		GrafanaMetricLabel: os.Getenv("GRAFANA_METRIC_LABEL"),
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

	// The worker shares this process. It runs Investigations when an analyst
	// is configured and is otherwise idle.
	worker := queue.NewWorker(srv.Queue(), queue.WorkerConfig{
		ID:            workerID(),
		Concurrency:   concurrency,
		PollInterval:  pollInterval,
		ShutdownGrace: shutdownGrace,
	})
	if analyst != nil {
		worker.Register(investigation.JobKind, srv.Investigations().Handle)
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if err := worker.Run(ctx); err != nil {
			logger.Error("worker stopped", "error", err)
		}
	}()
	// Cancel first: when the HTTP server fails to start, nothing else would stop
	// the worker, and waiting for it would hang.
	defer func() {
		stop()
		<-workerDone
	}()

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

// newAnalyst builds the investigation analyst from LLM_PROVIDER (openai,
// anthropic or google), LLM_API_KEY, LLM_MODEL and LLM_BASE_URL. Without a key
// it returns nil and investigations stay disabled.
func newAnalyst(ctx context.Context, logger *slog.Logger) (investigation.Analyst, error) {
	key := os.Getenv("LLM_API_KEY")
	if key == "" {
		logger.Warn("investigations are disabled: LLM_API_KEY is not set")
		return nil, nil
	}
	provider, err := llm.ParseProvider(os.Getenv("LLM_PROVIDER"))
	if err != nil {
		return nil, err
	}
	chat, err := llm.New(ctx, llm.Config{
		Provider: provider, APIKey: key, Model: os.Getenv("LLM_MODEL"), BaseURL: os.Getenv("LLM_BASE_URL"),
	})
	if err != nil {
		return nil, fmt.Errorf("configuring the LLM: %w", err)
	}
	logger.Info("investigation analyst configured", "provider", string(provider))
	return investigation.NewChatModelAnalyst(chat), nil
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

func parseOptionalInt(key string) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer, got %q", key, raw)
	}
	return n, nil
}

// workerID names this process's worker in logs and on the jobs it claims.
func workerID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "worker"
	}
	return host + "-" + strconv.Itoa(os.Getpid())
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
