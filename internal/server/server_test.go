package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/server"
)

func TestUnauthenticatedMCPCallReceivesAuthorizationChallenge(t *testing.T) {
	e := newEnv(t)

	resp, err := http.Post(e.ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	wantMeta := e.ts.URL + "/.well-known/oauth-protected-resource"
	challenge := resp.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(challenge, "Bearer ") || !strings.Contains(challenge, `resource_metadata="`+wantMeta+`"`) {
		t.Fatalf("WWW-Authenticate = %q, want a Bearer challenge pointing at %s", challenge, wantMeta)
	}
	var body struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &body); err != nil || body.Error == "" || body.ErrorDescription == "" {
		t.Fatalf("body = %q, want JSON with error and error_description", raw)
	}

	resource := e.getJSON(wantMeta)
	if resource["resource"] != e.ts.URL+"/mcp" {
		t.Fatalf("resource = %v, want %s/mcp", resource["resource"], e.ts.URL)
	}
	servers, _ := resource["authorization_servers"].([]any)
	if len(servers) != 1 || servers[0] != e.ts.URL {
		t.Fatalf("authorization_servers = %v, want [%s]", servers, e.ts.URL)
	}

	as := e.getJSON(e.ts.URL + "/.well-known/oauth-authorization-server")
	for field, want := range map[string]string{
		"issuer":                 e.ts.URL,
		"authorization_endpoint": e.ts.URL + "/authorize",
		"token_endpoint":         e.ts.URL + "/token",
		"registration_endpoint":  e.ts.URL + "/register",
	} {
		if as[field] != want {
			t.Errorf("%s = %v, want %s", field, as[field], want)
		}
	}
	methods, _ := as["code_challenge_methods_supported"].([]any)
	if len(methods) != 1 || methods[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v, want [S256]", methods)
	}
}

func TestNewRejectsInsecureBaseURL(t *testing.T) {
	_, err := server.New(context.Background(), server.Config{
		BaseURL:            "http://agent.example.com",
		DatabaseURL:        "postgres://unused",
		GoogleIssuer:       "https://accounts.google.com",
		GoogleClientID:     "id",
		GoogleClientSecret: "secret",
		SigningKey:         testSigningKey,
	})
	if err == nil {
		t.Fatal("expected an error for a non-HTTPS, non-loopback base URL")
	}
}

var alice = identity{Sub: "google-sub-alice", Email: "alice@example.com", Name: "Alice"}

func TestUserSignsInWithGoogleAndCallsWhoami(t *testing.T) {
	e := newEnv(t)
	bot := e.newOpenBot()

	tk := bot.login(alice)

	if tk.Type != "Bearer" || tk.Expires != 3600 {
		t.Errorf("token type/expires_in = %q/%d, want Bearer/3600", tk.Type, tk.Expires)
	}
	session, err := e.connect(tk.Access)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()
	tools, err := session.ListTools(t.Context(), nil)
	var names []string
	if tools != nil {
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
	}
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{"get_application_health", "list_my_applications", "whoami"}) {
		t.Fatalf("tools = %v, err = %v; want whoami, list_my_applications and get_application_health", names, err)
	}

	got := e.whoami(tk.Access)
	if got.DisplayName != "Alice" || got.Email != "alice@example.com" || got.Role != "USER" || got.UserID == "" {
		t.Fatalf("whoami = %+v, want Alice as USER with an id", got)
	}
	if got.UserID == alice.Sub {
		t.Errorf("user id must be a platform id, not the Google subject")
	}
}

func TestRequestsAreLoggedWithoutTheirQueryString(t *testing.T) {
	e := newEnv(t)

	resp, err := http.Get(e.ts.URL + "/healthz?token=super-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	logs := e.logs.String()
	if !strings.Contains(logs, "path=/healthz") || !strings.Contains(logs, "status=200") {
		t.Errorf("expected a request log line with the path and status, got:\n%s", logs)
	}
	if strings.Contains(logs, "super-secret-value") {
		t.Error("the query string must never be logged: it can carry codes and tokens")
	}
}
