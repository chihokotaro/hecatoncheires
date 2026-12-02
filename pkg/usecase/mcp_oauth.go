package usecase

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
)

const (
	mcpCodePrefix     = "mcp_code_"
	mcpAccessPrefix   = "mcp_at_"
	mcpCodeLifetime   = 5 * time.Minute
	MCPAccessLifetime = 8 * time.Hour
)

var (
	ErrMCPOAuthGrant    = goerr.New("invalid or expired MCP authorization grant")
	ErrMCPOAuthIdentity = goerr.New("Slack identity is no longer eligible for MCP")
)

// MCPOAuth issues access tokens for one MCP resource. The browser session is
// used only to approve a grant, and is never given to the MCP client.
type MCPOAuth struct {
	grants   interfaces.MCPOAuthRepository
	users    interfaces.SlackUserRepository
	resource string
}

func NewMCPOAuth(repo interfaces.Repository, resource string) *MCPOAuth {
	return &MCPOAuth{grants: repo.MCPOAuth(), users: repo.SlackUser(), resource: resource}
}

type MCPOAuthRequest struct {
	ClientID    string
	RedirectURI string
	Resource    string
	Challenge   string
}

func (uc *MCPOAuth) IssueCode(ctx context.Context, session *auth.Token, req MCPOAuthRequest) (string, error) {
	if session == nil || session.Sub == "" || session.Email == "" || session.IsExpired() {
		return "", ErrMCPOAuthIdentity
	}
	if req.Resource != uc.resource {
		return "", ErrMCPOAuthGrant
	}

	// Resolve the authenticated email uniquely in the synced directory. The
	// signed Slack subject must agree, so an address change cannot assign a
	// browser session to a different Slack account.
	email := model.NormalizeSlackEmail(session.Email)
	user, err := uc.users.FindByEmail(ctx, email)
	if err != nil {
		return "", goerr.Wrap(err, "resolve authenticated Slack email")
	}
	if user == nil || string(user.ID) != session.Sub {
		return "", ErrMCPOAuthIdentity
	}
	id, secret := auth.NewTokenID(), auth.NewTokenSecret()
	if err := uc.grants.Create(ctx, id, auth.MCPGrant{
		CodeHash: digest(secret.String()), ExpiresAt: time.Now().Add(mcpCodeLifetime),
		ClientID: req.ClientID, RedirectURI: req.RedirectURI, Resource: req.Resource, PKCE: req.Challenge,
		SlackUserID: string(user.ID), EmailHash: digest(email),
	}); err != nil {
		return "", goerr.Wrap(err, "save MCP authorization code")
	}
	return mcpCodePrefix + id.String() + "." + secret.String(), nil
}

func (uc *MCPOAuth) Exchange(ctx context.Context, code, verifier string, req MCPOAuthRequest) (string, error) {
	id, codeHash, ok := mcpCredential(code, mcpCodePrefix)
	if !ok || !validPKCEVerifier(verifier) || req.Resource != uc.resource {
		return "", ErrMCPOAuthGrant
	}
	proof := digest(verifier)
	challenge := base64.RawURLEncoding.EncodeToString(proof[:])
	secret := auth.NewTokenSecret()
	var replayed bool
	err := uc.grants.Update(ctx, id, func(grant *auth.MCPGrant) error {
		replayed = false
		now := time.Now()
		if grant.Revoked || !now.Before(grant.ExpiresAt) || grant.ClientID != req.ClientID ||
			grant.RedirectURI != req.RedirectURI || grant.Resource != req.Resource ||
			subtle.ConstantTimeCompare(grant.CodeHash[:], codeHash[:]) != 1 ||
			subtle.ConstantTimeCompare([]byte(grant.PKCE), []byte(challenge)) != 1 {
			return ErrMCPOAuthGrant
		}
		if grant.CodeUsed {
			grant.Revoked = true
			replayed = true
			return nil
		}
		grant.CodeUsed = true
		grant.TokenHash = digest(secret.String())
		grant.ExpiresAt = now.Add(MCPAccessLifetime)
		return nil
	})
	if (replayed && err == nil) || errors.Is(err, interfaces.ErrMCPGrantNotFound) {
		return "", ErrMCPOAuthGrant
	}
	if err != nil {
		return "", err
	}
	return mcpAccessPrefix + id.String() + "." + secret.String(), nil
}

func (uc *MCPOAuth) Authenticate(ctx context.Context, token string) (*auth.Token, error) {
	id, tokenHash, ok := mcpCredential(token, mcpAccessPrefix)
	if !ok {
		return nil, ErrMCPOAuthGrant
	}
	grant, err := uc.grants.Get(ctx, id)
	if errors.Is(err, interfaces.ErrMCPGrantNotFound) {
		return nil, ErrMCPOAuthGrant
	}
	if err != nil {
		return nil, goerr.Wrap(err, "read MCP access token")
	}
	if !grant.CodeUsed || grant.Revoked || !time.Now().Before(grant.ExpiresAt) || grant.Resource != uc.resource ||
		subtle.ConstantTimeCompare(grant.TokenHash[:], tokenHash[:]) != 1 {
		return nil, ErrMCPOAuthGrant
	}
	// Recheck against the current directory so removal, an email change, or
	// an ambiguous mapping also invalidates already issued credentials.
	userID := model.SlackUserID(grant.SlackUserID)
	users, err := uc.users.GetByIDs(ctx, []model.SlackUserID{userID})
	if err != nil {
		return nil, goerr.Wrap(err, "read authenticated Slack user")
	}
	user := users[userID]
	if user == nil {
		return nil, ErrMCPOAuthIdentity
	}
	email := model.NormalizeSlackEmail(user.Email)
	if email == "" || digest(email) != grant.EmailHash {
		return nil, ErrMCPOAuthIdentity
	}
	match, err := uc.users.FindByEmail(ctx, email)
	if err != nil {
		return nil, goerr.Wrap(err, "recheck authenticated Slack email")
	}
	if match == nil || string(match.ID) != grant.SlackUserID {
		return nil, ErrMCPOAuthIdentity
	}
	return &auth.Token{Sub: grant.SlackUserID}, nil
}

func validPKCEVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	const unreserved = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"
	return strings.IndexFunc(verifier, func(c rune) bool {
		return !strings.ContainsRune(unreserved, c)
	}) < 0
}

func mcpCredential(value, prefix string) (auth.TokenID, [32]byte, bool) {
	raw, ok := strings.CutPrefix(value, prefix)
	id, secret, separated := strings.Cut(raw, ".")
	if !ok || !separated || len(id) != 36 || len(secret) != 43 || auth.TokenID(id).Validate() != nil {
		return "", [32]byte{}, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(secret)
	if err != nil || len(decoded) != 32 {
		return "", [32]byte{}, false
	}
	return auth.TokenID(id), digest(secret), true
}

func digest(value string) [32]byte {
	return sha256.Sum256([]byte(value))
}
