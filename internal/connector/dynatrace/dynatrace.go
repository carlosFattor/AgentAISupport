// Package dynatrace is the Connector for Dynatrace (Grail tenants): it runs
// DQL through the Dynatrace Query API with a read-only platform token and
// turns the result into Evidence. Only the query package of the Dynatrace SDK
// is used, which keeps every call a read.
package dynatrace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dynatrace/dtctl/sdk/api/query"
	"github.com/Dynatrace/dtctl/sdk/httpclient"
	"github.com/Dynatrace/dtctl/sdk/urls"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
)

const platform = "dynatrace"

// Defaults applied to zero Limits.
const (
	DefaultMaxRecords      int64   = 1000
	DefaultMaxBytes        int64   = 1 << 20
	DefaultScanLimitGBytes float64 = 10
	DefaultTimeout                 = time.Minute
)

const (
	defaultRetryWait = time.Second
	maxRetryWait     = 30 * time.Second
	maxMessageLen    = 300
)

var _ connector.Connector = (*Connector)(nil)

// Connector queries Dynatrace. It is stateless and safe for concurrent use.
type Connector struct {
	logger        *slog.Logger
	now           func() time.Time
	retryWait     time.Duration
	allowInsecure bool
}

// Option configures a Connector.
type Option func(*Connector)

// WithLogger sets the logger. Calls are logged with duration and outcome,
// never with credentials or result data.
func WithLogger(l *slog.Logger) Option { return func(c *Connector) { c.logger = l } }

// WithClock sets the time source used to validate windows and stamp Evidence.
func WithClock(now func() time.Time) Option { return func(c *Connector) { c.now = now } }

// WithRetryWait sets the pause before the single retry. A Retry-After header
// from Dynatrace takes precedence when it is longer.
func WithRetryWait(d time.Duration) Option { return func(c *Connector) { c.retryWait = d } }

// WithInsecureURLs disables the Dynatrace host and HTTPS checks on the
// environment URL. It exists so tests can point the connector at a local fake;
// production code must not use it.
func WithInsecureURLs() Option { return func(c *Connector) { c.allowInsecure = true } }

// New returns a Connector.
func New(opts ...Option) *Connector {
	c := &Connector{
		logger:    slog.New(slog.DiscardHandler),
		now:       time.Now,
		retryWait: defaultRetryWait,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Query implements connector.Connector.
func (c *Connector) Query(ctx context.Context, creds connector.Credentials, req connector.Request) (connector.Evidence, error) {
	started := c.now()
	ev, err := c.query(ctx, creds, req)
	c.logCall("query", req.Signal, started, len(ev.Data), err)
	return ev, err
}

// Verify implements connector.Connector.
func (c *Connector) Verify(ctx context.Context, creds connector.Credentials, dql string) error {
	started := c.now()
	err := c.verify(ctx, creds, dql)
	c.logCall("verify", "", started, 0, err)
	return err
}

// Validate implements connector.Connector.
func (c *Connector) Validate(creds connector.Credentials) error {
	if _, err := c.baseURL(creds); err != nil {
		return invalid(err.Error())
	}
	if strings.TrimSpace(creds.Token) == "" {
		return invalid("token is empty")
	}
	return nil
}

func (c *Connector) query(ctx context.Context, creds connector.Credentials, req connector.Request) (connector.Evidence, error) {
	if strings.TrimSpace(req.Query) == "" {
		return connector.Evidence{}, invalid("query is empty")
	}
	if err := req.Window.Validate(c.now()); err != nil {
		return connector.Evidence{}, invalid(err.Error())
	}
	lim := withDefaults(req.Limits)

	var resp *query.Response
	err := c.run(ctx, creds, lim.Timeout, func(ctx context.Context, h *query.Handler) error {
		var err error
		resp, err = h.ExecuteAndPoll(ctx, query.ExecuteRequest{
			Query:                  req.Query,
			MaxResultRecords:       lim.MaxRecords,
			MaxResultBytes:         lim.MaxBytes,
			DefaultScanLimitGbytes: lim.ScanLimitGBytes,
			DefaultSamplingRatio:   lim.SamplingRatio,
			DefaultTimeframeStart:  req.Window.Start.UTC().Format(time.RFC3339),
			DefaultTimeframeEnd:    req.Window.End.UTC().Format(time.RFC3339),
		}, nil)
		return err
	})
	if err != nil {
		return connector.Evidence{}, err
	}
	return c.evidence(req, lim, resp), nil
}

func (c *Connector) verify(ctx context.Context, creds connector.Credentials, dql string) error {
	if strings.TrimSpace(dql) == "" {
		return invalid("query is empty")
	}
	var res *query.VerifyResponse
	err := c.run(ctx, creds, DefaultTimeout, func(ctx context.Context, h *query.Handler) error {
		var err error
		res, err = h.Verify(ctx, query.VerifyRequest{Query: dql})
		return err
	})
	if err != nil {
		return err
	}
	if res.Valid {
		return nil
	}
	msg := "query is not valid"
	for _, n := range res.Notifications {
		if strings.EqualFold(n.Severity, "ERROR") && n.Message != "" {
			msg = n.Message
			break
		}
	}
	return &connector.Error{Kind: connector.KindInvalidQuery, Message: redact(msg, creds.Token)}
}

// run executes op with a deadline and retries it once when the failure looks
// transient. The retry is ours rather than the SDK's because the SDK never
// resends a POST after a 5xx, and a query is a safe read.
func (c *Connector) run(ctx context.Context, creds connector.Credentials, timeout time.Duration, op func(context.Context, *query.Handler) error) error {
	base, err := c.baseURL(creds)
	if err != nil {
		return invalid(err.Error())
	}
	if creds.Token == "" {
		return invalid("token is empty")
	}

	ra := &retryAfterTransport{base: http.DefaultTransport}
	client, err := httpclient.New(base,
		httpclient.WithToken(creds.Token),
		httpclient.WithRetry(0, 0, 0),
		httpclient.WithTimeout(timeout),
		httpclient.WithTransport(ra),
		httpclient.WithUserAgent("agent-ai-support"),
	)
	if err != nil {
		return invalid(err.Error())
	}
	handler := query.NewHandler(client)

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var last error
	for attempt := 0; attempt < 2; attempt++ {
		ra.reset()
		err := op(cctx, handler)
		if err == nil {
			return nil
		}
		last = c.classify(ctx, cctx, err, creds.Token)
		var ce *connector.Error
		if !errors.As(last, &ce) || ce.Kind != connector.KindUnreachable || attempt == 1 {
			return last
		}
		wait := max(c.retryWait, ra.wait())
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

func (c *Connector) baseURL(creds connector.Credentials) (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(creds.URL), "/")
	if raw == "" {
		return "", errors.New("environment URL is empty")
	}
	if c.allowInsecure {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", errors.New("environment URL is not a valid URL")
		}
		return raw, nil
	}
	if problems := urls.Check(raw); len(problems) > 0 {
		return "", fmt.Errorf("environment URL is not a Grail tenant URL: %s", problems[0].Message)
	}
	if err := urls.IsDynatraceEnvironmentOrigin(raw); err != nil {
		return "", fmt.Errorf("environment URL is not valid: %w", err)
	}
	if !strings.Contains(urls.Host(raw), ".apps.") {
		return "", errors.New("environment URL must be a Grail tenant URL such as https://<environment-id>.apps.dynatrace.com")
	}
	return raw, nil
}

// classify turns a failure into a *connector.Error, or into the context error
// when the caller itself cancelled.
func (c *Connector) classify(parent, call context.Context, err error, token string) error {
	if errors.Is(parent.Err(), context.Canceled) {
		return parent.Err()
	}
	if call.Err() != nil || isTimeout(err) {
		return &connector.Error{Kind: connector.KindTimeout, Message: "the Dynatrace query ran out of time", Err: err}
	}

	var se *query.StateError
	if errors.As(err, &se) {
		switch se.State {
		case query.StateResultGone:
			return unreachable("the query result expired before it was read", err)
		default:
			return &connector.Error{Kind: connector.KindInvalidQuery, Message: "the query ended in state " + se.State, Err: err}
		}
	}

	if status, msg, ok := statusOf(err); ok {
		msg = redact(msg, token)
		switch {
		case status == http.StatusUnauthorized:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "Dynatrace rejected the token (401): it is invalid or expired", Err: err}
		case status == http.StatusForbidden:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "the token lacks a permission this query needs (403)" + suffix(msg), Err: err}
		case status == http.StatusNotFound:
			return &connector.Error{Kind: connector.KindMisconfigured, Message: "the Dynatrace query API was not found (404): check the environment URL", Err: err}
		case status == http.StatusTooManyRequests, status == http.StatusRequestTimeout, status >= 500:
			return unreachable(fmt.Sprintf("Dynatrace is not available (%d)", status), err)
		default:
			return &connector.Error{Kind: connector.KindInvalidQuery, Message: fmt.Sprintf("Dynatrace rejected the query (%d)", status) + suffix(msg), Err: err}
		}
	}
	return unreachable("could not reach Dynatrace", err)
}

func (c *Connector) evidence(req connector.Request, lim connector.Limits, resp *query.Response) connector.Evidence {
	q := connector.DataQuality{SamplingRatio: lim.SamplingRatio}
	if md := resp.GetMetadata(); md != nil {
		q.Sampled = md.Sampled
		q.ScannedRecords = md.ScannedRecords
		q.ScannedBytes = md.ScannedBytes
		q.Approximations = []string(md.Approximations)
		for _, n := range md.Notifications {
			q.Notifications = append(q.Notifications, connector.Notification{Severity: n.Severity, Type: n.NotificationType, Message: n.Message})
		}
	}
	data := resp.GetRecords()
	q.Truncated = int64(len(data)) >= lim.MaxRecords || limitNotified(q.Notifications)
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
	c.logger.Info("dynatrace call", "op", op, "signal", signal, "outcome", outcome,
		"records", records, "duration", c.now().Sub(started))
}

func withDefaults(l connector.Limits) connector.Limits {
	if l.MaxRecords <= 0 {
		l.MaxRecords = DefaultMaxRecords
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultMaxBytes
	}
	if l.ScanLimitGBytes <= 0 {
		l.ScanLimitGBytes = DefaultScanLimitGBytes
	}
	if l.Timeout <= 0 {
		l.Timeout = DefaultTimeout
	}
	return l
}

// limitNotified reports a notification saying the platform cut the result or
// the scan short.
func limitNotified(ns []connector.Notification) bool {
	for _, n := range ns {
		t := strings.ToUpper(n.Type)
		if strings.Contains(t, "LIMIT") || strings.Contains(t, "TRUNC") {
			return true
		}
	}
	return false
}

func statusOf(err error) (status int, msg string, ok bool) {
	var qe *query.QueryError
	if errors.As(err, &qe) {
		msg = qe.Message
		if qe.Detail != "" && qe.Detail != qe.Message {
			msg += ": " + qe.Detail
		}
		return qe.StatusCode, msg, true
	}
	var ae *httpclient.APIError
	if errors.As(err, &ae) {
		return ae.StatusCode, ae.Message, true
	}
	return 0, "", false
}

func isTimeout(err error) bool {
	var te *httpclient.TimeoutError
	if errors.As(err, &te) || errors.Is(err, context.DeadlineExceeded) {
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

// retryAfterTransport remembers the Retry-After of the last throttling or
// unavailable response so the retry can honor it.
type retryAfterTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	d    time.Duration
}

func (t *retryAfterTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
		if secs, perr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); perr == nil && secs > 0 {
			t.mu.Lock()
			t.d = time.Duration(secs) * time.Second
			t.mu.Unlock()
		}
	}
	return resp, err
}

func (t *retryAfterTransport) reset() {
	t.mu.Lock()
	t.d = 0
	t.mu.Unlock()
}

func (t *retryAfterTransport) wait() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.d
}
