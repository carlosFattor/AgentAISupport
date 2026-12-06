package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

var _ identity.Repository = (*Store)(nil)

const userColumns = `u.id::text, u.display_name, u.email, u.active, r.role`

func scanUser(row pgx.Row) (identity.User, error) {
	var u identity.User
	var role string
	if err := row.Scan(&u.ID, &u.DisplayName, &u.Email, &u.Active, &role); err != nil {
		return identity.User{}, err
	}
	u.Role = identity.Role(role)
	return u, nil
}

func (s *Store) SignIn(ctx context.Context, in identity.SignInInput) (identity.User, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return identity.User{}, fmt.Errorf("beginning sign-in: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize concurrent first logins of the same identity so exactly one
	// user is created. A lock-key collision between identities is harmless.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text || '|' || $2::text, 0))`,
		in.Provider, in.Subject); err != nil {
		return identity.User{}, fmt.Errorf("locking identity: %w", err)
	}

	var userID string
	err = tx.QueryRow(ctx, `SELECT user_id::text FROM user_identities WHERE provider = $1 AND subject = $2`,
		in.Provider, in.Subject).Scan(&userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := tx.QueryRow(ctx,
			`INSERT INTO users (display_name, email) VALUES ($1, $2) RETURNING id::text`,
			in.DisplayName, in.Email).Scan(&userID); err != nil {
			return identity.User{}, fmt.Errorf("creating user: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_identities (provider, subject, user_id) VALUES ($1, $2, $3)`,
			in.Provider, in.Subject, userID); err != nil {
			return identity.User{}, fmt.Errorf("creating identity: %w", err)
		}
		role := identity.RoleUser
		if in.ForceRole != "" {
			role = in.ForceRole
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_roles (user_id, role) VALUES ($1, $2)`, userID, string(role)); err != nil {
			return identity.User{}, fmt.Errorf("creating role: %w", err)
		}
	case err != nil:
		return identity.User{}, fmt.Errorf("looking up identity: %w", err)
	default:
		if _, err := tx.Exec(ctx,
			`UPDATE users SET display_name = $2, email = $3, updated_at = now() WHERE id = $1`,
			userID, in.DisplayName, in.Email); err != nil {
			return identity.User{}, fmt.Errorf("refreshing profile: %w", err)
		}
		if in.ForceRole != "" {
			if _, err := tx.Exec(ctx, `UPDATE user_roles SET role = $2 WHERE user_id = $1`,
				userID, string(in.ForceRole)); err != nil {
				return identity.User{}, fmt.Errorf("applying role: %w", err)
			}
		}
	}

	u, err := scanUser(tx.QueryRow(ctx,
		`SELECT `+userColumns+` FROM users u JOIN user_roles r ON r.user_id = u.id WHERE u.id = $1`, userID))
	if err != nil {
		return identity.User{}, fmt.Errorf("reading user: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.User{}, fmt.Errorf("committing sign-in: %w", err)
	}
	return u, nil
}

func (s *Store) Get(ctx context.Context, id string) (identity.User, error) {
	if !validID(id) {
		return identity.User{}, identity.ErrNotFound
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	u, err := scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userColumns+` FROM users u JOIN user_roles r ON r.user_id = u.id WHERE u.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.User{}, identity.ErrNotFound
	}
	if err != nil {
		return identity.User{}, fmt.Errorf("reading user: %w", err)
	}
	return u, nil
}

func (s *Store) List(ctx context.Context) ([]identity.User, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	rows, err := s.pool.Query(ctx,
		`SELECT `+userColumns+` FROM users u JOIN user_roles r ON r.user_id = u.id ORDER BY u.created_at, u.id`)
	if err != nil {
		return nil, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()
	users := []identity.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("reading user: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading users: %w", err)
	}
	return users, nil
}

func (s *Store) SetRole(ctx context.Context, id string, role identity.Role) error {
	if !validID(id) {
		return identity.ErrNotFound
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `UPDATE user_roles SET role = $2 WHERE user_id = $1`, id, string(role))
	if err != nil {
		return fmt.Errorf("setting role: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return identity.ErrNotFound
	}
	return nil
}

func (s *Store) SetActive(ctx context.Context, id string, active bool) error {
	if !validID(id) {
		return identity.ErrNotFound
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `UPDATE users SET active = $2, updated_at = now() WHERE id = $1`, id, active)
	if err != nil {
		return fmt.Errorf("setting active status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return identity.ErrNotFound
	}
	return nil
}
