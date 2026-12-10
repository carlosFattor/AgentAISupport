package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listedUser struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Role        string `json:"role"`
	Active      bool   `json:"active"`
}

func usersFrom(t *testing.T, res *mcp.CallToolResult) []listedUser {
	t.Helper()
	raw, _ := json.Marshal(res.StructuredContent)
	var out struct {
		Users []listedUser `json:"users"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode users %s: %v", raw, err)
	}
	return out.Users
}

func userNamed(t *testing.T, users []listedUser, name string) listedUser {
	t.Helper()
	for _, u := range users {
		if u.DisplayName == name {
			return u
		}
	}
	t.Fatalf("no user named %q in %+v", name, users)
	return listedUser{}
}

// failureCode extracts the machine-readable code from a failed tool call.
func failureCode(t *testing.T, res *mcp.CallToolResult, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("expected a tool failure result, got protocol error: %v", err)
	}
	if !res.IsError || len(res.Content) == 0 {
		t.Fatalf("expected a tool failure, got %+v", res)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content %T", res.Content[0])
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(text.Text), &body) != nil || body.Code == "" || body.Message == "" {
		t.Fatalf("failure is not in the code+message format: %q", text.Text)
	}
	return body.Code
}

func toolNames(t *testing.T, e *env, token string) []string {
	t.Helper()
	session, err := e.connect(token)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestToolListDependsOnTheCallersRole(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()

	if got := toolNames(t, e, bot.login(alice).Access); !slices.Equal(got, []string{"get_application_health", "list_my_applications", "whoami"}) {
		t.Errorf("USER sees %v, want get_application_health, list_my_applications and whoami", got)
	}
	want := []string{
		"add_environment", "assign_application", "create_application", "get_application_health", "list_applications", "list_audit_logs",
		"list_my_applications", "list_users", "remove_integration", "set_integration", "set_integration_scope", "set_user_active",
		"set_user_role", "test_integration", "unassign_application", "update_application", "update_environment", "whoami",
	}
	if got := toolNames(t, e, bot.login(root).Access); !slices.Equal(got, want) {
		t.Errorf("ADMIN sees %v, want %v", got, want)
	}
}

func TestUsersCannotCallAdminToolsEvenByName(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	userTk := bot.login(alice)
	bobID := e.whoami(bot.login(bob).Access).UserID

	for name, args := range map[string]map[string]any{
		"list_users":      nil,
		"set_user_role":   {"user_id": bobID, "role": "ADMIN"},
		"set_user_active": {"user_id": bobID, "active": false},
	} {
		res, err := e.callTool(userTk.Access, name, args)
		if code := failureCode(t, res, err); code != "forbidden" {
			t.Errorf("%s as USER: code = %q, want forbidden", name, code)
		}
	}
	if got := e.whoami(bot.login(bob).Access); got.Role != "USER" {
		t.Errorf("a refused call must change nothing, bob is now %+v", got)
	}
}

func TestAdminListsUsers(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTk := bot.login(root)
	bot.login(alice)

	users := usersFrom(t, e.mustCallTool(adminTk.Access, "list_users", nil))
	if len(users) != 2 {
		t.Fatalf("users = %+v, want 2", users)
	}
	a := userNamed(t, users, "Alice")
	if a.Role != "USER" || !a.Active || a.Email != "alice@example.com" || a.UserID == "" {
		t.Errorf("alice = %+v", a)
	}
	if r := userNamed(t, users, "Root"); r.Role != "ADMIN" {
		t.Errorf("root = %+v, want ADMIN", r)
	}
}

func TestAdminPromotesAndDemotesUsersAndRolesPersist(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTk := bot.login(root)
	aliceTk := bot.login(alice)
	aliceID := e.whoami(aliceTk.Access).UserID

	res := e.mustCallTool(adminTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "ADMIN"})
	if got := usersFrom(t, e.mustCallTool(adminTk.Access, "list_users", nil)); userNamed(t, got, "Alice").Role != "ADMIN" {
		t.Fatalf("alice should be ADMIN after promotion, result: %+v", res.StructuredContent)
	}
	// The role is read on every request, so alice's existing token changes behavior at once.
	if got := e.whoami(aliceTk.Access); got.Role != "ADMIN" {
		t.Fatalf("whoami after promotion = %+v, want ADMIN", got)
	}

	e.restart()
	if got := e.whoami(bot.login(alice).Access); got.Role != "ADMIN" {
		t.Fatalf("an ADMIN-set role must survive restarts and later logins, got %+v", got)
	}

	e.mustCallTool(adminTk.Access, "set_user_role", map[string]any{"user_id": aliceID, "role": "USER"})
	if got := e.whoami(aliceTk.Access); got.Role != "USER" {
		t.Fatalf("whoami after demotion = %+v, want USER", got)
	}
}

func TestAdminDeactivatesAndReactivatesUsers(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTk := bot.login(root)
	aliceTk := bot.login(alice)
	aliceID := e.whoami(aliceTk.Access).UserID

	e.mustCallTool(adminTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
	if resp := e.rawMCP(aliceTk.Access); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("deactivated user MCP status = %d, want 403", resp.StatusCode)
	}
	if got := usersFrom(t, e.mustCallTool(adminTk.Access, "list_users", nil)); userNamed(t, got, "Alice").Active {
		t.Error("list_users should show alice as inactive")
	}

	e.mustCallTool(adminTk.Access, "set_user_active", map[string]any{"user_id": aliceID, "active": true})
	if got := e.whoami(aliceTk.Access); got.UserID != aliceID {
		t.Fatalf("reactivated user's existing access token should work again, got %+v", got)
	}
	if got := e.whoami(bot.login(alice).Access); got.UserID != aliceID {
		t.Fatalf("reactivated user should sign in again, got %+v", got)
	}
}

func TestAdminToolsRefuseUnsafeOrInvalidRequests(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	adminTk := bot.login(root)
	rootID := e.whoami(adminTk.Access).UserID
	aliceID := e.whoami(bot.login(alice).Access).UserID

	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{"deactivate yourself", "set_user_active", map[string]any{"user_id": rootID, "active": false}, "conflict"},
		{"demote yourself", "set_user_role", map[string]any{"user_id": rootID, "role": "USER"}, "conflict"},
		{"unknown user", "set_user_active", map[string]any{"user_id": "00000000-0000-0000-0000-000000000000", "active": false}, "not_found"},
		{"malformed user id", "set_user_role", map[string]any{"user_id": "not-a-uuid", "role": "USER"}, "not_found"},
		{"invalid role", "set_user_role", map[string]any{"user_id": aliceID, "role": "SUPERUSER"}, "invalid_argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.callTool(adminTk.Access, tc.tool, tc.args)
			if got := failureCode(t, res, err); got != tc.want {
				t.Errorf("code = %q, want %q", got, tc.want)
			}
		})
	}
	if got := e.whoami(adminTk.Access); got.Role != "ADMIN" {
		t.Errorf("the admin must still be ADMIN, got %+v", got)
	}
}

func TestConfiguredAdminIsRestoredAtNextLoginAfterADemotion(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub, bob.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	bobTk := bot.login(bob)
	rootID := e.whoami(rootTk.Access).UserID

	e.mustCallTool(bobTk.Access, "set_user_role", map[string]any{"user_id": rootID, "role": "USER"})
	if got := e.whoami(rootTk.Access); got.Role != "USER" {
		t.Fatalf("a demotion applies at once, got %+v", got)
	}
	if got := e.whoami(bot.login(root).Access); got.Role != "ADMIN" {
		t.Fatalf("a configured ADMIN is ADMIN again at the next login, got %+v", got)
	}
}

func TestDeactivatedAdminCannotUseAdminTools(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub, bob.Sub))
	bot := e.newOpenBot()
	rootTk := bot.login(root)
	bobTk := bot.login(bob)

	e.mustCallTool(bobTk.Access, "set_user_active", map[string]any{
		"user_id": e.whoami(rootTk.Access).UserID,
		"active":  false,
	})
	if resp := e.rawMCP(rootTk.Access); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("deactivated admin MCP status = %d, want 403", resp.StatusCode)
	}
}
