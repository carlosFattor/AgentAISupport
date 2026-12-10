package server_test

import (
	"encoding/json"
	"strings"
	"testing"
)

const zoneName = "126-Checkout Prd"

func (e *env) setScope(token, integrationID, zone string) integrationView {
	e.t.Helper()
	var out integrationView
	structured(e.t, e.mustCallTool(token, "set_integration_scope", map[string]any{
		"integration_id": integrationID, "management_zone": zone,
	}), &out)
	return out
}

func TestAdminScopesAnIntegrationWithoutTouchingItsCredentialsOrStatus(t *testing.T) {
	e, dt, admin, app, in := integrationSetup(t)
	e.mustTestIntegration(admin, in.IntegrationID)

	got := e.setScope(admin, in.IntegrationID, zoneName)
	if got.ManagementZone != zoneName || got.Status != "active" || got.IntegrationID != in.IntegrationID {
		t.Fatalf("scoped integration = %+v", got)
	}

	// Replacing the token resets the status but keeps the scope.
	replaced := e.setIntegration(admin, app.ApplicationID, app.Environments[0].EnvironmentID, dt.ts.URL, dynatraceToken+"-rotated")
	if replaced.Status != "unverified" || replaced.ManagementZone != zoneName {
		t.Errorf("after replacing credentials = %+v", replaced)
	}

	if view := rawJSON(t, e.mustCallTool(admin, "list_applications", nil)); !strings.Contains(view, zoneName) {
		t.Errorf("an ADMIN should see the scope: %s", view)
	}
	bot := e.newOpenBot()
	aliceTk := bot.login(alice).Access
	e.assign(admin, app.ApplicationID, e.whoami(aliceTk).UserID)
	if view := rawJSON(t, e.mustCallTool(aliceTk, "list_my_applications", nil)); strings.Contains(view, zoneName) {
		t.Errorf("a USER must not see the scope: %s", view)
	}

	if got := e.setScope(admin, in.IntegrationID, ""); got.ManagementZone != "" {
		t.Errorf("clearing the scope: %+v", got)
	}
}

func TestScopeChangesAreAuditedAndAdminOnlyAndValidated(t *testing.T) {
	e, _, admin, _, in := integrationSetup(t)
	e.setScope(admin, in.IntegrationID, zoneName)

	entries := e.auditEntries(admin, "set_integration_scope")
	if len(entries.Entries) != 1 || entries.Entries[0].ResourceID != in.IntegrationID ||
		entries.Entries[0].Details["management_zone"] != zoneName {
		t.Errorf("audit entries = %+v", entries.Entries)
	}

	user := newOpenBotTokens(e, alice)
	res, err := e.callTool(user, "set_integration_scope", map[string]any{"integration_id": in.IntegrationID, "management_zone": "x"})
	if code := failureCode(t, res, err); code != "forbidden" {
		t.Errorf("as USER: code = %q, want forbidden", code)
	}
	for name, args := range map[string]map[string]any{
		"too long":            {"integration_id": in.IntegrationID, "management_zone": strings.Repeat("z", 201)},
		"control characters":  {"integration_id": in.IntegrationID, "management_zone": "zone\nname"},
		"unknown integration": {"integration_id": "00000000-0000-0000-0000-000000000000", "management_zone": "x"},
	} {
		res, err := e.callTool(admin, "set_integration_scope", args)
		want := "invalid_argument"
		if name == "unknown integration" {
			want = "not_found"
		}
		if code := failureCode(t, res, err); code != want {
			t.Errorf("%s: code = %q, want %q", name, code, want)
		}
	}
}

func TestTestingAScopedIntegrationReportsHowManyServicesTheScopeMatches(t *testing.T) {
	e, dt, admin, _, in := integrationSetup(t)
	e.setScope(admin, in.IntegrationID, zoneName)

	dt.answer(dtAnswer{match: whenQuery("dt.entity.service", "summarize"), records: []map[string]any{{"n": 19}}})
	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || !strings.Contains(got.StatusMessage, "19 services") {
		t.Errorf("matching scope: %+v", got)
	}

	dt.answer(dtAnswer{match: whenQuery("dt.entity.service", "summarize"), records: []map[string]any{{"n": 0}}})
	got = e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || !strings.Contains(strings.ToLower(got.StatusMessage), "matches no services") {
		t.Errorf("an empty scope is a warning, not a failed integration: %+v", got)
	}
}

type evidenceView struct {
	Platform       string `json:"platform"`
	Signal         string `json:"signal"`
	Query          string `json:"query"`
	Sampled        bool   `json:"sampled"`
	Truncated      bool   `json:"truncated"`
	ScannedRecords int64  `json:"scanned_records"`
	CollectedAt    string `json:"collected_at"`
}

type signalView struct {
	Name     string         `json:"name"`
	Status   string         `json:"status"`
	Reason   string         `json:"reason"`
	Data     map[string]any `json:"data"`
	Evidence []evidenceView `json:"evidence"`
}

type healthView struct {
	Status        string       `json:"status"`
	DrivenBy      string       `json:"driven_by"`
	ApplicationID string       `json:"application_id"`
	EnvironmentID string       `json:"environment_id"`
	IntegrationID string       `json:"integration_id"`
	Signals       []signalView `json:"signals"`
}

func (h healthView) signal(t *testing.T, name string) signalView {
	t.Helper()
	for _, s := range h.Signals {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no %q signal in %+v", name, h.Signals)
	return signalView{}
}

const (
	svcCheckout = "SERVICE-00000000000000A1"
	svcPayments = "SERVICE-00000000000000A2"
	pgCheckout  = "PROCESS_GROUP-00000000000000B1"
	pgPayments  = "PROCESS_GROUP-00000000000000B2"
)

// healthSetup builds an application with one scoped, active Dynatrace
// integration over a fake tenant that knows two services, plus an assigned
// USER. Every signal answers empty until a test scripts it.
type healthFixture struct {
	e        *env
	dt       *fakeDynatrace
	admin    string
	user     string
	app      applicationView
	envID    string
	integ    integrationView
	userID   string
	outsider string
}

func healthSetup(t *testing.T) *healthFixture {
	t.Helper()
	e, dt, admin, app, in := integrationSetup(t)
	e.setScope(admin, in.IntegrationID, zoneName)
	dt.answer(dtAnswer{match: whenQuery("dt.entity.service", "summarize"), records: []map[string]any{{"n": 2}}})
	e.mustTestIntegration(admin, in.IntegrationID)
	dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "fields"), records: []map[string]any{
		{"id": svcCheckout, "entity.name": "checkout-api", "pg": pgCheckout},
		{"id": svcPayments, "entity.name": "payments-api", "pg": pgPayments},
	}})
	bot := e.newOpenBot()
	user, outsider := bot.login(alice).Access, bot.login(bob).Access
	userID := e.whoami(user).UserID
	e.assign(admin, app.ApplicationID, userID)
	return &healthFixture{e: e, dt: dt, admin: admin, user: user, outsider: outsider, app: app,
		envID: app.Environments[0].EnvironmentID, integ: in, userID: userID}
}

func (f *healthFixture) ask(token string, extra map[string]any) (healthView, error) {
	f.e.t.Helper()
	args := map[string]any{"application_id": f.app.ApplicationID}
	for k, v := range extra {
		args[k] = v
	}
	res, err := f.e.callTool(token, "get_application_health", args)
	if err != nil || res.IsError {
		f.e.t.Fatalf("get_application_health failed: err=%v result=%+v", err, res)
	}
	var out healthView
	structured(f.e.t, res, &out)
	return out, nil
}

func (f *healthFixture) mustAsk(extra ...map[string]any) healthView {
	f.e.t.Helper()
	var args map[string]any
	if len(extra) > 0 {
		args = extra[0]
	}
	h, _ := f.ask(f.user, args)
	return h
}

func (f *healthFixture) askFails(token string, args map[string]any) string {
	f.e.t.Helper()
	all := map[string]any{"application_id": f.app.ApplicationID}
	for k, v := range args {
		all[k] = v
	}
	res, err := f.e.callTool(token, "get_application_health", all)
	return failureCode(f.e.t, res, err)
}

// traffic scripts the request counts of the failure-rate signal.
func (f *healthFixture) traffic(rows ...map[string]any) {
	f.dt.answer(dtAnswer{match: whenQuery("dt.service.request.failure_count"), records: rows})
}

func perService(id string, total, failed float64) map[string]any {
	return map[string]any{"dt.entity.service": id, "total": []any{total}, "failed": []any{failed}}
}

func problem(id, category string, entities ...string) map[string]any {
	return map[string]any{
		"display_id": id, "event.category": category, "event.name": "Problem " + id,
		"event.start": "2026-12-10T19:55:00.000000000Z", "affected_entity_ids": entities,
		"affected_entity_names": []string{"something"},
	}
}

func TestHealthIsHealthyWhenSignalsAreReadAndNothingTriggersARule(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0), perService(svcPayments, 3000, 0))

	h := f.mustAsk()
	if h.Status != "healthy" || h.IntegrationID != f.integ.IntegrationID || h.EnvironmentID != f.envID {
		t.Fatalf("health = %+v", h)
	}
	rate := h.signal(t, "failure_rate")
	if rate.Status != "healthy" || len(rate.Evidence) == 0 || rate.Evidence[0].Platform != "dynatrace" ||
		rate.Evidence[0].Query == "" || rate.Evidence[0].CollectedAt == "" {
		t.Errorf("failure_rate = %+v", rate)
	}
	if p := h.signal(t, "problems"); p.Status != "healthy" {
		t.Errorf("problems = %+v", p)
	}
}

func TestOpenDavisProblemsDecideTheStatus(t *testing.T) {
	tests := []struct {
		name     string
		problems []map[string]any
		want     string
	}{
		{"error problem on a service", []map[string]any{problem("P-1", "ERROR", svcCheckout)}, "unhealthy"},
		{"availability problem on a service", []map[string]any{problem("P-1", "AVAILABILITY", svcPayments)}, "unhealthy"},
		{"error problem on a process group of the scope", []map[string]any{problem("P-1", "ERROR", pgCheckout)}, "unhealthy"},
		{"slowdown is a warning", []map[string]any{problem("P-1", "SLOWDOWN", svcCheckout)}, "degraded"},
		{"custom alert is a warning", []map[string]any{problem("P-1", "CUSTOM_ALERT", svcCheckout)}, "degraded"},
		{"problem elsewhere is ignored", []map[string]any{problem("P-1", "ERROR", "SERVICE-00000000000000FF")}, "healthy"},
		{"the worst problem wins", []map[string]any{problem("P-1", "SLOWDOWN", svcCheckout), problem("P-2", "ERROR", svcCheckout)}, "unhealthy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := healthSetup(t)
			f.traffic(perService(svcCheckout, 9000, 0))
			f.dt.answer(dtAnswer{match: whenQuery("dt.davis.problems"), records: tt.problems})

			h := f.mustAsk()
			if h.Status != tt.want {
				t.Errorf("status = %q, want %q (%+v)", h.Status, tt.want, h.signal(t, "problems"))
			}
			if tt.want != "healthy" && h.DrivenBy != "problems" {
				t.Errorf("driven_by = %q, want problems", h.DrivenBy)
			}
		})
	}
}

func TestProblemsInTheScopeAreListedAndOthersAreNot(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.dt.answer(dtAnswer{match: whenQuery("dt.davis.problems"), records: []map[string]any{
		problem("P-mine", "ERROR", svcCheckout), problem("P-other", "ERROR", "SERVICE-00000000000000FF"),
	}})

	p := f.mustAsk().signal(t, "problems")
	raw, _ := json.Marshal(p.Data)
	if !strings.Contains(string(raw), "P-mine") || strings.Contains(string(raw), "P-other") {
		t.Errorf("problems data = %s", raw)
	}
}

func TestFailureRateThresholdsNeedEnoughVolume(t *testing.T) {
	tests := []struct {
		name          string
		total, failed float64
		want          string
		rate          string
	}{
		{"no failures", 10000, 0, "healthy", "healthy"},
		{"just under 1%", 10000, 99, "healthy", "healthy"},
		{"1% is degraded", 10000, 100, "degraded", "degraded"},
		{"just under 5%", 10000, 499, "degraded", "degraded"},
		{"5% is unhealthy", 10000, 500, "unhealthy", "unhealthy"},
		{"all failing but a handful of requests", 10, 10, "unknown", "unknown"},
		{"no requests at all", 0, 0, "unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := healthSetup(t)
			f.traffic(perService(svcCheckout, tt.total, tt.failed))
			h := f.mustAsk()
			if h.Status != tt.want || h.signal(t, "failure_rate").Status != tt.rate {
				t.Errorf("status = %q, failure_rate = %+v; want %q / %q", h.Status, h.signal(t, "failure_rate"), tt.want, tt.rate)
			}
		})
	}
}

func TestFailureRateNamesTheWorstServices(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0), perService(svcPayments, 3000, 300))

	raw, _ := json.Marshal(f.mustAsk().signal(t, "failure_rate").Data)
	body := string(raw)
	if !strings.Contains(body, "payments-api") {
		t.Errorf("the failing service is not named: %s", body)
	}
	if h := f.mustAsk(); h.Status != "unhealthy" {
		t.Errorf("one service failing at 10%% hides behind a 2.4%% scope average: status = %q, want unhealthy: %+v", h.Status, h.Signals)
	}
}

func TestOnlyUsersWithAccessCanAskForHealth(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))

	if h, _ := f.ask(f.user, nil); h.Status != "healthy" {
		t.Errorf("assigned USER: %+v", h)
	}
	if h, _ := f.ask(f.admin, nil); h.Status != "healthy" {
		t.Errorf("ADMIN: %+v", h)
	}
	if code := f.askFails(f.outsider, nil); code != "not_found" {
		t.Errorf("unassigned USER: code = %q, want not_found", code)
	}
	calls := f.dt.calls.Load()
	f.askFails(f.outsider, nil)
	if f.dt.calls.Load() != calls {
		t.Error("a refused user must not cause any query to Dynatrace")
	}

	f.e.mustCallTool(f.admin, "set_user_active", map[string]any{"user_id": f.userID, "active": false})
	res, err := f.e.callTool(f.user, "get_application_health", map[string]any{"application_id": f.app.ApplicationID})
	if err == nil && !res.IsError {
		t.Error("a deactivated user got an answer")
	}
}

func TestTheEnvironmentIsOptionalOnlyWhenThereIsOne(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	if h := f.mustAsk(map[string]any{"environment_id": f.envID}); h.EnvironmentID != f.envID {
		t.Errorf("explicit environment: %+v", h)
	}

	var staging environmentView
	structured(t, f.e.mustCallTool(f.admin, "add_environment", map[string]any{"application_id": f.app.ApplicationID, "name": "staging"}), &staging)
	if code := f.askFails(f.user, nil); code != "invalid_argument" {
		t.Errorf("two environments, none named: code = %q, want invalid_argument", code)
	}
	if code := f.askFails(f.user, map[string]any{"environment_id": staging.EnvironmentID}); code != "not_found" {
		t.Errorf("environment without an integration: code = %q, want not_found", code)
	}
	if code := f.askFails(f.user, map[string]any{"environment_id": "00000000-0000-0000-0000-000000000000"}); code != "not_found" {
		t.Errorf("unknown environment: code = %q, want not_found", code)
	}
}

func TestTheWindowIsBounded(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	for _, minutes := range []int{5, 60, 1440} {
		if h := f.mustAsk(map[string]any{"window_minutes": minutes}); h.Status != "healthy" {
			t.Errorf("%d minutes: %+v", minutes, h)
		}
	}
	for _, minutes := range []int{-1, 4, 1441} {
		if code := f.askFails(f.user, map[string]any{"window_minutes": minutes}); code != "invalid_argument" {
			t.Errorf("%d minutes: code = %q, want invalid_argument", minutes, code)
		}
	}
}

func TestHealthNeedsAnActiveScopedIntegration(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))

	f.dt.status.Store(401)
	f.e.mustTestIntegration(f.admin, f.integ.IntegrationID)
	f.dt.status.Store(200)
	if code := f.askFails(f.user, nil); code != "integration_unavailable" {
		t.Errorf("misconfigured integration: code = %q, want integration_unavailable", code)
	}

	f.e.mustTestIntegration(f.admin, f.integ.IntegrationID)
	f.e.setScope(f.admin, f.integ.IntegrationID, "")
	if code := f.askFails(f.user, nil); code != "conflict" {
		t.Errorf("no scope: code = %q, want conflict", code)
	}
}

func TestHealthIsUnknownWhenTheScopeMatchesNoServices(t *testing.T) {
	f := healthSetup(t)
	f.dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "fields"), records: nil})

	h := f.mustAsk()
	if h.Status != "unknown" || !strings.Contains(h.signal(t, "scope").Reason, "no services") {
		t.Errorf("health = %+v", h)
	}
}

func TestAnUnreadableScopeIsReportedWithItsClassification(t *testing.T) {
	for _, tt := range []struct {
		upstream int
		code     string
	}{{401, "misconfigured"}, {503, "unreachable"}} {
		f := healthSetup(t)
		f.dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "fields"), status: tt.upstream})
		if code := f.askFails(f.user, nil); code != tt.code {
			t.Errorf("Dynatrace answering %d: code = %q, want %q", tt.upstream, code, tt.code)
		}
	}
}

func TestAFailingSignalDoesNotHideTheOthers(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 900))
	f.dt.answer(dtAnswer{match: whenQuery("dt.davis.problems"), status: 503})

	h := f.mustAsk()
	problems := h.signal(t, "problems")
	if problems.Status != "unavailable" || problems.Reason == "" {
		t.Errorf("problems = %+v", problems)
	}
	if h.Status != "unhealthy" || h.DrivenBy != "failure_rate" {
		t.Errorf("the readable signal must still decide: %+v", h)
	}

	f.dt.answer(dtAnswer{match: whenQuery("dt.service.request.failure_count"), status: 503})
	if code := f.askFails(f.user, nil); code != "unreachable" {
		t.Errorf("every signal failing: code = %q, want unreachable", code)
	}
}

func TestEvidenceCarriesSamplingAndTruncation(t *testing.T) {
	f := healthSetup(t)
	f.dt.answer(dtAnswer{
		match:   whenQuery("dt.service.request.failure_count"),
		records: []map[string]any{perService(svcCheckout, 9000, 0)},
		grail:   map[string]any{"sampled": true, "scannedRecords": 1234, "notifications": []map[string]any{{"severity": "WARNING", "notificationType": "SCAN_LIMIT_GBYTES", "message": "scan limit reached"}}},
	})

	ev := f.mustAsk().signal(t, "failure_rate").Evidence
	if len(ev) != 1 || !ev[0].Sampled || !ev[0].Truncated || ev[0].ScannedRecords != 1234 {
		t.Errorf("evidence = %+v", ev)
	}
}

func TestHealthNeverExposesTheToken(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	out := rawJSON(t, f.e.mustCallTool(f.user, "get_application_health", map[string]any{"application_id": f.app.ApplicationID}))
	if strings.Contains(out, dynatraceToken) || strings.Contains(f.e.logs.String(), dynatraceToken) {
		t.Error("the token leaked")
	}
	if auth := f.dt.auth.Load(); auth != "Bearer "+dynatraceToken {
		t.Errorf("Dynatrace saw %v", auth)
	}
	if strings.Contains(f.e.logs.String(), "SERVICE-00000000000000A1") {
		t.Error("tenant data reached the logs")
	}
}
