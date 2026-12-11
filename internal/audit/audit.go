// Package audit records significant identity events in an append-only log and
// lets an ADMIN read it. Entries never carry tokens, secrets or email
// addresses: details hold identifiers, roles, statuses and short reasons.
package audit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

type Action string

// The action vocabulary is open: investigations and applications add theirs
// when they exist.
const (
	ActionCreateUser          Action = "create_user"
	ActionLogin               Action = "login"
	ActionLoginRefused        Action = "login_refused"
	ActionLoginFailed         Action = "login_failed"
	ActionTokenRefresh        Action = "token_refresh"
	ActionTokenRefreshRefused Action = "token_refresh_refused"
	ActionRequestRefused      Action = "request_refused"
	ActionChangeRole          Action = "change_role"
	ActionActivateUser        Action = "activate_user"
	ActionDeactivateUser      Action = "deactivate_user"
	ActionRegisterClient      Action = "register_client"
	ActionCreateApplication   Action = "create_application"
	ActionUpdateApplication   Action = "update_application"
	ActionCreateEnvironment   Action = "create_environment"
	ActionUpdateEnvironment   Action = "update_environment"
	ActionAssignApplication   Action = "assign_application"
	ActionUnassignApplication Action = "unassign_application"
	ActionCreateIntegration   Action = "create_integration"
	ActionReplaceIntegration  Action = "replace_integration"
	ActionRemoveIntegration   Action = "remove_integration"
	ActionSetIntegrationScope Action = "set_integration_scope"
	ActionTestIntegration     Action = "test_integration"
	ActionCreateInvestigation Action = "create_investigation"
	ActionFinishInvestigation Action = "finish_investigation"
)

const (
	ResourceUser          = "user"
	ResourceOAuthClient   = "oauth_client"
	ResourceLoginAttempt  = "login_attempt"
	ResourceApplication   = "application"
	ResourceEnvironment   = "environment"
	ResourceIntegration   = "integration"
	ResourceInvestigation = "investigation"
)

const (
	// Retention is how long entries stay visible (ADR-0005). Until a worker can
	// purge old rows, older entries are simply never returned.
	Retention = 365 * 24 * time.Hour

	DefaultLimit = 50
	MaxLimit     = 200
)

type Entry struct {
	ID string
	// Seq is the insertion order, set by the repository when listing.
	Seq         int64
	OccurredAt  time.Time
	ActorUserID string
	Action      Action
	// ResourceType and ResourceID say what the action was done to.
	ResourceType string
	ResourceID   string
	Details      map[string]any
}

// Cursor is the keyset position after the last entry of a page.
type Cursor struct {
	OccurredAt time.Time
	Seq        int64
}

// Filter is what the repository needs to list entries, newest first.
type Filter struct {
	// Since is the retention floor: older entries are never returned.
	Since time.Time
	// UserID matches entries the user acted in or that were done to the user.
	UserID string
	Action string
	From   *time.Time
	To     *time.Time
	After  *Cursor
	Limit  int
}

type Repository interface {
	InsertAudit(ctx context.Context, e Entry) error
	ListAudit(ctx context.Context, f Filter) ([]Entry, error)
}

// Authorizer decides whether a caller may read the log.
type Authorizer interface {
	RequireAdmin(ctx context.Context, actorID string) error
}

// Query is what a caller asks for.
type Query struct {
	UserID string
	Action string
	From   *time.Time
	To     *time.Time
	Limit  int
	Cursor string
}

type Page struct {
	Entries    []Entry
	NextCursor string
}

type Service struct {
	repo Repository
	auth Authorizer
	now  func() time.Time
}

func NewService(repo Repository, auth Authorizer, now func() time.Time) *Service {
	return &Service{repo: repo, auth: auth, now: now}
}

// Record appends an entry, stamping it with the platform clock when it has no
// time of its own.
func (s *Service) Record(ctx context.Context, e Entry) error {
	if e.OccurredAt.IsZero() {
		e.OccurredAt = s.now()
	}
	return s.repo.InsertAudit(ctx, e)
}

var actionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// List returns one page of entries, newest first. Only an ADMIN may read.
func (s *Service) List(ctx context.Context, actorID string, q Query) (Page, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Page{}, err
	}
	f, limit, err := s.filterFor(q)
	if err != nil {
		return Page{}, err
	}
	f.Limit = limit + 1 // one extra row tells whether there is a next page
	entries, err := s.repo.ListAudit(ctx, f)
	if err != nil {
		return Page{}, err
	}
	page := Page{Entries: entries}
	if len(entries) > limit {
		page.Entries = entries[:limit]
		page.NextCursor = encodeCursor(entries[limit-1])
	}
	return page, nil
}

func (s *Service) filterFor(q Query) (Filter, int, error) {
	f := Filter{Since: s.now().Add(-Retention), UserID: q.UserID, Action: q.Action, From: q.From, To: q.To}
	if q.UserID != "" {
		id, err := uuid.Parse(q.UserID)
		if err != nil {
			return Filter{}, 0, fmt.Errorf("%w: user_id must be a valid user id", identity.ErrInvalidArgument)
		}
		f.UserID = id.String() // canonical form, so it also matches the text stored as resource id
	}
	if q.Action != "" && !actionPattern.MatchString(q.Action) {
		return Filter{}, 0, fmt.Errorf("%w: action must be lowercase words joined by underscores", identity.ErrInvalidArgument)
	}
	if q.From != nil && q.To != nil && q.From.After(*q.To) {
		return Filter{}, 0, fmt.Errorf("%w: from must not be after to", identity.ErrInvalidArgument)
	}
	limit := q.Limit
	switch {
	case limit == 0:
		limit = DefaultLimit
	case limit < 0 || limit > MaxLimit:
		return Filter{}, 0, fmt.Errorf("%w: limit must be between 1 and %d", identity.ErrInvalidArgument, MaxLimit)
	}
	if q.Cursor != "" {
		c, err := decodeCursor(q.Cursor)
		if err != nil {
			return Filter{}, 0, fmt.Errorf("%w: cursor is not valid", identity.ErrInvalidArgument)
		}
		f.After = &c
	}
	return f, limit, nil
}

type cursorJSON struct {
	T int64 `json:"t"` // microseconds since the epoch, the precision PostgreSQL stores
	S int64 `json:"s"`
}

func encodeCursor(e Entry) string {
	b, err := json.Marshal(cursorJSON{T: e.OccurredAt.UnixMicro(), S: e.Seq})
	if err != nil {
		return "" // two integers cannot fail to encode
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, err
	}
	var c cursorJSON
	if err := json.Unmarshal(raw, &c); err != nil {
		return Cursor{}, err
	}
	if c.S <= 0 {
		return Cursor{}, errors.New("cursor position is not valid")
	}
	return Cursor{OccurredAt: time.UnixMicro(c.T).UTC(), Seq: c.S}, nil
}
