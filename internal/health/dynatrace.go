package health

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/dql"
)

// Signal names.
const (
	signalScope       = "scope"
	signalProblems    = "problems"
	signalFailureRate = "failure_rate"
)

const (
	maxServices   = 200
	maxProblems   = 500
	worstServices = 5
	listedItems   = 20
	queryTimeout  = 20 * time.Second
)

// problemLookback is how far back open problems are searched: a problem that
// started before the window is still open and still counts.
const problemLookback = connector.MaxLookback - time.Hour

// dynatraceSignals holds the curated DQL for the signals of a management zone
// and turns its results into Signals. Everything interpolated into a query is
// built through the dql package.
type dynatraceSignals struct {
	conn  connector.Connector
	creds connector.Credentials
	zone  string
	now   func() time.Time

	services   map[string]string // service id to name
	serviceIDs []string
	scopeIDs   map[string]bool // services and their process groups
}

func newDynatraceSignals(conn connector.Connector, creds connector.Credentials, zone string, now func() time.Time) *dynatraceSignals {
	return &dynatraceSignals{conn: conn, creds: creds, zone: zone, now: now, services: map[string]string{}, scopeIDs: map[string]bool{}}
}

// collect resolves the scope and reads every signal in parallel. It returns an
// error when the scope cannot be read, or when no signal could be read at all.
func (d *dynatraceSignals) collect(ctx context.Context, win, baseline connector.Window) ([]Signal, error) {
	scope, err := d.readScope(ctx, win)
	if err != nil {
		return nil, d.fatal(ctx, err)
	}
	if len(d.serviceIDs) == 0 {
		return []Signal{scope}, nil
	}

	readers := []func(context.Context) Signal{
		func(ctx context.Context) Signal { return d.problems(ctx) },
		func(ctx context.Context) Signal { return d.failureRate(ctx, win) },
	}
	signals := make([]Signal, len(readers))
	var wg sync.WaitGroup
	for i, read := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			signals[i] = read(ctx)
		}()
	}
	wg.Wait()

	if err := ctx.Err(); errors.Is(err, context.Canceled) {
		return nil, err
	}
	if countStatus(signals, SignalUnavailable) == len(signals) {
		return nil, &connector.Error{Kind: signals[0].Failure, Message: "no signal could be read: " + signals[0].Reason}
	}
	return append([]Signal{scope}, signals...), nil
}

// fatal turns an error that makes the whole check impossible into what the
// caller gets: the connector's classified error, or the context error when
// the caller went away.
func (d *dynatraceSignals) fatal(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	var ce *connector.Error
	if errors.As(err, &ce) {
		return ce
	}
	return &connector.Error{Kind: connector.KindUnreachable, Message: "could not read the scope from Dynatrace", Err: err}
}

func (d *dynatraceSignals) query(ctx context.Context, signal, q string, window connector.Window, limits connector.Limits) (connector.Evidence, error) {
	if limits.MaxRecords == 0 {
		limits.MaxRecords = 1000
	}
	limits.Timeout = queryTimeout
	return d.conn.Query(ctx, d.creds, connector.Request{Signal: signal, Query: q, Window: window, Limits: limits})
}

func (d *dynatraceSignals) readScope(ctx context.Context, win connector.Window) (Signal, error) {
	q := "fetch dt.entity.service | filter in(" + dql.String(d.zone) + ", managementZones)" +
		" | fieldsAdd pg = runs_on[dt.entity.process_group] | fields id, entity.name, pg | limit " + fmt.Sprint(maxServices)
	ev, err := d.query(ctx, signalScope, q, win, connector.Limits{MaxRecords: maxServices})
	if err != nil {
		return Signal{}, err
	}
	sig := Signal{Name: signalScope, Status: SignalHealthy, Data: map[string]any{}, Evidence: []Evidence{evidenceOf(ev, signalScope)}}
	for _, rec := range ev.Data {
		id := str(rec["id"])
		if id == "" {
			continue
		}
		d.services[id] = str(rec["entity.name"])
		d.serviceIDs = append(d.serviceIDs, id)
		d.scopeIDs[id] = true
		for _, pg := range strs(rec["pg"]) {
			d.scopeIDs[pg] = true
		}
	}
	sig.Data["management_zone"] = d.zone
	sig.Data["services"] = len(d.serviceIDs)
	if ev.Quality.Truncated {
		sig.Reason = fmt.Sprintf("the scope has more than %d services; only the first are examined", maxServices)
	}
	if len(d.serviceIDs) == 0 {
		sig.Status, sig.Reason = SignalUnknown, "the management zone matches no services"
	}
	return sig, nil
}

func (d *dynatraceSignals) problems(ctx context.Context) Signal {
	now := d.now()
	window := connector.Window{Start: now.Add(-problemLookback), End: now}
	q := "fetch dt.davis.problems | filter event.status == \"ACTIVE\"" +
		" | fields display_id, event.category, event.name, event.start, affected_entity_ids, affected_entity_names, dt.entity.process_group" +
		" | limit " + fmt.Sprint(maxProblems)
	ev, err := d.query(ctx, signalProblems, q, window, connector.Limits{MaxRecords: maxProblems})
	if err != nil {
		return unavailable(signalProblems, err)
	}

	sig := Signal{Name: signalProblems, Status: SignalHealthy, Reason: "no open problem affects the scope",
		Data: map[string]any{}, Evidence: []Evidence{evidenceOf(ev, signalProblems)}}
	var listed []map[string]any
	for _, rec := range ev.Data {
		if !d.affects(rec) {
			continue
		}
		category := strings.ToUpper(str(rec["event.category"]))
		status := SignalDegraded
		if category == "ERROR" || category == "AVAILABILITY" {
			status = SignalUnhealthy
		}
		if rank(status) > rank(sig.Status) {
			sig.Status = status
			sig.Reason = fmt.Sprintf("open %s problem %s: %s", strings.ToLower(category), str(rec["display_id"]), str(rec["event.name"]))
		}
		listed = append(listed, map[string]any{
			"id": str(rec["display_id"]), "name": str(rec["event.name"]), "category": category,
			"started_at": str(rec["event.start"]), "affected": strs(rec["affected_entity_names"]),
		})
	}
	sig.Data["open"] = len(listed)
	if len(listed) > listedItems {
		listed = listed[:listedItems]
	}
	sig.Data["problems"] = listed
	return sig
}

// affects reports whether a problem touches a service of the scope or its
// process group. A problem's own management zone is not used: it is not
// reliably set, while its entity links are.
func (d *dynatraceSignals) affects(rec map[string]any) bool {
	for _, id := range strs(rec["affected_entity_ids"]) {
		if d.scopeIDs[id] {
			return true
		}
	}
	for _, id := range strs(rec["dt.entity.process_group"]) {
		if d.scopeIDs[id] {
			return true
		}
	}
	return false
}

func (d *dynatraceSignals) failureRate(ctx context.Context, win connector.Window) Signal {
	ids, err := dql.EntityIDs(d.serviceIDs)
	if err != nil {
		return unavailable(signalFailureRate, &connector.Error{Kind: connector.KindInvalidRequest, Message: err.Error()})
	}
	q := "timeseries total = sum(dt.service.request.count), failed = sum(dt.service.request.failure_count)," +
		" by: {dt.entity.service}, filter: {in(dt.entity.service, " + ids + ")}, interval: " + intervalFor(win)
	ev, err := d.query(ctx, signalFailureRate, q, win, connector.Limits{MaxRecords: maxServices})
	if err != nil {
		return unavailable(signalFailureRate, err)
	}

	sig := Signal{Name: signalFailureRate, Data: map[string]any{}, Evidence: []Evidence{evidenceOf(ev, signalFailureRate)}}
	type row struct {
		id            string
		total, failed float64
	}
	var rows []row
	var total, failed float64
	for _, rec := range ev.Data {
		r := row{id: str(rec["dt.entity.service"]), total: sum(rec["total"]), failed: sum(rec["failed"])}
		rows = append(rows, r)
		total += r.total
		failed += r.failed
	}

	status, enough := failureRateStatus(total, failed)
	reason := fmt.Sprintf("%.2f%% of %.0f requests failed", pct(failed, total), total)
	if !enough {
		reason = fmt.Sprintf("only %.0f requests in the window: not enough to judge", total)
	}
	var worst []map[string]any
	sort.Slice(rows, func(i, j int) bool { return pct(rows[i].failed, rows[i].total) > pct(rows[j].failed, rows[j].total) })
	for _, r := range rows {
		if r.failed == 0 || len(worst) == worstServices {
			continue
		}
		worst = append(worst, map[string]any{"service_id": r.id, "service": d.services[r.id],
			"requests": r.total, "failed": r.failed, "failure_rate": pct(r.failed, r.total) / 100})
		// A service must not hide behind the average of the scope.
		if s, ok := failureRateStatus(r.total, r.failed); ok && rank(s) > rank(status) {
			status = s
			reason = fmt.Sprintf("%.2f%% of %.0f requests to %s failed", pct(r.failed, r.total), r.total, d.services[r.id])
		}
	}
	sig.Status, sig.Reason = status, reason
	sig.Data["requests"] = total
	sig.Data["failed"] = failed
	sig.Data["failure_rate"] = pct(failed, total) / 100
	sig.Data["worst_services"] = worst
	return sig
}

func pct(part, whole float64) float64 {
	if whole == 0 {
		return 0
	}
	return part / whole * 100
}

// intervalFor picks a timeseries interval that gives about 24 points.
func intervalFor(w connector.Window) string {
	minutes := int((w.End.Sub(w.Start) + 23*time.Minute) / (24 * time.Minute))
	return fmt.Sprintf("%dm", max(minutes, 1))
}

func unavailable(name string, err error) Signal {
	kind, msg := connector.KindUnreachable, "the platform could not be read"
	var ce *connector.Error
	if errors.As(err, &ce) {
		kind, msg = ce.Kind, ce.Message
	}
	return Signal{Name: name, Status: SignalUnavailable, Reason: msg, Failure: kind, Data: map[string]any{}, Evidence: []Evidence{}}
}

func evidenceOf(ev connector.Evidence, signal string) Evidence {
	out := Evidence{
		Platform: ev.Source.Platform, Signal: signal, Query: ev.Query, Window: ev.Window,
		Sampled: ev.Quality.Sampled, SamplingRatio: ev.Quality.SamplingRatio, Truncated: ev.Quality.Truncated,
		Approximations: ev.Quality.Approximations, ScannedRecords: ev.Quality.ScannedRecords,
		ScannedBytes: ev.Quality.ScannedBytes, CollectedAt: ev.CollectedAt,
	}
	for _, n := range ev.Quality.Notifications {
		out.Notifications = append(out.Notifications, n.Message)
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// strs reads a value that Dynatrace returns as a string or an array of them.
func strs(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return x
	}
	return nil
}

// sum adds up a timeseries array, skipping gaps (null entries).
func sum(v any) float64 {
	var total float64
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			total += num(e)
		}
	case []float64:
		for _, e := range x {
			total += e
		}
	default:
		total = num(v)
	}
	return total
}

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}
