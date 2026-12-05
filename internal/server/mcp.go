package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type userCtxKey struct{}

type whoamiOutput struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Role        string `json:"role"`
}

// mcpHandler serves the MCP endpoint. It is stateless so that every request is
// authenticated on its own and a session id can never carry one user's
// identity into another user's calls.
func (s *Server) mcpHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "ai-observability-agent", Version: "poc"}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "whoami",
		Description: "Returns the identity of the authenticated caller.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, whoamiOutput, error) {
		u, _ := ctx.Value(userCtxKey{}).(user)
		return nil, whoamiOutput{UserID: u.ID, DisplayName: u.Name, Email: u.Email, Role: u.Role}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	return s.requireBearer(handler)
}

// requireBearer authenticates every request with a platform access token and
// puts the resolved user in the request context.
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
		u, ok := s.users.get(userID)
		if !ok {
			s.challenge(w, "invalid_token", "the token does not belong to a known user")
			return
		}
		if !u.Active {
			s.log.Info("request refused for deactivated user", "user_id", u.ID)
			writeError(w, http.StatusForbidden, "access_denied", "this account is deactivated")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey{}, u)))
	})
}
