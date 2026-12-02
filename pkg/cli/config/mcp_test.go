package config_test

import (
	"context"
	"testing"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/cli/config"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/urfave/cli/v3"
)

// runMCPConfigure parses args into an MCP config, invokes Configure inside the
// command Action (where the parsed cli.Command is available), and returns the
// results.
func runMCPConfigure(t *testing.T, args []string) (*config.MCP, interfaces.PolicyClient, map[string]string, error) {
	t.Helper()
	var m config.MCP
	var pc interfaces.PolicyClient
	var env map[string]string
	var cfgErr error
	cmd := &cli.Command{
		Name:  "test",
		Flags: append(m.Flags(), (&config.AppConfig{}).GlobalConfigFlags()...),
		Action: func(_ context.Context, c *cli.Command) error {
			pc, env, cfgErr = m.Configure(c)
			return nil
		},
	}
	gt.NoError(t, cmd.Run(context.Background(), append([]string{"test"}, args...))).Required()
	return &m, pc, env, cfgErr
}

func TestMCP_DisabledByDefault(t *testing.T) {
	m, pc, env, err := runMCPConfigure(t, nil)
	gt.NoError(t, err)
	gt.Bool(t, m.IsEnabled()).False()
	gt.Value(t, pc).Nil()
	gt.Value(t, env).Nil()
}

func TestMCP_EnabledWithoutPolicyIsError(t *testing.T) {
	_, _, _, err := runMCPConfigure(t, []string{"--mcp"})
	gt.Error(t, err)
}

func TestMCP_EnabledWithPolicyBuildsClient(t *testing.T) {
	m, pc, env, err := runMCPConfigure(t, []string{"--mcp", "--policy", "testdata/policy"})
	gt.NoError(t, err).Required()
	gt.Bool(t, m.IsEnabled()).True()
	gt.Value(t, pc).NotNil()
	gt.Value(t, env).NotNil()
}

func TestMCP_VerifiedIdentityConfig(t *testing.T) {
	path := writeGlobalConfig(t, "global.toml", `[mcp]
base_url = "https://mcp.example.com"
`)
	m, pc, _, err := runMCPConfigure(t, []string{"--mcp", "--global-config", path})
	gt.NoError(t, err).Required()
	gt.Value(t, pc).Nil()
	gt.Value(t, m.OAuth()).NotNil().Required()
	gt.String(t, m.OAuth().BaseURL).Equal("https://mcp.example.com")

	_, pc, _, err = runMCPConfigure(t, []string{"--mcp", "--global-config", path, "--policy", "testdata/policy"})
	gt.NoError(t, err).Required()
	gt.Value(t, pc).NotNil()

	other := writeGlobalConfig(t, "other.toml", `[mcp]
base_url = "https://mcp.other.example.com"
`)
	_, _, _, err = runMCPConfigure(t, []string{"--mcp", "--global-config", path, "--global-config", other})
	gt.Error(t, err).Is(config.ErrDuplicateMCPConfig)
}

func TestMCP_EmptyOAuthSectionUsesWebOrigin(t *testing.T) {
	path := writeGlobalConfig(t, "global.toml", "[mcp]\n")
	m, pc, _, err := runMCPConfigure(t, []string{"--mcp", "--global-config", path})
	gt.NoError(t, err).Required()
	gt.Value(t, pc).Nil()
	gt.Value(t, m.OAuth()).NotNil().Required()
	gt.String(t, m.OAuth().BaseURL).Equal("")
}

func TestMCP_RejectsOldURLKey(t *testing.T) {
	for _, tc := range []struct {
		name        string
		section     string
		anotherFile bool
	}{
		{name: "old key alone", section: `public_url = "https://mcp.example.com"`},
		{name: "empty old key", section: `public_url = ""`},
		{name: "both keys", section: `public_url = ""
base_url = "https://mcp.example.com"`},
		{name: "after another MCP section", section: `public_url = ""`, anotherFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--mcp"}
			if tc.anotherFile {
				current := writeGlobalConfig(t, "current.toml", "[mcp]\n")
				args = append(args, "--global-config", current)
			}
			old := writeGlobalConfig(t, "old.toml", "[mcp]\n"+tc.section+"\n")
			args = append(args, "--global-config", old)
			_, _, _, err := runMCPConfigure(t, args)
			gt.Error(t, err).Is(config.ErrLegacyMCPPublicURL)
		})
	}
}

func TestMCP_RejectsUnknownURLKey(t *testing.T) {
	path := writeGlobalConfig(t, "global.toml", `[mcp]
base-url = "https://mcp.example.com"
`)
	_, _, _, err := runMCPConfigure(t, []string{"--mcp", "--global-config", path})
	gt.Error(t, err).Is(config.ErrUnknownMCPConfigKey)
}

func TestMCP_RejectsNonStringBaseURL(t *testing.T) {
	path := writeGlobalConfig(t, "global.toml", "[mcp]\nbase_url = 123\n")
	_, _, _, err := runMCPConfigure(t, []string{"--mcp", "--global-config", path})
	gt.Error(t, err).Required()
}

func TestMCP_EnvPassthroughSnapshot(t *testing.T) {
	t.Setenv("MCP_TEST_TOKEN", "abc123")
	_, _, env, err := runMCPConfigure(t, []string{
		"--mcp",
		"--policy", "testdata/policy",
		"--mcp-env", "MCP_TEST_TOKEN",
		"--mcp-env", "MCP_TEST_ABSENT",
	})
	gt.NoError(t, err).Required()
	gt.Value(t, env["MCP_TEST_TOKEN"]).Equal("abc123")
	// Absent env vars are omitted, not stored as empty strings.
	_, present := env["MCP_TEST_ABSENT"]
	gt.Bool(t, present).False()
}
