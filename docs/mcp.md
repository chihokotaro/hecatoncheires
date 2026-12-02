# MCP Server

Hecatoncheires can expose a read-only [Model Context Protocol](https://modelcontextprotocol.io/)
(MCP) endpoint so that AI clients (Claude and other MCP-capable hosts) can read
Workspaces, Cases, and Actions. The endpoint is served over **Streamable HTTP**
on the same HTTP server as the GraphQL API and Slack webhooks, and every tool
call is authorized using a verified Slack identity or a Rego policy.

## Enabling

The endpoint is disabled by default. For OAuth user access, add a deployment-wide
`[mcp]` section and enable `--mcp`:

```toml
[mcp]
# Optional when clients use the same origin as the Web UI.
base_url = "https://mcp.example.com"
```

```bash
hecatoncheires serve --mcp --base-url https://web.example.com --global-config ./global.toml
```

`--base-url` is the browser-facing origin for the existing Sign in with Slack
configuration. `[mcp].base_url` is the MCP client-facing origin used for OAuth
discovery and token exchange. It defaults to `--base-url`. Set each origin
without a path. Use HTTPS, or HTTP on loopback for
local development. MCP OAuth requires Slack browser login credentials.
Configure the MCP client with the Streamable HTTP URL
`https://mcp.example.com/mcp` and enable OAuth in the client.

The client discovers the protected-resource and authorization-server metadata
and registers a public client. It opens the consent page in a browser. The
user signs in with Slack and approves read access. The client exchanges a
one-time code using PKCE S256 and sends the resulting resource-bound access
token in `Authorization: Bearer <access_token>`. Codes expire after five
minutes and access tokens after eight hours. When an access token expires, the
client authorizes again. Client callbacks must use HTTPS or HTTP on loopback.
HTTP loopback clients may choose a different port on each authorization. See [MCP Authorization](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization).

### Slack identity and access

Enable Slack user synchronization with the `users:read` and `users:read.email`
scopes. The signed-in email must match exactly one synchronized account after
ignoring letter case and surrounding whitespace. Its Slack ID must agree
with the signed-in Slack subject. The server rechecks the mapping when a
client uses the token. Workspace listings and Case and Action reads use
the same workspace access rules as the Web UI. A workspace with no
`[authz]` policy allows every matched user, including synced Slack guests.

Before switching traffic, verify consent and authorization with the intended
MCP client and a synced Slack account. Confirm the client lists only permitted
workspaces, and check that an explicit request for a denied workspace fails.

To retain policy-only access for existing integrations, omit `[mcp]` and
supply at least one Rego policy with `--policy`:

```bash
hecatoncheires serve \
  --mcp \
  --policy ./policies/mcp.rego \
  --mcp-env MCP_TOKEN
```

Setting `[mcp]` requires an OAuth access token on every request to that instance's
`/mcp`, even if a Rego policy would allow the call. Migrate policy-only clients
before the switch or keep policy-only and verified-identity clients on
separately configured instances and routes.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--mcp` | `HECATONCHEIRES_MCP` | `false` | Enable the `/mcp` endpoint |
| `--policy` | `HECATONCHEIRES_POLICY` | - | Rego policy file(s) or directory(ies). Repeatable. Required for policy-only access |
| `--mcp-env` | `HECATONCHEIRES_MCP_ENV` | - | Names of environment variables exposed to the policy as `input.env` (allow-list). Repeatable |

When `--mcp` is set, `serve` requires a valid `[mcp]` section or `--policy`.
Unknown `[mcp]` keys and invalid values fail startup when `--mcp` is enabled,
even when a policy is supplied.

The endpoint is mounted at `POST/GET /mcp`. Point your MCP client's
Streamable HTTP transport at `https://your-host/mcp`.

## Tools

All tools are read-only and prefixed with `hecaton_` so they stay namespaced in
a client that aggregates several MCP servers.

| Tool | Input | Returns |
|------|-------|---------|
| `hecaton_list_workspaces` | _(none)_ | Accessible workspaces with details: `id`, `name`, `description`, `emoji`, `color`, `case_mode`, `action_statuses`, `case_statuses`, `field_schema` (each field: `id`, `name`, `type`, and — when the field sets one — `semantic` plus `semantic_hint`, an English description of the expected value; when the field sets `validation.pattern`, `pattern` plus `pattern_hint`, which states that the whole value must match the pattern) |
| `hecaton_list_cases` | `workspace_id` (required), `status` (optional: `DRAFT`/`OPEN`/`CLOSED`) | Case summaries (`id`, `title`, `status`, `board_status`, `reporter_id`, `assignee_ids`, `due_date` (RFC3339, omitted when unset; see [`[case] due_date`](configuration.md#built-in-case-due-date-case-due_date)), `created_at`, `updated_at`) |
| `hecaton_get_cases` | `workspace_id` (required), `ids` (required, `[]int`) | Full case details (summary fields plus `description`, `slack_channel_id`, `slack_thread_ts`, `field_values`, `agent_source_ids`) |
| `hecaton_list_actions` | `workspace_id` (required), `case_id` (optional), `include_archived` (optional `bool`) | Action details (`id`, `case_id`, `title`, `description`, `assignee_id`, `status`, `due_date`, `archived_at`, `slack_message_ts`, timestamps) |
| `hecaton_get_actions` | `workspace_id` (required), `ids` (required, `[]int`) | Action details |

### Private cases are never exposed

Private Cases — and **every Action beneath them** — are never returned over
MCP, regardless of channel membership. This is stricter than the Web/Slack
behaviour (where a member can view a private Case). Specifically:

- `hecaton_list_cases` omits private Cases entirely.
- `hecaton_get_cases` silently omits any requested private Case (and any
  non-existent ID), so the response never reveals that such a Case exists.
- `hecaton_list_actions` omits Actions whose parent Case is private; passing a
  private `case_id` returns an empty list.
- `hecaton_get_actions` silently omits Actions whose parent Case is private.

### Archived cases are not listed

`hecaton_list_cases` returns only the active archive slice. A Case that has been
archived (see [Archiving a Case](./user_guide.md#archiving-a-case)) is left out
regardless of the `status` argument, and the tool exposes no argument to ask for
it — the read surface stays what the team currently works on.

`hecaton_get_cases` is unaffected: fetching a known id still returns the Case,
with `archived_at` absent from the summary fields. Use the GraphQL
`cases(filter: ARCHIVED)` query when an archived Case has to be enumerated.

## Authorization (Rego)

When `--policy` is supplied, tool calls must pass the Rego entrypoint
**`data.auth.mcp`**. The policy receives an `input` document and must return an
object with an `allow` boolean and an optional `user` string.

In verified identity mode, the MCP policy can further restrict calls that pass
the workspace's [`[authz]` policy](./configuration.md#authorization-section-authz).
In policy-only mode, `data.auth.mcp` determines access for the integration.
Use `input.tool.workspace_id` to restrict workspace-scoped calls and gate
`hecaton_list_workspaces` separately if the client should not list all workspaces.

### Policy input

```json
{
  "req": {
    "method": "POST",
    "path": "/mcp",
    "header": { "Authorization": ["Bearer ..."] }
  },
  "env": { "MCP_TOKEN": "..." },
  "tool": {
    "name": "hecaton_list_cases",
    "workspace_id": "security",
    "args": { "workspace_id": "security", "status": "OPEN" }
  }
}
```

- `req` — the inbound HTTP request (method, path, headers). The request body is
  not included; the tool call is surfaced separately via `tool`.
- `env` — only the environment variables named with `--mcp-env`.
- `tool` — the tool name, the target `workspace_id` (when the tool takes one),
  and the full argument map, so a policy can authorize per tool / workspace /
  argument.
- `slack_user_id` — the caller's resolved Slack user ID in verified identity
  mode. The OAuth `Authorization` header is removed from `req.header`
  before evaluation. In this mode, base additional restrictions on the
  verified Slack ID and tool inputs.

### Policy output

```json
{ "allow": true, "user": "U0123456789" }
```

- `allow` (boolean, required) — gates the call. When false, the tool returns an
  authorization error and no data is read.
- `user` (string, optional) — the Slack user ID the request acts as in
  policy-only mode. In verified identity mode, the authenticated Slack user
  always remains the caller.

### Example policy for policy-only access

```rego
package auth.mcp

default allow := false

# Allow when the Authorization header carries the shared MCP token supplied
# via --mcp-env MCP_TOKEN.
allow if {
	input.req.header.Authorization[0] == sprintf("Bearer %s", [input.env.MCP_TOKEN])
}

# Act as a fixed Slack user.
user := "U0123456789" if {
	input.req.header.Authorization[0] == sprintf("Bearer %s", [input.env.MCP_TOKEN])
}

# You can also authorize per tool or workspace, e.g. allow only listing:
# allow if { input.tool.name == "hecaton_list_workspaces" }
```

Policies are compiled once at startup; a malformed policy makes `serve` fail
immediately rather than at the first request.

## Security notes

- **Route OAuth endpoints explicitly.** On a separate MCP ingress, route
  `POST/GET /mcp`, `GET /.well-known/oauth-protected-resource/mcp`,
  `GET /.well-known/oauth-authorization-server`, and `POST /oauth/register`
  and `POST /oauth/token` to the MCP backend. Keep `GET/POST /oauth/authorize`
  and the Slack browser login routes on the Web origin. Preserve the configured
  public Host on each route. Keep existing network controls on operational
  endpoints.
- **Use shared storage for replicas.** OAuth grants use the configured
  Firestore backend in multi-replica deployments. Configure Firestore TTL on
  `ExpiresAt` for the `mcp_oauth_grants` collection group to remove expired
  records automatically. Expiry is enforced even while expired documents are
  still present.
- **Audit verified tool calls.** The `MCP tool call` log includes the Slack user
  ID, tool name, workspace ID where applicable, and outcome. It excludes token
  values, email addresses, and other tool arguments.
- **Watch authentication dependencies.** A grant-store or Slack directory read failure returns HTTP 503 and is logged. Missing or
  invalid tokens return 401, and missing or ambiguous Slack matches return
  403. Each successful Slack sync publishes a complete directory. A failed
  refresh keeps the last published version available.

- **Credentials are kept out of logs.** OAuth consumes the bearer header before policy evaluation. The `input.env` allow-list is tagged for
  redaction and the `Authorization` header is redacted by the logger's masq
  configuration, so neither appears in logs even at debug level.
- **Stateless transport.** The Streamable HTTP transport runs stateless: each
  request carries its own authorization and no cross-request session state is
  held in process memory, so the endpoint is safe behind a horizontally-scaled
  deployment.
- **Use HTTPS** to protect credentials in transit.
