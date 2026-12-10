// Package catalog holds the application services for Applications,
// Environments, who may investigate them and the Integrations that give
// connectors their credentials. Every authorization decision lives here, so
// each surface (MCP today, the investigation worker later) inherits the same
// rules.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

const maxNameLen = 100

type Application struct {
	ID           string
	Name         string
	Environments []Environment
	// Assignees is filled only when an ADMIN lists applications.
	Assignees []Assignee
}

// Assignee is a user who may investigate an application.
type Assignee struct {
	UserID      string
	DisplayName string
}

type Environment struct {
	ID            string
	ApplicationID string
	Name          string
	Integrations  []Integration
}

// Authorizer is the identity service as the catalog needs it.
type Authorizer interface {
	RequireAdmin(ctx context.Context, actorID string) error
	Authenticate(ctx context.Context, id string) (identity.User, error)
}

// Repository is the persistence the service needs, implemented by the
// PostgreSQL store. Every method that changes state records its audit entry in
// the same transaction as the change.
type Repository interface {
	IntegrationRepository

	CreateApplication(ctx context.Context, name string, environments []string, by identity.Change) (Application, error)
	RenameApplication(ctx context.Context, id, name string, by identity.Change) (Application, error)
	AddEnvironment(ctx context.Context, applicationID, name string, by identity.Change) (Environment, error)
	RenameEnvironment(ctx context.Context, id, name string, by identity.Change) (Environment, error)
	// ListApplications returns every application, oldest first, with assignees.
	ListApplications(ctx context.Context) ([]Application, error)
	// GetApplication returns NotFound when the application does not exist.
	GetApplication(ctx context.Context, id string) (Application, error)
	// ListApplicationsFor returns the applications assigned to the user.
	ListApplicationsFor(ctx context.Context, userID string) ([]Application, error)
	// Assign and Unassign are idempotent and record an audit entry only when
	// they change something. They return NotFound for an unknown application.
	Assign(ctx context.Context, applicationID, userID string, by identity.Change) error
	Unassign(ctx context.Context, applicationID, userID string, by identity.Change) error
}

type Service struct {
	repo       Repository
	auth       Authorizer
	now        func() time.Time
	sealer     Sealer
	connectors map[Platform]connector.Connector
	log        *slog.Logger
}

// Options carries what the integration operations need: the sealer that
// protects credentials at rest and one connector per supported platform.
type Options struct {
	Sealer     Sealer
	Connectors map[Platform]connector.Connector
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

func NewService(repo Repository, auth Authorizer, now func() time.Time, opts Options) *Service {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{repo: repo, auth: auth, now: now, sealer: opts.Sealer, connectors: opts.Connectors, log: log}
}

func (s *Service) change(actorID string) identity.Change {
	return identity.Change{ActorID: actorID, At: s.now()}
}

// CreateApplication creates an application with its first environments.
func (s *Service) CreateApplication(ctx context.Context, actorID, name string, environments []string) (Application, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Application{}, err
	}
	name, err := cleanName("application name", name)
	if err != nil {
		return Application{}, err
	}
	envs := make([]string, 0, len(environments))
	for _, e := range environments {
		e, err := cleanName("environment name", e)
		if err != nil {
			return Application{}, err
		}
		envs = append(envs, e)
	}
	return s.repo.CreateApplication(ctx, name, envs, s.change(actorID))
}

// RenameApplication changes an application's name.
func (s *Service) RenameApplication(ctx context.Context, actorID, id, name string) (Application, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Application{}, err
	}
	name, err := cleanName("application name", name)
	if err != nil {
		return Application{}, err
	}
	return s.repo.RenameApplication(ctx, id, name, s.change(actorID))
}

// AddEnvironment adds an environment to an application.
func (s *Service) AddEnvironment(ctx context.Context, actorID, applicationID, name string) (Environment, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Environment{}, err
	}
	name, err := cleanName("environment name", name)
	if err != nil {
		return Environment{}, err
	}
	return s.repo.AddEnvironment(ctx, applicationID, name, s.change(actorID))
}

// RenameEnvironment changes an environment's name.
func (s *Service) RenameEnvironment(ctx context.Context, actorID, id, name string) (Environment, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Environment{}, err
	}
	name, err := cleanName("environment name", name)
	if err != nil {
		return Environment{}, err
	}
	return s.repo.RenameEnvironment(ctx, id, name, s.change(actorID))
}

// ListApplications lists every application. ADMIN only.
func (s *Service) ListApplications(ctx context.Context, actorID string) ([]Application, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return nil, err
	}
	return s.repo.ListApplications(ctx)
}

// ListMyApplications lists the applications assigned to the caller, whatever
// their role: ADMINs see everything through ListApplications.
func (s *Service) ListMyApplications(ctx context.Context, actorID string) ([]Application, error) {
	if _, err := s.auth.Authenticate(ctx, actorID); err != nil {
		return nil, err
	}
	return s.repo.ListApplicationsFor(ctx, actorID)
}

// Assign lets a user investigate an application. Only active users can be
// assigned.
func (s *Service) Assign(ctx context.Context, actorID, applicationID, userID string) error {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return err
	}
	if _, err := s.auth.Authenticate(ctx, userID); err != nil {
		switch {
		case errors.Is(err, identity.ErrNotFound):
			return NotFound("user")
		case errors.Is(err, identity.ErrInactive):
			return Invalid("the user is deactivated and cannot be assigned")
		}
		return err
	}
	return s.repo.Assign(ctx, applicationID, userID, s.change(actorID))
}

// Unassign removes a user's access to an application.
func (s *Service) Unassign(ctx context.Context, actorID, applicationID, userID string) error {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return err
	}
	return s.repo.Unassign(ctx, applicationID, userID, s.change(actorID))
}

func cleanName(what, raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: %s must not be empty", identity.ErrInvalidArgument, what)
	}
	if utf8.RuneCountInString(name) > maxNameLen {
		return "", fmt.Errorf("%w: %s must have at most %d characters", identity.ErrInvalidArgument, what, maxNameLen)
	}
	return name, nil
}
