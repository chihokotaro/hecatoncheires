package http_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/gt"
	httpctrl "github.com/m-mizutani/hecatoncheires/pkg/controller/http"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
)

type mcpBrowserSession struct {
	fakeAuthUC
	token *auth.Token
}

func newMCPBrowserSession() *mcpBrowserSession {
	return &mcpBrowserSession{token: auth.NewToken("UREADER", "  READER@EXAMPLE.COM ", "Reader")}
}

func (b *mcpBrowserSession) ValidateToken(_ context.Context, id auth.TokenID, secret auth.TokenSecret) (*auth.Token, error) {
	if id != b.token.ID || secret != b.token.Secret {
		return nil, goerr.New("unexpected browser credential")
	}
	return b.token, nil
}

func (b *mcpBrowserSession) cookies() []*http.Cookie {
	return []*http.Cookie{{Name: "token_id", Value: b.token.ID.String()}, {Name: "token_secret", Value: b.token.Secret.String()}}
}

func startMCPOAuthServer(t *testing.T, repo interfaces.Repository, browser *mcpBrowserSession, build func(*httpctrl.MCPOAuth) http.Handler) (*httptest.Server, *httpctrl.MCPOAuth) {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	t.Cleanup(srv.Close)
	origin := "http://" + srv.Listener.Addr().String()
	oauth, err := httpctrl.NewMCPOAuth(origin, "", browser, repo)
	gt.NoError(t, err).Required()
	server, err := httpctrl.New(http.NotFoundHandler(), httpctrl.WithAuth(browser), httpctrl.WithMCP(build(oauth)), httpctrl.WithMCPOAuth(oauth))
	gt.NoError(t, err).Required()
	srv.Config.Handler = server
	srv.Start()
	srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return srv, oauth
}

func oauthHTTP(t *testing.T, srv *httptest.Server, method, path, typ, body string, cookies ...*http.Cookie) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	gt.NoError(t, err).Required()
	if typ != "" {
		req.Header.Set("Content-Type", typ)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	resp, err := srv.Client().Do(req)
	gt.NoError(t, err).Required()
	data, err := io.ReadAll(resp.Body)
	gt.NoError(t, resp.Body.Close())
	gt.NoError(t, err).Required()
	return resp, data
}

const testMCPVerifier = "a_verifier_at_least_forty_three_characters_long"
const testMCPRedirect = "http://127.0.0.1:42137/callback?from=client"

func registerTestMCPClient(t *testing.T, srv *httptest.Server) url.Values {
	t.Helper()
	resp, data := oauthHTTP(t, srv, "POST", "/oauth/register", "application/json",
		`{"client_name":"Test MCP client","redirect_uris":["`+testMCPRedirect+`"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`)
	gt.Number(t, resp.StatusCode).Equal(http.StatusCreated).Required()
	var registration struct {
		ClientID string `json:"client_id"`
	}
	gt.NoError(t, json.Unmarshal(data, &registration)).Required()
	gt.String(t, registration.ClientID).NotEqual("").Required()
	sum := sha256.Sum256([]byte(testMCPVerifier))
	return url.Values{
		"client_id": {registration.ClientID}, "redirect_uri": {testMCPRedirect}, "response_type": {"code"},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"resource": {srv.URL + "/mcp"}, "scope": {"mcp:read"}, "state": {"client-state"},
	}
}

var mcpConsentField = regexp.MustCompile(`name="csrf" value="([a-f0-9]+)"`)

func mcpConsentForm(t *testing.T, srv *httptest.Server, fields url.Values, browser *mcpBrowserSession) (url.Values, []*http.Cookie) {
	t.Helper()
	resp, page := oauthHTTP(t, srv, "GET", "/oauth/authorize?"+fields.Encode(), "", "", browser.cookies()...)
	gt.Number(t, resp.StatusCode).Equal(http.StatusOK).Required()
	target, err := url.Parse(fields.Get("redirect_uri"))
	gt.NoError(t, err).Required()
	gt.String(t, string(page)).Contains(target.Host)
	gt.String(t, string(page)).Contains("Client-provided name: Test MCP client")
	gt.String(t, resp.Header.Get("Content-Security-Policy")).Equal("default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	matches := mcpConsentField.FindStringSubmatch(string(page))
	gt.Array(t, matches).Length(2).Required()
	form, err := url.ParseQuery(fields.Encode())
	gt.NoError(t, err).Required()
	form.Set("csrf", matches[1])
	form.Set("decision", "allow")
	return form, append(browser.cookies(), resp.Cookies()...)
}

func completeMCPConsent(t *testing.T, srv *httptest.Server, form url.Values, cookies []*http.Cookie) *url.URL {
	t.Helper()
	resp, _ := oauthHTTP(t, srv, "POST", "/oauth/authorize", "application/x-www-form-urlencoded", form.Encode(), cookies...)
	gt.Number(t, resp.StatusCode).Equal(http.StatusSeeOther).Required()
	target, err := resp.Location()
	gt.NoError(t, err).Required()
	gt.String(t, target.Query().Get("state")).Equal("client-state")
	gt.String(t, target.Query().Get("from")).Equal("client")
	gt.String(t, target.Query().Get("iss")).Equal(srv.URL)
	return target
}

func mcpExchangeForm(fields url.Values, code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testMCPVerifier},
		"redirect_uri": {fields.Get("redirect_uri")}, "client_id": {fields.Get("client_id")}, "resource": {fields.Get("resource")},
	}
}

func exchangeMCPToken(t *testing.T, srv *httptest.Server, form url.Values) string {
	t.Helper()
	resp, data := oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", form.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusOK).Required()
	gt.String(t, resp.Header.Get("Cache-Control")).Equal("no-store")
	var issued struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
		ExpiresIn   int    `json:"expires_in"`
	}
	gt.NoError(t, json.Unmarshal(data, &issued)).Required()
	gt.String(t, issued.TokenType).Equal("Bearer")
	gt.String(t, issued.Scope).Equal("mcp:read")
	gt.Bool(t, issued.ExpiresIn > 0).True()
	gt.String(t, issued.AccessToken).NotEqual("").Required()
	return issued.AccessToken
}

func issueMCPToken(t *testing.T, srv *httptest.Server, browser *mcpBrowserSession) string {
	t.Helper()
	fields := registerTestMCPClient(t, srv)
	form, cookies := mcpConsentForm(t, srv, fields, browser)
	code := completeMCPConsent(t, srv, form, cookies).Query().Get("code")
	gt.String(t, code).NotEqual("").Required()
	return exchangeMCPToken(t, srv, mcpExchangeForm(fields, code))
}

func TestMCPOAuth_DiscoveryConsentAndExchange(t *testing.T) {
	repo := memory.New()
	browser := newMCPBrowserSession()
	gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), []*model.SlackUser{{ID: "UREADER", Email: mcpTestEmail}})).Required()
	srv, _ := startMCPOAuthServer(t, repo, browser, func(oauth *httpctrl.MCPOAuth) http.Handler {
		return httpctrl.NewMCPHandler(nil, nil, model.NewWorkspaceRegistry(), nil, nil, oauth.IdentityOption(nil))
	})
	resp, _ := oauthHTTP(t, srv, "GET", "/mcp", "", "")
	gt.Number(t, resp.StatusCode).Equal(http.StatusUnauthorized)
	gt.String(t, resp.Header.Get("WWW-Authenticate")).Contains(srv.URL + "/.well-known/oauth-protected-resource/mcp")
	for path, fields := range map[string]map[string]string{
		"/.well-known/oauth-protected-resource/mcp": {"resource": srv.URL + "/mcp"},
		"/.well-known/oauth-authorization-server": {
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/oauth/authorize",
			"registration_endpoint": srv.URL + "/oauth/register", "token_endpoint": srv.URL + "/oauth/token",
		},
	} {
		resp, data := oauthHTTP(t, srv, "GET", path, "", "")
		gt.Number(t, resp.StatusCode).Equal(http.StatusOK)
		var document map[string]any
		gt.NoError(t, json.Unmarshal(data, &document)).Required()
		for key, expected := range fields {
			gt.Value(t, document[key]).Equal(expected)
		}
	}
	resp, _ = oauthHTTP(t, srv, "POST", "/oauth/register", "application/json",
		`{"redirect_uris":["http://app.example.com/callback"]}`)
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)

	fields := registerTestMCPClient(t, srv)
	resp, _ = oauthHTTP(t, srv, "GET", "/oauth/authorize?"+fields.Encode(), "", "")
	gt.Number(t, resp.StatusCode).Equal(http.StatusSeeOther)
	gt.String(t, resp.Header.Get("Location")).Contains("/api/auth/login?return_to=")
	fields.Set("code_challenge_method", "plain")
	resp, _ = oauthHTTP(t, srv, "GET", "/oauth/authorize?"+fields.Encode(), "", "")
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	fields.Set("code_challenge_method", "S256")
	form, cookies := mcpConsentForm(t, srv, fields, browser)
	resp, _ = oauthHTTP(t, srv, "POST", "/oauth/authorize", "application/x-www-form-urlencoded", form.Encode(), browser.cookies()...)
	gt.Number(t, resp.StatusCode).Equal(http.StatusForbidden)
	form.Set("state", "modified")
	resp, _ = oauthHTTP(t, srv, "POST", "/oauth/authorize", "application/x-www-form-urlencoded", form.Encode(), cookies...)
	gt.Number(t, resp.StatusCode).Equal(http.StatusForbidden)
	form.Set("state", "client-state")

	code := completeMCPConsent(t, srv, form, cookies).Query().Get("code")
	gt.String(t, code).NotEqual("").Required()
	exchange := mcpExchangeForm(fields, code)
	exchange.Set("resource", "https://another.example.com/mcp")
	resp, data := oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_target")
	exchange.Set("resource", srv.URL+"/mcp")
	exchange.Set("redirect_uri", "http://localhost:8888/")
	resp, data = oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_grant")
	exchange.Set("redirect_uri", testMCPRedirect)
	exchange.Set("code_verifier", strings.Repeat("x", 43))
	resp, data = oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_grant")
	exchange.Set("code_verifier", testMCPVerifier)
	token := exchangeMCPToken(t, srv, exchange)
	resp, data = oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_grant")
	req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/mcp", nil)
	gt.NoError(t, err).Required()
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = srv.Client().Do(req)
	gt.NoError(t, err).Required()
	gt.NoError(t, resp.Body.Close())
	gt.Number(t, resp.StatusCode).Equal(http.StatusUnauthorized)
}

func TestMCPOAuth_LoopbackRedirectMayChangePort(t *testing.T) {
	repo := memory.New()
	browser := newMCPBrowserSession()
	gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), []*model.SlackUser{{ID: "UREADER", Email: mcpTestEmail}})).Required()
	srv, _ := startMCPOAuthServer(t, repo, browser, func(_ *httpctrl.MCPOAuth) http.Handler {
		return http.NotFoundHandler()
	})
	fields := registerTestMCPClient(t, srv)
	for _, redirect := range []string{
		"http://127.0.0.1:42138/different?from=client",
		"http://localhost:42138/callback?from=client",
	} {
		fields.Set("redirect_uri", redirect)
		resp, _ := oauthHTTP(t, srv, "GET", "/oauth/authorize?"+fields.Encode(), "", "")
		gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	}
	callback := "http://127.0.0.1:42138/callback?from=client"
	fields.Set("redirect_uri", callback)
	form, cookies := mcpConsentForm(t, srv, fields, browser)
	target := completeMCPConsent(t, srv, form, cookies)
	gt.String(t, target.Host).Equal("127.0.0.1:42138")
	code := target.Query().Get("code")
	gt.String(t, code).NotEqual("").Required()
	exchange := mcpExchangeForm(fields, code)
	exchange.Set("redirect_uri", testMCPRedirect)
	resp, data := oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_grant")
	exchange.Set("redirect_uri", callback)
	exchangeMCPToken(t, srv, exchange)
}

func TestMCPOAuth_DeclineAndExpiredCode(t *testing.T) {
	repo := memory.New()
	browser := newMCPBrowserSession()
	gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), []*model.SlackUser{{ID: "UREADER", Email: mcpTestEmail}})).Required()
	srv, _ := startMCPOAuthServer(t, repo, browser, func(_ *httpctrl.MCPOAuth) http.Handler {
		return http.NotFoundHandler()
	})
	fields := registerTestMCPClient(t, srv)
	form, cookies := mcpConsentForm(t, srv, fields, browser)
	form.Set("decision", "deny")
	target := completeMCPConsent(t, srv, form, cookies)
	gt.String(t, target.Query().Get("error")).Equal("access_denied")
	gt.String(t, target.Query().Get("code")).Equal("")

	form, cookies = mcpConsentForm(t, srv, fields, browser)
	code := completeMCPConsent(t, srv, form, cookies).Query().Get("code")
	id, _, ok := strings.Cut(strings.TrimPrefix(code, "mcp_code_"), ".")
	gt.Bool(t, ok).True().Required()
	gt.NoError(t, repo.MCPOAuth().Update(t.Context(), auth.TokenID(id), func(grant *auth.MCPGrant) error {
		grant.ExpiresAt = time.Now().Add(-time.Minute)
		return nil
	})).Required()
	exchange := mcpExchangeForm(fields, code)
	resp, data := oauthHTTP(t, srv, "POST", "/oauth/token", "application/x-www-form-urlencoded", exchange.Encode())
	gt.Number(t, resp.StatusCode).Equal(http.StatusBadRequest)
	gt.String(t, string(data)).Contains("invalid_grant")
}

func TestMCPOAuth_DeniesUnmappedAndAmbiguousIdentity(t *testing.T) {
	for name, users := range map[string][]*model.SlackUser{
		"missing":    {},
		"wrong user": {{ID: "UOTHER", Email: mcpTestEmail}},
		"duplicate":  {{ID: "UREADER", Email: mcpTestEmail}, {ID: "UOTHER", Email: "READER@EXAMPLE.COM"}},
	} {
		t.Run(name, func(t *testing.T) {
			repo := memory.New()
			browser := newMCPBrowserSession()
			gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), users)).Required()
			srv, _ := startMCPOAuthServer(t, repo, browser, func(_ *httpctrl.MCPOAuth) http.Handler {
				return http.NotFoundHandler()
			})
			form, cookies := mcpConsentForm(t, srv, registerTestMCPClient(t, srv), browser)
			target := completeMCPConsent(t, srv, form, cookies)
			gt.String(t, target.Query().Get("error")).Equal("access_denied")
			gt.String(t, target.Query().Get("code")).Equal("")
		})
	}
}

func TestMCPOAuth_ConfigAndPublicHost(t *testing.T) {
	repo := memory.New()
	browser := newMCPBrowserSession()
	for _, invalid := range []string{"http://mcp.example.com", "https://mcp.example.com/prefix", "https://mcp.example.com?query=1", "https://user@mcp.example.com", "https://mcp.example.com/#"} {
		_, err := httpctrl.NewMCPOAuth("https://web.example.com", invalid, browser, repo)
		gt.Error(t, err)
	}
	_, err := httpctrl.NewMCPOAuth("https://web.example.com", "", &fakeAuthUC{isNoAuthn: true}, repo)
	gt.Error(t, err)

	oauth, err := httpctrl.NewMCPOAuth("https://web.example.com", "https://mcp.example.com", browser, repo)
	gt.NoError(t, err).Required()
	server, err := httpctrl.New(http.NotFoundHandler(),
		httpctrl.WithMCP(httpctrl.NewMCPHandler(nil, nil, nil, nil, nil, oauth.IdentityOption(nil))),
		httpctrl.WithMCPOAuth(oauth))
	gt.NoError(t, err).Required()
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", "/mcp"} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest("GET", "https://unknown.example.com"+path, nil))
		gt.Number(t, w.Code).Equal(http.StatusNotFound)
		gt.String(t, w.Header().Get("WWW-Authenticate")).Equal("")
	}
	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest("GET", "https://mcp.example.com/.well-known/oauth-authorization-server", nil))
	gt.Number(t, w.Code).Equal(http.StatusOK)
	gt.String(t, w.Body.String()).Contains("https://web.example.com/oauth/authorize")
	w = httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequest("GET", "https://mcp.example.com/oauth/authorize", nil))
	gt.Number(t, w.Code).Equal(http.StatusNotFound)
}

func TestMCPOAuth_RechecksTheDirectoryForIssuedTokens(t *testing.T) {
	repo := memory.New()
	browser := newMCPBrowserSession()
	gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), []*model.SlackUser{{ID: "UREADER", Email: mcpTestEmail}})).Required()
	srv, _ := startMCPOAuthServer(t, repo, browser, func(oauth *httpctrl.MCPOAuth) http.Handler {
		return httpctrl.NewMCPHandler(nil, nil, model.NewWorkspaceRegistry(), nil, nil, oauth.IdentityOption(nil))
	})
	token := issueMCPToken(t, srv, browser)
	for _, update := range []*model.SlackUser{
		{ID: "UOTHER", Email: mcpTestEmail},
		{ID: "UREADER", Email: "new@example.com"},
	} {
		gt.NoError(t, repo.SlackUser().SaveMany(t.Context(), []*model.SlackUser{update})).Required()
		req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/mcp", nil)
		gt.NoError(t, err).Required()
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := srv.Client().Do(req)
		gt.NoError(t, err).Required()
		gt.NoError(t, resp.Body.Close())
		gt.Number(t, resp.StatusCode).Equal(http.StatusForbidden)
	}
}
