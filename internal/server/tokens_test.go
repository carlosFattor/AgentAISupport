package server_test

import (
	"encoding/json"
	"github.com/carlosFattor/AgentAISupport/internal/server"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var body struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.ErrorDescription == "" {
		t.Fatalf("response is not in the standard error format (err=%v, body=%+v)", err, body)
	}
	return body.Error
}

func (e *env) forgeToken(method jwt.SigningMethod, key any, mutate func(jwt.MapClaims)) string {
	e.t.Helper()
	claims := jwt.MapClaims{
		"iss": e.ts.URL,
		"sub": "any-user",
		"aud": e.ts.URL + "/mcp",
		"iat": e.clock.Now().Unix(),
		"exp": e.clock.Now().Add(time.Hour).Unix(),
	}
	if mutate != nil {
		mutate(claims)
	}
	s, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestInvalidAccessTokensAreRejectedWithTheStandardError(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	tk := bot.login(alice)
	aliceID := e.whoami(tk.Access).UserID

	wrongKey := []byte("a-completely-different-signing-key!")
	cases := map[string]string{
		"malformed":         "not-a-jwt",
		"forged signature":  e.forgeToken(jwt.SigningMethodHS256, wrongKey, func(c jwt.MapClaims) { c["sub"] = aliceID }),
		"wrong audience":    e.forgeToken(jwt.SigningMethodHS256, testSigningKey, func(c jwt.MapClaims) { c["sub"] = aliceID; c["aud"] = "https://elsewhere.example.com/mcp" }),
		"wrong issuer":      e.forgeToken(jwt.SigningMethodHS256, testSigningKey, func(c jwt.MapClaims) { c["sub"] = aliceID; c["iss"] = "https://evil.example.com" }),
		"unknown user":      e.forgeToken(jwt.SigningMethodHS256, testSigningKey, func(c jwt.MapClaims) { c["sub"] = "no-such-user" }),
		"missing expiry":    e.forgeToken(jwt.SigningMethodHS256, testSigningKey, func(c jwt.MapClaims) { c["sub"] = aliceID; delete(c, "exp") }),
		"alg none":          e.forgeToken(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, func(c jwt.MapClaims) { c["sub"] = aliceID }),
		"google id token":   e.google.signIDToken(jwt.MapClaims{"iss": e.google.ts.URL, "aud": googleClientID, "sub": alice.Sub, "exp": e.clock.Now().Add(time.Hour).Unix()}),
		"google opaque one": "google-access-token-not-for-mcp",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			resp := e.rawMCP(token)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
			if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
				t.Errorf("WWW-Authenticate = %q, want error=invalid_token", resp.Header.Get("WWW-Authenticate"))
			}
			if code := errorCode(t, resp); code != "invalid_token" {
				t.Errorf("error = %q, want invalid_token", code)
			}
		})
	}
}

func TestExpiredAccessTokenIsRejectedUntilRefreshed(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	tk := bot.login(alice)

	e.clock.Advance(time.Hour + time.Second)

	resp := e.rawMCP(tk.Access)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for an expired token", resp.StatusCode)
	}
	if code := errorCode(t, resp); code != "invalid_token" {
		t.Fatalf("error = %q, want invalid_token", code)
	}

	status, body := bot.refresh(tk.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh failed: %d %v", status, body)
	}
	renewed := toTokens(t, body)
	if got := e.whoami(renewed.Access); got.DisplayName != "Alice" {
		t.Fatalf("renewed token resolves to %+v, want Alice", got)
	}
}

func TestRefreshTokensRotateAndCannotBeReused(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	first := bot.login(alice)

	status, body := bot.refresh(first.Refresh)
	if status != http.StatusOK {
		t.Fatalf("first refresh failed: %d %v", status, body)
	}
	second := toTokens(t, body)
	if second.Refresh == first.Refresh {
		t.Fatal("refresh token was not rotated")
	}

	status, body = bot.refresh(first.Refresh)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("reusing a rotated refresh token = %d %v, want 400 invalid_grant", status, body)
	}
	if status, _ := bot.refresh(second.Refresh); status != http.StatusOK {
		t.Fatalf("the newest refresh token should still work, got %d", status)
	}
}

func TestRefreshTokenExpiresAfterSevenDays(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	tk := bot.login(alice)

	e.clock.Advance(7*24*time.Hour + time.Second)

	status, body := bot.refresh(tk.Refresh)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("expired refresh = %d %v, want 400 invalid_grant", status, body)
	}
}

func TestRefreshTokenCannotBeUsedByAnotherClient(t *testing.T) {
	e := newEnv(t)
	tk := e.newOpenBot().login(alice)
	attacker := e.newOpenBot()

	status, body := attacker.refresh(tk.Refresh)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("cross-client refresh = %d %v, want 400 invalid_grant", status, body)
	}
}

func TestAccessTokenLifetimeIsConfigurable(t *testing.T) {
	e := newEnv(t, func(c *server.Config) { c.AccessTokenTTL = time.Minute })
	bot := e.newOpenBot()
	tk := bot.login(alice)

	if tk.Expires != 60 {
		t.Fatalf("expires_in = %d, want 60", tk.Expires)
	}
	e.whoami(tk.Access)

	e.clock.Advance(61 * time.Second)
	resp := e.rawMCP(tk.Access)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 once the short lifetime has passed", resp.StatusCode)
	}
	resp.Body.Close()
}
