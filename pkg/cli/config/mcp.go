package config

import (
	"log/slog"
	"os"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/urfave/cli/v3"
)

// MCP holds the configuration for the MCP (Model Context Protocol) server
// endpoint and its Rego-based authorization. The MCP endpoint is only exposed
// when enabled with either verified user identity or a Rego policy.
type MCP struct {
	enabled bool
	// policyPaths and envPassthrough are read from the cli.Command in
	// Configure, since urfave/cli/v3 StringSliceFlag does not support
	// Destination.
	policyPaths    []string
	envPassthrough []string
	oauth          *MCPOAuthSection
}

// MCPOAuthSection opts into MCP OAuth in global TOML.
type MCPOAuthSection struct {
	BaseURL string
}

// Flags returns CLI flags for the MCP server and its policy source.
func (m *MCP) Flags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:        "mcp",
			Usage:       "Enable the MCP endpoint at /mcp (requires [mcp] OAuth settings or --policy)",
			Value:       false,
			Sources:     cli.EnvVars("HECATONCHEIRES_MCP"),
			Destination: &m.enabled,
		},
		&cli.StringSliceFlag{
			Name:     "policy",
			Usage:    "Paths to Rego policy files or directories used to authorize MCP requests (data.auth.mcp). Can be specified multiple times.",
			Sources:  cli.EnvVars("HECATONCHEIRES_POLICY"),
			Category: "MCP",
		},
		&cli.StringSliceFlag{
			Name:     "mcp-env",
			Usage:    "Names of environment variables to expose to the Rego policy as input.env (allow-list). Can be specified multiple times.",
			Sources:  cli.EnvVars("HECATONCHEIRES_MCP_ENV"),
			Category: "MCP",
		},
	}
}

// IsEnabled reports whether the MCP endpoint should be wired.
func (m *MCP) IsEnabled() bool {
	return m.enabled
}

// OAuth returns the configured OAuth mode, or nil for policy-only MCP.
func (m *MCP) OAuth() *MCPOAuthSection {
	return m.oauth
}

// Configure loads the OAuth settings and builds the optional policy client.
func (m *MCP) Configure(c *cli.Command) (interfaces.PolicyClient, map[string]string, error) {
	if !m.enabled {
		return nil, nil, nil
	}

	m.policyPaths = c.StringSlice("policy")
	m.envPassthrough = c.StringSlice("mcp-env")

	oauth, err := loadMCPOAuth(c.StringSlice("global-config"))
	if err != nil {
		return nil, nil, goerr.Wrap(err, "failed to configure MCP OAuth")
	}
	m.oauth = oauth
	if len(m.policyPaths) == 0 {
		if oauth == nil {
			return nil, nil, goerr.New("--mcp requires [mcp] OAuth settings or at least one --policy path")
		}
		return nil, nil, nil
	}

	pc, err := policy.New(m.policyPaths)
	if err != nil {
		return nil, nil, goerr.Wrap(err, "failed to build policy client for MCP")
	}

	return pc, m.envSnapshot(), nil
}

func loadMCPOAuth(paths []string) (*MCPOAuthSection, error) {
	files, err := collectTOMLFiles(paths)
	if err != nil {
		return nil, goerr.Wrap(err, "failed to collect global config files")
	}
	var oauth *MCPOAuthSection
	for _, path := range files {
		cfg, err := loadGlobalConfigFile(path)
		if err != nil {
			return nil, goerr.Wrap(err, "failed to load global config")
		}
		if cfg.MCP == nil {
			continue
		}
		section, err := parseMCPOAuthSection(*cfg.MCP)
		if err != nil {
			return nil, goerr.Wrap(err, "invalid [mcp] configuration", goerr.V(ConfigPathKey, path))
		}
		if oauth != nil {
			return nil, goerr.Wrap(ErrDuplicateMCPConfig, "more than one global config file defines [mcp]", goerr.V(ConfigPathKey, path))
		}
		oauth = section
	}
	return oauth, nil
}

// parseMCPOAuthSection validates the MCP table without changing how other
// global sections handle keys from newer versions.
func parseMCPOAuthSection(fields map[string]any) (*MCPOAuthSection, error) {
	if _, exists := fields["public_url"]; exists {
		return nil, ErrLegacyMCPPublicURL
	}

	section := &MCPOAuthSection{}
	for key, value := range fields {
		if key != "base_url" {
			return nil, goerr.Wrap(ErrUnknownMCPConfigKey, "unknown field in [mcp]", goerr.V("key", key))
		}
		baseURL, ok := value.(string)
		if !ok {
			return nil, goerr.New("[mcp] base_url must be a string")
		}
		section.BaseURL = baseURL
	}
	return section, nil
}

// envSnapshot reads the current values of the allow-listed environment
// variables. Names absent from the environment are omitted so the policy sees
// only the variables that are actually set.
func (m *MCP) envSnapshot() map[string]string {
	out := make(map[string]string, len(m.envPassthrough))
	for _, name := range m.envPassthrough {
		if v, ok := os.LookupEnv(name); ok {
			out[name] = v
		}
	}
	return out
}

// LogAttrs returns log attributes describing the MCP configuration. Only the
// env variable names are logged, never their values.
func (m *MCP) LogAttrs() []slog.Attr {
	return []slog.Attr{
		slog.Bool("enabled", m.enabled),
		slog.Bool("verified_identity", m.oauth != nil),
		slog.Int("policy_paths", len(m.policyPaths)),
		slog.Any("env_passthrough", m.envPassthrough),
	}
}
