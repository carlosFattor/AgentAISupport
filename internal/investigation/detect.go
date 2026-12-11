package investigation

import (
	"fmt"
	"sort"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
)

// Finding types.
const (
	FindingOpenProblem          = "open_problem"
	FindingErrorRateIncrease    = "error_rate_increase"
	FindingLatencyIncrease      = "latency_increase"
	FindingFailedSpans          = "failed_spans"
	FindingErrorLogs            = "error_logs"
	FindingErrorLogRateIncrease = "error_log_rate_increase"
	FindingTargetDown           = "target_down"
)

// Thresholds of the rules, in one place like those of application health.
const (
	// minErrorLines is how many error lines make a burst worth a Finding.
	minErrorLines = 10
	// risingFactor is how many times larger the last third of the window must
	// be than the first for the error rate to count as rising.
	risingFactor = 3.0

	baseConfidenceUnhealthy = 85
	baseConfidenceDegraded  = 70
	sampledPenalty          = 20
	truncatedPenalty        = 10
	minConfidence           = 10
)

// detect applies the fixed rules to the Evidence. It never judges: a Finding
// says what was observed and points at the Evidence it comes from. The same
// Evidence always gives the same Findings, in the same order.
func detect(evidence []Evidence, window connector.Window, newID func() string) []Finding {
	var findings []Finding
	add := func(typ, desc string, services []string, base int, supporting ...Evidence) {
		f := Finding{ID: newID(), Type: typ, Description: desc, Services: services, Window: window, Confidence: base}
		for _, e := range supporting {
			f.EvidenceIDs = append(f.EvidenceIDs, e.ID)
			if e.Quality.Sampled {
				f.Confidence -= sampledPenalty
			}
			if e.Quality.Truncated {
				f.Confidence -= truncatedPenalty
			}
		}
		f.Confidence = max(f.Confidence, minConfidence)
		findings = append(findings, f)
	}

	byKey := map[string]Evidence{}
	for _, e := range evidence {
		byKey[e.Platform+"/"+e.Signal] = e
	}
	for _, e := range evidence {
		switch e.Platform {
		case string(catalog.PlatformDynatrace):
			if typ, desc, services, base, ok := dynatraceFinding(e); ok {
				add(typ, desc, services, base, e)
			}
		case string(catalog.PlatformGrafana):
			switch e.Signal {
			case signalErrorLogRate:
				if typ, desc, base, ok := errorLogRateFinding(e); ok {
					supporting := []Evidence{e}
					if lines, ok := byKey[string(catalog.PlatformGrafana)+"/"+signalErrorLogs]; ok {
						supporting = append(supporting, lines)
					}
					add(typ, desc, nil, base, supporting...)
				}
			case signalAvailability:
				if desc, ok := targetDownFinding(e); ok {
					add(FindingTargetDown, desc, nil, baseConfidenceUnhealthy, e)
				}
			}
		}
	}
	return findings
}

var dynatraceFindingTypes = map[string]string{
	"problems":     FindingOpenProblem,
	"failure_rate": FindingErrorRateIncrease,
	"latency":      FindingLatencyIncrease,
	"failed_spans": FindingFailedSpans,
	"error_logs":   FindingErrorLogs,
}

// dynatraceFinding turns a degraded or unhealthy application health signal
// into a Finding.
func dynatraceFinding(e Evidence) (typ, desc string, services []string, base int, ok bool) {
	typ, known := dynatraceFindingTypes[e.Signal]
	if !known || len(e.Data) == 0 {
		return "", "", nil, 0, false
	}
	status, _ := e.Data[0]["status"].(string)
	switch status {
	case "unhealthy":
		base = baseConfidenceUnhealthy
	case "degraded":
		base = baseConfidenceDegraded
	default:
		return "", "", nil, 0, false
	}
	desc, _ = e.Data[0]["reason"].(string)
	summary, _ := e.Data[0]["summary"].(map[string]any)
	return typ, desc, servicesIn(summary), base, true
}

// servicesIn lists the service names a signal summary points at.
func servicesIn(summary map[string]any) []string {
	var names []string
	seen := map[string]bool{}
	for _, key := range []string{"worst_services", "regressed_services", "by_service"} {
		for _, item := range recordsOf(summary[key]) {
			if name, _ := item["service"].(string); name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

// errorLogRateFinding judges the error line counts over time: a burst of
// lines is a Finding, and a clear rise inside the window is a stronger one.
func errorLogRateFinding(e Evidence) (typ, desc string, base int, ok bool) {
	series := valuesByTime(e.Data)
	var total float64
	for _, v := range series {
		total += v
	}
	if total < minErrorLines {
		return "", "", 0, false
	}
	third := len(series) / 3
	if third > 0 {
		var first, last float64
		for _, v := range series[:third] {
			first += v
		}
		for _, v := range series[len(series)-third:] {
			last += v
		}
		if last >= risingFactor*max(first, 1) {
			return FindingErrorLogRateIncrease,
				fmt.Sprintf("%.0f error log lines in the window, %.0f in its first third and %.0f in its last", total, first, last),
				baseConfidenceUnhealthy, true
		}
	}
	return FindingErrorLogs, fmt.Sprintf("%.0f error log lines in the window", total), baseConfidenceDegraded, true
}

// valuesByTime returns the values of a matrix result ordered by timestamp,
// adding up the series that share a timestamp.
func valuesByTime(records []map[string]any) []float64 {
	sums := map[string]float64{}
	for _, rec := range records {
		ts, _ := rec["timestamp"].(string)
		if v, ok := floatOf(rec["value"]); ok {
			sums[ts] += v
		}
	}
	keys := make([]string, 0, len(sums))
	for k := range sums {
		keys = append(keys, k)
	}
	sort.Strings(keys) // RFC 3339 timestamps in one zone sort by time
	out := make([]float64, len(keys))
	for i, k := range keys {
		out[i] = sums[k]
	}
	return out
}

// targetDownFinding reports scrape targets of the application that were down
// at some point of the window.
func targetDownFinding(e Evidence) (string, bool) {
	down := map[string]bool{}
	for _, rec := range e.Data {
		if v, ok := floatOf(rec["value"]); ok && v == 0 {
			down[labelOf(rec["labels"], "instance")] = true
		}
	}
	if len(down) == 0 {
		return "", false
	}
	return fmt.Sprintf("%d scrape target(s) of the application reported down during the window", len(down)), true
}

// recordsOf reads a list of records, whether built in memory or decoded from JSON.
func recordsOf(v any) []map[string]any {
	switch x := v.(type) {
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, e := range x {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func labelOf(labels any, name string) string {
	switch l := labels.(type) {
	case map[string]string:
		return l[name]
	case map[string]any:
		s, _ := l[name].(string)
		return s
	}
	return ""
}
