package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ServerState defines the desired operational state of an MCPServerRegistration.
// +kubebuilder:validation:Enum=Enabled;Disabled
type ServerState string

// ServerState constants define the valid operational states for an MCPServerRegistration.
const (
	// ServerStateEnabled indicates the broker should maintain a connection to this server.
	ServerStateEnabled ServerState = "Enabled"
	// ServerStateDisabled indicates the broker should not connect to this server and should remove any registered tools.
	ServerStateDisabled ServerState = "Disabled"
)

// UserSpecificListPolicy controls whether the broker fetches tools per-user from this server
// +kubebuilder:validation:Enum=Enabled;Disabled
type UserSpecificListPolicy string

const (
	// UserSpecificListEnabled enables per-user tool fetching
	UserSpecificListEnabled UserSpecificListPolicy = "Enabled"
	// UserSpecificListDisabled uses the shared cached tool list
	UserSpecificListDisabled UserSpecificListPolicy = "Disabled"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Namespaced,shortName=mcpsr
// +kubebuilder:printcolumn:name="Prefix",type="string",JSONPath=".spec.prefix",description="Prefix for federation"
// +kubebuilder:printcolumn:name="Target",type="string",JSONPath=".spec.targetRef.name",description="Target HTTPRoute.  MCP Gateway only supports routes with a single BackendRef"
// +kubebuilder:printcolumn:name="Path",type="string",JSONPath=".spec.path",description="MCP endpoint path"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status",description="Ready status"
// +kubebuilder:printcolumn:name="Category",type="string",JSONPath=".spec.category",description="Server categories for discovery"
// +kubebuilder:printcolumn:name="Credentials",type="string",JSONPath=".spec.credentialRef.name"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MCPServerRegistration registers an upstream MCP server for tool federation through the gateway.
type MCPServerRegistration struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of MCPServerRegistration.
	// +required
	Spec MCPServerRegistrationSpec `json:"spec,omitzero"`

	// status defines the observed state of MCPServerRegistration.
	// +optional
	Status MCPServerRegistrationStatus `json:"status,omitempty"`
}

// MCPServerRegistrationSpec defines the desired state of MCPServerRegistration.
// It specifies which HTTPRoutes point to MCP servers and how their tools should be federated.
// +kubebuilder:validation:XValidation:rule="self.userSpecificList != \"Enabled\" || self.prefix != \"\" ",message="prefix is required when userSpecificList is Enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.credentialRef) && has(self.oauth2ClientCredentials))",message="credentialRef and oauth2ClientCredentials are mutually exclusive"
type MCPServerRegistrationSpec struct {
	// targetRef specifies an HTTPRoute that points to a backend MCP server.
	// The referenced HTTPRoute should have a backend service that implements the MCP protocol.
	// The controller will discover the backend service from this HTTPRoute and configure
	// the broker to federate tools from that MCP server.
	// +required
	TargetRef TargetReference `json:"targetRef,omitzero"`

	// prefix is the prefix to add to all federated capabilities from referenced servers.
	// This helps avoid naming conflicts when aggregating tools from multiple sources.
	// For example, if two servers both provide a 'search' tool, prefixes like 'server1_' and 'server2_' ensure they can coexist as 'server1_search' and 'server2_search'.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="prefix is immutable once set"
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9_]*$`
	Prefix string `json:"prefix,omitempty"`

	// path specifies the URL path where the MCP server endpoint is exposed.
	// If not specified, defaults to "/mcp".
	// This allows connecting to MCP servers that use custom paths like "/v1/mcp" or "/api/mcp".
	// +optional
	// +default="/mcp"
	Path string `json:"path,omitempty"`

	// credentialRef references a Secret containing authentication credentials for the MCP server.
	// The Secret should contain a key with the authentication token or credentials.
	// The controller will aggregate these credentials and make them available to the broker via environment variables following the pattern: KAGENTI_{MCP_NAME}_CRED
	// Used exclusively by the broker for tool discovery and session management. Never injected into client tools/call requests.
	// +optional
	CredentialRef *SecretReference `json:"credentialRef,omitempty"`

	// oauth2ClientCredentials configures the OAuth 2.0 client credentials grant the broker uses
	// to obtain access tokens for this MCP server. The broker refreshes the token on expiry.
	// Used exclusively by the broker for tool discovery and session management, exactly like
	// credentialRef. Mutually exclusive with credentialRef.
	// +optional
	OAuth2ClientCredentials *OAuth2ClientCredentialsConfig `json:"oauth2ClientCredentials,omitempty"`

	// state dictates whether the broker should maintain a connection to this server.
	// When set to Disabled, the broker will remove any registered tools and stop connecting to the server.
	// The server can be re-enabled at any time by setting this field back to Enabled.
	// Defaults to Enabled.
	// +optional
	// +default="Enabled"
	State ServerState `json:"state,omitempty"`

	// caCertSecretRef references a Secret containing a PEM-encoded CA certificate bundle.
	// The broker uses this CA to verify TLS connections to the upstream MCP server.
	// The referenced Secret must have the label mcp.kuadrant.io/secret=true.
	// If key is not specified, defaults to "ca.crt".
	// +optional
	CACertSecretRef *CACertSecretReference `json:"caCertSecretRef,omitempty"`
	// tokenURLElicitation enables per-user token collection via URL elicitation.
	// When set, the router uses the MCP spec's URLElicitationRequiredError (-32042) flow
	// to collect tokens from capable clients at tool-call time.
	// +optional
	TokenURLElicitation *TokenURLElicitationConfig `json:"tokenURLElicitation,omitempty"`

	// userSpecificList indicates that this MCP server returns different tools
	// per user based on their credentials. When Enabled, the broker fetches tools
	// from this server on each tools/list request using the user's session
	// headers, rather than caching the service account's tool list.
	// +optional
	// +default="Disabled"
	UserSpecificList UserSpecificListPolicy `json:"userSpecificList,omitempty"`

	// category assigns one or more categories to this MCP server for tool discovery.
	// Used by the discover_tools meta-tool to allow agents to filter servers by category.
	// +optional
	// +listType=atomic
	// +default=["uncategorised"]
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	Category []string `json:"category,omitempty"`

	// hint provides a short description of what this MCP server offers.
	// Returned by the discover_tools meta-tool to help agents decide which tools to select.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Hint string `json:"hint,omitempty"`

	// tags is an optional list of arbitrary labels for this MCP server.
	// Tags are propagated to the broker and exposed via the gateway's list_tags and filter_tools_by_tags tools.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	Tags []string `json:"tags,omitempty"`

	// supportedProtocolVersions overrides the protocol versions the broker
	// treats this upstream as supporting.
	// By default the broker learns an upstream's versions from its
	// server/discover response, falling back to the version negotiated at
	// initialize. Some MCP servers do not advertise all the protocol versions
	// they actually support, so the broker classifies them from an incomplete
	// list and federates their tools only to clients on the advertised versions.
	// Set this field to the full list of versions the upstream actually serves
	// (for example ["2025-11-25","2026-07-28"]) to force the broker to classify
	// and serve its tools to clients on each listed version. The version
	// negotiated at initialize is always included implicitly.
	// This is a last-resort override for servers that misreport their supported
	// versions; it does not guarantee any future protocol discovery or
	// compatibility.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:Pattern="^[0-9]{4}-[0-9]{2}-[0-9]{2}$"
	SupportedProtocolVersions []string `json:"supportedProtocolVersions,omitempty"`
}

// TokenURLElicitationConfig configures per-user token collection via URL elicitation.
type TokenURLElicitationConfig struct {
	// url overrides the default broker token page URL.
	// When set, users are directed to this external URL (e.g. a Vault UI) instead of the broker's built-in page.
	// +optional
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url,omitempty"`
}

// OAuth2ClientCredentialsConfig configures the client credentials grant for an upstream.
type OAuth2ClientCredentialsConfig struct {
	// tokenURL is the authorization server's token endpoint. Must be https: the client
	// secret is sent on this connection.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^https://`
	TokenURL string `json:"tokenURL,omitempty"`

	// secretRef references a Secret containing the keys clientID and clientSecret.
	// The referenced Secret must have the label mcp.kuadrant.io/secret=true.
	// +required
	SecretRef ClientCredentialsSecretReference `json:"secretRef,omitzero"`

	// scopes requested with the token. Omitted from the request when empty.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	Scopes []string `json:"scopes,omitempty"`
}

// ClientCredentialsSecretReference identifies a Secret holding OAuth client credentials.
// The keys are fixed: clientID and clientSecret.
type ClientCredentialsSecretReference struct {
	// name is the name of the Secret resource.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`
}

// TargetReference identifies an HTTPRoute that points to MCP servers.
// It follows Gateway API patterns for cross-resource references.
type TargetReference struct {
	// group is the group of the target resource.
	// +optional
	// +default="gateway.networking.k8s.io"
	// +kubebuilder:validation:Enum=gateway.networking.k8s.io
	Group string `json:"group,omitempty"`

	// kind is the kind of the target resource.
	// +optional
	// +default="HTTPRoute"
	// +kubebuilder:validation:Enum=HTTPRoute
	Kind string `json:"kind,omitempty"`

	// name is the name of the target resource.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`

	// namespace of the target resource. The target HTTPRoute must live in the
	// same namespace as the MCPServerRegistration; cross-namespace references
	// are not supported, so this field must be left empty.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == \"\"",message="cross-namespace targetRef is not supported, the HTTPRoute must be in the MCPServerRegistration namespace"
	Namespace string `json:"namespace,omitempty"`
}

// SecretReference identifies a Secret containing credentials for MCP server authentication.
type SecretReference struct {
	// name is the name of the Secret resource.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`

	// key is the key within the Secret that contains the credential value.
	// If not specified, defaults to "token".
	// +optional
	// +default="token"
	Key string `json:"key,omitempty"`
}

// CACertSecretReference identifies a Secret containing a PEM-encoded CA certificate bundle.
type CACertSecretReference struct {
	// name is the name of the Secret resource.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`

	// key is the key within the Secret that contains the CA certificate PEM data.
	// If not specified, defaults to "ca.crt".
	// +optional
	// +default="ca.crt"
	Key string `json:"key,omitempty"`
}

// MCPServerRegistrationStatus represents the observed state of the MCPServerRegistration resource.
// It contains conditions that indicate whether the referenced servers have been successfully discovered and are ready for use.
type MCPServerRegistrationStatus struct {
	// conditions represent the latest available observations of the MCPServerRegistration's state.
	// Common conditions include 'Ready' to indicate if all referenced servers are accessible.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,1,rep,name=conditions"`

	// usedProtocolVersions lists the MCP protocol versions clients have used
	// with this server through the gateway. Versions are only added, so the
	// list changes once per newly seen version.
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern="^[0-9]{4}-[0-9]{2}-[0-9]{2}$"
	// +optional
	UsedProtocolVersions []string `json:"usedProtocolVersions,omitempty"`

	// discoveredProtocolVersions lists the MCP protocol versions the server
	// supports, as last discovered by a broker serving it. It is replaced when
	// the server's supported versions change.
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern="^[0-9]{4}-[0-9]{2}-[0-9]{2}$"
	// +optional
	DiscoveredProtocolVersions []string `json:"discoveredProtocolVersions,omitempty"`
}

// +kubebuilder:object:root=true

// MCPServerRegistrationList contains a list of MCPServerRegistration
type MCPServerRegistrationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPServerRegistration `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Namespaced,shortName=mcpvs
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status",description="Ready condition"
// +kubebuilder:printcolumn:name="Tools",type="integer",JSONPath=".spec.tools.length()"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MCPVirtualServer defines a virtual server that exposes a specific set of tools.
// It enables tool-level access control and federation by specifying which tools
// should be accessible through this virtual endpoint.
type MCPVirtualServer struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of MCPVirtualServer.
	// +required
	Spec MCPVirtualServerSpec `json:"spec,omitzero"`

	// status defines the observed state of MCPVirtualServer.
	// +optional
	Status MCPVirtualServerStatus `json:"status,omitempty"`
}

// MCPVirtualServerSpec defines the desired state of MCPVirtualServer.
// It specifies which tools should be exposed by this virtual server.
type MCPVirtualServerSpec struct {
	// description provides a human-readable description of this virtual server's purpose.
	// +optional
	Description string `json:"description,omitempty"`

	// tools specifies the list of tool names to expose through this virtual server.
	// These tools must be available from the underlying MCP servers configured in the system.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	Tools []string `json:"tools,omitempty"`

	// prompts specifies the list of prompt names to expose through this virtual server.
	// When omitted, all prompts are exposed.
	// +optional
	// +listType=atomic
	Prompts []string `json:"prompts,omitempty"`
}

// MCPVirtualServerStatus defines the observed state of MCPVirtualServer.
type MCPVirtualServerStatus struct {
	// conditions represent the latest available observations of the MCPVirtualServer's state.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,1,rep,name=conditions"`
}

// +kubebuilder:object:root=true

// MCPVirtualServerList contains a list of MCPVirtualServer
type MCPVirtualServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPVirtualServer `json:"items"`
}
