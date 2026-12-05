package server

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// writeJSON writes a JSON body with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes the platform's error format: a machine-readable code
// plus a human-readable description (RFC 6749 shaped).
func writeError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func (s *Server) resourceURL() string { return s.base + "/mcp" }

func (s *Server) protectedResourceMetadataURL() string {
	return s.base + "/.well-known/oauth-protected-resource"
}

func (s *Server) protectedResourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.resourceURL(),
		"authorization_servers":    []string{s.base},
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Server) authorizationServerMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.base,
		"authorization_endpoint":                s.base + "/authorize",
		"token_endpoint":                        s.base + "/token",
		"registration_endpoint":                 s.base + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// challenge answers an unauthenticated or badly authenticated request with a
// Bearer challenge that points the client at the resource metadata.
func (s *Server) challenge(w http.ResponseWriter, code, description string) {
	h := fmt.Sprintf(`Bearer resource_metadata=%q`, s.protectedResourceMetadataURL())
	if code != "" {
		h = fmt.Sprintf(`Bearer error=%q, resource_metadata=%q`, code, s.protectedResourceMetadataURL())
	}
	w.Header().Set("WWW-Authenticate", h)
	if code == "" {
		code = "unauthorized"
	}
	writeError(w, http.StatusUnauthorized, code, description)
}
