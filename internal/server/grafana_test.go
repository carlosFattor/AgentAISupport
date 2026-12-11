package server_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	appidentity "github.com/carlosFattor/AgentAISupport/internal/identity"
)

const grafanaToken = "glsa_SERVERTEST_SECRETSECRETSECRETSECRET_0a1b2c3d"

// fakeGrafana answers the data source listing the way Grafana would: status is
// what every call returns, and sources is what the token can see.
type fakeGrafana struct {
	ts      *httptest.Server
	status  atomic.Int32 // HTTP status; 200 by default
	calls   atomic.Int32
	nonGet  atomic.Int32
	auth    atomic.Value // Authorization header of the last call
	sources atomic.Value // []map[string]any
}

func newFakeGrafana(t *testing.T) *fakeGrafana {
	t.Helper()
	f := &fakeGrafana{}
	f.status.Store(http.StatusOK)
	f.sources.Store([]map[string]any{
		{"uid": "prometheus", "name": "Prometheus", "type": "prometheus", "isDefault": true},
		{"uid": "loki", "name": "Loki", "type": "loki", "isDefault": false},
	})
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		f.auth.Store(r.Header.Get("Authorization"))
		if r.Method != http.MethodGet {
			f.nonGet.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		if st := int(f.status.Load()); st != http.StatusOK {
			w.WriteHeader(st)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": http.StatusText(st)})
			return
		}
		if r.URL.Path != "/api/datasources" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(f.sources.Load())
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func (e *env) setGrafanaIntegration(admin, applicationID, environmentID, url, token string) integrationView {
	e.t.Helper()
	var out integrationView
	structured(e.t, e.mustCallTool(admin, "set_integration", map[string]any{
		"application_id": applicationID, "environment_id": environmentID,
		"platform": "grafana", "url": url, "token": token,
	}), &out)
	return out
}

func grafanaSetup(t *testing.T) (*env, *fakeGrafana, string, applicationView, integrationView) {
	t.Helper()
	gf := newFakeGrafana(t)
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	in := e.setGrafanaIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, gf.ts.URL, grafanaToken)
	return e, gf, admin, app, in
}

func TestAdminSetsAGrafanaIntegrationAndTheTokenIsWriteOnly(t *testing.T) {
	gf := newFakeGrafana(t)
	e := newEnv(t, withAdmins(root.Sub))
	bot := e.newOpenBot()
	admin, aliceTk := bot.login(root).Access, bot.login(alice).Access
	app := e.createApplication(admin, "Payments", "prod")
	e.assign(admin, app.ApplicationID, e.whoami(aliceTk).UserID)

	got := e.setGrafanaIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, gf.ts.URL, grafanaToken)
	if got.IntegrationID == "" || got.Platform != "grafana" || got.Status != "unverified" || got.URL != gf.ts.URL {
		t.Fatalf("integration = %+v", got)
	}
	if gf.calls.Load() != 0 {
		t.Error("setting an integration must not contact Grafana")
	}

	adminView := rawJSON(t, e.mustCallTool(admin, "list_applications", nil))
	if !strings.Contains(adminView, got.IntegrationID) || !strings.Contains(adminView, gf.ts.URL) || !strings.Contains(adminView, "grafana") {
		t.Errorf("an ADMIN should see the integration, its URL and status: %s", adminView)
	}
	userView := rawJSON(t, e.mustCallTool(aliceTk, "list_my_applications", nil))
	if !strings.Contains(userView, "grafana") || !strings.Contains(userView, "unverified") {
		t.Errorf("a USER should see platform and status: %s", userView)
	}
	if strings.Contains(userView, gf.ts.URL) || strings.Contains(userView, got.IntegrationID) {
		t.Errorf("a USER must never see the URL of an integration: %s", userView)
	}

	e.mustTestIntegration(admin, got.IntegrationID)
	for name, out := range map[string]string{
		"list_applications":    rawJSON(t, e.mustCallTool(admin, "list_applications", nil)),
		"list_my_applications": rawJSON(t, e.mustCallTool(aliceTk, "list_my_applications", nil)),
		"audit":                rawJSON(t, e.mustCallTool(admin, "list_audit_logs", nil)),
		"server logs":          e.logs.String(),
	} {
		if strings.Contains(out, grafanaToken) {
			t.Errorf("the token leaked through %s", name)
		}
	}
	if created := e.auditEntries(admin, "create_integration"); len(created.Entries) != 1 || created.Entries[0].Details["platform"] != "grafana" {
		t.Errorf("create_integration entries = %+v", created.Entries)
	}
}

func TestAnEnvironmentHoldsOneIntegrationPerPlatform(t *testing.T) {
	dt, gf := newFakeDynatrace(t), newFakeGrafana(t)
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	prod := app.Environments[0].EnvironmentID

	d := e.setIntegration(admin, app.ApplicationID, prod, dt.ts.URL, dynatraceToken)
	g := e.setGrafanaIntegration(admin, app.ApplicationID, prod, gf.ts.URL, grafanaToken)
	again := e.setGrafanaIntegration(admin, app.ApplicationID, prod, gf.ts.URL+"/", grafanaToken+"-rotated")
	if d.IntegrationID == g.IntegrationID || again.IntegrationID != g.IntegrationID {
		t.Errorf("one integration per environment and platform: dynatrace=%s grafana=%s replaced=%s", d.IntegrationID, g.IntegrationID, again.IntegrationID)
	}
	if again.Status != "unverified" {
		t.Errorf("replaced credentials must be unverified: %+v", again)
	}
	if got := e.auditEntries(admin, "replace_integration"); len(got.Entries) != 1 || got.Entries[0].ResourceID != g.IntegrationID {
		t.Errorf("replace_integration entries = %+v", got.Entries)
	}

	if view := rawJSON(t, e.mustCallTool(admin, "list_applications", nil)); !strings.Contains(view, `"platform":"dynatrace"`) || !strings.Contains(view, `"platform":"grafana"`) {
		t.Errorf("both integrations should be listed: %s", view)
	}
}

func TestSetGrafanaIntegrationValidatesItsInput(t *testing.T) {
	e := newEnv(t, withAdmins(root.Sub))
	admin := newOpenBotTokens(e, root)
	app := e.createApplication(admin, "Payments", "prod")
	prod := app.Environments[0].EnvironmentID

	for name, tt := range map[string]struct{ url, token string }{
		"plain http outside localhost": {"http://grafana.example.com", grafanaToken},
		"empty url":                    {"", grafanaToken},
		"no scheme":                    {"grafana.example.com", grafanaToken},
		"credentials in the url":       {"https://admin:admin@grafana.example.com", grafanaToken},
		"query string":                 {"https://grafana.example.com?x=1", grafanaToken},
		"empty token":                  {"https://grafana.example.com", " "},
	} {
		res, err := e.callTool(admin, "set_integration", map[string]any{
			"application_id": app.ApplicationID, "environment_id": prod, "platform": "grafana", "url": tt.url, "token": tt.token,
		})
		if code := failureCode(t, res, err); code != "invalid_argument" {
			t.Errorf("%s: code = %q, want invalid_argument", name, code)
		}
	}
	if view := rawJSON(t, e.mustCallTool(admin, "list_applications", nil)); strings.Contains(view, "grafana.example.com") {
		t.Errorf("a refused integration must not be stored: %s", view)
	}
	e.setGrafanaIntegration(admin, app.ApplicationID, prod, "http://localhost:3000", grafanaToken)
	e.setGrafanaIntegration(admin, app.ApplicationID, prod, "https://example.com/grafana", grafanaToken)
}

func TestTestingAGrafanaIntegrationUsesTheStoredTokenAndNamesTheDataSources(t *testing.T) {
	e, gf, admin, _, in := grafanaSetup(t)

	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || got.LastVerifiedAt == "" {
		t.Errorf("integration = %+v", got)
	}
	if !strings.Contains(got.StatusMessage, "Prometheus") || !strings.Contains(got.StatusMessage, "Loki") {
		t.Errorf("the ADMIN should learn which data sources were found: %q", got.StatusMessage)
	}
	if auth := gf.auth.Load(); auth != "Bearer "+grafanaToken {
		t.Errorf("Grafana was called with %v, want the stored token", auth)
	}
	if gf.nonGet.Load() != 0 {
		t.Error("only reads may reach Grafana")
	}
	entries := e.auditEntries(admin, "test_integration")
	if len(entries.Entries) != 1 || entries.Entries[0].Details["status"] != "active" {
		t.Errorf("audit entries = %+v", entries.Entries)
	}
}

func TestAGrafanaWithNothingReadableIsActiveWithAWarning(t *testing.T) {
	e, gf, admin, _, in := grafanaSetup(t)
	gf.sources.Store([]map[string]any{{"uid": "tempo", "name": "Tempo", "type": "tempo", "isDefault": true}})

	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || !strings.Contains(got.StatusMessage, "warning") {
		t.Errorf("integration = %+v", got)
	}
}

func TestGrafanaIntegrationStatusFollowsTheOutcomeOfTheTest(t *testing.T) {
	e, gf, admin, _, in := grafanaSetup(t)

	for _, tt := range []struct {
		upstream int
		want     string
	}{
		{http.StatusUnauthorized, "misconfigured"},
		{http.StatusForbidden, "misconfigured"},
		{http.StatusNotFound, "misconfigured"},
		{http.StatusServiceUnavailable, "unreachable"},
		{http.StatusOK, "active"},
	} {
		gf.status.Store(int32(tt.upstream))
		got := e.mustTestIntegration(admin, in.IntegrationID)
		if got.Status != tt.want {
			t.Errorf("Grafana answering %d: status = %q, want %q", tt.upstream, got.Status, tt.want)
		}
		if tt.want != "active" && got.StatusMessage == "" {
			t.Errorf("Grafana answering %d: the ADMIN gets no explanation", tt.upstream)
		}
	}
}

func TestAFailedGrafanaTestLeavesTheCredentialsUsable(t *testing.T) {
	e, gf, admin, _, in := grafanaSetup(t)

	gf.status.Store(http.StatusBadGateway)
	if got := e.mustTestIntegration(admin, in.IntegrationID); got.Status != "unreachable" {
		t.Fatalf("status = %q", got.Status)
	}
	gf.status.Store(http.StatusOK)
	if got := e.mustTestIntegration(admin, in.IntegrationID); got.Status != "active" {
		t.Errorf("after the outage the same credentials should work again: %+v", got)
	}
	if auth := gf.auth.Load(); auth != "Bearer "+grafanaToken {
		t.Errorf("the token changed: %v", auth)
	}
}

func TestOnlyAdminsCanTestOrScopeAGrafanaIntegration(t *testing.T) {
	e, gf, admin, _, in := grafanaSetup(t)
	aliceTk := newOpenBotTokens(e, alice)

	res, err := e.testIntegration(aliceTk, in.IntegrationID)
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("as USER: code = %q, want forbidden", code)
	}
	if gf.calls.Load() != 0 {
		t.Error("a refused test must not reach Grafana")
	}

	for _, zone := range []string{"Checkout", ""} {
		res, err = e.callTool(admin, "set_integration_scope", map[string]any{"integration_id": in.IntegrationID, "management_zone": zone})
		if code := failureCode(t, res, err); code != "invalid_argument" {
			t.Errorf("scoping a Grafana integration to %q: code = %q, want invalid_argument", zone, code)
		}
	}
}

func TestInvestigationsResolveGrafanaCredentialsOnlyForAssignedUsersAndActiveIntegrations(t *testing.T) {
	e, gf, admin, app, in := grafanaSetup(t)
	bot := e.newOpenBot()
	aliceTk, bobTk := bot.login(alice).Access, bot.login(bob).Access
	adminID, aliceID, bobID := e.whoami(admin).UserID, e.whoami(aliceTk).UserID, e.whoami(bobTk).UserID
	e.assign(admin, app.ApplicationID, aliceID)
	env := app.Environments[0].EnvironmentID
	svc := e.pick().Catalog()
	resolve := func(userID string) (catalog.Resolved, error) {
		return svc.ResolveCredentials(t.Context(), userID, app.ApplicationID, env, catalog.PlatformGrafana)
	}

	if _, err := resolve(aliceID); !errors.Is(err, catalog.ErrIntegrationUnavailable) {
		t.Fatalf("an unverified integration must not be used: %v", err)
	}
	e.mustTestIntegration(admin, in.IntegrationID)

	got, err := resolve(aliceID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IntegrationID != in.IntegrationID || got.Platform != catalog.PlatformGrafana || got.Credentials.Token != grafanaToken || got.Credentials.URL != gf.ts.URL || got.ManagementZone != "" {
		t.Errorf("resolved = %+v", got)
	}
	if _, err := resolve(adminID); err != nil {
		t.Errorf("an ADMIN reaches every application: %v", err)
	}
	if _, err := resolve(bobID); !errors.Is(err, appidentity.ErrNotFound) {
		t.Errorf("an unassigned user: err = %v, want not found", err)
	}
	if _, err := svc.ResolveCredentials(t.Context(), adminID, app.ApplicationID, env, catalog.PlatformDynatrace); !errors.Is(err, appidentity.ErrNotFound) {
		t.Errorf("no Dynatrace integration was set: err = %v, want not found", err)
	}

	gf.status.Store(http.StatusUnauthorized)
	e.mustTestIntegration(admin, in.IntegrationID)
	if _, err := resolve(adminID); !errors.Is(err, catalog.ErrIntegrationUnavailable) {
		t.Errorf("a misconfigured integration must not be used: %v", err)
	}
}

func TestRemovedGrafanaIntegrationsCanBeSetAgain(t *testing.T) {
	e, gf, admin, app, in := grafanaSetup(t)
	e.mustCallTool(admin, "remove_integration", map[string]any{"integration_id": in.IntegrationID})
	res, err := e.testIntegration(admin, in.IntegrationID)
	if code := failureCode(t, res, err); code != "not_found" {
		t.Errorf("a removed integration: code = %q, want not_found", code)
	}
	again := e.setGrafanaIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, gf.ts.URL, grafanaToken)
	if again.IntegrationID == in.IntegrationID || again.Status != "unverified" {
		t.Errorf("a new integration was expected: %+v", again)
	}
}
