// Package health answers whether an Application Environment is healthy by
// reading the signals of its observability platform through a Connector and
// applying fixed rules. There is no LLM here: the same data always gives the
// same answer, and every answer carries the Evidence behind it.
package health

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
)

// Bounds of the window a caller may ask about.
const (
	DefaultWindow = time.Hour
	MinWindow     = 5 * time.Minute
	MaxWindow     = 24 * time.Hour
)

// overallTimeout bounds one health check, whatever the platform does.
const overallTimeout = 30 * time.Second

// Status is the overall health of an Application Environment.
type Status string

const (
	StatusHealthy   Status = "healthy"
	StatusDegraded  Status = "degraded"
	StatusUnhealthy Status = "unhealthy"
	// StatusUnknown means there was not enough data to tell. It is never
	// reported as healthy.
	StatusUnknown Status = "unknown"
)

// SignalStatus is the verdict of one signal.
type SignalStatus string

const (
	SignalHealthy   SignalStatus = "healthy"
	SignalDegraded  SignalStatus = "degraded"
	SignalUnhealthy SignalStatus = "unhealthy"
	// SignalUnknown: read, but not enough data to judge.
	SignalUnknown SignalStatus = "unknown"
	// SignalUnavailable: the platform could not be read for this signal.
	SignalUnavailable SignalStatus = "unavailable"
	// SignalNotCorrelated: data exists but cannot be tied to the scope.
	SignalNotCorrelated SignalStatus = "not_correlated"
)

// Evidence describes one query behind a signal: what was asked, when, and how
// complete the answer is. It carries no result rows.
type Evidence struct {
	Platform       string           `json:"platform"`
	Signal         string           `json:"signal"`
	Query          string           `json:"query"`
	Window         connector.Window `json:"window"`
	Sampled        bool             `json:"sampled"`
	SamplingRatio  float64          `json:"sampling_ratio,omitempty"`
	Truncated      bool             `json:"truncated"`
	Approximations []string         `json:"approximations,omitempty"`
	ScannedRecords int64            `json:"scanned_records"`
	ScannedBytes   int64            `json:"scanned_bytes"`
	CollectedAt    time.Time        `json:"collected_at"`
	Notifications  []string         `json:"notifications,omitempty"`
}

// Signal is one kind of evidence (problems, failure rate, ...) and what the
// rules concluded from it.
type Signal struct {
	Name   string       `json:"name"`
	Status SignalStatus `json:"status"`
	// Reason says which rule decided the status, or why there is none.
	Reason string `json:"reason"`
	// Confidence is "reduced" when the evidence is sampled or truncated, so the
	// verdict may be missing data; otherwise "high".
	Confidence string `json:"confidence"`
	// Failure is the connector's classification when the signal is unavailable.
	Failure  connector.Kind `json:"failure,omitempty"`
	Data     map[string]any `json:"data"`
	Evidence []Evidence     `json:"evidence"`
}

// Result is the answer to a health check.
type Result struct {
	Status        Status           `json:"status"`
	DrivenBy      string           `json:"driven_by,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	ApplicationID string           `json:"application_id"`
	EnvironmentID string           `json:"environment_id"`
	IntegrationID string           `json:"integration_id"`
	Window        connector.Window `json:"window"`
	Baseline      connector.Window `json:"baseline"`
	EvaluatedAt   time.Time        `json:"evaluated_at"`
	Signals       []Signal         `json:"signals"`
}

// Request is a health check asked by a user.
type Request struct {
	ApplicationID string
	// EnvironmentID may be empty when the application has one environment.
	EnvironmentID string
	// Window defaults to DefaultWindow.
	Window time.Duration
}

// Catalog is what the health check needs from the application catalog. Both
// operations authorize the caller.
type Catalog interface {
	ResolveEnvironment(ctx context.Context, userID, applicationID, environmentID string) (catalog.Environment, error)
	ResolveCredentials(ctx context.Context, userID, applicationID, environmentID string, platform catalog.Platform) (catalog.Resolved, error)
}

// Service runs health checks.
type Service struct {
	catalog    Catalog
	connectors map[catalog.Platform]connector.Connector
	now        func() time.Time
	log        *slog.Logger
}

// NewService builds a Service. Connectors are keyed by platform; only
// Dynatrace has signals for now.
func NewService(c Catalog, connectors map[catalog.Platform]connector.Connector, now func() time.Time, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{catalog: c, connectors: connectors, now: now, log: log}
}

// Check reads the signals of an application environment for a user and
// applies the rules. A signal the platform cannot provide is marked
// unavailable and the rest are still returned; when the scope itself cannot be
// read the connector's classified error is returned.
func (s *Service) Check(ctx context.Context, userID string, req Request) (Result, error) {
	started := s.now()
	res, err := s.check(ctx, userID, req)
	attrs := []any{"application_id", req.ApplicationID, "environment_id", res.EnvironmentID, "duration", s.now().Sub(started)}
	switch {
	case err == nil:
		s.log.Info("application health", append(attrs, "status", string(res.Status),
			"signals_available", len(res.Signals)-countStatus(res.Signals, SignalUnavailable),
			"signals_unavailable", countStatus(res.Signals, SignalUnavailable))...)
	case connector.KindOf(err) != "":
		s.log.Warn("application health failed", append(attrs, "outcome", string(connector.KindOf(err)))...)
	default:
		s.log.Info("application health refused", append(attrs, "reason", err.Error())...)
	}
	return res, err
}

func (s *Service) check(ctx context.Context, userID string, req Request) (Result, error) {
	window := req.Window
	if window == 0 {
		window = DefaultWindow
	}
	if window < MinWindow || window > MaxWindow {
		return Result{}, catalog.Invalid(fmt.Sprintf("window must be between %d minutes and %d hours", int(MinWindow.Minutes()), int(MaxWindow.Hours())))
	}
	env, err := s.catalog.ResolveEnvironment(ctx, userID, req.ApplicationID, req.EnvironmentID)
	if err != nil {
		return Result{}, err
	}
	resolved, err := s.catalog.ResolveCredentials(ctx, userID, req.ApplicationID, env.ID, catalog.PlatformDynatrace)
	if err != nil {
		return Result{}, err
	}
	if resolved.ManagementZone == "" {
		return Result{}, catalog.Conflict("the integration has no scope: ask an ADMIN to set a management zone")
	}
	conn, ok := s.connectors[resolved.Platform]
	if !ok {
		return Result{}, catalog.Invalid("platform " + string(resolved.Platform) + " has no health signals")
	}

	started := s.now()
	ctx, cancel := context.WithTimeout(ctx, overallTimeout)
	defer cancel()

	win := connector.Window{Start: started.Add(-window), End: started}
	baseline := connector.Window{Start: win.Start.Add(-window), End: win.Start}
	result := Result{
		ApplicationID: req.ApplicationID,
		EnvironmentID: env.ID,
		IntegrationID: resolved.IntegrationID,
		Window:        win,
		Baseline:      baseline,
		EvaluatedAt:   started,
	}

	signals, err := DynatraceSignals(ctx, conn, resolved.Credentials, resolved.ManagementZone, win, baseline, s.now)
	if err != nil {
		return Result{}, err
	}
	result.Signals = signals
	result.Status, result.DrivenBy, result.Reason = decide(signals)
	return result, nil
}

// DynatraceSignals reads the signals of a management zone for a window and
// the baseline it is compared with, in parallel, and judges each with the
// fixed rules. A signal the platform cannot provide is marked unavailable;
// the error is the connector's classified error when the scope cannot be read
// or no signal could be read at all. Callers authorize the request and resolve
// the credentials themselves.
func DynatraceSignals(ctx context.Context, conn connector.Connector, creds connector.Credentials, zone string, win, baseline connector.Window, now func() time.Time) ([]Signal, error) {
	signals, err := newDynatraceSignals(conn, creds, zone, now).collect(ctx, win, baseline)
	if err != nil {
		return nil, err
	}
	for i := range signals {
		signals[i].Confidence = confidenceOf(signals[i])
	}
	return signals, nil
}

func confidenceOf(s Signal) string {
	for _, ev := range s.Evidence {
		if ev.Sampled || ev.Truncated {
			return "reduced"
		}
	}
	return "high"
}

func countStatus(signals []Signal, status SignalStatus) int {
	n := 0
	for _, s := range signals {
		if s.Status == status {
			n++
		}
	}
	return n
}
