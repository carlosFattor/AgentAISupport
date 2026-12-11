package investigation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/queue"
)

// Catalog is what Investigations need from the application catalog. Every
// operation authorizes the user it acts for.
type Catalog interface {
	ResolveApplication(ctx context.Context, userID, applicationID string) (catalog.Application, error)
	ResolveEnvironment(ctx context.Context, userID, applicationID, environmentID string) (catalog.Environment, error)
	ResolveCredentials(ctx context.Context, userID, applicationID, environmentID string, platform catalog.Platform) (catalog.Resolved, error)
}

// Authenticator is the identity service as Investigations need it.
type Authenticator interface {
	Authenticate(ctx context.Context, id string) (identity.User, error)
}

// Enqueuer adds the job of an Investigation inside the repository's
// transaction, so the Investigation and its job exist together or not at all.
type Enqueuer func(ctx context.Context, tx pgx.Tx) (jobID string, err error)

// NewInvestigation is what the repository stores for a started Investigation.
type NewInvestigation struct {
	ID            string
	ApplicationID string
	EnvironmentID string
	CreatedBy     string
	Description   string
	Window        connector.Window
	CreatedAt     time.Time
}

// Finish is the final state of an Investigation and everything that supports
// it. The repository writes it all in one transaction.
type Finish struct {
	At          time.Time
	Status      Status
	Reason      string
	Summary     string
	DataQuality []QualityFlag
	Partial     bool
	TokenUsage  TokenUsage

	Evidence        []Evidence
	Findings        []Finding
	Hypotheses      []Hypothesis
	Recommendations []Recommendation
	Steps           []Step
}

// Repository is the persistence of Investigations, implemented by the
// PostgreSQL store. Creating and finishing record their audit entry in the same
// transaction as the change.
type Repository interface {
	// CreateInvestigation stores the Investigation as pending and enqueues its job in the
	// same transaction.
	CreateInvestigation(ctx context.Context, in NewInvestigation, by identity.Change, enqueue Enqueuer) (Investigation, error)
	// MarkInvestigationRunning moves a pending or running Investigation to running, and
	// returns ErrAlreadyFinished for one that is terminal.
	MarkInvestigationRunning(ctx context.Context, id string, at time.Time) (Investigation, error)
	// FinishInvestigation moves a pending or running Investigation to its final state, once.
	// It returns ErrAlreadyFinished when it already is terminal, and writes
	// nothing in that case.
	FinishInvestigation(ctx context.Context, id string, f Finish) error
	// LoadInvestigation returns the Investigation and what it produced, or NotFound when it
	// does not exist, was removed or is older than since.
	LoadInvestigation(ctx context.Context, id string, since time.Time) (View, error)
}

// Options configures a Service.
type Options struct {
	// Connectors read the platforms, one per platform.
	Connectors map[catalog.Platform]connector.Connector
	// Analyst is the LLM boundary. Without one, Investigations cannot start.
	Analyst Analyst
	// Timeout is how long an Investigation may run; defaults to DefaultTimeout.
	// The queue cancels a handler shortly before its lease ends, so the
	// deadline actually used is the earlier of this and that cancellation.
	Timeout time.Duration
	// TokenBudget defaults to DefaultTokenBudget.
	TokenBudget int
	// GrafanaLogLabel and GrafanaMetricLabel name the labels that hold the
	// Application in Loki streams and Prometheus series; they default to
	// "app" and "job".
	GrafanaLogLabel    string
	GrafanaMetricLabel string
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// Service starts, runs and reads Investigations.
type Service struct {
	repo       Repository
	queue      *queue.Queue
	auth       Authenticator
	catalog    Catalog
	connectors map[catalog.Platform]connector.Connector
	analyst    Analyst
	timeout    time.Duration
	budget     int
	now        func() time.Time
	log        *slog.Logger

	grafanaLogLabel    string
	grafanaMetricLabel string
}

func NewService(repo Repository, q *queue.Queue, auth Authenticator, c Catalog, opts Options) *Service {
	s := &Service{
		repo: repo, queue: q, auth: auth, catalog: c, connectors: opts.Connectors, analyst: opts.Analyst,
		timeout: opts.Timeout, budget: opts.TokenBudget, now: opts.Now, log: opts.Logger,
		grafanaLogLabel: opts.GrafanaLogLabel, grafanaMetricLabel: opts.GrafanaMetricLabel,
	}
	if s.timeout <= 0 {
		s.timeout = DefaultTimeout
	}
	if s.budget <= 0 {
		s.budget = DefaultTokenBudget
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.grafanaLogLabel == "" {
		s.grafanaLogLabel = "app"
	}
	if s.grafanaMetricLabel == "" {
		s.grafanaMetricLabel = "job"
	}
	return s
}

// jobPayload is what the job of an Investigation carries.
type jobPayload struct {
	InvestigationID string `json:"investigation_id"`
}

// futureTolerance is how far past now a window may end, for clock skew.
const futureTolerance = time.Minute

// Start registers an Investigation for a user and queues its job. It returns
// at once, with the Investigation pending: the worker does the rest.
func (s *Service) Start(ctx context.Context, userID string, in StartInput) (Investigation, error) {
	if s.analyst == nil {
		return Investigation{}, catalog.Conflict("investigations are not configured on this server")
	}
	if _, err := s.auth.Authenticate(ctx, userID); err != nil {
		return Investigation{}, err
	}
	description := strings.TrimSpace(in.Description)
	switch {
	case description == "":
		return Investigation{}, catalog.Invalid("description must not be empty")
	case utf8.RuneCountInString(description) > maxDescriptionLen:
		return Investigation{}, catalog.Invalid(fmt.Sprintf("description must have at most %d characters", maxDescriptionLen))
	}
	now := s.now()
	if err := in.Window.Validate(now); err != nil {
		return Investigation{}, catalog.Invalid(err.Error())
	}
	if in.Window.End.After(now.Add(futureTolerance)) {
		return Investigation{}, catalog.Invalid("time window must not end in the future")
	}
	env, err := s.catalog.ResolveEnvironment(ctx, userID, in.ApplicationID, in.EnvironmentID)
	if err != nil {
		return Investigation{}, err
	}

	id := uuid.NewString()
	return s.repo.CreateInvestigation(ctx, NewInvestigation{
		ID: id, ApplicationID: in.ApplicationID, EnvironmentID: env.ID, CreatedBy: userID,
		Description: description, Window: connector.Window{Start: in.Window.Start.UTC(), End: in.Window.End.UTC()}, CreatedAt: now,
	}, identity.Change{ActorID: userID, At: now}, func(ctx context.Context, tx pgx.Tx) (string, error) {
		job, err := s.queue.EnqueueTx(ctx, tx, queue.EnqueueParams{
			Kind: JobKind, Payload: jobPayload{InvestigationID: id}, IdempotencyKey: "investigation:" + id,
		})
		return job.ID, err
	})
}

// Get returns an Investigation and what it produced so far. A USER reads only
// their own Investigations, an ADMIN any; anyone else learns nothing about it.
func (s *Service) Get(ctx context.Context, userID, id string) (View, error) {
	u, err := s.auth.Authenticate(ctx, userID)
	if err != nil {
		return View{}, err
	}
	v, err := s.load(ctx, id)
	if err != nil {
		return View{}, err
	}
	if v.CreatedBy != userID && u.Role != identity.RoleAdmin {
		return View{}, catalog.NotFound("investigation")
	}
	if u.Role != identity.RoleAdmin {
		// An owner who lost access to the application no longer reads its diagnoses.
		if _, err := s.catalog.ResolveApplication(ctx, userID, v.ApplicationID); err != nil {
			return View{}, err
		}
	}
	if !v.Status.Terminal() {
		if reconciled, err := s.reconcile(ctx, v); err != nil {
			return View{}, err
		} else if reconciled {
			if v, err = s.load(ctx, id); err != nil {
				return View{}, err
			}
		}
	}
	return v, nil
}

func (s *Service) load(ctx context.Context, id string) (View, error) {
	return s.repo.LoadInvestigation(ctx, id, s.now().Add(-Retention))
}

// reconcile fails an Investigation whose job failed without the handler being
// able to say so: a lease that expired on the last attempt, for instance.
func (s *Service) reconcile(ctx context.Context, v View) (bool, error) {
	job, err := s.queue.Get(ctx, v.JobID)
	switch {
	case errors.Is(err, queue.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case job.Status != queue.StatusFailed:
		return false, nil
	}
	s.log.Warn("investigation failed with its job", "investigation_id", v.ID, "job_id", v.JobID, "job_error", job.LastError)
	err = s.repo.FinishInvestigation(ctx, v.ID, Finish{
		At: s.now(), Status: StatusFailed, Reason: "the job failed after its last attempt",
		DataQuality: []QualityFlag{}, TokenUsage: TokenUsage{Budget: s.budget},
	})
	if err != nil && !errors.Is(err, ErrAlreadyFinished) {
		return false, err
	}
	return true, nil
}
