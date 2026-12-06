package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrClientLimit means the registered-client cap has been reached.
var ErrClientLimit = errors.New("registered client limit reached")

type Client struct {
	ID           string
	RedirectURIs []string
}

// Login is a pending Google sign-in attempt started by /authorize.
type Login struct {
	ClientID      string
	RedirectURI   string
	State         string
	CodeChallenge string
	Nonce         string
	Expires       time.Time
}

// Code is an authorization code issued to a client after a successful login.
type Code struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	UserID        string
	Expires       time.Time
}

type Refresh struct {
	ClientID string
	UserID   string
	Expires  time.Time
}

const (
	kindLogin = "login"
	kindCode  = "code"
)

// AddClient registers a client unless maxClients is already reached.
func (s *Store) AddClient(ctx context.Context, name string, redirectURIs []string, maxClients int) (string, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("beginning client registration: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&count); err != nil {
		return "", fmt.Errorf("counting clients: %w", err)
	}
	if count >= maxClients {
		return "", ErrClientLimit
	}
	var id string
	if err := tx.QueryRow(ctx,
		`INSERT INTO oauth_clients (name, redirect_uris) VALUES ($1, $2) RETURNING id::text`,
		name, redirectURIs).Scan(&id); err != nil {
		return "", fmt.Errorf("registering client: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("committing client registration: %w", err)
	}
	return id, nil
}

func (s *Store) Client(ctx context.Context, id string) (Client, bool, error) {
	if !validID(id) {
		return Client{}, false, nil
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	c := Client{ID: id}
	err := s.pool.QueryRow(ctx, `SELECT redirect_uris FROM oauth_clients WHERE id = $1`, id).Scan(&c.RedirectURIs)
	if errors.Is(err, pgx.ErrNoRows) {
		return Client{}, false, nil
	}
	if err != nil {
		return Client{}, false, fmt.Errorf("reading client: %w", err)
	}
	return c, true, nil
}

// purgeExpired removes credentials nobody consumed in time. There is no
// background worker yet, so expiry is enforced whenever new ones are written.
func (s *Store) purgeExpired(ctx context.Context, now time.Time) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM oauth_authorizations WHERE expires_at < $1`, now); err != nil {
		return fmt.Errorf("purging authorizations: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM oauth_tokens WHERE expires_at < $1`, now); err != nil {
		return fmt.Errorf("purging tokens: %w", err)
	}
	return nil
}

func (s *Store) PutLogin(ctx context.Context, secret string, l Login, now time.Time) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	if err := s.purgeExpired(ctx, now); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO oauth_authorizations
		(token_hash, kind, client_id, redirect_uri, state, code_challenge, nonce, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		hashSecret(secret), kindLogin, l.ClientID, l.RedirectURI, l.State, l.CodeChallenge, l.Nonce, l.Expires)
	if err != nil {
		return fmt.Errorf("saving login attempt: %w", err)
	}
	return nil
}

// TakeLogin consumes a login attempt atomically: of any number of concurrent
// callers with the same secret, at most one gets it.
func (s *Store) TakeLogin(ctx context.Context, secret string) (Login, bool, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	var l Login
	err := s.pool.QueryRow(ctx, `DELETE FROM oauth_authorizations WHERE token_hash = $1 AND kind = $2
		RETURNING client_id::text, redirect_uri, state, code_challenge, nonce, expires_at`,
		hashSecret(secret), kindLogin).
		Scan(&l.ClientID, &l.RedirectURI, &l.State, &l.CodeChallenge, &l.Nonce, &l.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Login{}, false, nil
	}
	if err != nil {
		return Login{}, false, fmt.Errorf("taking login attempt: %w", err)
	}
	return l, true, nil
}

func (s *Store) PutCode(ctx context.Context, secret string, c Code, now time.Time) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	if err := s.purgeExpired(ctx, now); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO oauth_authorizations
		(token_hash, kind, client_id, redirect_uri, code_challenge, user_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		hashSecret(secret), kindCode, c.ClientID, c.RedirectURI, c.CodeChallenge, c.UserID, c.Expires)
	if err != nil {
		return fmt.Errorf("saving authorization code: %w", err)
	}
	return nil
}

// TakeCode consumes an authorization code atomically (single use).
func (s *Store) TakeCode(ctx context.Context, secret string) (Code, bool, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	var c Code
	err := s.pool.QueryRow(ctx, `DELETE FROM oauth_authorizations WHERE token_hash = $1 AND kind = $2
		RETURNING client_id::text, redirect_uri, code_challenge, user_id::text, expires_at`,
		hashSecret(secret), kindCode).
		Scan(&c.ClientID, &c.RedirectURI, &c.CodeChallenge, &c.UserID, &c.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Code{}, false, nil
	}
	if err != nil {
		return Code{}, false, fmt.Errorf("taking authorization code: %w", err)
	}
	return c, true, nil
}

func (s *Store) PutRefresh(ctx context.Context, secret string, r Refresh, now time.Time) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	if err := s.purgeExpired(ctx, now); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_tokens (token_hash, client_id, user_id, expires_at) VALUES ($1, $2, $3, $4)`,
		hashSecret(secret), r.ClientID, r.UserID, r.Expires)
	if err != nil {
		return fmt.Errorf("saving refresh token: %w", err)
	}
	return nil
}

// TakeRefresh consumes a refresh token atomically, which is what makes
// rotation single-use even under concurrent refreshes.
func (s *Store) TakeRefresh(ctx context.Context, secret string) (Refresh, bool, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	var r Refresh
	err := s.pool.QueryRow(ctx, `DELETE FROM oauth_tokens WHERE token_hash = $1
		RETURNING client_id::text, user_id::text, expires_at`, hashSecret(secret)).
		Scan(&r.ClientID, &r.UserID, &r.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Refresh{}, false, nil
	}
	if err != nil {
		return Refresh{}, false, fmt.Errorf("taking refresh token: %w", err)
	}
	return r, true, nil
}
