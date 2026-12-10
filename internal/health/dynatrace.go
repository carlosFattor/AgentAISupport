package health

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	signalLatency     = "latency"
	signalFailedSpans = "failed_spans"
	signalErrorLogs   = "error_logs"
)

const (
	maxServices  = 200
	maxProblems  = 500
	topN         = 5
	listedItems  = 20
	queryTimeout = 20 * time.Second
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
		func(ctx context.Context) Signal { return d.latency(ctx, win, baseline) },
		func(ctx context.Context) Signal { return d.failedSpans(ctx, win) },
		func(ctx context.Context) Signal { return d.errorLogs(ctx, win) },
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
		d.services[id] = clean(str(rec["entity.name"]))
		d.serviceIDs = append(d.serviceIDs, id)
		d.scopeIDs[id] = true
		for _, pg := range strs(rec["pg"]) {
			d.scopeIDs[pg] = true
		}
	}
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
			sig.Reason = fmt.Sprintf("open %s problem %s: %s", strings.ToLower(clean(category)), clean(str(rec["display_id"])), clean(str(rec["event.name"])))
		}
		var affected []string
		for _, name := range strs(rec["affected_entity_names"]) {
			affected = append(affected, clean(name))
		}
		listed = append(listed, map[string]any{
			"id": clean(str(rec["display_id"])), "name": clean(str(rec["event.name"])), "category": clean(category),
			"started_at": clean(str(rec["event.start"])), "affected": affected,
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
	// Only services with enough traffic are ranked: a handful of requests says
	// nothing, and must not crowd out a busy service. Every one of them is
	// judged, so none hides behind the average of the scope.
	var judged []row
	for _, r := range rows {
		if r.failed > 0 && r.total >= minRequests {
			judged = append(judged, r)
		}
	}
	sort.Slice(judged, func(i, j int) bool {
		return pct(judged[i].failed, judged[i].total) > pct(judged[j].failed, judged[j].total)
	})
	var worst []map[string]any
	for _, r := range judged {
		if s, _ := failureRateStatus(r.total, r.failed); rank(s) > rank(status) {
			status = s
			reason = fmt.Sprintf("%.2f%% of %.0f requests to %s failed", pct(r.failed, r.total), r.total, d.services[r.id])
		}
		if len(worst) < topN {
			worst = append(worst, map[string]any{"service_id": r.id, "service": d.services[r.id],
				"requests": r.total, "failed": r.failed, "failure_rate": round(pct(r.failed, r.total)/100, 6)})
		}
	}
	sig.Status, sig.Reason = status, reason
	sig.Data["requests"] = total
	sig.Data["failed"] = failed
	sig.Data["failure_rate"] = round(pct(failed, total)/100, 6)
	sig.Data["worst_services"] = worst
	return sig
}

func round(v float64, places int) float64 {
	p := math.Pow10(places)
	return math.Round(v*p) / p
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
		out.Notifications = append(out.Notifications, clean(n.Message))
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

// p95Stat is the response time of a set of requests over a window.
type p95Stat struct {
	requests float64
	// micros is the request-weighted mean of the per-interval p95, in
	// microseconds as Dynatrace reports response time.
	micros float64
}

// weighted combines per-interval p95 values weighted by their request counts.
// A p95 of p95s is an approximation, and the signal says so.
func weighted(counts, p95s any) p95Stat {
	cs, ps := aligned(counts, p95s)
	var stat p95Stat
	var weightedSum float64
	for i := range cs {
		stat.requests += cs[i]
		weightedSum += cs[i] * ps[i]
	}
	if stat.requests > 0 {
		stat.micros = weightedSum / stat.requests
	}
	return stat
}

// aligned returns the points where both series have a value.
func aligned(a, b any) (xs, ys []float64) {
	av, _ := a.([]any)
	bv, _ := b.([]any)
	for i := 0; i < len(av) && i < len(bv); i++ {
		if av[i] == nil || bv[i] == nil {
			continue
		}
		xs, ys = append(xs, num(av[i])), append(ys, num(bv[i]))
	}
	return xs, ys
}

func (d *dynatraceSignals) latencyQuery(ids string, w connector.Window) string {
	return "timeseries total = sum(dt.service.request.count), p95 = percentile(dt.service.request.response_time, 95)," +
		" by: {dt.entity.service}, filter: {in(dt.entity.service, " + ids + ")}, interval: " + intervalFor(w)
}

func (d *dynatraceSignals) latency(ctx context.Context, win, baseline connector.Window) Signal {
	ids, err := dql.EntityIDs(d.serviceIDs)
	if err != nil {
		return unavailable(signalLatency, &connector.Error{Kind: connector.KindInvalidRequest, Message: err.Error()})
	}
	windows := [2]connector.Window{win, baseline}
	var evs [2]connector.Evidence
	var errs [2]error
	var wg sync.WaitGroup
	for i := range windows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evs[i], errs[i] = d.query(ctx, signalLatency, d.latencyQuery(ids, windows[i]), windows[i], connector.Limits{MaxRecords: maxServices})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return unavailable(signalLatency, err)
		}
	}

	sig := Signal{Name: signalLatency, Data: map[string]any{
		"method": "request-weighted mean of the p95 of each interval",
	}, Evidence: []Evidence{evidenceOf(evs[0], signalLatency), evidenceOf(evs[1], signalLatency)}}

	perService := func(ev connector.Evidence) map[string]p95Stat {
		out := map[string]p95Stat{}
		for _, rec := range ev.Data {
			out[str(rec["dt.entity.service"])] = weighted(rec["total"], rec["p95"])
		}
		return out
	}
	cur, base := perService(evs[0]), perService(evs[1])
	total := func(m map[string]p95Stat) p95Stat {
		var all p95Stat
		var weightedSum float64
		for _, s := range m {
			all.requests += s.requests
			weightedSum += s.requests * s.micros
		}
		if all.requests > 0 {
			all.micros = weightedSum / all.requests
		}
		return all
	}
	c, b := total(cur), total(base)
	sig.Data["requests"], sig.Data["baseline_requests"] = c.requests, b.requests
	sig.Data["p95_ms"], sig.Data["baseline_p95_ms"] = round(c.micros/1000, 1), round(b.micros/1000, 1)

	if c.requests < minRequests || b.requests < minRequests {
		sig.Status = SignalUnknown
		sig.Reason = "not enough requests in the window or its baseline to compare response times"
		return sig
	}
	sig.Status, sig.Reason = SignalHealthy, fmt.Sprintf("p95 %.0f ms against %.0f ms in the preceding window", c.micros/1000, b.micros/1000)
	sig.Data["ratio"] = round(c.micros/b.micros, 2)
	if b.micros > 0 && c.micros >= latencyRegression*b.micros {
		sig.Status = SignalDegraded
		sig.Reason = fmt.Sprintf("p95 is %.1fx the preceding window (%.0f ms against %.0f ms)", c.micros/b.micros, c.micros/1000, b.micros/1000)
	}

	var regressed []map[string]any
	for id, cs := range cur {
		bs, ok := base[id]
		if !ok || cs.requests < minRequests || bs.requests < minRequests || bs.micros <= 0 || cs.micros < latencyRegression*bs.micros {
			continue
		}
		regressed = append(regressed, map[string]any{"service_id": id, "service": d.services[id],
			"p95_ms": round(cs.micros/1000, 1), "baseline_p95_ms": round(bs.micros/1000, 1), "ratio": round(cs.micros/bs.micros, 2)})
	}
	sort.Slice(regressed, func(i, j int) bool { return regressed[i]["ratio"].(float64) > regressed[j]["ratio"].(float64) })
	if len(regressed) > topN {
		regressed = regressed[:topN]
	}
	if len(regressed) > 0 {
		sig.Data["regressed_services"] = regressed
		if sig.Status != SignalDegraded {
			sig.Status = SignalDegraded
			sig.Reason = fmt.Sprintf("p95 of %s is %.1fx the preceding window", regressed[0]["service"], regressed[0]["ratio"])
		}
	}
	return sig
}

func (d *dynatraceSignals) failedSpans(ctx context.Context, win connector.Window) Signal {
	ids, err := dql.EntityIDs(d.serviceIDs)
	if err != nil {
		return unavailable(signalFailedSpans, &connector.Error{Kind: connector.KindInvalidRequest, Message: err.Error()})
	}
	failed := "fetch spans | filter in(dt.entity.service, " + ids + ") and request.is_failed == true"
	counts := failed + " | summarize failed = count(), by: {dt.entity.service}"
	exceptions := failed + " | expand span.events | filter span.events[span_event.name] == \"exception\"" +
		" | summarize n = count(), by: {type = span.events[exception.type]} | sort n desc | limit 5"

	var cev, xev connector.Evidence
	var cerr, xerr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cev, cerr = d.query(ctx, signalFailedSpans, counts, win, connector.Limits{MaxRecords: maxServices})
	}()
	go func() {
		defer wg.Done()
		xev, xerr = d.query(ctx, signalFailedSpans, exceptions, win, connector.Limits{MaxRecords: 5})
	}()
	wg.Wait()
	if cerr != nil {
		return unavailable(signalFailedSpans, cerr)
	}

	sig := Signal{Name: signalFailedSpans, Status: SignalHealthy, Data: map[string]any{}, Evidence: []Evidence{evidenceOf(cev, signalFailedSpans)}}
	type row struct {
		id     string
		failed float64
	}
	var rows []row
	var total float64
	for _, rec := range cev.Data {
		r := row{id: str(rec["dt.entity.service"]), failed: num(rec["failed"])}
		rows = append(rows, r)
		total += r.failed
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].failed > rows[j].failed })
	var byService []map[string]any
	for _, r := range rows {
		if r.failed > 0 && len(byService) < topN {
			byService = append(byService, map[string]any{"service_id": r.id, "service": d.services[r.id], "failed": r.failed})
		}
	}
	sig.Data["failed"], sig.Data["by_service"] = total, byService
	sig.Reason = fmt.Sprintf("%.0f failed spans in the window", total)
	if total >= errorCountDegraded {
		sig.Status = SignalDegraded
	}

	if xerr != nil {
		sig.Data["top_exceptions_unavailable"] = true
	} else {
		sig.Evidence = append(sig.Evidence, evidenceOf(xev, signalFailedSpans))
		var top []map[string]any
		for _, rec := range xev.Data {
			top = append(top, map[string]any{"type": clean(str(rec["type"])), "count": num(rec["n"])})
		}
		sig.Data["top_exceptions"] = top
	}
	return sig
}

func (d *dynatraceSignals) errorLogs(ctx context.Context, win connector.Window) Signal {
	ids, err := dql.EntityIDs(d.serviceIDs)
	if err != nil {
		return unavailable(signalErrorLogs, &connector.Error{Kind: connector.KindInvalidRequest, Message: err.Error()})
	}
	// Logs do not carry the service id. They are tied to the scope through the
	// workload instances that served the scope's requests.
	podQuery := "fetch spans | filter in(dt.entity.service, " + ids + ")" +
		" | summarize n = count(), by: {dt.entity.cloud_application_instance} | limit " + fmt.Sprint(maxServices)
	pods, err := d.query(ctx, signalErrorLogs, podQuery, win, connector.Limits{MaxRecords: maxServices})
	if err != nil {
		return unavailable(signalErrorLogs, err)
	}
	// Only well-formed ids are used: a value from the tenant is never pasted
	// into a query as it is.
	var instances []string
	for _, rec := range pods.Data {
		if id := str(rec["dt.entity.cloud_application_instance"]); dql.IsEntityID(id) {
			instances = append(instances, id)
		}
	}
	if len(instances) == 0 {
		return Signal{Name: signalErrorLogs, Status: SignalNotCorrelated,
			Reason: "no workload instance could be tied to the scope's services in the window, so logs are not read",
			Data:   map[string]any{}, Evidence: []Evidence{evidenceOf(pods, signalErrorLogs)}}
	}

	instanceIDs, err := dql.EntityIDs(instances)
	if err != nil {
		return unavailable(signalErrorLogs, &connector.Error{Kind: connector.KindInvalidRequest, Message: err.Error()})
	}
	base := "fetch logs | filter in(dt.entity.cloud_application_instance, " + instanceIDs + ") and in(loglevel, \"ERROR\", \"FATAL\", \"SEVERE\")"
	var cev, sev connector.Evidence
	var cerr, serr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cev, cerr = d.query(ctx, signalErrorLogs, base+" | summarize n = count(), by: {loglevel}", win, connector.Limits{MaxRecords: 10})
	}()
	go func() {
		defer wg.Done()
		sev, serr = d.query(ctx, signalErrorLogs, base+" | fields content | limit 200", win, connector.Limits{MaxRecords: 200})
	}()
	wg.Wait()
	if cerr != nil {
		return unavailable(signalErrorLogs, cerr)
	}

	sig := Signal{Name: signalErrorLogs, Status: SignalHealthy, Data: map[string]any{},
		Evidence: []Evidence{evidenceOf(pods, signalErrorLogs), evidenceOf(cev, signalErrorLogs)}}
	var total float64
	byLevel := map[string]float64{}
	for _, rec := range cev.Data {
		n := num(rec["n"])
		byLevel[str(rec["loglevel"])] += n
		total += n
	}
	sig.Data["errors"], sig.Data["by_level"], sig.Data["instances"] = total, byLevel, len(instances)
	sig.Reason = fmt.Sprintf("%.0f error-level log lines in the window", total)
	if total >= errorCountDegraded {
		sig.Status = SignalDegraded
	}
	if serr != nil {
		sig.Data["top_messages_unavailable"] = true
		return sig
	}
	sig.Evidence = append(sig.Evidence, evidenceOf(sev, signalErrorLogs))
	sig.Data["top_messages"] = topMessages(sev.Data)
	sig.Data["messages_sampled"] = len(sev.Data)
	return sig
}

// topMessages groups sampled log lines that differ only by numbers and ids and
// returns the most frequent groups, masked and truncated.
func topMessages(rows []map[string]any) []map[string]any {
	type group struct {
		example string
		count   int
	}
	groups := map[string]*group{}
	var order []string
	for _, rec := range rows {
		msg := clean(str(rec["content"]))
		if msg == "" {
			continue
		}
		key := messageKey(msg)
		if g, ok := groups[key]; ok {
			g.count++
			continue
		}
		groups[key] = &group{example: msg, count: 1}
		order = append(order, key)
	}
	sort.SliceStable(order, func(i, j int) bool { return groups[order[i]].count > groups[order[j]].count })
	var top []map[string]any
	for _, k := range order {
		if len(top) == topN {
			break
		}
		top = append(top, map[string]any{"message": groups[k].example, "count_in_sample": groups[k].count})
	}
	return top
}
