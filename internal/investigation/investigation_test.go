package investigation_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/investigation"
	"github.com/carlosFattor/AgentAISupport/internal/queue"
	"github.com/carlosFattor/AgentAISupport/internal/secrets"
	"github.com/carlosFattor/AgentAISupport/internal/store"
	"github.com/carlosFattor/AgentAISupport/internal/testkit"
)

func TestMain(m *testing.M) { os.Exit(testkit.Run(m)) }

const (
	dynatraceToken = "dt0s16.INVESTIGATION.TESTTOKENSECRETSECRETSECRETSECRETSECRETSECRETSECRET"
	grafanaToken   = "glsa_investigation_test_token_secret_value"
	serviceID      = "SERVICE-0000000000000001"
)

// fakeConnector is a platform at the Connector boundary: it answers each query
// with whatever the test scripted and remembers what it was asked.
type fakeConnector struct {
	platform string
	now      func() time.Time

	mu       sync.Mutex
	handler  func(ctx context.Context, req connector.Request) ([]map[string]any, error)
	quality  connector.DataQuality
	requests []connector.Request
	creds    []connector.Credentials
}

func (f *fakeConnector) set(h func(ctx context.Context, req connector.Request) ([]map[string]any, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = h
}

func (f *fakeConnector) Query(ctx context.Context, creds connector.Credentials, req connector.Request) (connector.Evidence, error) {
	f.mu.Lock()
	h := f.handler
	f.requests = append(f.requests, req)
	f.creds = append(f.creds, creds)
	f.mu.Unlock()
	rows, err := h(ctx, req)
	if err != nil {
		return connector.Evidence{}, err
	}
	return connector.Evidence{
		Source: connector.Source{Platform: f.platform, Signal: req.Signal},
		Query:  req.Query, Window: req.Window, Data: rows, CollectedAt: f.now(), Quality: f.quality,
	}, nil
}

func (f *fakeConnector) Verify(context.Context, connector.Credentials, string) error { return nil }
func (f *fakeConnector) Validate(connector.Credentials) error                        { return nil }

func (f *fakeConnector) queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.requests))
	for i, r := range f.requests {
		out[i] = r.Query
	}
	return out
}

func unreachable(context.Context, connector.Request) ([]map[string]any, error) {
	return nil, &connector.Error{Kind: connector.KindUnreachable, Message: "the platform did not answer"}
}

// failingDynatrace is a tenant whose services show a 20% failure rate.
func failingDynatrace(_ context.Context, req connector.Request) ([]map[string]any, error) {
	points := func(v float64) []any {
		out := make([]any, 24)
		for i := range out {
			out[i] = v
		}
		return out
	}
	q := req.Query
	switch {
	case strings.Contains(q, "fetch dt.entity.service"):
		return []map[string]any{{"id": serviceID, "entity.name": "checkout", "pg": []any{}}}, nil
	case strings.Contains(q, "dt.service.request.failure_count"):
		return []map[string]any{{"dt.entity.service": serviceID, "total": points(100), "failed": points(20)}}, nil
	case strings.Contains(q, "percentile"):
		return []map[string]any{{"dt.entity.service": serviceID, "total": points(100), "p95": points(1000)}}, nil
	}
	return nil, nil
}

// healthyDynatrace is a tenant with traffic and no failures.
func healthyDynatrace(ctx context.Context, req connector.Request) ([]map[string]any, error) {
	rows, err := failingDynatrace(ctx, req)
	if strings.Contains(req.Query, "dt.service.request.failure_count") {
		points := make([]any, 24)
		failed := make([]any, 24)
		for i := range points {
			points[i], failed[i] = 100.0, 0.0
		}
		return []map[string]any{{"dt.entity.service": serviceID, "total": points, "failed": failed}}, nil
	}
	return rows, err
}

// errorBurstGrafana is a Grafana whose error lines climb during the window.
func errorBurstGrafana(now func() time.Time) func(context.Context, connector.Request) ([]map[string]any, error) {
	return func(_ context.Context, req connector.Request) ([]map[string]any, error) {
		q := req.Query
		switch {
		case strings.Contains(q, "count_over_time"):
			values := []float64{0, 1, 1, 0, 2, 3, 4, 5, 10, 15, 20, 25}
			var rows []map[string]any
			for i, v := range values {
				rows = append(rows, map[string]any{
					"labels":    map[string]string{},
					"timestamp": now().Add(time.Duration(i) * time.Minute).UTC().Format(time.RFC3339),
					"value":     v,
				})
			}
			return rows, nil
		case req.Signal == "logs":
			var rows []map[string]any
			for i := range 3 {
				rows = append(rows, map[string]any{
					"labels":    map[string]string{"app": "checkout-api"},
					"timestamp": now().UTC().Format(time.RFC3339),
					"line":      fmt.Sprintf("payment failed order=%d timeout calling gateway token=hunter2secret mail=ops@example.com", i),
				})
			}
			return rows, nil
		case req.Signal == "metrics":
			return []map[string]any{{"labels": map[string]string{"instance": "a"}, "timestamp": now().UTC().Format(time.RFC3339), "value": 1.0}}, nil
		}
		return nil, nil
	}
}

func quietGrafana(context.Context, connector.Request) ([]map[string]any, error) { return nil, nil }

// scriptedAnalyst is the LLM boundary under the test's control.
type scriptedAnalyst struct {
	mu     sync.Mutex
	fn     func(call int, in investigation.AnalysisInput) (investigation.Analysis, error)
	inputs []investigation.AnalysisInput
}

func (a *scriptedAnalyst) Analyze(_ context.Context, in investigation.AnalysisInput) (investigation.Analysis, error) {
	a.mu.Lock()
	a.inputs = append(a.inputs, in)
	call := len(a.inputs)
	fn := a.fn
	a.mu.Unlock()
	return fn(call, in)
}

func (a *scriptedAnalyst) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.inputs)
}

// citesFirstFinding is a well-formed analysis of the first Finding.
func citesFirstFinding(_ int, in investigation.AnalysisInput) (investigation.Analysis, error) {
	return investigation.Analysis{
		Summary: "The checkout service is failing requests.",
		Hypotheses: []investigation.HypothesisDraft{{
			Ref: "H1", Description: "The payment gateway is timing out", Layer: investigation.LayerInfrastructure,
			Confidence: 100, FindingRefs: []string{in.Findings[0].Ref}, Reasoning: "failures follow the gateway timeouts",
		}},
		Recommendations: []investigation.RecommendationDraft{{
			HypothesisRef: "H1", Description: "Raise the gateway timeout and add a retry", Severity: investigation.SeverityCritical,
		}},
		Usage: investigation.TokenUsage{InputTokens: 4000, OutputTokens: 500},
	}, nil
}

type rig struct {
	t       *testing.T
	clock   *testkit.Clock
	store   *store.Store
	queue   *queue.Queue
	worker  *queue.Worker
	svc     *investigation.Service
	cat     *catalog.Service
	dt, gf  *fakeConnector
	analyst *scriptedAnalyst

	admin, user, other identity.User
	app                catalog.Application
}

type rigOptions struct {
	timeout     time.Duration
	tokenBudget int
}

func newRig(t *testing.T, opts ...func(*rigOptions)) *rig {
	t.Helper()
	var ro rigOptions
	for _, o := range opts {
		o(&ro)
	}
	ctx := context.Background()
	r := &rig{t: t, clock: testkit.NewClock()}
	st, err := store.Open(ctx, testkit.NewDatabase(t), 0)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(st.Close)
	r.store = st

	users := identity.NewService(st, nil, r.clock.Now)
	signIn := func(subject string, role identity.Role) identity.User {
		u, err := st.SignIn(ctx, identity.SignInInput{
			Provider: "google", Subject: subject, Email: subject + "@example.com", DisplayName: subject, ForceRole: role, At: r.clock.Now(),
		})
		if err != nil {
			t.Fatalf("signing in %s: %v", subject, err)
		}
		return u
	}
	r.admin, r.user, r.other = signIn("admin", identity.RoleAdmin), signIn("alice", identity.RoleUser), signIn("bob", identity.RoleUser)

	sealer, err := secrets.NewSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	r.dt = &fakeConnector{platform: "dynatrace", now: r.clock.Now}
	r.gf = &fakeConnector{platform: "grafana", now: r.clock.Now}
	r.dt.set(failingDynatrace)
	r.gf.set(errorBurstGrafana(r.clock.Now))
	connectors := map[catalog.Platform]connector.Connector{catalog.PlatformDynatrace: r.dt, catalog.PlatformGrafana: r.gf}
	r.cat = catalog.NewService(st, users, r.clock.Now, catalog.Options{Sealer: sealer, Connectors: connectors})

	r.app, err = r.cat.CreateApplication(ctx, r.admin.ID, "Checkout API", []string{"prod"})
	if err != nil {
		t.Fatalf("creating the application: %v", err)
	}
	for _, u := range []identity.User{r.user} {
		if err := r.cat.Assign(ctx, r.admin.ID, r.app.ID, u.ID); err != nil {
			t.Fatalf("assigning %s: %v", u.DisplayName, err)
		}
	}
	r.configureIntegration(catalog.PlatformDynatrace, "https://tenant.example.com", dynatraceToken, "checkout-zone")
	r.configureIntegration(catalog.PlatformGrafana, "https://grafana.example.com", grafanaToken, "")

	r.analyst = &scriptedAnalyst{fn: citesFirstFinding}
	r.queue = queue.New(st.Pool(), queue.Options{Now: r.clock.Now})
	r.svc = investigation.NewService(st, r.queue, users, r.cat, investigation.Options{
		Connectors: connectors, Analyst: r.analyst, Now: r.clock.Now, Timeout: ro.timeout, TokenBudget: ro.tokenBudget,
	})
	r.worker = queue.NewWorker(r.queue, queue.WorkerConfig{})
	r.worker.Register(investigation.JobKind, r.svc.Handle)
	return r
}

// configureIntegration sets an Integration for the application's only
// environment and tests it, so it is active.
func (r *rig) configureIntegration(p catalog.Platform, url, token, zone string) {
	r.t.Helper()
	ctx := context.Background()
	in, err := r.cat.SetIntegration(ctx, r.admin.ID, catalog.SetIntegrationInput{
		ApplicationID: r.app.ID, EnvironmentID: r.app.Environments[0].ID, Platform: string(p), URL: url, Token: token,
	})
	if err != nil {
		r.t.Fatalf("setting the %s integration: %v", p, err)
	}
	if zone != "" {
		if _, err := r.cat.SetIntegrationScope(ctx, r.admin.ID, in.ID, zone); err != nil {
			r.t.Fatalf("scoping the integration: %v", err)
		}
	}
	if tested, err := r.cat.TestIntegration(ctx, r.admin.ID, in.ID); err != nil || tested.Status != catalog.StatusActive {
		r.t.Fatalf("testing the %s integration: %+v, %v", p, tested, err)
	}
}

func (r *rig) window() connector.Window {
	now := r.clock.Now()
	return connector.Window{Start: now.Add(-time.Hour), End: now.Add(-10 * time.Minute)}
}

func (r *rig) start() investigation.Investigation {
	r.t.Helper()
	inv, err := r.svc.Start(context.Background(), r.user.ID, investigation.StartInput{
		ApplicationID: r.app.ID, Description: "checkout requests are failing", Window: r.window(),
	})
	if err != nil {
		r.t.Fatalf("starting an investigation: %v", err)
	}
	return inv
}

// runJob runs one worker cycle and reports whether it had a job to run.
func (r *rig) runJob() bool {
	r.t.Helper()
	did, err := r.worker.RunOnce(context.Background())
	if err != nil {
		r.t.Fatalf("running the worker: %v", err)
	}
	return did
}

func (r *rig) get(id string) investigation.View {
	r.t.Helper()
	v, err := r.svc.Get(context.Background(), r.user.ID, id)
	if err != nil {
		r.t.Fatalf("reading the investigation: %v", err)
	}
	return v
}

// finished starts an investigation, runs it and returns the outcome.
func (r *rig) finished() investigation.View {
	r.t.Helper()
	inv := r.start()
	r.runJob()
	return r.get(inv.ID)
}

func hasFlag(rep *investigation.Report, code string) bool {
	for _, f := range rep.DataQuality {
		if f.Code == code {
			return true
		}
	}
	return false
}

func evidenceOf(rep *investigation.Report, platform string) []investigation.Evidence {
	var out []investigation.Evidence
	for _, e := range rep.Evidence {
		if e.Platform == platform {
			out = append(out, e)
		}
	}
	return out
}

func findingOfType(rep *investigation.Report, typ string) (investigation.Finding, bool) {
	for _, f := range rep.Findings {
		if f.Type == typ {
			return f, true
		}
	}
	return investigation.Finding{}, false
}

func TestAnInvestigationIsCollectedAnalyzedAndReportedWithTraceableConclusions(t *testing.T) {
	r := newRig(t)
	inv := r.start()

	if inv.Status != investigation.StatusPending || inv.CompletedAt != nil {
		t.Fatalf("a started investigation = %+v, want pending", inv)
	}
	job, err := r.queue.Get(context.Background(), inv.JobID)
	if err != nil || job.Kind != investigation.JobKind || job.Status != queue.StatusPending {
		t.Fatalf("job of the investigation = %+v, %v, want a pending %q job", job, err, investigation.JobKind)
	}
	if v := r.get(inv.ID); v.Report != nil {
		t.Fatalf("a pending investigation has a report: %+v", v.Report)
	}

	if !r.runJob() {
		t.Fatal("the worker found no job")
	}
	v := r.get(inv.ID)
	if v.Status != investigation.StatusCompleted || v.Report == nil || v.CompletedAt == nil {
		t.Fatalf("investigation = %+v, want completed with a report", v.Investigation)
	}
	rep := v.Report

	evidenceIDs := map[string]bool{}
	for _, e := range rep.Evidence {
		evidenceIDs[e.ID] = true
		if e.Query == "" || e.Platform == "" || e.IntegrationID == "" || e.CollectedAt.IsZero() {
			t.Errorf("evidence lacks its source or context: %+v", e)
		}
	}
	if len(evidenceOf(rep, "dynatrace")) == 0 || len(evidenceOf(rep, "grafana")) != 3 {
		t.Fatalf("evidence by platform: dynatrace %d, grafana %d", len(evidenceOf(rep, "dynatrace")), len(evidenceOf(rep, "grafana")))
	}

	findingIDs := map[string]bool{}
	for _, f := range rep.Findings {
		findingIDs[f.ID] = true
		if len(f.EvidenceIDs) == 0 {
			t.Errorf("finding %s cites no evidence", f.Type)
		}
		for _, id := range f.EvidenceIDs {
			if !evidenceIDs[id] {
				t.Errorf("finding %s cites evidence %s that is not stored", f.Type, id)
			}
		}
	}
	for _, typ := range []string{investigation.FindingErrorRateIncrease, investigation.FindingErrorLogRateIncrease} {
		if _, ok := findingOfType(rep, typ); !ok {
			t.Errorf("no %s finding in %+v", typ, rep.Findings)
		}
	}

	if len(rep.Hypotheses) != 1 {
		t.Fatalf("hypotheses = %+v, want one", rep.Hypotheses)
	}
	h := rep.Hypotheses[0]
	if len(h.FindingIDs) == 0 || !findingIDs[h.FindingIDs[0]] {
		t.Errorf("hypothesis cites %v, which are not stored findings", h.FindingIDs)
	}
	if want := rep.Findings[0].Confidence; h.Confidence != want {
		t.Errorf("hypothesis confidence = %d, want it capped at its finding's %d", h.Confidence, want)
	}
	if len(rep.Recommendations) != 1 || rep.Recommendations[0].HypothesisID != h.ID ||
		rep.Recommendations[0].Audience != investigation.AudienceOps || rep.Recommendations[0].Layer != investigation.LayerInfrastructure {
		t.Errorf("recommendations = %+v, want one for the hypothesis, routed to ops", rep.Recommendations)
	}
	if rep.Summary == "" || rep.TokenUsage.Total() != 4500 || rep.TokenUsage.Budget != investigation.DefaultTokenBudget {
		t.Errorf("summary %q, token usage %+v", rep.Summary, rep.TokenUsage)
	}
	if hasFlag(rep, investigation.FlagIntegrationUnavailable) || hasFlag(rep, investigation.FlagPartialResults) {
		t.Errorf("a complete investigation is flagged as limited: %+v", rep.DataQuality)
	}

	names := map[string]bool{}
	for _, s := range v.Steps {
		names[s.Name] = true
	}
	for _, want := range []string{"resolve", "collect:dynatrace", "collect:grafana", "detect", "analyze"} {
		if !names[want] {
			t.Errorf("steps %+v lack %q", v.Steps, want)
		}
	}
	if job, _ := r.queue.Get(context.Background(), inv.JobID); job.Status != queue.StatusCompleted {
		t.Errorf("job status = %s, want completed", job.Status)
	}
}

func TestInvestigationsNeverExposeCredentialsOrRawLogSecrets(t *testing.T) {
	r := newRig(t)
	v := r.finished()

	if got := r.dt.creds[0].Token; got != dynatraceToken {
		t.Fatalf("the connector was given token %q, want the stored one", got)
	}
	if got := r.gf.creds[0].Token; got != grafanaToken {
		t.Fatalf("the connector was given token %q, want the stored one", got)
	}
	dump := fmt.Sprintf("%+v", v)
	for _, a := range r.analyst.inputs {
		dump += fmt.Sprintf("%+v", a)
	}
	for _, secret := range []string{dynatraceToken, grafanaToken, "hunter2secret", "ops@example.com"} {
		if strings.Contains(dump, secret) {
			t.Errorf("the investigation or the analyst input exposes %q", secret)
		}
	}
	logs := evidenceOf(v.Report, "grafana")
	var sawLine bool
	for _, e := range logs {
		for _, rec := range e.Data {
			if line, ok := rec["line"].(string); ok {
				sawLine = true
				if !strings.Contains(line, "payment failed") {
					t.Errorf("a log line lost its content: %q", line)
				}
			}
		}
	}
	if !sawLine {
		t.Fatal("no log line was stored as evidence")
	}
}

func TestGrafanaIsQueriedByApplicationNameWithinTheWindow(t *testing.T) {
	r := newRig(t)
	r.finished()

	queries := strings.Join(r.gf.queries(), "\n")
	if !strings.Contains(queries, `(?i).*checkout.*api.*`) {
		t.Fatalf("grafana queries do not select the application by its name:\n%s", queries)
	}
	for _, req := range r.gf.requests {
		if req.Signal == "health" {
			continue
		}
		if !req.Window.Start.Equal(r.window().Start) || !req.Window.End.Equal(r.window().End) {
			t.Errorf("query %q covers %v, want the investigation window", req.Query, req.Window)
		}
	}
}

func TestOneUnavailablePlatformDegradesTheInvestigationInsteadOfFailingIt(t *testing.T) {
	r := newRig(t)
	r.dt.set(unreachable)
	v := r.finished()

	if v.Status != investigation.StatusCompleted {
		t.Fatalf("status = %s (%s), want completed in degraded mode", v.Status, v.Reason)
	}
	if len(evidenceOf(v.Report, "dynatrace")) != 0 || len(evidenceOf(v.Report, "grafana")) == 0 {
		t.Fatalf("evidence = %+v, want grafana only", v.Report.Evidence)
	}
	if !hasFlag(v.Report, investigation.FlagIntegrationUnavailable) {
		t.Errorf("the report does not flag the unavailable platform: %+v", v.Report.DataQuality)
	}
	finding := v.Report.Findings[0]
	h := v.Report.Hypotheses[0]
	if want := finding.Confidence * 80 / 100; h.Confidence != want {
		t.Errorf("degraded confidence = %d, want %d (80%% of its finding's %d)", h.Confidence, want, finding.Confidence)
	}
	if !strings.Contains(strings.Join(h.Limitations, " "), "partial integration coverage") {
		t.Errorf("limitations = %v, want the partial coverage disclosed", h.Limitations)
	}
}

func TestAnInvestigationFailsClearlyWhenNoIntegrationCanProvideData(t *testing.T) {
	r := newRig(t)
	r.dt.set(unreachable)
	r.gf.set(unreachable)
	inv := r.start()
	r.runJob()

	v := r.get(inv.ID)
	if v.Status != investigation.StatusFailed || v.Report != nil {
		t.Fatalf("investigation = %+v, report %v, want failed without a report", v.Investigation, v.Report)
	}
	if !strings.Contains(v.Reason, "at least one integration") || !strings.Contains(v.Reason, "unreachable") {
		t.Errorf("reason = %q, want it to say no integration could be used and why", v.Reason)
	}
	if job, _ := r.queue.Get(context.Background(), inv.JobID); job.Status != queue.StatusFailed || job.Attempt != 1 {
		t.Errorf("job = %+v, want failed at once, without retries", job)
	}
	if r.analyst.calls() != 0 {
		t.Error("the analyst was called with no evidence")
	}
}

func TestAnIntegrationThatIsNotConfiguredIsReportedNotTreatedAsAFailure(t *testing.T) {
	r := newRig(t)
	// A second application with a Dynatrace integration only.
	ctx := context.Background()
	app, err := r.cat.CreateApplication(ctx, r.admin.ID, "Billing", []string{"prod"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cat.Assign(ctx, r.admin.ID, app.ID, r.user.ID); err != nil {
		t.Fatal(err)
	}
	in, err := r.cat.SetIntegration(ctx, r.admin.ID, catalog.SetIntegrationInput{
		ApplicationID: app.ID, EnvironmentID: app.Environments[0].ID, Platform: "dynatrace", URL: "https://tenant.example.com", Token: dynatraceToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.cat.SetIntegrationScope(ctx, r.admin.ID, in.ID, "billing-zone"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.cat.TestIntegration(ctx, r.admin.ID, in.ID); err != nil {
		t.Fatal(err)
	}

	inv, err := r.svc.Start(ctx, r.user.ID, investigation.StartInput{ApplicationID: app.ID, Description: "slow checkout", Window: r.window()})
	if err != nil {
		t.Fatal(err)
	}
	r.runJob()
	v := r.get(inv.ID)
	if v.Status != investigation.StatusCompleted || !hasFlag(v.Report, investigation.FlagIntegrationNotConfigured) {
		t.Fatalf("investigation = %s, flags %+v, want completed and flagged as lacking grafana", v.Status, v.Report)
	}
	if len(evidenceOf(v.Report, "grafana")) != 0 {
		t.Error("evidence came from a platform that is not configured")
	}
}

func TestNoAnomaliesIsReportedAsNotProvingHealthWithoutCallingTheAnalyst(t *testing.T) {
	r := newRig(t)
	r.dt.set(healthyDynatrace)
	r.gf.set(quietGrafana)
	v := r.finished()

	if v.Status != investigation.StatusCompleted || len(v.Report.Findings) != 0 || len(v.Report.Hypotheses) != 0 {
		t.Fatalf("investigation = %s with %d findings and %d hypotheses, want none", v.Status, len(v.Report.Findings), len(v.Report.Hypotheses))
	}
	if !hasFlag(v.Report, investigation.FlagNoAnomalies) || !strings.Contains(v.Report.Summary, "does not prove") {
		t.Errorf("summary %q, flags %+v: want the absence of anomalies disclosed as not proof of health", v.Report.Summary, v.Report.DataQuality)
	}
	if r.analyst.calls() != 0 {
		t.Error("the analyst was called with nothing to analyze")
	}
}

func TestOnlyConclusionsThatCiteKnownFindingsSurvive(t *testing.T) {
	r := newRig(t)
	r.analyst.fn = func(_ int, in investigation.AnalysisInput) (investigation.Analysis, error) {
		return investigation.Analysis{
			Hypotheses: []investigation.HypothesisDraft{
				{Ref: "H1", Description: "A guess with no basis", Layer: investigation.LayerApplication, Confidence: 90, FindingRefs: []string{"F99"}},
				{Ref: "H2", Description: "No citation at all", Layer: investigation.LayerApplication, Confidence: 90},
			},
			Recommendations: []investigation.RecommendationDraft{{HypothesisRef: "H1", Description: "Do something"}},
			Usage:           investigation.TokenUsage{InputTokens: 100, OutputTokens: 100},
		}, nil
	}
	v := r.finished()

	if v.Status != investigation.StatusCompleted {
		t.Fatalf("status = %s (%s)", v.Status, v.Reason)
	}
	if len(v.Report.Hypotheses) != 0 || len(v.Report.Recommendations) != 0 {
		t.Fatalf("unsupported conclusions were kept: %+v %+v", v.Report.Hypotheses, v.Report.Recommendations)
	}
	if !hasFlag(v.Report, investigation.FlagInsufficientEvidence) {
		t.Errorf("flags = %+v, want the insufficient evidence disclosed", v.Report.DataQuality)
	}
	if len(v.Report.Findings) == 0 {
		t.Error("the observed findings were lost along with the guesses")
	}
}

func TestConflictingEvidenceReportedByTheAnalystIsDisclosed(t *testing.T) {
	r := newRig(t)
	r.analyst.fn = func(call int, in investigation.AnalysisInput) (investigation.Analysis, error) {
		a, err := citesFirstFinding(call, in)
		a.Conflicts = []string{"dynatrace sees failures while grafana shows no error lines"}
		return a, err
	}
	v := r.finished()

	if !hasFlag(v.Report, investigation.FlagConflictingEvidence) {
		t.Fatalf("flags = %+v, want the conflict disclosed", v.Report.DataQuality)
	}
}

func TestSampledEvidenceLowersTheConfidenceOfItsFindingsAndIsDisclosed(t *testing.T) {
	r := newRig(t)
	r.gf.set(quietGrafana)
	r.dt.quality = connector.DataQuality{Sampled: true, SamplingRatio: 0.1}
	v := r.finished()

	f, ok := findingOfType(v.Report, investigation.FindingErrorRateIncrease)
	if !ok {
		t.Fatalf("findings = %+v, want the failure rate finding", v.Report.Findings)
	}
	if f.Confidence != 65 {
		t.Errorf("finding confidence = %d, want 65: 85 for an unhealthy signal less 20 for sampling", f.Confidence)
	}
	if !hasFlag(v.Report, investigation.FlagSampledData) {
		t.Errorf("flags = %+v, want the sampling disclosed", v.Report.DataQuality)
	}
	if h := v.Report.Hypotheses[0]; h.Confidence > 65 || !strings.Contains(strings.Join(h.Limitations, " "), "sampled") {
		t.Errorf("hypothesis = %+v, want confidence capped by its finding and the sampling stated", h)
	}
}

func TestATransientAnalysisFailureIsRetriedWithoutDuplicatingResults(t *testing.T) {
	r := newRig(t)
	r.analyst.fn = func(call int, in investigation.AnalysisInput) (investigation.Analysis, error) {
		if call == 1 {
			return investigation.Analysis{}, fmt.Errorf("%w: not JSON", investigation.ErrMalformedAnalysis)
		}
		return citesFirstFinding(call, in)
	}
	inv := r.start()
	r.runJob()

	if v := r.get(inv.ID); v.Status != investigation.StatusRunning || v.Report != nil {
		t.Fatalf("after a failed attempt: %s, report %v, want running without a report", v.Status, v.Report)
	}
	r.clock.Advance(11 * time.Second)
	if !r.runJob() {
		t.Fatal("the job was not retried after its backoff")
	}
	v := r.get(inv.ID)
	if v.Status != investigation.StatusCompleted {
		t.Fatalf("status = %s (%s), want completed on the retry", v.Status, v.Reason)
	}
	if n := len(evidenceOf(v.Report, "grafana")); n != 3 {
		t.Errorf("grafana evidence = %d, want 3: the retry duplicated or lost evidence", n)
	}
	for _, s := range v.Steps {
		if s.Attempt != 2 {
			t.Errorf("step %q is from attempt %d: the first attempt wrote results", s.Name, s.Attempt)
		}
	}
	if len(v.Report.Hypotheses) != 1 {
		t.Errorf("hypotheses = %d, want one", len(v.Report.Hypotheses))
	}
}

func TestAnAnalysisThatKeepsFailingEndsTheInvestigationAsFailed(t *testing.T) {
	r := newRig(t)
	r.analyst.fn = func(int, investigation.AnalysisInput) (investigation.Analysis, error) {
		return investigation.Analysis{}, fmt.Errorf("%w: sk-secretkeyvalue1234567890", investigation.ErrMalformedAnalysis)
	}
	inv := r.start()
	for range queue.MaxAttempts {
		r.runJob()
		r.clock.Advance(time.Minute)
	}

	v := r.get(inv.ID)
	if v.Status != investigation.StatusFailed || v.Report != nil {
		t.Fatalf("investigation = %s, report %v, want failed", v.Status, v.Report)
	}
	if !strings.Contains(v.Reason, "after 3 attempts") {
		t.Errorf("reason = %q, want the exhausted retries", v.Reason)
	}
	job, _ := r.queue.Get(context.Background(), v.JobID)
	if strings.Contains(v.Reason, "sk-secret") || strings.Contains(job.LastError, "sk-secret") {
		t.Errorf("the analyst's error leaks into the reason %q or the job error %q", v.Reason, job.LastError)
	}
}

func TestAnAnalysisOverTheTokenBudgetFailsTheInvestigation(t *testing.T) {
	r := newRig(t, func(o *rigOptions) { o.tokenBudget = 5000 })
	r.analyst.fn = func(call int, in investigation.AnalysisInput) (investigation.Analysis, error) {
		a, _ := citesFirstFinding(call, in)
		a.Usage = investigation.TokenUsage{InputTokens: 6000, OutputTokens: 500}
		return a, nil
	}
	v := r.finished()

	if v.Status != investigation.StatusFailed || !strings.Contains(v.Reason, "token budget") {
		t.Fatalf("investigation = %s (%s), want failed for the token budget", v.Status, v.Reason)
	}
	if job, _ := r.queue.Get(context.Background(), v.JobID); job.Attempt != 1 {
		t.Errorf("job attempts = %d: a budget failure must not be retried", job.Attempt)
	}
}

func TestTheAnalystInputIsTrimmedToFitTheTokenBudget(t *testing.T) {
	r := newRig(t, func(o *rigOptions) { o.tokenBudget = 1500 })
	r.analyst.fn = func(call int, in investigation.AnalysisInput) (investigation.Analysis, error) {
		a, err := citesFirstFinding(call, in)
		a.Usage = investigation.TokenUsage{InputTokens: 900, OutputTokens: 300}
		return a, err
	}
	v := r.finished()

	if v.Status != investigation.StatusCompleted || r.analyst.calls() != 1 {
		t.Fatalf("investigation = %s (%s), analyst calls %d, want one call on a trimmed input", v.Status, v.Reason, r.analyst.calls())
	}
	in := r.analyst.inputs[0]
	var left int
	for _, e := range in.Evidence {
		if e.Digest == "" {
			left++
		}
	}
	if left == 0 || !strings.Contains(strings.Join(in.Coverage, " "), "token budget") {
		t.Errorf("evidence left out = %d, coverage %v, want data dropped and said so", left, in.Coverage)
	}
}

func TestAnInvestigationThatCannotFitTheTokenBudgetFailsWithoutCallingTheAnalyst(t *testing.T) {
	r := newRig(t, func(o *rigOptions) { o.tokenBudget = 600 })
	v := r.finished()

	if v.Status != investigation.StatusFailed || !strings.Contains(v.Reason, "token budget") || r.analyst.calls() != 0 {
		t.Fatalf("investigation = %s (%s), analyst calls %d, want failed for the token budget", v.Status, v.Reason, r.analyst.calls())
	}
}

func TestAnInvestigationThatRunsOutOfTimeKeepsWhatItCollected(t *testing.T) {
	r := newRig(t, func(o *rigOptions) { o.timeout = 400 * time.Millisecond })
	r.gf.set(func(ctx context.Context, _ connector.Request) ([]map[string]any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	inv := r.start()
	r.runJob()

	v := r.get(inv.ID)
	job, _ := r.queue.Get(context.Background(), inv.JobID)
	if v.Status != investigation.StatusTimeout || v.Report == nil || !v.Report.Partial {
		t.Fatalf("investigation = %s, report %+v, want a partial timeout report (job %+v)", v.Status, v.Report, job)
	}
	if len(evidenceOf(v.Report, "dynatrace")) == 0 {
		t.Error("the evidence collected before the deadline was discarded")
	}
	if _, ok := findingOfType(v.Report, investigation.FindingErrorRateIncrease); !ok {
		t.Errorf("findings = %+v, want those derivable from the partial evidence", v.Report.Findings)
	}
	if !hasFlag(v.Report, investigation.FlagPartialResults) || len(v.Report.Hypotheses) != 0 {
		t.Errorf("flags %+v, hypotheses %d: a timed out report must say it is partial and not guess", v.Report.DataQuality, len(v.Report.Hypotheses))
	}
	if r.analyst.calls() != 0 {
		t.Error("the analyst was called after the deadline")
	}
	if job, _ := r.queue.Get(context.Background(), inv.JobID); job.Status != queue.StatusCompleted || job.Attempt != 1 {
		t.Errorf("job = %+v, want completed on its first attempt: a timeout is an outcome, not a failure to retry", job)
	}
}

func TestAFinishedInvestigationIsImmutableWhenItsJobRunsAgain(t *testing.T) {
	r := newRig(t)
	inv := r.start()
	r.runJob()
	before := r.get(inv.ID)

	r.dt.set(unreachable)
	r.analyst.fn = func(int, investigation.AnalysisInput) (investigation.Analysis, error) {
		return investigation.Analysis{}, errors.New("must not be called")
	}
	err := r.svc.Handle(context.Background(), queue.Job{
		ID: inv.JobID, Kind: investigation.JobKind, Attempt: 2,
		Payload: []byte(`{"investigation_id":"` + inv.ID + `"}`),
	})
	if err != nil {
		t.Fatalf("handling a finished investigation again: %v", err)
	}
	after := r.get(inv.ID)
	if after.Status != before.Status || after.Report.Summary != before.Report.Summary ||
		len(after.Report.Evidence) != len(before.Report.Evidence) || r.analyst.calls() != 1 {
		t.Fatalf("a second run changed the investigation: before %+v after %+v", before.Investigation, after.Investigation)
	}
}

func TestAJobThatDiesOnItsLastAttemptFailsItsInvestigationOnRead(t *testing.T) {
	r := newRig(t)
	r.analyst.fn = func(int, investigation.AnalysisInput) (investigation.Analysis, error) { panic("boom") }
	inv := r.start()
	for range queue.MaxAttempts {
		r.runJob()
		r.clock.Advance(time.Minute)
	}

	v := r.get(inv.ID)
	if v.Status != investigation.StatusFailed || !strings.Contains(v.Reason, "the job failed") {
		t.Fatalf("investigation = %s (%s), want it failed because its job did", v.Status, v.Reason)
	}
}

func TestTheCreatorLosingAccessBeforeTheRunFailsTheInvestigation(t *testing.T) {
	r := newRig(t)
	inv := r.start()
	if err := r.cat.Unassign(context.Background(), r.admin.ID, r.app.ID, r.user.ID); err != nil {
		t.Fatal(err)
	}
	r.runJob()

	v, err := r.svc.Get(context.Background(), r.admin.ID, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != investigation.StatusFailed || !strings.Contains(v.Reason, "no longer available") {
		t.Fatalf("investigation = %s (%s), want failed for lost access", v.Status, v.Reason)
	}
	if len(r.dt.requests)+len(r.gf.requests) > 6 {
		t.Errorf("platforms were queried for a user who lost access")
	}
}

func TestStartingRejectsInputsThatCannotBeInvestigated(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	multi, err := r.cat.CreateApplication(ctx, r.admin.ID, "Orders", []string{"prod", "staging"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cat.Assign(ctx, r.admin.ID, multi.ID, r.user.ID); err != nil {
		t.Fatal(err)
	}
	now := r.clock.Now()
	good := investigation.StartInput{ApplicationID: r.app.ID, Description: "failing", Window: r.window()}

	tests := []struct {
		name string
		user string
		mod  func(in *investigation.StartInput)
		want error
	}{
		{"empty description", r.user.ID, func(in *investigation.StartInput) { in.Description = "  " }, identity.ErrInvalidArgument},
		{"inverted window", r.user.ID, func(in *investigation.StartInput) { in.Window = connector.Window{Start: now, End: now.Add(-time.Hour)} }, identity.ErrInvalidArgument},
		{"window ending in the future", r.user.ID, func(in *investigation.StartInput) {
			in.Window = connector.Window{Start: now.Add(-time.Hour), End: now.Add(time.Hour)}
		}, identity.ErrInvalidArgument},
		{"window beyond the lookback", r.user.ID, func(in *investigation.StartInput) {
			in.Window = connector.Window{Start: now.Add(-8 * 24 * time.Hour), End: now.Add(-7 * 24 * time.Hour)}
		}, identity.ErrInvalidArgument},
		{"ambiguous environment", r.user.ID, func(in *investigation.StartInput) { in.ApplicationID = multi.ID }, identity.ErrInvalidArgument},
		{"unknown environment", r.user.ID, func(in *investigation.StartInput) { in.EnvironmentID = "00000000-0000-0000-0000-000000000000" }, identity.ErrNotFound},
		{"application not assigned", r.other.ID, func(*investigation.StartInput) {}, identity.ErrNotFound},
		{"unknown application", r.user.ID, func(in *investigation.StartInput) { in.ApplicationID = "nope" }, identity.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := good
			tc.mod(&in)
			if _, err := r.svc.Start(ctx, tc.user, in); !errors.Is(err, tc.want) {
				t.Fatalf("Start error = %v, want %v", err, tc.want)
			}
		})
	}
	if r.runJob() {
		t.Error("a rejected request left a job in the queue")
	}

	// The environment is inferred when the application has only one.
	inv, err := r.svc.Start(ctx, r.user.ID, good)
	if err != nil || inv.EnvironmentID != r.app.Environments[0].ID {
		t.Fatalf("Start without an environment = %+v, %v, want the only environment", inv, err)
	}
	named := good
	named.ApplicationID, named.EnvironmentID = multi.ID, multi.Environments[1].ID
	if inv, err := r.svc.Start(ctx, r.user.ID, named); err != nil || inv.EnvironmentID != multi.Environments[1].ID {
		t.Fatalf("Start with an environment = %+v, %v", inv, err)
	}
}

func TestInvestigationsAreReadableOnlyByTheirOwnerAndAdmins(t *testing.T) {
	r := newRig(t)
	inv := r.start()
	ctx := context.Background()

	if _, err := r.svc.Get(ctx, r.other.ID, inv.ID); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("another user reading it: %v, want not found", err)
	}
	if v, err := r.svc.Get(ctx, r.admin.ID, inv.ID); err != nil || v.ID != inv.ID {
		t.Errorf("an admin reading it: %+v, %v", v, err)
	}
	if _, err := r.svc.Get(ctx, r.user.ID, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("an unknown id: %v, want not found", err)
	}
	if _, err := r.svc.Get(ctx, r.user.ID, "not-an-id"); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("a malformed id: %v, want not found", err)
	}
}

func TestAnOwnerWhoLostAccessToTheApplicationNoLongerReadsItsInvestigations(t *testing.T) {
	r := newRig(t)
	inv := r.start()
	r.runJob()
	ctx := context.Background()
	if err := r.cat.Unassign(ctx, r.admin.ID, r.app.ID, r.user.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := r.svc.Get(ctx, r.user.ID, inv.ID); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the owner reading after losing access: %v, want not found", err)
	}
	if v, err := r.svc.Get(ctx, r.admin.ID, inv.ID); err != nil || v.Report == nil {
		t.Fatalf("an admin reading it: %+v, %v", v, err)
	}
}

func TestStartingAndFinishingAreRecordedInTheAuditLog(t *testing.T) {
	r := newRig(t)
	inv := r.start()
	r.runJob()

	list := func(action string) []audit.Entry {
		entries, err := r.store.ListAudit(context.Background(), audit.Filter{
			Since: r.clock.Now().Add(-time.Hour), Action: action, Limit: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		var out []audit.Entry
		for _, e := range entries {
			if e.ResourceID == inv.ID {
				out = append(out, e)
			}
		}
		return out
	}
	created := list(string(audit.ActionCreateInvestigation))
	if len(created) != 1 || created[0].ActorUserID != r.user.ID {
		t.Errorf("creation entries = %+v, want one by the user", created)
	}
	finished := list(string(audit.ActionFinishInvestigation))
	if len(finished) != 1 || finished[0].Details["status"] != "completed" {
		t.Errorf("finish entries = %+v, want one with the status", finished)
	}
}
