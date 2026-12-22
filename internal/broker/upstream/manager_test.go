package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestMain(m *testing.M) {
	// register noop meter so instrument creation in NewUpstreamMCPManager doesn't log warnings
	otel.SetMeterProvider(noopmetric.NewMeterProvider())
	os.Exit(m.Run())
}

// MockMCP implements the MCP interface for testing
type MockMCP struct {
	name                string
	prefix              string
	id                  config.UpstreamMCPID
	cfg                 *config.MCPServer
	connectErr          error
	pingErr             error
	tools               []mcp.Tool
	listToolsErr        error
	listToolsDelay      time.Duration
	prompts             []mcp.Prompt
	listPromptsErr      error
	resources           []mcp.Resource
	listResourcesErr    error
	protocolVersion     string
	sessionless         bool
	hasToolsCap         bool
	hasPromptsCap       bool
	hasResourcesCap     bool
	connected           atomic.Bool
	disconnectCount     atomic.Int32
	notificationHandler func(method string)
	toolsCacheMeta      CacheMetadata
	promptsCacheMeta    CacheMetadata
}

func (m *MockMCP) GetName() string {
	return m.name
}

func (m *MockMCP) GetConfig() config.MCPServer {
	return *m.cfg
}

func (m *MockMCP) ID() config.UpstreamMCPID {
	return m.id
}

func (m *MockMCP) GetPrefix() string {
	return m.prefix
}

func (m *MockMCP) Connect(_ context.Context, onConnected func()) error {
	if m.connectErr != nil {
		return m.connectErr
	}
	m.connected.Store(true)
	if onConnected != nil {
		onConnected()
	}
	return nil
}

func (m *MockMCP) SupportsToolsListChanged() bool {
	return m.hasToolsCap
}

func (m *MockMCP) Disconnect() error {
	m.connected.Store(false)
	m.disconnectCount.Add(1)
	return nil
}

func (m *MockMCP) ListTools(ctx context.Context) (*mcp.ListToolsResult, error) {
	if m.listToolsDelay > 0 {
		select {
		case <-time.After(m.listToolsDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if m.listToolsErr != nil {
		return nil, m.listToolsErr
	}
	ptrs := make([]*mcp.Tool, len(m.tools))
	for i := range m.tools {
		ptrs[i] = &m.tools[i]
	}
	return &mcp.ListToolsResult{Tools: ptrs}, nil
}

func (m *MockMCP) SupportsPrompts() bool {
	return m.hasPromptsCap
}

func (m *MockMCP) SupportsPromptsListChanged() bool {
	return m.hasPromptsCap
}

func (m *MockMCP) ListPrompts(_ context.Context) (*mcp.ListPromptsResult, error) {
	if m.listPromptsErr != nil {
		return nil, m.listPromptsErr
	}
	ptrs := make([]*mcp.Prompt, len(m.prompts))
	for i := range m.prompts {
		ptrs[i] = &m.prompts[i]
	}
	return &mcp.ListPromptsResult{Prompts: ptrs}, nil
}

func (m *MockMCP) SupportsResources() bool {
	return m.hasResourcesCap
}

func (m *MockMCP) ListResources(_ context.Context) (*mcp.ListResourcesResult, error) {
	if m.listResourcesErr != nil {
		return nil, m.listResourcesErr
	}
	ptrs := make([]*mcp.Resource, len(m.resources))
	for i := range m.resources {
		ptrs[i] = &m.resources[i]
	}
	return &mcp.ListResourcesResult{Resources: ptrs}, nil
}

func (m *MockMCP) OnNotification(handler func(method string)) {
	m.notificationHandler = handler
}

func (m *MockMCP) OnConnectionLost(_ func(err error)) {}

func (m *MockMCP) Ping(_ context.Context) error {
	return m.pingErr
}

func (m *MockMCP) IsEnabled() bool {
	if m.cfg == nil {
		return true
	}
	return m.cfg.State == "" || m.cfg.State == string(mcpv1.ServerStateEnabled)
}

func (m *MockMCP) GetToolHints(string) (ToolHints, bool) {
	return ToolHints{}, false
}

func (m *MockMCP) ProtocolInfo() *mcp.InitializeResult {
	result := &mcp.InitializeResult{
		ProtocolVersion: m.protocolVersion,
		Capabilities:    &mcp.ServerCapabilities{},
	}
	if m.hasToolsCap {
		result.Capabilities.Tools = &mcp.ToolCapabilities{}
	}
	return result
}

func (m *MockMCP) SupportedVersions() []string {
	if m.protocolVersion == "" {
		return nil
	}
	return []string{m.protocolVersion}
}

func (m *MockMCP) SupportsVersion(v string) bool {
	versions := m.SupportedVersions()
	for _, ver := range versions {
		if ver == v {
			return true
		}
	}
	return false
}

func (m *MockMCP) ToolsCacheMetadata() CacheMetadata   { return m.toolsCacheMeta }
func (m *MockMCP) PromptsCacheMetadata() CacheMetadata { return m.promptsCacheMeta }
func (m *MockMCP) UsesStatelessProtocol() bool {
	return m.protocolVersion >= "2026-07-28" || m.sessionless
}

// newMockMCP creates a MockMCP with sensible defaults for testing
func newMockMCP(name, prefix string) *MockMCP {
	id := config.UpstreamMCPID(fmt.Sprintf("%s:%s:http://mock/mcp", name, prefix))
	return &MockMCP{
		name:            name,
		prefix:          prefix,
		id:              id,
		cfg:             &config.MCPServer{Name: name, Prefix: prefix, URL: "http://mock/mcp"},
		protocolVersion: "2025-03-26",
		hasToolsCap:     true,
		tools:           []mcp.Tool{{Name: "mock_tool", InputSchema: map[string]any{"type": "object"}}},
	}
}

func validTool(name string) mcp.Tool {
	return mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}
}

// MockToolsAdderDeleter implements ToolsAdderDeleter for testing
type MockToolsAdderDeleter struct {
	tools    map[string]*GatewayTool
	addCalls int
	delCalls int
}

func newMockToolsAdderDeleter() *MockToolsAdderDeleter {
	return &MockToolsAdderDeleter{
		tools: make(map[string]*GatewayTool),
	}
}

func (m *MockToolsAdderDeleter) AddTools(tools ...GatewayTool) {
	m.addCalls++
	for i := range tools {
		m.tools[tools[i].Tool.Name] = &tools[i]
	}
}

func (m *MockToolsAdderDeleter) DeleteTools(names ...string) {
	m.delCalls++
	for _, name := range names {
		delete(m.tools, name)
	}
}

func (m *MockToolsAdderDeleter) ListTools() map[string]*GatewayTool {
	return m.tools
}

func (m *MockToolsAdderDeleter) NotifyMetadataChanged() {}

func TestNewUpstreamMCPManager(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	testCases := []struct {
		name             string
		interval         time.Duration
		expectedInterval time.Duration
	}{
		{
			name:             "uses default ticker interval when zero",
			interval:         0,
			expectedInterval: DefaultTickerInterval,
		},
		{
			name:             "uses custom ticker interval when provided",
			interval:         time.Second * 30,
			expectedInterval: time.Second * 30,
		},
		{
			name:             "uses default ticker interval when negative",
			interval:         -1,
			expectedInterval: DefaultTickerInterval,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockMCP(tc.name, "")
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, tc.interval, InvalidToolPolicyFilterOut)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedInterval, manager.tickerInterval)
		})
	}
}

func TestMCPManager_MCPName(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("my-test-server", "prefix_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	assert.Equal(t, "my-test-server", manager.MCPName())
}

func TestMCPManager_GetStatus(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	expectedStatus := ServerValidationStatus{
		ID:            "test-id",
		Name:          "test-server",
		LastValidated: time.Now(),
		Message:       "test message",
		Ready:         true,
		TotalTools:    5,
	}
	manager.SetStatusForTesting(expectedStatus)

	status := manager.GetStatus()
	assert.Equal(t, expectedStatus.ID, status.ID)
	assert.Equal(t, expectedStatus.Name, status.Name)
	assert.Equal(t, expectedStatus.Ready, status.Ready)
	assert.Equal(t, expectedStatus.TotalTools, status.TotalTools)
}

func TestMCPManager_GetManagedTools(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	tools := []mcp.Tool{
		{Name: "tool1", Description: "Tool 1", InputSchema: map[string]any{"type": "object"}},
		{Name: "tool2", Description: "Tool 2", InputSchema: map[string]any{"type": "object"}},
	}
	manager.SetToolsForTesting(tools)

	managedTools := manager.GetManagedTools()

	assert.Len(t, managedTools, 2)
	assert.Equal(t, "tool1", managedTools[0].Name)
	assert.Equal(t, "tool2", managedTools[1].Name)
}

func TestMCPManager_GetManagedTools_ReturnsCopy(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	tools := []mcp.Tool{validTool("tool1")}
	manager.SetToolsForTesting(tools)

	// get tools and modify the returned slice
	managedTools := manager.GetManagedTools()
	managedTools[0].Name = "modified"

	// original should be unchanged
	original := manager.GetManagedTools()
	assert.Equal(t, "tool1", original[0].Name)
}

func TestMCPManager_GetServedManagedTool(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	testCases := []struct {
		name         string
		prefix       string
		tools        []mcp.Tool
		lookupName   string
		expectNil    bool
		expectedName string
	}{
		{
			name:         "returns tool with prefix",
			prefix:       "prefix_",
			tools:        []mcp.Tool{{Name: "mytool", Description: "My Tool"}},
			lookupName:   "prefix_mytool",
			expectNil:    false,
			expectedName: "mytool",
		},
		{
			name:         "returns tool without prefix",
			prefix:       "",
			tools:        []mcp.Tool{{Name: "mytool", Description: "My Tool"}},
			lookupName:   "mytool",
			expectNil:    false,
			expectedName: "mytool",
		},
		{
			name:       "returns nil for non-existent tool",
			prefix:     "prefix_",
			tools:      []mcp.Tool{{Name: "mytool"}},
			lookupName: "nonexistent",
			expectNil:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockMCP("test-server", tc.prefix)
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)
			manager.SetToolsForTesting(tc.tools)

			tool := manager.GetServedManagedTool(tc.lookupName)
			if tc.expectNil {
				assert.Nil(t, tool)
			} else {
				assert.NotNil(t, tool)
				assert.Equal(t, tc.expectedName, tool.Name)
			}
		})
	}
}

func TestMCPManager_setStatus(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	testCases := []struct {
		name           string
		err            error
		totalTools     int
		numServerTools int
		expectReady    bool
		messageContain string
	}{
		{
			name:           "sets success status",
			err:            nil,
			totalTools:     3,
			numServerTools: 3,
			expectReady:    true,
			messageContain: "server added successfully",
		},
		{
			name:           "sets error status",
			err:            fmt.Errorf("connection failed"),
			totalTools:     0,
			numServerTools: 0,
			expectReady:    false,
			messageContain: "connection failed",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockMCP("test-server", "test_")
			manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)
			manager.serverTools = make([]GatewayTool, tc.numServerTools)

			manager.setStatus(tc.err, tc.totalTools, 0, nil, nil)

			assert.Equal(t, string(mock.id), manager.status.ID)
			assert.Equal(t, "test-server", manager.status.Name)
			assert.Equal(t, tc.expectReady, manager.status.Ready)
			assert.Contains(t, manager.status.Message, tc.messageContain)
			if tc.expectReady {
				assert.Equal(t, tc.totalTools, manager.status.TotalTools)
				assert.True(t, manager.status.ProtocolValidation.IsValid)
				assert.Equal(t, mock.protocolVersion, manager.status.ProtocolValidation.SupportedVersion)
				assert.Equal(t, expectedProtocolVersion, manager.status.ProtocolValidation.ExpectedVersion)
			}
		})
	}
}

// TestMCPManager_setStatus_ProtocolVersions verifies the negotiated protocol version
// reported by an upstream is surfaced on the status across valid versions.
func TestMCPManager_setStatus_ProtocolVersions(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	var testProtocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28"}

	for _, version := range testProtocolVersions {
		t.Run(version, func(t *testing.T) {
			mock := newMockMCP("test-server", "test_")
			mock.protocolVersion = version
			manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			manager.setStatus(nil, 1, 0, nil, nil)

			assert.True(t, manager.status.ProtocolValidation.IsValid)
			assert.Equal(t, version, manager.status.ProtocolValidation.SupportedVersion)
			assert.Equal(t, expectedProtocolVersion, manager.status.ProtocolValidation.ExpectedVersion)
		})
	}
}

func TestPrefixedName(t *testing.T) {
	testCases := []struct {
		name     string
		prefix   string
		toolName string
		expected string
	}{
		{
			name:     "with prefix",
			prefix:   "server_",
			toolName: "tool",
			expected: "server_tool",
		},
		{
			name:     "without prefix",
			prefix:   "",
			toolName: "tool",
			expected: "tool",
		},
		{
			name:     "prefix with underscore",
			prefix:   "my_prefix_",
			toolName: "mytool",
			expected: "my_prefix_mytool",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := prefixedName(tc.prefix, tc.toolName)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestMCPManager_toolToServerTool(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "prefix_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	tool := mcp.Tool{
		Name:        "mytool",
		Description: "A test tool",
	}

	serverTool := manager.toolToServerTool(tool)

	assert.Equal(t, "prefix_mytool", serverTool.Tool.Name)
	assert.Equal(t, "A test tool", serverTool.Tool.Description)

	// check that meta has id field
	id, ok := serverTool.Tool.Meta[GatewayServerID]
	assert.True(t, ok)
	assert.Equal(t, string(mock.id), id)

	// handler should return error result
	result, err := serverTool.Handler(context.Background(), &mcp.CallToolRequest{})
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.True(t, result.IsError)
}

func TestMCPManager_Stop_Idempotent(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test", "")
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, time.Hour, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	active := manager.Start(context.Background())

	// calling Stop multiple times should not panic
	active.Stop()
	active.Stop()
	active.Stop()

	// verify manager state after stop
	assert.False(t, mock.connected.Load(), "mock should be disconnected after stop")
}

func TestMCPManager_manage_ConnectError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.connectErr = fmt.Errorf("connection refused")
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "connection refused")
}

func TestMCPManager_manage_PingError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.pingErr = fmt.Errorf("ping timeout")
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "ping")
}

// regression: the connect and ping failure paths returned before the
// backoff was applied, so an unreachable upstream retried at raw ticker
// cadence forever.
func TestMCPManager_manage_ConnectionFailureAppliesBackoff(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))

	tests := []struct {
		name string
		fail func(m *MockMCP)
		heal func(m *MockMCP)
	}{
		{
			name: "connect failure",
			fail: func(m *MockMCP) { m.connectErr = fmt.Errorf("connection refused") },
			heal: func(m *MockMCP) { m.connectErr = nil },
		},
		{
			name: "ping failure",
			fail: func(m *MockMCP) { m.pingErr = fmt.Errorf("ping timeout") },
			heal: func(m *MockMCP) { m.pingErr = nil },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newMockMCP("test-server", "test_")
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, time.Minute, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			tt.fail(mock)
			manager.manage(context.Background(), eventTypeTimer)

			assert.False(t, manager.GetStatus().Ready)
			assert.NotEqual(t, manager.baseBackoff, manager.backoff, "failure must consume a backoff step")

			tt.heal(mock)
			manager.manage(context.Background(), eventTypeTimer)

			assert.True(t, manager.GetStatus().Ready)
			assert.Equal(t, manager.baseBackoff, manager.backoff, "success must reset the backoff")
		})
	}
}

// transient connect/ping failures must not thrash the gateway registry:
// cached tools and prompts stay served until the failure persists across
// maxConsecutiveFailures attempts.
func TestMCPManager_manage_RetainsToolsUntilFailureThreshold(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasPromptsCap = true
	mock.prompts = []mcp.Prompt{{Name: "prompt1"}}
	gateway := newMockToolsAdderDeleter()
	promptsGateway := newMockPromptsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, promptsGateway, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(ctx, eventTypeTimer)
	require.Len(t, gateway.tools, 1)
	require.Len(t, promptsGateway.prompts, 1)

	mock.connectErr = fmt.Errorf("connection refused")
	for i := 1; i < maxConsecutiveFailures; i++ {
		manager.manage(ctx, eventTypeTimer)
		assert.False(t, manager.GetStatus().Ready, "failure %d: status must go not ready", i)
		assert.Len(t, gateway.tools, 1, "failure %d: tools must be retained below the threshold", i)
		assert.Len(t, promptsGateway.prompts, 1, "failure %d: prompts must be retained below the threshold", i)
	}

	manager.manage(ctx, eventTypeTimer)
	assert.Empty(t, gateway.tools, "tools must be dropped once the failure threshold is reached")
	assert.Empty(t, promptsGateway.prompts, "prompts must be dropped once the failure threshold is reached")
}

func TestMCPManager_manage_FailureCountResetsOnSuccess(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(ctx, eventTypeTimer)
	require.Len(t, gateway.tools, 1)

	// two failures, then a recovery
	mock.connectErr = fmt.Errorf("connection refused")
	manager.manage(ctx, eventTypeTimer)
	manager.manage(ctx, eventTypeTimer)
	mock.connectErr = nil
	manager.manage(ctx, eventTypeTimer)
	require.True(t, manager.GetStatus().Ready)

	// two more failures: the earlier streak must not count against these
	mock.connectErr = fmt.Errorf("connection refused")
	manager.manage(ctx, eventTypeTimer)
	manager.manage(ctx, eventTypeTimer)
	assert.Len(t, gateway.tools, 1, "failure count must reset on success")

	// a third consecutive failure crosses the threshold
	manager.manage(ctx, eventTypeTimer)
	assert.Empty(t, gateway.tools)
}

func TestMCPManager_manage_ListToolsError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.listToolsErr = fmt.Errorf("list tools failed")
	mock.hasToolsCap = false // ensure we try to list tools
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "list tools")
}

func TestMCPManager_manage_Success(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}
	mock.hasToolsCap = false // ensure we list tools every time
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 2, status.TotalTools)

	// tools should be added to gateway
	assert.Len(t, gateway.tools, 2)
	assert.Contains(t, gateway.tools, "test_tool1")
	assert.Contains(t, gateway.tools, "test_tool2")
}

func TestMCPManager_manage_UserSpecificList_SkipsToolCaching(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("user-specific-server", "us_")
	mock.cfg.UserSpecificList = true
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready, "server should be healthy")
	assert.Equal(t, 0, status.TotalTools, "no tools should be cached")
	assert.Contains(t, status.Message, "userSpecificList")

	// no tools added to gateway
	assert.Empty(t, gateway.tools, "tools should not be added to gateway for userSpecificList servers")

	// connect and ping still ran
	assert.True(t, mock.connected.Load(), "server should still be connected for health checks")
}

func TestDiffTools(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	tests := []struct {
		name            string
		oldTools        []mcp.Tool
		newTools        []mcp.Tool
		expectedAdded   int
		expectedRemoved int
		addedNames      []string
		removedNames    []string
	}{
		{
			name:            "no changes",
			oldTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			newTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			name:            "add new tool",
			oldTools:        []mcp.Tool{validTool("tool1")},
			newTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedAdded:   1,
			expectedRemoved: 0,
			addedNames:      []string{"test_tool2"},
		},
		{
			name:            "remove tool",
			oldTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			newTools:        []mcp.Tool{validTool("tool1")},
			expectedAdded:   0,
			expectedRemoved: 1,
			removedNames:    []string{"test_tool2"},
		},
		{
			name:            "add and remove tools",
			oldTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			newTools:        []mcp.Tool{validTool("tool1"), validTool("tool3")},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_tool3"},
			removedNames:    []string{"test_tool2"},
		},
		{
			name:            "empty old tools",
			oldTools:        []mcp.Tool{},
			newTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedAdded:   2,
			expectedRemoved: 0,
		},
		{
			name:            "empty new tools",
			oldTools:        []mcp.Tool{validTool("tool1"), validTool("tool2")},
			newTools:        []mcp.Tool{},
			expectedAdded:   0,
			expectedRemoved: 2,
		},
		{
			name:            "both empty",
			oldTools:        []mcp.Tool{},
			newTools:        []mcp.Tool{},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			// same name, changed description: drop stale entry and re-add new spec
			name:            "description change under same name",
			oldTools:        []mcp.Tool{{Name: "tool1", Description: "old", InputSchema: map[string]any{"type": "object"}}},
			newTools:        []mcp.Tool{{Name: "tool1", Description: "new", InputSchema: map[string]any{"type": "object"}}},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_tool1"},
			removedNames:    []string{"test_tool1"},
		},
		{
			name:            "input schema change under same name",
			oldTools:        []mcp.Tool{{Name: "tool1", InputSchema: map[string]any{"type": "object"}}},
			newTools:        []mcp.Tool{{Name: "tool1", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}}},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_tool1"},
			removedNames:    []string{"test_tool1"},
		},
		{
			name:            "output schema change under same name",
			oldTools:        []mcp.Tool{{Name: "tool1", InputSchema: map[string]any{"type": "object"}}},
			newTools:        []mcp.Tool{{Name: "tool1", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}}},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_tool1"},
			removedNames:    []string{"test_tool1"},
		},
		{
			// identical spec must not be churned (no spurious add/remove)
			name:            "identical spec not churned",
			oldTools:        []mcp.Tool{{Name: "tool1", Description: "same", InputSchema: map[string]any{"type": "object"}}},
			newTools:        []mcp.Tool{{Name: "tool1", Description: "same", InputSchema: map[string]any{"type": "object"}}},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			// spec change alongside an unrelated add and remove
			name:            "spec change with add and remove",
			oldTools:        []mcp.Tool{{Name: "tool1", Description: "old", InputSchema: map[string]any{"type": "object"}}, validTool("tool2")},
			newTools:        []mcp.Tool{{Name: "tool1", Description: "new", InputSchema: map[string]any{"type": "object"}}, validTool("tool3")},
			expectedAdded:   2,
			expectedRemoved: 2,
			addedNames:      []string{"test_tool1", "test_tool3"},
			removedNames:    []string{"test_tool1", "test_tool2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, removed := manager.diffTools(tt.oldTools, tt.newTools)
			assert.Len(t, added, tt.expectedAdded, "unexpected number of added tools")
			assert.Len(t, removed, tt.expectedRemoved, "unexpected number of removed tools")

			if len(tt.addedNames) > 0 {
				addedToolNames := make([]string, len(added))
				for i, tool := range added {
					addedToolNames[i] = tool.Tool.Name
				}
				for _, expectedName := range tt.addedNames {
					assert.Contains(t, addedToolNames, expectedName)
				}
			}

			if len(tt.removedNames) > 0 {
				for _, expectedName := range tt.removedNames {
					assert.Contains(t, removed, expectedName)
				}
			}

			// every added tool must carry the new spec, not a stale copy: this is
			// what makes the gateway serve the updated description/schema after a
			// same-name change. match each added tool back to its newTools entry
			// by served (prefixed) name and compare the spec fields.
			newByServedName := make(map[string]mcp.Tool, len(tt.newTools))
			for _, nt := range tt.newTools {
				newByServedName[mock.GetPrefix()+nt.Name] = nt
			}
			for _, at := range added {
				want, ok := newByServedName[at.Tool.Name]
				require.True(t, ok, "added tool %q has no matching newTools entry", at.Tool.Name)
				assert.Equal(t, want.Description, at.Tool.Description, "added tool must carry the new description")
				assert.Equal(t, want.InputSchema, at.Tool.InputSchema, "added tool must carry the new input schema")
				assert.Equal(t, want.OutputSchema, at.Tool.OutputSchema, "added tool must carry the new output schema")
			}
		})
	}
}

// MockGatewayServer implements ToolsAdderDeleter for testing
type MockGatewayServer struct {
	tools map[string]*GatewayTool
	mu    sync.Mutex
}

func NewMockGatewayServer() *MockGatewayServer {
	return &MockGatewayServer{
		tools: make(map[string]*GatewayTool),
	}
}

func (m *MockGatewayServer) AddTools(tools ...GatewayTool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range tools {
		m.tools[tools[i].Tool.Name] = &tools[i]
	}
}

func (m *MockGatewayServer) DeleteTools(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range names {
		delete(m.tools, name)
	}
}

func (m *MockGatewayServer) ListTools() map[string]*GatewayTool {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]*GatewayTool, len(m.tools))
	for k, v := range m.tools {
		result[k] = v
	}
	return result
}

func (m *MockGatewayServer) NotifyMetadataChanged() {}

func TestMCPManager_shouldFetchTools(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	tests := []struct {
		name                    string
		supportsToolsListChange bool
		hasExistingTools        bool
		eventType               eventType
		expectedShouldFetch     bool
	}{
		{
			name:                    "no tools list change support fetch on timer",
			supportsToolsListChange: false,
			hasExistingTools:        true,
			eventType:               eventTypeTimer,
			expectedShouldFetch:     true,
		},
		{
			name:                    "no tools list change support fetch on notification",
			supportsToolsListChange: false,
			hasExistingTools:        true,
			eventType:               eventTypeToolNotification,
			expectedShouldFetch:     true,
		},
		{
			name:                    "with tools list change support fetch on notification",
			supportsToolsListChange: true,
			hasExistingTools:        true,
			eventType:               eventTypeToolNotification,
			expectedShouldFetch:     true,
		},
		{
			// the standalone SSE stream to upstreams is disabled, so
			// list-changed pushes cannot be relied on; the timer re-list
			// is the freshness fallback regardless of capability
			name:                    "with tools list change support fetch on timer when tools exist",
			supportsToolsListChange: true,
			hasExistingTools:        true,
			eventType:               eventTypeTimer,
			expectedShouldFetch:     true,
		},
		{
			name:                    "with tools list change support fetch on timer when no tools",
			supportsToolsListChange: true,
			hasExistingTools:        false,
			eventType:               eventTypeTimer,
			expectedShouldFetch:     true,
		},
		{
			name:                    "prompt notification does not fetch tools",
			supportsToolsListChange: true,
			hasExistingTools:        true,
			eventType:               eventTypePromptNotification,
			expectedShouldFetch:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newMockMCP("test-server", "test_")
			mock.hasToolsCap = tt.supportsToolsListChange
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			if tt.hasExistingTools {
				manager.serverTools = []GatewayTool{{Tool: mcp.Tool{Name: "existing_tool"}}}
			}

			result := manager.shouldFetchTools(tt.eventType)
			assert.Equal(t, tt.expectedShouldFetch, result)
		})
	}
}

func TestMCPManager_manage_FetchesOnTimerWhenToolsListChangeSupported(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasToolsCap = true // supports tools list change notifications
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	// first call with notification - should fetch and add tools
	manager.manage(context.Background(), eventTypeToolNotification)
	assert.Equal(t, 1, gateway.addCalls, "should add tools on notification")
	assert.Len(t, gateway.tools, 1)

	// update mock tools - simulating a change on the server
	mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}

	// timer event - must pick up the change: with the standalone SSE stream
	// disabled the periodic re-list is the only freshness mechanism
	manager.manage(context.Background(), eventTypeTimer)
	assert.Equal(t, 2, gateway.addCalls, "should fetch tools on timer")
	assert.Len(t, gateway.tools, 2, "timer re-list should pick up upstream change")
}

func TestMCPManager_manage_OnlyCallsAddDeleteWhenNeeded(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))

	tests := []struct {
		name             string
		initialTools     []mcp.Tool
		updatedTools     []mcp.Tool
		expectedAddCalls int
		expectedDelCalls int
	}{
		{
			name:             "no changes - neither AddTools nor DeleteTools called",
			initialTools:     []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:     []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedAddCalls: 1, // only initial add
			expectedDelCalls: 0,
		},
		{
			name:             "only adding tools - only AddTools called",
			initialTools:     []mcp.Tool{validTool("tool1")},
			updatedTools:     []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedAddCalls: 2, // initial + update
			expectedDelCalls: 0,
		},
		{
			name:             "only removing tools - only DeleteTools called",
			initialTools:     []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:     []mcp.Tool{validTool("tool1")},
			expectedAddCalls: 1, // only initial
			expectedDelCalls: 1,
		},
		{
			name:             "adding and removing - both called",
			initialTools:     []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:     []mcp.Tool{validTool("tool1"), validTool("tool3")},
			expectedAddCalls: 2, // initial + update
			expectedDelCalls: 1,
		},
		{
			name:             "empty to tools - only AddTools called",
			initialTools:     []mcp.Tool{},
			updatedTools:     []mcp.Tool{validTool("tool1")},
			expectedAddCalls: 1, // only update (initial has nothing to add)
			expectedDelCalls: 0,
		},
		{
			name:             "tools to empty - only DeleteTools called",
			initialTools:     []mcp.Tool{validTool("tool1")},
			updatedTools:     []mcp.Tool{},
			expectedAddCalls: 1, // only initial
			expectedDelCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mock := newMockMCP("test-server", "test_")
			mock.hasToolsCap = false // ensure we fetch tools on every manage call
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			// first manage call - establish initial tools
			mock.tools = tt.initialTools
			manager.manage(ctx, eventTypeTimer)

			// second manage call - apply updates
			mock.tools = tt.updatedTools
			manager.manage(ctx, eventTypeTimer)

			assert.Equal(t, tt.expectedAddCalls, gateway.addCalls,
				"unexpected number of AddTools calls")
			assert.Equal(t, tt.expectedDelCalls, gateway.delCalls,
				"unexpected number of DeleteTools calls")
		})
	}
}

func TestServerToolsManagement(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	tests := []struct {
		name                 string
		prefix               string
		initialTools         []mcp.Tool // tools returned by first ListTools call to backend MCP
		updatedTools         []mcp.Tool // tools returned by second ListTools call to backend MCP
		expectedServerTools  []string   // expected tool names in serverTools after update from backend MCP
		expectedGatewayTools []string   // expected tool names in gateway after update from backend MCP
	}{
		{
			name:                 "add tools to empty",
			prefix:               "test_",
			initialTools:         []mcp.Tool{},
			updatedTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedServerTools:  []string{"test_tool1", "test_tool2"},
			expectedGatewayTools: []string{"test_tool1", "test_tool2"},
		},
		{
			name:                 "remove single tool",
			prefix:               "test_",
			initialTools:         []mcp.Tool{validTool("tool1"), validTool("tool2"), validTool("tool3")},
			updatedTools:         []mcp.Tool{validTool("tool1"), validTool("tool3")},
			expectedServerTools:  []string{"test_tool1", "test_tool3"},
			expectedGatewayTools: []string{"test_tool1", "test_tool3"},
		},
		{
			name:                 "remove multiple tools",
			prefix:               "test_",
			initialTools:         []mcp.Tool{validTool("tool1"), validTool("tool2"), validTool("tool3")},
			updatedTools:         []mcp.Tool{validTool("tool1")},
			expectedServerTools:  []string{"test_tool1"},
			expectedGatewayTools: []string{"test_tool1"},
		},
		{
			name:                 "add and remove tools simultaneously",
			prefix:               "test_",
			initialTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:         []mcp.Tool{validTool("tool1"), validTool("tool3"), validTool("tool4")},
			expectedServerTools:  []string{"test_tool1", "test_tool3", "test_tool4"},
			expectedGatewayTools: []string{"test_tool1", "test_tool3", "test_tool4"},
		},
		{
			name:                 "no changes keeps existing tools",
			prefix:               "test_",
			initialTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedServerTools:  []string{"test_tool1", "test_tool2"},
			expectedGatewayTools: []string{"test_tool1", "test_tool2"},
		},
		{
			name:                 "remove all tools",
			prefix:               "test_",
			initialTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			updatedTools:         []mcp.Tool{},
			expectedServerTools:  []string{},
			expectedGatewayTools: []string{},
		},
		{
			name:                 "works without prefix",
			prefix:               "",
			initialTools:         []mcp.Tool{validTool("tool1")},
			updatedTools:         []mcp.Tool{validTool("tool1"), validTool("tool2")},
			expectedServerTools:  []string{"tool1", "tool2"},
			expectedGatewayTools: []string{"tool1", "tool2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mockMCP := newMockMCP("test-server", tt.prefix)
			mockMCP.hasToolsCap = false // ensure we fetch tools on every manage call
			mockGateway := NewMockGatewayServer()
			manager, err := NewUpstreamMCPManager(mockMCP, mockGateway, nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			// First manage call - establish initial tools
			mockMCP.tools = tt.initialTools
			manager.manage(ctx, eventTypeTimer)

			// Second manage call - apply updates
			mockMCP.tools = tt.updatedTools
			manager.manage(ctx, eventTypeTimer)

			// Verify serverTools
			manager.toolsLock.RLock()
			serverToolNames := make([]string, len(manager.serverTools))
			for i, st := range manager.serverTools {
				serverToolNames[i] = st.Tool.Name
			}
			manager.toolsLock.RUnlock()

			assert.ElementsMatch(t, tt.expectedServerTools, serverToolNames,
				"serverTools mismatch")

			// Verify gateway tools
			gatewayTools := mockGateway.ListTools()
			gatewayToolNames := make([]string, 0, len(gatewayTools))
			for name := range gatewayTools {
				gatewayToolNames = append(gatewayToolNames, name)
			}

			assert.ElementsMatch(t, tt.expectedGatewayTools, gatewayToolNames,
				"gateway tools mismatch")

			// Verify no duplicates in serverTools
			seen := make(map[string]bool)
			for _, name := range serverToolNames {
				assert.False(t, seen[name], "duplicate tool found: %s", name)
				seen[name] = true
			}
		})
	}
}

func TestMCPManager_manage_FilterOutPolicy(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{
		validTool("good_tool"),
		{Name: "bad_tool", InputSchema: map[string]any{"type": "int"}},
	}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 1, status.TotalTools)
	assert.Equal(t, 1, status.InvalidTools)
	assert.Len(t, status.InvalidToolList, 1)
	assert.Equal(t, "bad_tool", status.InvalidToolList[0].Name)
	assert.Len(t, gateway.tools, 1)
	assert.Contains(t, gateway.tools, "test_good_tool")
}

func TestMCPManager_manage_FilterOutPolicy_AllInvalid(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{
		{Name: "bad1", InputSchema: map[string]any{"type": "int"}},
		{Name: "bad2", InputSchema: map[string]any{"type": "string"}},
	}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 0, status.TotalTools)
	assert.Equal(t, 2, status.InvalidTools)
	assert.Empty(t, gateway.tools)
}

func TestMCPManager_manage_RejectServerPolicy(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{
		validTool("good_tool"),
		{Name: "bad_tool", InputSchema: map[string]any{"type": "int"}},
	}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyRejectServer)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "rejected")
	assert.Equal(t, 1, status.InvalidTools)
	assert.Empty(t, gateway.tools)
}

func TestMCPManager_manage_AllValidTools(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 2, status.TotalTools)
	assert.Equal(t, 0, status.InvalidTools)
	assert.Empty(t, status.InvalidToolList)
	assert.Len(t, gateway.tools, 2)
}

func TestMCPManager_NewUpstreamMCPManager_nilGateway(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	_, err := NewUpstreamMCPManager(mock, nil, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gateway server is required")
}

func TestMCPManager_EventChannel_NotificationRoutesThrough(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasToolsCap = true
	gateway := NewMockGatewayServer()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, time.Hour, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go manager.Start(ctx)

	require.Eventually(t, func() bool {
		return len(gateway.ListTools()) == 1
	}, time.Second, 10*time.Millisecond, "initial tools should be added")

	// simulate upstream adding a tool
	mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}

	// fire notification through the captured callback
	require.NotNil(t, mock.notificationHandler, "notification handler should be registered")
	mock.notificationHandler(notificationToolsListChanged)

	require.Eventually(t, func() bool {
		tools := gateway.ListTools()
		_, has := tools["test_tool2"]
		return len(tools) == 2 && has
	}, time.Second, 10*time.Millisecond, "notification should trigger tool sync")
}

// verifies GetManagedTools/GetServedManagedTool don't race with manage() under -race.
func TestMCPManager_ConcurrentReadsDuringManage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	ctx := context.Background()
	var wg sync.WaitGroup
	const readers = 10
	const iterations = 100

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				tools := manager.GetManagedTools()
				n := len(tools)
				assert.True(t, n == 0 || n == 1 || n == 2, "unexpected tool count: %d", n)
				_ = manager.GetServedManagedTool("test_tool1")
			}
		}()
	}

	for i := range iterations {
		if i%2 == 0 {
			mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}
		} else {
			mock.tools = []mcp.Tool{validTool("tool1")}
		}
		manager.manage(ctx, eventTypeTimer)
	}

	wg.Wait()
	tools := manager.GetManagedTools()
	assert.NotEmpty(t, tools, "tools should be present after concurrent access")
}

// TestMCPManager_StopDuringManage starts the event loop, triggers a manage()
// cycle via the events channel (with a slow ListTools), then calls Stop() while
// manage() is in-flight. Verifies the shutdown path completes without deadlock.
func TestMCPManager_StopDuringManage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("race-server", "race_")
	mock.tools = []mcp.Tool{validTool("tool1"), validTool("tool2")}
	mock.hasToolsCap = false
	// slow down ListTools so manage() is mid-flight when Stop() fires
	mock.listToolsDelay = 100 * time.Millisecond
	gateway := NewMockGatewayServer()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, time.Hour, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	active := manager.Start(context.Background())
	// let Start complete its initial manage() call
	time.Sleep(200 * time.Millisecond)

	// trigger another manage() on the event loop via the events channel;
	// ListTools will block for 100ms giving us time to call Stop()
	manager.toolEvents <- struct{}{}

	time.Sleep(10 * time.Millisecond)

	// Stop() cancels the context; the event loop will finish the in-flight
	// manage(), then select ctx.Done() and run removeAllTools
	active.Stop()

	assert.False(t, mock.connected.Load(), "mock should be disconnected after stop")
}

// MockPromptsAdderDeleter implements PromptsAdderDeleter for testing
type MockPromptsAdderDeleter struct {
	prompts  map[string]*GatewayPrompt
	addCalls int
	delCalls int
	mu       sync.Mutex
}

func newMockPromptsAdderDeleter() *MockPromptsAdderDeleter {
	return &MockPromptsAdderDeleter{
		prompts: make(map[string]*GatewayPrompt),
	}
}

func (m *MockPromptsAdderDeleter) AddPrompts(prompts ...GatewayPrompt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addCalls++
	for i := range prompts {
		m.prompts[prompts[i].Prompt.Name] = &prompts[i]
	}
}

func (m *MockPromptsAdderDeleter) DeletePrompts(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delCalls++
	for _, name := range names {
		delete(m.prompts, name)
	}
}

func (m *MockPromptsAdderDeleter) ListPrompts() map[string]*GatewayPrompt {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]*GatewayPrompt, len(m.prompts))
	for k, v := range m.prompts {
		result[k] = v
	}
	return result
}

func TestMCPManager_promptToServerPrompt(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	tests := []struct {
		name         string
		prefix       string
		promptName   string
		expectedName string
		promptDesc   string
	}{
		{name: "with prefix", prefix: "prefix_", promptName: "myprompt", expectedName: "prefix_myprompt", promptDesc: "A test prompt"},
		{name: "without prefix", prefix: "", promptName: "myprompt", expectedName: "myprompt", promptDesc: "No prefix"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newMockMCP("test-server", tt.prefix)
			manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			serverPrompt := manager.promptToServerPrompt(mcp.Prompt{Name: tt.promptName, Description: tt.promptDesc})

			assert.Equal(t, tt.expectedName, serverPrompt.Prompt.Name)
			assert.Equal(t, tt.promptDesc, serverPrompt.Prompt.Description)

			id, ok := serverPrompt.Prompt.Meta[GatewayServerID]
			assert.True(t, ok)
			assert.Equal(t, string(mock.id), id)

			result, promptErr := serverPrompt.Handler(context.Background(), &mcp.GetPromptRequest{})
			assert.NoError(t, promptErr)
			assert.NotNil(t, result)
			assert.Empty(t, result.Messages)
		})
	}
}

func TestMCPManager_diffPrompts(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	tests := []struct {
		name            string
		oldPrompts      []mcp.Prompt
		newPrompts      []mcp.Prompt
		expectedAdded   int
		expectedRemoved int
		addedNames      []string
		removedNames    []string
	}{
		{
			name:            "no changes",
			oldPrompts:      []mcp.Prompt{{Name: "p1"}, {Name: "p2"}},
			newPrompts:      []mcp.Prompt{{Name: "p1"}, {Name: "p2"}},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			name:            "add new prompt",
			oldPrompts:      []mcp.Prompt{{Name: "p1"}},
			newPrompts:      []mcp.Prompt{{Name: "p1"}, {Name: "p2"}},
			expectedAdded:   1,
			expectedRemoved: 0,
		},
		{
			name:            "remove prompt",
			oldPrompts:      []mcp.Prompt{{Name: "p1"}, {Name: "p2"}},
			newPrompts:      []mcp.Prompt{{Name: "p1"}},
			expectedAdded:   0,
			expectedRemoved: 1,
		},
		{
			name:            "both empty",
			oldPrompts:      []mcp.Prompt{},
			newPrompts:      []mcp.Prompt{},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			name:            "arguments change under same name",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Arguments: []*mcp.PromptArgument{{Name: "a"}}}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Arguments: []*mcp.PromptArgument{{Name: "a", Required: true}, {Name: "b"}}}},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_p1"},
			removedNames:    []string{"test_p1"},
		},
		{
			name:            "description change under same name",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Description: "old"}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Description: "new"}},
			expectedAdded:   1,
			expectedRemoved: 1,
			addedNames:      []string{"test_p1"},
			removedNames:    []string{"test_p1"},
		},
		{
			name:            "title change under same name",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Title: "old"}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Title: "new"}},
			expectedAdded:   1,
			expectedRemoved: 1,
		},
		{
			name:            "icons change under same name",
			oldPrompts:      []mcp.Prompt{{Name: "p1"}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Icons: []mcp.Icon{{Source: "https://example.com/i.png"}}}},
			expectedAdded:   1,
			expectedRemoved: 1,
		},
		{
			// _meta is replaced by the gateway, so a _meta-only change must not churn
			name:            "meta-only change not churned",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Meta: mcp.Meta{"k": "v1"}}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Meta: mcp.Meta{"k": "v2"}}},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			// identical definitions with distinct pointers must not churn
			name:            "identical definition not churned",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Description: "d", Arguments: []*mcp.PromptArgument{{Name: "a", Required: true}}}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Description: "d", Arguments: []*mcp.PromptArgument{{Name: "a", Required: true}}}},
			expectedAdded:   0,
			expectedRemoved: 0,
		},
		{
			name:            "change with add and remove",
			oldPrompts:      []mcp.Prompt{{Name: "p1", Description: "old"}, {Name: "p2"}},
			newPrompts:      []mcp.Prompt{{Name: "p1", Description: "new"}, {Name: "p3"}},
			expectedAdded:   2,
			expectedRemoved: 2,
			addedNames:      []string{"test_p1", "test_p3"},
			removedNames:    []string{"test_p1", "test_p2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, removed := manager.diffPrompts(tt.oldPrompts, tt.newPrompts)
			assert.Len(t, added, tt.expectedAdded)
			assert.Len(t, removed, tt.expectedRemoved)
			addedNames := make([]string, len(added))
			for i := range added {
				addedNames[i] = added[i].Prompt.Name
			}
			for _, n := range tt.addedNames {
				assert.Contains(t, addedNames, n)
			}
			for _, n := range tt.removedNames {
				assert.Contains(t, removed, n)
			}
		})
	}
}

// a same-name prompt whose definition changes upstream must be republished
// with the new definition, and an unchanged re-list must not churn.
func TestMCPManager_manage_PromptDefinitionChangeRepublished(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.prompts = []mcp.Prompt{{Name: "prompt1", Description: "old"}}
	mock.hasPromptsCap = true
	promptsGateway := newMockPromptsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), promptsGateway, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)
	require.Contains(t, promptsGateway.prompts, "test_prompt1")
	require.Equal(t, "old", promptsGateway.prompts["test_prompt1"].Prompt.Description)
	addCalls, delCalls := promptsGateway.addCalls, promptsGateway.delCalls

	manager.manage(context.Background(), eventTypeTimer)
	assert.Equal(t, addCalls, promptsGateway.addCalls, "unchanged prompts must not be re-added")
	assert.Equal(t, delCalls, promptsGateway.delCalls, "unchanged prompts must not be deleted")

	mock.prompts = []mcp.Prompt{{Name: "prompt1", Description: "new", Arguments: []*mcp.PromptArgument{{Name: "topic", Required: true}}}}
	manager.manage(context.Background(), eventTypeTimer)

	require.Contains(t, promptsGateway.prompts, "test_prompt1")
	served := promptsGateway.prompts["test_prompt1"].Prompt
	assert.Equal(t, "new", served.Description)
	require.Len(t, served.Arguments, 1)
	assert.Equal(t, "topic", served.Arguments[0].Name)
	assert.Equal(t, "new", manager.GetServedManagedPrompt("test_prompt1").Description)

	manager.toolsLock.RLock()
	defer manager.toolsLock.RUnlock()
	require.Len(t, manager.serverPrompts, 1, "stale gateway prompt must be replaced, not duplicated")
	assert.Equal(t, "new", manager.serverPrompts[0].Prompt.Description)
}

func TestMCPManager_GetManagedPrompts(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "test_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	prompts := []mcp.Prompt{
		{Name: "prompt1", Description: "Prompt 1"},
		{Name: "prompt2", Description: "Prompt 2"},
	}
	manager.SetPromptsForTesting(prompts)

	managedPrompts := manager.GetManagedPrompts()
	assert.Len(t, managedPrompts, 2)
	assert.Equal(t, "prompt1", managedPrompts[0].Name)
	assert.Equal(t, "prompt2", managedPrompts[1].Name)
}

func TestMCPManager_GetServedManagedPrompt(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	mock := newMockMCP("test-server", "prefix_")
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)
	manager.SetPromptsForTesting([]mcp.Prompt{{Name: "myprompt", Description: "My Prompt"}})

	prompt := manager.GetServedManagedPrompt("prefix_myprompt")
	assert.NotNil(t, prompt)
	assert.Equal(t, "myprompt", prompt.Name)

	nilPrompt := manager.GetServedManagedPrompt("nonexistent")
	assert.Nil(t, nilPrompt)
}

func TestMCPManager_manage_PromptsSuccess(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.prompts = []mcp.Prompt{{Name: "prompt1"}, {Name: "prompt2"}}
	mock.hasToolsCap = false
	mock.hasPromptsCap = true
	gateway := newMockToolsAdderDeleter()
	promptsGateway := newMockPromptsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, promptsGateway, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 1, status.TotalTools)
	assert.Equal(t, 2, status.TotalPrompts)

	assert.Len(t, gateway.tools, 1)
	assert.Len(t, promptsGateway.prompts, 2)
	assert.Contains(t, promptsGateway.prompts, "test_prompt1")
	assert.Contains(t, promptsGateway.prompts, "test_prompt2")
}

func TestMCPManager_manage_PromptsNilServer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.prompts = []mcp.Prompt{{Name: "prompt1"}}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	status := manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Equal(t, 1, status.TotalTools)
}

func TestMCPManager_Backoff(t *testing.T) {
	ctx := context.Background()

	mock := newMockMCP("test-server", "")
	mock.hasToolsCap = false // Force it to fetch tools on every tick
	gateway := newMockToolsAdderDeleter()

	// Set a long ticker interval
	tickerInterval := time.Minute
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, slog.Default(), tickerInterval, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	// 1. Simulate failure (Connect)
	mock.connectErr = fmt.Errorf("connect error")
	manager.manage(ctx, eventTypeTimer)

	status := manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "connect error")

	// 2. Simulate success
	mock.connectErr = nil
	manager.manage(ctx, eventTypeTimer)

	status = manager.GetStatus()
	assert.True(t, status.Ready)
	assert.Contains(t, status.Message, "server added successfully")

	// 3. Test Ping failure
	mock.pingErr = fmt.Errorf("ping error")
	manager.manage(ctx, eventTypeTimer)

	status = manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "ping error")

	// Reset
	mock.pingErr = nil
	manager.manage(ctx, eventTypeTimer)
	assert.True(t, manager.GetStatus().Ready)

	// 4. Test ListTools failure
	mock.listToolsErr = fmt.Errorf("list tools error")
	manager.manage(ctx, eventTypeTimer)

	status = manager.GetStatus()
	assert.False(t, status.Ready)
	assert.Contains(t, status.Message, "list tools error")

	// Reset
	mock.listToolsErr = nil
	manager.manage(ctx, eventTypeTimer)
	assert.True(t, manager.GetStatus().Ready)
}

func TestMCPManager_MetricsRecorded_OnSuccess(t *testing.T) {
	// use a real SDK MeterProvider with an in-memory reader so we can assert metric values
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(mp)
	defer otel.SetMeterProvider(noopmetric.NewMeterProvider())

	mock := &MockMCP{
		name:   "test-server",
		id:     "test-server",
		prefix: "",
		cfg:    &config.MCPServer{Name: "test-server"},
		tools: []mcp.Tool{
			validTool("tool-a"),
			validTool("tool-b"),
		},
		hasToolsCap: true,
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, time.Second*5, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	ctx := context.Background()
	manager.manage(ctx, eventTypeTimer)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	// find mcp_broker_discovery{status="success"}
	discoveryTotal := findCounterValue(t, rm, "mcp_broker_discovery", map[string]string{
		"server_name": "test-server",
		"status":      "success",
	})
	require.Equal(t, int64(1), discoveryTotal)

	// find mcp_broker_tools_discovered
	toolsDiscovered := findGaugeValue(t, rm, "mcp_broker_tools_discovered", map[string]string{
		"server_name": "test-server",
	})
	require.Equal(t, int64(2), toolsDiscovered)

	histCount := findHistogramCount(t, rm, "mcp_broker_discovery_duration_seconds", map[string]string{
		"server_name": "test-server",
	})
	require.Equal(t, uint64(1), histCount)

	bytesVal := findGaugeValue(t, rm, "mcp_broker_tools_list_response_bytes", map[string]string{
		"server_name": "test-server",
	})
	require.Greater(t, bytesVal, int64(0))
}

func TestMCPManager_MetricsRecorded_OnConnectionFailure(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(mp)
	defer otel.SetMeterProvider(noopmetric.NewMeterProvider())

	mock := &MockMCP{
		name:        "failing-server",
		id:          "failing-server",
		prefix:      "",
		cfg:         &config.MCPServer{Name: "failing-server"},
		connectErr:  fmt.Errorf("connection refused"),
		hasToolsCap: true,
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, time.Second*5, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	ctx := context.Background()
	manager.manage(ctx, eventTypeTimer)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	failures := findCounterValue(t, rm, "mcp_broker_upstream_connection_failures", map[string]string{
		"server_name": "failing-server",
	})
	require.Equal(t, int64(1), failures)

	discoveryFailure := findCounterValue(t, rm, "mcp_broker_discovery", map[string]string{
		"server_name": "failing-server",
		"status":      "failure",
	})
	require.Equal(t, int64(1), discoveryFailure)
}

// findCounterValue finds a counter metric by name and label set and returns its value.
func findCounterValue(t *testing.T, rm metricdata.ResourceMetrics, name string, labels map[string]string) int64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "metric %s is not a Sum[int64]", name)
			for _, dp := range data.DataPoints {
				if labelsMatch(dp.Attributes, labels) {
					return dp.Value
				}
			}
		}
	}
	t.Fatalf("metric %s with labels %v not found", name, labels)
	return 0
}

// findHistogramCount returns the data point count for a histogram metric matching the given labels.
func findHistogramCount(t *testing.T, rm metricdata.ResourceMetrics, name string, labels map[string]string) uint64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "metric %s is not a Histogram[float64]", name)
			for _, dp := range data.DataPoints {
				if labelsMatch(dp.Attributes, labels) {
					return dp.Count
				}
			}
		}
	}
	t.Fatalf("metric %s with labels %v not found", name, labels)
	return 0
}

// findGaugeValue finds a gauge metric by name and label set and returns its value.
func findGaugeValue(t *testing.T, rm metricdata.ResourceMetrics, name string, labels map[string]string) int64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "metric %s is not a Gauge[int64]", name)
			for _, dp := range data.DataPoints {
				if labelsMatch(dp.Attributes, labels) {
					return dp.Value
				}
			}
		}
	}
	t.Fatalf("metric %s with labels %v not found", name, labels)
	return 0
}

func TestMCPManager_adjustTickerFromTTL(t *testing.T) {
	tests := []struct {
		name            string
		protocolVersion string
		ttlMs           int
		wantInterval    time.Duration
		wantAdjusted    bool
	}{
		{
			name:            "2026 upstream with TTL above default",
			protocolVersion: "2026-07-28",
			ttlMs:           300000,
			wantInterval:    5 * time.Minute,
			wantAdjusted:    true,
		},
		{
			name:            "2026 upstream with TTL below default is clamped",
			protocolVersion: "2026-07-28",
			ttlMs:           10000,
			wantInterval:    DefaultTickerInterval,
			wantAdjusted:    false,
		},
		{
			name:            "2026 upstream with TTL zero is immediately stale",
			protocolVersion: "2026-07-28",
			ttlMs:           0,
			wantInterval:    DefaultTickerInterval,
			wantAdjusted:    false,
		},
		{
			name:            "2026 upstream with negative TTL is ignored",
			protocolVersion: "2026-07-28",
			ttlMs:           -1,
			wantInterval:    DefaultTickerInterval,
			wantAdjusted:    false,
		},
		{
			name:            "2026 upstream with TTL equal to default",
			protocolVersion: "2026-07-28",
			ttlMs:           int(DefaultTickerInterval / time.Millisecond),
			wantInterval:    DefaultTickerInterval,
			wantAdjusted:    false,
		},
		{
			name:            "2025 upstream TTL is ignored",
			protocolVersion: "2025-11-25",
			ttlMs:           300000,
			wantInterval:    DefaultTickerInterval,
			wantAdjusted:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
			mock := newMockMCP("test-server", "test_")
			mock.protocolVersion = tt.protocolVersion
			mock.toolsCacheMeta = CacheMetadata{TTLMs: tt.ttlMs}
			mock.tools = []mcp.Tool{validTool("tool1")}
			mock.hasToolsCap = false
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			manager.manage(context.Background(), eventTypeTimer)

			assert.Equal(t, tt.wantInterval, manager.tickerInterval, "ticker interval")
			if tt.wantAdjusted {
				assert.NotEqual(t, DefaultTickerInterval, manager.tickerInterval, "should have adjusted from default")
			}
		})
	}
}

// a session-less 2025 upstream is stateless but sends no TTL hint, so it must
// stay out of TTL-based tick adjustment: adjusting would replace the configured
// interval with the default.
func TestMCPManager_SessionlessUpstreamKeepsConfiguredTicker(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("stateless-2025", "s25_")
	mock.protocolVersion = "2025-03-26"
	mock.sessionless = true
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasToolsCap = false
	configured := 5 * time.Minute
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, configured, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	assert.Equal(t, configured, manager.tickerInterval, "ticker interval")
}

// the 2026 poll interval follows the shortest TTL across tools and served
// prompts; a TTL of 0 means immediately stale and wins.
func TestMCPManager_adjustTickerFromTTL_ToolsAndPrompts(t *testing.T) {
	tests := []struct {
		name             string
		toolsTTLMs       int
		promptsTTLMs     int
		promptsNotServed bool
		wantInterval     time.Duration
	}{
		{name: "prompt TTL shorter than tool TTL", toolsTTLMs: 3600000, promptsTTLMs: 300000, wantInterval: 5 * time.Minute},
		{name: "tool TTL shorter than prompt TTL", toolsTTLMs: 300000, promptsTTLMs: 3600000, wantInterval: 5 * time.Minute},
		{name: "zero tool TTL wins over long prompt TTL", toolsTTLMs: 0, promptsTTLMs: 3600000, wantInterval: DefaultTickerInterval},
		{name: "zero prompt TTL wins over long tool TTL", toolsTTLMs: 3600000, promptsTTLMs: 0, wantInterval: DefaultTickerInterval},
		{name: "negative prompt TTL falls back to default", toolsTTLMs: 300000, promptsTTLMs: -1, wantInterval: DefaultTickerInterval},
		{name: "both zero falls back to default", toolsTTLMs: 0, promptsTTLMs: 0, wantInterval: DefaultTickerInterval},
		{name: "short prompt TTL clamped to default", toolsTTLMs: 3600000, promptsTTLMs: 10000, wantInterval: DefaultTickerInterval},
		{name: "prompt TTL ignored when prompts not served", toolsTTLMs: 3600000, promptsTTLMs: 0, promptsNotServed: true, wantInterval: time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
			mock := newMockMCP("test-server", "test_")
			mock.protocolVersion = "2026-07-28"
			mock.toolsCacheMeta = CacheMetadata{TTLMs: tt.toolsTTLMs}
			mock.promptsCacheMeta = CacheMetadata{TTLMs: tt.promptsTTLMs}
			mock.tools = []mcp.Tool{validTool("tool1")}
			mock.prompts = []mcp.Prompt{{Name: "prompt1"}}
			mock.hasPromptsCap = !tt.promptsNotServed
			manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			manager.manage(context.Background(), eventTypeTimer)

			assert.Equal(t, tt.wantInterval, manager.tickerInterval, "ticker interval")
		})
	}
}

// an upstream that renegotiates below 2026 must return to the configured
// interval without jitter, not keep the TTL-derived one.
func TestMCPManager_manage_DowngradeRestoresConfiguredInterval(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.protocolVersion = "2026-07-28"
	mock.toolsCacheMeta = CacheMetadata{TTLMs: 3600000}
	mock.promptsCacheMeta = CacheMetadata{TTLMs: 3600000}
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.prompts = []mcp.Prompt{{Name: "prompt1"}}
	mock.hasPromptsCap = true
	configured := 2 * time.Minute
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), newMockPromptsAdderDeleter(), logger, configured, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)
	require.Equal(t, time.Hour, manager.tickerInterval)
	require.True(t, manager.ttlPolling)

	mock.protocolVersion = "2025-11-25"
	manager.manage(context.Background(), eventTypeTimer)

	assert.Equal(t, configured, manager.tickerInterval, "configured interval restored")
	assert.False(t, manager.ttlPolling, "ttl polling cleared")
	assert.Equal(t, configured, manager.nextPollInterval(), "no jitter after downgrade")
}

// a cached prompt TTL must not affect polling after prompt support disappears.
func TestMCPManager_manage_IgnoresPromptTTLWhenPromptSupportDisappears(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.protocolVersion = "2026-07-28"
	mock.toolsCacheMeta = CacheMetadata{TTLMs: 3600000}
	mock.promptsCacheMeta = CacheMetadata{TTLMs: 0}
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasPromptsCap = true
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)
	require.Equal(t, DefaultTickerInterval, manager.tickerInterval)

	mock.hasPromptsCap = false
	manager.manage(context.Background(), eventTypeTimer)

	assert.Equal(t, time.Hour, manager.tickerInterval)
}

type recordingTicker struct {
	channel       chan time.Time
	resetInterval time.Duration
}

func (ticker *recordingTicker) Chan() <-chan time.Time {
	return ticker.channel
}

func (ticker *recordingTicker) Reset(interval time.Duration) {
	ticker.resetInterval = interval
}

func (ticker *recordingTicker) Stop() {}

// resetBackoff must schedule the TTL-derived interval with upward jitter.
func TestMCPManager_resetBackoff_UsesTTLJitter(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.protocolVersion = "2026-07-28"
	mock.toolsCacheMeta = CacheMetadata{TTLMs: 300000}
	mock.tools = []mcp.Tool{validTool("tool1")}
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)
	require.Equal(t, 5*time.Minute, manager.tickerInterval)
	require.True(t, manager.ttlPolling)

	base := manager.tickerInterval
	ticker := &recordingTicker{channel: make(chan time.Time, 1)}
	manager.ticker.Stop()
	manager.ticker = ticker

	var jitterBase time.Duration
	var jitterFactor float64
	manager.jitter = func(interval time.Duration, factor float64) time.Duration {
		jitterBase = interval
		jitterFactor = factor
		return interval + interval/20
	}

	manager.resetBackoff()

	assert.Equal(t, base, jitterBase)
	assert.Equal(t, ttlPollJitter, jitterFactor)
	assert.Equal(t, base+base/20, ticker.resetInterval)
}

func TestMCPManager_manage_LargeTTLDoesNotPanic(t *testing.T) {
	ttlMs := int64(9_000_000_000_000)
	if int64(int(ttlMs)) != ttlMs {
		t.Skip("int cannot represent the overflow-triggering TTL")
	}

	mock := newMockMCP("test-server", "")
	mock.protocolVersion = "2026-07-28"
	mock.toolsCacheMeta = CacheMetadata{TTLMs: int(ttlMs)}
	mock.hasToolsCap = false
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, slog.Default(), 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	require.NotPanics(t, func() {
		manager.manage(context.Background(), eventTypeTimer)
	})
	assert.Equal(t, maxTTLInterval, manager.tickerInterval, "large TTL is capped before duration conversion")
}

// 2025 upstreams keep their configured interval exactly, without jitter.
func TestMCPManager_nextPollInterval_NoJitterFor2025(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.protocolVersion = "2025-11-25"
	mock.tools = []mcp.Tool{validTool("tool1")}
	configured := 2 * time.Minute
	manager, err := NewUpstreamMCPManager(mock, newMockToolsAdderDeleter(), nil, logger, configured, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)

	for range 10 {
		assert.Equal(t, configured, manager.nextPollInterval())
	}
}

func TestMCPManager_adjustTickerFromTTL_ResetOnZero(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	mock := newMockMCP("test-server", "test_")
	mock.protocolVersion = "2026-07-28"
	mock.toolsCacheMeta = CacheMetadata{TTLMs: 300000}
	mock.tools = []mcp.Tool{validTool("tool1")}
	mock.hasToolsCap = false
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, nil, logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(context.Background(), eventTypeTimer)
	require.Equal(t, 5*time.Minute, manager.tickerInterval, "should adopt upstream TTL")

	mock.toolsCacheMeta = CacheMetadata{TTLMs: 0}
	manager.manage(context.Background(), eventTypeTimer)
	assert.Equal(t, DefaultTickerInterval, manager.tickerInterval, "should fall back to default when TTL disappears")
}

func labelsMatch(attrs attribute.Set, want map[string]string) bool {
	for k, v := range want {
		val, ok := attrs.Value(attribute.Key(k))
		if !ok || val.AsString() != v {
			return false
		}
	}
	return true
}

// a stateless upstream that goes down after connecting is only observed through
// failed tools/list calls: Connect returns early on the live session and Ping
// is a no-op for stateless upstreams. Failures that never reached the upstream
// must still reach the failure threshold, as a failed ping does for a stateful
// upstream. An upstream that answers with a JSON-RPC error is up and keeps its
// tools (#1702).
func TestMCPManager_manage_StatelessListToolsFailures(t *testing.T) {
	rejected := &jsonrpc.Error{Code: -32005, Message: "rejected by transport"}
	tests := []struct {
		name      string
		err       error
		wantTools int
	}{
		{"EOF", fmt.Errorf(`calling "tools/list": sending "tools/list": %w: Post "http://mock/mcp": %w`, rejected, io.EOF), 0},
		{"connection closed", fmt.Errorf(`%w: calling "tools/list": client is closing`, mcp.ErrConnectionClosed), 0},
		{"deadline", fmt.Errorf(`calling "tools/list": %w`, context.DeadlineExceeded), 0},
		{"unreadable body", errors.New(`calling "tools/list": failed to read body: unexpected EOF`), 0},
		{"JSON-RPC error from the upstream", fmt.Errorf(`calling "tools/list": %w`, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "database unavailable"}), 1},
		{"page limit", fmt.Errorf(`%w: tools/list from upstream "test-server" exceeded %d pages`, ErrPageLimitExceeded, MaxListPages), 1},
		// the sdk wraps the upstream's error in ErrRejected too when the status is not 2xx
		{"JSON-RPC error with a 400", fmt.Errorf(`calling "tools/list": %w: %w: Bad Request`, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad cursor"}, rejected), 1},
		// an upstream can send the codes the sdk uses for its own errors
		{"upstream sends -32005", fmt.Errorf(`calling "tools/list": %w`, &jsonrpc.Error{Code: -32005, Message: "quota exceeded"}), 1},
		{"upstream sends -32005 with a 400", fmt.Errorf(`calling "tools/list": %w: %w: Bad Request`, &jsonrpc.Error{Code: -32005, Message: "quota exceeded"}, rejected), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
			ctx := context.Background()
			mock := newMockMCP("test-server", "test_")
			mock.sessionless = true
			mock.tools = []mcp.Tool{validTool("tool1")}
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(mock, gateway, newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			manager.manage(ctx, eventTypeTimer)
			require.Len(t, gateway.tools, 1)

			mock.listToolsErr = tt.err
			for range maxConsecutiveFailures + 2 {
				manager.manage(ctx, eventTypeTimer)
			}
			assert.Len(t, gateway.tools, tt.wantTools)
			assert.False(t, manager.status.Ready)
		})
	}
}

// a stateful upstream answered a real ping, so a tools/list that gets no
// answer must not count towards dropping its tools.
func TestMCPManager_manage_StatefulListToolsFailuresKeepTools(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()
	mock := newMockMCP("test-server", "test_")
	mock.tools = []mcp.Tool{validTool("tool1")}
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)
	require.False(t, mock.UsesStatelessProtocol())

	manager.manage(ctx, eventTypeTimer)
	require.Len(t, gateway.tools, 1)

	mock.listToolsErr = fmt.Errorf(`calling "tools/list": sending "tools/list": %w: %w`, &jsonrpc.Error{Code: -32005, Message: "rejected by transport"}, io.EOF)
	for range maxConsecutiveFailures + 2 {
		manager.manage(ctx, eventTypeTimer)
	}
	assert.Len(t, gateway.tools, 1)
	assert.Zero(t, manager.consecutiveFailures)
}

// a pass driven by a prompt notification does not list tools, and the ping
// of a stateless upstream checks nothing, so it must not clear the failures
// counted by unanswered tools/list calls.
func TestMCPManager_manage_StatelessPromptPassKeepsListFailures(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()
	mock := newMockMCP("test-server", "test_")
	mock.sessionless = true
	mock.tools = []mcp.Tool{validTool("tool1")}
	gateway := newMockToolsAdderDeleter()
	manager, err := NewUpstreamMCPManager(mock, gateway, newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
	require.NoError(t, err)

	manager.manage(ctx, eventTypeTimer)
	require.Len(t, gateway.tools, 1)

	mock.listToolsErr = fmt.Errorf(`calling "tools/list": %w`, &jsonrpc.Error{Code: -32005, Message: "rejected by transport"})
	for range maxConsecutiveFailures {
		manager.manage(ctx, eventTypeTimer)
		manager.manage(ctx, eventTypePromptNotification)
	}
	assert.Empty(t, gateway.tools)
}

// the same, end to end: a real stateless upstream whose tools/list calls fail
// at the HTTP layer after the manager has listed its tools once (#1702).
func TestMCPManager_manage_StatelessListToolsFailuresOverHTTP(t *testing.T) {
	// a 2025 upstream does not answer the 2026 listen probe; don't wait 5s on
	// every reconnect for it
	oldListen := defaultListenHeaderTimeout
	defaultListenHeaderTimeout = 100 * time.Millisecond
	defer func() { defaultListenHeaderTimeout = oldListen }()

	tests := []struct {
		name      string
		fail      func(w http.ResponseWriter, id string)
		wantTools int
	}{
		{"connection dropped", func(w http.ResponseWriter, _ string) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, 0},
		{"truncated body", func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":`))
		}, 0},
		{"JSON-RPC error with a 400", func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad cursor"}}`))
		}, 1},
		{"upstream sends -32005 with a 200", func(w http.ResponseWriter, id string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32005,"message":"upstream says no"}}`))
		}, 1},
		// the sdk turns this into mcp.ErrConnectionClosed without the JSON-RPC
		// error, the same as a local close, so it can only count as no answer
		{"upstream sends -32003 with a 200", func(w http.ResponseWriter, id string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32003,"message":"going away"}}`))
		}, 0},
		{"upstream sends -32005 with a 400", func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"upstream says no"}}`))
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := mcp.NewServer(&mcp.Implementation{Name: "stateless", Version: "0.0.1"}, nil)
			srv.AddTool(&mcp.Tool{Name: "t1", InputSchema: json.RawMessage(`{"type":"object"}`)},
				func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				})
			upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
				&mcp.StreamableHTTPOptions{Stateless: true}))
			t.Cleanup(upstream.Close)
			var failing atomic.Bool
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if failing.Load() && bytes.Contains(body, []byte(`"tools/list"`)) {
					var m struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(body, &m)
					tt.fail(w, string(m.ID))
					return
				}
				req, _ := http.NewRequestWithContext(r.Context(), r.Method, upstream.URL+r.URL.Path, bytes.NewReader(body)) //nolint:gosec // proxies to the local httptest upstream
				req.Header = r.Header.Clone()
				resp, err := http.DefaultClient.Do(req) //nolint:gosec // proxies to the local httptest upstream
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				defer func() { _ = resp.Body.Close() }()
				for k, vs := range resp.Header {
					w.Header()[k] = vs
				}
				w.WriteHeader(resp.StatusCode)
				_, _ = io.Copy(w, resp.Body)
			}))
			t.Cleanup(proxy.Close)

			logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			up := NewUpstreamMCP(&config.MCPServer{Name: "stateless", URL: proxy.URL, Prefix: "test_"}, "", logger)
			t.Cleanup(func() { _ = up.Disconnect() })
			gateway := newMockToolsAdderDeleter()
			manager, err := NewUpstreamMCPManager(up, gateway, newMockPromptsAdderDeleter(), logger, 0, InvalidToolPolicyFilterOut)
			require.NoError(t, err)

			manager.manage(ctx, eventTypeTimer)
			require.Len(t, gateway.tools, 1)

			failing.Store(true)
			for range maxConsecutiveFailures + 2 {
				manager.manage(ctx, eventTypeTimer)
			}
			assert.Len(t, gateway.tools, tt.wantTools)
		})
	}
}
