package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/store"
)

const (
	providerGoogle = "google"

	// googleDiscoveryTimeout bounds the lookup done while holding the lock, so
	// a slow Google cannot stall every login for long.
	googleDiscoveryTimeout = 10 * time.Second
)

func (s *Server) googleCallbackURL() string { return s.base + "/oauth/google/callback" }

// serverError logs the cause and answers with a generic OAuth server_error so
// internal details never reach the client.
func (s *Server) serverError(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "error", err)
	writeError(w, http.StatusInternalServerError, "server_error", "the server could not complete the request")
}

// register implements OAuth 2.0 Dynamic Client Registration (RFC 7591) for
// public clients, which is what MCP clients such as OpenBot use.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "request body must be a JSON client metadata document")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri", "at least one redirect URI is required")
		return
	}
	for _, uri := range req.RedirectURIs {
		if !validRedirectURI(uri) {
			writeError(w, http.StatusBadRequest, "invalid_redirect_uri",
				"redirect URIs must be absolute HTTPS URLs or loopback HTTP URLs without a fragment")
			return
		}
	}

	clientID, err := s.store.AddClient(r.Context(), req.ClientName, req.RedirectURIs, maxRegisteredClients)
	if errors.Is(err, store.ErrClientLimit) {
		writeError(w, http.StatusTooManyRequests, "temporarily_unavailable", "client registration limit reached")
		return
	}
	if err != nil {
		s.serverError(w, "registering oauth client", err)
		return
	}

	s.record(r.Context(), audit.Entry{
		Action:       audit.ActionRegisterClient,
		ResourceType: audit.ResourceOAuthClient,
		ResourceID:   clientID,
	})
	s.log.Info("oauth client registered", "client_id", clientID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  clientID,
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// redirectRegistered reports whether the requested redirect URI was registered
// by the client. Loopback HTTP redirects match ignoring the port and the
// loopback host name, because native clients pick an ephemeral port at
// runtime (RFC 8252 section 7.3); every other URI must match exactly.
func redirectRegistered(registered []string, requested string) bool {
	if slices.Contains(registered, requested) {
		return true
	}
	want, ok := loopbackRedirectTarget(requested)
	if !ok {
		return false
	}
	return slices.ContainsFunc(registered, func(r string) bool {
		got, ok := loopbackRedirectTarget(r)
		return ok && got == want
	})
}

// loopbackRedirectTarget returns the path and query of an HTTP loopback
// redirect URI, which is what identifies it once host and port are ignored.
func loopbackRedirectTarget(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !isLoopback(u.Hostname()) {
		return "", false
	}
	return u.EscapedPath() + "?" + u.RawQuery, true
}

func validRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	absolute := u.Host != "" && u.Fragment == ""
	secure := u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u.Hostname()))
	return absolute && secure
}

// authorize validates the client's request and sends the browser to Google.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, ok, err := s.store.Client(r.Context(), q.Get("client_id"))
	if err != nil {
		s.serverError(w, "reading oauth client", err)
		return
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_client", "unknown client_id")
		return
	}
	redirectURI := q.Get("redirect_uri")
	if redirectURI == "" && len(client.RedirectURIs) == 1 {
		redirectURI = client.RedirectURIs[0]
	}
	if !redirectRegistered(client.RedirectURIs, redirectURI) {
		writeError(w, http.StatusBadRequest, "invalid_request", "redirect_uri does not match a registered redirect URI")
		return
	}

	fail := func(code, description string) {
		s.redirectToClient(w, r, redirectURI, q.Get("state"), url.Values{"error": {code}, "error_description": {description}})
	}
	switch {
	case q.Get("response_type") != "code":
		fail("unsupported_response_type", "only response_type=code is supported")
		return
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		fail("invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	case q.Get("resource") != "" && q.Get("resource") != s.resourceURL():
		fail("invalid_target", "resource does not identify this MCP server")
		return
	}

	google, err := s.googleProvider(r.Context())
	if err != nil {
		s.log.Error("google discovery failed", "error", err)
		fail("temporarily_unavailable", "the identity provider is unavailable")
		return
	}

	loginID, nonce := randomToken(), randomToken()
	err = s.store.PutLogin(r.Context(), loginID, store.Login{
		ClientID:      q.Get("client_id"),
		RedirectURI:   redirectURI,
		State:         q.Get("state"),
		CodeChallenge: q.Get("code_challenge"),
		Nonce:         nonce,
		Expires:       s.cfg.Now().Add(loginTTL),
	}, s.cfg.Now())
	if err != nil {
		s.log.Error("saving login attempt failed", "error", err)
		fail("server_error", "the server could not start the sign-in")
		return
	}

	http.Redirect(w, r, google.oauth.AuthCodeURL(loginID, oidc.Nonce(nonce)), http.StatusFound)
}

// googleCallback completes the Google login, provisions the user and hands the
// client a platform authorization code. The Google tokens are discarded.
func (s *Server) googleCallback(w http.ResponseWriter, r *http.Request) {
	login, ok, err := s.store.TakeLogin(r.Context(), r.URL.Query().Get("state"))
	if err != nil {
		s.serverError(w, "reading login attempt", err)
		return
	}
	if !ok || s.cfg.Now().After(login.Expires) {
		writeError(w, http.StatusBadRequest, "invalid_request", "unknown or expired login attempt")
		return
	}
	fail := func(code, description string) {
		s.redirectToClient(w, r, login.RedirectURI, login.State, url.Values{"error": {code}, "error_description": {description}})
	}
	if r.URL.Query().Get("error") != "" {
		fail("access_denied", "the Google sign-in was not completed")
		return
	}

	google, err := s.googleProvider(r.Context())
	if err != nil {
		s.log.Error("google discovery failed", "error", err)
		fail("temporarily_unavailable", "the identity provider is unavailable")
		return
	}
	who, err := google.identify(r.Context(), r.URL.Query().Get("code"), login.Nonce)
	if err != nil {
		s.log.Warn("google sign-in rejected", "error", err)
		s.record(r.Context(), audit.Entry{
			Action:       audit.ActionLoginFailed,
			ResourceType: audit.ResourceLoginAttempt,
			Details:      map[string]any{"client_id": login.ClientID, "reason": "google_verification_failed"},
		})
		fail("access_denied", "the Google sign-in could not be verified")
		return
	}

	u, err := s.users.SignIn(r.Context(), providerGoogle, who.subject, who.email, who.name)
	switch {
	case errors.Is(err, identity.ErrInactive):
		s.log.Warn("login refused for deactivated user")
		s.record(r.Context(), audit.Entry{
			ActorUserID:  u.ID,
			Action:       audit.ActionLoginRefused,
			ResourceType: audit.ResourceUser,
			ResourceID:   u.ID,
			Details:      map[string]any{"client_id": login.ClientID, "reason": "deactivated"},
		})
		fail("access_denied", "this account is deactivated")
		return
	case err != nil:
		s.log.Error("signing in failed", "error", err)
		fail("server_error", "the server could not complete the sign-in")
		return
	}

	code := randomToken()
	err = s.store.PutCode(r.Context(), code, store.Code{
		ClientID:      login.ClientID,
		RedirectURI:   login.RedirectURI,
		CodeChallenge: login.CodeChallenge,
		UserID:        u.ID,
		Expires:       s.cfg.Now().Add(authCodeTTL),
	}, s.cfg.Now())
	if err != nil {
		s.log.Error("saving authorization code failed", "error", err)
		fail("server_error", "the server could not complete the sign-in")
		return
	}

	s.record(r.Context(), audit.Entry{
		ActorUserID:  u.ID,
		Action:       audit.ActionLogin,
		ResourceType: audit.ResourceUser,
		ResourceID:   u.ID,
		Details:      map[string]any{"client_id": login.ClientID, "role": string(u.Role)},
	})
	s.log.Info("user signed in", "user_id", u.ID, "google_sub", who.subject, "role", u.Role)
	s.redirectToClient(w, r, login.RedirectURI, login.State, url.Values{"code": {code}})
}

func (s *Server) redirectToClient(w http.ResponseWriter, r *http.Request, redirectURI, state string, params url.Values) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid redirect_uri")
		return
	}
	q := u.Query()
	for k, v := range params {
		q.Set(k, v[0])
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// token serves the authorization_code and refresh_token grants.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		s.codeGrant(w, r)
	case "refresh_token":
		s.refreshGrant(w, r)
	default:
		writeError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func (s *Server) codeGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	code, ok, err := s.store.TakeCode(r.Context(), f.Get("code"))
	if err != nil {
		s.serverError(w, "reading authorization code", err)
		return
	}
	verifier := f.Get("code_verifier")
	verifierInBounds := len(verifier) >= minVerifierLen && len(verifier) <= maxVerifierLen
	switch {
	case !ok || s.cfg.Now().After(code.Expires):
		writeError(w, http.StatusBadRequest, "invalid_grant",
			"the authorization code is invalid, expired or already used")
		return
	case code.ClientID != f.Get("client_id") || code.RedirectURI != f.Get("redirect_uri"):
		writeError(w, http.StatusBadRequest, "invalid_grant",
			"the authorization code was issued to a different client or redirect URI")
		return
	case !verifierInBounds || !constantTimeEqual(pkceChallenge(verifier), code.CodeChallenge):
		writeError(w, http.StatusBadRequest, "invalid_grant", "the PKCE code_verifier does not match")
		return
	}
	s.respondWithTokens(w, r.Context(), grantCode, code.ClientID, code.UserID)
}

func (s *Server) refreshGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	rec, ok, err := s.store.TakeRefresh(r.Context(), f.Get("refresh_token"))
	if err != nil {
		s.serverError(w, "reading refresh token", err)
		return
	}
	switch {
	case !ok || s.cfg.Now().After(rec.Expires):
		// A rotated token being replayed looks the same as a bogus one here;
		// logging it keeps possible theft visible to operators.
		s.log.Warn("refresh token rejected: unknown, expired or already used", "client_id", f.Get("client_id"))
		writeError(w, http.StatusBadRequest, "invalid_grant",
			"the refresh token is invalid, expired or already used")
		return
	case rec.ClientID != f.Get("client_id"):
		writeError(w, http.StatusBadRequest, "invalid_grant",
			"the refresh token was issued to a different client")
		return
	}
	s.respondWithTokens(w, r.Context(), grantRefresh, rec.ClientID, rec.UserID)
}

type grantKind string

const (
	grantCode    grantKind = "authorization_code"
	grantRefresh grantKind = "refresh_token"
)

func (s *Server) respondWithTokens(w http.ResponseWriter, ctx context.Context, grant grantKind, clientID, userID string) {
	if user, err := s.users.Authenticate(ctx, userID); err != nil {
		switch {
		case errors.Is(err, identity.ErrInactive):
			refused := audit.ActionLoginRefused
			if grant == grantRefresh {
				refused = audit.ActionTokenRefreshRefused
			}
			s.record(ctx, audit.Entry{
				ActorUserID:  user.ID,
				Action:       refused,
				ResourceType: audit.ResourceUser,
				ResourceID:   user.ID,
				Details:      map[string]any{"client_id": clientID, "reason": "deactivated"},
			})
			writeError(w, http.StatusBadRequest, "invalid_grant", "this account is deactivated")
			return
		case errors.Is(err, identity.ErrNotFound):
			writeError(w, http.StatusBadRequest, "invalid_grant", "this account no longer exists")
			return
		}
		s.serverError(w, "checking user", err)
		return
	}
	access, err := s.issueAccessToken(userID)
	if err != nil {
		s.serverError(w, "signing access token", err)
		return
	}
	refresh := randomToken()
	err = s.store.PutRefresh(ctx, refresh, store.Refresh{
		ClientID: clientID,
		UserID:   userID,
		Expires:  s.cfg.Now().Add(s.cfg.RefreshTokenTTL),
	}, s.cfg.Now())
	if err != nil {
		s.serverError(w, "saving refresh token", err)
		return
	}

	if grant == grantRefresh {
		s.record(ctx, audit.Entry{
			ActorUserID:  userID,
			Action:       audit.ActionTokenRefresh,
			ResourceType: audit.ResourceUser,
			ResourceID:   userID,
			Details:      map[string]any{"client_id": clientID},
		})
	}
	s.log.Info("tokens issued", "user_id", userID, "client_id", clientID)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(s.cfg.AccessTokenTTL.Seconds()),
		"refresh_token": refresh,
	})
}

type googleIdentity struct{ subject, email, name string }

type googleClient struct {
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
}

// googleProvider discovers Google lazily so the server can start while the
// provider is unreachable; a failed discovery is retried on the next login.
func (s *Server) googleProvider(ctx context.Context) (*googleClient, error) {
	s.googleMu.Lock()
	defer s.googleMu.Unlock()
	if s.google != nil {
		return s.google, nil
	}
	ctx, cancel := context.WithTimeout(ctx, googleDiscoveryTimeout)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, s.cfg.GoogleIssuer)
	if err != nil {
		return nil, fmt.Errorf("discovering google provider: %w", err)
	}
	s.google = &googleClient{
		oauth: &oauth2.Config{
			ClientID:     s.cfg.GoogleClientID,
			ClientSecret: s.cfg.GoogleClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  s.googleCallbackURL(),
			Scopes:       []string{oidc.ScopeOpenID, "email", "profile"},
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: s.cfg.GoogleClientID, Now: s.cfg.Now}),
	}
	return s.google, nil
}

func (g *googleClient) identify(ctx context.Context, code, nonce string) (googleIdentity, error) {
	tok, err := g.oauth.Exchange(ctx, code)
	if err != nil {
		return googleIdentity{}, fmt.Errorf("exchanging google code: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return googleIdentity{}, errors.New("no id_token in Google response")
	}
	idToken, err := g.verifier.Verify(ctx, raw)
	if err != nil {
		return googleIdentity{}, fmt.Errorf("verifying google id_token: %w", err)
	}
	if !constantTimeEqual(idToken.Nonce, nonce) {
		return googleIdentity{}, errors.New("id_token nonce mismatch")
	}
	var claims struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return googleIdentity{}, fmt.Errorf("reading google id_token claims: %w", err)
	}
	return googleIdentity{subject: idToken.Subject, email: claims.Email, name: claims.Name}, nil
}
