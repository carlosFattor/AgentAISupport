package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	defaultAccessTokenTTL = time.Hour
	refreshTokenTTL       = 7 * 24 * time.Hour
	authCodeTTL           = 10 * time.Minute
	loginTTL              = 10 * time.Minute

	maxRegisteredClients = 1000
	// RFC 7636 section 4.1 bounds on the PKCE code_verifier length.
	minVerifierLen = 43
	maxVerifierLen = 128
)

var (
	errTokenExpired = errors.New("access token expired")
	errTokenInvalid = errors.New("access token invalid")
)

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// hashToken is how secrets (codes, refresh tokens) are keyed at rest.
func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Server) issueAccessToken(userID string) (string, error) {
	now := s.cfg.Now()
	claims := jwt.RegisteredClaims{
		Issuer:    s.base,
		Subject:   userID,
		Audience:  jwt.ClaimStrings{s.resourceURL()},
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(s.cfg.AccessTokenTTL)),
		ID:        uuid.NewString(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.signingKey)
}

// verifyAccessToken checks signature, issuer, audience and expiry, and returns
// the platform user id.
func (s *Server) verifyAccessToken(raw string) (string, error) {
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(s.base),
		jwt.WithAudience(s.resourceURL()),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.cfg.Now),
	)
	var claims jwt.RegisteredClaims
	_, err := parser.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return s.signingKey, nil })
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		return "", errTokenExpired
	case err != nil || claims.Subject == "":
		return "", errTokenInvalid
	}
	return claims.Subject, nil
}

type oauthClient struct {
	redirectURIs []string
}

type loginRequest struct {
	clientID      string
	redirectURI   string
	state         string
	codeChallenge string
	nonce         string
	expires       time.Time
}

type authCode struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	userID        string
	expires       time.Time
}

type refreshRecord struct {
	clientID string
	userID   string
	expires  time.Time
}

// oauthState is the in-memory authorization server state. Records are removed
// when consumed, which is also how tokens are invalidated.
type oauthState struct {
	mu      sync.Mutex
	clients map[string]oauthClient
	logins  map[string]loginRequest
	codes   map[string]authCode
	refresh map[string]refreshRecord
}

func newOAuthState() *oauthState {
	return &oauthState{
		clients: map[string]oauthClient{},
		logins:  map[string]loginRequest{},
		codes:   map[string]authCode{},
		refresh: map[string]refreshRecord{},
	}
}

func (o *oauthState) client(id string) (oauthClient, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.clients[id]
	return c, ok
}

func (o *oauthState) takeLogin(id string) (loginRequest, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	l, ok := o.logins[hashToken(id)]
	delete(o.logins, hashToken(id))
	return l, ok
}

func (o *oauthState) takeCode(code string) (authCode, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.codes[hashToken(code)]
	delete(o.codes, hashToken(code))
	return c, ok
}

func (o *oauthState) takeRefresh(token string) (refreshRecord, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	r, ok := o.refresh[hashToken(token)]
	delete(o.refresh, hashToken(token))
	return r, ok
}

func (o *oauthState) putLogin(id string, l loginRequest, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.purgeExpired(now)
	o.logins[hashToken(id)] = l
}

func (o *oauthState) putCode(code string, c authCode, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.purgeExpired(now)
	o.codes[hashToken(code)] = c
}

func (o *oauthState) putRefresh(token string, r refreshRecord, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.purgeExpired(now)
	o.refresh[hashToken(token)] = r
}

// addClient registers a client unless the registration cap is reached.
func (o *oauthState) addClient(id string, c oauthClient) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.clients) >= maxRegisteredClients {
		return false
	}
	o.clients[id] = c
	return true
}

// purgeExpired drops records nobody consumed in time; the caller holds o.mu.
func (o *oauthState) purgeExpired(now time.Time) {
	for k, l := range o.logins {
		if now.After(l.expires) {
			delete(o.logins, k)
		}
	}
	for k, c := range o.codes {
		if now.After(c.expires) {
			delete(o.codes, k)
		}
	}
	for k, r := range o.refresh {
		if now.After(r.expires) {
			delete(o.refresh, k)
		}
	}
}
