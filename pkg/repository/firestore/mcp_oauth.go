package firestore

import (
	"context"

	"cloud.google.com/go/firestore"
	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type mcpOAuthRepository struct {
	client *firestore.Client
}

func (r mcpOAuthRepository) grant(id auth.TokenID) *firestore.DocumentRef {
	return r.client.Collection("mcp_oauth_grants").Doc(id.String())
}

func (r mcpOAuthRepository) Create(ctx context.Context, id auth.TokenID, grant auth.MCPGrant) error {
	if _, err := r.grant(id).Create(ctx, grant); err != nil {
		return goerr.Wrap(err, "create MCP authorization grant")
	}
	return nil
}

func (r mcpOAuthRepository) Get(ctx context.Context, id auth.TokenID) (auth.MCPGrant, error) {
	doc, err := r.grant(id).Get(ctx)
	return decodeMCPGrant(doc, err)
}

func (r mcpOAuthRepository) Update(ctx context.Context, id auth.TokenID, transition func(*auth.MCPGrant) error) error {
	ref := r.grant(id)
	return r.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		doc, err := tx.Get(ref)
		grant, err := decodeMCPGrant(doc, err)
		if err != nil {
			return err
		}
		if err := transition(&grant); err != nil {
			return err
		}
		return tx.Set(ref, grant)
	})
}

func decodeMCPGrant(doc *firestore.DocumentSnapshot, err error) (auth.MCPGrant, error) {
	var grant auth.MCPGrant
	if status.Code(err) == codes.NotFound {
		return grant, interfaces.ErrMCPGrantNotFound
	}
	if err != nil {
		return grant, goerr.Wrap(err, "read MCP authorization grant")
	}
	if err := doc.DataTo(&grant); err != nil {
		return grant, goerr.Wrap(err, "decode MCP authorization grant")
	}
	return grant, nil
}

func (f *Firestore) MCPOAuth() interfaces.MCPOAuthRepository {
	return mcpOAuthRepository{client: f.client}
}
