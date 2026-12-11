package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/dql"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/secrets"
)

type Platform string

const (
	PlatformDynatrace Platform = "dynatrace"
	PlatformGrafana   Platform = "grafana"
)

// ParsePlatform accepts only the platforms that have a connector.
func ParsePlatform(s string) (Platform, error) {
	switch p := Platform(strings.ToLower(strings.TrimSpace(s))); p {
	case PlatformDynatrace, PlatformGrafana:
		return p, nil
	default:
		return "", Invalid("platform must be dynatrace or grafana")
	}
}

// Status is what is known about whether an Integration works.
type Status string

const (
	// StatusUnverified is the state of new or replaced credentials, until a test.
	StatusUnverified    Status = "unverified"
	StatusActive        Status = "active"
	StatusMisconfigured Status = "misconfigured"
	StatusUnreachable   Status = "unreachable"
)

// Integration is a configured connection to an observability platform for one
// environment. It never carries the credential.
type Integration struct {
	ID             string
	ApplicationID  string
	EnvironmentID  string
	Platform       Platform
	URL            string
	Status         Status
	StatusMessage  string
	LastVerifiedAt *time.Time
	// ManagementZone scopes the integration to the services of a Dynatrace
	// management zone; empty means unscoped.
	ManagementZone string
}

// StoredIntegration is an Integration with its sealed credential.
type StoredIntegration struct {
	Integration
	SealedToken        []byte
	Nonce              []byte
	KeyVersion         int
	CredentialsVersion int
}

// NewIntegration is what the repository stores for a set or replaced
// integration.
type NewIntegration struct {
	ApplicationID string
	EnvironmentID string
	Platform      Platform
	URL           string
	SealedToken   []byte
	Nonce         []byte
	KeyVersion    int
}

// Check is the outcome of testing an Integration.
type Check struct {
	Status  Status
	Message string
	At      time.Time
}

// IntegrationRepository is the part of the persistence that deals with
// integrations. State changes record their audit entry in the same transaction.
type IntegrationRepository interface {
	// SetIntegration creates the integration of the environment and platform,
	// or replaces its credentials and resets it to unverified.
	SetIntegration(ctx context.Context, in NewIntegration, by identity.Change) (Integration, error)
	// RemoveIntegration returns NotFound when it does not exist or was removed.
	RemoveIntegration(ctx context.Context, id string, by identity.Change) error
	// SetIntegrationScope changes only the scope: credentials and status stay.
	SetIntegrationScope(ctx context.Context, id, managementZone string, by identity.Change) (Integration, error)
	GetIntegration(ctx context.Context, id string) (StoredIntegration, error)
	FindIntegration(ctx context.Context, applicationID, environmentID string, platform Platform) (StoredIntegration, error)
	// RecordCheck stores a test outcome unless the credentials were replaced
	// since credentialsVersion; applied reports whether it was stored.
	RecordCheck(ctx context.Context, id string, credentialsVersion int, check Check, by identity.Change) (integration Integration, applied bool, err error)
	IsAssigned(ctx context.Context, applicationID, userID string) (bool, error)
}

// Sealer protects credentials at rest.
type Sealer interface {
	Seal(plaintext, aad []byte) (sealed, nonce []byte, err error)
	Open(sealed, nonce, aad []byte) ([]byte, error)
}

// SetIntegrationInput is an ADMIN's request to configure an integration.
type SetIntegrationInput struct {
	ApplicationID string
	EnvironmentID string
	Platform      string
	URL           string
	Token         string
}

// ErrIntegrationUnavailable means an integration cannot be used for a query:
// it is not active or its credentials cannot be read.
var ErrIntegrationUnavailable = errors.New("integration unavailable")

// healthQuery is a read that needs no data, to check the credentials without
// depending on which signals the tenant holds. Grafana's connector answers its
// health signal by listing the data sources, so the text only names the check.
var healthQuery = map[Platform]string{
	PlatformDynatrace: "data record(ok = true)",
	PlatformGrafana:   "list data sources",
}

// scopeCountQuery counts the services a scope matches.
var scopeCountQuery = map[Platform]func(zone string) string{
	PlatformDynatrace: func(zone string) string {
		return "fetch dt.entity.service | filter in(" + dql.String(zone) + ", managementZones) | summarize n = count()"
	},
}

const checkTimeout = 30 * time.Second

func integrationAAD(environmentID string, p Platform) []byte {
	return []byte("integration:" + environmentID + ":" + string(p))
}

func (s *Service) connectorFor(p Platform) (connector.Connector, error) {
	c, ok := s.connectors[p]
	if !ok {
		return nil, Invalid("platform " + string(p) + " is not supported")
	}
	return c, nil
}

// SetIntegration configures the integration of an environment, replacing the
// credentials of an existing one. The token is sealed here and never returned.
// Nothing is sent to the platform: the integration starts unverified.
func (s *Service) SetIntegration(ctx context.Context, actorID string, in SetIntegrationInput) (Integration, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Integration{}, err
	}
	platform, err := ParsePlatform(in.Platform)
	if err != nil {
		return Integration{}, err
	}
	conn, err := s.connectorFor(platform)
	if err != nil {
		return Integration{}, err
	}
	creds := connector.Credentials{URL: strings.TrimRight(strings.TrimSpace(in.URL), "/"), Token: strings.TrimSpace(in.Token)}
	if err := conn.Validate(creds); err != nil {
		var ce *connector.Error
		if errors.As(err, &ce) {
			return Integration{}, Invalid(ce.Message)
		}
		return Integration{}, err
	}
	sealed, nonce, err := s.sealer.Seal([]byte(creds.Token), integrationAAD(in.EnvironmentID, platform))
	if err != nil {
		return Integration{}, err
	}
	return s.repo.SetIntegration(ctx, NewIntegration{
		ApplicationID: in.ApplicationID,
		EnvironmentID: in.EnvironmentID,
		Platform:      platform,
		URL:           creds.URL,
		SealedToken:   sealed,
		Nonce:         nonce,
		KeyVersion:    secrets.Version,
	}, s.change(actorID))
}

// maxZoneLen bounds a management zone name.
const maxZoneLen = 200

// SetIntegrationScope scopes an integration to a management zone, or clears
// the scope with an empty name. Credentials and status are untouched.
func (s *Service) SetIntegrationScope(ctx context.Context, actorID, id, managementZone string) (Integration, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Integration{}, err
	}
	stored, err := s.repo.GetIntegration(ctx, id)
	if err != nil {
		return Integration{}, err
	}
	if stored.Platform != PlatformDynatrace {
		return Integration{}, Invalid("the management zone scope applies to dynatrace integrations only")
	}
	zone := strings.TrimSpace(managementZone)
	if len([]rune(zone)) > maxZoneLen {
		return Integration{}, Invalid(fmt.Sprintf("management zone must have at most %d characters", maxZoneLen))
	}
	if strings.ContainsAny(zone, "\\\"{}$") || strings.IndexFunc(zone, unicode.IsControl) >= 0 {
		return Integration{}, Invalid("management zone must not contain control characters, quotes, backslashes, braces or $")
	}
	return s.repo.SetIntegrationScope(ctx, id, zone, s.change(actorID))
}

// RemoveIntegration removes an integration. Past audit entries stay.
func (s *Service) RemoveIntegration(ctx context.Context, actorID, id string) error {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return err
	}
	return s.repo.RemoveIntegration(ctx, id, s.change(actorID))
}

// TestIntegration checks an integration with its connector and records
// whether it is active, misconfigured or unreachable. A failed test never
// touches the stored credentials.
func (s *Service) TestIntegration(ctx context.Context, actorID, id string) (Integration, error) {
	if err := s.auth.RequireAdmin(ctx, actorID); err != nil {
		return Integration{}, err
	}
	stored, err := s.repo.GetIntegration(ctx, id)
	if err != nil {
		return Integration{}, err
	}
	conn, err := s.connectorFor(stored.Platform)
	if err != nil {
		return Integration{}, err
	}

	check := Check{At: s.now()}
	creds, err := s.open(stored)
	if err != nil {
		s.log.Error("integration credentials cannot be decrypted: was the encryption key changed?", "integration_id", id)
		check.Status, check.Message = StatusMisconfigured, "the stored credentials cannot be decrypted: enter them again"
	} else {
		now := s.now()
		ev, qerr := conn.Query(ctx, creds, connector.Request{
			Signal: "health",
			Query:  healthQuery[stored.Platform],
			Window: connector.Window{Start: now.Add(-time.Minute), End: now},
			Limits: connector.Limits{MaxRecords: 1, Timeout: checkTimeout},
		})
		check.Status, check.Message, err = outcome(qerr)
		if err != nil {
			return Integration{}, err
		}
		if check.Status == "" {
			return Integration{}, Invalid(check.Message)
		}
		if check.Status == StatusActive && stored.ManagementZone != "" {
			check.Message = s.scopeNote(ctx, conn, creds, stored)
		}
		if check.Status == StatusActive && stored.Platform == PlatformGrafana {
			check.Message = dataSourceNote(ev)
		}
	}

	updated, applied, err := s.repo.RecordCheck(ctx, id, stored.CredentialsVersion, check, s.change(actorID))
	if err != nil {
		return Integration{}, err
	}
	if !applied {
		return Integration{}, Conflict("the credentials were replaced while the test was running: test again")
	}
	return updated, nil
}

// scopeNote tells an ADMIN how many services the integration's scope matches.
// It is information, not an outcome: failing to count never fails the test.
func (s *Service) scopeNote(ctx context.Context, conn connector.Connector, creds connector.Credentials, stored StoredIntegration) string {
	build, ok := scopeCountQuery[stored.Platform]
	if !ok {
		return ""
	}
	now := s.now()
	ev, err := conn.Query(ctx, creds, connector.Request{
		Signal: "scope",
		Query:  build(stored.ManagementZone),
		Window: connector.Window{Start: now.Add(-time.Minute), End: now},
		Limits: connector.Limits{MaxRecords: 1, Timeout: checkTimeout},
	})
	if err != nil || len(ev.Data) == 0 {
		return "the scope could not be checked"
	}
	n, ok := toInt(ev.Data[0]["n"])
	switch {
	case !ok:
		return "the scope could not be checked"
	case n == 0:
		return "warning: the management zone matches no services"
	case n == 1:
		return "the scope matches 1 service"
	default:
		return fmt.Sprintf("the scope matches %d services", n)
	}
}

// dataSourceNote tells an ADMIN which data sources Grafana showed the token.
// Having none that can be read is a warning, not a failed test.
func dataSourceNote(ev connector.Evidence) string {
	var names []string
	for _, row := range ev.Data {
		name, _ := row["name"].(string)
		typ, _ := row["type"].(string)
		if name != "" {
			names = append(names, name+" ("+typ+")")
		}
	}
	if len(names) == 0 {
		return "warning: the token can read no Prometheus or Loki data source"
	}
	return "data sources: " + strings.Join(names, ", ")
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// outcome maps a connector result to an integration status. A request the
// connector rejected before sending anything is not an outcome of the
// integration: it comes back with no status, for the caller to report as a
// validation error. An error that is not a classified connector failure, such
// as the caller going away, is returned as err.
func outcome(err error) (Status, string, error) {
	if err == nil {
		return StatusActive, "", nil
	}
	var ce *connector.Error
	if !errors.As(err, &ce) {
		return "", "", err
	}
	switch ce.Kind {
	case connector.KindInvalidRequest:
		return "", ce.Message, nil
	case connector.KindMisconfigured, connector.KindInvalidQuery:
		return StatusMisconfigured, ce.Message, nil
	default:
		return StatusUnreachable, ce.Message, nil
	}
}

// Resolved is what a connector call needs, plus which integration it comes
// from so a report can record the integration and never the credential.
type Resolved struct {
	IntegrationID string
	Platform      Platform
	Credentials   connector.Credentials
	// ManagementZone is the integration's scope; empty when unscoped.
	ManagementZone string
}

// ResolveCredentials returns the decrypted credentials of an environment's
// integration for a user acting on an application. The user must be an active
// ADMIN or assigned to the application, and the integration must be active.
// It is the only path that returns a decrypted token.
func (s *Service) ResolveCredentials(ctx context.Context, userID, applicationID, environmentID string, platform Platform) (Resolved, error) {
	if err := s.requireAccess(ctx, userID, applicationID); err != nil {
		return Resolved{}, err
	}
	stored, err := s.repo.FindIntegration(ctx, applicationID, environmentID, platform)
	if err != nil {
		return Resolved{}, err
	}
	if stored.Status != StatusActive {
		return Resolved{}, fmt.Errorf("%w: the %s integration is %s", ErrIntegrationUnavailable, platform, stored.Status)
	}
	creds, err := s.open(stored)
	if err != nil {
		s.log.Error("integration credentials cannot be decrypted: was the encryption key changed?", "integration_id", stored.ID)
		return Resolved{}, fmt.Errorf("%w: %w", ErrIntegrationUnavailable, err)
	}
	return Resolved{IntegrationID: stored.ID, Platform: platform, Credentials: creds, ManagementZone: stored.ManagementZone}, nil
}

// requireAccess lets an active ADMIN, or a user assigned to the application,
// through. Anyone else learns nothing about the application: NotFound.
func (s *Service) requireAccess(ctx context.Context, userID, applicationID string) error {
	u, err := s.auth.Authenticate(ctx, userID)
	if err != nil {
		return err
	}
	if u.Role == identity.RoleAdmin {
		return nil
	}
	assigned, err := s.repo.IsAssigned(ctx, applicationID, userID)
	if err != nil {
		return err
	}
	if !assigned {
		return NotFound("application")
	}
	return nil
}

// ResolveEnvironment finds the environment a user asks about, on an
// application they may reach. The environment may be left out when the
// application has exactly one.
func (s *Service) ResolveEnvironment(ctx context.Context, userID, applicationID, environmentID string) (Environment, error) {
	if err := s.requireAccess(ctx, userID, applicationID); err != nil {
		return Environment{}, err
	}
	app, err := s.repo.GetApplication(ctx, applicationID)
	if err != nil {
		return Environment{}, err
	}
	if environmentID == "" {
		switch len(app.Environments) {
		case 0:
			return Environment{}, NotFound("environment")
		case 1:
			return app.Environments[0], nil
		default:
			return Environment{}, Invalid(fmt.Sprintf("the application has %d environments: environment_id is required", len(app.Environments)))
		}
	}
	for _, e := range app.Environments {
		if e.ID == environmentID {
			return e, nil
		}
	}
	return Environment{}, NotFound("environment")
}

// ResolveApplication returns an application a user may reach: an active ADMIN
// or a user assigned to it. Anyone else learns nothing about it: NotFound.
func (s *Service) ResolveApplication(ctx context.Context, userID, applicationID string) (Application, error) {
	if err := s.requireAccess(ctx, userID, applicationID); err != nil {
		return Application{}, err
	}
	return s.repo.GetApplication(ctx, applicationID)
}

func (s *Service) open(stored StoredIntegration) (connector.Credentials, error) {
	token, err := s.sealer.Open(stored.SealedToken, stored.Nonce, integrationAAD(stored.EnvironmentID, stored.Platform))
	if err != nil {
		return connector.Credentials{}, err
	}
	return connector.Credentials{URL: stored.URL, Token: string(token)}, nil
}

// Host is the host of an integration URL, which is all an audit entry records
// about it.
func Host(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}
