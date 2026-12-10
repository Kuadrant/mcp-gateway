## Test Cases

> **Note:** Test cases reference default namespace names (`mcp-system`, `gateway-system`, `mcp-test`). These are configurable via environment variables (`MCP_GATEWAY_NAMESPACE`, `GATEWAY_NAMESPACE`, `TEST_SERVER_NAMESPACE`). See `README.md` for configuration details.


### [Happy] Test registering multiple MCP servers with the gateway

- When a developer creates multiple MCPServerRegistration resources with their corresponding HTTPRoutes, the gateway should register all servers and make their tools available. Each server's tools should be prefixed with the server's prefix to avoid naming conflicts. A tools/list request should return tools from all registered servers.


### Test HTTPRoute cache opt-out

- Register two MCP servers, one with `mcp.kuadrant.io/disable-httproute-cache: "true"` on its MCPServerRegistration. Both registrations become Ready and `tools/list` includes tools for each prefix. The default route has the `mcp.kuadrant.io/httproute=true` label. The opted-out route has no `mcp.kuadrant.io/httproute` label.


### [Happy] Test unregistering MCP servers from the gateway

- When an MCPServerRegistration resource is deleted from the cluster, the gateway should remove the server and its tools should no longer be available. A subsequent tools/list request should not include any tools with that server's prefix.


### [Happy] Test invoking tools through the gateway

- When a client calls a tool through the gateway using the prefixed tool name, the gateway should forward the request to the appropriate backend MCP server and return the result. The tool should execute successfully and return the expected response.


### [Happy] Test MCP server registration with credentials

- When an MCPServerRegistration resource references a credential secret, the gateway should use those credentials to authenticate with the backend MCP server. If the credentials are invalid, the server should not be registered and its tools should not be available. When the credentials are updated to valid values, the server should become registered and its tools should appear in the tools/list.


### [Happy] Test backend MCP session reuse

- When a client makes multiple tool calls to the same backend MCP server, the gateway should reuse the same backend session for efficiency. The backend session ID should remain consistent across multiple calls from the same client. When a client disconnects and reconnects, a new backend session should be created.


### [Happy] Concurrent tool calls on a fresh session create only one backend session

- When multiple concurrent tool calls arrive for the same gateway session before any backend session has been established, the gateway should initialize exactly one backend session and all concurrent calls should complete successfully using that same backend session ID. No backend connections should be leaked regardless of how many concurrent callers race to trigger initialization.


### [Happy] Test MCPVirtualServer behaves as expected when defined

- When a developer defines an MCPVirtualServer resource and specifies the value of the `X-Mcp-Virtualserver` header as the name in the format `namespace/name`, where the namespace and name come from the created MCPVirtualServer resource, they should only get the tools specified in the MCPVirtualServer resource when they do a tools/list request to the MCP Gateway host.


### [Happy] Test tools are filtered down based on x-mcp-authorized header

- When the value of the `x-mcp-authorized` header is set as a JWT signed by a trusted key to a set of tools, the MCP Gateway should respond with only tools in that list.


### [Happy] Test notifications are received when a notifications/tools/list_changed notification is sent

- When an MCPServerRegistration is registered with the MCP Gateway, a `list_changed` notification should be sent to any clients connected to the MCP Gateway. One spec registers a server exposing both tools and prompts (server1) and covers the registration-driven notification for both lists. This notification should work for a single connected client as well as multiple connected clients. They should all receive the same notification at least once. The clients should receive these notifications within one minute of the MCPServerRegistration having reached a ready state.

- When a registered backend MCP Server, emits a `notifications/tools/list_changed` a notification should be received by the connected clients. When the clients receive this notification they should get a changed tools/list. 

### [Happy] Test progress notifications from concurrent slow tools are streamed, not buffered

- Register server1 and server2 with unique prefixes; both expose a `slow` tool that sends a `notifications/progress` about once a second. One client calls both slow tools concurrently, each with its own progress token. Each call should succeed and the client should receive at least two progress notifications per token. The first two notifications for each token should arrive at least one second before either call completes, proving the gateway forwards notifications from both backends as they are sent rather than buffering or bunching them with the tool result.

### [Happy] Test no two mcp-session-ids are the same

- When a client initializes with the gateway, the session id it receives should be unique. So if two clients connect at basically the same time, each of those clients should get a unique session id.

- If a client is closed and disconnects, if it connects to the gateway and initializes it should receive a new mcp-session-id

### [Happy] Test Hostname backendRef registers MCPServerRegistration

- When an HTTPRoute uses a Hostname backendRef (`kind: Hostname, group: networking.istio.io`) with a URLRewrite filter, and an MCPServerRegistration references that HTTPRoute, the controller should correctly handle the external endpoint configuration and the MCPServerRegistration should become ready. Tool discovery is not tested as it requires actual HTTPS connectivity to external services.

### [Full] Redis session cache persists backend sessions across pod restarts

- When the MCP Gateway is configured with a Redis session cache, backend MCP sessions should survive pod restarts. Redis is already deployed in the system namespace (default: mcp-system, configurable via `MCP_GATEWAY_NAMESPACE` env var) as part of CI setup. With a single gateway replica, create a secret in the system namespace with a `CACHE_CONNECTION_STRING` key containing the Redis connection string and label `mcp.kuadrant.io/secret: "true"`. Register an MCPServerRegistration and wait for tools to be available. Then enable Redis by patching the MCPGatewayExtension to set `sessionStore.secretName` referencing the Redis secret and waiting for the deployment rollout to complete. Using a raw HTTP client (not the MCP client library), send an `initialize` request to obtain a session ID, then send `notifications/initialized`, then call the `headers` tool to establish a backend session and capture the backend `Mcp-Session-Id` from the response content. Then trigger a rollout restart of the mcp-gateway deployment and wait for the new rollout to complete. After the new pod is running, call the `headers` tool again using the same raw HTTP session ID and verify the same backend `Mcp-Session-Id` is returned, proving the session was retrieved from Redis. Cleanup should remove the `sessionStore` from the MCPGatewayExtension spec and delete the Redis secret. Do not deploy or delete Redis in the test itself.

### [Full] Redis session cache shares backend sessions across gateway replicas

- When the MCP Gateway is configured with a Redis session cache and scaled to two replicas, a 2025-11-25 gateway session should use a single backend session regardless of which replica handles each request. Enable the session store on the shared MCPGatewayExtension, register a server and scale the mcp-gateway deployment to 2. Using a raw HTTP client, initialize one session and call the `headers` tool 20 times. Every call must succeed and report the same backend `Mcp-Session-Id`. Without a shared store each replica would initialize its own backend session. Cleanup scales the deployment back to 1 and removes the session store. Do not deploy or delete Redis in the test itself.

### [Full] Backend restart invalidates the cached backend session and the next tool call re-initializes

- When a backend MCP server restarts it loses its sessions and answers the cached backend session with a 404. The router should pass the 404 to the client and remove that server's entry from the session cache, so the next `tools/call` on the same gateway session initializes a new backend session. Register a server backed by `mcp-test-server2`, establish a backend session with the `headers` tool, then restart the `mcp-test-server2` deployment. The first call afterwards must return 404. A following call must succeed with a different backend `Mcp-Session-Id`, and later calls must reuse that new session. Runs on the default in-memory session cache.

### [Full] Redis outage fails tool calls and recovers without a gateway restart

- When the Redis session store becomes unreachable while the gateway is running, `tools/call` should fail with HTTP 500 because the session lookup fails, while `initialize` keeps working because the broker does not need the store. When Redis is restored the gateway should reconnect on its own: a `tools/call` on the same gateway session should succeed again and the mcp-gateway pods should not have restarted. Enable the session store, establish a backend session, scale the Redis deployment in the system namespace to 0, assert the 500 and a working `initialize`, then scale Redis back to 1 and assert recovery. Redis is restored in cleanup even if the test fails.

### [Full] Tools and prompts re-populate after gateway restart

- When the mcp-gateway deployment is restarted, all previously registered MCPServerRegistration tools and prompts should re-populate and become available to clients. After registering a server and verifying tools and prompts are present, trigger a rollout restart of the gateway deployment. Once the new pod is ready, reconnect an MCP client and verify that tools and prompts with the server's prefix are listed again and that tool invocation works correctly.

### [Full] Gracefully handle an MCP Server becoming unavailable

- When a backend MCP Server becomes unavailable, the gateway should no longer show its tools in the tools/list response and a notification should be sent to the client within one minute. When the MCP Server becomes available again, the tools/list should be updated to include the tools again. While unavailable any tools/call should result in a 503 response

### [Full] MCP Server status

- When a backend MCPServerRegistration is added but the backend MCP is invalid because it doesn't meet the protocol version the status of the MCPServerRegistration resource should report the reason for the MCPServer being invalid

- When a backend MCPServerRegistration is added but the backend MCP is invalid because the broker cannot connect to the the backend MCP server, the MCPServerRegistration resource should report the reason for the MCPServer being invalid

### [Full] Multiple MCP Servers without prefix

- When two servers with no prefix are used, the gateway sees and forwards both tools correctly.

### [Happy] Prefix conflict resolved by adding a prefix

- When two servers with no prefix conflict and one is then modified to have a specified prefix via the MCPServer resource, both tools should become available via the gateway and capable of being invoked

### [multi-gateway] Multiple Isolated MCP Gateways deployed to the same cluster

- As a platform admin having deployed multiple instances of the MCP Gateway using the MCPGatewayExtension resource, I should see that they become ready once I have created a valid referencegrant. Once the MCPGatewayExtension is valid, there should be a unique deployment of the mcp gateway in the same namespace as the MCPGatewayExtension resources

- As a client, when multiple isolated gateways are ready and available at different hostnames, I should be able to see a unique list of tools for each gateway based on the MCPServerRegistrations created by each team using the MCPGatewayExtension. Example I should see tools prefixed with team_a on one gateway and team_b on the second gateway

### [Happy] MCPGatewayExtension with sectionName targets specific listener

- When an MCPGatewayExtension is created with a valid `targetRef.sectionName` that matches a listener name on the Gateway, the extension should become Ready. The controller should read the listener port and hostname from the Gateway configuration. The EnvoyFilter should be created targeting the correct listener port, and the broker-router deployment should have the `--mcp-gateway-public-host` flag set based on the listener hostname. The Gateway's listener status should be updated with an MCPGatewayExtension condition. The condition should have type "MCPGatewayExtension", status "True", reason "Programmed", and a message indicating which extension and EnvoyFilter are using the listener.

- When an MCPGatewayExtension is deleted, the MCPGatewayExtension condition should be removed from the Gateway's listener status. The Gateway should no longer show the MCPGatewayExtension condition for that listener.

### [Full] MCPGatewayExtension with invalid sectionName is rejected

- When an MCPGatewayExtension is created with a `targetRef.sectionName` that does not match any listener on the Gateway, the extension should be marked as Invalid with a status message containing "listener not found". No EnvoyFilter or broker-router deployment should be created.

### [Happy] Wildcard listener hostname converted to mcp subdomain

- When a Gateway listener has a wildcard hostname like `*.example.com`, and an MCPGatewayExtension targets that listener without a public host annotation override, the broker-router deployment should have `--mcp-gateway-public-host=mcp.example.com`. The wildcard prefix should be replaced with "mcp".

### [Happy] MCPGatewayExtension rejected when listener allowedRoutes does not permit namespace

- When an MCPGatewayExtension targets a listener that has `allowedRoutes.namespaces.from: Same` and the MCPGatewayExtension is in a different namespace than the Gateway, the extension should be marked as Invalid with a status message indicating the namespace is not allowed.

### [Full] Second MCPGatewayExtension in same namespace is rejected

- When a namespace already has one MCPGatewayExtension that is Ready, and a second MCPGatewayExtension is created in the same namespace, the second extension should be marked as Invalid with a status message indicating a conflict. Only one MCPGatewayExtension is allowed per namespace, and the oldest by creation timestamp wins.

### [Full] MCPGatewayExtension targeting non-existent Gateway is rejected

- When an MCPGatewayExtension is created with a `targetRef` pointing to a Gateway that does not exist, the extension should be marked as Invalid with a status message indicating the invalid configuration.

### [multi-gateway] Shared Gateway with team isolation via sectionName

- Given a Gateway with two listeners configured for different teams:
  - Listener "team-a-external" on port 8080 with `allowedRoutes.namespaces.from: Selector` matching namespace "team-a"
  - Listener "team-b-external" on port 8081 with `allowedRoutes.namespaces.from: Selector` matching namespace "team-b"

- When team-a creates an MCPGatewayExtension in namespace "team-a" with `targetRef.sectionName: team-a-external`, and team-b creates an MCPGatewayExtension in namespace "team-b" with `targetRef.sectionName: team-b-external`:
  - Both MCPGatewayExtensions should become Ready
  - Each team should have their own broker-router deployment in their namespace
  - The Gateway should show MCPGatewayExtension conditions on both listeners

- When team-a registers MCPServerRegistrations with prefix "team_a_" and team-b registers MCPServerRegistrations with prefix "team_b_":
  - Clients connecting to the team-a gateway endpoint should only see tools with "team_a_" prefix
  - Clients connecting to the team-b gateway endpoint should only see tools with "team_b_" prefix
  - Tool invocations should route to the correct backend for each team

- When team-b attempts to create an MCPGatewayExtension targeting "team-a-external":
  - The extension should be marked Invalid because the listener's allowedRoutes does not permit routes from namespace "team-b"

### [Happy] MCPGatewayExtension creates HTTPRoute for gateway access

- When an MCPGatewayExtension is created targeting a Gateway listener with a hostname, the controller should automatically create an HTTPRoute named "mcp-gateway-route" in the same namespace as the MCPGatewayExtension. The HTTPRoute should have a parentRef pointing to the target Gateway with the correct sectionName, a hostname matching the listener hostname (or "mcp.<domain>" for wildcard listeners), PathPrefix matches for /mcp and /.well-known/oauth-protected-resource, and a backendRef to the mcp-gateway service on port 8080. The HTTPRoute should have an owner reference to the MCPGatewayExtension so it is cleaned up automatically on deletion. MCP clients should be able to reach the gateway at the derived hostname without any manual HTTPRoute creation.

### [Happy] MCPGatewayExtension with httpRouteManagement Disabled skips HTTPRoute creation

- When an MCPGatewayExtension has `spec.httpRouteManagement: Disabled`, the controller should NOT create an HTTPRoute. This allows users to manage their own HTTPRoute with custom configuration (e.g. CORS response headers or custom filters). The MCPGatewayExtension should still become Ready and all other resources (Deployment, Service, EnvoyFilter) should be created normally.

### [Happy] Controller creates and owns the mcp-gateway NetworkPolicy

- When an MCPGatewayExtension is reconciled, the controller should create a `networking.k8s.io/v1` NetworkPolicy named `mcp-gateway` in the extension's namespace, owned by the MCPGatewayExtension. The policy's ingress rules should allow ports `8080` and `50051` only from the target Gateway's namespace (matched via the `kubernetes.io/metadata.name` namespace label), and allow port `9090` from any source. Egress should allow all traffic to any destination on any port.

### [multi-gateway] Each MCPGatewayExtension gets its own HTTPRoute

- When multiple MCPGatewayExtensions target different listeners on a shared Gateway, each should get its own HTTPRoute with the correct hostname derived from its listener. For example, team-a's HTTPRoute should have hostname "team-a.127-0-0-1.sslip.io" and team-b's should have "team-b.127-0-0-1.sslip.io". Each HTTPRoute's parentRef should reference the correct sectionName. Clients should be able to reach each team's gateway independently via the correct hostname.

### [multi-gateway] MCPGatewayExtension rejected when targeting a listener port already in use

- When a Gateway has two listeners on the same port (e.g. both on port 8080) and an MCPGatewayExtension already targets one of those listeners:
  - A second MCPGatewayExtension targeting the other listener on the same port should be marked Invalid with a status message indicating a port conflict
  - The message should identify the conflicting extension and listener
  - Only one ext_proc can handle a given port, so the oldest MCPGatewayExtension (by creation timestamp) wins
  - If the winning extension is deleted, the previously rejected extension should reconcile and become Ready

### [Happy] Tool schema validation filters invalid tools

- When a backend MCP server presents tools with invalid JSON schemas (e.g. `inputSchema.properties` with `"type": "int"` instead of `"integer"`), the gateway should filter out the invalid tools and not serve them to clients. The default `FilterOut` policy means the server is still registered and any valid tools are served, but invalid tools are excluded from `tools/list` responses. The `/status` endpoint should report the invalid tool count and details for the affected server. The custom-response-server is used for this test as it has a tool with `"type": "int"` in its input schema.

### [Happy] Prompt listing, invocation, and unregistration

- When an MCPServerRegistration is registered with a backend MCP server that has prompts (e.g., server1 with a "greet" prompt), the gateway should discover and serve those prompts with the server's prefix applied. A prompts/list request should return the prompt with the prefixed name. A prompts/get request using the prefixed prompt name should return the prompt's messages. When the MCPServerRegistration is deleted, the prompt should no longer appear in prompts/list.

### [Happy] Multi-server prompt aggregation

- When multiple MCPServerRegistration resources are created pointing to servers with prompts and different prefixes, a prompts/list request should return prompts from all registered servers, each prefixed with the corresponding server's prefix. For example, two registrations of server1 with prefixes "s1a_" and "s1b_" should produce "s1a_greet" and "s1b_greet" in the prompts list.

### [Happy] MCPVirtualServer filters prompts

- When an MCPVirtualServer resource specifies a subset of prompt names in its `prompts` field, a client using the `X-Mcp-Virtualserver` header should only see the specified prompts in a prompts/list response. A client without the header should still see all prompts.

### [Happy] VirtualServer with no prompts field exposes all prompts

- When an MCPVirtualServer resource omits the `prompts` field, all federated prompts should be returned in a prompts/list response. Tools should still be filtered by the `tools` field. This matches the behavior where omitting a field means "no filtering" rather than "deny all".

### [Happy] Test prompts are filtered down based on x-mcp-authorized header

- When the value of the `x-mcp-authorized` header is set as a JWT signed by a trusted key with a `prompts` capabilities payload, the MCP Gateway should respond to prompts/list with only the prompts in that list. Prompts from servers not named in the JWT should be excluded, and a client without the header should still see all prompts.

### [Happy] prompts/get for nonexistent prompt returns error

- When a client sends a prompts/get request with a prompt name that does not match any registered server, the gateway should return a JSON-RPC error with code -32602 (Invalid params).

### [Happy] Tool and prompt conflicts with same prefix

- When two MCPServerRegistrations with the same prefix point to a backend that has both tools and prompts (e.g. server1, where both registrations produce "conflict_time" and "conflict_greet"), at least one MCPServerRegistration should report a conflict in its status. One two-server cycle covers both the tool and the prompt name overlap behaviour.

### [Auth] JWT-filtered prompts/list with Keycloak

- When a client authenticates via Keycloak and sends a prompts/list request, only prompts the user has `prompt:*` roles for should be returned. The `mcp` user in the `accounting` group should see `test1_greet` but not prompts from servers where they have no prompt roles.

### [Auth] prompts/get with auth as first request (hairpin test)

- When a client sends a prompts/get request as the first request to a server (no prior tools/call), the hairpin initialize should pass through the AuthPolicy correctly and return prompt messages.

### [Auth] Combined JWT + VirtualServer prompt filtering

- When a client sends a prompts/list request with both a valid auth token and an `X-Mcp-Virtualserver` header, the result should be the intersection of both filters. The everything-server is registered with prefix `everything_` and its prompts are federated. If the JWT allows `test1_greet` but the VirtualServer only allows `everything_simple_prompt` (which the user has no JWT role for), the result should be empty.

### [Auth] federates tools from an upstream the broker authenticates to with a minted token

- When an MCPServerRegistration has `oauth2ClientCredentials` pointing at the tls-server fixture's `/token` endpoint and a Secret holding a valid `clientID`/`clientSecret`, the broker should mint an access token and use it for tool discovery against the fixture's protected `:9090` listener, which 401s without one. The registration should become Ready and the federated `oauth_cc_whoami` description should name `e2e-client` — the client the presented token was issued to. The tool is never called: a client's tools/call carries no broker token.
- **Runs on PR CI** — cert-manager and the TLS test server are deployed by `make ci-setup`.

### [Auth] exposes no credential material on /status or in the logs

- When a server is registered with `oauth2ClientCredentials` and the broker reports it ready on `/status`, neither the `/status` body nor the broker logs should contain the client secret or an access token.
- **Runs on PR CI** — same dependencies as the happy path test above.

### [Auth] federates no tools when the client secret is wrong

- When the Secret referenced by `oauth2ClientCredentials` holds the wrong `clientSecret`, the controller still resolves it successfully, so the MCPServerRegistration stays Ready — the failure is broker-side. The broker's `/status` should report the server as not ready with a message naming the token failure, and no tools with the server's prefix should appear.
- **Runs on PR CI** — same dependencies as the happy path test above.

### [Auth] federates tools after the client secret is rotated to the correct value

- When the Secret holding a wrong `clientSecret` is patched with the correct value, the controller rewrites the config and the broker mints a token on the next reload. Tools with the server's prefix should appear without restarting the broker.
- **Runs on PR CI** — same dependencies as the happy path test above.

### [Happy] Elicitation accept flow

- When a client connects to the gateway with an elicitation handler that accepts requests and provides user information, and calls a tool that triggers an elicitation request, the gateway should broker the elicitation between the upstream server and the client. The tool response should indicate that the user provided the requested information.

### [Happy] Elicitation decline flow

- When a client connects to the gateway with an elicitation handler that declines requests, and calls a tool that triggers an elicitation request, the gateway should broker the elicitation between the upstream server and the client. The tool response should indicate that the user declined.

### [Full] Elicitation without handler errors

- When a client connects to the gateway without an elicitation handler and calls a tool that triggers an elicitation request, the call should result in an error. The error may be a transport error or an error indicated in the tool result.

### [Happy,URLElicitation] URL elicitation triggers on missing token; server without tokenURLElicitation is unaffected

- When an elicitation-capable client calls a tool on an MCPServerRegistration that has `tokenURLElicitation` configured but the client has no cached token, the gateway should return a -32042 URLElicitationRequired error containing a URL pointing to the token page. The response should be an SSE JSON-RPC error with code -32042 and a `data.url` field. The same spec registers a second server without `tokenURLElicitation` or a credentialRef and verifies a tool call to it from the same session proceeds without any token resolution or -32042 error.

### [Happy,URLElicitation] Full round-trip: token page submit then retry succeeds

- When an elicitation-capable client receives a -32042 error, it should be able to GET the token page URL, POST the token via the form with the elicitation_id, then retry the tool call. On retry the cached token should be injected by the router as an Authorization header and the upstream server should receive it and return a successful tool response.

### [Full][URLElicitation] Cached token reused across multiple tool calls

- After a token has been submitted via the token page, subsequent tool calls to the same server from the same session should reuse the cached token without triggering a new -32042 error. The upstream server should receive the token on each call.

### [URLElicitation] Non-elicitation-capable client gets standard error on missing token

- When a client that did NOT declare `capabilities.elicitation` in its initialize request calls a tool on a server with `tokenURLElicitation` configured and no cached token, the gateway should return a tool result with `isError: true` and a message about elicitation (not a -32042 JSON-RPC error). The client should not receive a URL for token submission.

### [Happy,URLElicitation] 401 from upstream invalidates cached token and re-triggers elicitation

- When a client has a valid cached token and an established backend session, and the upstream server rejects a subsequent tool call with 401 (simulated via `X-Force-Auth-Reject` header on the api-key-server), the gateway should delete the cached token and pass the 401 through. The next tool call should trigger a fresh -32042 elicitation error. The client can then re-submit the correct token and retry successfully.

### [Happy] discover_tools returns correct metadata for registered servers

- When an MCPServerRegistration is created with `category` and `hint` fields, calling `discover_tools` should return a server entry containing the correct categories, hint, and prefixed tool names.

### [Happy] discover_tools category filtering: case-insensitive match, multi-category match, no match

- One spec registers a multi-category server (e.g. `["Dining", "reservations"]`) and a single-category messaging server once, then exercises three filters: a lowercase `dining` filter should return the multi-category server (case-insensitive match) and exclude the messaging server; a `reservations` filter should also return the multi-category server (matched by either category value); a category value no registered server has should match neither server.

### [Full] discover_tools respects auth filtering

- When a client sends requests with an `X-Mcp-Authorized` JWT that restricts visible tools, `discover_tools` should only return tools that the JWT authorises. Servers with no authorised tools should be excluded entirely.

### [Happy] discover_tools respects MCPVirtualServer scoping

- When a client sends requests with an `X-Mcp-Virtualserver` header, `discover_tools` should only return tools that the MCPVirtualServer allows. Servers with no allowed tools should be excluded.

### [Happy] select_tools scopes, re-scopes, and resets within one session

- One spec drives a single session through the full scope lifecycle: calling `select_tools` with a list of tool names should make subsequent `tools/list` requests return only those tools (plus the discover_tools and select_tools meta-tools); calling `select_tools` again should completely replace the first selection; calling it with an empty tools array should reset the session scope so `tools/list` returns the full tool set again.

### [Happy] select_tools returns error for invalid tool name

- When `select_tools` is called with a tool name that does not exist or is not visible, the response should contain a "not available" error.

### [Happy] select_tools all-or-nothing with partial valid list

- When `select_tools` is called with a list containing both valid and invalid tool names, the entire selection should fail. No partial scope should be applied.

### [Happy] notifications/tools/list_changed delivered after select_tools

- When a client with SSE notification support calls `select_tools`, a `notifications/tools/list_changed` notification should be delivered to that client over the SSE channel.

### [Full] discovery-tools-enabled=false hides meta-tools

- When the broker is started with `--discovery-tools-enabled=false`, `tools/list` should not include `discover_tools` or `select_tools`. Calling these tools should return an error.

### [Full] discovery-tool-threshold=0 means never hide

- When the threshold is 0 (default), all real tools should be visible alongside the meta-tools regardless of how many tools are registered.

### [Full] threshold above: only meta-tools shown

- When the `--discovery-tool-threshold` is set to a value lower than the number of registered tools, `tools/list` should return only the meta-tools. After using `select_tools` to scope down, the selected tools should become visible.

### [Happy] session scope does not leak across sessions

- When one session calls `select_tools` to scope down its tools, another session should still see the full tool set. Session scoping is per-session, not global.

### [Happy] concurrent select_tools calls do not corrupt scope state

- When two concurrent `select_tools` calls are made on the same session, the result should be a consistent single scope (one of the two wins), not a corrupted mixed state.

### [Full] controller re-reconciles when category/hint updated

- When the `category` or `hint` fields on a live MCPServerRegistration are updated, the controller should re-reconcile and the broker should reflect the new metadata in subsequent `discover_tools` calls. The old category should no longer match.

### [HTTPS] Default gateway uses private CA TLS (implicit — all tests)

- By default, e2e tests execute against a gateway with a TLS certificate generated by a private CA. The suite setup sets `caCertBundleRef` on the MCPGatewayExtension to that CA (written to config as `gatewayCACertPEM`). The 2025-11-25 hairpin client uses the same bundle. Any 2025 `tools/call` exercises the HTTPS hairpin init path as a side effect. 2026-07-28 calls do not hairpin.

### [HTTPS] [Happy] Test broker connects to TLS upstream with custom CA certificate

- When an MCPServerRegistration has a `caCertSecretRef` pointing to a valid CA certificate Secret and the upstream MCP server terminates TLS with a certificate signed by that CA, the broker should successfully connect via HTTPS, discover tools, and make them available through the gateway. The test deploys an nginx TLS proxy in front of mcp-test-server2 using a cert-manager private CA, creates a labeled Secret containing the CA certificate, and verifies that tools are listed and can be invoked through the gateway.
- **Runs on PR CI** — cert-manager and TLS test server are deployed by `make ci-setup`.

### [HTTPS] [Negative] Test broker rejects TLS upstream with wrong CA certificate

- When an MCPServerRegistration has a `caCertSecretRef` pointing to a CA certificate that did NOT sign the upstream server's certificate, the broker should fail the TLS handshake and the MCPServerRegistration should be in a not-ready state. No tools with the server's prefix should appear in the tools list.
- **Runs on PR CI** — same dependencies as the happy path test above.

### [HTTPS] [Happy] broker connects to TLS upstream and tools/call works via hairpin SNI

- When a plain HTTP backend is registered on an HTTPS listener with a server-specific hostname, `tools/list` should discover tools and `tools/call` should succeed. The hairpin initialize request must use the server's hostname as TLS SNI so the gateway selects the correct filter chain and route table for that server.
- **Runs on PR CI.**

### [HTTPS] [HTTPS_EXTERNAL] External GitHub MCP server discovers tools over public TLS

- Registers the GitHub MCP server (`api.githubcopilot.com`) as an external hostname backend with a PAT credential. Verifies the broker connects over HTTPS, discovers at least one tool, and the config contains an `https://` URL.
- **Skips unless** `GITHUB_MCP_PAT` env var is set. Not run on PR CI to avoid depending on an external service we don't own.

### [HTTPS] [HTTPS_EXTERNAL] In-cluster MCP server accessible over public TLS via real certs

- Registers an internal MCP server and verifies tools/list works end-to-end when the gateway is fronted by a real publicly-trusted TLS certificate. Connects via the HTTPS gateway URL and confirms tools with the expected prefix are discoverable.
- **Cannot run on Kind.** Requires a cluster with a TLS-terminating load balancer and a publicly trusted wildcard certificate (e.g. OpenShift with Let's Encrypt). Previously manually verified on OpenShift 4.20 (see #450).
- **Skips unless** `E2E_HTTPS_REAL_CERTS=true` and `E2E_SCHEME=https`.

### [HTTPS] [Happy] tools/call to internal TLS backend fails without DestinationRule, succeeds with it

- When an MCPServerRegistration with `caCertSecretRef` targets an internal TLS backend, `tools/list` should succeed because the broker connects directly. However, `tools/call` should fail because the gateway forwards plain HTTP to the TLS backend after terminating the client's TLS. After creating a DestinationRule with TLS origination for the same service, `tools/call` should succeed because the gateway re-encrypts traffic to the backend.
- **Runs on PR CI.**

### [HTTPS] [Happy,CACertBundle] Gateway CA bundle enables TLS connection to upstream server

- When an MCPGatewayExtension is configured with `caCertBundleRef` pointing to a Secret containing the CA that signed an upstream TLS server's certificate, and an MCPServerRegistration for that server does NOT have `caCertSecretRef`, the broker should use the gateway-level CA bundle to verify the TLS connection. The upstream server's tools should be discovered and callable through the gateway.
- **Runs on PR CI** — cert-manager and TLS test server are deployed by `make ci-setup`.

### [HTTPS] [Full,CACertBundle] Multiple servers sharing the same gateway CA bundle

- When an MCPGatewayExtension has `caCertBundleRef` set and two MCPServerRegistrations target upstream TLS servers whose certificates are signed by the same CA (referenced by the bundle), both servers should have their tools discovered and callable without either registration needing `caCertSecretRef`. This verifies the shared trust pool works across multiple servers.
- **Nightly / on-demand only** (`[Full]` tag).

### [HTTPS] [Full,CACertBundle] Per-server CA appends to gateway bundle

- When an MCPGatewayExtension has `caCertBundleRef` set with CA-A, and an MCPServerRegistration has `caCertSecretRef` set with CA-B (a different CA), the broker should trust both CA-A and CA-B for that server. A server whose certificate is signed by CA-B should connect successfully. This verifies additive behavior.
- **Nightly / on-demand only** (`[Full]` tag).

### [HTTPS] [Full,CACertBundle] Wrong CA fails, rotation to correct CA recovers

- When an MCPGatewayExtension has `caCertBundleRef` set with a wrong CA, tools should not appear for a TLS server whose certificate is signed by a different CA. After rotating the CA bundle secret to the correct CA, the controller re-validates, rewrites the config, and the broker rebuilds its trust pool. Tools should appear after propagation.
- **Nightly / on-demand only** (`[Full]` tag).

### [HTTPS] [Full,CACertBundle] Invalid CA bundle secret — MCPGatewayExtension reports error

- When `caCertBundleRef` references a Secret that does not exist, the MCPGatewayExtension should report a status condition with an error message mentioning the missing Secret. Similarly, a Secret without the required label `mcp.kuadrant.io/secret=true` should result in a validation error in the status.
- **Nightly / on-demand only** (`[Full]` tag).

### [HTTPS] [Full,CACertBundle] Gateway CA bundle with existing per-server CA on same server

- When an MCPGatewayExtension has `caCertBundleRef` set with a CA that covers an upstream TLS server, and the same server's MCPServerRegistration also has `caCertSecretRef` pointing to the same CA, the broker should connect successfully. Both the gateway bundle and per-server CA contribute to the trust pool additively. This verifies no conflict when the same CA appears in both places.
- **Nightly / on-demand only** (`[Full]` tag).

Both external tests are tagged `[HTTPS_EXTERNAL]` and skip on PR CI. Run them manually for sanity checks (e.g. before releases):

```bash
# GitHub MCP test (Kind)
GITHUB_MCP_PAT=ghp_your_token make test-e2e-https

# RealCerts test (cluster with real TLS)
E2E_HTTPS_REAL_CERTS=true E2E_SCHEME=https E2E_DOMAIN=your-cluster.example.com make test-e2e-https
```

## Running HTTPS tests

All HTTPS tests are tagged `[HTTPS]` and can be run together:

```bash
make test-e2e-https
```

| Test | PR CI | Manual / release sanity |
|------|-------|-------------------------|
| Private CA + hairpin SNI (happy + negative) | Yes | Yes |
| DestinationRule TLS origination | Yes | Yes |
| Gateway CA bundle (`[CACertBundle]`) | Yes | Yes |
| GitHub external | Skipped | Yes (needs `GITHUB_MCP_PAT`) |
| Real public certs | Skipped | Yes (needs real TLS cluster) |

### [Happy] OAuth protected resource metadata served from CRD config and reverted after removal

- When an MCPGatewayExtension has `spec.oauthProtectedResource` configured with at least one authorization server, the controller should inject `OAUTH_*` env vars into the broker-router deployment and the `/.well-known/oauth-protected-resource` endpoint should return the configured metadata as JSON. The response should contain `authorization_servers`, `resource`, and `bearer_methods_supported` fields. When `oauthProtectedResource` is then removed from the spec, the controller should remove the OAUTH env vars; after the deployment rolls out, the endpoint should still respond but `authorization_servers` should revert to an empty array (the broker's built-in default when no OAUTH env vars are set). One spec covers the serve and revert halves in a single configure-remove cycle.

### [Happy,UserSpecificList] User sees their own tools merged with cached tools

When a user authenticates and sends `tools/list`, the response includes both the cached tools from standard servers and the user-specific tools from the user-specific-server, with the configured prefix applied.

### [UserSpecificList] Different users get different tool lists

When User A and User B each send `tools/list` in separate sessions, User A's response contains their tools but not User B's, and vice versa. Both responses contain common tools from the user-specific server.

### [UserSpecificList] User-specific tools are prefixed

When a user sends `tools/list` and the user-specific-server has a prefix configured, the tools returned from that server have the prefix applied. Unprefixed versions do not appear.

### [UserSpecificList] Standard servers unaffected by userSpecificList

Adding a user-specific-server does not change the tool list for standard servers. An unauthenticated client does not see user-scoped tools from the user-specific server.

### [UserSpecificList] User-specific server down does not break tools/list

When the user-specific-server is unreachable, `tools/list` still returns tools from all healthy standard servers without error.

### [UserSpecificList] Tool call routing works for user-specific tools

When a user discovers a tool from a user-specific-server via `tools/list` and then sends `tools/call` for that tool, the call is routed correctly to the upstream server and executes successfully.

### [Security,UserSpecificList] Internal headers not forwarded to upstream

When the broker forwards headers to a user-specific upstream, internal gateway headers (`x-mcp-virtualserver`, `x-mcp-authorized`) are stripped. The user's own `Authorization` header is forwarded.

### [UserSpecificList] Virtual server filter applies to user-specific tools

When an MCPVirtualServer is configured that includes a specific user-specific tool, only that tool is returned — user-specific tools are subject to the same virtual server filtering as cached tools.

### [Negative,UserSpecificList] Private-scope server with no prefix excludes its tools from tools/list

When a server advertises `cacheScope: "private"` and is registered with no prefix, its per-user tool names are absent from the shared routing table and the router's `LookupPrefix` fallback cannot match them, so the broker excludes them from `tools/list` rather than advertise unroutable tools. A prefixed registration of the same backend is unaffected — its tools still appear.

### [Full] Large response payload from backend MCP

- When a backend MCP server returns a large response (e.g. a tool that returns a multi-megabyte file or dataset), the gateway should stream the full response back to the client without truncation or corruption. The response body should match byte-for-byte what the upstream sent.

### [Full] Full payload validation via backend MCP

- When a client sends a tools/call request through the gateway, the backend MCP server should receive the exact JSON-RPC payload the client sent (with prefix-stripped tool name). All fields — params, arguments, nested objects — should arrive intact. The backend returns a response echoing the received payload for verification.

### [Full] Large request payload up to 1MB

- When a client sends a tools/call request with a body approaching the default `--max-request-body-size` limit (5MB, test with ~1MB), the gateway should forward the full request to the backend without truncation. The ext_proc body phase must handle the complete payload and the backend should receive and process it successfully.

### [Happy] Payload integrity verification

- When a client sends tool calls containing standard JSON, deeply nested JSON, unicode content, and binary-safe strings, the gateway should deliver the exact byte payload to the backend MCP server without corruption, truncation, or re-encoding. The backend MCP server computes a SHA-256 checksum of the payload parameter and returns it to the client, which compares it against the locally calculated SHA-256 hash to verify byte-exact delivery.

## Dual Protocol Gateway

### [Happy,DualProtocol] 2026 client sees only stateless backend tools

- A single gateway has both a 2025-only server (prefix `sf_`) and a 2026-only server (prefix `sl_`) registered. A 2026 client connects and calls `tools/list`. Only `sl_` prefixed tools appear. No `sf_` tools are visible.

### [Happy,DualProtocol] 2025 client sees only stateful backend tools

- Same gateway setup. A 2025 client connects and calls `tools/list`. Only `sf_` prefixed tools appear. No `sl_` tools are visible.

### [Happy,DualProtocol] 2025 client can call tools on stateful backend

- Same gateway setup. A 2025 client lists tools, then calls `sf_hello_world`. The call succeeds and returns the expected response.

### [Happy,DualProtocol] 2026 client can call tools on stateless backend

- Same gateway setup. A 2026 client lists tools, then calls `sl_hello_world`. The call succeeds and returns the expected response.

### [DualProtocol] 2025 client sees discover_tools and select_tools

- Same gateway setup. A 2025 client calls `tools/list`. The result includes `discover_tools` and `select_tools` broker meta-tools.

### [DualProtocol] 2026 client does not see discover_tools or select_tools

- Same gateway setup. A 2026 client calls `tools/list`. The result does not include `discover_tools` or `select_tools`.

### [Happy,Protocol2026] server/discover returns capabilities

- A 2026 client connects to the dual-protocol gateway. The SDK auto-negotiates via `server/discover`. The negotiated protocol version is `2026-07-28`.

### [Happy,Protocol2026] tool call without prefix via stateless gateway

- A 2026 server is registered with no prefix. A 2026 client calls `hello_world` directly (no prefix). The call succeeds.

### [Protocol2026] header-body mismatch rejection

- A 2026 client sends a `tools/call` where the `mcp-name` header disagrees with the body `params.name` field. The gateway returns a JSON-RPC error containing `HeaderMismatch`.

### [Protocol2026] unknown tool error

- A 2026 client calls a non-existent tool. The gateway returns an error containing `unknown tool`.

### [Happy,Protocol2026] prompt listing and get via stateless gateway

- A 2026 client lists prompts (prefixed with `sl_`), then calls `prompts/get` on `sl_greeting`. The prompt response contains the expected greeting.

### [Full,Protocol2026] 2026-07-28 traffic served across replicas without Redis

- The shared gateway has no `sessionStore` configured and its broker-router deployment has no `CACHE_CONNECTION_STRING` env var. A 2026-capable backend is registered (prefix `scale2026_`) and a stateless client confirms the gateway negotiates `2026-07-28`. The deployment is scaled to 2 replicas; once both are ready, 20 fresh stateless clients each call `scale2026_hello_world` through Envoy, which load-balances across the replicas. Every call succeeds with the expected content, proving the stateless 2026 router serves any request from any replica with no shared session state. The backend fixture is dual-protocol, but every client negotiates 2026-07-28, so no stateful session is created — this validates that 2026-07-28 traffic scales without Redis, not that the backend refuses 2025. On cleanup the deployment is scaled back to 1 replica and the registration removed. Serial, `[Full]` (nightly) tier.

## Version-aware server/discover

### [Happy,DualProtocol] 2025-only gateway negotiates 2025 with SDK client

- Gateway with only 2025 backends. SDK client connects, `server/discover` returns `supportedVersions: ["2025-11-25"]`, client negotiates 2025 naturally. `tools/list` returns 2025 tools.

### [Happy,DualProtocol] Dual-protocol gateway negotiates 2026 with SDK client

- Gateway with both 2025 and 2026 backends. SDK client connects, negotiates 2026. `tools/list` returns only 2026-compatible tools.

## Protocol-specific routes

### [Happy,DualProtocol] /mcp/stateful returns only 2025 tools

- Dual-protocol gateway. Client connects to `/mcp/stateful`. Returns only 2025-compatible tools regardless of client version. `discover_tools` and `select_tools` available.

### [Happy,DualProtocol] /mcp/stateless returns only 2026 tools

- Same gateway. Client connects to `/mcp/stateless`. Returns only 2026-compatible tools. No `discover_tools`/`select_tools`.

### [DualProtocol] /mcp/stateful tools/call routes through 2025 router

- Client connects to `/mcp/stateful`, calls a 2025 tool. Routes through Router202511. Call succeeds.

### [DualProtocol] /mcp/stateless tools/call routes through 2026 router

- Client connects to `/mcp/stateless`, calls a 2026 tool. Routes through Router202607. Call succeeds.

### [Happy,Broker2026] 2026 client tools/list returns ttlMs and cacheScope

- A 2026 client sends `tools/list` to the gateway. The upstream 2026 test server reports `ttlMs:60000` and `cacheScope:"public"`. The response includes `ttlMs > 0` and a non-empty `cacheScope`.

### [Happy,Broker2026] 2025 client tools/list has no ttlMs or cacheScope

- A 2025 client sends `tools/list` via raw HTTP. The JSON response body does not contain `"ttlMs"` or `"cacheScope"` fields — the compat handler strips them.

### [Happy,Broker2026] 2026 client prompts/list excludes 2025-only prompts

- A gateway has both 2025 and 2026 upstreams with prompts. A 2026 client sends `prompts/list`. The response includes only prompts from the 2026 upstream (sl_ prefix). Prompts from the 2025-only upstream (sf_ prefix) are absent.

### [Happy,Broker2026] 2026 client prompts/list returns cache metadata

- A 2026 client sends `prompts/list`. The response includes `ttlMs > 0` and a non-empty `cacheScope` aggregated from the 2026 upstream's cache metadata.

### [Broker2026] upstream tool change propagates to broker and triggers client notification

- A 2026 client connects with a notification handler. The test calls `sl_add_tool` through the gateway to dynamically add a tool on the upstream. The broker receives `tools/list_changed` via `subscriptions/listen`, re-lists tools, and updates the gateway server. The client receives a `tools/list_changed` notification and sees the new tool on the next `tools/list` call. Verifies the full chain: upstream → SDK subscriptions/listen → broker manager → gateway server → client notification.
- The test runs two rounds back to back, each adding a uniquely named tool and allowing 20s for the notification and the new tool. The broker polls a 2026 upstream at most once a minute, so a poll can serve at most one round; the test fails if push is broken. A notification left over from the initial tool load or the previous round is drained before each round.

### [A2A] A2A passthrough sets and strips protocol-metadata headers

- With `--enable-a2a` on a dedicated broker-router, a `SendMessage` POST to `/a2a/{agent}` reaches the agent carrying the router-set `x-a2a-agent` (the path segment) and `x-a2a-method: SendMessage`, asserted via the a2a test server's request-info echo artifact. Client-supplied `x-a2a-agent`/`x-a2a-method` values are stripped and replaced with the router's, so a policy or access log keys on the router's value, not the client's.

### [A2A,Negative] A2A passthrough is inert until the flag is enabled

- With `--enable-a2a` off (the default), the router does not set `x-a2a-agent` or `x-a2a-method` on `/a2a` traffic — a client-planted `x-a2a-agent` is not replaced with the path-derived value. The feature is genuinely opt-in.

### [A2A,Negative] A2A passthrough fails closed on unlabelable POSTs

- With the flag on, a POST on an `/a2a` route that carries no usable JSON-RPC method is rejected at the router and never reaches the agent: an unparseable body returns JSON-RPC `-32700`, and a valid JSON body with no method (`{}`) returns `-32600`. An unknown method is normalized to the bounded label `other` rather than passed through verbatim.

### [A2A] A2A passthrough passes GETs through and does not disturb MCP

- A GET on an `/a2a` route is passed through to the agent (the agent's POST-only `/a2a` handler answers 405, proving the request traversed the router rather than being rejected). With the flag on, MCP `tools/list` on the same gateway still returns the registered server's tools — enabling A2A does not affect the MCP path.

## NeMo Guardrails

Optional infra in `config/test-servers/nemo-guardrails/` (`llm-d-inference-sim` + `nemo-guardrails-custom`), deployed with `make deploy-nemo-guardrails-test-servers`; the nightly and `/test-e2e full` workflows run it first. The sim isn't a real judge, so verdicts aren't asserted: each allowed-or-blocked case checks that `vllm:request_success_total` rose. Every case runs once per router. A block is a JSON-RPC error or an `isError` result, both saying "blocked by guardrails".

### [Full,NemoGuardrails] 2025-11-25/2026-07-28 router: tools/call round-trips through the gateway-level NeMo guardrails check

- A server with no per-server override is checked against the gateway-level config IDs. The call returns a normal result or a block, and the sim served a completion for it.
- **Nightly / on-demand only** (`[Full]` tag).

### [Full,NemoGuardrails] 2025-11-25/2026-07-28 router: tools/call still round-trips with a per-server guardrails-config-ids annotation set

- Same setup plus a `guardrails-config-ids` annotation that reuses the gateway-level ID, so this can't tell a merged ID from a dropped one. The call still completes and reaches the sim.
- **Nightly / on-demand only** (`[Full]` tag).

### [Full,NemoGuardrails] 2025-11-25/2026-07-28 router: a per-server config ID NeMo rejects fails the call closed

- `guardrails-config-ids: e2e-unknown-config` makes NeMo return 422, so with `failMode: deny` the call must be HTTP 503 "guardrails check unavailable". That only happens if the per-server ID reached the router. Raw HTTP, since the SDK drops a 503 body.
- **Nightly / on-demand only** (`[Full]` tag).

### [Happy,DualProtocol] Records the protocol versions used with and supported by each server

- A 2025 client calls `sf_greet` (2025-only server) and a 2026 client calls `sl_hello_world` (dual-protocol server). Each MCPServerRegistration's `status.usedProtocolVersions` must gain the version used with it: `2025-03-26` on the 2025-only server (the e2e 2025 client strips `Mcp-Protocol-Version`, so its calls count as the spec default) and `2026-07-28` on the dual-protocol server. The 2025-only server must never show `2026-07-28` as used, since 2026 clients are not routed to it.
- `status.discoveredProtocolVersions` must list what each server supports: `2025-11-25` but not `2026-07-28` on the 2025-only server, and both on the dual-protocol server. The e2e overlays set `PROTOCOL_USAGE_INTERVAL=5s`.

## Common pitfalls

- MCPServerRegistrations with empty prefix: `strings.HasPrefix(name, "")` matches all tools, including broker meta-tools (discover_tools, select_tools). Always use a non-empty prefix in tests.
