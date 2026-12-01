package auth

import "time"

// MCPGrant stores a pending authorization code or an access token. Only
// digests of the bearer credentials are persisted.
type MCPGrant struct {
	CodeHash    [32]byte
	TokenHash   [32]byte
	CodeUsed    bool
	Revoked     bool
	ExpiresAt   time.Time
	ClientID    string
	RedirectURI string
	Resource    string
	PKCE        string
	SlackUserID string
	EmailHash   [32]byte
}
