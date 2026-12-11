package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/carlosFattor/AgentAISupport/internal/audit"
	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/identity"
	"github.com/carlosFattor/AgentAISupport/internal/investigation"
)

var _ investigation.Repository = (*Store)(nil)

const investigationColumns = `id::text, application_id::text, environment_id::text, created_by::text,
	description, window_start, window_end, status, reason, job_id::text, created_at, started_at, completed_at`

func scanInvestigation(row pgx.Row) (investigation.Investigation, error) {
	var in investigation.Investigation
	var status string
	if err := row.Scan(&in.ID, &in.ApplicationID, &in.EnvironmentID, &in.CreatedBy, &in.Description,
		&in.Window.Start, &in.Window.End, &status, &in.Reason, &in.JobID, &in.CreatedAt, &in.StartedAt, &in.CompletedAt); err != nil {
		return investigation.Investigation{}, err
	}
	in.Status = investigation.Status(status)
	in.Window = connector.Window{Start: in.Window.Start.UTC(), End: in.Window.End.UTC()}
	in.CreatedAt = in.CreatedAt.UTC()
	return in, nil
}

func (s *Store) CreateInvestigation(ctx context.Context, in investigation.NewInvestigation, by identity.Change, enqueue investigation.Enqueuer) (investigation.Investigation, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return investigation.Investigation{}, fmt.Errorf("beginning investigation creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	jobID, err := enqueue(ctx, tx)
	if err != nil {
		return investigation.Investigation{}, err
	}
	created, err := scanInvestigation(tx.QueryRow(ctx, `
		INSERT INTO investigations (id, application_id, environment_id, created_by, description,
		                            window_start, window_end, job_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+investigationColumns,
		in.ID, in.ApplicationID, in.EnvironmentID, in.CreatedBy, in.Description,
		in.Window.Start, in.Window.End, jobID, in.CreatedAt))
	if err != nil {
		return investigation.Investigation{}, fmt.Errorf("creating investigation: %w", err)
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: by.At, ActorUserID: by.ActorID, Action: audit.ActionCreateInvestigation,
		ResourceType: audit.ResourceInvestigation, ResourceID: created.ID,
		Details: map[string]any{"application_id": in.ApplicationID, "environment_id": in.EnvironmentID, "job_id": jobID},
	}); err != nil {
		return investigation.Investigation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return investigation.Investigation{}, fmt.Errorf("committing investigation creation: %w", err)
	}
	return created, nil
}

func (s *Store) MarkInvestigationRunning(ctx context.Context, id string, at time.Time) (investigation.Investigation, error) {
	if !validID(id) {
		return investigation.Investigation{}, catalog.NotFound("investigation")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	in, err := scanInvestigation(s.pool.QueryRow(ctx, `
		UPDATE investigations SET status = 'running', started_at = COALESCE(started_at, $2)
		WHERE id = $1 AND status IN ('pending', 'running') AND deleted_at IS NULL
		RETURNING `+investigationColumns, id, at))
	if errors.Is(err, pgx.ErrNoRows) {
		return investigation.Investigation{}, s.finishedOrMissing(ctx, id)
	}
	if err != nil {
		return investigation.Investigation{}, fmt.Errorf("marking investigation running: %w", err)
	}
	return in, nil
}

// finishedOrMissing explains why a pending or running update matched no row.
func (s *Store) finishedOrMissing(ctx context.Context, id string) error {
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM investigations WHERE id = $1 AND deleted_at IS NULL)`, id).Scan(&exists); err != nil {
		return fmt.Errorf("reading investigation: %w", err)
	}
	if !exists {
		return catalog.NotFound("investigation")
	}
	return investigation.ErrAlreadyFinished
}

func (s *Store) FinishInvestigation(ctx context.Context, id string, f investigation.Finish) error {
	if !validID(id) {
		return catalog.NotFound("investigation")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning investigation finish: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	quality, err := json.Marshal(nonNilFlags(f.DataQuality))
	if err != nil {
		return fmt.Errorf("encoding data quality: %w", err)
	}
	usage, err := json.Marshal(f.TokenUsage)
	if err != nil {
		return fmt.Errorf("encoding token usage: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE investigations SET status = $2, reason = $3, completed_at = $4, summary = $5,
		       data_quality = $6, partial = $7, token_usage = $8
		WHERE id = $1 AND status IN ('pending', 'running') AND deleted_at IS NULL`,
		id, string(f.Status), f.Reason, f.At, f.Summary, quality, f.Partial, usage)
	if err != nil {
		return fmt.Errorf("finishing investigation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.finishedOrMissing(ctx, id)
	}

	for i, e := range f.Evidence {
		data, err := json.Marshal(nonNilRecords(e.Data))
		if err != nil {
			return fmt.Errorf("encoding evidence data: %w", err)
		}
		q, err := json.Marshal(e.Quality)
		if err != nil {
			return fmt.Errorf("encoding evidence quality: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO investigation_evidence (id, investigation_id, seq, integration_id, platform, signal, query,
			                                    window_start, window_end, data, quality, collected_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			e.ID, id, i+1, e.IntegrationID, e.Platform, e.Signal, e.Query,
			e.Window.Start, e.Window.End, data, q, e.CollectedAt); err != nil {
			return fmt.Errorf("storing evidence: %w", err)
		}
	}
	for i, fd := range f.Findings {
		services, err := json.Marshal(nonNilStrings(fd.Services))
		if err != nil {
			return fmt.Errorf("encoding finding services: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO investigation_findings (id, investigation_id, seq, type, description, services,
			                                    evidence_ids, confidence, window_start, window_end)
			VALUES ($1, $2, $3, $4, $5, $6, $7::uuid[], $8, $9, $10)`,
			fd.ID, id, i+1, fd.Type, fd.Description, services, fd.EvidenceIDs, fd.Confidence,
			fd.Window.Start, fd.Window.End); err != nil {
			return fmt.Errorf("storing finding: %w", err)
		}
	}
	for i, h := range f.Hypotheses {
		limitations, err := json.Marshal(nonNilStrings(h.Limitations))
		if err != nil {
			return fmt.Errorf("encoding hypothesis limitations: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO investigation_hypotheses (id, investigation_id, seq, description, layer, confidence,
			                                      finding_ids, reasoning, limitations)
			VALUES ($1, $2, $3, $4, $5, $6, $7::uuid[], $8, $9)`,
			h.ID, id, i+1, h.Description, string(h.Layer), h.Confidence, h.FindingIDs, h.Reasoning, limitations); err != nil {
			return fmt.Errorf("storing hypothesis: %w", err)
		}
	}
	for i, r := range f.Recommendations {
		if _, err := tx.Exec(ctx, `
			INSERT INTO investigation_recommendations (id, investigation_id, seq, hypothesis_id, layer, description,
			                                           severity, audience, confidence)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			r.ID, id, i+1, r.HypothesisID, string(r.Layer), r.Description,
			string(r.Severity), string(r.Audience), r.Confidence); err != nil {
			return fmt.Errorf("storing recommendation: %w", err)
		}
	}
	for _, st := range f.Steps {
		if _, err := tx.Exec(ctx, `
			INSERT INTO investigation_steps (investigation_id, seq, attempt, name, outcome, detail, started_at, finished_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			id, st.Seq, st.Attempt, st.Name, string(st.Outcome), st.Detail, st.StartedAt, st.FinishedAt); err != nil {
			return fmt.Errorf("storing step: %w", err)
		}
	}
	if err := insertAudit(ctx, tx, audit.Entry{
		OccurredAt: f.At, Action: audit.ActionFinishInvestigation,
		ResourceType: audit.ResourceInvestigation, ResourceID: id,
		Details: map[string]any{
			"status": string(f.Status), "evidence": len(f.Evidence), "findings": len(f.Findings),
			"hypotheses": len(f.Hypotheses), "tokens": f.TokenUsage.Total(),
		},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing investigation finish: %w", err)
	}
	return nil
}

func nonNilFlags(f []investigation.QualityFlag) []investigation.QualityFlag {
	if f == nil {
		return []investigation.QualityFlag{}
	}
	return f
}

func nonNilRecords(r []map[string]any) []map[string]any {
	if r == nil {
		return []map[string]any{}
	}
	return r
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Store) LoadInvestigation(ctx context.Context, id string, since time.Time) (investigation.View, error) {
	if !validID(id) {
		return investigation.View{}, catalog.NotFound("investigation")
	}
	ctx, cancel := s.op(ctx)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return investigation.View{}, fmt.Errorf("beginning investigation read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var v investigation.View
	var summary string
	var quality, usage []byte
	var partial bool
	var status string
	row := tx.QueryRow(ctx, `SELECT `+investigationColumns+`, summary, data_quality, partial, token_usage
		FROM investigations WHERE id = $1 AND deleted_at IS NULL AND created_at >= $2`, id, since)
	if err := row.Scan(&v.ID, &v.ApplicationID, &v.EnvironmentID, &v.CreatedBy, &v.Description,
		&v.Window.Start, &v.Window.End, &status, &v.Reason, &v.JobID, &v.CreatedAt, &v.StartedAt, &v.CompletedAt,
		&summary, &quality, &partial, &usage); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return investigation.View{}, catalog.NotFound("investigation")
		}
		return investigation.View{}, fmt.Errorf("reading investigation: %w", err)
	}
	v.Status = investigation.Status(status)
	v.Window = connector.Window{Start: v.Window.Start.UTC(), End: v.Window.End.UTC()}
	v.CreatedAt = v.CreatedAt.UTC()

	report := investigation.Report{InvestigationID: id, Summary: summary, Partial: partial}
	if v.CompletedAt != nil {
		report.GeneratedAt = v.CompletedAt.UTC()
	}
	if err := json.Unmarshal(quality, &report.DataQuality); err != nil {
		return investigation.View{}, fmt.Errorf("decoding data quality: %w", err)
	}
	if err := json.Unmarshal(usage, &report.TokenUsage); err != nil {
		return investigation.View{}, fmt.Errorf("decoding token usage: %w", err)
	}
	if err := loadSupport(ctx, tx, id, &report, &v); err != nil {
		return investigation.View{}, err
	}
	if v.Status == investigation.StatusCompleted || v.Status == investigation.StatusTimeout {
		v.Report = &report
	}
	return v, nil
}

func loadSupport(ctx context.Context, tx pgx.Tx, id string, report *investigation.Report, v *investigation.View) error {
	rows, err := tx.Query(ctx, `SELECT id::text, integration_id, platform, signal, query, window_start, window_end, data, quality, collected_at
		FROM investigation_evidence WHERE investigation_id = $1 ORDER BY seq`, id)
	if err != nil {
		return fmt.Errorf("reading evidence: %w", err)
	}
	for rows.Next() {
		var e investigation.Evidence
		var data, quality []byte
		if err := rows.Scan(&e.ID, &e.IntegrationID, &e.Platform, &e.Signal, &e.Query,
			&e.Window.Start, &e.Window.End, &data, &quality, &e.CollectedAt); err != nil {
			rows.Close()
			return fmt.Errorf("reading evidence: %w", err)
		}
		if err := json.Unmarshal(data, &e.Data); err != nil {
			rows.Close()
			return fmt.Errorf("decoding evidence: %w", err)
		}
		if err := json.Unmarshal(quality, &e.Quality); err != nil {
			rows.Close()
			return fmt.Errorf("decoding evidence quality: %w", err)
		}
		e.Window = connector.Window{Start: e.Window.Start.UTC(), End: e.Window.End.UTC()}
		e.CollectedAt = e.CollectedAt.UTC()
		report.Evidence = append(report.Evidence, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading evidence: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT id::text, type, description, services, evidence_ids::text[], confidence, window_start, window_end
		FROM investigation_findings WHERE investigation_id = $1 ORDER BY seq`, id)
	if err != nil {
		return fmt.Errorf("reading findings: %w", err)
	}
	for rows.Next() {
		var f investigation.Finding
		var services []byte
		if err := rows.Scan(&f.ID, &f.Type, &f.Description, &services, &f.EvidenceIDs, &f.Confidence,
			&f.Window.Start, &f.Window.End); err != nil {
			rows.Close()
			return fmt.Errorf("reading finding: %w", err)
		}
		if err := json.Unmarshal(services, &f.Services); err != nil {
			rows.Close()
			return fmt.Errorf("decoding finding: %w", err)
		}
		f.Window = connector.Window{Start: f.Window.Start.UTC(), End: f.Window.End.UTC()}
		report.Findings = append(report.Findings, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading findings: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT id::text, description, layer, confidence, finding_ids::text[], reasoning, limitations
		FROM investigation_hypotheses WHERE investigation_id = $1 ORDER BY seq`, id)
	if err != nil {
		return fmt.Errorf("reading hypotheses: %w", err)
	}
	for rows.Next() {
		var h investigation.Hypothesis
		var layer string
		var limitations []byte
		if err := rows.Scan(&h.ID, &h.Description, &layer, &h.Confidence, &h.FindingIDs, &h.Reasoning, &limitations); err != nil {
			rows.Close()
			return fmt.Errorf("reading hypothesis: %w", err)
		}
		h.Layer = investigation.Layer(layer)
		if err := json.Unmarshal(limitations, &h.Limitations); err != nil {
			rows.Close()
			return fmt.Errorf("decoding hypothesis: %w", err)
		}
		report.Hypotheses = append(report.Hypotheses, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading hypotheses: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT id::text, hypothesis_id::text, layer, description, severity, audience, confidence
		FROM investigation_recommendations WHERE investigation_id = $1 ORDER BY seq`, id)
	if err != nil {
		return fmt.Errorf("reading recommendations: %w", err)
	}
	for rows.Next() {
		var r investigation.Recommendation
		var layer, severity, audience string
		if err := rows.Scan(&r.ID, &r.HypothesisID, &layer, &r.Description, &severity, &audience, &r.Confidence); err != nil {
			rows.Close()
			return fmt.Errorf("reading recommendation: %w", err)
		}
		r.Layer, r.Severity, r.Audience = investigation.Layer(layer), investigation.Severity(severity), investigation.Audience(audience)
		report.Recommendations = append(report.Recommendations, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading recommendations: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT seq, attempt, name, outcome, detail, started_at, finished_at
		FROM investigation_steps WHERE investigation_id = $1 ORDER BY attempt, seq`, id)
	if err != nil {
		return fmt.Errorf("reading steps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st investigation.Step
		var outcome string
		if err := rows.Scan(&st.Seq, &st.Attempt, &st.Name, &outcome, &st.Detail, &st.StartedAt, &st.FinishedAt); err != nil {
			return fmt.Errorf("reading step: %w", err)
		}
		st.Outcome = investigation.Outcome(outcome)
		st.StartedAt, st.FinishedAt = st.StartedAt.UTC(), st.FinishedAt.UTC()
		v.Steps = append(v.Steps, st)
	}
	return rows.Err()
}
