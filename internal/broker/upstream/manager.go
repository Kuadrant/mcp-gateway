/*
Package upstream is a package for managing upstream MCP servers
*/
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Kuadrant/mcp-gateway/internal/config"
	mcpotel "github.com/Kuadrant/mcp-gateway/internal/otel"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const (
	notificationToolsListChanged   = "notifications/tools/list_changed"
	notificationPromptsListChanged = "notifications/prompts/list_changed"
	// GatewayServerID is the meta key stamped on every tool and prompt to
	// identify which upstream server owns it.
	GatewayServerID = "kuadrant/id"

	// expectedProtocolVersion is the version the broker proposes in its
	// legacy initialize to upstreams (the SDK client's fallback proposal),
	// reported as /status expectedVersion exactly as mark3labs' constant
	// was. drift on SDK bumps is caught by TestExpectedVersionMatchesSDKProposal.
	expectedProtocolVersion = protocol.Version2025
)

type eventType int

const (
	eventTypeTimer eventType = iota
	eventTypeToolNotification
	eventTypePromptNotification
)

// ServerValidationStatus contains the validation results for an upstream MCP server
type ServerValidationStatus struct {
	ID                    string              `json:"id"`
	Name                  string              `json:"name"`
	LastValidated         time.Time           `json:"lastValidated"`
	Message               string              `json:"message"`
	Ready                 bool                `json:"ready"`
	TotalTools            int                 `json:"totalTools"`
	TotalPrompts          int                 `json:"totalPrompts"`
	InvalidTools          int                 `json:"invalidTools"`
	InvalidToolList       []InvalidToolInfo   `json:"invalidToolList,omitempty"`
	InvalidPrompts        int                 `json:"invalidPrompts"`
	InvalidPromptList     []InvalidPromptInfo `json:"invalidPromptList,omitempty"`
	ProtocolValidation    ProtocolValidation  `json:"protocolValidation"`
	SupportedVersions     []string            `json:"supportedVersions,omitempty"`
	UsesStatelessProtocol bool                `json:"usesStatelessProtocol"`
	TickerInterval        string              `json:"tickerInterval"`
	ConsecutiveFailures   int                 `json:"consecutiveFailures"`
}

// ProtocolValidation reports the MCP protocol version negotiated with the upstream.
// supportedVersion is the version the upstream replied with during initialize;
// expectedVersion is the version the broker proposed (always the latest the broker knows).
type ProtocolValidation struct {
	IsValid          bool   `json:"isValid"`
	SupportedVersion string `json:"supportedVersion"`
	ExpectedVersion  string `json:"expectedVersion"`
}

// MCP defines the interface for the manager to interact with an MCP server
type MCP interface {
	GetName() string
	SupportsToolsListChanged() bool
	GetConfig() config.MCPServer
	ID() config.UpstreamMCPID
	GetPrefix() string
	Connect(context.Context, func()) error
	Disconnect() error
	ListTools(context.Context) (*mcp.ListToolsResult, error)
	ListPrompts(context.Context) (*mcp.ListPromptsResult, error)
	SupportsPrompts() bool
	SupportsPromptsListChanged() bool
	ListResources(context.Context) (*mcp.ListResourcesResult, error)
	SupportsResources() bool
	OnNotification(func(method string))
	OnConnectionLost(func(err error))
	Ping(context.Context) error
	// IsEnabled returns true if the server should be connected to and have its tools registered.
	IsEnabled() bool
	// ProtocolInfo returns the initialize result (including the negotiated protocol version), or nil if not yet connected.
	ProtocolInfo() *mcp.InitializeResult
	// GetToolHints returns raw annotation hints for a served (prefixed) tool name.
	GetToolHints(served string) (ToolHints, bool)
	// SupportedVersions returns all protocol versions this upstream supports, or nil if not connected.
	SupportedVersions() []string
	// SupportsVersion returns true if this upstream supports the given protocol version.
	SupportsVersion(v string) bool
	// ToolsCacheMetadata returns cache metadata from the last tools/list response.
	ToolsCacheMetadata() CacheMetadata
	// PromptsCacheMetadata returns cache metadata from the last prompts/list response.
	PromptsCacheMetadata() CacheMetadata
	// UsesStatelessProtocol returns true if the upstream negotiated 2026-07-28 or
	// later, or issued no Mcp-Session-Id (stateless transport on a 2025 revision).
	UsesStatelessProtocol() bool
}

// ActiveMCPServer is the handle returned by Start. It exposes read-only
// queries and a Stop method that cleanly shuts down the event loop.
type ActiveMCPServer interface {
	Stop()
	MCPName() string
	GetStatus() ServerValidationStatus
	GetManagedTools() []mcp.Tool
	GetServedManagedTool(toolName string) *mcp.Tool
	GetToolHints(toolName string) (ToolHints, bool)
	GetManagedPrompts() []mcp.Prompt
	GetServedManagedPrompt(promptName string) *mcp.Prompt
	Config() config.MCPServer
	IsEnabled() bool
	SupportedVersions() []string
	SupportsVersion(v string) bool
	ToolsCacheMetadata() CacheMetadata
	PromptsCacheMetadata() CacheMetadata
	// SupportsResources and ListResources are live pass-throughs, not cached
	// reads: resources are never pre-registered (see broker.FetchResources), so
	// there is nothing for manage() to populate ahead of time.
	SupportsResources() bool
	ListResources(ctx context.Context) (*mcp.ListResourcesResult, error)
}

// GatewayTool pairs a tool definition with the handler the gateway
// registers for it.
type GatewayTool struct {
	Tool    mcp.Tool
	Handler mcp.ToolHandler
}

// GatewayPrompt pairs a prompt definition with the handler the gateway
// registers for it.
type GatewayPrompt struct {
	Prompt  mcp.Prompt
	Handler mcp.PromptHandler
}

// ToolsAdderDeleter defines the interface for interacting with the gateway directly
type ToolsAdderDeleter interface {
	AddTools(tools ...GatewayTool)
	DeleteTools(tools ...string)
	ListTools() map[string]*GatewayTool
	NotifyMetadataChanged()
}

// PromptsAdderDeleter defines the interface for managing prompts on the gateway server
type PromptsAdderDeleter interface {
	AddPrompts(prompts ...GatewayPrompt)
	DeletePrompts(names ...string)
	ListPrompts() map[string]*GatewayPrompt
}

// NewToolResultError creates a CallToolResult with the error flag set
func NewToolResultError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}

// NewToolResultText creates a CallToolResult with text content
func NewToolResultText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

// NoopToolHandler is a placeholder handler for pass-through tools
func NoopToolHandler(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return NewToolResultError("Kagenti MCP Broker doesn't forward tool calls"), nil
}

// NoopPromptHandler is a placeholder handler for pass-through prompts
func NoopPromptHandler(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	return &mcp.GetPromptResult{}, nil
}

type healthTicker interface {
	Chan() <-chan time.Time
	Reset(time.Duration)
	Stop()
}

type realHealthTicker struct {
	*time.Ticker
}

func (ticker *realHealthTicker) Chan() <-chan time.Time {
	return ticker.C
}

// MCPManager manages a single backend MCPServer for the broker. It does not act on behalf of clients. It is the only thing that should be connecting to the MCP Server for the broker. It handles tools updates, disconnection, notifications, liveness checks and updating the status for the MCP server. It is responsible for adding and removing tools to the broker. It is intended to be long lived and have 1:1 relationship with a backend MCP server.
type MCPManager struct {
	mcp MCP
	// ticker allows for us to continue to probe and retry the backend
	ticker healthTicker
	// tickerInterval is the interval between backend health checks
	tickerInterval time.Duration
	jitter         func(time.Duration, float64) time.Duration
	// configuredInterval is the normalized interval from construction,
	// restored when an upstream stops negotiating 2026
	configuredInterval time.Duration
	// backoff is used to calculate the next interval on failure
	backoff wait.Backoff
	// baseBackoff stores the initial backoff configuration for resets
	baseBackoff   wait.Backoff
	gatewayServer ToolsAdderDeleter
	// serverTools is an internal copy that contains the managed MCP's tools with prefixed names. It is these that are externally available via the gateway
	serverTools []GatewayTool
	// tools is the original set from MCP server with no prefix
	tools          []mcp.Tool
	toolsMap       map[string]*mcp.Tool
	servedToolsMap map[string]*mcp.Tool
	// statefulOutputSchemas maps served tool names to the outputSchema the
	// upstream advertises on a 2025 session (nil value: listed without one).
	// only populated for upstreams whose discovery session negotiated
	// 2026-07-28 or later but which also serve the stateful (2025) route; a
	// nil map means unknown.
	statefulOutputSchemas map[string]any
	// legacyListed records whether the last tools fetch needed the 2025
	// listing, so a change in either direction rebuilds the stateful cache.
	legacyListed bool
	// legacyMaxAge bounds how long a 2025 listing is served before it is
	// listed again. legacyNextListing is when that is due, or when to retry
	// after a failed listing (legacyBackoff). newSession is set when Connect
	// opens a new upstream session, whose 2025 definitions may differ from the
	// last listing (e.g. an upgraded upstream). only touched from the manage loop.
	legacyMaxAge      time.Duration
	legacyNextListing time.Time
	legacyBackoff     wait.Backoff
	newSession        bool
	now               func() time.Time

	promptsServer PromptsAdderDeleter
	// serverPrompts is an internal copy with prefixed names
	serverPrompts []GatewayPrompt
	// prompts is the original set from MCP server with no prefix
	prompts          []mcp.Prompt
	promptsMap       map[string]*mcp.Prompt
	servedPromptsMap map[string]*mcp.Prompt

	// toolsLock protects tools, serverTools, prompts, serverPrompts
	toolsLock sync.RWMutex

	logger *slog.Logger

	// metrics instruments — created once at construction, recorded per manage() cycle
	discoveryTotal     metric.Int64Counter
	discoveryDuration  metric.Float64Histogram
	toolsDiscovered    metric.Int64Gauge
	connectionFailures metric.Int64Counter
	toolsListBytes     metric.Int64Gauge

	// invalidToolPolicy controls behavior when upstream tools have invalid schemas
	invalidToolPolicy InvalidToolPolicy

	// onConnect is called after a successful upstream connection when the
	// detected protocol versions change. the broker uses this to refresh the
	// routing table (e.g. userSpecificList servers that don't add tools to
	// the gateway server and therefore never trigger onTableChange).
	onConnect    func()
	lastVersions []string

	// toolEvents, promptEvents, and reconnectEvents funnel notifications into
	// the Start() loop. Separate channels with buffer of 1 each ensure one
	// event type cannot block another while still coalescing rapid same-type
	// notifications.
	toolEvents      chan struct{}
	promptEvents    chan struct{}
	reconnectEvents chan struct{}
	done            chan struct{} // closed when the event loop exits
	status          ServerValidationStatus

	// consecutiveFailures counts connect and ping failures, and tools/list
	// calls that got no answer, since the last healthy pass. only touched
	// from the event loop goroutine.
	consecutiveFailures int

	// ttlPolling is set once the poll interval is derived from 2026 TTL hints,
	// enabling jitter on healthy polls. only touched from the event loop goroutine.
	ttlPolling bool
}

// DefaultTickerInterval is the default interval for backend health checks
const DefaultTickerInterval = time.Minute * 1

// ttlPollJitter is the max upward jitter factor applied to TTL-driven polls,
// as the 2026-07-28 caching spec requires polling clients to jitter.
const ttlPollJitter = 0.1

// maxTTLInterval leaves ample room for upward jitter before duration overflow.
const maxTTLInterval = time.Duration(1<<62 - 1)

// maxConsecutiveFailures is the number of consecutive connect/ping failures
// tolerated before cached tools and prompts are dropped from the gateway.
// tool calls route directly to the backend via envoy, so serving a cached
// list through a transient upstream blip is no worse than the staleness
// already allowed between health ticks, and avoids client-visible churn.
const maxConsecutiveFailures = 3

// NewUpstreamMCPManager creates a new MCPManager for managing a single upstream MCP server.
// The addTools and removeTools callbacks are used to update the gateway's tool registry.
// The tickerInterval controls how often the manager checks backend health (use 0 for default).
func NewUpstreamMCPManager(upstream MCP, gatewayServer ToolsAdderDeleter, promptsServer PromptsAdderDeleter, logger *slog.Logger, tickerInterval time.Duration, policy InvalidToolPolicy) (*MCPManager, error) {
	if gatewayServer == nil {
		return nil, fmt.Errorf("gateway server is required for upstream MCP manager")
	}
	if tickerInterval <= 0 {
		tickerInterval = DefaultTickerInterval
	}

	bo := wait.Backoff{
		Duration: 1 * time.Second,
		Factor:   2,
		Jitter:   0.1,
		Steps:    10, // effectively unlimited if we cap it
		Cap:      tickerInterval,
	}

	meter := otel.GetMeterProvider().Meter("mcp-broker")

	discoveryTotal, err := meter.Int64Counter("mcp_broker_discovery",
		metric.WithDescription("number of discovery attempts per upstream server"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create mcp_broker_discovery: %w", err)
	}

	discoveryDuration, err := meter.Float64Histogram("mcp_broker_discovery_duration_seconds",
		metric.WithDescription("time taken for tools/list calls during discovery"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create mcp_broker_discovery_duration_seconds: %w", err)
	}

	toolsDiscovered, err := meter.Int64Gauge("mcp_broker_tools_discovered",
		metric.WithDescription("current number of tools discovered per upstream server"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create mcp_broker_tools_discovered: %w", err)
	}

	connectionFailures, err := meter.Int64Counter("mcp_broker_upstream_connection_failures",
		metric.WithDescription("number of upstream connection failures"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create mcp_broker_upstream_connection_failures: %w", err)
	}

	toolsListBytes, err := meter.Int64Gauge("mcp_broker_tools_list_response_bytes",
		metric.WithDescription("serialized size in bytes of the validated tool list per upstream server"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create mcp_broker_tools_list_response_bytes: %w", err)
	}

	return &MCPManager{
		mcp:                upstream,
		gatewayServer:      gatewayServer,
		promptsServer:      promptsServer,
		tickerInterval:     tickerInterval,
		configuredInterval: tickerInterval,
		ticker:             &realHealthTicker{time.NewTicker(tickerInterval)},
		jitter:             wait.Jitter,
		backoff:            bo,
		baseBackoff:        bo,
		logger:             logger,
		invalidToolPolicy:  policy,
		toolEvents:         make(chan struct{}, 1),
		promptEvents:       make(chan struct{}, 1),
		reconnectEvents:    make(chan struct{}, 1),
		done:               make(chan struct{}),
		toolsMap:           map[string]*mcp.Tool{},
		servedToolsMap:     map[string]*mcp.Tool{},
		serverTools:        []GatewayTool{},
		promptsMap:         map[string]*mcp.Prompt{},
		servedPromptsMap:   map[string]*mcp.Prompt{},
		serverPrompts:      []GatewayPrompt{},
		discoveryTotal:     discoveryTotal,
		discoveryDuration:  discoveryDuration,
		toolsDiscovered:    toolsDiscovered,
		connectionFailures: connectionFailures,
		toolsListBytes:     toolsListBytes,
		legacyMaxAge:       DefaultLegacyToolsMaxAge,
		legacyBackoff:      newLegacyBackoff(tickerInterval, DefaultLegacyToolsMaxAge),
		now:                time.Now,
	}, nil
}

// SetLegacyToolsMaxAge sets how long a 2025 listing is served before it is
// listed again (use 0 for default). Must be called before Start.
func (man *MCPManager) SetLegacyToolsMaxAge(maxAge time.Duration) {
	if maxAge <= 0 {
		maxAge = DefaultLegacyToolsMaxAge
	}
	man.legacyMaxAge = maxAge
	man.legacyBackoff = newLegacyBackoff(man.configuredInterval, maxAge)
}

// SetOnConnect registers a callback invoked after a successful upstream connection.
func (man *MCPManager) SetOnConnect(fn func()) {
	man.onConnect = fn
}

// MCPName returns the name of the upstream MCP server being managed
func (man *MCPManager) MCPName() string {
	return man.mcp.GetName()
}

// Start launches the event loop in a background goroutine and returns an
// ActiveMCPServer handle. The cancel func is captured inside the returned
// wrapper so there is no shared mutable state between Start and Stop.
func (man *MCPManager) Start(ctx context.Context) ActiveMCPServer {
	ctx, cancel := context.WithCancel(ctx)
	man.ticker.Reset(man.tickerInterval)

	go func() {
		man.manage(ctx, eventTypeTimer)
		for {
			select {
			case <-ctx.Done():
				man.ticker.Stop()
				if err := man.mcp.Disconnect(); err != nil {
					man.logger.Error("failed to disconnect during stop", "upstream mcp server", man.mcp.ID(), "error", err)
				}
				man.removeAllPrompts()
				man.removeAllTools()

				close(man.done)
				man.logger.Debug("manager stopped", "upstream mcp server", man.mcp.ID())
				return
			case <-man.ticker.Chan():
				man.logger.DebugContext(ctx, "health check tick", "upstream mcp server", man.mcp.ID())
				man.manage(ctx, eventTypeTimer)
			case <-man.toolEvents:
				man.logger.DebugContext(ctx, "received tool notification", "upstream mcp server", man.mcp.ID())
				man.manage(ctx, eventTypeToolNotification)
			case <-man.promptEvents:
				man.logger.DebugContext(ctx, "received prompt notification", "upstream mcp server", man.mcp.ID())
				man.manage(ctx, eventTypePromptNotification)
			case <-man.reconnectEvents:
				man.logger.Info("reconnecting after connection loss", "upstream mcp server", man.mcp.ID())
				man.manage(ctx, eventTypeTimer)
			}
		}
	}()

	return &activeMCP{manager: man, cancel: cancel}
}

// activeMCP implements ActiveMCPServer. It holds the cancel func returned by
// context.WithCancel so that Stop can shut down the event loop without any
// shared mutable field on MCPManager.
type activeMCP struct {
	manager *MCPManager
	cancel  context.CancelFunc
}

func (a *activeMCP) Stop()                             { a.cancel(); <-a.manager.done }
func (a *activeMCP) MCPName() string                   { return a.manager.MCPName() }
func (a *activeMCP) GetStatus() ServerValidationStatus { return a.manager.GetStatus() }
func (a *activeMCP) GetManagedTools() []mcp.Tool       { return a.manager.GetManagedTools() }
func (a *activeMCP) GetServedManagedTool(t string) *mcp.Tool {
	return a.manager.GetServedManagedTool(t)
}

func (a *activeMCP) GetToolHints(t string) (ToolHints, bool) {
	return a.manager.mcp.GetToolHints(t)
}
func (a *activeMCP) GetManagedPrompts() []mcp.Prompt { return a.manager.GetManagedPrompts() }
func (a *activeMCP) GetServedManagedPrompt(p string) *mcp.Prompt {
	return a.manager.GetServedManagedPrompt(p)
}
func (a *activeMCP) Config() config.MCPServer            { return a.manager.mcp.GetConfig() }
func (a *activeMCP) IsEnabled() bool                     { return a.manager.mcp.IsEnabled() }
func (a *activeMCP) SupportedVersions() []string         { return a.manager.mcp.SupportedVersions() }
func (a *activeMCP) SupportsVersion(v string) bool       { return a.manager.mcp.SupportsVersion(v) }
func (a *activeMCP) ToolsCacheMetadata() CacheMetadata   { return a.manager.mcp.ToolsCacheMetadata() }
func (a *activeMCP) PromptsCacheMetadata() CacheMetadata { return a.manager.mcp.PromptsCacheMetadata() }
func (a *activeMCP) SupportsResources() bool             { return a.manager.SupportsResources() }
func (a *activeMCP) ListResources(ctx context.Context) (*mcp.ListResourcesResult, error) {
	return a.manager.ListResources(ctx)
}

// StatefulOutputSchema exposes the upstream's 2025-session outputSchema for a
// served tool (see MCPManager.StatefulOutputSchema).
func (a *activeMCP) StatefulOutputSchema(served string) (any, bool) {
	return a.manager.StatefulOutputSchema(served)
}

// NegotiatedProtocolVersion returns the protocol version negotiated by the
// discovery session, or "" before the first successful connect.
func (a *activeMCP) NegotiatedProtocolVersion() string {
	if info := a.manager.mcp.ProtocolInfo(); info != nil {
		return info.ProtocolVersion
	}
	return ""
}

func (man *MCPManager) registerCallbacks() func() {
	man.logger.Debug("registering callbacks", "upstream mcp server", man.mcp.ID())
	// the notification handler registers before Connect so it is wired into
	// the client ahead of the session handshake; nothing sent immediately
	// after connect can slip past it
	man.mcp.OnNotification(func(method string) {
		switch method {
		case notificationToolsListChanged:
			man.logger.Debug("received notification", "upstream mcp server", man.mcp.ID(), "notification", method)
			select {
			case man.toolEvents <- struct{}{}:
			default:
			}
		case notificationPromptsListChanged:
			man.logger.Debug("received notification", "upstream mcp server", man.mcp.ID(), "notification", method)
			select {
			case man.promptEvents <- struct{}{}:
			default:
			}
		}
	})
	return func() {
		man.newSession = true
		man.mcp.OnConnectionLost(func(err error) {
			man.logger.Warn("connection lost, clearing session for reconnect", "upstream mcp server", man.mcp.ID(), "error", err)
			_ = man.mcp.Disconnect()
			select {
			case man.reconnectEvents <- struct{}{}:
			default:
			}
		})
	}
}

// manage should be the only entry point that triggers changes to tools
// TODO this has become overly complex handling both prompts and tools independently and duplicating logic. Look to simplify and unify
func (man *MCPManager) manage(ctx context.Context, event eventType) {
	man.logger.DebugContext(ctx, "managing connection", "upstream mcp server", man.mcp.ID(), "event type", event)

	ctx, span := otel.Tracer(mcpotel.BrokerTracerName).Start(ctx, "mcp-broker.upstream-manage",
		trace.WithAttributes(
			attribute.String("component", "mcp-broker"),
			attribute.String("mcp.server", man.mcp.GetName()),
		),
	)
	defer span.End()

	// Check if the server is enabled before attempting any connection or tool registration.
	// If disabled, remove all tools and prompts, set status to not ready, and return.
	// The manager stays alive and will check again on the next ticker tick.
	if !man.mcp.IsEnabled() {
		man.logger.Debug("server is not enabled, removing tools and prompts", "upstream mcp server", man.mcp.ID())
		man.removeAllTools()
		man.removeAllPrompts()
		_ = man.mcp.Disconnect()
		man.consecutiveFailures = 0
		man.setStatus(fmt.Errorf("server is disabled"), 0, 0, nil, nil)
		return
	}

	numberOfTools := len(man.tools)
	numberOfPrompts := len(man.prompts)

	man.logger.DebugContext(ctx, "attempting to connect", "upstream mcp server", man.mcp.ID())
	if err := man.mcp.Connect(ctx, man.registerCallbacks()); err != nil {
		man.handleConnectionFailure(ctx, span, fmt.Errorf("failed to connect to upstream mcp %s : %w", man.mcp.ID(), err), numberOfTools, numberOfPrompts)
		return
	}
	// before the ping: Connect has already published the new versions, so state
	// derived from them must follow even if the ping fails
	if man.onConnect != nil {
		versions := slices.Sorted(slices.Values(man.mcp.SupportedVersions()))
		if !slices.Equal(versions, man.lastVersions) {
			man.lastVersions = versions
			man.onConnect()
		}
	}
	// there may be an active client so we also ping
	if err := man.mcp.Ping(ctx); err != nil {
		man.handleConnectionFailure(ctx, span, fmt.Errorf("upstream mcp failed to ping server %s : %w", man.mcp.ID(), err), numberOfTools, numberOfPrompts)
		return
	}
	man.logger.Info("upstream negotiated", "name", man.mcp.GetName(), "upstream", man.mcp.ID(), "supported-versions", man.mcp.SupportedVersions())

	serverAttr := attribute.String("server_name", man.mcp.GetName())

	if man.mcp.GetConfig().UserSpecificList {
		man.logger.Debug("userSpecificList server healthy, tools fetched per-user", "upstream mcp server", man.mcp.ID())
		man.status.ID = string(man.mcp.ID())
		man.status.LastValidated = time.Now()
		man.status.Name = man.MCPName()
		man.status.Ready = true
		man.status.Message = "userSpecificList server healthy, tools fetched per-user"
		man.consecutiveFailures = 0
		man.resetBackoff()
		return
	}

	var toolErr error
	var invalidTools []InvalidToolInfo
	if !man.shouldFetchTools(event) {
		man.logger.DebugContext(ctx, "not fetching tools", "event", event, "upstream mcp server", man.mcp.ID(), "waiting for notification", notificationToolsListChanged)
	} else {
		man.logger.DebugContext(ctx, "fetching tools", "upstream mcp server", man.mcp.ID())
		metaBefore := man.mcp.ToolsCacheMetadata()
		start := time.Now()
		current, fetched, err := man.getTools(ctx)
		man.discoveryDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(serverAttr))
		if err != nil {
			toolErr = fmt.Errorf("upstream mcp failed to list tools server %s : %w", man.mcp.ID(), err)
			if !upstreamAnswered(err) {
				// Ping is a no-op for a stateless upstream, so a list that got no
				// answer is the only sign that it is down (#1702)
				man.handleConnectionFailure(ctx, span, toolErr, numberOfTools, numberOfPrompts)
				return
			}
			man.recordBackendError(span, toolErr)
			man.logger.ErrorContext(ctx, "failed to list tools", "upstream mcp server", man.mcp.ID(), "error", toolErr)
		} else {
			// validate fetched tools
			validTools, invalids := ValidateTools(fetched)
			if len(invalids) > 0 {
				man.logger.ErrorContext(ctx, "invalid tools detected", "upstream mcp server", man.mcp.ID(), "invalid", len(invalids), "valid", len(validTools))
				for _, info := range invalids {
					man.logger.ErrorContext(ctx, "invalid tool", "upstream mcp server", man.mcp.ID(), "tool", info.Name, "errors", info.Errors)
				}
				invalidTools = invalids
				if man.invalidToolPolicy == InvalidToolPolicyRejectServer {
					toolErr = fmt.Errorf("upstream mcp %s rejected: %d invalid tools found", man.mcp.ID(), len(invalids))
					man.recordBackendError(span, toolErr)
					man.removeAllTools()
				} else {
					fetched = validTools
				}
			}

			if toolErr == nil {
				// always compare the tools without prefix
				toAdd, toRemove := man.diffTools(current, fetched)
				if conflictErr := man.findToolConflicts(toAdd); conflictErr != nil {
					toolErr = fmt.Errorf("upstream mcp failed to add tools to gateway %s : %w", man.mcp.ID(), conflictErr)
					man.recordBackendError(span, toolErr)
					man.logger.ErrorContext(ctx, "tool conflict detected", "upstream mcp server", man.mcp.ID(), "error", toolErr)
				} else {
					needsLegacy := man.needsLegacyListing()
					legacySchemas := man.statefulOutputSchemas
					switch {
					case !needsLegacy:
						legacySchemas = nil
						man.legacyNextListing = time.Time{}
						man.legacyBackoff = newLegacyBackoff(man.configuredInterval, man.legacyMaxAge)
					case man.legacyListingDue(event, len(toAdd) > 0 || len(toRemove) > 0):
						legacySchemas = man.fetchStatefulOutputSchemas(ctx)
					}
					man.newSession = false
					man.toolsLock.Lock()
					statefulChanged := needsLegacy != man.legacyListed ||
						!reflect.DeepEqual(man.statefulOutputSchemas, legacySchemas)
					man.statefulOutputSchemas = legacySchemas
					man.legacyListed = needsLegacy
					man.tools = fetched
					numberOfTools = len(fetched)
					man.toolsMap = make(map[string]*mcp.Tool, len(fetched))
					man.servedToolsMap = make(map[string]*mcp.Tool, len(fetched))
					for i := range fetched {
						man.toolsMap[fetched[i].Name] = &fetched[i]
						toolName := prefixedName(man.mcp.GetPrefix(), fetched[i].Name)
						man.servedToolsMap[toolName] = &fetched[i]
					}
					man.serverTools = slices.DeleteFunc(man.serverTools, func(tool GatewayTool) bool {
						return slices.Contains(toRemove, tool.Tool.Name)
					})
					man.serverTools = append(man.serverTools, toAdd...)
					man.toolsLock.Unlock()

					man.toolsDiscovered.Record(ctx, int64(len(fetched)), metric.WithAttributes(serverAttr))
					if rawBytes := marshalledToolsSize(fetched); rawBytes >= 0 {
						man.toolsListBytes.Record(ctx, rawBytes, metric.WithAttributes(serverAttr))
					}

					man.logToolChanges(ctx, current, fetched)
					if len(toRemove) > 0 {
						man.gatewayServer.DeleteTools(toRemove...)
					}
					if len(toAdd) > 0 {
						man.gatewayServer.AddTools(toAdd...)
					}
					// tool add/remove triggers onTableChange via the gateway server.
					// if tools didn't change but cache metadata did (e.g. scope
					// flipped public→private), notify explicitly so the broker
					// rebuilds freshFetchServers.
					if len(toAdd) == 0 && len(toRemove) == 0 {
						metaAfter := man.mcp.ToolsCacheMetadata()
						// so does a change in the 2025 definitions the stateful
						// protocol cache serves
						if metaBefore.TTLMs != metaAfter.TTLMs || metaBefore.CacheScope != metaAfter.CacheScope ||
							statefulChanged {
							man.gatewayServer.NotifyMetadataChanged()
						}
					}
					man.logger.DebugContext(ctx, "internal tools", "upstream mcp server", man.mcp.ID(), "total", len(man.serverTools))
				}
			}
		}
		if toolErr != nil {
			man.discoveryTotal.Add(ctx, 1, metric.WithAttributes(serverAttr, attribute.String("status", "failure")))
		} else {
			man.discoveryTotal.Add(ctx, 1, metric.WithAttributes(serverAttr, attribute.String("status", "success")))
		}
	}
	// the tools/list above got an answer (an error from the upstream still
	// means it is up). A pass that listed nothing only proves that through a
	// real ping, which a stateless upstream does not have.
	if man.shouldFetchTools(event) || !man.mcp.UsesStatelessProtocol() {
		man.consecutiveFailures = 0
	}

	var promptErr error
	var invalidPrompts []InvalidPromptInfo
	if man.promptsServer != nil && man.mcp.SupportsPrompts() && man.shouldFetchPrompts(event) {
		currentPrompts, fetchedPrompts, listErr := man.getPrompts(ctx)
		if listErr != nil {
			promptErr = fmt.Errorf("upstream mcp failed to list prompts server %s : %w", man.mcp.ID(), listErr)
			man.recordBackendError(span, promptErr)
			man.logger.ErrorContext(ctx, "failed to list prompts", "upstream mcp server", man.mcp.ID(), "error", promptErr)
		} else {
			validPrompts, invalids := ValidatePrompts(fetchedPrompts)
			if len(invalids) > 0 {
				man.logger.ErrorContext(ctx, "invalid prompts detected", "upstream mcp server", man.mcp.ID(), "invalid", len(invalids), "valid", len(validPrompts))
				for _, info := range invalids {
					man.logger.ErrorContext(ctx, "invalid prompt", "upstream mcp server", man.mcp.ID(), "prompt", info.Name, "errors", info.Errors)
				}
				invalidPrompts = invalids
				fetchedPrompts = validPrompts
			}

			toAddPrompts, toRemovePrompts := man.diffPrompts(currentPrompts, fetchedPrompts)
			if conflictErr := man.findPromptConflicts(toAddPrompts); conflictErr != nil {
				promptErr = fmt.Errorf("upstream mcp failed to add prompts to gateway %s : %w", man.mcp.ID(), conflictErr)
				man.recordBackendError(span, promptErr)
				man.logger.ErrorContext(ctx, "prompt conflict detected", "upstream mcp server", man.mcp.ID(), "error", promptErr)
			} else {
				man.toolsLock.Lock()
				man.prompts = fetchedPrompts
				numberOfPrompts = len(fetchedPrompts)
				man.promptsMap = make(map[string]*mcp.Prompt, len(fetchedPrompts))
				man.servedPromptsMap = make(map[string]*mcp.Prompt, len(fetchedPrompts))
				for i := range fetchedPrompts {
					man.promptsMap[fetchedPrompts[i].Name] = &fetchedPrompts[i]
					promptName := prefixedName(man.mcp.GetPrefix(), fetchedPrompts[i].Name)
					man.servedPromptsMap[promptName] = &fetchedPrompts[i]
				}
				man.serverPrompts = slices.DeleteFunc(man.serverPrompts, func(prompt GatewayPrompt) bool {
					return slices.Contains(toRemovePrompts, prompt.Prompt.Name)
				})
				man.serverPrompts = append(man.serverPrompts, toAddPrompts...)
				man.toolsLock.Unlock()

				man.logger.DebugContext(ctx, "updating gateway prompts", "upstream mcp server", man.mcp.ID(), "adding", len(toAddPrompts), "removing", len(toRemovePrompts))
				if len(toRemovePrompts) > 0 {
					man.promptsServer.DeletePrompts(toRemovePrompts...)
				}
				if len(toAddPrompts) > 0 {
					man.promptsServer.AddPrompts(toAddPrompts...)
				}
			}
		}
	}
	// adjust tick interval for 2026 upstreams based on upstream TTL hints.
	// polling backs up subscriptions/listen push, which can be rejected or end.
	// gated on the negotiated version, not UsesStatelessProtocol: a
	// session-less 2025 upstream sends no TTL hint, so adjusting would
	// only overwrite the configured interval with the default.
	if info := man.mcp.ProtocolInfo(); info != nil {
		if info.ProtocolVersion >= protocol.Version2026 {
			man.adjustTickerFromTTL()
		} else if man.ttlPolling {
			// upstream renegotiated below 2026: drop TTL-driven polling
			man.logger.Info("restoring configured poll interval", "upstream", man.mcp.ID(), "protocolVersion", info.ProtocolVersion, "interval", man.configuredInterval)
			man.ttlPolling = false
			man.tickerInterval = man.configuredInterval
		}
	}
	jointErr := errors.Join(toolErr, promptErr)
	man.setStatus(jointErr, numberOfTools, numberOfPrompts, invalidTools, invalidPrompts)
	if jointErr != nil {
		man.applyBackoff()
	} else {
		man.resetBackoff()
	}
}

// shouldFetchTools reports whether this event warrants a tools/list.
// list-changed pushes from the notification watcher trigger an immediate
// fetch; the timer re-list backstops them regardless of the upstream's
// listChanged capability, since the watcher stops permanently for
// upstreams without the stream and events sent while it reconnects are
// lost unless the upstream replays them.
func (man *MCPManager) shouldFetchTools(event eventType) bool {
	return event == eventTypeTimer || event == eventTypeToolNotification
}

// shouldFetchPrompts mirrors shouldFetchTools for prompts.
func (man *MCPManager) shouldFetchPrompts(event eventType) bool {
	return event == eventTypeTimer || event == eventTypePromptNotification
}

// GetStatus returns the current status of the MCP Server
// no locking is done here as it is expected to be called multiple times
func (man *MCPManager) GetStatus() ServerValidationStatus {
	return man.status
}

func (man *MCPManager) setStatus(err error, toolCount int, promptCount int, invalidTools []InvalidToolInfo, invalidPrompts []InvalidPromptInfo) {
	man.status.ID = string(man.mcp.ID())
	man.status.LastValidated = time.Now()
	man.status.Name = man.MCPName()
	man.status.InvalidTools = len(invalidTools)
	man.status.InvalidToolList = invalidTools
	man.status.InvalidPrompts = len(invalidPrompts)
	man.status.InvalidPromptList = invalidPrompts
	man.status.SupportedVersions = man.mcp.SupportedVersions()
	man.status.UsesStatelessProtocol = man.mcp.UsesStatelessProtocol()
	man.status.TickerInterval = man.tickerInterval.String()
	man.status.ConsecutiveFailures = man.consecutiveFailures
	if err != nil {
		man.status.Message = err.Error()
		man.status.Ready = false
		return
	}
	man.status.TotalTools = toolCount
	man.status.TotalPrompts = promptCount
	man.status.Ready = true
	man.status.Message = fmt.Sprintf("server added successfully. Total tools added %d. Total prompts added %d", toolCount, promptCount)
	man.status.ProtocolValidation = ProtocolValidation{ExpectedVersion: expectedProtocolVersion}
	if info := man.mcp.ProtocolInfo(); info != nil {
		man.status.ProtocolValidation.IsValid = true
		man.status.ProtocolValidation.SupportedVersion = info.ProtocolVersion
	}
}

// handleConnectionFailure records a connect/ping failure and backs off the
// retry. cached tools and prompts stay served through transient failures
// and are only dropped once the failure persists across
// maxConsecutiveFailures attempts; the session is torn down either way so
// the next attempt starts fresh.
func (man *MCPManager) handleConnectionFailure(ctx context.Context, span trace.Span, err error, numberOfTools, numberOfPrompts int) {
	man.consecutiveFailures++
	man.connectionFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("server_name", man.mcp.GetName())))
	man.discoveryTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("server_name", man.mcp.GetName()),
		attribute.String("status", "failure"),
	))
	man.recordBackendError(span, err)
	man.logger.ErrorContext(ctx, "upstream connection failure", "upstream mcp server", man.mcp.ID(), "error", err, "consecutive failures", man.consecutiveFailures)
	if man.consecutiveFailures >= maxConsecutiveFailures {
		man.logger.ErrorContext(ctx, "failure threshold reached, removing tools and prompts", "upstream mcp server", man.mcp.ID(), "threshold", maxConsecutiveFailures)
		man.removeAllTools()
		man.removeAllPrompts()
	}
	_ = man.mcp.Disconnect()
	man.setStatus(err, numberOfTools, numberOfPrompts, nil, nil)
	man.applyBackoff()
}

func (man *MCPManager) resetBackoff() {
	man.backoff = man.baseBackoff
	man.resetTicker(man.nextPollInterval())
}

// nextPollInterval returns the interval until the next healthy poll. TTL-driven
// polling of 2026 upstreams is jittered upward so many brokers polling the same
// upstream do not synchronise; the base interval stays the floor.
func (man *MCPManager) nextPollInterval() time.Duration {
	if !man.ttlPolling {
		return man.tickerInterval
	}
	return man.jitter(man.tickerInterval, ttlPollJitter)
}

func (man *MCPManager) applyBackoff() {
	duration := man.backoff.Step()
	man.logger.Debug("applying backoff", "duration", duration, "upstream mcp server", man.mcp.ID())
	man.resetTicker(duration)
}

// resetTicker re-arms the ticker and drops a tick that fired while manage
// was in flight, so the new interval applies instead of an immediate
// re-run. only called from the event loop goroutine.
func (man *MCPManager) resetTicker(d time.Duration) {
	man.ticker.Reset(d)
	select {
	case <-man.ticker.Chan():
	default:
	}
}

// adjustTickerFromTTL sets the poll interval from the shortest TTLMs hint
// across the upstream's tools/list and, when served, prompts/list responses.
// a TTL of 0 means immediately stale and wins. only applied for 2026 upstreams
// where polling backs up subscriptions/listen push. clamped between a safe maximum
// and DefaultTickerInterval minimum to avoid overflow with jitter and
// hot-looping on low TTLs.
func (man *MCPManager) adjustTickerFromTTL() {
	man.ttlPolling = true
	ttlMs := man.mcp.ToolsCacheMetadata().TTLMs
	if man.promptsServer != nil && man.mcp.SupportsPrompts() {
		ttlMs = minTTLMs(ttlMs, man.mcp.PromptsCacheMetadata().TTLMs)
	}
	ttlInterval := DefaultTickerInterval
	if ttlMs > 0 {
		if int64(ttlMs) > int64(maxTTLInterval/time.Millisecond) {
			ttlInterval = maxTTLInterval
		} else {
			ttlInterval = max(time.Duration(ttlMs)*time.Millisecond, DefaultTickerInterval)
		}
	}
	// a 2025 listing is only refreshed on a poll, so a long TTL must not
	// outlast its max age
	if man.needsLegacyListing() {
		ttlInterval = min(ttlInterval, max(man.legacyMaxAge, DefaultTickerInterval))
	}
	if ttlInterval != man.tickerInterval {
		man.logger.Info("adjusting poll interval from upstream TTL", "upstream", man.mcp.ID(), "ttlMs", ttlMs, "interval", ttlInterval)
		man.tickerInterval = ttlInterval
	}
}

func (man *MCPManager) recordBackendError(span trace.Span, err error) {
	mcpotel.SpanError(span, err, err.Error())
	span.SetAttributes(
		attribute.String("error.type", fmt.Sprintf("%T", err)),
		attribute.String("error_source", "backend"),
		attribute.String("mcp.server", man.mcp.GetName()),
	)
}

func (man *MCPManager) findToolConflicts(mcpTools []GatewayTool) error {
	gatewayServerTools := man.gatewayServer.ListTools()
	var conflictingToolNames []string
	for _, tool := range mcpTools {
		for existingToolName, existingToolInfo := range gatewayServerTools {
			existingTool := existingToolInfo.Tool
			if existingTool.Meta == nil {
				man.logger.Debug("skipping conflict check, tool meta is nil", "upstream mcp server", man.mcp.ID(), "tool", existingToolName)
				continue
			}
			existingToolID, ok := existingTool.Meta[GatewayServerID]
			if !ok {
				man.logger.Debug("skipping conflict check, tool id is missing", "upstream mcp server", man.mcp.ID(), "tool", existingToolName)
				continue
			}
			toolID, is := existingToolID.(string)
			if !is {
				man.logger.Debug("skipping conflict check, tool id is not a string", "upstream mcp server", man.mcp.ID(), "type", reflect.TypeOf(existingToolID))
				continue
			}

			if existingToolName == tool.Tool.Name && toolID != string(man.mcp.ID()) {
				man.logger.Debug("tool name conflict found", "upstream mcp server", man.mcp.ID(), "existing", existingToolName, "new", tool.Tool.Name, "conflicting server", toolID)
				conflictingToolNames = append(conflictingToolNames, tool.Tool.Name)
			}

		}
	}
	if len(conflictingToolNames) > 0 {
		return fmt.Errorf("conflicting tools discovered. conflicting tool names %v", conflictingToolNames)
	}

	return nil
}

// legacyToolLister is the optional MCP capability to list tools over a 2025
// session (see MCPServer.ListToolsLegacy).
type legacyToolLister interface {
	ListToolsLegacy(ctx context.Context) (*mcp.ListToolsResult, error)
}

// legacyListTimeout bounds the extra 2025 listing so a slow upstream cannot
// stall the manage loop.
const legacyListTimeout = 30 * time.Second

// DefaultLegacyToolsMaxAge is the default for how long a 2025 listing is
// served before it is listed again.
const DefaultLegacyToolsMaxAge = 5 * time.Minute

// newLegacyBackoff paces retries of a failed 2025 listing with jitter, capped
// at the max age (plus jitter) so a failing upstream is retried about that often.
// Listings are only attempted on the manager's poll, so retries start at the
// poll interval.
func newLegacyBackoff(pollInterval, maxAge time.Duration) wait.Backoff {
	return wait.Backoff{
		Duration: min(pollInterval, maxAge),
		Factor:   2,
		Jitter:   0.1,
		Steps:    10, // effectively unlimited if we cap it
		Cap:      maxAge,
	}
}

// legacyListingDue reports whether this tools fetch should list over 2025.
// a known listing is refreshed early when the 2026 tool set changes, on
// list_changed, or on a new upstream session, since any of these can change
// the 2025 definitions; otherwise it is refreshed once older than the max
// age. a failed listing is retried after its backoff.
func (man *MCPManager) legacyListingDue(event eventType, toolSetChanged bool) bool {
	if man.statefulOutputSchemas != nil &&
		(toolSetChanged || event == eventTypeToolNotification || man.newSession) {
		return true
	}
	return !man.now().Before(man.legacyNextListing)
}

// needsLegacyListing reports whether the upstream's catalog was listed over a
// 2026-07-28 (or later) session while it also serves the stateful (2025)
// route, so 2025 clients need the tool definitions of a 2025 session.
func (man *MCPManager) needsLegacyListing() bool {
	if _, ok := man.mcp.(legacyToolLister); !ok {
		return false
	}
	info := man.mcp.ProtocolInfo()
	if info == nil || info.ProtocolVersion < protocol.Version2026 {
		return false
	}
	return slices.ContainsFunc(man.mcp.SupportedVersions(), func(v string) bool {
		return v < protocol.Version2026
	})
}

// fetchStatefulOutputSchemas lists the upstream over a 2025 session and maps
// each served tool name to its 2025 outputSchema, and schedules the next
// listing. Returns nil on failure, so the broker falls back to dropping
// outputSchema for these tools until a retry succeeds. a schema that fails
// the output-schema checks the 2026 listing gets is omitted.
func (man *MCPManager) fetchStatefulOutputSchemas(ctx context.Context) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, legacyListTimeout)
	defer cancel()
	res, err := man.mcp.(legacyToolLister).ListToolsLegacy(ctx)
	if err != nil {
		retry := man.legacyBackoff.Step()
		man.legacyNextListing = man.now().Add(retry)
		man.logger.WarnContext(ctx, "failed to list tools over a 2025 session; 2025 clients get no outputSchema for this upstream",
			"upstream mcp server", man.mcp.ID(), "retryIn", retry, "error", err)
		return nil
	}
	man.legacyBackoff = newLegacyBackoff(man.configuredInterval, man.legacyMaxAge)
	man.legacyNextListing = man.now().Add(man.legacyMaxAge)
	schemas := make(map[string]any, len(res.Tools))
	for _, t := range res.Tools {
		if t == nil {
			continue
		}
		schema := t.OutputSchema
		if errs := ValidateOutputSchema(schema); len(errs) > 0 {
			man.logger.WarnContext(ctx, "invalid outputSchema on a 2025 session; omitted for 2025 clients",
				"upstream mcp server", man.mcp.ID(), "tool", t.Name, "errors", errs)
			schema = nil
		}
		schemas[prefixedName(man.mcp.GetPrefix(), t.Name)] = schema
	}
	return schemas
}

// StatefulOutputSchema returns the outputSchema the upstream advertises for a
// served tool on a 2025 session. known is false when no 2025 listing is
// available for this upstream (or the tool is absent from it).
func (man *MCPManager) StatefulOutputSchema(served string) (schema any, known bool) {
	man.toolsLock.RLock()
	defer man.toolsLock.RUnlock()
	if man.statefulOutputSchemas == nil {
		return nil, false
	}
	schema, known = man.statefulOutputSchemas[served]
	return schema, known
}

// the sdk's own JSON-RPC errors (jsonrpc2.ErrClientClosing, ErrServerClosing
// and ErrRejected, which it wraps around a request that got no response: EOF,
// reset, 5xx, header timeout). they are unexported, so match the whole value:
// an error the upstream sent back is decoded from the wire with its own
// message, even if it reuses one of these codes.
var sdkErrors = []jsonrpc.Error{
	{Code: -32003, Message: "client is closing"},
	{Code: -32004, Message: "server is closing"},
	{Code: -32005, Message: "rejected by transport"},
}

// upstreamAnswered reports whether err carries a JSON-RPC error the upstream
// sent back. Such an upstream is up, even when the sdk also wraps the error
// in ErrRejected for a non-2xx status; it wraps the upstream's error first, so
// errors.As finds it. Hitting MaxListPages means every page was answered.
// Anything else (connection errors, a truncated or undecodable body, a
// deadline) means the request got no answer.
//
// The sdk turns -32003 and -32004 into mcp.ErrConnectionClosed and drops the
// JSON-RPC error, whether the upstream sent it or the connection closed here,
// so an upstream answering with those codes still counts as no answer.
func upstreamAnswered(err error) bool {
	if errors.Is(err, ErrPageLimitExceeded) {
		return true
	}
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		return false
	}
	return !slices.ContainsFunc(sdkErrors, func(e jsonrpc.Error) bool {
		return e.Code == rpcErr.Code && e.Message == rpcErr.Message && len(rpcErr.Data) == 0
	})
}

// getTools return the existing, and new tools. Must only be called from the Start() event loop.
func (man *MCPManager) getTools(ctx context.Context) ([]mcp.Tool, []mcp.Tool, error) {
	tools := make([]mcp.Tool, len(man.tools))
	copy(tools, man.tools)
	res, err := man.mcp.ListTools(ctx)
	if err != nil {
		return tools, tools, fmt.Errorf("failed to get tools: %w", err)
	}
	fetched := make([]mcp.Tool, 0, len(res.Tools))
	for _, t := range res.Tools {
		if t == nil {
			man.logger.Debug("skipping nil tool from upstream", "server", man.mcp.ID())
			continue
		}
		fetched = append(fetched, *t)
	}
	return tools, fetched, nil
}

// GetManagedTools returns a copy of all tools discovered from the upstream server.
// The returned tools have their original names without the gateway prefix.
func (man *MCPManager) GetManagedTools() []mcp.Tool {
	man.toolsLock.RLock()
	result := make([]mcp.Tool, len(man.tools))
	copy(result, man.tools)
	man.toolsLock.RUnlock()
	return result
}

// GetServedManagedTool will return the tool if present that is actually being served by the gateway.
// It expects a prefixed tool if a prefix is present.
// returns the map pointer directly to avoid per-lookup alloc -- callers must not modify.
func (man *MCPManager) GetServedManagedTool(toolName string) *mcp.Tool {
	man.toolsLock.RLock()
	defer man.toolsLock.RUnlock()
	return man.servedToolsMap[toolName]
}

// SupportsResources reports whether the upstream declared resource capabilities.
func (man *MCPManager) SupportsResources() bool {
	return man.mcp.SupportsResources()
}

// ListResources fetches the upstream's current resources live. Unlike
// GetManagedTools/GetManagedPrompts, this is not a cached read: resources
// are never pre-registered, so there is no local copy to return instead.
func (man *MCPManager) ListResources(ctx context.Context) (*mcp.ListResourcesResult, error) {
	return man.mcp.ListResources(ctx)
}

// SetToolsForTesting sets the tools directly for testing purposes.
// This bypasses the normal tool discovery flow and should only be used in tests.
// TODO look to remove the need for this
func (man *MCPManager) SetToolsForTesting(tools []mcp.Tool) {
	man.toolsLock.Lock()
	defer man.toolsLock.Unlock()
	man.tools = tools
	// set a tools map for quick look up by other functions
	for i := range tools {
		man.toolsMap[tools[i].Name] = &tools[i]
		man.servedToolsMap[prefixedName(man.mcp.GetPrefix(), tools[i].Name)] = &tools[i]
	}
}

// SetStatusForTesting sets the status directly for testing purposes.
// This bypasses the normal status update flow and should only be used in tests.
func (man *MCPManager) SetStatusForTesting(status ServerValidationStatus) {
	man.status = status
}

// SetCacheMetadataForTesting sets cache metadata directly for testing.
func (man *MCPManager) SetCacheMetadataForTesting(toolsMeta, promptsMeta CacheMetadata) {
	if mcpServer, ok := man.mcp.(*MCPServer); ok {
		mcpServer.SetCacheMetadataForTesting(toolsMeta, promptsMeta)
	}
}

// NewActiveForTesting wraps a manager as an ActiveMCPServer without starting
// the event loop. Stop is a no-op. Only for use in tests that need a static
// manager with pre-seeded tools/status.
func NewActiveForTesting(man *MCPManager) ActiveMCPServer {
	return &activeMCP{manager: man, cancel: func() {}}
}

func (man *MCPManager) removeAllTools() {
	man.toolsLock.Lock()
	toolsToRemove := make([]string, 0, len(man.serverTools))
	man.logger.Debug("removing tools from gateway", "upstream mcp server", man.mcp.ID(), "total", len(man.serverTools))
	for _, tool := range man.serverTools {
		man.logger.Debug("removing tool from server ", "upstream mcp server", man.mcp.ID(), "tool", tool.Tool.Name)
		toolsToRemove = append(toolsToRemove, tool.Tool.Name)
	}
	man.serverTools = []GatewayTool{}
	man.tools = []mcp.Tool{}
	man.toolsMap = map[string]*mcp.Tool{}
	man.servedToolsMap = map[string]*mcp.Tool{}
	man.toolsLock.Unlock()
	man.toolsDiscovered.Record(context.Background(), 0, metric.WithAttributes(attribute.String("server_name", man.mcp.GetName())))
	man.toolsListBytes.Record(context.Background(), 0, metric.WithAttributes(attribute.String("server_name", man.mcp.GetName())))
	man.gatewayServer.DeleteTools(toolsToRemove...)
	man.logger.Debug("removed all tools", "upstream mcp server", man.mcp.ID(), "count", len(toolsToRemove))
}

func (man *MCPManager) removeAllPrompts() {
	if man.promptsServer == nil {
		return
	}
	man.toolsLock.Lock()
	promptsToRemove := make([]string, 0, len(man.serverPrompts))
	for _, prompt := range man.serverPrompts {
		promptsToRemove = append(promptsToRemove, prompt.Prompt.Name)
	}
	man.serverPrompts = []GatewayPrompt{}
	man.prompts = []mcp.Prompt{}
	man.promptsMap = map[string]*mcp.Prompt{}
	man.servedPromptsMap = map[string]*mcp.Prompt{}
	man.toolsLock.Unlock()
	man.promptsServer.DeletePrompts(promptsToRemove...)
}

func (man *MCPManager) toolToServerTool(newTool mcp.Tool) GatewayTool {
	newTool.Name = prefixedName(man.mcp.GetPrefix(), newTool.Name)
	newTool.Meta = mcp.Meta{
		GatewayServerID: string(man.mcp.ID()),
	}
	return GatewayTool{
		Tool:    newTool,
		Handler: NoopToolHandler,
	}
}

func (man *MCPManager) diffTools(oldTools, newTools []mcp.Tool) ([]GatewayTool, []string) {
	oldToolMap := make(map[string]mcp.Tool)
	for _, oldTool := range oldTools {
		oldToolMap[oldTool.Name] = oldTool
	}

	newToolMap := make(map[string]mcp.Tool)
	for _, newTool := range newTools {
		newToolMap[newTool.Name] = newTool
	}

	addedTools := make([]GatewayTool, 0)
	for _, newTool := range newToolMap {
		prev, ok := oldToolMap[newTool.Name]
		// add new tools, and re-add tools whose spec changed under an
		// unchanged name so the gateway serves the new description/schema
		if !ok || toolSpecChanged(&prev, &newTool) {
			addedTools = append(addedTools, man.toolToServerTool(newTool))
		}
	}

	removedTools := make([]string, 0)
	for _, oldTool := range oldToolMap {
		next, ok := newToolMap[oldTool.Name]
		// remove dropped tools, and drop the stale entry for a same-name
		// spec change before its replacement is added
		if !ok || toolSpecChanged(&oldTool, &next) {
			removedTools = append(removedTools, prefixedName(man.mcp.GetPrefix(), oldTool.Name))
		}
	}

	return addedTools, removedTools
}

// logToolChanges logs an info line per tool added, removed, or changed for auditing.
func (man *MCPManager) logToolChanges(ctx context.Context, oldTools, newTools []mcp.Tool) {
	oldByName := make(map[string]*mcp.Tool, len(oldTools))
	for i := range oldTools {
		oldByName[oldTools[i].Name] = &oldTools[i]
	}
	newByName := make(map[string]*mcp.Tool, len(newTools))
	for i := range newTools {
		newByName[newTools[i].Name] = &newTools[i]
	}

	serverID := man.mcp.ID()
	for i := range newTools {
		newTool := &newTools[i]
		prev, existed := oldByName[newTool.Name]
		switch {
		case !existed:
			man.logger.InfoContext(ctx, "upstream tool added", "upstream mcp server", serverID, "tool", newTool.Name)
		case toolSpecChanged(prev, newTool):
			man.logger.InfoContext(ctx, "upstream tool changed", "upstream mcp server", serverID, "tool", newTool.Name)
		}
	}
	for i := range oldTools {
		if _, ok := newByName[oldTools[i].Name]; !ok {
			man.logger.InfoContext(ctx, "upstream tool removed", "upstream mcp server", serverID, "tool", oldTools[i].Name)
		}
	}
}

// toolSpecChanged reports whether two tools differ in description or schema.
func toolSpecChanged(oldTool, newTool *mcp.Tool) bool {
	return oldTool.Description != newTool.Description ||
		!reflect.DeepEqual(oldTool.InputSchema, newTool.InputSchema) ||
		!reflect.DeepEqual(oldTool.OutputSchema, newTool.OutputSchema)
}

func prefixedName(prefix, tool string) string {
	if prefix == "" {
		return tool
	}
	return fmt.Sprintf("%s%s", prefix, tool)
}

func (man *MCPManager) promptToServerPrompt(newPrompt mcp.Prompt) GatewayPrompt {
	newPrompt.Name = prefixedName(man.mcp.GetPrefix(), newPrompt.Name)
	newPrompt.Meta = mcp.Meta{
		GatewayServerID: string(man.mcp.ID()),
	}
	return GatewayPrompt{
		Prompt:  newPrompt,
		Handler: NoopPromptHandler,
	}
}

func (man *MCPManager) diffPrompts(oldPrompts, newPrompts []mcp.Prompt) ([]GatewayPrompt, []string) {
	oldPromptMap := make(map[string]*mcp.Prompt, len(oldPrompts))
	for i := range oldPrompts {
		oldPromptMap[oldPrompts[i].Name] = &oldPrompts[i]
	}

	newPromptMap := make(map[string]*mcp.Prompt, len(newPrompts))
	for i := range newPrompts {
		newPromptMap[newPrompts[i].Name] = &newPrompts[i]
	}

	addedPrompts := make([]GatewayPrompt, 0)
	for _, newPrompt := range newPromptMap {
		prev, ok := oldPromptMap[newPrompt.Name]
		// add new prompts, and re-add prompts whose definition changed under
		// an unchanged name so the gateway serves the new definition
		if !ok || promptChanged(prev, newPrompt) {
			addedPrompts = append(addedPrompts, man.promptToServerPrompt(*newPrompt))
		}
	}

	removedPrompts := make([]string, 0)
	for _, oldPrompt := range oldPromptMap {
		next, ok := newPromptMap[oldPrompt.Name]
		// remove dropped prompts, and drop the stale entry for a same-name
		// definition change before its replacement is added
		if !ok || promptChanged(oldPrompt, next) {
			removedPrompts = append(removedPrompts, prefixedName(man.mcp.GetPrefix(), oldPrompt.Name))
		}
	}

	return addedPrompts, removedPrompts
}

// promptChanged reports whether a same-name prompt differs in any field the
// gateway serves. _meta is excluded: promptToServerPrompt replaces it, so a
// _meta-only change would churn without changing what clients see.
func promptChanged(oldPrompt, newPrompt *mcp.Prompt) bool {
	return oldPrompt.Description != newPrompt.Description ||
		oldPrompt.Title != newPrompt.Title ||
		!reflect.DeepEqual(oldPrompt.Arguments, newPrompt.Arguments) ||
		!reflect.DeepEqual(oldPrompt.Icons, newPrompt.Icons)
}

// getPrompts returns the existing and new prompts. Must only be called from the Start() event loop.
func (man *MCPManager) getPrompts(ctx context.Context) ([]mcp.Prompt, []mcp.Prompt, error) {
	prompts := make([]mcp.Prompt, len(man.prompts))
	copy(prompts, man.prompts)
	res, err := man.mcp.ListPrompts(ctx)
	if err != nil {
		return prompts, prompts, fmt.Errorf("failed to get prompts: %w", err)
	}
	fetched := make([]mcp.Prompt, 0, len(res.Prompts))
	for _, p := range res.Prompts {
		if p == nil {
			man.logger.Debug("skipping nil prompt from upstream", "server", man.mcp.ID())
			continue
		}
		fetched = append(fetched, *p)
	}
	return prompts, fetched, nil
}

func (man *MCPManager) findPromptConflicts(mcpPrompts []GatewayPrompt) error {
	if man.promptsServer == nil {
		return nil
	}
	gatewayServerPrompts := man.promptsServer.ListPrompts()
	var conflictingPromptNames []string
	for _, prompt := range mcpPrompts {
		for existingPromptName, existingPromptInfo := range gatewayServerPrompts {
			existingPrompt := existingPromptInfo.Prompt
			if existingPrompt.Meta == nil {
				man.logger.Debug("skipping conflict check, prompt meta is nil", "upstream mcp server", man.mcp.ID(), "prompt", existingPromptName)
				continue
			}
			existingPromptID, ok := existingPrompt.Meta[GatewayServerID]
			if !ok {
				man.logger.Debug("skipping conflict check, prompt id is missing", "upstream mcp server", man.mcp.ID(), "prompt", existingPromptName)
				continue
			}
			promptID, is := existingPromptID.(string)
			if !is {
				man.logger.Debug("skipping conflict check, prompt id is not a string", "upstream mcp server", man.mcp.ID(), "type", reflect.TypeOf(existingPromptID))
				continue
			}
			if existingPromptName == prompt.Prompt.Name && promptID != string(man.mcp.ID()) {
				conflictingPromptNames = append(conflictingPromptNames, prompt.Prompt.Name)
			}
		}
	}
	if len(conflictingPromptNames) > 0 {
		return fmt.Errorf("conflicting prompts discovered. conflicting prompt names %v", conflictingPromptNames)
	}
	return nil
}

// GetManagedPrompts returns a copy of all prompts discovered from the upstream server.
func (man *MCPManager) GetManagedPrompts() []mcp.Prompt {
	man.toolsLock.RLock()
	result := make([]mcp.Prompt, len(man.prompts))
	copy(result, man.prompts)
	man.toolsLock.RUnlock()
	return result
}

// GetServedManagedPrompt returns the prompt if present that is being served by the gateway.
func (man *MCPManager) GetServedManagedPrompt(promptName string) *mcp.Prompt {
	man.toolsLock.RLock()
	defer man.toolsLock.RUnlock()
	return man.servedPromptsMap[promptName]
}

// SetPromptsForTesting sets prompts directly for testing purposes.
func (man *MCPManager) SetPromptsForTesting(prompts []mcp.Prompt) {
	man.toolsLock.Lock()
	defer man.toolsLock.Unlock()
	man.prompts = prompts
	for i := range prompts {
		man.promptsMap[prompts[i].Name] = &prompts[i]
		man.servedPromptsMap[prefixedName(man.mcp.GetPrefix(), prompts[i].Name)] = &prompts[i]
	}
}

// marshalledToolsSize returns the JSON-serialised byte count of a tools slice,
// used as a proxy for context contribution size. returns -1 on marshal failure.
func marshalledToolsSize(tools []mcp.Tool) int64 {
	b, err := json.Marshal(tools)
	if err != nil {
		return -1
	}
	return int64(len(b))
}
