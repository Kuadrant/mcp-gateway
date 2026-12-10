# Lower controller memory use for Gateway API resources

The MCP Gateway controller reads Gateways directly from the Kubernetes API
and rechecks them every 30 seconds.

The HTTPRoute must be in the same namespace as the MCPServerRegistration.

The controller adds `mcp.kuadrant.io/httproute=true` to the HTTPRoutes it
creates and, by default, to the routes that MCPServerRegistrations target.
It caches routes with that label. When the controller adds the label to a
registration target, it also sets `mcp.kuadrant.io/httproute-label-added: "true"`.
After a registration is deleted or publishes a spec change, the controller
checks for unused routes in that namespace. It removes the label and marker
from routes it marked that no active registration targets.

For routes whose labels are managed by other automation, set
`mcp.kuadrant.io/disable-httproute-cache: "true"` on the MCPServerRegistration.
The controller leaves the route's labels as they are and rechecks it every
30 seconds. An existing cache label keeps the route cached until it is removed.

The EnvoyFilter cache includes only objects with the
`app.kubernetes.io/managed-by=mcp-gateway-controller` label.

No migration is needed.
