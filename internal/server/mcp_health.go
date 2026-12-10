package server

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/carlosFattor/AgentAISupport/internal/health"
)

type applicationHealthInput struct {
	ApplicationID string `json:"application_id" jsonschema:"the application to check"`
	EnvironmentID string `json:"environment_id,omitempty" jsonschema:"the environment; optional when the application has only one"`
	WindowMinutes int    `json:"window_minutes,omitempty" jsonschema:"how far back to look, from 5 to 1440 minutes; defaults to 60"`
}

func (s *Server) registerHealthTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_application_health",
		Description: "Reports whether an application environment is healthy, reading Dynatrace: open problems, request failure rate " +
			"and more, each with its evidence. The status is healthy, degraded, unhealthy or unknown (not enough data).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in applicationHealthInput) (*mcp.CallToolResult, health.Result, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, health.Result{}, s.toolFailure(err)
		}
		res, err := s.health.Check(ctx, actor.ID, health.Request{
			ApplicationID: in.ApplicationID,
			EnvironmentID: in.EnvironmentID,
			Window:        time.Duration(in.WindowMinutes) * time.Minute,
		})
		if err != nil {
			return nil, health.Result{}, s.toolFailure(err)
		}
		return nil, res, nil
	})
}
