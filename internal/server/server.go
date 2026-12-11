// Package server is the HTTP application: a remote MCP endpoint protected by
// platform-issued OAuth tokens obtained through Google OIDC, backed by
// PostgreSQL.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/connector/dynatrace"
	"github.com/carlosFattor/AgentAISupport/internal/connector/grafana"
	"github.com/carlosFattor/AgentAISupport/internal/health"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/investigation"
	"github.com/carlosFattor/AgentAISupport/internal/queue"
	"github.com/carlosFattor/AgentAISupport/internal/secrets"
	"github.com/carlosFattor/AgentAISupport/internal/store"
)

const (
	defaultAccessTokenTTL  = time.Hour
	defaultRefreshTokenTTL = 7 * 24 * time.Hour
	authCodeTTL            = 10 * time.Minute
	loginTTL               = 10 * time.Minute

	maxRegisteredClients = 1000
	// RFC 7636 section 4.1 bounds on the PKCE code_verifier length.
	minVerifierLen = 43
	maxVerifierLen = 128

	minSigningKeyLen = 32
)

// Config holds everything the server needs from its environment.
type Config struct {
	// BaseURL is the public URL of the server, e.g. https://agent.example.com.
	// It must be HTTPS unless it points at a loopback host.
	BaseURL string

	// DatabaseURL is the PostgreSQL connection string. Migrations are applied
	// at startup.
	DatabaseURL string
	// DBTimeout bounds every database operation; defaults to 5 seconds.
	DBTimeout time.Duration

	GoogleIssuer       string
	GoogleClientID     string
	GoogleClientSecret string

	// AdminSubjects lists the Google subjects that are ADMIN at every login.
	// Everyone else is provisioned as USER.
	AdminSubjects []string

	// SigningKey signs access tokens and must be at least 32 bytes. It is
	// mandatory: a per-boot random key would invalidate every access token on
	// restart.
	SigningKey []byte

	// EncryptionKey protects integration credentials at rest and must be at
	// least 32 bytes. It is mandatory and must stay fixed: a changed key makes
	// stored credentials unreadable until an ADMIN enters them again.
	EncryptionKey []byte

	// Dynatrace is the connector used to test Dynatrace integrations; it
	// defaults to the real one. Tests point it at a fake tenant.
	Dynatrace connector.Connector
	// Grafana is the connector used to test Grafana integrations; it defaults
	// to the real one. Tests point it at a fake Grafana.
	Grafana connector.Connector

	// Analyst is the LLM that interprets the Findings of an Investigation.
	// Without one, Investigations cannot be started.
	Analyst investigation.Analyst
	// InvestigationTimeout defaults to the Investigation limit of ten minutes;
	// tests shorten it.
	InvestigationTimeout time.Duration
	// GrafanaLogLabel and GrafanaMetricLabel name the labels that identify an
	// Application in Loki streams and Prometheus series; they default to "app"
	// and "job".
	GrafanaLogLabel    string
	GrafanaMetricLabel string

	// AccessTokenTTL defaults to one hour; short values are for exercising
	// token renewal during manual tests.
	AccessTokenTTL time.Duration
	// RefreshTokenTTL defaults to seven days.
	RefreshTokenTTL time.Duration

	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// Server wires the HTTP surface to the application services and storage.
type Server struct {
	cfg        Config
	base       string
	signingKey []byte
	log        *slog.Logger
	router     *gin.Engine

	store   *store.Store
	users   *identity.Service
	audit   *audit.Service
	catalog *catalog.Service
	health  *health.Service
	queue   *queue.Queue
	invs    *investigation.Service
	mcp     http.Handler

	googleMu sync.Mutex
	google   *googleClient
}

// New validates the configuration, connects to PostgreSQL, applies migrations
// and builds the HTTP handler.
func New(ctx context.Context, cfg Config) (*Server, error) {
	base, err := validateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.GoogleIssuer == "" || cfg.GoogleClientID == "" || cfg.GoogleClientSecret == "" {
		return nil, errors.New("google issuer, client id and client secret are required")
	}
	if len(cfg.SigningKey) < minSigningKeyLen {
		return nil, fmt.Errorf("signing key must be at least %d bytes", minSigningKeyLen)
	}
	if cfg.DatabaseURL == "" {
		return nil, errors.New("database URL is required")
	}
	if cfg.AccessTokenTTL < 0 || cfg.RefreshTokenTTL < 0 {
		return nil, errors.New("token lifetimes must not be negative")
	}
	if cfg.AccessTokenTTL == 0 {
		cfg.AccessTokenTTL = defaultAccessTokenTTL
	}
	if cfg.RefreshTokenTTL == 0 {
		cfg.RefreshTokenTTL = defaultRefreshTokenTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	sealer, err := secrets.NewSealer(cfg.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("encryption key: %w", err)
	}
	if cfg.Dynatrace == nil {
		cfg.Dynatrace = dynatrace.New(dynatrace.WithLogger(logger))
	}
	if cfg.Grafana == nil {
		cfg.Grafana = grafana.New(grafana.WithLogger(logger))
	}

	st, err := store.Open(ctx, cfg.DatabaseURL, cfg.DBTimeout)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:        cfg,
		base:       base,
		signingKey: cfg.SigningKey,
		log:        logger,
		store:      st,
		users:      identity.NewService(st, cfg.AdminSubjects, cfg.Now),
	}
	s.audit = audit.NewService(st, s.users, cfg.Now)
	s.catalog = catalog.NewService(st, s.users, cfg.Now, catalog.Options{
		Sealer: sealer,
		Logger: logger,
		Connectors: map[catalog.Platform]connector.Connector{
			catalog.PlatformDynatrace: cfg.Dynatrace,
			catalog.PlatformGrafana:   cfg.Grafana,
		},
	})
	s.health = health.NewService(s.catalog,
		map[catalog.Platform]connector.Connector{catalog.PlatformDynatrace: cfg.Dynatrace}, cfg.Now, logger)
	s.queue = queue.New(st.Pool(), queue.Options{Now: cfg.Now, Logger: logger, Timeout: cfg.DBTimeout})
	s.invs = investigation.NewService(st, s.queue, s.users, s.catalog, investigation.Options{
		Connectors: map[catalog.Platform]connector.Connector{
			catalog.PlatformDynatrace: cfg.Dynatrace,
			catalog.PlatformGrafana:   cfg.Grafana,
		},
		Analyst: cfg.Analyst, Timeout: cfg.InvestigationTimeout,
		GrafanaLogLabel: cfg.GrafanaLogLabel, GrafanaMetricLabel: cfg.GrafanaMetricLabel,
		Now: cfg.Now, Logger: logger,
	})
	s.mcp = s.newMCPHandler()
	s.router = s.newRouter()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.router }

// record appends an audit entry for an authentication event. These are best
// effort: a failure is logged and never blocks the user. Administrative
// changes are different, they are recorded inside the change's transaction.
func (s *Server) record(ctx context.Context, e audit.Entry) {
	// A client that disconnects must not drop the entry of what it just did.
	if err := s.audit.Record(context.WithoutCancel(ctx), e); err != nil {
		s.log.Error("recording audit entry failed", "action", e.Action, "error", err)
	}
}

// recordUserEvent records an event whose subject is a user, who is also the
// actor: sign-ins, renewals and refusals.
func (s *Server) recordUserEvent(ctx context.Context, action audit.Action, userID string, details map[string]any) {
	s.record(ctx, audit.Entry{
		ActorUserID:  userID,
		Action:       action,
		ResourceType: audit.ResourceUser,
		ResourceID:   userID,
		Details:      details,
	})
}

// Queue is the job queue backed by the same database. Workers are started by
// the caller, so the application decides which handlers a process runs.
func (s *Server) Queue() *queue.Queue { return s.queue }

// Catalog is the application catalog. Investigations resolve integration
// credentials through it.
func (s *Server) Catalog() *catalog.Service { return s.catalog }

// Investigations starts, runs and reads Investigations. The worker runs them
// once the caller registers its Handle for investigation.JobKind.
func (s *Server) Investigations() *investigation.Service { return s.invs }

// Close releases the database connections.
func (s *Server) Close() { s.store.Close() }

func (s *Server) newRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(s.recoverPanics, s.logRequests)
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	r.GET("/readyz", s.readiness)

	r.GET("/.well-known/oauth-protected-resource", gin.WrapF(s.protectedResourceMetadata))
	r.GET("/.well-known/oauth-protected-resource/mcp", gin.WrapF(s.protectedResourceMetadata))
	r.GET("/.well-known/oauth-authorization-server", gin.WrapF(s.authorizationServerMetadata))
	r.POST("/register", gin.WrapF(s.register))
	r.GET("/authorize", gin.WrapF(s.authorize))
	r.GET("/oauth/google/callback", gin.WrapF(s.googleCallback))
	r.POST("/token", gin.WrapF(s.token))
	r.Any("/mcp", gin.WrapH(s.mcp))
	return r
}

// logRequests writes one structured line per request. Only the path is
// logged, never the query string, which can carry codes, state and tokens.
func (s *Server) logRequests(c *gin.Context) {
	start := time.Now()
	c.Next()
	s.log.Info("request",
		"method", c.Request.Method,
		"path", c.Request.URL.Path,
		"status", c.Writer.Status(),
		"duration_ms", time.Since(start).Milliseconds(),
	)
}

// recoverPanics turns a panic into a logged 500 instead of a dead connection.
func (s *Server) recoverPanics(c *gin.Context) {
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Error("panic while handling a request", "panic", rec, "path", c.Request.URL.Path)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"error":             "server_error",
				"error_description": "the server could not complete the request",
			})
		}
	}()
	c.Next()
}

// readiness fails while the database is unreachable so traffic is not sent to
// an instance that cannot serve it. Liveness (/healthz) never touches it.
func (s *Server) readiness(c *gin.Context) {
	if err := s.store.Ping(c.Request.Context()); err != nil {
		s.log.Warn("readiness check failed", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ready"})
}

func validateBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", raw)
	}
	secure := u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u.Hostname()))
	if !secure {
		return "", errors.New("base URL must be HTTPS unless it points at a loopback host")
	}
	return strings.TrimRight(raw, "/"), nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
