# The MCPServerRegistration Custom Resource Definition (CRD)

- [MCPServerRegistration](#mcpserverregistration)
- [MCPServerRegistrationSpec](#mcpserverregistrationspec)
- [TargetReference](#targetreference)
- [SecretReference](#secretreference)
- [OAuth2ClientCredentialsConfig](#oauth2clientcredentialsconfig)
- [ClientCredentialsSecretReference](#clientcredentialssecretreference)
- [CACertSecretReference](#cacertsecretreference)
- [TokenURLElicitationConfig](#tokenurlelicitationconfig)
- [MCPServerRegistrationStatus](#mcpserverregistrationstatus)

## MCPServerRegistration

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `spec` | [MCPServerRegistrationSpec](#mcpserverregistrationspec) | Yes | The specification for MCPServerRegistration custom resource |
| `status` | [MCPServerRegistrationStatus](#mcpserverregistrationstatus) | No | The status for the custom resource |

## MCPServerRegistrationSpec

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `targetRef` | [TargetReference](#targetreference) | Yes | An HTTPRoute that points to a backend MCP server. The controller labels and caches it by default and uses it to configure the broker to federate the backend's tools |
| `prefix` | String | No | Prefix added to all federated tools from referenced servers. Avoids naming conflicts when aggregating tools from multiple sources (e.g. `server1_search` and `server2_search`). Must match `^[a-z0-9][a-z0-9_]*$`. Immutable once set |
| `path` | String | No | URL path where the MCP server endpoint is exposed. Default: `/mcp` |
| `credentialRef` | [SecretReference](#secretreference) | No | Reference to a Secret containing static authentication credentials used exclusively by the broker for tool discovery and session management. Never injected into client `tools/call` requests. The Secret must have the label `mcp.kuadrant.io/secret=true`. Mutually exclusive with `oauth2ClientCredentials` |
| `oauth2ClientCredentials` | [OAuth2ClientCredentialsConfig](#oauth2clientcredentialsconfig) | No | OAuth 2.0 client credentials configuration used exclusively by the broker to obtain and renew access tokens for upstream tool discovery and session management. Never injected into client `tools/call` requests. Mutually exclusive with `credentialRef`. See [upstream OAuth authentication](../guides/upstream-oauth.md) |
| `state` | String | No | Desired operational state of the server. Enum: `Enabled` (default), `Disabled`. When set to `Disabled`, the broker stops connecting to the server and removes its tools from the gateway. The server can be re-enabled at any time by setting this field back to `Enabled` |
| `caCertSecretRef` | [CACertSecretReference](#cacertsecretreference) | No | Reference to a Secret containing a PEM-encoded CA certificate bundle. The broker uses this CA to verify TLS connections to the upstream MCP server and its OAuth token endpoint, if configured. The Secret must have the label `mcp.kuadrant.io/secret=true`. CA cert data must not exceed 64 KiB |
| `tokenURLElicitation` | [TokenURLElicitationConfig](#tokenurlelicitationconfig) | No | Enables per-user token collection via URL elicitation (-32042 flow). When set, the router collects tokens from elicitation-capable clients at tool-call time. See [URL Elicitation guide](../guides/url-elicitation.md) |
| `userSpecificList` | String (`Enabled` / `Disabled`) | No | When `Enabled`, the broker fetches tools from this server per-user using their session headers instead of caching the service account's tool list. When `Enabled`, the `prefix` field is required (enforced by CEL validation). Default: `Disabled` |
| `category` | []String | No | One or more categories for tool discovery filtering. Used by `discover_tools` to let agents filter servers by category. Default: `["uncategorised"]`. Max 3 items, max 128 chars each |
| `hint` | String | No | Short description of what this MCP server offers. Returned by `discover_tools` to help agents decide which tools to select. Max 256 chars |
| `tags` | []String | No | Arbitrary labels for this MCP server. Used to filter and discover tools via the `list_tags` and `filter_tools_by_tags` broker tools. Max 10 items, 1-128 chars each |

## TargetReference

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `group` | String | No | Group of the target resource. Default: `gateway.networking.k8s.io` |
| `kind` | String | No | Kind of the target resource. Default: `HTTPRoute` |
| `name` | String | Yes | Name of the target HTTPRoute |
| `namespace` | String | No | The controller always looks up the HTTPRoute in the MCPServerRegistration's namespace. Cross-namespace routes are unsupported |

When the controller adds the `mcp.kuadrant.io/httproute=true` cache label to a
target route, it also sets `mcp.kuadrant.io/httproute-label-added: "true"`.
After a registration is deleted or publishes a spec change, the controller
removes the label and marker from routes it marked that no active registration
targets. Routes with a cache label supplied by the user keep their label.

## SecretReference

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `name` | String | Yes | Name of the Secret resource |
| `key` | String | No | Key within the Secret that contains the credential value. Default: `token` |

## OAuth2ClientCredentialsConfig

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `tokenURL` | String | Yes | Authorization server token endpoint. Must start with `https://`. Token requests have a 10-second timeout and do not follow redirects |
| `secretRef` | [ClientCredentialsSecretReference](#clientcredentialssecretreference) | Yes | Reference to a Secret containing the client ID and client secret |
| `scopes` | []String | No | Scopes requested with the access token. Maximum 10 entries; each entry must be nonempty. The scope parameter is omitted from the token request when this list is absent or empty |

The broker caches tokens and obtains a new token as needed near expiry. An upstream HTTP 401 response invalidates the cached token. Updates to Secret data trigger reconciliation while the Secret retains the required label. Removing the label alone does not revoke credentials already copied into broker configuration. Revoke the OAuth client at the authorization server; to remove broker configuration, remove `oauth2ClientCredentials` from the registration while the Secret is still labeled, or delete the registration.

Token requests use the upstream TLS trust pool: system roots, the gateway CA bundle, and the per-server CA bundle. These credentials do not authenticate MCP clients or replace client credentials on tool calls.

## ClientCredentialsSecretReference

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `name` | String | Yes | Nonempty name of a Secret in the same namespace as the MCPServerRegistration. The Secret must have the label `mcp.kuadrant.io/secret=true` and contain nonempty `clientID` and `clientSecret` values. These key names are fixed; no key or namespace override is supported |


## CACertSecretReference

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `name` | String | Yes | Name of the Secret resource containing the CA certificate |
| `key` | String | No | Key within the Secret that contains the PEM-encoded CA certificate. Default: `ca.crt` |

## TokenURLElicitationConfig

| **Field** | **Type** | **Required** | **Description** |
|-----------|----------|:------------:|-----------------|
| `url` | String | No | Overrides the default broker token page URL. When set, users are directed to this external URL instead of the built-in page. The gateway appends `?elicitation_id=<id>` to the URL |

`tokenURLElicitation` and broker credentials serve different purposes: `credentialRef` or `oauth2ClientCredentials` provides the broker with credentials for tool discovery, whereas `tokenURLElicitation` collects per-user tokens at tool-call time.

**Examples:**

```yaml
# Minimal: uses the built-in broker token page
spec:
  credentialRef:
    name: my-server-cred
  tokenURLElicitation: {}
```

```yaml
# External URL: directs users to a custom credential page
spec:
  credentialRef:
    name: my-server-cred
  tokenURLElicitation:
    url: "https://vault.example.com/ui/tokens"
```

### Custom CA Certificate

To connect to an upstream MCP server that uses a private CA (e.g. OpenShift service-serving CA, cert-manager, self-signed):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-server-ca
  labels:
    mcp.kuadrant.io/secret: "true"
type: Opaque
data:
  ca.crt: <base64-encoded-PEM-CA-bundle>
---
apiVersion: mcp.kuadrant.io/v1
kind: MCPServerRegistration
metadata:
  name: my-server
spec:
  targetRef:
    name: my-server-route
  caCertSecretRef:
    name: my-server-ca
```

## Annotations

| **Annotation** | **Description** |
|----------------|-----------------|
| `mcp.kuadrant.io/guardrails-config-ids` | Comma-separated list of NeMo Guardrails config IDs applied to this server in addition to the global `configIDs` set in the gateway guardrails Secret. Requires `mcp.kuadrant.io/guardrails-ref` on the MCPGatewayExtension — without it, the server is set to `NotReady` with reason `GatewayGuardrailsNotConfigured`. Per-server IDs are additive and cannot remove global policies. An empty value, or one with only commas and whitespace, also sets the server to `NotReady` with reason `GatewayGuardrailsNotConfigured`; remove the annotation instead of emptying it |
| `mcp.kuadrant.io/legacy-tools-max-age` | For a server listed over `2026-07-28` that also serves `2025-11-25`, how long the tools listed over a 2025 session are served to 2025 clients before they are listed again on the next poll of the server, as a Go duration such as `10m`. Overrides the broker's `--legacy-tools-max-age` (default `5m`) for this server. A server whose tools TTL is longer is polled about this often instead, and never more often than once a minute. The listing is also refreshed earlier when the server's tools change or it reconnects. An invalid or non-positive value is ignored and the broker default applies. Changing this annotation reconnects the server, so its tools are briefly removed and re-added |
| `mcp.kuadrant.io/disable-httproute-cache` | Set to `"true"` to leave the target route's labels as they are and recheck it every 30 seconds. The controller reads an unlabeled target from the Kubernetes API. If the route already has `mcp.kuadrant.io/httproute=true`, it stays cached until that label is removed |

## MCPServerRegistrationStatus

| **Field** | **Type** | **Description** |
|-----------|----------|-----------------|
| `conditions` | [][Kubernetes meta/v1.Condition](https://pkg.go.dev/k8s.io/apimachinery/pkg/apis/meta/v1#Condition) | List of conditions that define the status of the resource |
| `usedProtocolVersions` | []String | MCP protocol versions clients have used with this server through any gateway, for example `2025-11-25` or `2026-07-28`. A client that declares no version is recorded as `2025-03-26`. Versions are only added, every `PROTOCOL_USAGE_INTERVAL` (default `1h`) |
| `discoveredProtocolVersions` | []String | MCP protocol versions the server supports, as last discovered by a broker serving it. Replaced when the server's supported versions change; kept while no broker is connected to the server |

The controller reads `usedProtocolVersions` and `discoveredProtocolVersions` from each broker pod on port `9090` (the metrics port). If a NetworkPolicy in a gateway namespace blocks ingress to that port from the controller's namespace, the field is not updated. Recreating a registration with the same name and namespace can show versions used with the previous one until the brokers restart.
