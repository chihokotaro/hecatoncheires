package interfaces

import (
	"context"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
)

var ErrMCPGrantNotFound = goerr.New("MCP authorization grant not found")

// MCPOAuthRepository stores OAuth grants separately from browser sessions.
type MCPOAuthRepository interface {
	Create(ctx context.Context, id auth.TokenID, grant auth.MCPGrant) error
	Get(ctx context.Context, id auth.TokenID) (auth.MCPGrant, error)
	// Update atomically applies a transition. Firestore may retry the
	// callback, which must have no external side effects.
	Update(ctx context.Context, id auth.TokenID, transition func(*auth.MCPGrant) error) error
}
