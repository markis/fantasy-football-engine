package mcp

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"ff-engine/internal/googleauth"
)

// googleScopes are the scopes that a Google token needs to tell the address of its user.
var googleScopes = []string{"openid", "email"}

// resourceMetadata tells clients where to sign in (RFC 9728).
type resourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// Discovery returns the handler for the document that tells clients to sign in at
// Google, or nil without Google sign-in. Clients read it before they have a token.
func (s *Server) Discovery() http.Handler {
	if s.cfg.Google == nil {
		return nil
	}
	document := resourceMetadata{
		Resource:               s.cfg.PublicURL + "/mcp",
		AuthorizationServers:   []string{googleauth.Issuer},
		ScopesSupported:        googleScopes,
		BearerMethodsSupported: []string{"header"},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentTypeJSON)
		if err := json.NewEncoder(w).Encode(document); err != nil {
			slog.Warn("encode the discovery document", "err", err)
		}
	})
}
