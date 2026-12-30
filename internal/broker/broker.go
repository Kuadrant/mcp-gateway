// Package broker tracks upstream MCP servers and manages the relationship from clients to upstream
package broker

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	internaljwt "github.com/Kuadrant/mcp-gateway/internal/jwt"
	mcpotel "github.com/Kuadrant/mcp-gateway/internal/otel"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/Kuadrant/mcp-gateway/internal/routing"
	"github.com/Kuadrant/mcp-gateway/internal/session"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

var _ config.Observer = &mcpBrokerImpl{}

// unpaginatedPageSize disables list pagination in practice. not math.MaxInt:
// the SDK's paginateList computes pageSize+1, which must not overflow.
const unpaginatedPageSize = 1 << 30

// resourcePrefixAllowlist re-validates a server's prefix independently of the
// CRD's own pattern validation before it's injected into a ui:// authority
// segment (defense-in-depth in case the CRD pattern is loosened later).
// Pattern matches CRD: starts with alphanumeric, contains only alphanumerics and underscores.
// Trailing underscore is optional since broker injects separator via ensureSeparator.
var resourcePrefixAllowlist = regexp.MustCompile(`^[a-z0-9][a-z0-9_]*$`)

// MCPBroker manages a set of MCP servers and their sessions
type MCPBroker interface {

	// Returns tool annotations for a given tool name. hints are nil when the
	// upstream left them unspecified (mark3labs *bool semantics).
	ToolAnnotations(serverID config.UpstreamMCPID, tool string) (upstream.ToolHints, bool)

	// Returns server info for a given tool name
	GetServerInfo(tool string) (*config.MCPServer, error)

	// Returns server info for a given prompt name
	GetServerInfoByPrompt(prompt string) (*config.MCPServer, error)

	// Returns server info for a given resource URI, resolved by longest matching prefix
	GetServerInfoByResource(uri string) (*config.MCPServer, error)

	// MCPServer gets an MCP server that federates the upstreams known to this MCPBroker
	MCPServer() *mcp.Server

	//RegisteredServers returns the map of registered servers
	RegisteredMCPServers() map[config.UpstreamMCPID]upstream.ActiveMCPServer

	// GetVirtualServerByHeader returns a virtual server definition based on a header where the header is the namespaced/name of the virtual server resource
	GetVirtualServerByHeader(namespaceName string) (config.VirtualServer, error)

	// ValidateAllServers performs comprehensive validation of all registered servers and returns status
	ValidateAllServers() StatusResponse

	// IsReady reports whether the initial config has been applied.
	// Backend connectivity and subsequent config changes do not affect readiness.
	IsReady() bool

	// HandleStatusRequest handles HTTP status endpoint requests
	HandleStatusRequest(w http.ResponseWriter, r *http.Request)

	// DiscoveredProtocolVersions returns the protocol versions each enabled,
	// connected upstream supports, keyed by server name (namespace/name)
	DiscoveredProtocolVersions() map[string][]string

	// MCPHandler returns the composed /mcp HTTP handler
	MCPHandler() http.Handler

	// IsBrokerToolName returns true if the given tool name is a broker-internal meta-tool
	IsBrokerToolName(name string) bool

	// RoutingTable returns a consistent snapshot of tool/prompt → server routing data
	RoutingTable() routing.RoutingTable

	// Shutdown closes any resources associated with this Broker
	Shutdown(ctx context.Context) error

	config.Observer
}

// mcpBrokerImpl implements MCPBroker
type mcpBrokerImpl struct {
	virtualServers map[string]*config.VirtualServer
	vsLock         sync.RWMutex //vsLock is for managing access to the virtual servers

	// mcpServers tracks the known servers
	mcpServers map[config.UpstreamMCPID]upstream.ActiveMCPServer
	// protects mcpServers
	mcpLock sync.RWMutex
	// initialConfigApplied stays true across backend outages and config reloads.
	initialConfigApplied atomic.Bool
	// reloadMu serialises OnConfigChange end to end: config.Notify runs each
	// observer in its own goroutine and Stop deliberately runs outside
	// mcpLock, so overlapping reloads could interleave. lock order is
	// reloadMu before mcpLock; never taken on the request path.
	reloadMu sync.Mutex
	// protocolCachesMu serialises rebuildProtocolCaches, which runs under a
	// shared mcpLock, so an older rebuild can't publish last. lock order is
	// mcpLock before protocolCachesMu.
	protocolCachesMu sync.Mutex

	// gatewayServer wraps the mcp.Server and tracks tools/prompts
	gatewayServer *gatewayServer

	logger *slog.Logger

	// enforceCapabilityFilter if set will ensure only filtered capabilities are returned based on the x-mcp-authorized trusted header
	enforceCapabilityFilter bool

	// trustedHeadersPublicKey this is the key to verify that a trusted header came from the trusted source (the owner of the private key)
	trustedHeadersPublicKey string

	// managerTickerInterval is the interval for MCP manager backend health checks
	managerTickerInterval time.Duration

	// legacyToolsMaxAge bounds how long a 2025 tool listing is served before
	// the manager lists over 2025 again
	legacyToolsMaxAge time.Duration

	// invalidToolPolicy controls behavior when upstream tools have invalid schemas
	invalidToolPolicy upstream.InvalidToolPolicy

	// elicitationEnabled gates URL elicitation credential collection
	elicitationEnabled bool

	// discovery holds config for the discover_tools / select_tools feature
	discovery discoveryConfig

	// scopeStore manages per-session tool scoping
	scopeStore *scopeStore

	// sessionCache stores upstream MCP session IDs per gateway session
	sessionCache *session.Cache

	// userSpecificFetchTimeout is the per-server timeout for user-specific tool fetches
	userSpecificFetchTimeout time.Duration

	// userSpecificServers is precomputed in OnConfigChange to avoid per-request iteration
	userSpecificServers []userSpecificServer

	// gatewayCACertPEM is the current gateway-level CA certificate bundle PEM
	gatewayCACertPEM string

	// userSessionPool caches upstream client sessions per (gateway-session, server)
	// so that repeated tools/list calls reuse the same upstream session.
	userSessionPool sync.Map

	// maxBodyBytes is the configured body-size cap, updated on config change
	maxBodyBytes atomic.Int64

	// cachedTable holds the latest routing table snapshot, rebuilt on config
	// or tool/prompt list changes. RoutingTable() returns a pointer load.
	cachedTable atomic.Pointer[routing.Table]

	// tagsToolsRegistered tracks whether list_tags/filter_tools_by_tags are currently registered
	tagsToolsRegistered atomic.Bool

	// sessionIDGenerator provides session ID generation (JWT-based)
	sessionIDGenerator func() string

	// sessionValidator validates session tokens; returns (isInvalid, error)
	sessionValidator func(token string) (bool, error)

	// sessionTerminator cleans up backend session cache on session end
	sessionTerminator func(sessionID string) (bool, error)

	// serverVersions maps upstream server ID to supported protocol versions
	serverVersions sync.Map // map[config.UpstreamMCPID][]string

	// statefulTools and statelessTools cache pre-filtered tool sets and their
	// contributing server IDs for each protocol version
	statefulTools  atomic.Pointer[protocolCacheEntry[*mcp.Tool]]
	statelessTools atomic.Pointer[protocolCacheEntry[*mcp.Tool]]

	// statefulPrompts and statelessPrompts cache pre-filtered prompt sets and their
	// contributing server IDs for each protocol version
	statefulPrompts  atomic.Pointer[protocolCacheEntry[*mcp.Prompt]]
	statelessPrompts atomic.Pointer[protocolCacheEntry[*mcp.Prompt]]

	// statelessTransports caches TLS transports for stateless user-specific fetches,
	// keyed by gatewayCACert+serverCACert. avoids rebuilding cert pools per request.
	statelessTransports sync.Map // map[string]http.RoundTripper

	// protocol handlers encapsulate version-specific broker behavior
	handler2025 ProtocolHandler
	handler2026 ProtocolHandler

	// version is the injected build version
	version string
}

// this ensures that mcpBrokerImpl implements the MCPBroker interface
var _ MCPBroker = &mcpBrokerImpl{}

// Option configures a broker instance
type Option func(mb *mcpBrokerImpl)

// WithEnforceCapabilityFilter defines enforceCapabilityFilter setting and is intended for use with the NewBroker function
func WithEnforceCapabilityFilter(enforce bool) Option {
	return func(mb *mcpBrokerImpl) {
		mb.enforceCapabilityFilter = enforce
	}
}

// WithTrustedHeadersPublicKey defines the public key used to verify signed headers and is intended for use with the NewBroker function
func WithTrustedHeadersPublicKey(key string) Option {
	return func(mb *mcpBrokerImpl) {
		mb.trustedHeadersPublicKey = key
	}
}

// WithManagerTickerInterval sets the interval for MCP manager backend health checks
func WithManagerTickerInterval(interval time.Duration) Option {
	return func(mb *mcpBrokerImpl) {
		mb.managerTickerInterval = interval
	}
}

// WithLegacyToolsMaxAge sets how long a 2025 tool listing is served before it
// is listed again, for upstreams listed over 2026-07-28 that also serve 2025
func WithLegacyToolsMaxAge(maxAge time.Duration) Option {
	return func(mb *mcpBrokerImpl) {
		mb.legacyToolsMaxAge = maxAge
	}
}

// WithInvalidToolPolicy sets the policy for handling upstream tools with invalid schemas
func WithInvalidToolPolicy(policy upstream.InvalidToolPolicy) Option {
	return func(mb *mcpBrokerImpl) {
		mb.invalidToolPolicy = policy
	}
}

// WithElicitationEnabled enables URL elicitation credential collection
func WithElicitationEnabled(enabled bool) Option {
	return func(mb *mcpBrokerImpl) {
		mb.elicitationEnabled = enabled
	}
}

// WithDiscoveryToolsEnabled enables or disables the discover_tools and select_tools meta-tools
func WithDiscoveryToolsEnabled(enabled bool) Option {
	return func(mb *mcpBrokerImpl) {
		mb.discovery.enabled = enabled
	}
}

// WithDiscoveryToolThreshold sets the tool count above which only meta-tools are shown
func WithDiscoveryToolThreshold(threshold int) Option {
	return func(mb *mcpBrokerImpl) {
		mb.discovery.threshold = threshold
	}
}

// WithSessionCache sets the session cache used for user-specific tool fetches
func WithSessionCache(cache *session.Cache) Option {
	return func(mb *mcpBrokerImpl) {
		mb.sessionCache = cache
	}
}

// WithSessionIDGenerator sets the function used to generate session IDs
func WithSessionIDGenerator(gen func() string) Option {
	return func(mb *mcpBrokerImpl) {
		mb.sessionIDGenerator = gen
	}
}

// WithSessionValidator sets the function used to validate session JWTs
func WithSessionValidator(v func(string) (bool, error)) Option {
	return func(mb *mcpBrokerImpl) {
		mb.sessionValidator = v
	}
}

// WithSessionTerminator sets the function called when a session ends
func WithSessionTerminator(t func(string) (bool, error)) Option {
	return func(mb *mcpBrokerImpl) {
		mb.sessionTerminator = t
	}
}

// WithUserSpecificFetchTimeout sets the per-server timeout for user-specific tool fetches
func WithUserSpecificFetchTimeout(timeout time.Duration) Option {
	return func(mb *mcpBrokerImpl) {
		mb.userSpecificFetchTimeout = timeout
	}
}

// WithVersion sets the build version of the MCP Broker
func WithVersion(version string) Option {
	return func(mb *mcpBrokerImpl) {
		mb.version = version
	}
}

// NewBroker creates a new MCPBroker accepts optional config functions such as WithEnforceCapabilityFilter
func NewBroker(logger *slog.Logger, opts ...Option) MCPBroker {
	mcpBkr := &mcpBrokerImpl{
		mcpServers:               map[config.UpstreamMCPID]upstream.ActiveMCPServer{},
		logger:                   logger,
		virtualServers:           map[string]*config.VirtualServer{},
		managerTickerInterval:    time.Second * 60,
		discovery:                discoveryConfig{enabled: true},
		userSpecificFetchTimeout: 30 * time.Second,
		version:                  "dev",
	}

	for _, option := range opts {
		option(mcpBkr)
	}

	mcpBkr.handler2025 = NewProtocolHandler2025(mcpBkr)
	mcpBkr.handler2026 = NewProtocolHandler2026(mcpBkr)

	if mcpBkr.discovery.enabled {
		mcpBkr.scopeStore = newScopeStore(defaultScopeTTL, defaultScopeMaxSize)
	}

	serverOpts := &mcp.ServerOptions{
		HasPrompts:   true, //nolint:staticcheck // SA1019 kept until capability migration is done separately
		HasResources: true, //nolint:staticcheck // SA1019 kept until capability migration is done separately
		// mark3labs never paginated list results; a page size no client can
		// reach keeps every list a single page with no nextCursor.
		PageSize:     unpaginatedPageSize,
		GetSessionID: mcpBkr.sessionIDGenerator,
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			sessionID := req.Session.ID()
			mcpBkr.logger.Debug("gateway client session connected", "gatewaySessionID", internaljwt.LogSafeSessionID(sessionID))
			go func() {
				_ = req.Session.Wait()
				mcpBkr.onGatewaySessionEnd(sessionID)
			}()
		},
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
	}
	if mcpBkr.discovery.enabled {
		serverOpts.Instructions = gatewayInstructions
	}

	srv := mcp.NewServer(
		&mcp.Implementation{
			Name:    "Kuadrant MCP Gateway",
			Version: mcpBkr.version,
		},
		serverOpts,
	)

	// session validity is enforced at the HTTP boundary: the compat layer
	// gates every dispatch on the validator and drops invalidated sessions,
	// and resurrection re-validates before reconnecting unknown ids
	srv.AddReceivingMiddleware(mcpBkr.tracingMiddleware(), mcpBkr.filteringMiddleware())

	mcpBkr.gatewayServer = newGatewayServer(srv)
	mcpBkr.gatewayServer.onTableChange = func() {
		mcpBkr.mcpLock.RLock()
		defer mcpBkr.mcpLock.RUnlock()
		mcpBkr.refreshRoutingTable()
		mcpBkr.rebuildProtocolCaches()
	}
	srv.AddSendingMiddleware(mcpBkr.gatewayServer.notifyTargetMiddleware())

	if mcpBkr.discovery.enabled {
		mcpBkr.registerDiscoveryTools()
	}

	return mcpBkr
}

// onGatewaySessionEnd releases all per-session state once the SDK session
// terminates: scope entries, pooled upstream client sessions and cached
// backend session IDs.
func (m *mcpBrokerImpl) onGatewaySessionEnd(sessionID string) {
	m.logger.Debug("gateway client session unregistered", "gatewaySessionID", internaljwt.LogSafeSessionID(sessionID))
	if m.scopeStore != nil {
		m.scopeStore.deleteScope(sessionID)
	}
	m.evictUserSessions(sessionID)
	if m.sessionTerminator != nil {
		// the wired terminator (JWTManager.Terminate) bounds its own cache
		// deletion, so no watchdog is needed here
		if _, err := m.sessionTerminator(sessionID); err != nil {
			m.logger.Error("session termination failed", "sessionID", internaljwt.LogSafeSessionID(sessionID), "error", err)
		}
	}
}

// tracingMiddleware wraps each request in a span (replaces the old
// BeforeAny/OnSuccess/OnError hooks)
func (m *mcpBrokerImpl) tracingMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			protoVersion := protocol.Version2025
			if extra := req.GetExtra(); extra != nil {
				if v := extra.Header.Get("Mcp-Protocol-Version"); v != "" {
					protoVersion = v
				}
			}

			ctx, span := brokerTracer().Start(ctx, "mcp-broker.handle-request", trace.WithAttributes(
				brokerComponentAttr,
				attribute.String("mcp.method", method),
				attribute.String("protocol.version", protoVersion),
			))
			defer span.End()
			// LogSafeSessionID hashes/decodes per call; only pay for it when
			// the span is sampled
			if span.IsRecording() {
				if sess := req.GetSession(); sess != nil {
					if sid := sess.ID(); sid != "" {
						span.SetAttributes(attribute.String("mcp.session.id", internaljwt.LogSafeSessionID(sid)))
					}
				}
			}
			m.logger.DebugContext(ctx, "processing request", "method", method)

			result, err := next(ctx, method, req)
			if err != nil {
				m.logger.ErrorContext(ctx, "mcp server error", "method", method, "error", err)
				recordBrokerError(span, err)
			}
			return result, err
		}
	}
}

// stripNonObjectOutputSchemas drops outputSchemas whose root type is not
// exactly "object" for pre-2026-07-28 clients: their spec requires it and
// strict clients (the TS SDK) reject the whole tools/list otherwise. tools
// are shared with the protocol cache, so affected ones are copied first.
func (m *mcpBrokerImpl) stripNonObjectOutputSchemas(ctx context.Context, tools []*mcp.Tool) {
	for i, t := range tools {
		if t == nil || t.OutputSchema == nil || isObjectRootSchema(t.OutputSchema) {
			continue
		}
		m.logger.DebugContext(ctx, "dropping non-object outputSchema for pre-2026 client", "tool", t.Name)
		stripped := *t
		stripped.OutputSchema = nil
		tools[i] = &stripped
	}
}

// isObjectRootSchema reports whether a schema declares type exactly "object".
// upstream schemas are JSON-decoded, so they are always map[string]any.
func isObjectRootSchema(schema any) bool {
	m, ok := schema.(map[string]any)
	return ok && m["type"] == "object"
}

// filteringMiddleware is a post-processing middleware: it calls next first
// to let the SDK handler build the full result, then filters and enriches it
// (protocol filtering, user-specific tools, auth, cache aggregation).
// middleware ordered before this in AddReceivingMiddleware sees the filtered
// result; middleware ordered after sees the raw SDK result.
func (m *mcpBrokerImpl) filteringMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err != nil {
				return result, err
			}

			switch method {
			case "server/discover":
				discoverResult, ok := result.(*mcp.DiscoverResult)
				if ok && discoverResult != nil {
					if versions := m.computeGatewaySupportedVersions(); versions != nil {
						discoverResult.SupportedVersions = versions
					}
				}

			case "tools/list":
				toolsResult, ok := result.(*mcp.ListToolsResult)
				if !ok || toolsResult == nil {
					return result, nil
				}
				var headers http.Header
				if extra := req.GetExtra(); extra != nil {
					headers = extra.Header
				}
				isStateless := isStatelessProtocol(headers)

				// load tools and fresh-fetch servers from one protocol-cache snapshot
				var freshFetchServers []userSpecificServer
				toolsResult.Tools, freshFetchServers = m.toolsAndFreshFetchServersForProtocol(isStateless)

				var sessionID string
				if s := req.GetSession(); s != nil {
					sessionID = s.ID()
				}
				m.fetchUserSpecificTools(ctx, headers, toolsResult, freshFetchServers)

				// collect cache metadata before FilterTools strips kuadrant/id
				if isStateless {
					contributing := m.collectToolsCacheMetadata()
					ttl, scope := m.handler2026.AggregateCache(contributing)
					toolsResult.TTLMs = ttl
					toolsResult.CacheScope = scope
				}

				m.FilterTools(ctx, headers, sessionID, toolsResult)
				if !isStateless {
					m.stripNonObjectOutputSchemas(ctx, toolsResult.Tools)
				}

			case "prompts/list":
				promptsResult, ok := result.(*mcp.ListPromptsResult)
				if !ok || promptsResult == nil {
					return result, nil
				}
				var headers http.Header
				if extra := req.GetExtra(); extra != nil {
					headers = extra.Header
				}
				isStateless := isStatelessProtocol(headers)

				// filter by protocol version before auth filtering
				promptsResult.Prompts = m.promptsForProtocol(isStateless)

				if isStateless {
					contributing := m.collectPromptsCacheMetadata()
					ttl, scope := m.handler2026.AggregateCache(contributing)
					promptsResult.TTLMs = ttl
					promptsResult.CacheScope = scope
				}

				m.FilterPrompts(ctx, headers, promptsResult)

			case "resources/list":
				resourcesResult, ok := result.(*mcp.ListResourcesResult)
				if !ok || resourcesResult == nil {
					return result, nil
				}
				var headers http.Header
				if extra := req.GetExtra(); extra != nil {
					headers = extra.Header
				}
				m.FetchResources(ctx, resourcesResult)
				m.FilterResources(ctx, headers, resourcesResult)
			}

			return result, nil
		}
	}
}

func (m *mcpBrokerImpl) OnConfigChange(ctx context.Context, conf *config.MCPServersConfig) {
	// serialise reloads: Notify spawns a goroutine per observer and
	// secret-mount updates fire several fsnotify events back to back. with
	// Stop outside mcpLock, an unserialised stale reload's Stop could delete
	// a replacement manager's tools and then re-apply an old snapshot.
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	// Take a consistent snapshot before acquiring mcpLock; LoadConfig may be
	// concurrently replacing conf.Servers/VirtualServers under its own write lock.
	servers := conf.ListServers()
	virtualServers := conf.ListVirtualServers()
	newGatewayCACert := conf.GetGatewayCACertPEM()
	// set max body bytes. This is handled by the router but also set here in case of direct access to the broker
	m.maxBodyBytes.Store(conf.GetMaxBodyBytes())

	m.logger.DebugContext(ctx, "Broker OnConfigChange start", "total servers", len(servers))

	// phase 1: deregister removed/changed managers under the lock
	toStop := m.deregisterStaleManagers(ctx, servers, newGatewayCACert)

	// phase 2: stop them outside the lock, and strictly before starting
	// replacements. Stop() blocks on session teardown (network I/O), so
	// holding mcpLock would block middleware readers; and
	// its removeAllTools deletes tools by name with no ownership check, so
	// a replacement that registered first would lose its tools until the
	// next upstream change.
	for _, man := range toStop {
		m.logger.InfoContext(ctx, "stopping manager", "server", man.MCPName())
		man.Stop()
	}

	// phase 3: start new/replacement managers and swap derived state
	m.startManagers(ctx, servers, virtualServers)
	m.initialConfigApplied.Store(true)

	m.logger.DebugContext(ctx, "Broker OnConfigChange done", "total servers", len(servers))
}

// deregisterStaleManagers removes managers whose servers were deleted or
// whose config changed, returning them for the caller to stop.
func (m *mcpBrokerImpl) deregisterStaleManagers(ctx context.Context, servers []*config.MCPServer, newGatewayCACert string) []upstream.ActiveMCPServer {
	m.mcpLock.Lock()
	defer m.mcpLock.Unlock()

	// when gateway CA cert changes, TLS-using managers must be recreated
	gatewayCACertChanged := m.gatewayCACertPEM != newGatewayCACert
	if gatewayCACertChanged {
		m.logger.InfoContext(ctx, "gateway CA certificate bundle changed, recreating TLS managers")
		m.gatewayCACertPEM = newGatewayCACert
	}

	var toStop []upstream.ActiveMCPServer
	for serverID, man := range m.mcpServers {
		if !slices.ContainsFunc(servers, func(s *config.MCPServer) bool {
			return serverID == s.ID()
		}) {
			m.logger.InfoContext(ctx, "un-register upstream server", "server id", serverID)
			toStop = append(toStop, man)
			delete(m.mcpServers, serverID)
			m.serverVersions.Delete(serverID)
		}
	}

	for _, mcpServer := range servers {
		man, ok := m.mcpServers[mcpServer.ID()]
		if !ok {
			continue
		}
		// an oauth2 upstream reaches its https token endpoint through the same
		// trust pool, so it holds the bundle even when its MCP URL is plain http
		serverUsesTLS := strings.HasPrefix(mcpServer.URL, "https://") || mcpServer.OAuth2 != nil
		if (gatewayCACertChanged && serverUsesTLS) || mcpServer.ConfigChanged(man.Config()) {
			m.logger.InfoContext(ctx, "Server Config Changed removing manager", "mcpID", mcpServer.ID())
			toStop = append(toStop, man)
			delete(m.mcpServers, mcpServer.ID())
			m.serverVersions.Delete(mcpServer.ID())
		}
	}
	return toStop
}

// startManagers creates managers for servers without one and refreshes
// derived state (tags tools, user-specific servers, virtual servers).
func (m *mcpBrokerImpl) startManagers(ctx context.Context, servers []*config.MCPServer, virtualServers []*config.VirtualServer) {
	m.mcpLock.Lock()
	defer m.mcpLock.Unlock()

	for _, mcpServer := range servers {
		if _, ok := m.mcpServers[mcpServer.ID()]; ok {
			continue
		}
		manager, err := upstream.NewUpstreamMCPManager(upstream.NewUpstreamMCP(mcpServer, m.gatewayCACertPEM, m.logger.With("sub-component", "mcp-upstream")), m.gatewayServer, m.gatewayServer, m.logger.With("sub-component", "mcp-manager"), m.managerTickerInterval, m.invalidToolPolicy)
		if err != nil {
			m.logger.ErrorContext(ctx, "failed to create manager", "server id", mcpServer.ID(), "error", err)
			continue
		}
		manager.SetLegacyToolsMaxAge(m.legacyToolsMaxAgeFor(ctx, mcpServer))
		manager.SetOnConnect(func() { m.onUpstreamVersionsChanged(mcpServer.ID()) })
		m.logger.InfoContext(ctx, "Starting manager for", "mcpID", mcpServer.ID())
		m.mcpServers[mcpServer.ID()] = manager.Start(ctx)
	}

	m.syncTagsTools(ctx, servers)

	// precompute CRD-declared userSpecificList servers for FetchUserSpecificTools.
	// 2026 cache-metadata-driven servers are checked at request time in
	// FetchUserSpecificTools to avoid racing with managers still connecting.
	m.userSpecificServers = nil
	for _, srv := range servers {
		if srv.UserSpecificList {
			m.userSpecificServers = append(m.userSpecificServers, userSpecificServer{
				id:     srv.ID(),
				name:   srv.Name,
				url:    srv.URL,
				prefix: srv.Prefix,
				caCert: srv.CACert,
			})
		}
	}

	// replace virtual servers with the new snapshot so deleted entries are removed
	m.vsLock.Lock()
	next := make(map[string]*config.VirtualServer, len(virtualServers))
	for _, vs := range virtualServers {
		next[vs.Name] = vs
	}
	m.virtualServers = next
	m.vsLock.Unlock()

	m.refreshRoutingTable()
}

// onUpstreamVersionsChanged refreshes the state derived from an upstream's
// supported protocol versions. The manager calls it after a connect that
// changed them.
func (m *mcpBrokerImpl) onUpstreamVersionsChanged(id config.UpstreamMCPID) {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	m.refreshRoutingTable()

	man, ok := m.mcpServers[id]
	if !ok {
		return
	}
	// on the first connect nothing was partitioned by the old versions, and
	// registering the tools rebuilds the protocol caches
	if _, reconnect := m.serverVersions.Swap(id, man.SupportedVersions()); reconnect {
		m.rebuildProtocolCaches()
	}
}

// legacyToolsMaxAgeFor returns the server's legacyToolsMaxAge override, or the
// broker default when it is unset or invalid.
func (m *mcpBrokerImpl) legacyToolsMaxAgeFor(ctx context.Context, mcpServer *config.MCPServer) time.Duration {
	if mcpServer.LegacyToolsMaxAge == "" {
		return m.legacyToolsMaxAge
	}
	maxAge, err := time.ParseDuration(mcpServer.LegacyToolsMaxAge)
	if err != nil || maxAge <= 0 {
		m.logger.WarnContext(ctx, "ignoring invalid legacyToolsMaxAge, using the broker default", "mcpID", mcpServer.ID(), "value", mcpServer.LegacyToolsMaxAge)
		return m.legacyToolsMaxAge
	}
	return maxAge
}

func (m *mcpBrokerImpl) RegisteredMCPServers() map[config.UpstreamMCPID]upstream.ActiveMCPServer {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()
	return m.mcpServers
}

func (m *mcpBrokerImpl) DiscoveredProtocolVersions() map[string][]string {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()
	out := make(map[string][]string, len(m.mcpServers))
	for _, srv := range m.mcpServers {
		if !srv.IsEnabled() {
			continue
		}
		if versions := srv.SupportedVersions(); len(versions) > 0 {
			out[srv.Config().Name] = versions
		}
	}
	return out
}

func (m *mcpBrokerImpl) GetVirtualServerByHeader(namespaceName string) (config.VirtualServer, error) {
	m.vsLock.RLock()
	defer m.vsLock.RUnlock()
	if vs, ok := m.virtualServers[namespaceName]; ok {
		return *vs, nil
	}
	return config.VirtualServer{}, fmt.Errorf("virtual server %s not found", namespaceName)
}

func (m *mcpBrokerImpl) ToolAnnotations(serverID config.UpstreamMCPID, tool string) (upstream.ToolHints, bool) {
	// Avoid race with OnConfigChange()
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	up, ok := m.mcpServers[serverID]
	if !ok {
		return upstream.ToolHints{}, false
	}
	if up.GetServedManagedTool(tool) == nil {
		return upstream.ToolHints{}, false
	}
	// a served tool with no harvested hints is all-unspecified, exactly as
	// mark3labs' zero-value ToolAnnotation was
	h, _ := up.GetToolHints(tool)
	return h, true
}

// upstreamsSnapshot copies the current upstream set under one RLock so
// callers can do repeated per-tool lookups without re-locking.
func (m *mcpBrokerImpl) upstreamsSnapshot() []upstream.ActiveMCPServer {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()
	ups := make([]upstream.ActiveMCPServer, 0, len(m.mcpServers))
	for _, up := range m.mcpServers {
		ups = append(ups, up)
	}
	return ups
}

// GetServerInfo implements MCPBroker by providing a lookup of the server that implements a tool.
func (m *mcpBrokerImpl) GetServerInfo(tool string) (*config.MCPServer, error) {
	// Avoid race with OnConfigChange()
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	for _, upstream := range m.mcpServers {
		t := upstream.GetServedManagedTool(tool)
		if t != nil {
			m.logger.Debug("found matching server",
				"toolName", tool,
				"serverPrefix", upstream.Config().Prefix,
				"serverName", upstream.MCPName())
			retval := upstream.Config()
			return &retval, nil
		}
	}

	// userSpecificList servers don't cache tools, so match by longest prefix
	var bestMatch config.MCPServer
	var found bool
	for _, upstream := range m.mcpServers {
		cfg := upstream.Config()
		if cfg.UserSpecificList && cfg.Prefix != "" && strings.HasPrefix(tool, cfg.Prefix) {
			if !found || len(cfg.Prefix) > len(bestMatch.Prefix) {
				bestMatch = cfg
				found = true
			}
		}
	}
	if found {
		m.logger.Debug("matched user-specific server by prefix",
			"toolName", tool,
			"serverPrefix", bestMatch.Prefix,
			"serverName", bestMatch.Name)
		return &bestMatch, nil
	}

	return nil, fmt.Errorf("tool name %q doesn't match any configured server", tool)
}

// GetServerInfoByPrompt implements MCPBroker by providing a lookup of the server that implements a prompt.
func (m *mcpBrokerImpl) GetServerInfoByPrompt(prompt string) (*config.MCPServer, error) {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	for _, upstream := range m.mcpServers {
		p := upstream.GetServedManagedPrompt(prompt)
		if p != nil {
			cfg := upstream.Config()
			m.logger.Debug("found matching server for prompt",
				"promptName", prompt,
				"serverPrefix", cfg.Prefix,
				"serverName", upstream.MCPName())
			retval := cfg
			return &retval, nil
		}
	}

	return nil, fmt.Errorf("prompt name %q doesn't match any configured server", prompt)
}

// GetServerInfoByResource implements MCPBroker by resolving the server that
// owns a prefixed resource URI. Resources are never cached (see
// FetchResources), so unlike GetServerInfo/GetServerInfoByPrompt there is no
// exact-name lookup to try first: matching is by longest prefix on the URI's
// authority segment alone, same approach GetServerInfo uses for
// userSpecificList tools.
// Only ui:// URIs can be resolved; non-ui:// URIs are returned by FetchResources
// unrewritten and will always produce an error here.
func (m *mcpBrokerImpl) GetServerInfoByResource(uri string) (*config.MCPServer, error) {
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	authority := routing.ResourceAuthority(uri)

	var bestMatch config.MCPServer
	var found bool
	for _, upstream := range m.mcpServers {
		cfg := upstream.Config()
		if cfg.Prefix != "" && strings.HasPrefix(authority, routing.EnsureSeparator(cfg.Prefix)) {
			if !found || len(cfg.Prefix) > len(bestMatch.Prefix) {
				bestMatch = cfg
				found = true
			}
		}
	}
	if found {
		m.logger.Debug("matched server by resource prefix",
			"uri", uri,
			"serverPrefix", bestMatch.Prefix,
			"serverName", bestMatch.Name)
		return &bestMatch, nil
	}

	return nil, fmt.Errorf("resource uri %q doesn't match any configured server", uri)
}

// IsBrokerToolName returns true if the given tool name belongs to a broker-internal
// meta-tool. The router uses this to decide whether to pass a tools/call through
// to the broker instead of looking for an upstream server.
func (m *mcpBrokerImpl) IsBrokerToolName(name string) bool {
	if m.tagsToolsRegistered.Load() && (name == listTagsName || name == filterToolsByTagsName) {
		return true
	}
	if !m.discovery.enabled {
		return false
	}
	return name == discoverToolsName || name == selectToolsName
}

func (m *mcpBrokerImpl) Shutdown(_ context.Context) error {
	// Avoid race with OnConfigChange()
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	for _, mcpServer := range m.mcpServers {
		if mcpServer != nil {
			mcpServer.Stop()
		}
	}
	if m.scopeStore != nil {
		m.scopeStore.stop()
	}
	m.drainUserSessionPool()
	return nil
}

// MCPServer is a listening MCP server that federates the endpoints
func (m *mcpBrokerImpl) MCPServer() *mcp.Server {
	return m.gatewayServer.MCPServer()
}

// HandleStatusRequest handles HTTP status endpoint requests
func (m *mcpBrokerImpl) HandleStatusRequest(w http.ResponseWriter, r *http.Request) {
	handler := NewStatusHandler(m, *m.logger)
	handler.ServeHTTP(w, r)
}

// ValidateAllServers performs comprehensive validation of all registered servers and returns status
func (m *mcpBrokerImpl) ValidateAllServers() StatusResponse {
	// The race is with len(m.mcpServers), which is not thread-safe in Go
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()

	scopedSessions := 0
	if m.scopeStore != nil {
		scopedSessions = m.scopeStore.size()
	}

	response := StatusResponse{
		Servers:          make([]upstream.ServerValidationStatus, 0),
		OverallValid:     true,
		TotalServers:     len(m.mcpServers),
		HealthyServers:   0,
		UnHealthyServers: 0,
		ToolConflicts:    0,
		ScopedSessions:   scopedSessions,
		Timestamp:        time.Now(),
	}

	m.logger.Debug("ValidateAllServers: checking servers", "# servers", len(m.mcpServers))

	// access m.mcpServers directly; RLock is already held.
	// Calling RegisteredMCPServers() here would attempt a second RLock on the same
	// goroutine. Go's sync.RWMutex blocks new readers when a writer is waiting, so a
	// concurrent OnConfigChange() Lock() causes both goroutines to deadlock.
	for _, upstream := range m.mcpServers {
		status := upstream.GetStatus()
		response.Servers = append(response.Servers, status)

		if !status.Ready {
			response.UnHealthyServers++
			response.OverallValid = false
		} else {
			response.HealthyServers++
		}
	}

	m.logger.Info("Server validation completed",
		"totalServers", response.TotalServers,
		"healthyServers", response.HealthyServers,
		"unhealthyServers", response.UnHealthyServers,
		"overallValid", response.OverallValid)

	return response
}

// FetchResources populates result with resources fetched live from every
// upstream that supports them. Unlike tools/prompts, nothing is
// pre-registered on the gateway server, so this builds the entire result
// from scratch on every call rather than augmenting/filtering an existing
// one. Upstreams are fanned out concurrently (mirroring
// FetchUserSpecificTools in user_specific_tools.go): one goroutine per
// upstream, each with its own timeout, so one slow or down server doesn't
// add its latency to every other server's contribution. A failing upstream
// is logged and excluded; it never fails the overall request.
func (m *mcpBrokerImpl) FetchResources(ctx context.Context, result *mcp.ListResourcesResult) {
	m.mcpLock.RLock()
	servers := make([]upstream.ActiveMCPServer, 0, len(m.mcpServers))
	for _, srv := range m.mcpServers {
		servers = append(servers, srv)
	}
	m.mcpLock.RUnlock()

	ctx, span := brokerTracer().Start(ctx, "broker.resources.fetch-all",
		trace.WithAttributes(
			attribute.Int("mcp.resources.server_count", len(servers)),
		),
	)
	defer span.End()

	var mu sync.Mutex
	allResources := make([]*mcp.Resource, 0)

	g, gCtx := errgroup.WithContext(ctx)
	for _, srv := range servers {
		cfg := srv.Config()

		if !srv.SupportsResources() {
			continue
		}
		if cfg.Prefix == "" {
			m.logger.Debug("skipping resources/list for server with no prefix", "server", srv.MCPName())
			continue
		}
		if !resourcePrefixAllowlist.MatchString(cfg.Prefix) {
			m.logger.Error("skipping resources/list for server with invalid prefix", "server", srv.MCPName(), "prefix", cfg.Prefix)
			continue
		}

		g.Go(func() error {
			resources, err := m.fetchResourcesFromServer(gCtx, srv, cfg.Prefix)
			if err != nil {
				m.logger.Error("failed to fetch resources", "server", srv.MCPName(), "error", err)
				return nil // graceful degradation: log and exclude, don't fail the request
			}
			mu.Lock()
			allResources = append(allResources, resources...)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()

	span.SetAttributes(attribute.Int("mcp.resources.resources_fetched", len(allResources)))
	result.Resources = allResources
}

// fetchResourcesFromServer fetches and prefix-rewrites one upstream's
// resource list, bounded by userSpecificFetchTimeout (the broker's existing
// per-upstream fetch timeout, shared with FetchUserSpecificTools).
func (m *mcpBrokerImpl) fetchResourcesFromServer(ctx context.Context, srv upstream.ActiveMCPServer, prefix string) ([]*mcp.Resource, error) {
	ctx, span := brokerTracer().Start(ctx, "broker.resources.fetch-server",
		trace.WithAttributes(
			attribute.String("mcp.server.name", srv.MCPName()),
		),
	)
	defer span.End()

	fetchCtx, cancel := context.WithTimeout(ctx, m.userSpecificFetchTimeout)
	defer cancel()

	result, err := srv.ListResources(fetchCtx)
	if err != nil {
		mcpotel.SpanError(span, err, err.Error())
		return nil, err
	}
	if result == nil {
		return nil, nil
	}

	if result.NextCursor != "" {
		m.logger.Debug("upstream resources/list response is paginated, only the first page is returned",
			"server", srv.MCPName(), "nextCursor", result.NextCursor)
	}

	out := make([]*mcp.Resource, 0, len(result.Resources))
	for _, r := range result.Resources {
		if r == nil {
			out = append(out, nil)
			continue
		}
		copied := *r
		copied.URI, _ = routing.InjectResourcePrefix(r.URI, prefix)
		out = append(out, &copied)
	}

	span.SetAttributes(attribute.Int("mcp.resources.resources_count", len(out)))
	return out, nil
}

// IsReady reports whether the broker has applied its initial config snapshot.
func (m *mcpBrokerImpl) IsReady() bool {
	return m.initialConfigApplied.Load()
}

// serverProtocolVersions returns the protocol versions the given upstream
// supports, lazily populating the cache from the manager on first access.
// Returns nil if the server is unknown or has not reported versions yet.
// Must NOT be called while holding mcpLock; use serverProtocolVersionsLocked.
func (m *mcpBrokerImpl) serverProtocolVersions(id config.UpstreamMCPID) []string {
	if val, ok := m.serverVersions.Load(id); ok {
		if versions, ok := val.([]string); ok {
			return versions
		}
	}
	m.mcpLock.RLock()
	defer m.mcpLock.RUnlock()
	return m.serverProtocolVersionsLocked(id)
}

// serverProtocolVersionsLocked is serverProtocolVersions for callers that
// already hold mcpLock (read or write). Holding it until the versions are
// stored keeps a concurrent deregistration from being undone.
func (m *mcpBrokerImpl) serverProtocolVersionsLocked(id config.UpstreamMCPID) []string {
	if val, ok := m.serverVersions.Load(id); ok {
		if versions, ok := val.([]string); ok {
			return versions
		}
	}
	mgr, found := m.mcpServers[id]
	if !found {
		return nil
	}
	versions := mgr.SupportedVersions()
	if versions == nil {
		return nil
	}
	// keep a value a concurrent reconnect just stored
	if val, loaded := m.serverVersions.LoadOrStore(id, versions); loaded {
		if current, ok := val.([]string); ok {
			return current
		}
	}
	return versions
}

// ServerSupportsVersion returns true if the given upstream server supports the specified protocol version.
// Returns false if the server is not found or version info is unavailable. Lazily populates the cache
// from the manager on first access.
func (m *mcpBrokerImpl) ServerSupportsVersion(id config.UpstreamMCPID, version string) bool {
	return slices.Contains(m.serverProtocolVersions(id), version)
}
