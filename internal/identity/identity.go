// Package identity holds the application services for users and roles. All
// authorization decisions about who may manage whom live here, so every
// surface (MCP today, others later) inherits the same rules.
package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

type Role string

const (
	RoleUser  Role = "USER"
	RoleAdmin Role = "ADMIN"
)

// ParseRole accepts only the roles that exist.
func ParseRole(s string) (Role, error) {
	switch r := Role(s); r {
	case RoleUser, RoleAdmin:
		return r, nil
	default:
		return "", fmt.Errorf("%w: role must be %s or %s", ErrInvalidArgument, RoleUser, RoleAdmin)
	}
}

type User struct {
	ID          string
	DisplayName string
	Email       string
	Role        Role
	Active      bool
}

var (
	ErrNotFound        = errors.New("user not found")
	ErrForbidden       = errors.New("this action requires the ADMIN role")
	ErrInactive        = errors.New("this account is deactivated")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrConflict        = errors.New("conflict")
)

// SignInInput is what the repository needs to provision or refresh a user.
type SignInInput struct {
	Provider    string
	Subject     string
	Email       string
	DisplayName string
	// ForceRole, when set, is written even if the user already exists.
	ForceRole Role
	// At is the platform time of the sign-in, used for the audit entries the
	// repository writes in the same transaction.
	At time.Time
}

// Change says who made an administrative change and when, so the repository
// can record the audit entry in the same transaction as the change.
type Change struct {
	ActorID string
	At      time.Time
}

// Repository is the persistence the service needs. It is implemented by the
// PostgreSQL store.
type Repository interface {
	// SignIn creates the user on first sight of provider+subject, refreshes the
	// profile on later logins, and applies ForceRole when set. Safe to call
	// concurrently for the same identity.
	SignIn(ctx context.Context, in SignInInput) (User, error)
	// Get returns ErrNotFound when the user does not exist.
	Get(ctx context.Context, id string) (User, error)
	List(ctx context.Context) ([]User, error)
	// SetRole and SetActive return ErrNotFound when the user does not exist.
	// Each records its audit entry in the same transaction as the change, so a
	// change cannot exist without its entry.
	SetRole(ctx context.Context, id string, role Role, by Change) error
	SetActive(ctx context.Context, id string, active bool, by Change) error
}

type Service struct {
	repo          Repository
	adminSubjects []string
	now           func() time.Time
}

// NewService builds the service. Google subjects in adminSubjects are ADMIN at
// every login; everyone else is provisioned as USER.
func NewService(repo Repository, adminSubjects []string, now func() time.Time) *Service {
	return &Service{repo: repo, adminSubjects: adminSubjects, now: now}
}

// SignIn provisions or refreshes the user behind an external identity and
// refuses deactivated accounts.
func (s *Service) SignIn(ctx context.Context, provider, subject, email, name string) (User, error) {
	in := SignInInput{Provider: provider, Subject: subject, Email: email, DisplayName: name, At: s.now()}
	if slices.Contains(s.adminSubjects, subject) {
		in.ForceRole = RoleAdmin
	}
	u, err := s.repo.SignIn(ctx, in)
	if err != nil {
		return User{}, err
	}
	if !u.Active {
		return u, ErrInactive // the user is returned so the refusal can be audited
	}
	return u, nil
}

// Authenticate loads the user behind a validated access token and refuses
// unknown or deactivated accounts. Role and status are read from storage on
// every call, never from the token.
func (s *Service) Authenticate(ctx context.Context, id string) (User, error) {
	u, err := s.repo.Get(ctx, id)
	if err != nil {
		return User{}, err
	}
	if !u.Active {
		return u, ErrInactive
	}
	return u, nil
}

func (s *Service) ListUsers(ctx context.Context, actorID string) ([]User, error) {
	if err := s.RequireAdmin(ctx, actorID); err != nil {
		return nil, err
	}
	return s.repo.List(ctx)
}

// SetRole changes another user's role and returns the user as it is now. An
// ADMIN cannot change their own role, so the platform cannot be left without
// administration by accident.
func (s *Service) SetRole(ctx context.Context, actorID, targetID string, role Role) (User, error) {
	if err := s.RequireAdmin(ctx, actorID); err != nil {
		return User{}, err
	}
	if _, err := ParseRole(string(role)); err != nil {
		return User{}, err
	}
	if actorID == targetID {
		return User{}, fmt.Errorf("%w: you cannot change your own role", ErrConflict)
	}
	if err := s.repo.SetRole(ctx, targetID, role, Change{ActorID: actorID, At: s.now()}); err != nil {
		return User{}, err
	}
	return s.repo.Get(ctx, targetID)
}

// SetActive activates or deactivates another user and returns the user as it
// is now. An ADMIN cannot change their own status.
func (s *Service) SetActive(ctx context.Context, actorID, targetID string, active bool) (User, error) {
	if err := s.RequireAdmin(ctx, actorID); err != nil {
		return User{}, err
	}
	if actorID == targetID {
		return User{}, fmt.Errorf("%w: you cannot change your own status", ErrConflict)
	}
	if err := s.repo.SetActive(ctx, targetID, active, Change{ActorID: actorID, At: s.now()}); err != nil {
		return User{}, err
	}
	return s.repo.Get(ctx, targetID)
}

// RequireAdmin returns ErrForbidden unless the actor is an active ADMIN.
func (s *Service) RequireAdmin(ctx context.Context, actorID string) error {
	actor, err := s.Authenticate(ctx, actorID)
	if err != nil {
		return err
	}
	if actor.Role != RoleAdmin {
		return ErrForbidden
	}
	return nil
}
