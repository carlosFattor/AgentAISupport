// Package server is the Etapa 1 proof of concept: a remote MCP endpoint
// protected by platform-issued OAuth tokens obtained through Google OIDC.
package server

import (
	"crypto/rand"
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
)

// Config holds everything the server needs from its environment.
type Config struct {
	// BaseURL is the public URL of the server, e.g. https://agent.example.com.
	// It must be HTTPS unless it points at a loopback host.
	BaseURL string

	GoogleIssuer       string
	GoogleClientID     string
	GoogleClientSecret string

	// AdminSubjects lists the Google subjects that receive the ADMIN role.
	// Everyone else is provisioned as USER.
	AdminSubjects []string

	// SigningKey signs access tokens. A random key is generated when empty,
	// which invalidates all tokens on restart.
	SigningKey []byte

	// AccessTokenTTL is the access token lifetime; defaults to one hour.
	// Short values are for exercising token renewal during manual tests.
	AccessTokenTTL time.Duration

	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// Server is the HTTP application: MCP endpoint plus OAuth authorization server.
type Server struct {
	cfg        Config
	base       string
	signingKey []byte
	log        *slog.Logger
	mux        *http.ServeMux

	users *userStore
	oauth *oauthState

	googleMu sync.Mutex
	google   *googleClient
}

func New(cfg Config) (*Server, error) {
	base, err := validateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.GoogleIssuer == "" || cfg.GoogleClientID == "" || cfg.GoogleClientSecret == "" {
		return nil, errors.New("google issuer, client id and client secret are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AccessTokenTTL < 0 {
		return nil, errors.New("access token lifetime must not be negative")
	}
	if cfg.AccessTokenTTL == 0 {
		cfg.AccessTokenTTL = defaultAccessTokenTTL
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	key := cfg.SigningKey
	if len(key) == 0 {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generating signing key: %w", err)
		}
	}
	s := &Server{
		cfg:        cfg,
		base:       base,
		signingKey: key,
		log:        logger,
		mux:        http.NewServeMux(),
		users:      newUserStore(),
		oauth:      newOAuthState(),
	}
	s.routes()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

// DeactivateUser revokes a user's access immediately: their access tokens stop
// working and refresh or login attempts are refused.
func (s *Server) DeactivateUser(userID string) error {
	if !s.users.setActive(userID, false) {
		return fmt.Errorf("unknown user %q", userID)
	}
	s.log.Info("user deactivated", "user_id", userID)
	return nil
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.protectedResourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.protectedResourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.authorizationServerMetadata)
	s.mux.HandleFunc("POST /register", s.register)
	s.mux.HandleFunc("GET /authorize", s.authorize)
	s.mux.HandleFunc("GET /oauth/google/callback", s.googleCallback)
	s.mux.HandleFunc("POST /token", s.token)
	s.mux.Handle("/mcp", s.mcpHandler())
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
