package investigation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/health"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

// Signal names of the Evidence this package collects from Grafana. The
// Dynatrace names are those of the application health signals.
const (
	signalErrorLogRate = "error_log_rate"
	signalErrorLogs    = "error_logs"
	signalAvailability = "availability"
)

const (
	// maxStoredRecords bounds the records kept in one piece of Evidence.
	maxStoredRecords  = 500
	grafanaLogRecords = 100
	queryTimeout      = 30 * time.Second
	minStep           = 15 * time.Second
	grafanaPoints     = 240
)

// platforms is the order in which Integrations are read and reported.
var platforms = []catalog.Platform{catalog.PlatformDynatrace, catalog.PlatformGrafana}

// target is what the collectors read.
type target struct {
	userID   string
	app      catalog.Application
	env      catalog.Environment
	window   connector.Window
	baseline connector.Window
}

// platformResult is what one Integration provided. unusable holds the reason
// when it provided no Evidence at all.
type platformResult struct {
	platform catalog.Platform
	evidence []Evidence
	flags    []QualityFlag
	unusable string
	kind     connector.Kind
}

// collect reads every configured Integration in parallel (ADR-0004): one that
// fails costs coverage, never the Investigation.
func (s *Service) collect(ctx context.Context, t target) []platformResult {
	results := make([]platformResult, len(platforms))
	var wg sync.WaitGroup
	for i, p := range platforms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = s.collectPlatform(ctx, p, t)
		}()
	}
	wg.Wait()
	return results
}

func (s *Service) collectPlatform(ctx context.Context, p catalog.Platform, t target) platformResult {
	res := platformResult{platform: p}
	conn, ok := s.connectors[p]
	if !ok {
		return unusable(res, FlagIntegrationNotConfigured, "no connector for "+string(p))
	}
	resolved, err := s.catalog.ResolveCredentials(ctx, t.userID, t.app.ID, t.env.ID, p)
	switch {
	case errors.Is(err, identity.ErrNotFound):
		return unusable(res, FlagIntegrationNotConfigured, "no "+string(p)+" integration is configured for this environment")
	case errors.Is(err, catalog.ErrIntegrationUnavailable):
		return unusable(res, FlagIntegrationUnavailable, "the integration is not active or its credentials cannot be read")
	case err != nil:
		return unusable(res, FlagIntegrationUnavailable, "the integration could not be resolved")
	}

	var evidence []Evidence
	var flags []QualityFlag
	switch p {
	case catalog.PlatformDynatrace:
		evidence, flags, err = s.collectDynatrace(ctx, conn, resolved, t)
	default:
		evidence, flags, err = s.collectGrafana(ctx, conn, resolved, t)
	}
	if err != nil {
		res.kind = connector.KindOf(err)
		return unusable(res, FlagIntegrationUnavailable, errorText(err))
	}
	for i := range evidence {
		evidence[i].ID = uuid.NewString()
		evidence[i].IntegrationID = resolved.IntegrationID
	}
	res.evidence, res.flags = evidence, flags
	return res
}

func unusable(res platformResult, code, reason string) platformResult {
	res.unusable = reason
	res.flags = append(res.flags, QualityFlag{Code: code, Message: fmt.Sprintf("%s: %s", res.platform, reason)})
	return res
}

// errorText is what a user may read about a failed read: the connector's own
// message, which never carries credentials, or a fixed text.
func errorText(err error) string {
	var ce *connector.Error
	switch {
	case errors.As(err, &ce):
		return string(ce.Kind) + ": " + ce.Message
	case errors.Is(err, context.DeadlineExceeded):
		return "the read ran out of time"
	}
	return "the platform could not be read"
}

func (s *Service) collectDynatrace(ctx context.Context, conn connector.Connector, r catalog.Resolved, t target) ([]Evidence, []QualityFlag, error) {
	if r.ManagementZone == "" {
		return nil, nil, &connector.Error{Kind: connector.KindInvalidRequest,
			Message: "the integration has no management zone scope: ask an ADMIN to set one"}
	}
	signals, err := health.DynatraceSignals(ctx, conn, r.Credentials, r.ManagementZone, t.window, t.baseline, s.now)
	if err != nil {
		return nil, nil, err
	}
	var evidence []Evidence
	var flags []QualityFlag
	for _, sig := range signals {
		if sig.Status == health.SignalUnavailable {
			flags = append(flags, QualityFlag{Code: FlagSignalUnavailable,
				Message: fmt.Sprintf("dynatrace %s unavailable: %s", sig.Name, sig.Reason)})
			continue
		}
		if sig.Status == health.SignalUnknown || sig.Status == health.SignalNotCorrelated {
			flags = append(flags, QualityFlag{Code: FlagInsufficientEvidence,
				Message: fmt.Sprintf("dynatrace %s: %s", sig.Name, sig.Reason)})
		}
		evidence = append(evidence, evidenceOfSignal(sig, t.window))
	}
	return evidence, flags, nil
}

// evidenceOfSignal turns a judged application health signal into Evidence. Its
// one record holds the verdict and the summary figures the rules used.
func evidenceOfSignal(sig health.Signal, window connector.Window) Evidence {
	ev := Evidence{Platform: string(catalog.PlatformDynatrace), Signal: sig.Name, Window: window}
	var queries []string
	for i, e := range sig.Evidence {
		queries = append(queries, e.Query)
		if i == 0 {
			ev.Window = e.Window
		}
		ev.Quality.Sampled = ev.Quality.Sampled || e.Sampled
		ev.Quality.Truncated = ev.Quality.Truncated || e.Truncated
		if e.SamplingRatio > ev.Quality.SamplingRatio {
			ev.Quality.SamplingRatio = e.SamplingRatio
		}
		ev.Quality.Approximations = appendUnique(ev.Quality.Approximations, e.Approximations...)
		ev.Quality.Notifications = appendUnique(ev.Quality.Notifications, e.Notifications...)
		ev.Quality.ScannedRecords += e.ScannedRecords
		ev.Quality.ScannedBytes += e.ScannedBytes
		if e.CollectedAt.After(ev.CollectedAt) {
			ev.CollectedAt = e.CollectedAt
		}
	}
	ev.Query = strings.Join(queries, "\n")
	ev.Data = []map[string]any{{"status": string(sig.Status), "reason": sig.Reason, "summary": sig.Data}}
	return ev
}

func appendUnique(dst []string, add ...string) []string {
	for _, a := range add {
		if !slices.Contains(dst, a) {
			dst = append(dst, a)
		}
	}
	return dst
}

// grafanaRequest is one curated query against Grafana.
type grafanaRequest struct {
	signal  string // name of the Evidence
	kind    string // connector signal: logs or metrics
	query   string
	records int64
}

// nameRegex turns an Application name into a case-insensitive regular
// expression that matches its words in order, separated by anything: the
// convention that lets "Checkout API" find the stream labelled checkout-api.
func nameRegex(name string) (string, bool) {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	if len(words) == 0 {
		return "", false
	}
	return "(?i).*" + strings.Join(words, ".*") + ".*", true
}

// errorFilter is the LogQL line filter for error-level lines.
const errorFilter = `|~ "(?i)error|exception|fatal|panic"`

func (s *Service) grafanaRequests(appName string, window connector.Window) ([]grafanaRequest, error) {
	re, ok := nameRegex(appName)
	if !ok {
		return nil, &connector.Error{Kind: connector.KindInvalidRequest,
			Message: "the application name has no letters or digits to select its Grafana streams with"}
	}
	step := max(window.End.Sub(window.Start)/grafanaPoints, minStep).Round(time.Second)
	logSel := fmt.Sprintf(`{%s=~%q}`, s.grafanaLogLabel, re)
	return []grafanaRequest{
		{
			signal:  signalErrorLogRate,
			kind:    "logs",
			query:   fmt.Sprintf(`sum(count_over_time(%s %s [%ds]))`, logSel, errorFilter, int(step.Seconds())),
			records: maxStoredRecords,
		},
		{
			signal:  signalErrorLogs,
			kind:    "logs",
			query:   fmt.Sprintf(`%s %s`, logSel, errorFilter),
			records: grafanaLogRecords,
		},
		{
			signal:  signalAvailability,
			kind:    "metrics",
			query:   fmt.Sprintf(`up{%s=~%q}`, s.grafanaMetricLabel, re),
			records: maxStoredRecords,
		},
	}, nil
}

func (s *Service) collectGrafana(ctx context.Context, conn connector.Connector, r catalog.Resolved, t target) ([]Evidence, []QualityFlag, error) {
	requests, err := s.grafanaRequests(t.app.Name, t.window)
	if err != nil {
		return nil, nil, err
	}
	evs := make([]Evidence, len(requests))
	errs := make([]error, len(requests))
	var wg sync.WaitGroup
	for i, rq := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev, err := conn.Query(ctx, r.Credentials, connector.Request{
				Signal: rq.kind, Query: rq.query, Window: t.window,
				Limits: connector.Limits{MaxRecords: rq.records, Timeout: queryTimeout},
			})
			if err != nil {
				errs[i] = err
				return
			}
			evs[i] = evidenceOfQuery(rq.signal, ev)
		}()
	}
	wg.Wait()

	var evidence []Evidence
	var flags []QualityFlag
	var first error
	for i, rq := range requests {
		if errs[i] != nil {
			if first == nil {
				first = errs[i]
			}
			flags = append(flags, QualityFlag{Code: FlagSignalUnavailable,
				Message: fmt.Sprintf("grafana %s unavailable: %s", rq.signal, errorText(errs[i]))})
			continue
		}
		evidence = append(evidence, evs[i])
	}
	if len(evidence) == 0 {
		return nil, nil, first
	}
	return evidence, flags, nil
}

// evidenceOfQuery normalizes a connector result into Evidence: records are
// bounded and the text in them is masked, because it comes from log lines.
func evidenceOfQuery(signal string, ev connector.Evidence) Evidence {
	out := Evidence{
		Platform: ev.Source.Platform, Signal: signal, Query: ev.Query, Window: ev.Window, CollectedAt: ev.CollectedAt,
		Quality: EvidenceQuality{
			Sampled: ev.Quality.Sampled, SamplingRatio: ev.Quality.SamplingRatio, Truncated: ev.Quality.Truncated,
			Approximations: ev.Quality.Approximations, ScannedRecords: ev.Quality.ScannedRecords, ScannedBytes: ev.Quality.ScannedBytes,
		},
	}
	for _, n := range ev.Quality.Notifications {
		out.Quality.Notifications = append(out.Quality.Notifications, health.Redact(n.Message))
	}
	records := ev.Data
	if len(records) > maxStoredRecords {
		out.Quality.Truncated = true
		out.Quality.Approximations = append(out.Quality.Approximations,
			fmt.Sprintf("kept the first %d of %d records", maxStoredRecords, len(records)))
		records = records[:maxStoredRecords]
	}
	out.Data = make([]map[string]any, len(records))
	for i, rec := range records {
		out.Data[i] = maskRecord(rec)
	}
	return out
}

// maskRecord masks the text fields of a record that carry log content.
func maskRecord(rec map[string]any) map[string]any {
	masked := make(map[string]any, len(rec))
	for k, v := range rec {
		if s, ok := v.(string); ok && k == "line" {
			v = health.Redact(s)
		}
		masked[k] = v
	}
	return masked
}

// qualityFlags reports sampled or truncated Evidence, one flag per platform
// signal, so a reader knows which figures may be missing data.
func qualityFlags(evidence []Evidence) []QualityFlag {
	var flags []QualityFlag
	for _, e := range evidence {
		name := e.Platform + " " + e.Signal
		if e.Quality.Sampled {
			flags = append(flags, QualityFlag{Code: FlagSampledData, Message: name + " is sampled"})
		}
		if e.Quality.Truncated {
			flags = append(flags, QualityFlag{Code: FlagTruncatedData, Message: name + " was truncated"})
		}
	}
	return flags
}

func sortFlags(flags []QualityFlag) {
	sort.SliceStable(flags, func(i, j int) bool { return flags[i].Code < flags[j].Code })
}

// floatOf reads a number from a record value; Grafana keeps NaN and infinity
// as text.
func floatOf(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}
