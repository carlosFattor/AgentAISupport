package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/carlosFattor/AgentAISupport/internal/identity"
)

type userCtxKey struct{}

func userFrom(ctx context.Context) (identity.User, bool) {
	u, ok := ctx.Value(userCtxKey{}).(identity.User)
	return u, ok
}

// adminTools are listed only to ADMINs. Every one of them is also re-checked
// in the identity service, so hiding is a courtesy and not the control.
var adminTools = []string{"list_users", "set_user_role", "set_user_active"}

type whoamiOutput struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Role        string `json:"role"`
}

type userOutput struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Role        string `json:"role"`
	Active      bool   `json:"active"`
}

type listUsersOutput struct {
	Users []userOutput `json:"users"`
}

type setRoleInput struct {
	UserID string `json:"user_id" jsonschema:"the platform id of the user to change"`
	Role   string `json:"role" jsonschema:"the new role: ADMIN or USER"`
}

type setActiveInput struct {
	UserID string `json:"user_id" jsonschema:"the platform id of the user to change"`
	Active bool   `json:"active" jsonschema:"true to activate the account, false to deactivate it"`
}

// toolError is the machine-readable failure of a tool call: the SDK packs the
// error text into the result content with IsError set, and the text is this
// JSON document.
type toolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *toolError) Error() string {
	b, _ := json.Marshal(e)
	return string(b)
}

func (s *Server) toolFailure(err error) error {
	code := "internal"
	message := "the server could not complete the request"
	switch {
	case errors.Is(err, identity.ErrForbidden):
		code, message = "forbidden", err.Error()
	case errors.Is(err, identity.ErrNotFound):
		code, message = "not_found", err.Error()
	case errors.Is(err, identity.ErrInvalidArgument):
		code, message = "invalid_argument", err.Error()
	case errors.Is(err, identity.ErrConflict):
		code, message = "conflict", err.Error()
	case errors.Is(err, identity.ErrInactive):
		code, message = "access_denied", err.Error()
	default:
		s.log.Error("tool failed", "error", err)
	}
	return &toolError{Code: code, Message: message}
}

func toUserOutput(u identity.User) userOutput {
	return userOutput{UserID: u.ID, DisplayName: u.DisplayName, Email: u.Email, Role: string(u.Role), Active: u.Active}
}

// newMCPHandler builds the MCP endpoint. It is stateless so every request is
// authenticated on its own and a session id can never carry one user's
// identity into another user's calls.
func (s *Server) newMCPHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "ai-observability-agent", Version: "0.2"}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "whoami",
		Description: "Returns the identity of the authenticated caller.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, whoamiOutput, error) {
		u, _ := userFrom(ctx)
		return nil, whoamiOutput{UserID: u.ID, DisplayName: u.DisplayName, Email: u.Email, Role: string(u.Role)}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_users",
		Description: "ADMIN only. Lists every user with their role and status.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listUsersOutput, error) {
		actor, _ := userFrom(ctx)
		users, err := s.identity.ListUsers(ctx, actor.ID)
		if err != nil {
			return nil, listUsersOutput{}, s.toolFailure(err)
		}
		out := listUsersOutput{Users: make([]userOutput, 0, len(users))}
		for _, u := range users {
			out.Users = append(out.Users, toUserOutput(u))
		}
		return nil, out, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_user_role",
		Description: "ADMIN only. Changes another user's role to ADMIN or USER.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in setRoleInput) (*mcp.CallToolResult, userOutput, error) {
		actor, _ := userFrom(ctx)
		role, err := identity.ParseRole(in.Role)
		if err == nil {
			err = s.identity.SetRole(ctx, actor.ID, in.UserID, role)
		}
		if err != nil {
			return nil, userOutput{}, s.toolFailure(err)
		}
		return s.changedUser(ctx, actor.ID, in.UserID)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_user_active",
		Description: "ADMIN only. Activates or deactivates another user; deactivation takes effect immediately.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in setActiveInput) (*mcp.CallToolResult, userOutput, error) {
		actor, _ := userFrom(ctx)
		if err := s.identity.SetActive(ctx, actor.ID, in.UserID, in.Active); err != nil {
			return nil, userOutput{}, s.toolFailure(err)
		}
		return s.changedUser(ctx, actor.ID, in.UserID)
	})

	srv.AddReceivingMiddleware(hideAdminToolsFromUsers)

	return s.requireBearer(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	))
}

// changedUser reports the user as it is after a successful change.
func (s *Server) changedUser(ctx context.Context, actorID, targetID string) (*mcp.CallToolResult, userOutput, error) {
	users, err := s.identity.ListUsers(ctx, actorID)
	if err != nil {
		return nil, userOutput{}, s.toolFailure(err)
	}
	for _, u := range users {
		if u.ID == targetID {
			return nil, toUserOutput(u), nil
		}
	}
	return nil, userOutput{}, s.toolFailure(identity.ErrNotFound)
}

// hideAdminToolsFromUsers filters tools/list by the caller's current role.
func hideAdminToolsFromUsers(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil || method != "tools/list" {
			return res, err
		}
		list, ok := res.(*mcp.ListToolsResult)
		if !ok {
			return res, err
		}
		if u, _ := userFrom(ctx); u.Role == identity.RoleAdmin {
			return res, nil
		}
		visible := make([]*mcp.Tool, 0, len(list.Tools))
		for _, t := range list.Tools {
			if !slices.Contains(adminTools, t.Name) {
				visible = append(visible, t)
			}
		}
		list.Tools = visible
		return list, nil
	}
}

// requireBearer authenticates every request with a platform access token and
// puts the resolved user in the request context. Role and status come from
// storage on every request.
func (s *Server) requireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
		token = strings.TrimSpace(token)
		isBearer := found && strings.EqualFold(scheme, "Bearer")
		if !isBearer || token == "" {
			s.challenge(w, "", "a bearer access token is required")
			return
		}
		userID, err := s.verifyAccessToken(token)
		if err != nil {
			s.log.Info("access token rejected", "reason", err.Error())
			s.challenge(w, "invalid_token", err.Error())
			return
		}
		u, err := s.identity.Authenticate(r.Context(), userID)
		switch {
		case errors.Is(err, identity.ErrNotFound):
			s.challenge(w, "invalid_token", "the token does not belong to a known user")
			return
		case errors.Is(err, identity.ErrInactive):
			s.log.Info("request refused for deactivated user", "user_id", u.ID)
			writeError(w, http.StatusForbidden, "access_denied", "this account is deactivated")
			return
		case err != nil:
			s.serverError(w, "authenticating user", err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey{}, u)))
	})
}
