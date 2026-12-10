package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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

	dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "summarize"), records: []map[string]any{{"n": 19}}})
	got := e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || !strings.Contains(got.StatusMessage, "19 services") {
		t.Errorf("matching scope: %+v", got)
	}

	dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "summarize"), records: []map[string]any{{"n": 0}}})
	got = e.mustTestIntegration(admin, in.IntegrationID)
	if got.Status != "active" || !strings.Contains(strings.ToLower(got.StatusMessage), "matches no services") {
		t.Errorf("an empty scope is a warning, not a failed integration: %+v", got)
	}
}

type evidenceView struct {
	Platform string `json:"platform"`
	Signal   string `json:"signal"`
	Query    string `json:"query"`
	Window   struct {
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"window"`
	Sampled        bool   `json:"sampled"`
	Truncated      bool   `json:"truncated"`
	ScannedRecords int64  `json:"scanned_records"`
	CollectedAt    string `json:"collected_at"`
}

type signalView struct {
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Reason     string         `json:"reason"`
	Confidence string         `json:"confidence"`
	Data       map[string]any `json:"data"`
	Evidence   []evidenceView `json:"evidence"`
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
	dt.answer(dtAnswer{match: whenQuery("fetch dt.entity.service", "summarize"), records: []map[string]any{{"n": 2}}})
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

	for _, fragment := range []string{"dt.service.request.failure_count", "response_time", "fetch spans", "fetch logs"} {
		f.dt.answer(dtAnswer{match: whenQuery(fragment), status: 503})
	}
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

// latency scripts the response-time series: p95 values are in microseconds as
// Dynatrace reports them. The current window ends at the fixed test clock.
func (f *healthFixture) latency(current, baseline []map[string]any) {
	now := f.e.clock.Now().UTC().Format(time.RFC3339)
	f.dt.answer(dtAnswer{match: func(r dtRequest) bool {
		return strings.Contains(r.Query, "response_time") && r.End != now
	}, records: baseline})
	f.dt.answer(dtAnswer{match: func(r dtRequest) bool {
		return strings.Contains(r.Query, "response_time") && r.End == now
	}, records: current})
}

func latencyRow(id string, requests, p95Micros float64) map[string]any {
	return map[string]any{"dt.entity.service": id, "total": []any{requests}, "p95": []any{p95Micros}}
}

func TestAResponseTimeRegressionAgainstThePrecedingWindowDegradesHealth(t *testing.T) {
	tests := []struct {
		name              string
		current, baseline []map[string]any
		want              string
	}{
		{"unchanged", []map[string]any{latencyRow(svcCheckout, 9000, 100000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000)}, "healthy"},
		{"under twice the baseline", []map[string]any{latencyRow(svcCheckout, 9000, 190000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000)}, "healthy"},
		{"twice the baseline", []map[string]any{latencyRow(svcCheckout, 9000, 200000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000)}, "degraded"},
		{"one service regressed among steady ones", []map[string]any{latencyRow(svcCheckout, 9000, 100000), latencyRow(svcPayments, 9000, 900000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000), latencyRow(svcPayments, 9000, 100000)}, "degraded"},
		{"too few requests to judge", []map[string]any{latencyRow(svcCheckout, 10, 900000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000)}, "healthy"},
		{"no baseline traffic", []map[string]any{latencyRow(svcCheckout, 9000, 900000)}, nil, "healthy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := healthSetup(t)
			f.traffic(perService(svcCheckout, 9000, 0))
			f.latency(tt.current, tt.baseline)
			h := f.mustAsk()
			if h.Status != tt.want {
				t.Errorf("status = %q, want %q: %+v", h.Status, tt.want, h.signal(t, "latency"))
			}
			if tt.want == "degraded" && h.DrivenBy != "latency" {
				t.Errorf("driven_by = %q", h.DrivenBy)
			}
		})
	}
}

func TestLatencyIsReportedInMillisecondsWithItsBaseline(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.latency([]map[string]any{latencyRow(svcCheckout, 9000, 250000)}, []map[string]any{latencyRow(svcCheckout, 9000, 100000)})

	l := f.mustAsk().signal(t, "latency")
	if l.Data["p95_ms"] != 250.0 || l.Data["baseline_p95_ms"] != 100.0 {
		t.Errorf("latency data = %+v", l.Data)
	}
	if len(l.Evidence) != 2 || l.Evidence[0].Window == l.Evidence[1].Window {
		t.Errorf("both windows must be backed by evidence: %+v", l.Evidence)
	}
}

func failedSpans(counts ...float64) []map[string]any {
	var rows []map[string]any
	for i, c := range counts {
		rows = append(rows, map[string]any{"dt.entity.service": []string{svcCheckout, svcPayments}[i], "failed": c})
	}
	return rows
}

func TestFailedSpansAreCountedAndTheirExceptionsListed(t *testing.T) {
	tests := []struct {
		name   string
		failed []float64
		want   string
	}{
		{"none", nil, "healthy"},
		{"a few", []float64{3, 2}, "healthy"},
		{"a burst", []float64{8, 2}, "degraded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := healthSetup(t)
			f.traffic(perService(svcCheckout, 9000, 0))
			f.dt.answer(dtAnswer{match: whenQuery("fetch spans", "request.is_failed", "dt.entity.service"), records: failedSpans(tt.failed...)})
			f.dt.answer(dtAnswer{match: whenQuery("fetch spans", "exception.type"), records: []map[string]any{
				{"type": "java.net.SocketTimeoutException", "n": 7}, {"type": "java.lang.NullPointerException", "n": 3},
			}})

			h := f.mustAsk()
			s := h.signal(t, "failed_spans")
			if h.Status != tt.want {
				t.Errorf("status = %q, want %q: %+v", h.Status, tt.want, s)
			}
			raw, _ := json.Marshal(s.Data)
			if len(tt.failed) > 0 && !strings.Contains(string(raw), "SocketTimeoutException") {
				t.Errorf("the top exceptions are missing: %s", raw)
			}
		})
	}
}

const (
	podCheckout = "CLOUD_APPLICATION_INSTANCE-00000000000000C1"
	podOther    = "CLOUD_APPLICATION_INSTANCE-00000000000000C9"
)

func (f *healthFixture) podsAndLogs(counts []map[string]any, messages ...string) {
	f.dt.answer(dtAnswer{match: whenQuery("fetch spans", "cloud_application_instance"), records: []map[string]any{
		{"dt.entity.cloud_application_instance": podCheckout},
	}})
	f.dt.answer(dtAnswer{match: whenQuery("fetch logs", "summarize"), records: counts})
	var rows []map[string]any
	for _, m := range messages {
		rows = append(rows, map[string]any{"content": m})
	}
	f.dt.answer(dtAnswer{match: whenQuery("fetch logs", "fields"), records: rows})
}

func TestErrorLogsOfTheScopesWorkloadsAreCountedAndGrouped(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.podsAndLogs([]map[string]any{{"loglevel": "ERROR", "n": 12}, {"loglevel": "FATAL", "n": 1}},
		"Timeout calling payments after 3000 ms", "Timeout calling payments after 5000 ms", "Timeout calling payments after 4100 ms",
		"Cannot connect to mongo at 10.1.2.3")

	h := f.mustAsk()
	logs := h.signal(t, "error_logs")
	if logs.Status != "degraded" || h.Status != "degraded" || h.DrivenBy != "error_logs" {
		t.Fatalf("status = %q, logs = %+v", h.Status, logs)
	}
	raw, _ := json.Marshal(logs.Data)
	body := string(raw)
	if !strings.Contains(body, `"errors":13`) || !strings.Contains(body, "Timeout calling payments") {
		t.Errorf("logs data = %s", body)
	}
	if strings.Count(body, "Timeout calling payments") != 1 {
		t.Errorf("messages that differ only by numbers must be grouped: %s", body)
	}
	for _, q := range f.dt.queries() {
		if strings.Contains(q, "fetch logs") && (!strings.Contains(q, podCheckout) || strings.Contains(q, podOther)) {
			t.Errorf("logs must be read only for the instances of the scope: %s", q)
		}
	}
}

func TestFewErrorLogsAreReportedButDoNotDegradeHealth(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.podsAndLogs([]map[string]any{{"loglevel": "ERROR", "n": 4}}, "something failed")

	h := f.mustAsk()
	if logs := h.signal(t, "error_logs"); h.Status != "healthy" || logs.Status != "healthy" {
		t.Errorf("status = %q, logs = %+v", h.Status, logs)
	}
}

func TestLogsAreNotCorrelatedWhenNoWorkloadCanBeTiedToTheScope(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.dt.answer(dtAnswer{match: whenQuery("fetch spans", "cloud_application_instance"), records: nil})

	h := f.mustAsk()
	logs := h.signal(t, "error_logs")
	if logs.Status != "not_correlated" || h.Status != "healthy" {
		t.Errorf("status = %q, logs = %+v", h.Status, logs)
	}
	for _, q := range f.dt.queries() {
		if strings.Contains(q, "fetch logs") {
			t.Errorf("logs must not be read without a link to the scope: %s", q)
		}
	}
}

func TestLogMessagesAreTruncatedAndSecretsMasked(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.podsAndLogs([]map[string]any{{"loglevel": "ERROR", "n": 3}},
		"login failed for maria@example.com with password=hunter2 and Authorization: Bearer abc.def.ghi",
		"call used token "+dynatraceToken,
		strings.Repeat("x", 600))

	raw, _ := json.Marshal(f.mustAsk().signal(t, "error_logs").Data)
	body := string(raw)
	for _, leaked := range []string{"maria@example.com", "hunter2", "abc.def.ghi", dynatraceToken, strings.Repeat("x", 300)} {
		if strings.Contains(body, leaked) {
			t.Errorf("%q survived in %s", leaked[:min(len(leaked), 20)], body)
		}
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Errorf("nothing was masked: %s", body)
	}
}

func TestAnUnavailableLogsSignalDoesNotFailTheCheck(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.dt.answer(dtAnswer{match: whenQuery("fetch spans", "cloud_application_instance"), status: 503})

	h := f.mustAsk()
	if logs := h.signal(t, "error_logs"); logs.Status != "unavailable" || h.Status != "healthy" {
		t.Errorf("status = %q, logs = %+v", h.Status, logs)
	}
}

func TestSampledOrTruncatedSignalsHaveReducedConfidence(t *testing.T) {
	f := healthSetup(t)
	f.dt.answer(dtAnswer{
		match:   whenQuery("dt.service.request.failure_count"),
		records: []map[string]any{perService(svcCheckout, 9000, 0)},
		grail:   map[string]any{"sampled": true},
	})
	h := f.mustAsk()
	if got := h.signal(t, "failure_rate").Confidence; got != "reduced" {
		t.Errorf("sampled signal confidence = %q, want reduced", got)
	}
	if got := h.signal(t, "problems").Confidence; got != "high" {
		t.Errorf("complete signal confidence = %q, want high", got)
	}
}

func TestHealthIsNeverHealthyWithoutTheProblemsSignal(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	f.dt.answer(dtAnswer{match: whenQuery("dt.davis.problems"), status: 503})

	h := f.mustAsk()
	if h.Status != "unknown" || h.DrivenBy != "problems" {
		t.Errorf("with Davis problems unreadable: status = %q driven_by = %q, want unknown/problems", h.Status, h.DrivenBy)
	}
}

func TestServicesWithTooLittleTrafficNeitherCrowdOutNorEscalate(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0), perService(svcPayments, 3, 3))

	h := f.mustAsk()
	if h.Status != "healthy" {
		t.Errorf("3 failed requests out of 3 must not decide anything: %q (%+v)", h.Status, h.signal(t, "failure_rate"))
	}
	if raw, _ := json.Marshal(h.signal(t, "failure_rate").Data); strings.Contains(string(raw), "payments-api") {
		t.Errorf("a service with too few requests is listed as a worst offender: %s", raw)
	}
}

func TestTextFromTheTenantIsCleanedAndTheZoneStaysWithAdmins(t *testing.T) {
	f := healthSetup(t)
	f.traffic(perService(svcCheckout, 9000, 0))
	p := problem("P-1", "SLOWDOWN", svcCheckout)
	p["event.name"] = "Slow for maria@example.com using password=hunter2"
	f.dt.answer(dtAnswer{match: whenQuery("dt.davis.problems"), records: []map[string]any{p}})

	h := f.mustAsk()
	raw, _ := json.Marshal(h)
	for _, leaked := range []string{"maria@example.com", "hunter2"} {
		if strings.Contains(string(raw), leaked) {
			t.Errorf("%q reached the user: %s", leaked, raw)
		}
	}
	if _, ok := h.signal(t, "scope").Data["management_zone"]; ok {
		t.Error("the management zone is an ADMIN detail and has its own field no longer")
	}
}
