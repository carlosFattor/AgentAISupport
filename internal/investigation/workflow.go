package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cloudwego/eino/compose"
	"github.com/google/uuid"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/health"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/queue"
)

// finalizeReserve is how long before the deadline the workflow stops, so it
// can still store what it has.
const finalizeReserve = 20 * time.Second

const maxOutputTokens = 3000

// run is the state one workflow carries from step to step.
type run struct {
	// work bounds the reads and the analysis. It carries the workflow
	// deadline, which is deliberately not the context the flow runs under:
	// Eino refuses to enter a step once its context is done, and a deadline
	// is an outcome to record, not an error.
	work    context.Context
	parent  context.Context
	inv     Investigation
	attempt int
	app     catalog.Application
	env     catalog.Environment
	steps   []Step

	results  []platformResult
	evidence []Evidence
	findings []Finding
	flags    []QualityFlag

	analysis *Analysis
	interp   interpretation
	usage    TokenUsage

	timedOut bool
	// failure ends the Investigation as failed without a retry.
	failure error
	// transient is a failure worth another attempt; reason is what a user may
	// read about it.
	transient       error
	transientReason string
}

func (r *run) halted() bool { return r.failure != nil || r.transient != nil || r.timedOut }

// record notes one step of the workflow.
func (s *Service) record(r *run, name string, started time.Time, outcome Outcome, detail string) {
	r.steps = append(r.steps, Step{
		Seq: len(r.steps) + 1, Attempt: r.attempt, Name: name, Outcome: outcome,
		Detail: cut(detail, 500), StartedAt: started, FinishedAt: s.now(),
	})
}

// Handle runs the Investigation of a job. It is the queue handler of JobKind.
// A retried job starts over: nothing is written until the Investigation
// finishes, and finishing happens once.
func (s *Service) Handle(ctx context.Context, job queue.Job) error {
	var p jobPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil || p.InvestigationID == "" {
		return queue.Permanent(errors.New("the job does not name an investigation"))
	}
	inv, err := s.repo.MarkInvestigationRunning(ctx, p.InvestigationID, s.now())
	switch {
	case errors.Is(err, ErrAlreadyFinished):
		return nil
	case errors.Is(err, identity.ErrNotFound):
		return queue.Permanent(errors.New("the investigation does not exist"))
	case err != nil:
		return err
	}
	log := s.log.With("investigation_id", inv.ID, "job_id", job.ID, "attempt", job.Attempt)

	work, cancel := context.WithDeadline(ctx, s.deadline(ctx))
	defer cancel()
	r := &run{work: work, parent: ctx, inv: inv, attempt: job.Attempt}
	flow, err := compose.NewChain[*run, *run]().
		AppendLambda(compose.InvokableLambda(s.resolve)).
		AppendLambda(compose.InvokableLambda(s.gather)).
		AppendLambda(compose.InvokableLambda(s.observe)).
		AppendLambda(compose.InvokableLambda(s.analyze)).
		Compile(ctx)
	if err != nil {
		return fmt.Errorf("building the workflow: %w", err)
	}
	if _, err := flow.Invoke(ctx, r); err != nil {
		return fmt.Errorf("running the workflow: %w", err)
	}
	return s.conclude(ctx, r, log)
}

// deadline is when the workflow must stop: the Investigation timeout, or
// earlier when the queue will cancel the handler before that. Either way it
// leaves time to store the outcome, so the Investigation ends as a timeout
// instead of being retried.
func (s *Service) deadline(ctx context.Context) time.Time {
	d := time.Now().Add(s.timeout)
	if end, ok := ctx.Deadline(); ok {
		reserve := min(finalizeReserve, time.Until(end)/10)
		if limit := end.Add(-reserve); limit.Before(d) {
			d = limit
		}
	}
	return d
}

// resolve authorizes the creator again, because their access may have changed
// since they started the Investigation, and loads what it investigates.
func (s *Service) resolve(_ context.Context, r *run) (*run, error) {
	started := s.now()
	app, err := s.catalog.ResolveApplication(r.work, r.inv.CreatedBy, r.inv.ApplicationID)
	if err != nil {
		if errors.Is(err, identity.ErrNotFound) || errors.Is(err, identity.ErrInactive) || errors.Is(err, identity.ErrForbidden) {
			r.failure = errors.New("the application is no longer available to the user who started the investigation")
		} else {
			r.transient, r.transientReason = err, "the application could not be read"
		}
		s.record(r, "resolve", started, OutcomeFailed, r.reasonNow())
		return r, nil
	}
	for _, e := range app.Environments {
		if e.ID == r.inv.EnvironmentID {
			r.app, r.env = app, e
			s.record(r, "resolve", started, OutcomeOK, fmt.Sprintf("%s / %s", app.Name, e.Name))
			return r, nil
		}
	}
	r.failure = errors.New("the environment no longer exists")
	s.record(r, "resolve", started, OutcomeFailed, r.failure.Error())
	return r, nil
}

// ended reports whether the work context is done and records what that means:
// the workflow deadline is the timeout outcome, but the worker's own context
// ending is an interruption to retry, never a final result.
func (r *run) ended() bool {
	if r.work.Err() == nil {
		return false
	}
	if r.parent.Err() != nil {
		r.transient, r.transientReason = r.parent.Err(), "the worker was interrupted"
	} else {
		r.timedOut = true
	}
	return true
}

func (r *run) reasonNow() string {
	if r.failure != nil {
		return r.failure.Error()
	}
	return r.transientReason
}

// gather reads every Integration in parallel and normalizes what they return.
func (s *Service) gather(_ context.Context, r *run) (*run, error) {
	if r.halted() {
		return r, nil
	}
	win := r.inv.Window
	span := win.End.Sub(win.Start)
	results := s.collect(r.work, target{
		userID: r.inv.CreatedBy, app: r.app, env: r.env, window: win,
		baseline: connector.Window{Start: win.Start.Add(-span), End: win.Start},
	})
	r.results = results
	for _, res := range results {
		r.evidence = append(r.evidence, res.evidence...)
		r.flags = append(r.flags, res.flags...)
		outcome, detail := OutcomeOK, fmt.Sprintf("%d evidence", len(res.evidence))
		switch {
		case res.unusable != "":
			outcome, detail = OutcomeFailed, res.unusable
		case len(res.flags) > 0:
			outcome = OutcomeDegraded
		}
		s.record(r, "collect:"+string(res.platform), s.now(), outcome, detail)
	}
	if r.ended() {
		return r, nil
	}
	if len(r.evidence) == 0 {
		r.failure = fmt.Errorf("%w: %s", ErrNoUsableIntegration, unusableReasons(results))
	}
	return r, nil
}

func unusableReasons(results []platformResult) string {
	var parts []string
	for _, res := range results {
		if res.unusable != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", res.platform, res.unusable))
		}
	}
	return strings.Join(parts, "; ")
}

// observe derives the Findings from the Evidence with the fixed rules.
func (s *Service) observe(_ context.Context, r *run) (*run, error) {
	if r.failure != nil || r.transient != nil {
		return r, nil
	}
	started := s.now()
	r.findings = detect(r.evidence, r.inv.Window, uuid.NewString)
	s.record(r, "detect", started, OutcomeOK, fmt.Sprintf("%d findings", len(r.findings)))
	return r, nil
}

// analyze asks the analyst for Hypotheses and Recommendations, and keeps only
// those that cite the Findings.
func (s *Service) analyze(_ context.Context, r *run) (*run, error) {
	if r.halted() {
		return r, nil
	}
	started := s.now()
	if len(r.findings) == 0 {
		s.record(r, "analyze", started, OutcomeSkipped, "no findings to analyze")
		return r, nil
	}

	in, refs := s.analysisInput(r)
	in, fits := fitBudget(in, s.budget)
	if !fits {
		r.failure = ErrTokenBudget
		s.record(r, "analyze", started, OutcomeFailed, ErrTokenBudget.Error())
		return r, nil
	}
	a, err := s.analyst.Analyze(r.work, in)
	if err != nil {
		switch {
		case errors.Is(err, ErrTokenBudget):
			r.failure = ErrTokenBudget
		case r.ended():
		default:
			r.transient = err
			r.transientReason = "the analysis service failed"
			if errors.Is(err, ErrMalformedAnalysis) {
				r.transientReason = "the analysis could not be read"
			}
			s.log.Warn("analysis failed", "investigation_id", r.inv.ID, "error", health.Redact(err.Error()))
		}
		s.record(r, "analyze", started, OutcomeFailed, r.analysisFailureDetail(err))
		return r, nil
	}

	r.usage = a.Usage
	r.usage.Budget = s.budget
	if r.usage.Total() > s.budget {
		r.failure = fmt.Errorf("%w: it used %d tokens of %d", ErrTokenBudget, r.usage.Total(), s.budget)
		s.record(r, "analyze", started, OutcomeFailed, r.failure.Error())
		return r, nil
	}
	r.analysis = &a
	r.interp = interpret(a, r.findings, refs, r.evidence, r.degraded(), uuid.NewString)
	outcome, detail := OutcomeOK, fmt.Sprintf("%d hypotheses, %d recommendations; %d tokens",
		len(r.interp.hypotheses), len(r.interp.recommendations), r.usage.Total())
	if len(r.interp.dropped) > 0 {
		outcome = OutcomeDegraded
		detail += "; dropped: " + strings.Join(r.interp.dropped, ", ")
	}
	s.record(r, "analyze", started, outcome, detail)
	return r, nil
}

func (r *run) analysisFailureDetail(err error) string {
	switch {
	case r.failure != nil:
		return r.failure.Error()
	case r.timedOut:
		return "ran out of time"
	}
	return r.transientReason
}

// degraded reports whether an Integration that is configured could not be
// read, which lowers the confidence of the conclusions (ADR-0004).
func (r *run) degraded() bool {
	for _, res := range r.results {
		for _, f := range res.flags {
			if f.Code == FlagIntegrationUnavailable {
				return true
			}
		}
	}
	return false
}

// analysisInput builds what the analyst reads, naming Findings and Evidence
// by short references so its answer can be checked against them.
func (s *Service) analysisInput(r *run) (AnalysisInput, map[string]string) {
	evRef := map[string]string{}
	in := AnalysisInput{
		Description: r.inv.Description, Application: r.app.Name, Environment: r.env.Name, Window: r.inv.Window,
		MaxOutputTokens: min(maxOutputTokens, s.budget/4),
	}
	for i, e := range r.evidence {
		ref := fmt.Sprintf("E%d", i+1)
		evRef[e.ID] = ref
		in.Evidence = append(in.Evidence, briefOf(ref, e))
	}
	refs := map[string]string{}
	for i, f := range r.findings {
		ref := fmt.Sprintf("F%d", i+1)
		refs[ref] = f.ID
		brief := FindingBrief{Ref: ref, Type: f.Type, Description: f.Description, Services: f.Services, Confidence: f.Confidence}
		for _, id := range f.EvidenceIDs {
			brief.EvidenceRefs = append(brief.EvidenceRefs, evRef[id])
		}
		in.Findings = append(in.Findings, brief)
	}
	for _, f := range r.flags {
		in.Coverage = append(in.Coverage, f.Message)
	}
	return in, refs
}

// conclude stores the outcome and tells the queue what to do with the job.
func (s *Service) conclude(ctx context.Context, r *run, log *slog.Logger) error {
	f := Finish{At: s.now(), Evidence: r.evidence, Findings: r.findings, Steps: r.steps, TokenUsage: r.usage}
	f.TokenUsage.Budget = s.budget
	var handlerErr error
	switch {
	case r.failure != nil:
		f.Status, f.Reason = StatusFailed, r.failure.Error()
		handlerErr = queue.Permanent(r.failure)
	case r.transient != nil && r.attempt < queue.MaxAttempts:
		// The job keeps this error, so it carries the safe reason, not the cause.
		return errors.New(r.transientReason)
	case r.transient != nil:
		f.Status = StatusFailed
		f.Reason = fmt.Sprintf("%s, after %d attempts", r.transientReason, r.attempt)
		handlerErr = queue.Permanent(errors.New(r.transientReason))
	case r.timedOut:
		f.Status = StatusTimeout
		f.Reason = "the investigation ran out of time: its results are partial"
		f.Partial = true
	default:
		f.Status = StatusCompleted
	}

	if f.Status == StatusFailed {
		f.Summary = ""
		f.DataQuality = r.quality(f)
	} else {
		f.Hypotheses, f.Recommendations = r.interp.hypotheses, r.interp.recommendations
		f.DataQuality = r.quality(f)
		f.Summary = r.summary(f)
	}

	err := s.repo.FinishInvestigation(context.WithoutCancel(ctx), r.inv.ID, f)
	switch {
	case errors.Is(err, ErrAlreadyFinished):
		log.Warn("investigation already finished: the result was discarded")
		return nil
	case err != nil:
		return fmt.Errorf("storing the investigation: %w", err)
	}
	log.Info("investigation finished", "status", string(f.Status), "evidence", len(f.Evidence),
		"findings", len(f.Findings), "hypotheses", len(f.Hypotheses), "tokens", f.TokenUsage.Total())
	return handlerErr
}

// quality lists what limits the Report.
func (r *run) quality(f Finish) []QualityFlag {
	flags := append([]QualityFlag{}, r.flags...)
	flags = append(flags, qualityFlags(r.evidence)...)
	if r.analysis != nil {
		for _, c := range r.analysis.Conflicts {
			if c = strings.TrimSpace(c); c != "" {
				flags = append(flags, QualityFlag{Code: FlagConflictingEvidence, Message: cut(c, maxTextLen)})
			}
		}
		if len(r.findings) > 0 && len(r.interp.hypotheses) == 0 {
			flags = append(flags, QualityFlag{Code: FlagInsufficientEvidence,
				Message: "the Findings did not support any hypothesis"})
		}
	}
	if len(r.findings) == 0 && f.Status == StatusCompleted {
		flags = append(flags, QualityFlag{Code: FlagNoAnomalies,
			Message: "no anomaly was detected in the Evidence that could be read; this does not prove the application is healthy"})
	}
	if f.Partial {
		flags = append(flags, QualityFlag{Code: FlagPartialResults, Message: "the investigation ran out of time; results are partial"})
	}
	sortFlags(flags)
	return flags
}

func (r *run) summary(f Finish) string {
	switch {
	case r.analysis != nil && strings.TrimSpace(r.analysis.Summary) != "":
		return cut(strings.TrimSpace(r.analysis.Summary), 2000)
	case len(r.evidence) == 0:
		return "No Evidence could be collected before the investigation ended."
	case len(r.findings) == 0:
		return fmt.Sprintf("No anomaly was detected in the %d pieces of Evidence collected. This does not prove the application is healthy: see the data quality flags for what could not be read.", len(r.evidence))
	case r.analysis == nil:
		return fmt.Sprintf("%d findings were observed in the Evidence, but the investigation ended before they could be analyzed.", len(r.findings))
	default:
		return fmt.Sprintf("%d findings were observed. The analysis produced %d hypotheses supported by them.", len(r.findings), len(f.Hypotheses))
	}
}
