package memory

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
)

type mcpOAuthRepository struct {
	mu     sync.RWMutex
	grants map[auth.TokenID]auth.MCPGrant
}

func (r *mcpOAuthRepository) Create(_ context.Context, id auth.TokenID, grant auth.MCPGrant) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	maps.DeleteFunc(r.grants, func(_ auth.TokenID, grant auth.MCPGrant) bool { return !now.Before(grant.ExpiresAt) })
	if _, exists := r.grants[id]; exists {
		return goerr.New("MCP authorization grant already exists")
	}
	r.grants[id] = grant
	return nil
}

func (r *mcpOAuthRepository) Get(_ context.Context, id auth.TokenID) (auth.MCPGrant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	grant, exists := r.grants[id]
	if !exists {
		return grant, interfaces.ErrMCPGrantNotFound
	}
	return grant, nil
}

func (r *mcpOAuthRepository) Update(_ context.Context, id auth.TokenID, transition func(*auth.MCPGrant) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	grant, exists := r.grants[id]
	if !exists {
		return interfaces.ErrMCPGrantNotFound
	}
	if err := transition(&grant); err != nil {
		return err
	}
	r.grants[id] = grant
	return nil
}

func (m *Memory) MCPOAuth() interfaces.MCPOAuthRepository {
	return m.mcpOAuth
}
