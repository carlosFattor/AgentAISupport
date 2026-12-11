package server_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	appidentity "github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/server"
)

var testEncryptionKey = []byte("fedcba9876543210fedcba9876543210")

// structured decodes the structured output of a tool result into v.
func structured(t *testing.T, res *mcp.CallToolResult, v any) {
	t.Helper()
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

type environmentView struct {
	EnvironmentID string `json:"environment_id"`
	Name          string `json:"name"`
}

type applicationView struct {
	ApplicationID string            `json:"application_id"`
	Name          string            `json:"name"`
	Environments  []environmentView `json:"environments"`
}

type applicationsView struct {
	Applications []applicationView `json:"applications"`
}

func (e *env) applications(token, tool string) []applicationView {
	e.t.Helper()
	var out applicationsView
	structured(e.t, e.mustCallTool(token, tool, nil), &out)
	return out.Applications
}

func (e *env) createApplication(token, name string, environments ...string) applicationView {
	e.t.Helper()
	args := map[string]any{"name": name}
	if len(environments) > 0 {
		args["environments"] = environments
	}
	var out applicationView
	structured(e.t, e.mustCallTool(token, "create_application", args), &out)
	return out
}

func TestAdminCreatesAndListsApplicationsWithEnvironments(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)

	created := e.createApplication(admin, "Payments", "prod", "staging")
	if created.ApplicationID == "" || created.Name != "Payments" || len(created.Environments) != 2 {
		t.Fatalf("created = %+v", created)
	}

	apps := e.applications(admin, "list_applications")
	if len(apps) != 1 || apps[0].ApplicationID != created.ApplicationID {
		t.Fatalf("apps = %+v", apps)
	}
	names := []string{apps[0].Environments[0].Name, apps[0].Environments[1].Name}
	if names[0] != "prod" || names[1] != "staging" {
		t.Errorf("environments = %v", names)
	}
}

func TestApplicationNamesAreUnique(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	e.createApplication(admin, "Payments")

	res, err := e.callTool(admin, "create_application", map[string]any{"name": "payments"})
	if code := failureCode(t, res, err); code != "conflict" {
		t.Errorf("duplicate name: code = %q, want conflict", code)
	}
	res, err = e.callTool(admin, "create_application", map[string]any{"name": "  "})
	if code := failureCode(t, res, err); code != "invalid_argument" {
		t.Errorf("blank name: code = %q, want invalid_argument", code)
	}
}

func TestUsersCannotManageApplications(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	user := newOpenBotTokens(e, alice)
	app := e.createApplication(admin, "Payments", "prod")

	for name, args := range map[string]map[string]any{
		"create_application": {"name": "Sneaky"},
		"list_applications":  nil,
		"update_application": {"application_id": app.ApplicationID, "name": "Renamed"},
	} {
		res, err := e.callTool(user, name, args)
		if code := failureCode(t, res, err); code != "forbidden" {
			t.Errorf("%s as USER: code = %q, want forbidden", name, code)
		}
	}
	if apps := e.applications(admin, "list_applications"); len(apps) != 1 || apps[0].Name != "Payments" {
		t.Errorf("a refused call must change nothing: %+v", apps)
	}
}

func newOpenBotTokens(e *env, who identity) string {
	e.t.Helper()
	return e.newOpenBot().login(who).Access
}

type auditView struct {
	Entries []struct {
		ActorUserID  string         `json:"actor_user_id"`
		Action       string         `json:"action"`
		ResourceType string         `json:"resource_type"`
		ResourceID   string         `json:"resource_id"`
		Details      map[string]any `json:"details"`
	} `json:"entries"`
}

func (e *env) auditEntries(token, action string) auditView {
	e.t.Helper()
	var out auditView
	structured(e.t, e.mustCallTool(token, "list_audit_logs", map[string]any{"action": action}), &out)
	return out
}

func TestAdminManagesEnvironments(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")

	var added environmentView
	structured(t, e.mustCallTool(admin, "add_environment", map[string]any{"application_id": app.ApplicationID, "name": "staging"}), &added)
	if added.EnvironmentID == "" || added.Name != "staging" {
		t.Fatalf("added = %+v", added)
	}
	e.mustCallTool(admin, "update_environment", map[string]any{"environment_id": added.EnvironmentID, "name": "qa"})

	apps := e.applications(admin, "list_applications")
	if got := apps[0].Environments; len(got) != 2 || got[0].Name != "prod" || got[1].Name != "qa" {
		t.Errorf("environments = %+v", got)
	}

	for name, args := range map[string]map[string]any{
		"duplicate on add":    {"application_id": app.ApplicationID, "name": "PROD"},
		"duplicate on rename": {"environment_id": added.EnvironmentID, "name": "prod"},
	} {
		tool := "add_environment"
		if _, rename := args["environment_id"]; rename {
			tool = "update_environment"
		}
		res, err := e.callTool(admin, tool, args)
		if code := failureCode(t, res, err); code != "conflict" {
			t.Errorf("%s: code = %q, want conflict", name, code)
		}
	}
	res, err := e.callTool(admin, "add_environment", map[string]any{"application_id": "00000000-0000-0000-0000-000000000000", "name": "x"})
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("unknown application: code = %q, want not_found", code)
	}
}

func TestCatalogChangesAreAudited(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	adminID := e.whoami(admin).UserID
	app := e.createApplication(admin, "Payments", "prod")
	e.mustCallTool(admin, "update_application", map[string]any{"application_id": app.ApplicationID, "name": "Billing"})

	created := e.auditEntries(admin, "create_application")
	if len(created.Entries) != 1 || created.Entries[0].ActorUserID != adminID ||
		created.Entries[0].ResourceType != "application" || created.Entries[0].ResourceID != app.ApplicationID {
		t.Errorf("create_application entries = %+v", created.Entries)
	}
	renamed := e.auditEntries(admin, "update_application")
	if len(renamed.Entries) != 1 || renamed.Entries[0].Details["from"] != "Payments" || renamed.Entries[0].Details["to"] != "Billing" {
		t.Errorf("update_application entries = %+v", renamed.Entries)
	}
	if env := e.auditEntries(admin, "create_environment"); len(env.Entries) != 1 {
		t.Errorf("create_environment entries = %+v", env.Entries)
	}
}

func TestFailedCreationLeavesNoApplicationBehind(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)

	res, err := e.callTool(admin, "create_application", map[string]any{"name": "Payments", "environments": []string{"prod", "PROD"}})
	if code := failureCode(t, res, err); code != "conflict" {
		t.Fatalf("code = %q, want conflict", code)
	}
	if apps := e.applications(admin, "list_applications"); len(apps) != 0 {
		t.Errorf("a half-created application survived: %+v", apps)
	}
	if got := e.auditEntries(admin, "create_application"); len(got.Entries) != 0 {
		t.Errorf("an entry was recorded for a change that did not happen: %+v", got.Entries)
	}
}

func (e *env) assign(admin, applicationID, userID string) *mcp.CallToolResult {
	e.t.Helper()
	return e.mustCallTool(admin, "assign_application", map[string]any{"application_id": applicationID, "user_id": userID})
}

func TestUsersSeeOnlyTheApplicationsAssignedToThem(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	admin, aliceTk, bobTk := bot.login(root).Access, bot.login(alice).Access, bot.login(bob).Access
	aliceID := e.whoami(aliceTk).UserID

	payments := e.createApplication(admin, "Payments", "prod")
	e.createApplication(admin, "Secret", "prod")

	if apps := e.applications(aliceTk, "list_my_applications"); len(apps) != 0 {
		t.Fatalf("alice sees %+v before any assignment", apps)
	}
	e.assign(admin, payments.ApplicationID, aliceID)

	mine := e.applications(aliceTk, "list_my_applications")
	if len(mine) != 1 || mine[0].Name != "Payments" || len(mine[0].Environments) != 1 {
		t.Errorf("alice sees %+v, want only Payments with its environment", mine)
	}
	if apps := e.applications(bobTk, "list_my_applications"); len(apps) != 0 {
		t.Errorf("bob sees %+v, want nothing", apps)
	}
	if apps := e.applications(admin, "list_my_applications"); len(apps) != 0 {
		t.Errorf("list_my_applications is about assignments, even for an ADMIN: %+v", apps)
	}
}

func TestAssignmentIsIdempotentAndReversible(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	admin, aliceTk := bot.login(root).Access, bot.login(alice).Access
	aliceID := e.whoami(aliceTk).UserID
	app := e.createApplication(admin, "Payments", "prod")

	e.assign(admin, app.ApplicationID, aliceID)
	e.assign(admin, app.ApplicationID, aliceID)
	if got := e.auditEntries(admin, "assign_application"); len(got.Entries) != 1 {
		t.Errorf("repeating an assignment must not duplicate its audit entry: %+v", got.Entries)
	}

	var listed struct {
		Applications []struct {
			Assignees []struct {
				UserID      string `json:"user_id"`
				DisplayName string `json:"display_name"`
			} `json:"assignees"`
		} `json:"applications"`
	}
	structured(t, e.mustCallTool(admin, "list_applications", nil), &listed)
	if a := listed.Applications[0].Assignees; len(a) != 1 || a[0].UserID != aliceID || a[0].DisplayName != "Alice" {
		t.Errorf("assignees = %+v", a)
	}

	e.mustCallTool(admin, "unassign_application", map[string]any{"application_id": app.ApplicationID, "user_id": aliceID})
	e.mustCallTool(admin, "unassign_application", map[string]any{"application_id": app.ApplicationID, "user_id": aliceID})
	if apps := e.applications(aliceTk, "list_my_applications"); len(apps) != 0 {
		t.Errorf("alice still sees %+v after being unassigned", apps)
	}
	if got := e.auditEntries(admin, "unassign_application"); len(got.Entries) != 1 {
		t.Errorf("unassign entries = %+v", got.Entries)
	}
}

func TestAssignmentRejectsUnknownAndDeactivatedUsersAndUsers(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	admin, aliceTk, bobTk := bot.login(root).Access, bot.login(alice).Access, bot.login(bob).Access
	bobID := e.whoami(bobTk).UserID
	app := e.createApplication(admin, "Payments", "prod")
	const unknown = "00000000-0000-0000-0000-000000000000"

	res, err := e.callTool(admin, "assign_application", map[string]any{"application_id": app.ApplicationID, "user_id": unknown})
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("unknown user: code = %q, want not_found", code)
	}
	res, err = e.callTool(admin, "assign_application", map[string]any{"application_id": unknown, "user_id": bobID})
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("unknown application: code = %q, want not_found", code)
	}

	e.mustCallTool(admin, "set_user_active", map[string]any{"user_id": bobID, "active": false})
	res, err = e.callTool(admin, "assign_application", map[string]any{"application_id": app.ApplicationID, "user_id": bobID})
	if code := failureCode(t, res, err); code != "invalid_argument" {
		t.Errorf("deactivated user: code = %q, want invalid_argument", code)
	}

	res, err = e.callTool(aliceTk, "assign_application", map[string]any{"application_id": app.ApplicationID, "user_id": e.whoami(aliceTk).UserID})
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("assign as USER: code = %q, want forbidden", code)
	}
	if apps := e.applications(aliceTk, "list_my_applications"); len(apps) != 0 {
		t.Errorf("a refused self-assignment must change nothing: %+v", apps)
	}
}

func (e *env) setIntegration(admin, applicationID, environmentID, url, token string) integrationView {
	e.t.Helper()
	var out integrationView
	structured(e.t, e.mustCallTool(admin, "set_integration", map[string]any{
		"application_id": applicationID, "environment_id": environmentID,
		"platform": "dynatrace", "url": url, "token": token,
	}), &out)
	return out
}

type integrationView struct {
	IntegrationID  string `json:"integration_id"`
	Platform       string `json:"platform"`
	URL            string `json:"url"`
	Status         string `json:"status"`
	StatusMessage  string `json:"status_message"`
	LastVerifiedAt string `json:"last_verified_at"`
	ManagementZone string `json:"management_zone"`
}

func rawJSON(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAdminSetsAnIntegrationAndTheTokenIsWriteOnly(t *testing.T) {
	dt := newFakeDynatrace(t)
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	admin, aliceTk := bot.login(root).Access, bot.login(alice).Access
	app := e.createApplication(admin, "Payments", "prod")
	e.assign(admin, app.ApplicationID, e.whoami(aliceTk).UserID)

	got := e.setIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, dt.ts.URL, dynatraceToken)
	if got.IntegrationID == "" || got.Platform != "dynatrace" || got.Status != "unverified" || got.URL != dt.ts.URL {
		t.Fatalf("integration = %+v", got)
	}

	adminView := rawJSON(t, e.mustCallTool(admin, "list_applications", nil))
	if !strings.Contains(adminView, got.IntegrationID) || !strings.Contains(adminView, dt.ts.URL) || !strings.Contains(adminView, "unverified") {
		t.Errorf("an ADMIN should see the integration, its URL and status: %s", adminView)
	}
	userView := rawJSON(t, e.mustCallTool(aliceTk, "list_my_applications", nil))
	if !strings.Contains(userView, "dynatrace") || !strings.Contains(userView, "unverified") {
		t.Errorf("a USER should see platform and status: %s", userView)
	}
	if strings.Contains(userView, dt.ts.URL) || strings.Contains(userView, got.IntegrationID) {
		t.Errorf("a USER must never see the URL of an integration: %s", userView)
	}

	for name, out := range map[string]string{
		"set_integration": rawJSON(t, e.mustCallTool(admin, "set_integration", map[string]any{
			"application_id": app.ApplicationID, "environment_id": app.Environments[0].EnvironmentID,
			"platform": "dynatrace", "url": dt.ts.URL, "token": dynatraceToken})),
		"list_applications":    adminView,
		"list_my_applications": userView,
		"audit":                rawJSON(t, e.mustCallTool(admin, "list_audit_logs", nil)),
		"server logs":          e.logs.String(),
	} {
		if strings.Contains(out, dynatraceToken) {
			t.Errorf("the token leaked through %s", name)
		}
	}
}

func TestIntegrationTokenIsStoredEncrypted(t *testing.T) {
	dt := newFakeDynatrace(t)
	dbURL := newDatabase(t)
	e := newEnv(t, withAdmins(root.Sub), func(c *server.Config) { c.DatabaseURL = dbURL })
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	e.setIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, dt.ts.URL, dynatraceToken)

	conn, err := pgx.Connect(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	var sealed []byte
	if err := conn.QueryRow(t.Context(), `SELECT sealed_token FROM integrations`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if len(sealed) == 0 || strings.Contains(string(sealed), "SERVERTEST") || strings.Contains(string(sealed), dynatraceToken) {
		t.Errorf("the stored credential is not encrypted: %q", sealed)
	}
}

func TestReplacingCredentialsKeepsOneIntegrationAndResetsItsStatus(t *testing.T) {
	dt := newFakeDynatrace(t)
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod", "staging")
	prod, staging := app.Environments[0].EnvironmentID, app.Environments[1].EnvironmentID

	first := e.setIntegration(admin, app.ApplicationID, prod, dt.ts.URL, dynatraceToken)
	second := e.setIntegration(admin, app.ApplicationID, prod, dt.ts.URL+"/", dynatraceToken+"-rotated")
	other := e.setIntegration(admin, app.ApplicationID, staging, dt.ts.URL, dynatraceToken)

	if second.IntegrationID != first.IntegrationID || other.IntegrationID == first.IntegrationID {
		t.Errorf("one integration per environment and platform: first=%s second=%s other=%s",
			first.IntegrationID, second.IntegrationID, other.IntegrationID)
	}
	if got := e.auditEntries(admin, "create_integration"); len(got.Entries) != 2 {
		t.Errorf("create_integration entries = %d, want 2", len(got.Entries))
	}
	replaced := e.auditEntries(admin, "replace_integration")
	if len(replaced.Entries) != 1 || replaced.Entries[0].ResourceID != first.IntegrationID {
		t.Fatalf("replace_integration entries = %+v", replaced.Entries)
	}
	if host := replaced.Entries[0].Details["host"]; host == "" || host == nil {
		t.Errorf("audit details should name the host: %+v", replaced.Entries[0].Details)
	}
}

func TestSetIntegrationValidatesItsInput(t *testing.T) {
	// The default connector only accepts Grail tenant URLs.
	e := newEnv(t, withAdmins(root.Sub), func(c *server.Config) { c.Dynatrace = nil })
	admin, aliceTk := newOpenBotTokens(e, root), newOpenBotTokens(e, alice)
	app := e.createApplication(admin, "Payments", "prod")
	other := e.createApplication(admin, "Other", "prod")
	prod := app.Environments[0].EnvironmentID
	const grail = "https://abc12345.apps.dynatrace.com"

	tests := []struct {
		name string
		args map[string]any
		code string
	}{
		{"plain http", map[string]any{"application_id": app.ApplicationID, "environment_id": prod, "platform": "dynatrace", "url": "http://abc12345.apps.dynatrace.com", "token": dynatraceToken}, "invalid_argument"},
		{"classic tenant", map[string]any{"application_id": app.ApplicationID, "environment_id": prod, "platform": "dynatrace", "url": "https://abc12345.live.dynatrace.com", "token": dynatraceToken}, "invalid_argument"},
		{"empty token", map[string]any{"application_id": app.ApplicationID, "environment_id": prod, "platform": "dynatrace", "url": grail, "token": " "}, "invalid_argument"},
		{"unknown platform", map[string]any{"application_id": app.ApplicationID, "environment_id": prod, "platform": "datadog", "url": grail, "token": dynatraceToken}, "invalid_argument"},
		{"unknown environment", map[string]any{"application_id": app.ApplicationID, "environment_id": "00000000-0000-0000-0000-000000000000", "platform": "dynatrace", "url": grail, "token": dynatraceToken}, "not_found"},
		{"environment of another application", map[string]any{"application_id": other.ApplicationID, "environment_id": prod, "platform": "dynatrace", "url": grail, "token": dynatraceToken}, "not_found"},
	}
	for _, tt := range tests {
		res, err := e.callTool(admin, "set_integration", tt.args)
		if code := failureCode(t, res, err); code != tt.code {
			t.Errorf("%s: code = %q, want %q", tt.name, code, tt.code)
		}
	}

	res, err := e.callTool(aliceTk, "set_integration", map[string]any{"application_id": app.ApplicationID, "environment_id": prod, "platform": "dynatrace", "url": grail, "token": dynatraceToken})
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("as USER: code = %q, want forbidden", code)
	}
	if apps := e.applications(admin, "list_applications"); len(apps) != 2 {
		t.Errorf("apps = %+v", apps)
	}
	if got := e.auditEntries(admin, "create_integration"); len(got.Entries) != 0 {
		t.Errorf("refused requests must leave no audit entries: %+v", got.Entries)
	}
}

func TestRemovedIntegrationsDisappearAndCanBeSetAgain(t *testing.T) {
	dt := newFakeDynatrace(t)
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	prod := app.Environments[0].EnvironmentID

	first := e.setIntegration(admin, app.ApplicationID, prod, dt.ts.URL, dynatraceToken)
	e.mustCallTool(admin, "remove_integration", map[string]any{"integration_id": first.IntegrationID})
	if view := rawJSON(t, e.mustCallTool(admin, "list_applications", nil)); strings.Contains(view, first.IntegrationID) {
		t.Errorf("a removed integration is still listed: %s", view)
	}
	res, err := e.callTool(admin, "remove_integration", map[string]any{"integration_id": first.IntegrationID})
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("removing twice: code = %q, want not_found", code)
	}

	again := e.setIntegration(admin, app.ApplicationID, prod, dt.ts.URL, dynatraceToken)
	if again.IntegrationID == first.IntegrationID {
		t.Error("a new integration must not reuse the removed one")
	}
	if got := e.auditEntries(admin, "remove_integration"); len(got.Entries) != 1 || got.Entries[0].ResourceID != first.IntegrationID {
		t.Errorf("remove_integration entries = %+v", got.Entries)
	}
}

func (e *env) testIntegration(token, id string) (*mcp.CallToolResult, error) {
	e.t.Helper()
	return e.callTool(token, "test_integration", map[string]any{"integration_id": id})
}

func (e *env) mustTestIntegration(token, id string) integrationView {
	e.t.Helper()
	var out integrationView
	res, err := e.testIntegration(token, id)
	if err != nil || res.IsError {
		e.t.Fatalf("test_integration failed: err=%v result=%+v", err, res)
	}
	structured(e.t, res, &out)
	return out
}

// integrationSetup configures one integration pointing at a fake tenant.
func integrationSetup(t *testing.T) (*env, *fakeDynatrace, string, applicationView, integrationView) {
	t.Helper()
	dt := newFakeDynatrace(t)
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	in := e.setIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, dt.ts.URL, dynatraceToken)
	return e, dt, admin, app, in
}

func TestTestingAnIntegrationUsesTheStoredTokenAndMarksItActive(t *testing.T) {
	e, dt, admin, _, in := integrationSetup(t)

	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || got.LastVerifiedAt == "" || got.StatusMessage != "" {
		t.Errorf("integration = %+v", got)
	}
	if auth := dt.auth.Load(); auth != "Bearer "+dynatraceToken {
		t.Errorf("Dynatrace was called with %v, want the stored token", auth)
	}
	entries := e.auditEntries(admin, "test_integration")
	if len(entries.Entries) != 1 || entries.Entries[0].Details["status"] != "active" {
		t.Errorf("audit entries = %+v", entries.Entries)
	}
	if strings.Contains(rawJSON(t, e.mustCallTool(admin, "list_audit_logs", nil)), dynatraceToken) {
		t.Error("the token is in the audit log")
	}
}

func TestIntegrationStatusFollowsTheOutcomeOfTheTest(t *testing.T) {
	e, dt, admin, _, in := integrationSetup(t)

	for _, tt := range []struct {
		upstream int
		want     string
	}{
		{http.StatusUnauthorized, "misconfigured"},
		{http.StatusForbidden, "misconfigured"},
		{http.StatusServiceUnavailable, "unreachable"},
		{http.StatusOK, "active"},
	} {
		dt.status.Store(int32(tt.upstream))
		got := e.mustTestIntegration(admin, in.IntegrationID)
		if got.Status != tt.want {
			t.Errorf("Dynatrace answering %d: status = %q, want %q", tt.upstream, got.Status, tt.want)
		}
		if tt.want != "active" && got.StatusMessage == "" {
			t.Errorf("Dynatrace answering %d: the ADMIN gets no explanation", tt.upstream)
		}
	}
}

func TestAFailedTestLeavesTheCredentialsUsable(t *testing.T) {
	e, dt, admin, _, in := integrationSetup(t)

	dt.status.Store(http.StatusServiceUnavailable)
	if got := e.mustTestIntegration(admin, in.IntegrationID); got.Status != "unreachable" {
		t.Fatalf("status = %q", got.Status)
	}
	dt.status.Store(http.StatusOK)
	if got := e.mustTestIntegration(admin, in.IntegrationID); got.Status != "active" {
		t.Errorf("after the outage the same credentials should work again: %+v", got)
	}
	if auth := dt.auth.Load(); auth != "Bearer "+dynatraceToken {
		t.Errorf("the token changed: %v", auth)
	}
}

func TestOnlyAdminsCanTestIntegrations(t *testing.T) {
	e, dt, _, _, in := integrationSetup(t)
	res, err := e.testIntegration(newOpenBotTokens(e, alice), in.IntegrationID)
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("as USER: code = %q, want forbidden", code)
	}
	if dt.calls.Load() != 0 {
		t.Error("a refused test must not reach the platform")
	}
	res, err = e.testIntegration(newOpenBotTokens(e, root), "00000000-0000-0000-0000-000000000000")
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("unknown integration: code = %q, want not_found", code)
	}
}

func TestCredentialsReplacedDuringATestAreNotMarkedByItsResult(t *testing.T) {
	e, dt, admin, app, in := integrationSetup(t)
	entered, release := make(chan struct{}), make(chan struct{})
	hook := func() {
		close(entered)
		<-release
	}
	dt.beforeAnswer.Store(&hook)

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := e.testIntegration(admin, in.IntegrationID)
		done <- res
	}()
	<-entered
	noHook := func() {}
	dt.beforeAnswer.Store(&noHook)
	e.setIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, dt.ts.URL, dynatraceToken+"-rotated")
	close(release)

	if code := failureCode(t, <-done, nil); code != "conflict" {
		t.Errorf("code = %q, want conflict", code)
	}
	if got := e.auditEntries(admin, "test_integration"); len(got.Entries) != 1 || got.Entries[0].Details["discarded"] != true {
		t.Errorf("a test that ran must be audited even when its result is discarded: %+v", got.Entries)
	}
	view := rawJSON(t, e.mustCallTool(admin, "list_applications", nil))
	if !strings.Contains(view, `"status":"unverified"`) {
		t.Errorf("the replaced credentials must stay unverified: %s", view)
	}
}

func TestStoredCredentialsSurviveARestartButNotAChangedKey(t *testing.T) {
	e, dt, admin, _, in := integrationSetup(t)
	e.restart()
	admin = newOpenBotTokens(e, root)
	if got := e.mustTestIntegration(admin, in.IntegrationID); got.Status != "active" {
		t.Fatalf("after a restart with the same key: %+v", got)
	}

	calls := dt.calls.Load()
	e.cfg.EncryptionKey = []byte("another-key-another-key-another!")
	e.restart()
	admin = newOpenBotTokens(e, root)
	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "misconfigured" || !strings.Contains(got.StatusMessage, "decrypt") {
		t.Errorf("with a different key: %+v", got)
	}
	if dt.calls.Load() != calls {
		t.Error("an unreadable credential must not be sent anywhere")
	}
	if !strings.Contains(e.logs.String(), "cannot be decrypted") {
		t.Error("an operator gets no log signal of the key mismatch")
	}
	if strings.Contains(e.logs.String(), dynatraceToken) {
		t.Error("the token is in the logs")
	}
}

func TestServerRefusesToStartWithoutAUsableEncryptionKey(t *testing.T) {
	e := newEnv(t)
	for name, key := range map[string][]byte{"missing": nil, "short": []byte("too-short")} {
		cfg := e.cfg
		cfg.EncryptionKey = key
		if srv, err := server.New(t.Context(), cfg); err == nil {
			srv.Close()
			t.Errorf("%s key: the server started", name)
		}
	}
}

func TestInvestigationsResolveCredentialsOnlyForAssignedUsersAndActiveIntegrations(t *testing.T) {
	e, dt, admin, app, in := integrationSetup(t)
	bot := e.newOpenBot()
	aliceTk, bobTk := bot.login(alice).Access, bot.login(bob).Access
	adminID, aliceID, bobID := e.whoami(admin).UserID, e.whoami(aliceTk).UserID, e.whoami(bobTk).UserID
	e.assign(admin, app.ApplicationID, aliceID)
	env := app.Environments[0].EnvironmentID
	catalogSvc := e.pick().Catalog()
	resolve := func(userID string) (catalog.Resolved, error) {
		return catalogSvc.ResolveCredentials(t.Context(), userID, app.ApplicationID, env, catalog.PlatformDynatrace)
	}

	if _, err := resolve(aliceID); !errors.Is(err, catalog.ErrIntegrationUnavailable) {
		t.Fatalf("an unverified integration must not be used: %v", err)
	}
	e.mustTestIntegration(admin, in.IntegrationID)

	got, err := resolve(aliceID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IntegrationID != in.IntegrationID || got.Credentials.Token != dynatraceToken || got.Credentials.URL != dt.ts.URL {
		t.Errorf("resolved = %+v", got)
	}
	if _, err := resolve(adminID); err != nil {
		t.Errorf("an ADMIN reaches every application: %v", err)
	}
	if _, err := resolve(bobID); !errors.Is(err, appidentity.ErrNotFound) {
		t.Errorf("an unassigned user: err = %v, want not found", err)
	}

	e.mustCallTool(admin, "unassign_application", map[string]any{"application_id": app.ApplicationID, "user_id": aliceID})
	if _, err := resolve(aliceID); !errors.Is(err, appidentity.ErrNotFound) {
		t.Errorf("after unassignment: err = %v, want not found", err)
	}
	e.assign(admin, app.ApplicationID, aliceID)
	e.mustCallTool(admin, "set_user_active", map[string]any{"user_id": aliceID, "active": false})
	if _, err := resolve(aliceID); !errors.Is(err, appidentity.ErrInactive) {
		t.Errorf("a deactivated user: err = %v, want inactive", err)
	}

	dt.status.Store(http.StatusUnauthorized)
	e.mustTestIntegration(admin, in.IntegrationID)
	if _, err := resolve(adminID); !errors.Is(err, catalog.ErrIntegrationUnavailable) {
		t.Errorf("a misconfigured integration must not be used: %v", err)
	}
	if _, err := catalogSvc.ResolveCredentials(t.Context(), adminID, app.ApplicationID, env, catalog.PlatformGrafana); !errors.Is(err, appidentity.ErrNotFound) {
		t.Errorf("no integration for the platform: err = %v, want not found", err)
	}
}

func TestDeactivatedAdminsCannotManageTheCatalog(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub, bob.Sub))
	bot := e.newOpenBot()
	admin, bobTk := bot.login(root).Access, bot.login(bob).Access
	app := e.createApplication(admin, "Payments", "prod")
	bobID := e.whoami(bobTk).UserID
	e.mustCallTool(admin, "set_user_active", map[string]any{"user_id": bobID, "active": false})

	// The deactivated account is refused at the door and, if it ever got past
	// it, the service would refuse it too.
	if res, err := e.callTool(bobTk, "create_application", map[string]any{"name": "Sneaky"}); err == nil && !res.IsError {
		t.Fatal("a deactivated ADMIN created an application")
	}
	if _, err := e.pick().Catalog().CreateApplication(t.Context(), bobID, "Sneaky", nil); !errors.Is(err, appidentity.ErrInactive) {
		t.Errorf("service call by a deactivated ADMIN: err = %v, want inactive", err)
	}
	if apps := e.applications(admin, "list_applications"); len(apps) != 1 || apps[0].ApplicationID != app.ApplicationID {
		t.Errorf("apps = %+v", apps)
	}
}
