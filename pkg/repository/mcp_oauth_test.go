package repository_test

import (
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
)

func TestMemoryMCPOAuthRepository(t *testing.T) {
	testMCPOAuthRepository(t, memory.New().MCPOAuth())
}

func TestFirestoreMCPOAuthRepository(t *testing.T) {
	testMCPOAuthRepository(t, newFirestoreRepository(t).MCPOAuth())
}

func testMCPOAuthRepository(t *testing.T, repo interfaces.MCPOAuthRepository) {
	t.Helper()
	ctx := t.Context()
	id := auth.NewTokenID()
	original := auth.MCPGrant{
		ExpiresAt: time.Now().Add(time.Minute).Truncate(time.Microsecond).UTC(),
		CodeHash:  sha256.Sum256([]byte("code fixture")), EmailHash: sha256.Sum256([]byte("email fixture")),
		Resource: "https://mcp.example.com/mcp", ClientID: "example",
	}
	_, err := repo.Get(ctx, id)
	gt.Error(t, err).Is(interfaces.ErrMCPGrantNotFound)
	gt.NoError(t, repo.Create(ctx, id, original)).Required()
	read, err := repo.Get(ctx, id)
	gt.NoError(t, err).Required()
	gt.Value(t, read).Equal(original)

	// A code may be exchanged by any replica, but only one transition wins.
	var successes atomic.Int32
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			err := repo.Update(ctx, id, func(grant *auth.MCPGrant) error {
				if grant.CodeUsed {
					return interfaces.ErrMCPGrantNotFound
				}
				grant.CodeUsed = true
				return nil
			})
			if err == nil {
				successes.Add(1)
				return
			}
			gt.Error(t, err).Is(interfaces.ErrMCPGrantNotFound)
		})
	}
	workers.Wait()
	gt.Number(t, successes.Load()).Equal(1)
	read, err = repo.Get(ctx, id)
	gt.NoError(t, err).Required()
	gt.Bool(t, read.CodeUsed).True()
}
