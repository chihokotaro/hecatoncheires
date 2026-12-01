package http

import (
	"errors"
	"net/http"
	"strings"

	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
)

type mcpIdentity struct {
	oauth           *MCPOAuth
	WorkspaceAccess interfaces.WorkspaceAuthorizer
}

// IdentityOption applies bearer authentication and Slack workspace authorization
// to the MCP endpoint.
func (o *MCPOAuth) IdentityOption(access interfaces.WorkspaceAuthorizer) MCPOption {
	return func(h *mcpHandler) {
		h.identity = &mcpIdentity{oauth: o, WorkspaceAccess: access}
	}
}

func (i *mcpIdentity) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !i.oauth.isPublicHost(r) {
			http.NotFound(w, r)
			return
		}
		values := r.Header.Values("Authorization")
		// Consume the bearer credential before passing headers to Rego.
		r.Header.Del("Authorization")
		if len(values) != 1 {
			i.oauth.challenge(w, "")
			return
		}
		scheme, value, ok := strings.Cut(values[0], " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(value) == "" {
			i.oauth.challenge(w, "invalid_token")
			return
		}
		token, err := i.oauth.grants.Authenticate(r.Context(), strings.TrimSpace(value))
		switch {
		case errors.Is(err, usecase.ErrMCPOAuthGrant):
			i.oauth.challenge(w, "invalid_token")
		case errors.Is(err, usecase.ErrMCPOAuthIdentity):
			http.Error(w, "Slack account is not eligible for MCP", http.StatusForbidden)
		case err != nil:
			errutil.Handle(r.Context(), err, "MCP authentication unavailable")
			http.Error(w, "MCP authentication unavailable", http.StatusServiceUnavailable)
		default:
			ctx := auth.ContextWithToken(r.Context(), token)
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}
