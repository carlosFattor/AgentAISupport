// Package investigation runs Investigations: reactive, user-initiated
// diagnoses of one Application Environment. A User starts one, the worker
// collects Evidence from the Environment's Integrations, derives Findings with
// fixed rules, asks the analyst for Hypotheses and Recommendations, and stores
// a Report in which every conclusion points at the Evidence that supports it.
// An Investigation is immutable once it is completed, failed or timed out.
package investigation

import (
	"errors"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
)

// JobKind is the kind of the queue job that runs an Investigation.
const JobKind = "investigation"

// Operational limits.
const (
	// DefaultTimeout is how long an Investigation may run.
	DefaultTimeout = 10 * time.Minute
	// DefaultTokenBudget is the LLM tokens (input and output) an Investigation may use.
	DefaultTokenBudget = 50000
	// Retention is how long Investigations stay visible (ADR-0005); older ones
	// are never returned until a purge removes them.
	Retention = 90 * 24 * time.Hour

	maxDescriptionLen = 2000
)

type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusTimeout   Status = "timeout"
)

// Terminal reports whether the status can no longer change.
func (s Status) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusTimeout
}

// Layer says where a hypothesis or recommendation applies.
type Layer string

const (
	LayerApplication    Layer = "application"
	LayerInfrastructure Layer = "infrastructure"
	LayerConfiguration  Layer = "configuration"
)

// Audience is who should act on a recommendation, decided by its layer.
type Audience string

const (
	AudienceDev    Audience = "dev"
	AudienceOps    Audience = "ops"
	AudienceDevOps Audience = "devops"
)

func audienceOf(l Layer) Audience {
	switch l {
	case LayerInfrastructure:
		return AudienceOps
	case LayerConfiguration:
		return AudienceDevOps
	default:
		return AudienceDev
	}
}

type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

var (
	// ErrAlreadyFinished is returned by the repository when an Investigation
	// already left pending and running.
	ErrAlreadyFinished = errors.New("investigation already finished")
	// ErrNoUsableIntegration means no Integration could provide Evidence.
	ErrNoUsableIntegration = errors.New("cannot proceed without at least one integration")
)

// Investigation is the record of one diagnostic session.
type Investigation struct {
	ID            string
	ApplicationID string
	EnvironmentID string
	CreatedBy     string
	Description   string
	Window        connector.Window
	Status        Status
	// Reason says why it failed or timed out; empty otherwise.
	Reason      string
	JobID       string
	CreatedAt   time.Time
	StartedAt   *time.Time
	CompletedAt *time.Time
}

// StartInput is what a User provides to start an Investigation.
type StartInput struct {
	ApplicationID string
	// EnvironmentID may be empty when the Application has exactly one.
	EnvironmentID string
	Description   string
	Window        connector.Window
}

// EvidenceQuality describes the limits of one piece of Evidence.
type EvidenceQuality struct {
	Sampled        bool     `json:"sampled"`
	SamplingRatio  float64  `json:"sampling_ratio,omitempty"`
	Truncated      bool     `json:"truncated"`
	Approximations []string `json:"approximations,omitempty"`
	Notifications  []string `json:"notifications,omitempty"`
	ScannedRecords int64    `json:"scanned_records,omitempty"`
	ScannedBytes   int64    `json:"scanned_bytes,omitempty"`
}

// Evidence is data collected from an Integration. It is never modified.
type Evidence struct {
	ID            string
	IntegrationID string
	Platform      string
	// Signal is what was read: problems, failure_rate, logs, metrics...
	Signal      string
	Query       string
	Window      connector.Window
	Data        []map[string]any
	Quality     EvidenceQuality
	CollectedAt time.Time
}

// Finding is a pattern observed in Evidence, never an explanation of it.
type Finding struct {
	ID          string
	Type        string
	Description string
	Services    []string
	EvidenceIDs []string
	Confidence  int
	Window      connector.Window
}

// Hypothesis is a proposed explanation of Findings.
type Hypothesis struct {
	ID          string
	Description string
	Layer       Layer
	Confidence  int
	FindingIDs  []string
	Reasoning   string
	Limitations []string
}

// Recommendation is an action that follows from one Hypothesis.
type Recommendation struct {
	ID           string
	HypothesisID string
	Layer        Layer
	Description  string
	Severity     Severity
	Audience     Audience
	Confidence   int
}

// Quality flag codes.
const (
	FlagIntegrationUnavailable   = "integration_unavailable"
	FlagIntegrationNotConfigured = "integration_not_configured"
	FlagSignalUnavailable        = "signal_unavailable"
	FlagSampledData              = "sampled_data"
	FlagTruncatedData            = "truncated_data"
	FlagInsufficientEvidence     = "insufficient_evidence"
	FlagConflictingEvidence      = "conflicting_evidence"
	FlagPartialResults           = "partial_results"
	FlagNoAnomalies              = "no_anomalies_detected"
)

// QualityFlag tells the reader what limits the Report.
type QualityFlag struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TokenUsage is what the analyst reported using.
type TokenUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	Budget       int `json:"budget"`
}

// Total is the tokens used, input and output.
func (u TokenUsage) Total() int { return u.InputTokens + u.OutputTokens }

// Report is the deliverable of a completed or timed out Investigation:
// Evidence and Findings are what was observed, Hypotheses and Recommendations
// are interpretations of it.
type Report struct {
	InvestigationID string
	Summary         string
	Evidence        []Evidence
	Findings        []Finding
	Hypotheses      []Hypothesis
	Recommendations []Recommendation
	DataQuality     []QualityFlag
	// Partial is set when the Investigation timed out and the Report holds
	// only what had been collected.
	Partial     bool
	TokenUsage  TokenUsage
	GeneratedAt time.Time
}

// Outcome of a workflow step.
type Outcome string

const (
	OutcomeOK       Outcome = "ok"
	OutcomeDegraded Outcome = "degraded"
	OutcomeFailed   Outcome = "failed"
	OutcomeSkipped  Outcome = "skipped"
)

// Step is one thing the workflow did, with what came of it.
type Step struct {
	Seq        int
	Attempt    int
	Name       string
	Outcome    Outcome
	Detail     string
	StartedAt  time.Time
	FinishedAt time.Time
}

// View is an Investigation with what it produced so far.
type View struct {
	Investigation
	// Report is set once the Investigation is completed or timed out.
	Report *Report
	Steps  []Step
}
