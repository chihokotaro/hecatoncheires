package http

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
)

const (
	mcpOAuthResourceMetadata = "/.well-known/oauth-protected-resource/mcp"
	mcpOAuthServerMetadata   = "/.well-known/oauth-authorization-server"
	mcpOAuthAuthorize        = "/oauth/authorize"
	mcpOAuthRegister         = "/oauth/register"
	mcpExchangePath          = "/oauth/token"
	mcpOAuthScope            = "mcp:read"
	mcpOAuthBodyLimit        = 64 << 10
	mcpClientPrefix          = "mcp_client_"
	maxMCPClientIDLength     = 1200
)

// MCPOAuth exposes OAuth discovery and authorization for the MCP endpoint.
type MCPOAuth struct {
	webURL     *url.URL
	mcpBaseURL *url.URL
	auth       AuthUseCase
	grants     *usecase.MCPOAuth
}

func NewMCPOAuth(webOrigin, mcpOrigin string, browserAuth AuthUseCase, repo interfaces.Repository) (*MCPOAuth, error) {
	if browserAuth == nil || browserAuth.IsNoAuthn() {
		return nil, goerr.New("MCP OAuth requires Slack browser login")
	}
	webURL, err := mcpOAuthOrigin(webOrigin)
	if err != nil {
		return nil, goerr.Wrap(err, "invalid MCP OAuth web base URL")
	}
	if mcpOrigin == "" {
		mcpOrigin = webOrigin
	}
	mcpBaseURL, err := mcpOAuthOrigin(mcpOrigin)
	if err != nil {
		return nil, goerr.Wrap(err, "invalid [mcp] base_url")
	}
	return &MCPOAuth{
		webURL: webURL, mcpBaseURL: mcpBaseURL, auth: browserAuth,
		grants: usecase.NewMCPOAuth(repo, mcpBaseURL.String()+"/mcp"),
	}, nil
}

func mcpOAuthOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") ||
		(u.Scheme != "https" && (u.Scheme != "http" || !mcpLoopback(u.Hostname()))) {
		return nil, goerr.New("expected an HTTPS origin or an HTTP loopback origin")
	}
	u.Host = strings.ToLower(u.Host)
	return u, nil
}

func mcpLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func (o *MCPOAuth) isMCPHost(r *http.Request) bool {
	return strings.EqualFold(r.Host, o.mcpBaseURL.Host)
}

func (o *MCPOAuth) routes(r chi.Router) {
	r.Get(mcpOAuthResourceMetadata, o.resourceMetadata)
	r.Get(mcpOAuthServerMetadata, o.serverMetadata)
	r.Post(mcpOAuthRegister, o.register)
	r.Post(mcpExchangePath, o.token)
	r.Get(mcpOAuthAuthorize, o.authorizePage)
	r.Post(mcpOAuthAuthorize, o.authorizeDecision)
}

func (o *MCPOAuth) challenge(w http.ResponseWriter, code string) {
	challenge := `Bearer resource_metadata="` + o.mcpBaseURL.String() + mcpOAuthResourceMetadata + `", scope="` + mcpOAuthScope + `"`
	if code != "" {
		challenge += `, error="` + code + `"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "MCP OAuth access token required", http.StatusUnauthorized)
}

func (o *MCPOAuth) resourceMetadata(w http.ResponseWriter, r *http.Request) {
	if !o.isMCPHost(r) {
		http.NotFound(w, r)
		return
	}
	origin := o.mcpBaseURL.String()
	writeJSON(r.Context(), w, http.StatusOK, map[string]any{
		"resource": origin + "/mcp", "authorization_servers": []string{origin},
		"bearer_methods_supported": []string{"header"}, "scopes_supported": []string{mcpOAuthScope},
	})
}

func (o *MCPOAuth) serverMetadata(w http.ResponseWriter, r *http.Request) {
	if !o.isMCPHost(r) {
		http.NotFound(w, r)
		return
	}
	origin := o.mcpBaseURL.String()
	writeJSON(r.Context(), w, http.StatusOK, map[string]any{
		"issuer": origin, "authorization_endpoint": o.webURL.String() + mcpOAuthAuthorize,
		"token_endpoint": origin + mcpExchangePath, "registration_endpoint": origin + mcpOAuthRegister,
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code"},
		"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported": []string{mcpOAuthScope}, "authorization_response_iss_parameter_supported": true,
	})
}

type mcpOAuthClient struct {
	Name         string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (c mcpOAuthClient) validRedirects() bool {
	if len(c.RedirectURIs) == 0 || len(c.RedirectURIs) > 5 {
		return false
	}
	for _, raw := range c.RedirectURIs {
		u, err := url.Parse(raw)
		if len(raw) > 512 || err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") ||
			(u.Scheme != "https" && (u.Scheme != "http" || !mcpLoopback(u.Hostname()))) {
			return false
		}
		// OAuth response parameters belong to the authorization server.
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || query.Has("code") || query.Has("error") || query.Has("state") || query.Has("iss") {
			return false
		}
	}
	return true
}

func (o *MCPOAuth) register(w http.ResponseWriter, r *http.Request) {
	if !o.isMCPHost(r) {
		http.NotFound(w, r)
		return
	}
	var req struct {
		mcpOAuthClient
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		Scope         string   `json:"scope"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, mcpOAuthBodyLimit)
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	decoder := json.NewDecoder(r.Body)
	if mediaType != "application/json" || decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	if !req.validRedirects() {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_redirect_uri")
		return
	}
	// This provider only issues public, read-only authorization-code clients.
	if !validMCPClientName(req.Name) || (len(req.GrantTypes) > 0 && !slices.Contains(req.GrantTypes, "authorization_code")) ||
		(len(req.ResponseTypes) > 0 && !slices.Contains(req.ResponseTypes, "code")) ||
		(req.AuthMethod != "" && req.AuthMethod != "none") ||
		(req.Scope != "" && req.Scope != mcpOAuthScope) {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	// The client ID carries exact redirect URIs. Registration is public and
	// has no persistent side effects. Only a signed-in user's explicit consent
	// can create a grant for a registered redirect URI.
	raw, err := json.Marshal(req.mcpOAuthClient)
	if err != nil {
		mcpOAuthError(w, r, http.StatusInternalServerError, "server_error")
		return
	}
	clientID := mcpClientPrefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(clientID) > maxMCPClientIDLength {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(r.Context(), w, http.StatusCreated, map[string]any{
		"client_id": clientID, "client_name": req.Name, "redirect_uris": req.RedirectURIs, "scope": mcpOAuthScope,
		"grant_types": []string{"authorization_code"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func validMCPClientName(name string) bool {
	return utf8.RuneCountInString(name) <= 64 && strings.IndexFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) < 0
}

func mcpRegisteredClient(id, redirect string) (mcpOAuthClient, bool) {
	var client mcpOAuthClient
	raw, ok := strings.CutPrefix(id, mcpClientPrefix)
	if !ok || len(id) > maxMCPClientIDLength {
		return client, false
	}
	encoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return client, false
	}
	if json.Unmarshal(encoded, &client) != nil || !client.validRedirects() || !validMCPClientName(client.Name) {
		return client, false
	}
	return client, slices.ContainsFunc(client.RedirectURIs, func(registered string) bool {
		return mcpRedirectMatches(registered, redirect)
	})
}

// Native clients can select an ephemeral port for an HTTP loopback redirect
// (RFC 8252 §7.3). Every other part of the URI still matches the registration.
func mcpRedirectMatches(registered, requested string) bool {
	if registered == requested {
		return true
	}

	registeredURL, err := url.Parse(registered)
	if err != nil || registeredURL.Scheme != "http" || !mcpLoopback(registeredURL.Hostname()) {
		return false
	}
	requestedURL, err := url.Parse(requested)
	if err != nil || requestedURL.Hostname() != registeredURL.Hostname() {
		return false
	}
	registeredURL.Host = requestedURL.Host
	return registeredURL.String() == requested
}

func (o *MCPOAuth) token(w http.ResponseWriter, r *http.Request) {
	if !o.isMCPHost(r) {
		http.NotFound(w, r)
		return
	}
	if !parseMCPOAuthForm(w, r) {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	req := o.grantRequest(r.PostForm)
	if req.Resource != o.mcpBaseURL.String()+"/mcp" {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_target")
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		mcpOAuthError(w, r, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	value, err := o.grants.Exchange(r.Context(), r.PostForm.Get("code"), r.PostForm.Get("code_verifier"), req)
	switch {
	case errors.Is(err, usecase.ErrMCPOAuthGrant):
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_grant")
	case err != nil:
		errutil.Handle(r.Context(), err, "exchange MCP authorization code")
		mcpOAuthError(w, r, http.StatusServiceUnavailable, "temporarily_unavailable")
	default:
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeJSON(r.Context(), w, http.StatusOK, map[string]any{
			"access_token": value, "token_type": "Bearer", "scope": mcpOAuthScope,
			"expires_in": int(usecase.MCPAccessLifetime.Seconds()),
		})
	}
}

func (o *MCPOAuth) grantRequest(form url.Values) usecase.MCPOAuthRequest {
	resource := form.Get("resource")
	if resource == "" {
		resource = o.mcpBaseURL.String() + "/mcp"
	}
	return usecase.MCPOAuthRequest{
		ClientID: form.Get("client_id"), RedirectURI: form.Get("redirect_uri"),
		Resource: resource, Challenge: form.Get("code_challenge"),
	}
}

func parseMCPOAuthForm(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, mcpOAuthBodyLimit)
	return mediaType == "application/x-www-form-urlencoded" && r.ParseForm() == nil && uniqueOAuthParameters(r.PostForm)
}

func uniqueOAuthParameters(params url.Values) bool {
	for _, values := range params {
		if len(values) != 1 {
			return false
		}
	}
	return true
}

func mcpOAuthError(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(r.Context(), w, status, map[string]string{"error": code})
}
