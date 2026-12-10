package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

const integrationColumns = `id::text, application_id::text, environment_id::text, platform, url, status,
	status_message, last_verified_at, sealed_token, nonce, key_version, credentials_version, management_zone`

func scanStoredIntegration(row pgx.Row) (catalog.StoredIntegration, error) {
	var in catalog.StoredIntegration
	var platform, status string
	err := row.Scan(&in.ID, &in.ApplicationID, &in.EnvironmentID, &platform, &in.URL, &status,
		&in.StatusMessage, &in.LastVerifiedAt, &in.SealedToken, &in.Nonce, &in.KeyVersion, &in.CredentialsVersion, &in.ManagementZone)
	in.Platform, in.Status = catalog.Platform(platform), catalog.Status(status)
	return in, err
}

func (s *Store) SetIntegration(ctx context.Context, in catalog.NewIntegration, by identity.Change) (catalog.Integration, error) {
	if !validID(in.ApplicationID) {
		return catalog.Integration{}, catalog.NotFound("application")
	}
	if !validID(in.EnvironmentID) {
		return catalog.Integration{}, catalog.NotFound("environment")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Integration{}, fmt.Errorf("beginning integration change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Locking the environment serializes concurrent changes to its integrations.
	var locked string
	err = tx.QueryRow(ctx, `SELECT id::text FROM environments WHERE id = $1 AND application_id = $2 FOR UPDATE`,
		in.EnvironmentID, in.ApplicationID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Integration{}, catalog.NotFound("environment")
	}
	if err != nil {
		return catalog.Integration{}, fmt.Errorf("reading environment: %w", err)
	}

	action := audit.ActionCreateIntegration
	var id string
	err = tx.QueryRow(ctx, `SELECT id::text FROM integrations
		WHERE environment_id = $1 AND platform = $2 AND removed_at IS NULL FOR UPDATE`,
		in.EnvironmentID, string(in.Platform)).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = tx.QueryRow(ctx, `INSERT INTO integrations
			(application_id, environment_id, platform, url, sealed_token, nonce, key_version, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING id::text`,
			in.ApplicationID, in.EnvironmentID, string(in.Platform), in.URL, in.SealedToken, in.Nonce, in.KeyVersion, by.At).Scan(&id)
		if err != nil {
			return catalog.Integration{}, fmt.Errorf("creating integration: %w", err)
		}
	case err != nil:
		return catalog.Integration{}, fmt.Errorf("reading integration: %w", err)
	default:
		action = audit.ActionReplaceIntegration
		if _, err := tx.Exec(ctx, `UPDATE integrations SET url = $2, sealed_token = $3, nonce = $4, key_version = $5,
			credentials_version = credentials_version + 1, status = 'unverified', status_message = '',
			last_verified_at = NULL, updated_at = $6 WHERE id = $1`,
			id, in.URL, in.SealedToken, in.Nonce, in.KeyVersion, by.At); err != nil {
			return catalog.Integration{}, fmt.Errorf("replacing credentials: %w", err)
		}
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: action,
		ResourceType: audit.ResourceIntegration, ResourceID: id,
		Details: map[string]any{
			"application_id": in.ApplicationID, "environment_id": in.EnvironmentID,
			"platform": string(in.Platform), "host": catalog.Host(in.URL),
		},
	}); err != nil {
		return catalog.Integration{}, err
	}
	var zone string
	if err := tx.QueryRow(ctx, `SELECT management_zone FROM integrations WHERE id = $1`, id).Scan(&zone); err != nil {
		return catalog.Integration{}, fmt.Errorf("reading integration scope: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Integration{}, fmt.Errorf("committing integration change: %w", err)
	}
	return catalog.Integration{
		ID: id, ApplicationID: in.ApplicationID, EnvironmentID: in.EnvironmentID, Platform: in.Platform,
		URL: in.URL, Status: catalog.StatusUnverified, ManagementZone: zone,
	}, nil
}

func (s *Store) SetIntegrationScope(ctx context.Context, id, managementZone string, by identity.Change) (catalog.Integration, error) {
	if !validID(id) {
		return catalog.Integration{}, catalog.NotFound("integration")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Integration{}, fmt.Errorf("beginning scope change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous string
	err = tx.QueryRow(ctx, `SELECT management_zone FROM integrations WHERE id = $1 AND removed_at IS NULL FOR UPDATE`, id).Scan(&previous)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Integration{}, catalog.NotFound("integration")
	}
	if err != nil {
		return catalog.Integration{}, fmt.Errorf("reading integration: %w", err)
	}
	in, err := scanStoredIntegration(tx.QueryRow(ctx, `UPDATE integrations SET management_zone = $2, updated_at = $3
		WHERE id = $1 RETURNING `+integrationColumns, id, managementZone, by.At))
	if err != nil {
		return catalog.Integration{}, fmt.Errorf("setting scope: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionSetIntegrationScope,
		ResourceType: audit.ResourceIntegration, ResourceID: id,
		Details: map[string]any{"application_id": in.ApplicationID, "from": previous, "management_zone": managementZone},
	}); err != nil {
		return catalog.Integration{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Integration{}, fmt.Errorf("committing scope change: %w", err)
	}
	return in.Integration, nil
}

func (s *Store) RemoveIntegration(ctx context.Context, id string, by identity.Change) error {
	if !validID(id) {
		return catalog.NotFound("integration")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning integration removal: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var applicationID, environmentID, platform string
	err = tx.QueryRow(ctx, `UPDATE integrations SET removed_at = $2, updated_at = $2
		WHERE id = $1 AND removed_at IS NULL RETURNING application_id::text, environment_id::text, platform`,
		id, by.At).Scan(&applicationID, &environmentID, &platform)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.NotFound("integration")
	}
	if err != nil {
		return fmt.Errorf("removing integration: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionRemoveIntegration,
		ResourceType: audit.ResourceIntegration, ResourceID: id,
		Details: map[string]any{"application_id": applicationID, "environment_id": environmentID, "platform": platform},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing integration removal: %w", err)
	}
	return nil
}

func (s *Store) GetIntegration(ctx context.Context, id string) (catalog.StoredIntegration, error) {
	if !validID(id) {
		return catalog.StoredIntegration{}, catalog.NotFound("integration")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	in, err := scanStoredIntegration(s.pool.QueryRow(ctx,
		`SELECT `+integrationColumns+` FROM integrations WHERE id = $1 AND removed_at IS NULL`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.StoredIntegration{}, catalog.NotFound("integration")
	}
	if err != nil {
		return catalog.StoredIntegration{}, fmt.Errorf("reading integration: %w", err)
	}
	return in, nil
}

func (s *Store) FindIntegration(ctx context.Context, applicationID, environmentID string, platform catalog.Platform) (catalog.StoredIntegration, error) {
	if !validID(applicationID) || !validID(environmentID) {
		return catalog.StoredIntegration{}, catalog.NotFound("integration")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	in, err := scanStoredIntegration(s.pool.QueryRow(ctx, `SELECT `+integrationColumns+` FROM integrations
		WHERE application_id = $1 AND environment_id = $2 AND platform = $3 AND removed_at IS NULL`,
		applicationID, environmentID, string(platform)))
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.StoredIntegration{}, catalog.NotFound("integration")
	}
	if err != nil {
		return catalog.StoredIntegration{}, fmt.Errorf("reading integration: %w", err)
	}
	return in, nil
}

func (s *Store) RecordCheck(ctx context.Context, id string, credentialsVersion int, check catalog.Check, by identity.Change) (catalog.Integration, bool, error) {
	if !validID(id) {
		return catalog.Integration{}, false, catalog.NotFound("integration")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return catalog.Integration{}, false, fmt.Errorf("beginning integration check: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	verified := any(nil)
	if check.Status == catalog.StatusActive {
		verified = check.At
	}
	// last_verified_at keeps the time of the last successful check.
	in, err := scanStoredIntegration(tx.QueryRow(ctx, `UPDATE integrations
		SET status = $3, status_message = $4, last_verified_at = COALESCE($5, last_verified_at), updated_at = $6
		WHERE id = $1 AND credentials_version = $2 AND removed_at IS NULL
		RETURNING `+integrationColumns,
		id, credentialsVersion, string(check.Status), check.Message, verified, check.At))
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM integrations WHERE id = $1 AND removed_at IS NULL)`, id).Scan(&exists); err != nil {
			return catalog.Integration{}, false, fmt.Errorf("reading integration: %w", err)
		}
		if !exists {
			return catalog.Integration{}, false, catalog.NotFound("integration")
		}
		// The test ran and reached the platform, so it is audited even though its
		// result was discarded because the credentials changed meanwhile.
		if err := insertAudit(ctx, tx, audit.Entry{
			OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionTestIntegration,
			ResourceType: audit.ResourceIntegration, ResourceID: id,
			Details: map[string]any{"status": string(check.Status), "discarded": true},
		}); err != nil {
			return catalog.Integration{}, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return catalog.Integration{}, false, fmt.Errorf("committing integration check: %w", err)
		}
		return catalog.Integration{}, false, nil
	}
	if err != nil {
		return catalog.Integration{}, false, fmt.Errorf("recording check: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionTestIntegration,
		ResourceType: audit.ResourceIntegration, ResourceID: id,
		Details: map[string]any{"application_id": in.ApplicationID, "platform": string(in.Platform), "status": string(check.Status)},
	}); err != nil {
		return catalog.Integration{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.Integration{}, false, fmt.Errorf("committing integration check: %w", err)
	}
	return in.Integration, true, nil
}

func (s *Store) IsAssigned(ctx context.Context, applicationID, userID string) (bool, error) {
	if !validID(applicationID) || !validID(userID) {
		return false, nil
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	var ok bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM application_users WHERE application_id = $1 AND user_id = $2)`,
		applicationID, userID).Scan(&ok); err != nil {
		return false, fmt.Errorf("reading assignment: %w", err)
	}
	return ok, nil
}
