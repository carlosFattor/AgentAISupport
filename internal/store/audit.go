package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
)

var _ audit.Repository = (*Store)(nil)

// execer is what insertAudit needs, satisfied by both the pool and a
// transaction, so an entry can be written inside the transaction of the change
// it describes.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertAudit(ctx context.Context, q execer, e audit.Entry) error {
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	body, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encoding audit details: %w", err)
	}
	var actor any // NULL when the system or an unauthenticated caller acted
	if e.ActorUserID != "" {
		actor = e.ActorUserID
	}
	_, err = q.Exec(ctx, `INSERT INTO audit_logs
		(occurred_at, actor_user_id, action, resource_type, resource_id, details)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		e.OccurredAt,
		actor,
		string(e.Action),
		e.ResourceType,
		e.ResourceID,
		body,
	)
	if err != nil {
		return fmt.Errorf("recording audit entry %s: %w", e.Action, err)
	}
	return nil
}

func (s *Store) InsertAudit(ctx context.Context, e audit.Entry) error {
	ctx, cancel := s.op(ctx)
	defer cancel()
	return insertAudit(ctx, s.pool, e)
}

// ListAudit returns entries newest first, ordered by time and then insertion
// order so the order is stable and a cursor is a precise position.
func (s *Store) ListAudit(ctx context.Context, f audit.Filter) ([]audit.Entry, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()

	var cursorTime *time.Time
	var cursorSeq *int64
	if f.After != nil {
		cursorTime, cursorSeq = &f.After.OccurredAt, &f.After.Seq
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, seq, occurred_at, COALESCE(actor_user_id::text, ''), action, resource_type, resource_id, details
		FROM audit_logs
		WHERE occurred_at >= $1
		  AND ($2::text = ''
		       OR actor_user_id = NULLIF($2, '')::uuid
		       OR (resource_type = 'user' AND resource_id = $2))
		  AND ($3::text = '' OR action = $3)
		  AND ($4::timestamptz IS NULL OR occurred_at >= $4)
		  AND ($5::timestamptz IS NULL OR occurred_at <= $5)
		  AND ($6::timestamptz IS NULL OR (occurred_at, seq) < ($6, $7::bigint))
		ORDER BY occurred_at DESC, seq DESC
		LIMIT $8`,
		f.Since,
		f.UserID,
		f.Action,
		f.From,
		f.To,
		cursorTime,
		cursorSeq,
		f.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("listing audit entries: %w", err)
	}
	defer rows.Close()

	entries := []audit.Entry{}
	for rows.Next() {
		var e audit.Entry
		var action string
		var details []byte
		err := rows.Scan(
			&e.ID, &e.Seq, &e.OccurredAt, &e.ActorUserID, &action, &e.ResourceType, &e.ResourceID, &details,
		)
		if err != nil {
			return nil, fmt.Errorf("reading audit entry: %w", err)
		}
		e.Action = audit.Action(action)
		if err := json.Unmarshal(details, &e.Details); err != nil {
			return nil, fmt.Errorf("decoding audit details: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading audit entries: %w", err)
	}
	return entries, nil
}
