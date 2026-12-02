package http_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	httpctrl "github.com/m-mizutani/hecatoncheires/pkg/controller/http"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/logging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpTestEmail = "reader@example.com"

type mcpRoundTripFunc func(*http.Request) (*http.Response, error)

func (f mcpRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mcpRegoPolicy(t *testing.T, rego string) interfaces.PolicyClient {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.rego")
	gt.NoError(t, os.WriteFile(path, []byte(rego), 0600)).Required()
	pc, err := policy.New([]string{path})
	gt.NoError(t, err).Required()
	return pc
}

func TestMCP_IdentityAppliesWorkspaceAccess(t *testing.T) {
	ctx := context.Background()
	repo := memory.New()
	gt.NoError(t, repo.SlackUser().SaveMany(ctx, []*model.SlackUser{
		{ID: "UREADER", Email: mcpTestEmail},
		{ID: "UOTHER", Email: "other@example.com"},
	})).Required()
	registry := model.NewWorkspaceRegistry()
	for _, ws := range []string{"visible", "restricted"} {
		registry.Register(&model.WorkspaceEntry{
			Workspace:       model.Workspace{ID: ws, Name: ws},
			ActionStatusSet: model.DefaultActionStatusSet(),
		})
	}
	workspacePolicy := mcpRegoPolicy(t, `package authz
	default allow := false
	allow if { input.workspace.id == "visible"; input.user.id == "UREADER" }
	allow if { input.workspace.id == "restricted"; input.user.id == "UOTHER" }
	`)
	access, err := usecase.NewWorkspaceAccessUseCase(registry, map[string]interfaces.PolicyClient{
		"visible": workspacePolicy, "restricted": workspacePolicy,
	}, repo.SlackUser(), usecase.WorkspaceAccessCacheConfig{Size: 8, TTL: time.Minute})
	gt.NoError(t, err).Required()
	mcpPolicy := mcpRegoPolicy(t, `package auth.mcp
	default allow := false
	allow if {
		input.slack_user_id == "UREADER"
		not input.req.header["Authorization"]
		input.tool.name != "hecaton_get_actions"
	}
	user := "UOTHER"
	`)
	caseUC := usecase.NewCaseUseCase(repo, registry, nil, nil, "")
	actionUC := usecase.NewActionUseCase(repo, registry, nil, "", nil)
	var publicCaseID, publicActionID int64
	for _, private := range []bool{false, true} {
		c, err := repo.Case().Create(ctx, "visible", &model.Case{
			Title: "Case", ReporterID: "UREADER", IsPrivate: private, ChannelUserIDs: []string{"UREADER"},
		})
		gt.NoError(t, err).Required()
		a, err := actionUC.CreateAction(ctx, "visible", c.ID, "Action", "Description", "", "", types.ActionStatusTodo, nil)
		gt.NoError(t, err).Required()
		if !private {
			publicCaseID, publicActionID = c.ID, a.ID
		}
	}

	for _, tc := range []struct {
		name    string
		policy  interfaces.PolicyClient
		denyGet bool
	}{
		{name: "identity only"},
		{name: "identity and policy", policy: mcpPolicy, denyGet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			browser := newMCPBrowserSession()
			var logs strings.Builder
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			srv, _ := startMCPOAuthServer(t, repo, browser, func(oauth *httpctrl.MCPOAuth) http.Handler {
				handler := httpctrl.NewMCPHandler(caseUC, actionUC, registry, tc.policy, nil, oauth.IdentityOption(access))
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(w, r.WithContext(logging.With(r.Context(), logger)))
				})
			})
			token := issueMCPToken(t, srv, browser)
			t.Cleanup(func() {
				srv.Close()
				seen := map[string]bool{}
				for line := range strings.SplitSeq(logs.String(), "\n") {
					if line == "" {
						continue
					}
					var record map[string]any
					gt.NoError(t, json.Unmarshal([]byte(line), &record)).Required()
					if record["msg"] != "MCP tool call" || record["tool"] != "hecaton_list_cases" {
						continue
					}
					gt.Value(t, record["slack_user_id"]).Equal("UREADER")
					workspace, _ := record["workspace_id"].(string)
					outcome, _ := record["outcome"].(string)
					seen[workspace+"/"+outcome] = true
				}
				gt.Bool(t, seen["visible/success"]).True()
				gt.Bool(t, seen["restricted/denied"]).True()
				gt.Bool(t, strings.Contains(logs.String(), token)).False()
				gt.Bool(t, strings.Contains(logs.String(), mcpTestEmail)).False()
			})
			client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{
				Transport: mcpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					r = r.Clone(r.Context())
					r.Header.Set("Authorization", "Bearer "+token)
					return srv.Client().Transport.RoundTrip(r)
				}),
			}}, nil)
			gt.NoError(t, err).Required()
			t.Cleanup(func() { gt.NoError(t, session.Close()) })

			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "hecaton_list_workspaces"})
			gt.NoError(t, err).Required()
			gt.Bool(t, res.IsError).False().Required()
			var workspaces struct {
				Workspaces []struct{ ID string }
			}
			decodeStructured(t, res, &workspaces)
			gt.Array(t, workspaces.Workspaces).Length(1).Required()
			gt.String(t, workspaces.Workspaces[0].ID).Equal("visible")

			for _, tool := range []struct {
				name string
				ids  []int64
				key  string
			}{
				{name: "hecaton_list_cases", key: "cases"},
				{name: "hecaton_get_cases", ids: []int64{publicCaseID}, key: "cases"},
				{name: "hecaton_list_actions", key: "actions"},
				{name: "hecaton_get_actions", ids: []int64{publicActionID}, key: "actions"},
			} {
				t.Run(tool.name, func(t *testing.T) {
					args := map[string]any{"workspace_id": "restricted"}
					if tool.ids != nil {
						args["ids"] = tool.ids
					}
					res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.name, Arguments: args})
					gt.NoError(t, err).Required()
					gt.Bool(t, res.IsError).True()

					args["workspace_id"] = "visible"
					res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: tool.name, Arguments: args})
					gt.NoError(t, err).Required()
					deniedByMCPPolicy := tc.denyGet && tool.name == "hecaton_get_actions"
					gt.Value(t, res.IsError).Equal(deniedByMCPPolicy).Required()
					if !deniedByMCPPolicy {
						var out map[string][]json.RawMessage
						decodeStructured(t, res, &out)
						gt.Array(t, out[tool.key]).Length(1)
					}
				})
			}
		})
	}
}
