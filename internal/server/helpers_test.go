package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/carlosFattor/AgentAISupport/internal/connector/dynatrace"
	"github.com/carlosFattor/AgentAISupport/internal/connector/grafana"
	"github.com/carlosFattor/AgentAISupport/internal/server"
)

const (
	googleClientID     = "platform-client-id"
	googleClientSecret = "platform-client-secret"
	botRedirectURI     = "http://localhost:8765/callback"
)

var testSigningKey = []byte("0123456789abcdef0123456789abcdef")

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type identity struct{ Sub, Email, Name string }

// fakeGoogle is a minimal OIDC provider: discovery, JWKS, authorize and token.
type fakeGoogle struct {
	ts    *httptest.Server
	key   *rsa.PrivateKey
	clock *fakeClock

	mu           sync.Mutex
	next         identity
	codes        map[string]pendingCode
	mutateClaims func(jwt.MapClaims)
	// signWith, when set, signs ID tokens with a key Google does not publish.
	signWith *rsa.PrivateKey
}

type pendingCode struct {
	who   identity
	nonce string
}

func newFakeGoogle(t *testing.T, clock *fakeClock) *fakeGoogle {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGoogle{key: key, clock: clock, codes: map[string]pendingCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", g.discovery)
	mux.HandleFunc("GET /jwks", g.jwks)
	mux.HandleFunc("GET /authorize", g.authorize)
	mux.HandleFunc("POST /token", g.token)
	g.ts = httptest.NewServer(mux)
	t.Cleanup(g.ts.Close)
	return g
}

// LoginAs sets who the next browser login at the fake Google signs in as.
func (g *fakeGoogle) LoginAs(who identity) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next = who
}

func (g *fakeGoogle) discovery(w http.ResponseWriter, _ *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                g.ts.URL,
		"authorization_endpoint":                g.ts.URL + "/authorize",
		"token_endpoint":                        g.ts.URL + "/token",
		"jwks_uri":                              g.ts.URL + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (g *fakeGoogle) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := g.key.PublicKey
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "fake-google-key",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (g *fakeGoogle) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code := randomString()
	g.mu.Lock()
	g.codes[code] = pendingCode{who: g.next, nonce: q.Get("nonce")}
	g.mu.Unlock()
	redirect, _ := url.Parse(q.Get("redirect_uri"))
	rq := redirect.Query()
	rq.Set("code", code)
	rq.Set("state", q.Get("state"))
	redirect.RawQuery = rq.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (g *fakeGoogle) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.FormValue("client_id"), r.FormValue("client_secret")
	}
	if id != googleClientID || secret != googleClientSecret {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	g.mu.Lock()
	pc, found := g.codes[r.FormValue("code")]
	delete(g.codes, r.FormValue("code"))
	g.mu.Unlock()
	if !found {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	idToken := g.signIDToken(g.claimsFor(pc))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "google-access-token-not-for-mcp",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (g *fakeGoogle) claimsFor(pc pendingCode) jwt.MapClaims {
	claims := jwt.MapClaims{
		"iss": g.ts.URL, "aud": googleClientID, "sub": pc.who.Sub,
		"email": pc.who.Email, "name": pc.who.Name, "nonce": pc.nonce,
		"iat": g.clock.Now().Unix(), "exp": g.clock.Now().Add(time.Hour).Unix(),
	}
	g.mu.Lock()
	mutate := g.mutateClaims
	g.mu.Unlock()
	if mutate != nil {
		mutate(claims)
	}
	return claims
}

func (g *fakeGoogle) signIDToken(claims jwt.MapClaims) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "fake-google-key"
	key := g.key
	g.mu.Lock()
	if g.signWith != nil {
		key = g.signWith
	}
	g.mu.Unlock()
	s, err := tok.SignedString(key)
	if err != nil {
		panic(err)
	}
	return s
}

func randomString() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type env struct {
	t      *testing.T
	ts     *httptest.Server
	google *fakeGoogle
	clock  *fakeClock
	logs   *syncBuffer
	cfg    server.Config

	mu        sync.Mutex
	instances []*server.Server
	next      int
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newEnv(t *testing.T, mutate ...func(*server.Config)) *env {
	t.Helper()
	e := &env{t: t, clock: &fakeClock{t: time.Now().Truncate(time.Second)}, logs: &syncBuffer{}}
	e.google = newFakeGoogle(t, e.clock)

	// The test server stands in for the load balancer in front of one or more
	// application instances that share a single database.
	e.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.pick().Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(e.ts.Close)

	e.cfg = server.Config{
		BaseURL:            e.ts.URL,
		GoogleIssuer:       e.google.ts.URL,
		GoogleClientID:     googleClientID,
		GoogleClientSecret: googleClientSecret,
		SigningKey:         testSigningKey,
		EncryptionKey:      testEncryptionKey,
		Dynatrace:          dynatrace.New(dynatrace.WithInsecureURLs(), dynatrace.WithRetryWait(time.Millisecond)),
		Grafana:            grafana.New(grafana.WithRetryWait(time.Millisecond)),
		Now:                e.clock.Now,
		Logger:             slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	for _, m := range mutate {
		m(&e.cfg)
	}
	if e.cfg.DatabaseURL == "" {
		e.cfg.DatabaseURL = newDatabase(t)
	}
	e.addInstance()
	t.Cleanup(e.closeInstances)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server logs:\n%s", e.logs.String())
		}
	})
	return e
}

// addInstance starts another application instance over the same database.
func (e *env) addInstance() *server.Server {
	e.t.Helper()
	srv, err := server.New(context.Background(), e.cfg)
	if err != nil {
		e.t.Fatalf("server.New: %v", err)
	}
	e.mu.Lock()
	e.instances = append(e.instances, srv)
	e.mu.Unlock()
	return srv
}

// restart stops every instance and starts a fresh one over the same database.
func (e *env) restart() {
	e.t.Helper()
	e.closeInstances()
	e.addInstance()
}

func (e *env) closeInstances() {
	e.mu.Lock()
	old := e.instances
	e.instances = nil
	e.next = 0
	e.mu.Unlock()
	for _, s := range old {
		s.Close()
	}
}

func (e *env) pick() *server.Server {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.instances[e.next%len(e.instances)]
	e.next++
	return s
}

func (e *env) getJSON(url string) map[string]any {
	e.t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		e.t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatalf("decode %s: %v", url, err)
	}
	return out
}

// openBot plays the role of the OpenBot OAuth client: dynamic registration,
// Authorization Code + PKCE through the browser, and token calls.
type openBot struct {
	e        *env
	clientID string
	// redirectURI is what the client sends to /authorize and /token. It
	// defaults to the registered URI; tests change it to model loopback ports.
	redirectURI string
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
}

func (e *env) newOpenBot() *openBot { return e.registerOpenBot(botRedirectURI) }

func (e *env) registerOpenBot(redirectURI string) *openBot {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{
		"client_name":                "OpenBot",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	resp, err := http.Post(e.ts.URL+"/register", "application/json", bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ClientID string `json:"client_id"`
	}
	if resp.StatusCode != http.StatusCreated || json.NewDecoder(resp.Body).Decode(&out) != nil || out.ClientID == "" {
		e.t.Fatalf("client registration failed: status %d", resp.StatusCode)
	}
	return &openBot{e: e, clientID: out.ClientID, redirectURI: redirectURI}
}

type pkce struct{ verifier, challenge string }

func newPKCE() pkce {
	v := randomString() + randomString()
	return pkceFor(v)
}

func pkceFor(verifier string) pkce {
	sum := sha256.Sum256([]byte(verifier))
	return pkce{verifier: verifier, challenge: base64.RawURLEncoding.EncodeToString(sum[:])}
}

func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// browserLogin drives /authorize through Google and returns the final redirect
// back to the client, which carries the authorization code.
func (b *openBot) browserLogin(who identity, p pkce) *url.URL {
	b.e.t.Helper()
	b.e.google.LoginAs(who)
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {b.clientID},
		"redirect_uri":          {b.redirectURI},
		"state":                 {"bot-state"},
		"code_challenge":        {p.challenge},
		"code_challenge_method": {"S256"},
		"resource":              {b.e.ts.URL + "/mcp"},
	}
	next := b.e.ts.URL + "/authorize?" + q.Encode()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for range 8 {
		resp, err := client.Get(next)
		if err != nil {
			b.e.t.Fatal(err)
		}
		resp.Body.Close()
		loc, err := resp.Location()
		if err != nil {
			b.e.t.Fatalf("GET %s: status %d without redirect", next, resp.StatusCode)
		}
		if strings.HasPrefix(loc.String(), b.redirectURI) {
			return loc
		}
		next = loc.String()
	}
	b.e.t.Fatal("too many redirects")
	return nil
}

func (b *openBot) postToken(form url.Values) (int, map[string]any) {
	b.e.t.Helper()
	resp, err := http.PostForm(b.e.ts.URL+"/token", form)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (b *openBot) exchangeCode(code, verifier string) (int, map[string]any) {
	return b.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {b.clientID},
		"code":          {code},
		"redirect_uri":  {b.redirectURI},
		"code_verifier": {verifier},
	})
}

func (b *openBot) refresh(refreshToken string) (int, map[string]any) {
	return b.postToken(url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {b.clientID},
		"refresh_token": {refreshToken},
	})
}

// login completes the whole flow for the given Google identity.
func (b *openBot) login(who identity) tokens {
	b.e.t.Helper()
	p := newPKCE()
	loc := b.browserLogin(who, p)
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "bot-state" {
		b.e.t.Fatalf("redirect %s has no code or wrong state", loc)
	}
	status, body := b.exchangeCode(code, p.verifier)
	if status != http.StatusOK {
		b.e.t.Fatalf("token exchange failed: %d %v", status, body)
	}
	return toTokens(b.e.t, body)
}

func toTokens(t *testing.T, body map[string]any) tokens {
	t.Helper()
	raw, _ := json.Marshal(body)
	var tk tokens
	if err := json.Unmarshal(raw, &tk); err != nil || tk.Access == "" || tk.Refresh == "" {
		t.Fatalf("unexpected token response: %s", raw)
	}
	return tk
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

type whoami struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Role        string `json:"role"`
}

// connect opens an MCP session the way OpenBot would, with a bearer token.
func (e *env) connect(token string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "openbot-test", Version: "0"}, nil)
	return client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             e.ts.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
}

func (e *env) whoami(token string) whoami {
	e.t.Helper()
	session, err := e.connect(token)
	if err != nil {
		e.t.Fatalf("connect: %v", err)
	}
	defer session.Close()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil || res.IsError {
		e.t.Fatalf("whoami failed: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var w whoami
	if err := json.Unmarshal(raw, &w); err != nil {
		e.t.Fatalf("decode whoami %s: %v", raw, err)
	}
	return w
}

// rawMCP sends an unauthenticated-or-bearer initialize request and returns the response.
func (e *env) rawMCP(token string) *http.Response {
	e.t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// callTool runs a tool the way OpenBot would and returns the raw result. A
// protocol-level failure comes back as the error.
func (e *env) callTool(token, name string, args map[string]any) (*mcp.CallToolResult, error) {
	e.t.Helper()
	session, err := e.connect(token)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	return session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
}

// mustCallTool fails the test unless the tool call succeeds.
func (e *env) mustCallTool(token, name string, args map[string]any) *mcp.CallToolResult {
	e.t.Helper()
	res, err := e.callTool(token, name, args)
	if err != nil || res.IsError {
		e.t.Fatalf("%s failed: err=%v result=%+v", name, err, res)
	}
	return res
}

// tryLogin runs the whole sign-in like login but reports failures as errors,
// so it can be used from goroutines.
//
// beforeCallback, when given, runs just before the browser reaches the
// platform's Google callback, which is where a user is provisioned; tests use
// it to release many sign-ins at the same instant.
func (b *openBot) tryLogin(who identity, beforeCallback ...func()) (tokens, error) {
	b.e.google.LoginAs(who)
	p := newPKCE()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {b.clientID},
		"redirect_uri":          {b.redirectURI},
		"state":                 {"bot-state"},
		"code_challenge":        {p.challenge},
		"code_challenge_method": {"S256"},
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	next := b.e.ts.URL + "/authorize?" + q.Encode()
	var code string
	for range 8 {
		if len(beforeCallback) > 0 && strings.HasPrefix(next, b.e.ts.URL+"/oauth/google/callback") {
			beforeCallback[0]()
		}
		resp, err := client.Get(next)
		if err != nil {
			return tokens{}, err
		}
		resp.Body.Close()
		loc, err := resp.Location()
		if err != nil {
			return tokens{}, fmt.Errorf("GET %s: status %d without redirect", next, resp.StatusCode)
		}
		if strings.HasPrefix(loc.String(), b.redirectURI) {
			if code = loc.Query().Get("code"); code == "" {
				return tokens{}, fmt.Errorf("redirect %s carries no code", loc)
			}
			break
		}
		next = loc.String()
	}
	resp, err := http.PostForm(b.e.ts.URL+"/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {b.clientID},
		"code":          {code},
		"redirect_uri":  {b.redirectURI},
		"code_verifier": {p.verifier},
	})
	if err != nil {
		return tokens{}, err
	}
	defer resp.Body.Close()
	var tk tokens
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&tk) != nil || tk.Access == "" {
		return tokens{}, fmt.Errorf("token exchange failed: status %d", resp.StatusCode)
	}
	return tk, nil
}
