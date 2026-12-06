package server_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/carlosFattor/AgentAISupport/internal/server"
)

var bob = identity{Sub: "google-sub-bob", Email: "bob@example.com", Name: "Bob"}

var root = identity{Sub: "google-sub-root", Email: "root@example.com", Name: "Root"}

func withAdmins(subjects ...string) func(*server.Config) {
	return func(c *server.Config) { c.AdminSubjects = subjects }
}

func TestTwoUsersGetIndependentIdentities(t *testing.T) {
	e := newEnv(t)
	// Same OpenBot client on a shared machine, two different people.
	bot := e.newOpenBot()
	aliceTokens := bot.login(alice)
	bobTokens := bot.login(bob)

	if aliceTokens.Access == bobTokens.Access || aliceTokens.Refresh == bobTokens.Refresh {
		t.Fatal("two users must never be issued the same tokens")
	}
	a, b := e.whoami(aliceTokens.Access), e.whoami(bobTokens.Access)
	if a.DisplayName != "Alice" || b.DisplayName != "Bob" || a.UserID == b.UserID {
		t.Fatalf("identities are mixed up: alice=%+v bob=%+v", a, b)
	}

	// Bob's refresh token yields Bob again, never Alice.
	status, body := bot.refresh(bobTokens.Refresh)
	if status != http.StatusOK {
		t.Fatalf("refresh failed: %d %v", status, body)
	}
	if got := e.whoami(toTokens(t, body).Access); got.UserID != b.UserID {
		t.Fatalf("refreshed token resolves to %+v, want Bob", got)
	}
}

func TestNewUsersAreProvisionedAsUserAndAdminComesOnlyFromConfig(t *testing.T) {
	e := newEnv(t, func(c *server.Config) { c.AdminSubjects = []string{bob.Sub} })
	bot := e.newOpenBot()

	// Alice is the first person ever to log in and must not become ADMIN.
	if got := e.whoami(bot.login(alice).Access); got.Role != "USER" {
		t.Errorf("first user role = %q, want USER", got.Role)
	}
	if got := e.whoami(bot.login(bob).Access); got.Role != "ADMIN" {
		t.Errorf("configured admin role = %q, want ADMIN", got.Role)
	}
}

func TestIdentityIsKeyedByGoogleSubjectNotEmail(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()

	before := e.whoami(bot.login(alice).Access)
	renamed := identity{Sub: alice.Sub, Email: "alice.new@example.com", Name: "Alice"}
	after := e.whoami(bot.login(renamed).Access)
	if after.UserID != before.UserID || after.Email != "alice.new@example.com" {
		t.Errorf("same subject with a new email should be the same user: before=%+v after=%+v", before, after)
	}

	impostor := identity{Sub: "google-sub-mallory", Email: "alice.new@example.com", Name: "Mallory"}
	if got := e.whoami(bot.login(impostor).Access); got.UserID == before.UserID {
		t.Error("a different Google subject must never map to an existing user, even with the same email")
	}
}

func TestDeactivatedUserLosesAccessImmediately(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTokens := bot.login(root)
	tk := bot.login(alice)
	e.mustCallTool(adminTokens.Access, "set_user_active", map[string]any{
		"user_id": e.whoami(tk.Access).UserID,
		"active":  false,
	})

	resp := e.rawMCP(tk.Access)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("MCP status = %d, want 403", resp.StatusCode)
	}
	if code := errorCode(t, resp); code != "access_denied" {
		t.Errorf("MCP error = %q, want access_denied", code)
	}

	if status, body := bot.refresh(tk.Refresh); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("refresh = %d %v, want 400 invalid_grant", status, body)
	}

	loc := bot.browserLogin(alice, newPKCE())
	if loc.Query().Get("error") != "access_denied" || loc.Query().Get("code") != "" {
		t.Errorf("login redirect = %s, want error=access_denied and no code", loc)
	}
}

func TestInvalidGoogleIdentityNeverYieldsAnAuthorizationCode(t *testing.T) {
	cases := map[string]func(jwt.MapClaims){
		"wrong audience": func(c jwt.MapClaims) { c["aud"] = "some-other-client" },
		"wrong issuer":   func(c jwt.MapClaims) { c["iss"] = "https://evil.example.com" },
		"expired":        func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-2 * time.Hour).Unix() },
		"wrong nonce":    func(c jwt.MapClaims) { c["nonce"] = "replayed-from-another-login" },
		"bad signature":  nil,
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			bot := e.newOpenBot()
			e.google.mu.Lock()
			e.google.mutateClaims = mutate
			if name == "bad signature" {
				e.google.signWith = mustRSAKey(t)
			}
			e.google.mu.Unlock()

			loc := bot.browserLogin(alice, newPKCE())
			if loc.Query().Get("error") != "access_denied" || loc.Query().Get("code") != "" {
				t.Fatalf("redirect = %s, want error=access_denied and no code", loc)
			}
		})
	}
}

func TestSecretsNeverAppearInLogs(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()
	p := newPKCE()
	loc := bot.browserLogin(alice, p)
	code := loc.Query().Get("code")
	status, body := bot.exchangeCode(code, p.verifier)
	if status != http.StatusOK {
		t.Fatalf("exchange failed: %d %v", status, body)
	}
	tk := toTokens(t, body)
	e.whoami(tk.Access)
	bot.refresh(tk.Refresh)
	e.rawMCP("a-rejected-token-value")

	logs := e.logs.String()
	if logs == "" {
		t.Fatal("expected some operational logging")
	}
	for name, secret := range map[string]string{
		"access token":         tk.Access,
		"refresh token":        tk.Refresh,
		"authorization code":   code,
		"pkce verifier":        p.verifier,
		"google client secret": googleClientSecret,
		"google access token":  "google-access-token-not-for-mcp",
		"rejected bearer":      "a-rejected-token-value",
		"signing key":          string(testSigningKey),
	} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain the %s", name)
		}
	}
}

func TestLoginLogsTheGoogleSubjectSoItCanBeListedAsAdmin(t *testing.T) {
	e := newEnv(t)
	e.newOpenBot().login(alice)

	if want := "google_sub=" + alice.Sub; !strings.Contains(e.logs.String(), want) {
		t.Fatalf("login log should contain %q, got:\n%s", want, e.logs.String())
	}
}
