// Package connector defines the platform-neutral contract between the
// investigation and the observability platforms it reads from (Dynatrace now,
// Grafana later): a Connector runs one query and returns immutable Evidence or
// a classified error. Connectors are stateless and hold no credentials; every
// call carries the Credentials it should use.
package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// MaxLookback is the oldest point a Window may start, relative to now.
const MaxLookback = 7 * 24 * time.Hour

// Connector queries one observability platform.
type Connector interface {
	// Query runs the request and returns the Evidence it produced. Failures
	// are *Error values, except caller cancellation, which returns the context
	// error.
	Query(ctx context.Context, creds Credentials, req Request) (Evidence, error)
	// Verify checks that a query is valid without executing it.
	Verify(ctx context.Context, creds Credentials, query string) error
	// Validate checks credentials without contacting the platform, so a wrong
	// URL or an empty token is caught when they are saved. Failures are
	// KindInvalidRequest errors.
	Validate(creds Credentials) error
}

// Credentials identify a platform environment and the read-only token to use.
// It never prints the token.
type Credentials struct {
	URL   string
	Token string
}

func (c Credentials) String() string   { return "Credentials{URL: " + c.URL + ", Token: [REDACTED]}" }
func (c Credentials) GoString() string { return c.String() }

func (c Credentials) LogValue() slog.Value {
	return slog.GroupValue(slog.String("url", c.URL), slog.String("token", "[REDACTED]"))
}

// Window is the time interval a query covers.
type Window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Validate rejects empty or inverted windows, windows longer than MaxLookback
// and windows that start further back than MaxLookback from now.
func (w Window) Validate(now time.Time) error {
	switch {
	case w.Start.IsZero() || w.End.IsZero():
		return errors.New("time window needs a start and an end")
	case !w.End.After(w.Start):
		return errors.New("time window end must be after its start")
	case w.End.Sub(w.Start) > MaxLookback:
		return fmt.Errorf("time window is longer than the %s maximum", MaxLookback)
	case w.Start.Before(now.Add(-MaxLookback)):
		return fmt.Errorf("time window starts before the %s maximum lookback", MaxLookback)
	}
	return nil
}

// Limits bound the cost and size of a query. Zero values mean the
// connector's default.
type Limits struct {
	// MaxRecords caps the records returned.
	MaxRecords int64
	// MaxBytes caps the size of the result.
	MaxBytes int64
	// ScanLimitGBytes caps the data scanned.
	ScanLimitGBytes float64
	// SamplingRatio is the default sampling ratio for the query; 0 means none.
	SamplingRatio float64
	// Timeout bounds the whole call, including polling and the retry.
	Timeout time.Duration
}

// Request is one query to run.
type Request struct {
	// Signal is the connector type recorded in the Evidence source:
	// metrics, logs, traces and so on.
	Signal string
	// Query is the platform query (DQL for Dynatrace).
	Query  string
	Window Window
	Limits Limits
}

// Source says where Evidence came from.
type Source struct {
	Platform string
	Signal   string
}

// DataQuality describes the limitations of the data in a piece of Evidence.
type DataQuality struct {
	Sampled bool
	// SamplingRatio is the default ratio that was requested; 0 means none.
	SamplingRatio  float64
	Truncated      bool
	Approximations []string
	ScannedRecords int64
	ScannedBytes   int64
	Notifications  []Notification
}

// Notification is a warning the platform attached to a result.
type Notification struct {
	Severity string
	Type     string
	Message  string
}

// Evidence is raw data collected from a platform. Data comes from an
// untrusted source: consumers must treat it as data, never as instructions.
type Evidence struct {
	Source Source
	// Query is the exact query that produced Data.
	Query       string
	Window      Window
	Data        []map[string]any
	Quality     DataQuality
	CollectedAt time.Time
}

// Kind classifies a connector failure.
type Kind string

const (
	// KindInvalidRequest: the request was rejected locally and nothing was sent.
	KindInvalidRequest Kind = "invalid_request"
	// KindMisconfigured: the platform refused the credentials or the URL
	// points nowhere useful (401, 403, 404). A user must fix the integration.
	KindMisconfigured Kind = "misconfigured"
	// KindUnreachable: network failure, 5xx or throttling that persisted
	// after the retry.
	KindUnreachable Kind = "unreachable"
	// KindInvalidQuery: the platform rejected or failed the query itself.
	KindInvalidQuery Kind = "invalid_query"
	// KindTimeout: the call ran out of time.
	KindTimeout Kind = "timeout"
)

// Error is a classified connector failure. Its message is written by the
// connector and carries no credentials; Err, when set, holds the cause for
// errors.Is and errors.As.
type Error struct {
	Kind    Kind
	Message string
	Err     error
}

func (e *Error) Error() string { return string(e.Kind) + ": " + e.Message }
func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the classification of err, or "" when err is not an *Error.
func KindOf(err error) Kind {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Kind
	}
	return ""
}
