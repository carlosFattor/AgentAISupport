package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAuthorizationCodeIsBoundToPKCEAndSingleUse(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()

	t.Run("wrong code verifier", func(t *testing.T) {
		p := newPKCE()
		code := bot.browserLogin(alice, p).Query().Get("code")
		status, body := bot.exchangeCode(code, newPKCE().verifier)
		if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Fatalf("exchange = %d %v, want 400 invalid_grant", status, body)
		}
		// The failed attempt burns the code: the legitimate verifier no longer works.
		if status, _ := bot.exchangeCode(code, p.verifier); status != http.StatusBadRequest {
			t.Errorf("code survived a failed exchange, status %d", status)
		}
	})

	t.Run("code verifier outside the RFC 7636 length bounds", func(t *testing.T) {
		for _, verifier := range []string{"too-short", strings.Repeat("a", 129)} {
			p := pkceFor(verifier)
			code := bot.browserLogin(alice, p).Query().Get("code")
			if status, body := bot.exchangeCode(code, p.verifier); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Errorf("verifier of %d chars: %d %v, want 400 invalid_grant", len(verifier), status, body)
			}
		}
	})

	t.Run("code reuse", func(t *testing.T) {
		p := newPKCE()
		code := bot.browserLogin(alice, p).Query().Get("code")
		if status, _ := bot.exchangeCode(code, p.verifier); status != http.StatusOK {
			t.Fatalf("first exchange status = %d", status)
		}
		if status, body := bot.exchangeCode(code, p.verifier); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Errorf("second exchange = %d %v, want 400 invalid_grant", status, body)
		}
	})

	t.Run("expired code", func(t *testing.T) {
		p := newPKCE()
		code := bot.browserLogin(alice, p).Query().Get("code")
		e.clock.Advance(11 * time.Minute)
		if status, body := bot.exchangeCode(code, p.verifier); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Errorf("expired code = %d %v, want 400 invalid_grant", status, body)
		}
	})

	t.Run("another client redeeming the code", func(t *testing.T) {
		p := newPKCE()
		code := bot.browserLogin(alice, p).Query().Get("code")
		attacker := e.newOpenBot()
		if status, body := attacker.exchangeCode(code, p.verifier); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Errorf("cross-client exchange = %d %v, want 400 invalid_grant", status, body)
		}
	})
}

func TestAuthorizeRejectsUnsafeRequests(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := url.Values{
		"response_type":         {"code"},
		"client_id":             {bot.clientID},
		"redirect_uri":          {botRedirectURI},
		"code_challenge":        {newPKCE().challenge},
		"code_challenge_method": {"S256"},
	}
	get := func(mutate func(url.Values)) *http.Response {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		mutate(q)
		resp, err := client.Get(e.ts.URL + "/authorize?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	t.Run("unregistered redirect URI is never redirected to", func(t *testing.T) {
		resp := get(func(q url.Values) { q.Set("redirect_uri", "https://evil.example.com/steal") })
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Errorf("status=%d location=%q, want 400 and no redirect", resp.StatusCode, resp.Header.Get("Location"))
		}
	})
	t.Run("unknown client", func(t *testing.T) {
		resp := get(func(q url.Values) { q.Set("client_id", "nope") })
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Errorf("status=%d location=%q, want 400 and no redirect", resp.StatusCode, resp.Header.Get("Location"))
		}
	})
	for name, mutate := range map[string]func(url.Values){
		"missing PKCE":   func(q url.Values) { q.Del("code_challenge") },
		"plain PKCE":     func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"wrong resource": func(q url.Values) { q.Set("resource", "https://other.example.com/mcp") },
		"implicit flow":  func(q url.Values) { q.Set("response_type", "token") },
	} {
		t.Run(name, func(t *testing.T) {
			resp := get(mutate)
			loc, err := resp.Location()
			if err != nil || loc.Query().Get("error") == "" || loc.Query().Get("code") != "" {
				t.Errorf("status=%d location=%v, want a redirect carrying an error and no code", resp.StatusCode, loc)
			}
		})
	}
}

func TestClientRegistrationRejectsUnsafeRedirectURIs(t *testing.T) {
	e := newEnv(t)
	for _, uri := range []string{"http://evil.example.com/cb", "https://app.example.com/cb#frag", "javascript:alert(1)", "relative/path"} {
		resp, err := http.Post(e.ts.URL+"/register", "application/json",
			strings.NewReader(`{"redirect_uris":["`+uri+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("redirect %q: status %d, want 400", uri, resp.StatusCode)
		}
		if code := errorCode(t, resp); code != "invalid_redirect_uri" {
			t.Errorf("redirect %q: error %q, want invalid_redirect_uri", uri, code)
		}
	}
}

// Native clients such as OpenBot register a loopback redirect and then use an
// ephemeral port, which RFC 8252 section 7.3 says the server must accept.
func TestLoopbackRedirectMatchesRegisteredURIIgnoringPort(t *testing.T) {
	t.Run("any port on the registered loopback redirect", func(t *testing.T) {
		e := newEnv(t)
		bot := e.registerOpenBot("http://127.0.0.1/callback")
		bot.redirectURI = "http://127.0.0.1:53211/callback"
		if got := e.whoami(bot.login(alice).Access); got.DisplayName != "Alice" {
			t.Fatalf("whoami = %+v, want Alice", got)
		}
	})

	t.Run("localhost and 127.0.0.1 are interchangeable", func(t *testing.T) {
		e := newEnv(t)
		bot := e.registerOpenBot("http://127.0.0.1:8765/callback")
		bot.redirectURI = "http://localhost:8765/callback"
		if got := e.whoami(bot.login(alice).Access); got.DisplayName != "Alice" {
			t.Fatalf("whoami = %+v, want Alice", got)
		}
	})

	for name, redirect := range map[string]string{
		"different path":      "http://127.0.0.1:53211/elsewhere",
		"non-loopback host":   "http://192.168.1.10:53211/callback",
		"https on loopback":   "https://127.0.0.1:53211/callback",
		"loopback prefix tld": "http://127.0.0.1.evil.example.com:53211/callback",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			e := newEnv(t)
			bot := e.registerOpenBot("http://127.0.0.1/callback")
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			q := url.Values{
				"response_type":         {"code"},
				"client_id":             {bot.clientID},
				"redirect_uri":          {redirect},
				"code_challenge":        {newPKCE().challenge},
				"code_challenge_method": {"S256"},
			}
			resp, err := client.Get(e.ts.URL + "/authorize?" + q.Encode())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
				t.Errorf("status=%d location=%q, want 400 and no redirect", resp.StatusCode, resp.Header.Get("Location"))
			}
		})
	}
}
