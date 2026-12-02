package http

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
)

var mcpConsentPage = template.Must(template.New("mcp-consent").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Authorize MCP access</title></head>
<body><main>
<h1>Authorize MCP access</h1>
<p>Allow the MCP client at <strong>{{.Host}}</strong> to read workspaces, Cases, and Actions you can access as <strong>{{.Account}}</strong>?</p>
<p>Client-provided name: {{.Client}}</p>
<form method="post" action="/oauth/authorize">
{{range $name, $value := .Fields}}<input type="hidden" name="{{$name}}" value="{{$value}}">
{{end}}<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="deny">Cancel</button>
<button type="submit" name="decision" value="allow">Allow</button>
</form>
</main></body></html>`))

func (o *MCPOAuth) authorizeRequest(form url.Values) (usecase.MCPOAuthRequest, mcpOAuthClient, string) {
	req := o.grantRequest(form)
	client, registered := mcpRegisteredClient(req.ClientID, req.RedirectURI)
	switch {
	case !registered:
		return req, client, "invalid_request"
	case req.Resource != o.mcpBaseURL.String()+"/mcp":
		return req, client, "invalid_target"
	case form.Get("response_type") != "code":
		return req, client, "unsupported_response_type"
	case form.Get("scope") != "" && form.Get("scope") != mcpOAuthScope:
		return req, client, "invalid_scope"
	case form.Get("code_challenge_method") != "S256" || !validMCPChallenge(req.Challenge):
		return req, client, "invalid_request"
	default:
		return req, client, ""
	}
}

func validMCPChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	digest, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	return err == nil && len(digest) == sha256.Size
}

func mcpConsentFields(req usecase.MCPOAuthRequest, state string) url.Values {
	return url.Values{
		"client_id": {req.ClientID}, "redirect_uri": {req.RedirectURI}, "resource": {req.Resource},
		"code_challenge": {req.Challenge}, "code_challenge_method": {"S256"}, "response_type": {"code"},
		"scope": {mcpOAuthScope}, "state": {state},
	}
}

func (o *MCPOAuth) authorizePage(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Host, o.webURL.Host) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	form, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !uniqueOAuthParameters(form) {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	req, client, code := o.authorizeRequest(form)
	if code != "" {
		mcpOAuthError(w, r, http.StatusBadRequest, code)
		return
	}
	fields := mcpConsentFields(req, form.Get("state"))
	returnTo := mcpOAuthAuthorize + "?" + fields.Encode()
	if !validateReturnTo(returnTo) {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	session := o.browserSession(r)
	if session == nil {
		http.Redirect(w, r, "/api/auth/login?"+url.Values{"return_to": {returnTo}}.Encode(), http.StatusSeeOther)
		return
	}

	nonce := auth.NewTokenSecret().String()
	http.SetCookie(w, o.consentCookie(nonce, 600))
	target, err := url.Parse(req.RedirectURI)
	if err != nil {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	name := strings.TrimSpace(client.Name)
	if name == "" {
		name = "MCP client"
	}
	view := struct {
		Client, Host, Account, CSRF string
		Fields                      map[string]string
	}{name, target.Host, session.Email, consentHMAC(session, nonce, fields), make(map[string]string, len(fields))}
	for k, v := range fields {
		view.Fields[k] = v[0]
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The form posts to a fixed local path. Its 303 must reach the verified
	// client callback, including callbacks on a different origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	if err := mcpConsentPage.Execute(w, view); err != nil {
		errutil.Handle(r.Context(), err, "render MCP consent")
	}
}

func (o *MCPOAuth) authorizeDecision(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Host, o.webURL.Host) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !parseMCPOAuthForm(w, r) {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	req, _, code := o.authorizeRequest(r.PostForm)
	if code != "" {
		mcpOAuthError(w, r, http.StatusBadRequest, code)
		return
	}
	session := o.browserSession(r)
	nonce, err := r.Cookie(o.consentCookie("", -1).Name)
	fields := mcpConsentFields(req, r.PostForm.Get("state"))
	if session == nil || err != nil || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(consentHMAC(session, nonce.Value, fields))) {
		mcpOAuthError(w, r, http.StatusForbidden, "access_denied")
		return
	}

	var authCode, redirectError string
	switch r.PostForm.Get("decision") {
	case "allow":
		authCode, err = o.grants.IssueCode(r.Context(), session, req)
		if errors.Is(err, usecase.ErrMCPOAuthIdentity) {
			redirectError = "access_denied"
		} else if err != nil {
			errutil.Handle(r.Context(), err, "issue MCP authorization code")
			mcpOAuthError(w, r, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
	case "deny":
		redirectError = "access_denied"
	default:
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}

	http.SetCookie(w, o.consentCookie("", -1))
	target, err := url.Parse(req.RedirectURI)
	if err != nil {
		mcpOAuthError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	query := target.Query()
	query.Set("iss", o.mcpBaseURL.String())
	if state := fields.Get("state"); state != "" {
		query.Set("state", state)
	}
	if redirectError != "" {
		query.Set("error", redirectError)
	} else {
		query.Set("code", authCode)
	}
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

func (o *MCPOAuth) browserSession(r *http.Request) *auth.Token {
	id, idErr := r.Cookie("token_id")
	secret, secretErr := r.Cookie("token_secret")
	if idErr != nil || secretErr != nil {
		return nil
	}
	session, err := o.auth.ValidateToken(r.Context(), auth.TokenID(id.Value), auth.TokenSecret(secret.Value))
	if err != nil || session == nil || session.IsExpired() {
		return nil
	}
	return session
}

func (o *MCPOAuth) consentCookie(value string, age int) *http.Cookie {
	name := "mcp_oauth_consent"
	secure := o.webURL.Scheme == "https"
	if secure {
		name = "__Host-" + name
	}
	return &http.Cookie{Name: name, Value: value, MaxAge: age, Path: "/", Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

func consentHMAC(session *auth.Token, nonce string, fields url.Values) string {
	mac := hmac.New(sha256.New, []byte(session.Secret))
	// Both values are encoded as URL parameters, giving the nonce and request
	// fields an unambiguous boundary even if input contains separators.
	_, _ = mac.Write([]byte(url.Values{"nonce": {nonce}, "request": {fields.Encode()}}.Encode()))
	return hex.EncodeToString(mac.Sum(nil))
}
