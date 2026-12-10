package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

var _ catalog.Repository = (*Store)(nil)

// isUniqueViolation reports a violation of the named unique index.
func isUniqueViolation(err error, index string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == index
}

func (s *Store) CreateApplication(ctx context.Context, name string, environments []string, by identity.Change) (catalog.Application, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Application{}, fmt.Errorf("beginning application creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	app := catalog.Application{Name: name, Environments: []catalog.Environment{}}
	err = tx.QueryRow(ctx, `INSERT INTO applications (name, created_at, updated_at) VALUES ($1, $2, $2) RETURNING id::text`,
		name, by.At).Scan(&app.ID)
	if isUniqueViolation(err, "applications_name_idx") {
		return catalog.Application{}, catalog.Conflict("an application with this name already exists")
	}
	if err != nil {
		return catalog.Application{}, fmt.Errorf("creating application: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionCreateApplication,
		ResourceType: audit.ResourceApplication, ResourceID: app.ID, Details: map[string]any{"name": name},
	}); err != nil {
		return catalog.Application{}, err
	}
	for _, envName := range environments {
		env, err := insertEnvironment(ctx, tx, app.ID, envName, by)
		if err != nil {
			return catalog.Application{}, err
		}
		app.Environments = append(app.Environments, env)
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Application{}, fmt.Errorf("committing application creation: %w", err)
	}
	return app, nil
}

func insertEnvironment(ctx context.Context, tx pgx.Tx, applicationID, name string, by identity.Change) (catalog.Environment, error) {
	env := catalog.Environment{ApplicationID: applicationID, Name: name}
	err := tx.QueryRow(ctx,
		`INSERT INTO environments (application_id, name, created_at, updated_at) VALUES ($1, $2, $3, $3) RETURNING id::text`,
		applicationID, name, by.At).Scan(&env.ID)
	if isUniqueViolation(err, "environments_name_idx") {
		return catalog.Environment{}, catalog.Conflict("the application already has an environment named " + name)
	}
	if err != nil {
		return catalog.Environment{}, fmt.Errorf("creating environment: %w", err)
	}
	return env, insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionCreateEnvironment,
		ResourceType: audit.ResourceEnvironment, ResourceID: env.ID,
		Details: map[string]any{"application_id": applicationID, "name": name},
	})
}

func (s *Store) AddEnvironment(ctx context.Context, applicationID, name string, by identity.Change) (catalog.Environment, error) {
	if !validID(applicationID) {
		return catalog.Environment{}, catalog.NotFound("application")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Environment{}, fmt.Errorf("beginning environment creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM applications WHERE id = $1)`, applicationID).Scan(&exists); err != nil {
		return catalog.Environment{}, fmt.Errorf("reading application: %w", err)
	}
	if !exists {
		return catalog.Environment{}, catalog.NotFound("application")
	}
	env, err := insertEnvironment(ctx, tx, applicationID, name, by)
	if err != nil {
		return catalog.Environment{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Environment{}, fmt.Errorf("committing environment creation: %w", err)
	}
	return env, nil
}

func (s *Store) RenameEnvironment(ctx context.Context, id, name string, by identity.Change) (catalog.Environment, error) {
	if !validID(id) {
		return catalog.Environment{}, catalog.NotFound("environment")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Environment{}, fmt.Errorf("beginning environment rename: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	env := catalog.Environment{ID: id, Name: name}
	var previous string
	err = tx.QueryRow(ctx, `SELECT application_id::text, name FROM environments WHERE id = $1 FOR UPDATE`, id).
		Scan(&env.ApplicationID, &previous)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Environment{}, catalog.NotFound("environment")
	}
	if err != nil {
		return catalog.Environment{}, fmt.Errorf("reading environment: %w", err)
	}
	_, err = tx.Exec(ctx, `UPDATE environments SET name = $2, updated_at = $3 WHERE id = $1`, id, name, by.At)
	if isUniqueViolation(err, "environments_name_idx") {
		return catalog.Environment{}, catalog.Conflict("the application already has an environment named " + name)
	}
	if err != nil {
		return catalog.Environment{}, fmt.Errorf("renaming environment: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionUpdateEnvironment,
		ResourceType: audit.ResourceEnvironment, ResourceID: id,
		Details: map[string]any{"application_id": env.ApplicationID, "from": previous, "to": name},
	}); err != nil {
		return catalog.Environment{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Environment{}, fmt.Errorf("committing environment rename: %w", err)
	}
	return env, nil
}

func (s *Store) RenameApplication(ctx context.Context, id, name string, by identity.Change) (catalog.Application, error) {
	if !validID(id) {
		return catalog.Application{}, catalog.NotFound("application")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Application{}, fmt.Errorf("beginning application rename: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous string
	err = tx.QueryRow(ctx, `SELECT name FROM applications WHERE id = $1 FOR UPDATE`, id).Scan(&previous)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Application{}, catalog.NotFound("application")
	}
	if err != nil {
		return catalog.Application{}, fmt.Errorf("reading application: %w", err)
	}
	_, err = tx.Exec(ctx, `UPDATE applications SET name = $2, updated_at = $3 WHERE id = $1`, id, name, by.At)
	if isUniqueViolation(err, "applications_name_idx") {
		return catalog.Application{}, catalog.Conflict("an application with this name already exists")
	}
	if err != nil {
		return catalog.Application{}, fmt.Errorf("renaming application: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionUpdateApplication,
		ResourceType: audit.ResourceApplication, ResourceID: id,
		Details: map[string]any{"from": previous, "to": name},
	}); err != nil {
		return catalog.Application{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Application{}, fmt.Errorf("committing application rename: %w", err)
	}
	apps, err := s.applications(ctx, `WHERE a.id = $1`, id)
	if err != nil || len(apps) == 0 {
		return catalog.Application{}, fmt.Errorf("reading renamed application: %w", err)
	}
	return apps[0], nil
}

func (s *Store) ListApplications(ctx context.Context) ([]catalog.Application, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	apps, err := s.applications(ctx, ``)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT au.application_id::text, u.id::text, u.display_name
		FROM application_users au JOIN users u ON u.id = au.user_id
		ORDER BY au.assigned_at, u.id`)
	if err != nil {
		return nil, fmt.Errorf("listing assignees: %w", err)
	}
	defer rows.Close()
	byID := make(map[string]*catalog.Application, len(apps))
	for i := range apps {
		apps[i].Assignees = []catalog.Assignee{}
		byID[apps[i].ID] = &apps[i]
	}
	for rows.Next() {
		var appID string
		var a catalog.Assignee
		if err := rows.Scan(&appID, &a.UserID, &a.DisplayName); err != nil {
			return nil, fmt.Errorf("reading assignee: %w", err)
		}
		if app, ok := byID[appID]; ok {
			app.Assignees = append(app.Assignees, a)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading assignees: %w", err)
	}
	return apps, nil
}

func (s *Store) GetApplication(ctx context.Context, id string) (catalog.Application, error) {
	if !validID(id) {
		return catalog.Application{}, catalog.NotFound("application")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	apps, err := s.applications(ctx, `WHERE a.id = $1`, id)
	if err != nil {
		return catalog.Application{}, err
	}
	if len(apps) == 0 {
		return catalog.Application{}, catalog.NotFound("application")
	}
	return apps[0], nil
}

func (s *Store) ListApplicationsFor(ctx context.Context, userID string) ([]catalog.Application, error) {
	if !validID(userID) {
		return []catalog.Application{}, nil
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	return s.applications(ctx, `WHERE a.id IN (SELECT application_id FROM application_users WHERE user_id = $1)`, userID)
}

func (s *Store) Assign(ctx context.Context, applicationID, userID string, by identity.Change) error {
	return s.changeAssignment(ctx, applicationID, userID, by, true)
}

func (s *Store) Unassign(ctx context.Context, applicationID, userID string, by identity.Change) error {
	return s.changeAssignment(ctx, applicationID, userID, by, false)
}

func (s *Store) changeAssignment(ctx context.Context, applicationID, userID string, by identity.Change, assign bool) error {
	if !validID(applicationID) {
		return catalog.NotFound("application")
	}
	if !validID(userID) {
		return catalog.NotFound("user")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning assignment change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM applications WHERE id = $1)`, applicationID).Scan(&exists); err != nil {
		return fmt.Errorf("reading application: %w", err)
	}
	if !exists {
		return catalog.NotFound("application")
	}

	var tag pgconn.CommandTag
	action := audit.ActionAssignApplication
	if assign {
		tag, err = tx.Exec(ctx, `INSERT INTO application_users (application_id, user_id, assigned_at)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, applicationID, userID, by.At)
	} else {
		action = audit.ActionUnassignApplication
		tag, err = tx.Exec(ctx, `DELETE FROM application_users WHERE application_id = $1 AND user_id = $2`, applicationID, userID)
	}
	if err != nil {
		return fmt.Errorf("changing assignment: %w", err)
	}
	if tag.RowsAffected() > 0 {
		if err := insertAudit(ctx, tx, audit.Entry{
			OccurredAt: by.At, ActorUserID: by.ActorID, Action: action,
			ResourceType: audit.ResourceApplication, ResourceID: applicationID,
			Details: map[string]any{"user_id": userID},
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing assignment change: %w", err)
	}
	return nil
}

// applications reads applications, oldest first, with their environments in
// creation order and the integrations that were not removed. where may filter
// on the alias a.
func (s *Store) applications(ctx context.Context, where string, args ...any) ([]catalog.Application, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id::text, a.name, e.id::text, e.name,
		       i.id::text, i.platform, i.url, i.status, i.status_message, i.last_verified_at, i.management_zone
		FROM applications a
		LEFT JOIN environments e ON e.application_id = a.id
		LEFT JOIN integrations i ON i.environment_id = e.id AND i.removed_at IS NULL
		`+where+`
		ORDER BY a.seq, e.seq, i.platform`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing applications: %w", err)
	}
	defer rows.Close()

	apps := []catalog.Application{}
	for rows.Next() {
		var appID, appName string
		var envID, envName, intID, platform, url, status, message, zone *string
		var verified *time.Time
		if err := rows.Scan(&appID, &appName, &envID, &envName, &intID, &platform, &url, &status, &message, &verified, &zone); err != nil {
			return nil, fmt.Errorf("reading application: %w", err)
		}
		if len(apps) == 0 || apps[len(apps)-1].ID != appID {
			apps = append(apps, catalog.Application{ID: appID, Name: appName, Environments: []catalog.Environment{}})
		}
		if envID == nil {
			continue
		}
		app := &apps[len(apps)-1]
		if len(app.Environments) == 0 || app.Environments[len(app.Environments)-1].ID != *envID {
			app.Environments = append(app.Environments, catalog.Environment{
				ID: *envID, ApplicationID: appID, Name: *envName, Integrations: []catalog.Integration{},
			})
		}
		if intID != nil {
			env := &app.Environments[len(app.Environments)-1]
			env.Integrations = append(env.Integrations, catalog.Integration{
				ID: *intID, ApplicationID: appID, EnvironmentID: *envID, Platform: catalog.Platform(*platform),
				URL: *url, Status: catalog.Status(*status), StatusMessage: *message, LastVerifiedAt: verified,
				ManagementZone: *zone,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading applications: %w", err)
	}
	return apps, nil
}
