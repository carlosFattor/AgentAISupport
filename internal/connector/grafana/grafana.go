// Package grafana is the Connector for Grafana: it runs PromQL and LogQL
// through Grafana's data source proxy with a read-only service account token
// and turns the result into Evidence. It only ever sends GET requests, which
// keeps every call a read.
package grafana

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
)

const platform = "grafana"

// Signals this connector understands. SignalHealth lists the data sources
// instead of querying one, to check the credentials.
const (
	SignalMetrics = "metrics"
	SignalLogs    = "logs"
	SignalHealth  = "health"
)

// Data source types the connector can read, by the signal that selects them.
const (
	typePrometheus = "prometheus"
	typeLoki       = "loki"
)

// Defaults applied to zero Limits. The scan limit and sampling ratio of
// Limits do not apply to Grafana and are ignored.
const (
	DefaultMaxRecords int64 = 1000
	DefaultMaxBytes   int64 = 1 << 20
	DefaultTimeout          = time.Minute
)

const (
	defaultRetryWait = time.Second
	maxRetryWait     = 30 * time.Second
	maxMessageLen    = 300
	// MaxLineLen is the longest log line kept in Evidence, in characters.
	MaxLineLen = 500
	// maxPoints bounds the points per series of a range query.
	maxPoints = 240
	minStep   = 15 * time.Second
	// maxResponseBytes guards memory: a larger answer is refused.
	maxResponseBytes = 32 << 20
)

var _ connector.Connector = (*Connector)(nil)

// Connector queries Grafana. It is stateless and safe for concurrent use.
type Connector struct {
	logger    *slog.Logger
	now       func() time.Time
	retryWait time.Duration
	http      *http.Client
}

// Option configures a Connector.
type Option func(*Connector)

// WithLogger sets the logger. Calls are logged with duration and outcome,
// never with credentials or result data.
func WithLogger(l *slog.Logger) Option { return func(c *Connector) { c.logger = l } }

// WithClock sets the time source used to validate windows and stamp Evidence.
func WithClock(now func() time.Time) Option { return func(c *Connector) { c.now = now } }

// WithRetryWait sets the pause before the single retry. A Retry-After header
// from Grafana takes precedence when it is longer.
func WithRetryWait(d time.Duration) Option { return func(c *Connector) { c.retryWait = d } }

// New returns a Connector.
func New(opts ...Option) *Connector {
	c := &Connector{
		logger:    slog.New(slog.DiscardHandler),
		now:       time.Now,
		retryWait: defaultRetryWait,
		// Redirects are never followed, so the token cannot be sent to a host
		// other than the one that was configured.
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Query implements connector.Connector. The Signal of the request selects the
// data source: metrics runs PromQL on Prometheus, logs runs LogQL on Loki.
func (c *Connector) Query(ctx context.Context, creds connector.Credentials, req connector.Request) (connector.Evidence, error) {
	started := c.now()
	ev, err := c.query(ctx, creds, req)
	c.logCall("query", req.Signal, started, len(ev.Data), err)
	return ev, err
}

// Verify implements connector.Connector. It has no signal to go by, so a query
// is valid when at least one of the readable data source types accepts it.
func (c *Connector) Verify(ctx context.Context, creds connector.Credentials, query string) error {
	started := c.now()
	err := c.verify(ctx, creds, query)
	c.logCall("verify", "", started, 0, err)
	return err
}

// Validate implements connector.Connector.
func (c *Connector) Validate(creds connector.Credentials) error {
	if _, err := baseURL(creds); err != nil {
		return invalid(err.Error())
	}
	token := strings.TrimSpace(creds.Token)
	if token == "" {
		return invalid("token is empty")
	}
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return invalid("token must not contain spaces or control characters")
	}
	return nil
}

func (c *Connector) query(ctx context.Context, creds connector.Credentials, req connector.Request) (connector.Evidence, error) {
	var dsType string
	switch req.Signal {
	case SignalMetrics:
		dsType = typePrometheus
	case SignalLogs:
		dsType = typeLoki
	case SignalHealth:
	default:
		return connector.Evidence{}, invalid(fmt.Sprintf("signal %q is not supported: use metrics or logs", req.Signal))
	}
	if strings.TrimSpace(req.Query) == "" {
		return connector.Evidence{}, invalid("query is empty")
	}
	if err := req.Window.Validate(c.now()); err != nil {
		return connector.Evidence{}, invalid(err.Error())
	}
	lim := withDefaults(req.Limits)

	var ev connector.Evidence
	err := c.run(ctx, creds, lim.Timeout, func(ctx context.Context, g *client) error {
		sources, err := g.datasources(ctx)
		if err != nil {
			return err
		}
		if req.Signal == SignalHealth {
			ev = c.evidence(req, listSupported(sources), connector.DataQuality{})
			return nil
		}
		ds, ok := pick(sources, dsType)
		if !ok {
			return invalid("Grafana has no " + dsTypeName(dsType) + " data source this token can read")
		}
		var data []map[string]any
		var q connector.DataQuality
		if dsType == typePrometheus {
			data, q, err = g.promRange(ctx, ds, req, lim)
		} else {
			data, q, err = g.lokiRange(ctx, ds, req, lim)
		}
		if err != nil {
			return err
		}
		ev = c.evidence(req, data, q)
		return nil
	})
	if err != nil {
		return connector.Evidence{}, err
	}
	return ev, nil
}

func (c *Connector) verify(ctx context.Context, creds connector.Credentials, query string) error {
	if strings.TrimSpace(query) == "" {
		return invalid("query is empty")
	}
	return c.run(ctx, creds, DefaultTimeout, func(ctx context.Context, g *client) error {
		sources, err := g.datasources(ctx)
		if err != nil {
			return err
		}
		var checked []datasource
		for _, t := range []string{typePrometheus, typeLoki} {
			if ds, ok := pick(sources, t); ok {
				checked = append(checked, ds)
			}
		}
		if len(checked) == 0 {
			return invalid("Grafana has no Prometheus or Loki data source this token can read")
		}
		var rejected *connector.Error
		for _, ds := range checked {
			err := g.parse(ctx, ds, query, c.now())
			if err == nil {
				return nil
			}
			var se *statusError
			if !errors.As(err, &se) || !se.isQueryError() {
				return err
			}
			if rejected == nil {
				rejected = &connector.Error{Kind: connector.KindInvalidQuery, Message: "Grafana rejected the query" + suffix(redact(se.Msg, creds.Token)), Err: err}
			}
		}
		return rejected
	})
}

// run executes op with a deadline and retries it once when the failure looks
// transient. Queries are reads, so a retry is safe.
func (c *Connector) run(ctx context.Context, creds connector.Credentials, timeout time.Duration, op func(context.Context, *client) error) error {
	base, err := baseURL(creds)
	if err != nil {
		return invalid(err.Error())
	}
	if strings.TrimSpace(creds.Token) == "" {
		return invalid("token is empty")
	}
	g := &client{http: c.http, base: base, token: creds.Token}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var last error
	for attempt := 0; attempt < 2; attempt++ {
		err := op(cctx, g)
		if err == nil {
			return nil
		}
		last = c.classify(ctx, cctx, err, creds.Token)
		var ce *connector.Error
		if !errors.As(last, &ce) || ce.Kind != connector.KindUnreachable || attempt == 1 {
			return last
		}
		wait := max(c.retryWait, retryAfter(err))
		if wait > maxRetryWait {
			wait = maxRetryWait
		}
		select {
		case <-time.After(wait):
		case <-cctx.Done():
			return c.classify(ctx, cctx, cctx.Err(), creds.Token)
		}
	}
	return last
}

// baseURL validates the Grafana URL: an https origin, optionally under a path
// prefix, or plain http on a loopback host for local development.
func baseURL(creds connector.Credentials) (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(creds.URL), "/")
	if raw == "" {
		return "", errors.New("the Grafana URL is empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("the Grafana URL is not a valid URL")
	}
	switch {
	case u.User != nil:
		return "", errors.New("the Grafana URL must not contain credentials")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", errors.New("the Grafana URL must not have a query string or a fragment")
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopback(u.Hostname()):
	case u.Scheme == "http":
		return "", errors.New("the Grafana URL must use https; http is only accepted for localhost")
	default:
		return "", errors.New("the Grafana URL must start with https://")
	}
	return raw, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// classify turns a failure into a *connector.Error, or into the context error
// when the caller itself cancelled.
func (c *Connector) classify(parent, call context.Context, err error, token string) error {
	if errors.Is(parent.Err(), context.Canceled) {
		return parent.Err()
	}
	if call.Err() != nil || isTimeout(err) {
		return &connector.Error{Kind: connector.KindTimeout, Message: "the Grafana query ran out of time", Err: err}
	}
	var ce *connector.Error
	if errors.As(err, &ce) {
		return err
	}
	var se *statusError
	if errors.As(err, &se) {
		msg := redact(se.Msg, token)
		switch {
		case se.Status == http.StatusUnauthorized:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "Grafana rejected the token (401): it is invalid, expired or disabled", Err: err}
		case se.Status == http.StatusForbidden:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "the token lacks a permission this request needs (403)" + suffix(msg), Err: err}
		case se.Status == http.StatusNotFound:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "Grafana, or the data source behind it, was not found (404): check the URL" + suffix(msg), Err: err}
		case se.Status >= 300 && se.Status < 400:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: fmt.Sprintf("Grafana redirected the request (%d): use its final https URL", se.Status), Err: err}
		case se.Status == http.StatusTooManyRequests, se.Status == http.StatusRequestTimeout, se.Status >= 500:
			return unreachable(fmt.Sprintf("Grafana is not available (%d)", se.Status)+suffix(msg), err)
		default:
			return &connector.Error{Kind: connector.KindInvalidQuery, Message: fmt.Sprintf("Grafana rejected the query (%d)", se.Status) + suffix(msg), Err: err}
		}
	}
	return unreachable("could not reach Grafana", err)
}

func (c *Connector) evidence(req connector.Request, data []map[string]any, q connector.DataQuality) connector.Evidence {
	if data == nil {
		data = []map[string]any{}
	}
	return connector.Evidence{
		Source:      connector.Source{Platform: platform, Signal: req.Signal},
		Query:       req.Query,
		Window:      req.Window,
		Data:        data,
		Quality:     q,
		CollectedAt: c.now(),
	}
}

func (c *Connector) logCall(op, signal string, started time.Time, records int, err error) {
	outcome := "ok"
	switch {
	case err == nil:
	case connector.KindOf(err) != "":
		outcome = string(connector.KindOf(err))
	default:
		outcome = "canceled"
	}
	c.logger.Info("grafana call", "op", op, "signal", signal, "outcome", outcome,
		"records", records, "duration", c.now().Sub(started))
}

func withDefaults(l connector.Limits) connector.Limits {
	if l.MaxRecords <= 0 {
		l.MaxRecords = DefaultMaxRecords
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultMaxBytes
	}
	if l.Timeout <= 0 {
		l.Timeout = DefaultTimeout
	}
	return l
}

// datasource is a Grafana data source as the listing reports it.
type datasource struct {
	UID       string `json:"uid"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	IsDefault bool   `json:"isDefault"`
}

// pick chooses the data source of a type: the default one, else the first by
// name.
func pick(sources []datasource, dsType string) (datasource, bool) {
	var found []datasource
	for _, s := range sources {
		if s.Type == dsType {
			found = append(found, s)
		}
	}
	if len(found) == 0 {
		return datasource{}, false
	}
	for _, s := range found {
		if s.IsDefault {
			return s, true
		}
	}
	slices.SortFunc(found, func(a, b datasource) int { return cmp.Compare(a.Name, b.Name) })
	return found[0], true
}

func listSupported(sources []datasource) []map[string]any {
	var out []map[string]any
	for _, s := range sources {
		if s.Type == typePrometheus || s.Type == typeLoki {
			out = append(out, map[string]any{"name": s.Name, "type": s.Type, "uid": s.UID, "default": s.IsDefault})
		}
	}
	return out
}

func dsTypeName(t string) string {
	if t == typeLoki {
		return "Loki"
	}
	return "Prometheus"
}

// statusError is a non-200 answer from Grafana.
type statusError struct {
	Status     int
	Msg        string
	RetryAfter time.Duration
}

func (e *statusError) Error() string { return fmt.Sprintf("grafana answered %d: %s", e.Status, e.Msg) }

// isQueryError reports a rejection of the query itself.
func (e *statusError) isQueryError() bool {
	return e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity
}

func retryAfter(err error) time.Duration {
	var se *statusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// client makes the GET requests of one call.
type client struct {
	http  *http.Client
	base  string
	token string
}

func (g *client) get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	target := g.base + path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, invalid("could not build the request: " + err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agent-ai-support")
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		se := &statusError{Status: resp.StatusCode, Msg: messageOf(body)}
		if secs, perr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); perr == nil && secs > 0 {
			se.RetryAfter = time.Duration(secs) * time.Second
		}
		return nil, se
	}
	if len(body) > maxResponseBytes {
		return nil, &connector.Error{Kind: connector.KindInvalidQuery, Message: "the result is too large: narrow the query or the window"}
	}
	return body, nil
}

func (g *client) datasources(ctx context.Context) ([]datasource, error) {
	body, err := g.get(ctx, "/api/datasources", nil)
	if err != nil {
		return nil, err
	}
	var out []datasource
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &connector.Error{Kind: connector.KindMisconfigured, Message: "the URL did not answer like Grafana: check it", Err: err}
	}
	return out, nil
}

func proxyPath(ds datasource, suffix string) string {
	return "/api/datasources/proxy/uid/" + url.PathEscape(ds.UID) + suffix
}

// parse asks the data source to parse a query without running it, where the
// data source has a way to: Loki formats it, Prometheus can only evaluate it.
func (g *client) parse(ctx context.Context, ds datasource, query string, now time.Time) error {
	if ds.Type == typeLoki {
		_, err := g.get(ctx, proxyPath(ds, "/loki/api/v1/format_query"), url.Values{"query": {query}})
		return err
	}
	_, err := g.get(ctx, proxyPath(ds, "/api/v1/query"), url.Values{
		"query": {query}, "time": {strconv.FormatInt(now.Unix(), 10)}, "limit": {"1"},
	})
	return err
}

// stepFor spreads the window over at most maxPoints points.
func stepFor(w connector.Window) time.Duration {
	step := time.Duration(math.Ceil(w.End.Sub(w.Start).Seconds()/maxPoints)) * time.Second
	return max(step, minStep)
}

// promResponse is the envelope Prometheus and Loki share.
type promResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
		Stats      struct {
			Summary struct {
				Bytes int64 `json:"totalBytesProcessed"`
				Lines int64 `json:"totalLinesProcessed"`
			} `json:"summary"`
		} `json:"stats"`
	} `json:"data"`
	Warnings []string `json:"warnings"`
}

type matrixSeries struct {
	Metric map[string]string `json:"metric"`
	Values [][]any           `json:"values"`
}

type logStream struct {
	Stream map[string]string `json:"stream"`
	Values [][]string        `json:"values"`
}

func (g *client) promRange(ctx context.Context, ds datasource, req connector.Request, lim connector.Limits) ([]map[string]any, connector.DataQuality, error) {
	body, err := g.get(ctx, proxyPath(ds, "/api/v1/query_range"), url.Values{
		"query": {req.Query},
		"start": {strconv.FormatInt(req.Window.Start.Unix(), 10)},
		"end":   {strconv.FormatInt(req.Window.End.Unix(), 10)},
		"step":  {strconv.FormatInt(int64(stepFor(req.Window).Seconds()), 10)},
	})
	if err != nil {
		return nil, connector.DataQuality{}, err
	}
	return decodeResult(body, lim)
}

func (g *client) lokiRange(ctx context.Context, ds datasource, req connector.Request, lim connector.Limits) ([]map[string]any, connector.DataQuality, error) {
	body, err := g.get(ctx, proxyPath(ds, "/loki/api/v1/query_range"), url.Values{
		"query":     {req.Query},
		"start":     {strconv.FormatInt(req.Window.Start.UnixNano(), 10)},
		"end":       {strconv.FormatInt(req.Window.End.UnixNano(), 10)},
		"limit":     {strconv.FormatInt(lim.MaxRecords, 10)},
		"direction": {"backward"},
		"step":      {strconv.FormatInt(int64(stepFor(req.Window).Seconds()), 10)},
	})
	if err != nil {
		return nil, connector.DataQuality{}, err
	}
	return decodeResult(body, lim)
}

// budget enforces the record and size limits while records are added.
type budget struct {
	records, bytes int64
	lim            connector.Limits
	truncated      bool
}

// add reports whether the record fits; the first one that does not marks the
// result truncated.
func (b *budget) add(size int) bool {
	if b.records >= b.lim.MaxRecords || b.bytes+int64(size) > b.lim.MaxBytes {
		b.truncated = true
		return false
	}
	b.records++
	b.bytes += int64(size)
	return true
}

func decodeResult(body []byte, lim connector.Limits) ([]map[string]any, connector.DataQuality, error) {
	var resp promResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, connector.DataQuality{}, badResult(err)
	}
	if resp.Status != "" && resp.Status != "success" {
		return nil, connector.DataQuality{}, &connector.Error{Kind: connector.KindInvalidQuery, Message: "the data source failed the query" + suffix(resp.Error)}
	}
	q := connector.DataQuality{
		ScannedBytes:   resp.Data.Stats.Summary.Bytes,
		ScannedRecords: resp.Data.Stats.Summary.Lines,
	}
	for _, w := range resp.Warnings {
		q.Notifications = append(q.Notifications, connector.Notification{Severity: "WARNING", Type: "GRAFANA_WARNING", Message: w})
	}

	b := &budget{lim: lim}
	var data []map[string]any
	switch resp.Data.ResultType {
	case "matrix":
		var series []matrixSeries
		if err := json.Unmarshal(resp.Data.Result, &series); err != nil {
			return nil, q, badResult(err)
		}
		data = matrixRecords(series, b)
	case "streams":
		var streams []logStream
		if err := json.Unmarshal(resp.Data.Result, &streams); err != nil {
			return nil, q, badResult(err)
		}
		data = streamRecords(streams, b)
	default:
		return nil, q, &connector.Error{Kind: connector.KindInvalidQuery, Message: fmt.Sprintf("the query returned a %q result, which is not supported: use a range or log query", resp.Data.ResultType)}
	}
	// Loki cuts a log query at the record limit it was given, which is a cut too.
	q.Truncated = b.truncated || (resp.Data.ResultType == "streams" && int64(len(data)) >= lim.MaxRecords)
	return data, q, nil
}

func badResult(err error) error {
	return &connector.Error{Kind: connector.KindInvalidQuery, Message: "the data source answer could not be read", Err: err}
}

func matrixRecords(series []matrixSeries, b *budget) []map[string]any {
	var out []map[string]any
	for _, s := range series {
		for _, v := range s.Values {
			if len(v) != 2 {
				continue
			}
			ts, _ := v[0].(float64)
			raw, _ := v[1].(string)
			if !b.add(len(raw) + labelsSize(s.Metric) + 40) {
				return out
			}
			out = append(out, map[string]any{
				"labels":    s.Metric,
				"timestamp": time.Unix(int64(ts), int64((ts-math.Floor(ts))*1e9)).UTC().Format(time.RFC3339Nano),
				"value":     number(raw),
			})
		}
	}
	return out
}

func streamRecords(streams []logStream, b *budget) []map[string]any {
	type entry struct {
		ts     int64
		labels map[string]string
		line   string
	}
	var entries []entry
	for _, s := range streams {
		for _, v := range s.Values {
			if len(v) != 2 {
				continue
			}
			ns, err := strconv.ParseInt(v[0], 10, 64)
			if err != nil {
				continue
			}
			entries = append(entries, entry{ns, s.Stream, v[1]})
		}
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return cmp.Compare(b.ts, a.ts) })
	var out []map[string]any
	for _, e := range entries {
		line := cutLine(e.line)
		if !b.add(len(line) + labelsSize(e.labels) + 40) {
			break
		}
		out = append(out, map[string]any{
			"labels":    e.labels,
			"timestamp": time.Unix(0, e.ts).UTC().Format(time.RFC3339Nano),
			"line":      line,
		})
	}
	return out
}

// number returns the sample as a float, or as the text Prometheus sent when
// it is NaN or infinite, which JSON cannot carry.
func number(s string) any {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return s
	}
	return f
}

func labelsSize(l map[string]string) int {
	n := 0
	for k, v := range l {
		n += len(k) + len(v)
	}
	return n
}

func cutLine(s string) string {
	if r := []rune(s); len(r) > MaxLineLen {
		return string(r[:MaxLineLen]) + "…"
	}
	return s
}

// messageOf extracts the error text of an answer: the "error" or "message"
// field of a JSON body, or the body itself.
func messageOf(body []byte) string {
	var j struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &j) == nil {
		if s, ok := j.Error.(string); ok && s != "" {
			return s
		}
		if j.Message != "" {
			return j.Message
		}
	}
	s := strings.TrimSpace(string(body))
	if strings.HasPrefix(s, "<") {
		return ""
	}
	return s
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func invalid(msg string) error {
	return &connector.Error{Kind: connector.KindInvalidRequest, Message: msg}
}

func unreachable(msg string, err error) error {
	return &connector.Error{Kind: connector.KindUnreachable, Message: msg, Err: err}
}

func suffix(msg string) string {
	if msg == "" {
		return ""
	}
	if len(msg) > maxMessageLen {
		msg = msg[:maxMessageLen] + "..."
	}
	return ": " + msg
}

func redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "[REDACTED]")
}
