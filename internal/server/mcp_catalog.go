package server

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
)

// catalogAdminTools are listed only to ADMINs; the catalog service re-checks
// the role on every call.
var catalogAdminTools = []string{
	"create_application", "update_application", "list_applications",
	"add_environment", "update_environment", "assign_application", "unassign_application",
	"set_integration", "remove_integration", "test_integration", "set_integration_scope",
}

// integrationOutput never carries the token. The fields tagged omitempty are
// for ADMINs only: a USER sees which platforms are configured and their status.
type integrationOutput struct {
	IntegrationID  string `json:"integration_id,omitempty"`
	Platform       string `json:"platform"`
	URL            string `json:"url,omitempty"`
	Status         string `json:"status"`
	StatusMessage  string `json:"status_message,omitempty"`
	LastVerifiedAt string `json:"last_verified_at,omitempty"`
	ManagementZone string `json:"management_zone,omitempty"`
}

type environmentOutput struct {
	EnvironmentID string              `json:"environment_id"`
	Name          string              `json:"name"`
	Integrations  []integrationOutput `json:"integrations"`
}

type setIntegrationInput struct {
	ApplicationID string `json:"application_id" jsonschema:"the application"`
	EnvironmentID string `json:"environment_id" jsonschema:"the environment of that application the integration is for"`
	Platform      string `json:"platform" jsonschema:"the platform: dynatrace or grafana"`
	URL           string `json:"url" jsonschema:"the platform URL: the Grail environment URL for dynatrace, for example https://abc12345.apps.dynatrace.com, or the Grafana URL for grafana, for example https://grafana.example.com"`
	Token         string `json:"token" jsonschema:"a read-only platform token (a Viewer service account token for grafana); it is stored encrypted and never shown again"`
}

type setScopeInput struct {
	IntegrationID  string `json:"integration_id" jsonschema:"the integration"`
	ManagementZone string `json:"management_zone" jsonschema:"the Dynatrace management zone whose services make up this environment; empty clears the scope"`
}

type integrationIDInput struct {
	IntegrationID string `json:"integration_id" jsonschema:"the integration"`
}

type removedOutput struct {
	IntegrationID string `json:"integration_id"`
	Removed       bool   `json:"removed"`
}

type applicationOutput struct {
	ApplicationID string              `json:"application_id"`
	Name          string              `json:"name"`
	Environments  []environmentOutput `json:"environments"`
}

type assigneeOutput struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
}

// adminApplicationOutput is what an ADMIN sees: the application plus who may
// investigate it.
type adminApplicationOutput struct {
	applicationOutput
	Assignees []assigneeOutput `json:"assignees"`
}

type applicationsOutput struct {
	Applications []adminApplicationOutput `json:"applications"`
}

type myApplicationsOutput struct {
	Applications []applicationOutput `json:"applications"`
}

type assignmentInput struct {
	ApplicationID string `json:"application_id" jsonschema:"the application"`
	UserID        string `json:"user_id" jsonschema:"the platform id of the user"`
}

type assignmentOutput struct {
	ApplicationID string `json:"application_id"`
	UserID        string `json:"user_id"`
	Assigned      bool   `json:"assigned"`
}

type createApplicationInput struct {
	Name         string   `json:"name" jsonschema:"the application name, unique across the platform"`
	Environments []string `json:"environments,omitempty" jsonschema:"environments to create with it, for example prod and staging"`
}

type updateApplicationInput struct {
	ApplicationID string `json:"application_id" jsonschema:"the id of the application to rename"`
	Name          string `json:"name" jsonschema:"the new name"`
}

type addEnvironmentInput struct {
	ApplicationID string `json:"application_id" jsonschema:"the application the environment belongs to"`
	Name          string `json:"name" jsonschema:"the environment name, unique within the application"`
}

type updateEnvironmentInput struct {
	EnvironmentID string `json:"environment_id" jsonschema:"the id of the environment to rename"`
	Name          string `json:"name" jsonschema:"the new name"`
}

func toIntegrationOutput(i catalog.Integration, admin bool) integrationOutput {
	out := integrationOutput{Platform: string(i.Platform), Status: string(i.Status)}
	if !admin {
		return out
	}
	out.IntegrationID, out.URL, out.StatusMessage, out.ManagementZone = i.ID, i.URL, i.StatusMessage, i.ManagementZone
	if i.LastVerifiedAt != nil {
		out.LastVerifiedAt = i.LastVerifiedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func toEnvironmentOutput(e catalog.Environment, admin bool) environmentOutput {
	out := environmentOutput{EnvironmentID: e.ID, Name: e.Name, Integrations: make([]integrationOutput, 0, len(e.Integrations))}
	for _, i := range e.Integrations {
		out.Integrations = append(out.Integrations, toIntegrationOutput(i, admin))
	}
	return out
}

func toApplicationOutput(a catalog.Application, admin bool) applicationOutput {
	out := applicationOutput{ApplicationID: a.ID, Name: a.Name, Environments: make([]environmentOutput, 0, len(a.Environments))}
	for _, e := range a.Environments {
		out.Environments = append(out.Environments, toEnvironmentOutput(e, admin))
	}
	return out
}

func (s *Server) registerCatalogTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_application",
		Description: "ADMIN only. Creates an application, optionally with its environments.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createApplicationInput) (*mcp.CallToolResult, applicationOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, applicationOutput{}, s.toolFailure(err)
		}
		app, err := s.catalog.CreateApplication(ctx, actor.ID, in.Name, in.Environments)
		if err != nil {
			return nil, applicationOutput{}, s.toolFailure(err)
		}
		return nil, toApplicationOutput(app, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_application",
		Description: "ADMIN only. Renames an application.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in updateApplicationInput) (*mcp.CallToolResult, applicationOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, applicationOutput{}, s.toolFailure(err)
		}
		app, err := s.catalog.RenameApplication(ctx, actor.ID, in.ApplicationID, in.Name)
		if err != nil {
			return nil, applicationOutput{}, s.toolFailure(err)
		}
		return nil, toApplicationOutput(app, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "add_environment",
		Description: "ADMIN only. Adds an environment to an application.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in addEnvironmentInput) (*mcp.CallToolResult, environmentOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, environmentOutput{}, s.toolFailure(err)
		}
		env, err := s.catalog.AddEnvironment(ctx, actor.ID, in.ApplicationID, in.Name)
		if err != nil {
			return nil, environmentOutput{}, s.toolFailure(err)
		}
		return nil, toEnvironmentOutput(env, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_environment",
		Description: "ADMIN only. Renames an environment.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in updateEnvironmentInput) (*mcp.CallToolResult, environmentOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, environmentOutput{}, s.toolFailure(err)
		}
		env, err := s.catalog.RenameEnvironment(ctx, actor.ID, in.EnvironmentID, in.Name)
		if err != nil {
			return nil, environmentOutput{}, s.toolFailure(err)
		}
		return nil, toEnvironmentOutput(env, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_applications",
		Description: "ADMIN only. Lists every application with its environments.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, applicationsOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, applicationsOutput{}, s.toolFailure(err)
		}
		apps, err := s.catalog.ListApplications(ctx, actor.ID)
		if err != nil {
			return nil, applicationsOutput{}, s.toolFailure(err)
		}
		out := applicationsOutput{Applications: make([]adminApplicationOutput, 0, len(apps))}
		for _, a := range apps {
			item := adminApplicationOutput{applicationOutput: toApplicationOutput(a, true), Assignees: make([]assigneeOutput, 0, len(a.Assignees))}
			for _, as := range a.Assignees {
				item.Assignees = append(item.Assignees, assigneeOutput{UserID: as.UserID, DisplayName: as.DisplayName})
			}
			out.Applications = append(out.Applications, item)
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "set_integration",
		Description: "ADMIN only. Configures the integration of an application environment, or replaces its credentials. " +
			"The token is stored encrypted and never shown again. The integration starts unverified until tested.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in setIntegrationInput) (*mcp.CallToolResult, integrationOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		i, err := s.catalog.SetIntegration(ctx, actor.ID, catalog.SetIntegrationInput{
			ApplicationID: in.ApplicationID, EnvironmentID: in.EnvironmentID,
			Platform: in.Platform, URL: in.URL, Token: in.Token,
		})
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		return nil, toIntegrationOutput(i, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "set_integration_scope",
		Description: "ADMIN only. Scopes a Dynatrace integration to a management zone, or clears the scope with an empty name. Grafana integrations have no scope. " +
			"Credentials and status are not changed.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in setScopeInput) (*mcp.CallToolResult, integrationOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		i, err := s.catalog.SetIntegrationScope(ctx, actor.ID, in.IntegrationID, in.ManagementZone)
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		return nil, toIntegrationOutput(i, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "test_integration",
		Description: "ADMIN only. Checks an integration with its platform and records whether it is active, misconfigured or unreachable.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in integrationIDInput) (*mcp.CallToolResult, integrationOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		i, err := s.catalog.TestIntegration(ctx, actor.ID, in.IntegrationID)
		if err != nil {
			return nil, integrationOutput{}, s.toolFailure(err)
		}
		return nil, toIntegrationOutput(i, true), nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "remove_integration",
		Description: "ADMIN only. Removes an integration. Its audit history stays.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in integrationIDInput) (*mcp.CallToolResult, removedOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, removedOutput{}, s.toolFailure(err)
		}
		if err := s.catalog.RemoveIntegration(ctx, actor.ID, in.IntegrationID); err != nil {
			return nil, removedOutput{}, s.toolFailure(err)
		}
		return nil, removedOutput{IntegrationID: in.IntegrationID, Removed: true}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_my_applications",
		Description: "Lists the applications assigned to you, with their environments.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, myApplicationsOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, myApplicationsOutput{}, s.toolFailure(err)
		}
		apps, err := s.catalog.ListMyApplications(ctx, actor.ID)
		if err != nil {
			return nil, myApplicationsOutput{}, s.toolFailure(err)
		}
		out := myApplicationsOutput{Applications: make([]applicationOutput, 0, len(apps))}
		for _, a := range apps {
			out.Applications = append(out.Applications, toApplicationOutput(a, false))
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "assign_application",
		Description: "ADMIN only. Lets a user investigate an application. Repeating it changes nothing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in assignmentInput) (*mcp.CallToolResult, assignmentOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, assignmentOutput{}, s.toolFailure(err)
		}
		if err := s.catalog.Assign(ctx, actor.ID, in.ApplicationID, in.UserID); err != nil {
			return nil, assignmentOutput{}, s.toolFailure(err)
		}
		return nil, assignmentOutput{ApplicationID: in.ApplicationID, UserID: in.UserID, Assigned: true}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "unassign_application",
		Description: "ADMIN only. Removes a user's access to an application. Repeating it changes nothing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in assignmentInput) (*mcp.CallToolResult, assignmentOutput, error) {
		actor, err := s.actor(ctx)
		if err != nil {
			return nil, assignmentOutput{}, s.toolFailure(err)
		}
		if err := s.catalog.Unassign(ctx, actor.ID, in.ApplicationID, in.UserID); err != nil {
			return nil, assignmentOutput{}, s.toolFailure(err)
		}
		return nil, assignmentOutput{ApplicationID: in.ApplicationID, UserID: in.UserID, Assigned: false}, nil
	})
}
