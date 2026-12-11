package grafana_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/connector/grafana"
)

const testToken = "glsa_TESTTOKEN_SECRETSECRETSECRETSECRETSECRET_abcdef12"

var now = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

var window = connector.Window{Start: now.Add(-time.Hour), End: now}

// fakeGrafana serves the few Grafana endpoints the connector reads. Each
// handler can be replaced per test.
type fakeGrafana struct {
	ts          *httptest.Server
	datasources http.HandlerFunc
	promRange   http.HandlerFunc
	promQuery   http.HandlerFunc
	lokiRange   http.HandlerFunc
	lokiFormat  http.HandlerFunc

	calls, nonGet atomic.Int32
	lastAuth      atomic.Value // string
	lastParams    atomic.Value // url.Values of the last data query
	lastPath      atomic.Value // string
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func sources(ds ...map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, ds) }
}

func source(uid, name, typ string, isDefault bool) map[string]any {
	return map[string]any{"uid": uid, "name": name, "type": typ, "isDefault": isDefault}
}

func matrix(series ...map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": series}})
	}
}

func serie(labels map[string]string, values ...[]any) map[string]any {
	return map[string]any{"metric": labels, "values": values}
}

func streams(stats map[string]any, ss ...map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		data := map[string]any{"resultType": "streams", "result": ss}
		if stats != nil {
			data["stats"] = map[string]any{"summary": stats}
		}
		writeJSON(w, 200, map[string]any{"status": "success", "data": data})
	}
}

func stream(labels map[string]string, values ...[]string) map[string]any {
	return map[string]any{"stream": labels, "values": values}
}

func failWith(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, body) }
}

func newFake(t *testing.T) *fakeGrafana {
	t.Helper()
	f := &fakeGrafana{
		datasources: sources(source("prom-uid", "Prometheus", "prometheus", true), source("loki-uid", "Loki", "loki", false)),
		promRange:   matrix(),
		promQuery:   func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]any{"status": "success"}) },
		lokiRange:   streams(nil),
		lokiFormat:  func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]any{"status": "success"}) },
	}
	record := func(h func() http.HandlerFunc, data bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.calls.Add(1)
			f.lastAuth.Store(r.Header.Get("Authorization"))
			if data {
				f.lastParams.Store(r.URL.Query())
				f.lastPath.Store(r.URL.Path)
			}
			h()(w, r)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/datasources", record(func() http.HandlerFunc { return f.datasources }, false))
	mux.HandleFunc("GET /api/datasources/proxy/uid/{uid}/api/v1/query_range", record(func() http.HandlerFunc { return f.promRange }, true))
	mux.HandleFunc("GET /api/datasources/proxy/uid/{uid}/api/v1/query", record(func() http.HandlerFunc { return f.promQuery }, true))
	mux.HandleFunc("GET /api/datasources/proxy/uid/{uid}/loki/api/v1/query_range", record(func() http.HandlerFunc { return f.lokiRange }, true))
	mux.HandleFunc("GET /api/datasources/proxy/uid/{uid}/loki/api/v1/format_query", record(func() http.HandlerFunc { return f.lokiFormat }, true))
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			f.nonGet.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeGrafana) creds() connector.Credentials {
	return connector.Credentials{URL: f.ts.URL, Token: testToken}
}

func (f *fakeGrafana) params() url.Values { return f.lastParams.Load().(url.Values) }

func newConnector(opts ...grafana.Option) *grafana.Connector {
	return grafana.New(append([]grafana.Option{
		grafana.WithClock(func() time.Time { return now }),
		grafana.WithRetryWait(time.Millisecond),
	}, opts...)...)
}

func request(signal, query string) connector.Request {
	return connector.Request{Signal: signal, Query: query, Window: window}
}

func wantKind(t *testing.T, err error, kind connector.Kind) *connector.Error {
	t.Helper()
	var ce *connector.Error
	if !errors.As(err, &ce) || ce.Kind != kind {
		t.Fatalf("err = %v, want a %s error", err, kind)
	}
	if strings.Contains(ce.Error(), testToken) {
		t.Errorf("the error carries the token: %v", err)
	}
	return ce
}

func TestMetricsQueryReturnsNormalisedEvidence(t *testing.T) {
	f := newFake(t)
	f.promRange = matrix(
		serie(map[string]string{"job": "node"}, []any{1796904000.0, "1"}, []any{1796904060.0, "NaN"}),
		serie(map[string]string{"job": "app"}, []any{1796904000.5, "2.5"}),
	)

	ev, err := newConnector().Query(t.Context(), f.creds(), request("metrics", `up`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Source != (connector.Source{Platform: "grafana", Signal: "metrics"}) || ev.Query != "up" || ev.Window != window || !ev.CollectedAt.Equal(now) {
		t.Errorf("evidence = %+v", ev)
	}
	if len(ev.Data) != 3 {
		t.Fatalf("records = %+v", ev.Data)
	}
	first := ev.Data[0]
	if first["value"] != 1.0 || first["timestamp"] != "2026-12-10T12:00:00Z" || first["labels"].(map[string]string)["job"] != "node" {
		t.Errorf("first record = %+v", first)
	}
	if ev.Data[1]["value"] != "NaN" {
		t.Errorf("a NaN sample must stay text so the evidence stays JSON: %+v", ev.Data[1])
	}
	if ev.Quality.Sampled || ev.Quality.Truncated {
		t.Errorf("quality = %+v", ev.Quality)
	}
	if auth := f.lastAuth.Load(); auth != "Bearer "+testToken {
		t.Errorf("Authorization = %v", auth)
	}
	if got := f.lastPath.Load(); got != "/api/datasources/proxy/uid/prom-uid/api/v1/query_range" {
		t.Errorf("path = %v", got)
	}
	p := f.params()
	if p.Get("query") != "up" || p.Get("start") != fmt.Sprint(window.Start.Unix()) || p.Get("end") != fmt.Sprint(window.End.Unix()) || p.Get("step") != "15" {
		t.Errorf("params = %v", p)
	}
}

func TestRangeStepGrowsWithTheWindowToBoundThePoints(t *testing.T) {
	f := newFake(t)
	req := request("metrics", "up")
	req.Window = connector.Window{Start: now.Add(-6 * 24 * time.Hour), End: now}
	if _, err := newConnector().Query(t.Context(), f.creds(), req); err != nil {
		t.Fatal(err)
	}
	if got := f.params().Get("step"); got != "2160" {
		t.Errorf("step = %q, want 2160 for 6 days over 240 points", got)
	}
}

func TestLogsQueryReturnsLinesNewestFirstWithScanVolume(t *testing.T) {
	f := newFake(t)
	long := strings.Repeat("x", grafana.MaxLineLen+50)
	f.lokiRange = streams(map[string]any{"totalBytesProcessed": 11421, "totalLinesProcessed": 296},
		stream(map[string]string{"app": "a", "level": "error"}, []string{"1796904000000000000", "old"}, []string{"1796904100000000000", long}),
		stream(map[string]string{"app": "b"}, []string{"1796904050000000000", "middle"}),
	)

	ev, err := newConnector().Query(t.Context(), f.creds(), request("logs", `{app="a"}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Source.Signal != "logs" || len(ev.Data) != 3 {
		t.Fatalf("evidence = %+v", ev)
	}
	if ev.Data[1]["line"] != "middle" || ev.Data[2]["line"] != "old" {
		t.Errorf("order = %+v", ev.Data)
	}
	if line := ev.Data[0]["line"].(string); len([]rune(line)) != grafana.MaxLineLen+1 || !strings.HasSuffix(line, "…") {
		t.Errorf("a long line must be cut, got %d characters", len([]rune(line)))
	}
	if ev.Quality.ScannedBytes != 11421 || ev.Quality.ScannedRecords != 296 || ev.Quality.Truncated {
		t.Errorf("quality = %+v", ev.Quality)
	}
	p := f.params()
	if p.Get("limit") != "1000" || p.Get("direction") != "backward" || p.Get("start") != fmt.Sprint(window.Start.UnixNano()) {
		t.Errorf("params = %v", p)
	}
	if got := f.lastPath.Load(); got != "/api/datasources/proxy/uid/loki-uid/loki/api/v1/query_range" {
		t.Errorf("path = %v", got)
	}
}

func TestResultsAreMarkedTruncatedWhenALimitCutsThem(t *testing.T) {
	f := newFake(t)
	f.promRange = matrix(serie(map[string]string{"job": "n"}, []any{1.0, "1"}, []any{2.0, "2"}, []any{3.0, "3"}))
	f.lokiRange = streams(nil, stream(map[string]string{"app": "a"}, []string{"1", "one"}, []string{"2", "two"}))

	req := request("metrics", "up")
	req.Limits.MaxRecords = 2
	ev, err := newConnector().Query(t.Context(), f.creds(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Data) != 2 || !ev.Quality.Truncated {
		t.Errorf("record limit: %d records, truncated = %v", len(ev.Data), ev.Quality.Truncated)
	}

	req = request("metrics", "up")
	req.Limits.MaxBytes = 100
	ev, err = newConnector().Query(t.Context(), f.creds(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Data) >= 3 || !ev.Quality.Truncated {
		t.Errorf("byte limit: %d records, truncated = %v", len(ev.Data), ev.Quality.Truncated)
	}

	req = request("logs", `{app="a"}`)
	req.Limits.MaxRecords = 2
	ev, err = newConnector().Query(t.Context(), f.creds(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.Quality.Truncated || f.params().Get("limit") != "2" {
		t.Errorf("Loki returning as many lines as the limit means more may exist: %+v", ev.Quality)
	}
}

func TestGrafanaWarningsBecomeNotifications(t *testing.T) {
	f := newFake(t)
	f.promRange = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "success", "warnings": []string{"results may be partial"},
			"data": map[string]any{"resultType": "matrix", "result": []any{}}})
	}
	ev, err := newConnector().Query(t.Context(), f.creds(), request("metrics", "up"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Quality.Notifications) != 1 || ev.Quality.Notifications[0].Message != "results may be partial" {
		t.Errorf("notifications = %+v", ev.Quality.Notifications)
	}
}

func TestTheDataSourceIsChosenBySignalDefaultThenName(t *testing.T) {
	f := newFake(t)
	f.datasources = sources(
		source("p-b", "Prom B", "prometheus", false),
		source("p-a", "Prom A", "prometheus", false),
		source("l-1", "Loki", "loki", false),
		source("tempo", "Tempo", "tempo", true),
	)
	c := newConnector()
	if _, err := c.Query(t.Context(), f.creds(), request("metrics", "up")); err != nil {
		t.Fatal(err)
	}
	if got := f.lastPath.Load(); !strings.Contains(got.(string), "/uid/p-a/") {
		t.Errorf("without a default the first by name is used: %v", got)
	}
	f.datasources = sources(source("p-b", "Prom B", "prometheus", false), source("p-a", "Prom A", "prometheus", true))
	if _, err := c.Query(t.Context(), f.creds(), request("metrics", "up")); err != nil {
		t.Fatal(err)
	}
	if got := f.lastPath.Load(); !strings.Contains(got.(string), "/uid/p-a/") {
		t.Errorf("the default must win: %v", got)
	}
}

func TestASignalWithoutADataSourceIsAnInvalidRequest(t *testing.T) {
	f := newFake(t)
	f.datasources = sources(source("prom-uid", "Prometheus", "prometheus", true))
	_, err := newConnector().Query(t.Context(), f.creds(), request("logs", `{app="a"}`))
	ce := wantKind(t, err, connector.KindInvalidRequest)
	if !strings.Contains(ce.Message, "Loki") {
		t.Errorf("the message must name the missing type: %q", ce.Message)
	}
	if _, err := newConnector().Query(t.Context(), f.creds(), request("traces", "x")); connector.KindOf(err) != connector.KindInvalidRequest {
		t.Errorf("unsupported signal: %v", err)
	}
}

func TestHealthSignalListsTheReadableDataSources(t *testing.T) {
	f := newFake(t)
	f.datasources = sources(source("p", "Prometheus", "prometheus", true), source("t", "Tempo", "tempo", false), source("l", "Loki", "loki", false))
	ev, err := newConnector().Query(t.Context(), f.creds(), request("health", "list data sources"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Data) != 2 || ev.Data[0]["type"] != "prometheus" || ev.Data[1]["type"] != "loki" {
		t.Errorf("data = %+v", ev.Data)
	}
	f.datasources = sources(source("t", "Tempo", "tempo", false))
	ev, err = newConnector().Query(t.Context(), f.creds(), request("health", "list data sources"))
	if err != nil || len(ev.Data) != 0 {
		t.Errorf("a Grafana with nothing readable is not a failure: %v %+v", err, ev.Data)
	}
}

func TestFailuresAreClassified(t *testing.T) {
	tests := []struct {
		name   string
		answer http.HandlerFunc
		kind   connector.Kind
		calls  int32 // calls to the query endpoint, retries included
	}{
		{"unauthorized", failWith(401, map[string]any{"message": "Unauthorized"}), connector.KindMisconfigured, 1},
		{"forbidden", failWith(403, map[string]any{"message": "Permission denied"}), connector.KindMisconfigured, 1},
		{"not found", failWith(404, map[string]any{"message": "Unable to find datasource"}), connector.KindMisconfigured, 1},
		{"bad query", failWith(400, map[string]any{"status": "error", "errorType": "bad_data", "error": "parse error: unexpected end of input"}), connector.KindInvalidQuery, 1},
		{"execution error", failWith(422, map[string]any{"status": "error", "error": "expanding series: too many samples"}), connector.KindInvalidQuery, 1},
		{"server error", failWith(500, "boom"), connector.KindUnreachable, 2},
		{"bad gateway", failWith(502, map[string]any{"message": "bad gateway"}), connector.KindUnreachable, 2},
		{"throttled", failWith(429, "slow down"), connector.KindUnreachable, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.promRange = tt.answer
			var queries atomic.Int32
			inner := f.promRange
			f.promRange = func(w http.ResponseWriter, r *http.Request) { queries.Add(1); inner(w, r) }
			_, err := newConnector().Query(t.Context(), f.creds(), request("metrics", "up"))
			wantKind(t, err, tt.kind)
			if got := queries.Load(); got != tt.calls {
				t.Errorf("query endpoint called %d times, want %d", got, tt.calls)
			}
		})
	}
}

func TestMessagesFromGrafanaCarryNoToken(t *testing.T) {
	f := newFake(t)
	f.promRange = failWith(400, map[string]any{"error": "bad query near " + testToken})
	var logs bytes.Buffer
	c := newConnector(grafana.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	_, err := c.Query(t.Context(), f.creds(), request("metrics", "up"))
	ce := wantKind(t, err, connector.KindInvalidQuery)
	if !strings.Contains(ce.Message, "[REDACTED]") {
		t.Errorf("message = %q", ce.Message)
	}
	if !strings.Contains(logs.String(), "outcome=invalid_query") || strings.Contains(logs.String(), testToken) {
		t.Errorf("logs = %s", logs.String())
	}
}

func TestATransientFailureIsRetriedOnce(t *testing.T) {
	f := newFake(t)
	var n atomic.Int32
	ok := matrix(serie(map[string]string{"job": "n"}, []any{1.0, "1"}))
	f.promRange = func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			failWith(503, "unavailable")(w, r)
			return
		}
		ok(w, r)
	}
	ev, err := newConnector().Query(t.Context(), f.creds(), request("metrics", "up"))
	if err != nil || len(ev.Data) != 1 {
		t.Fatalf("err = %v, evidence = %+v", err, ev)
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	f := newFake(t)
	var n atomic.Int32
	f.promRange = func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			failWith(429, "slow down")(w, r)
			return
		}
		matrix()(w, r)
	}
	started := time.Now()
	if _, err := newConnector().Query(t.Context(), f.creds(), request("metrics", "up")); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited < 900*time.Millisecond {
		t.Errorf("retried after %s, want the 1s of Retry-After", waited)
	}
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	var elsewhereHits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhereHits.Add(1) }))
	defer elsewhere.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()

	_, err := newConnector().Query(t.Context(), connector.Credentials{URL: redirector.URL, Token: testToken}, request("metrics", "up"))
	wantKind(t, err, connector.KindMisconfigured)
	if elsewhereHits.Load() != 0 {
		t.Error("the connector followed a redirect to another host with the token")
	}
}

func TestSlowCallsTimeOutAndCancellationIsNotAnError(t *testing.T) {
	f := newFake(t)
	f.promRange = func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

	req := request("metrics", "up")
	req.Limits.Timeout = 100 * time.Millisecond
	_, err := newConnector().Query(t.Context(), f.creds(), req)
	wantKind(t, err, connector.KindTimeout)

	ctx, cancel := context.WithCancel(t.Context())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, err = newConnector().Query(ctx, f.creds(), request("metrics", "up"))
	if !errors.Is(err, context.Canceled) || connector.KindOf(err) != "" {
		t.Errorf("err = %v, want the context error", err)
	}
}

func TestUnreachableHostIsReported(t *testing.T) {
	f := newFake(t)
	creds := f.creds()
	f.ts.Close()
	_, err := newConnector().Query(t.Context(), creds, request("metrics", "up"))
	wantKind(t, err, connector.KindUnreachable)
}

func TestRequestsAreRejectedLocallyBeforeAnythingIsSent(t *testing.T) {
	f := newFake(t)
	c := newConnector()
	bad := func(mut func(*connector.Request)) connector.Request {
		r := request("metrics", "up")
		mut(&r)
		return r
	}
	for name, req := range map[string]connector.Request{
		"empty query": bad(func(r *connector.Request) { r.Query = " " }),
		"inverted":    bad(func(r *connector.Request) { r.Window = connector.Window{Start: now, End: now.Add(-time.Hour)} }),
		"too long":    bad(func(r *connector.Request) { r.Window = connector.Window{Start: now.Add(-8 * 24 * time.Hour), End: now} }),
		"before lookback": bad(func(r *connector.Request) {
			r.Window = connector.Window{Start: now.Add(-9 * 24 * time.Hour), End: now.Add(-3 * 24 * time.Hour)}
		}),
	} {
		if _, err := c.Query(t.Context(), f.creds(), req); connector.KindOf(err) != connector.KindInvalidRequest {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := c.Query(t.Context(), connector.Credentials{URL: f.ts.URL}, request("metrics", "up")); connector.KindOf(err) != connector.KindInvalidRequest {
		t.Errorf("empty token: %v", err)
	}
	if f.calls.Load() != 0 {
		t.Error("a rejected request must not reach Grafana")
	}
}

func TestValidateChecksCredentialsWithoutContactingGrafana(t *testing.T) {
	c := newConnector()
	tests := []struct {
		name  string
		creds connector.Credentials
		ok    bool
	}{
		{"https", connector.Credentials{URL: "https://grafana.example.com", Token: "t"}, true},
		{"sub path and trailing slash", connector.Credentials{URL: "https://example.com/grafana/", Token: "t"}, true},
		{"http on localhost", connector.Credentials{URL: "http://localhost:3000", Token: "t"}, true},
		{"http on a loopback address", connector.Credentials{URL: "http://127.0.0.1:3000", Token: "t"}, true},
		{"http elsewhere", connector.Credentials{URL: "http://grafana.example.com", Token: "t"}, false},
		{"empty url", connector.Credentials{Token: "t"}, false},
		{"no scheme", connector.Credentials{URL: "grafana.example.com", Token: "t"}, false},
		{"other scheme", connector.Credentials{URL: "ftp://grafana.example.com", Token: "t"}, false},
		{"credentials in url", connector.Credentials{URL: "https://u:p@grafana.example.com", Token: "t"}, false},
		{"query string", connector.Credentials{URL: "https://grafana.example.com?x=1", Token: "t"}, false},
		{"fragment", connector.Credentials{URL: "https://grafana.example.com#x", Token: "t"}, false},
		{"empty token", connector.Credentials{URL: "https://grafana.example.com", Token: " "}, false},
		{"token with a space", connector.Credentials{URL: "https://grafana.example.com", Token: "a b"}, false},
	}
	for _, tt := range tests {
		err := c.Validate(tt.creds)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, ok = %v", tt.name, err, tt.ok)
		}
		if err != nil {
			wantKind(t, err, connector.KindInvalidRequest)
		}
	}
}

func TestVerifyAcceptsAQueryAnyReadableDataSourceAccepts(t *testing.T) {
	f := newFake(t)
	c := newConnector()
	if err := c.Verify(t.Context(), f.creds(), `up`); err != nil {
		t.Fatal(err)
	}

	f.promQuery = failWith(400, map[string]any{"status": "error", "error": "parse error"})
	if err := c.Verify(t.Context(), f.creds(), `{app="a"} |= "x"`); err != nil {
		t.Errorf("valid LogQL must pass when Prometheus rejects it: %v", err)
	}

	f.lokiFormat = failWith(400, map[string]any{"status": "invalid-query", "error": "syntax error"})
	err := c.Verify(t.Context(), f.creds(), `up{`)
	ce := wantKind(t, err, connector.KindInvalidQuery)
	if !strings.Contains(ce.Message, "parse error") {
		t.Errorf("message = %q", ce.Message)
	}

	f.promQuery = failWith(401, nil)
	wantKind(t, c.Verify(t.Context(), f.creds(), `up`), connector.KindMisconfigured)
	if connector.KindOf(c.Verify(t.Context(), f.creds(), " ")) != connector.KindInvalidRequest {
		t.Error("an empty query is rejected locally")
	}
}

func TestOnlyReadRequestsAreSent(t *testing.T) {
	f := newFake(t)
	c := newConnector()
	_, _ = c.Query(t.Context(), f.creds(), request("metrics", "up"))
	_, _ = c.Query(t.Context(), f.creds(), request("logs", `{app="a"}`))
	_, _ = c.Query(t.Context(), f.creds(), request("health", "list data sources"))
	_ = c.Verify(t.Context(), f.creds(), "up")
	if f.calls.Load() == 0 || f.nonGet.Load() != 0 {
		t.Errorf("calls = %d, non-GET = %d", f.calls.Load(), f.nonGet.Load())
	}
}

// TestSmokeAgainstTheLocalStack runs one real PromQL and one real LogQL query
// against the stack in dev/grafana. It is skipped unless GRAFANA_TEST_URL and
// GRAFANA_TEST_TOKEN are set.
func TestSmokeAgainstTheLocalStack(t *testing.T) {
	baseURL, token := os.Getenv("GRAFANA_TEST_URL"), os.Getenv("GRAFANA_TEST_TOKEN")
	if baseURL == "" || token == "" {
		t.Skip("GRAFANA_TEST_URL and GRAFANA_TEST_TOKEN are not set")
	}
	creds := connector.Credentials{URL: baseURL, Token: token}
	c := grafana.New()
	end := time.Now()
	w := connector.Window{Start: end.Add(-10 * time.Minute), End: end}

	if err := c.Validate(creds); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ signal, query string }{
		{"metrics", "up"},
		{"logs", `{app="checkout-api"} |= "failed"`},
	} {
		if err := c.Verify(t.Context(), creds, tt.query); err != nil {
			t.Errorf("verify %s: %v", tt.query, err)
		}
		ev, err := c.Query(t.Context(), creds, connector.Request{Signal: tt.signal, Query: tt.query, Window: w})
		if err != nil {
			t.Fatalf("%s: %v", tt.signal, err)
		}
		t.Logf("%s: %d records, quality %+v", tt.signal, len(ev.Data), ev.Quality)
		if len(ev.Data) == 0 {
			t.Errorf("%s: no records; is the stack up and the log generator running?", tt.signal)
		}
	}
	_, err := c.Query(t.Context(), creds, connector.Request{Signal: "metrics", Query: "up{", Window: w})
	wantKind(t, err, connector.KindInvalidQuery)
}
