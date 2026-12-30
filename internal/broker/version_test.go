package broker

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestBroker_ServerSupportsVersion(t *testing.T) {
	broker := NewBroker(slog.Default()).(*mcpBrokerImpl)

	// create a mock manager with protocol version set
	mgr := &mockActiveServer{
		supportedVersions: []string{"2025-11-25", "2026-07-28"},
	}

	serverID := config.UpstreamMCPID("test-server")
	broker.mcpServers[serverID] = mgr

	// test that the broker can query versions
	if !broker.ServerSupportsVersion(serverID, "2025-11-25") {
		t.Error("ServerSupportsVersion(2025-11-25) = false, want true")
	}

	if !broker.ServerSupportsVersion(serverID, "2026-07-28") {
		t.Error("ServerSupportsVersion(2026-07-28) = false, want true")
	}

	if broker.ServerSupportsVersion(serverID, "9999-99-99") {
		t.Error("ServerSupportsVersion(9999-99-99) = true, want false")
	}

	// test unknown server
	if broker.ServerSupportsVersion("unknown", "2025-11-25") {
		t.Error("ServerSupportsVersion for unknown server = true, want false")
	}

	// test caching: second call should use cached value
	if !broker.ServerSupportsVersion(serverID, "2025-11-25") {
		t.Error("ServerSupportsVersion(2025-11-25) on second call = false, want true")
	}
}

// mockActiveServer implements upstream.ActiveMCPServer for testing
type mockActiveServer struct {
	supportedVersions   []string
	listResourcesResult *mcp.ListResourcesResult
	listResourcesErr    error
	returnNilResources  bool // when true, ListResources returns (nil, nil)
	returnNilResult     bool // when true, ListResources returns (nil, err) instead of empty struct
}

func (m *mockActiveServer) Stop()           {}
func (m *mockActiveServer) MCPName() string { return "mock" }
func (m *mockActiveServer) GetStatus() upstream.ServerValidationStatus {
	return upstream.ServerValidationStatus{}
}
func (m *mockActiveServer) GetManagedTools() []mcp.Tool           { return nil }
func (m *mockActiveServer) GetServedManagedTool(string) *mcp.Tool { return nil }
func (m *mockActiveServer) GetToolHints(string) (upstream.ToolHints, bool) {
	return upstream.ToolHints{}, false
}
func (m *mockActiveServer) GetManagedPrompts() []mcp.Prompt           { return nil }
func (m *mockActiveServer) GetServedManagedPrompt(string) *mcp.Prompt { return nil }
func (m *mockActiveServer) Config() config.MCPServer                  { return config.MCPServer{} }
func (m *mockActiveServer) SupportedVersions() []string               { return m.supportedVersions }
func (m *mockActiveServer) SupportsVersion(v string) bool {
	for _, ver := range m.supportedVersions {
		if ver == v {
			return true
		}
	}
	return false
}
func (m *mockActiveServer) IsEnabled() bool { return true }
func (m *mockActiveServer) ToolsCacheMetadata() upstream.CacheMetadata {
	return upstream.CacheMetadata{}
}
func (m *mockActiveServer) PromptsCacheMetadata() upstream.CacheMetadata {
	return upstream.CacheMetadata{}
}
func (m *mockActiveServer) SupportsResources() bool { return false }
func (m *mockActiveServer) ListResources(context.Context) (*mcp.ListResourcesResult, error) {
	if m.returnNilResources {
		return nil, nil //nolint:nilnil
	}
	if m.returnNilResult {
		return nil, m.listResourcesErr
	}
	if m.listResourcesErr != nil {
		return nil, m.listResourcesErr
	}
	if m.listResourcesResult != nil {
		return m.listResourcesResult, nil
	}
	return &mcp.ListResourcesResult{}, nil
}

type namedMockServer struct {
	mockActiveServer
	name    string
	enabled bool
}

func (m *namedMockServer) Config() config.MCPServer { return config.MCPServer{Name: m.name} }
func (m *namedMockServer) IsEnabled() bool          { return m.enabled }

func TestDiscoveredProtocolVersions(t *testing.T) {
	broker := &mcpBrokerImpl{mcpServers: map[config.UpstreamMCPID]upstream.ActiveMCPServer{
		"a": &namedMockServer{mockActiveServer: mockActiveServer{supportedVersions: []string{"2025-11-25", "2026-07-28"}}, name: "ns/a", enabled: true},
		// not yet connected: no versions known
		"b": &namedMockServer{name: "ns/b", enabled: true},
		"c": &namedMockServer{mockActiveServer: mockActiveServer{supportedVersions: []string{"2025-11-25"}}, name: "ns/c", enabled: false},
	}}
	got := broker.DiscoveredProtocolVersions()
	if len(got) != 1 || len(got["ns/a"]) != 2 {
		t.Fatalf("DiscoveredProtocolVersions() = %v, want only ns/a with two versions", got)
	}
}

// regression (#1721): the versions cached on the first connect were kept when a
// reconnect changed them, so tools/list and server/discover disagreed with the
// routing table.
func TestOnUpstreamVersionsChanged_RefreshesDerivedState(t *testing.T) {
	serverID := config.UpstreamMCPID("server1")
	tests := []struct {
		name          string
		before, after []string
		wantStateless int
	}{
		{name: "gains 2026", before: []string{"2025-11-25"}, after: []string{"2025-11-25", "2026-07-28"}, wantStateless: 1},
		{name: "loses 2026", before: []string{"2025-11-25", "2026-07-28"}, after: []string{"2025-11-25"}, wantStateless: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBroker(slog.Default(), WithDiscoveryToolsEnabled(false)).(*mcpBrokerImpl)
			mgr := &mockActiveServer{supportedVersions: tt.before}
			b.mcpServers[serverID] = mgr
			b.gatewayServer.AddTools(upstream.GatewayTool{
				Tool:    mcp.Tool{Name: "tool1", InputSchema: objectSchema, Meta: map[string]any{"kuadrant/id": string(serverID)}},
				Handler: upstream.NoopToolHandler,
			})
			require.Len(t, b.statelessTools.Load().serverIDs, 1-tt.wantStateless)

			mgr.supportedVersions = tt.after
			b.onUpstreamVersionsChanged(serverID)

			require.Equal(t, slices.Contains(tt.after, protocol.Version2026), b.ServerSupportsVersion(serverID, protocol.Version2026))
			require.Equal(t, tt.after, b.computeGatewaySupportedVersions())
			require.Len(t, b.statelessTools.Load().serverIDs, tt.wantStateless)
			require.Len(t, b.statefulTools.Load().serverIDs, 1)
		})
	}
}

// a manager that was already deregistered must not bring its versions back
func TestOnUpstreamVersionsChanged_IgnoresUnknownServer(t *testing.T) {
	b := NewBroker(slog.Default(), WithDiscoveryToolsEnabled(false)).(*mcpBrokerImpl)
	b.onUpstreamVersionsChanged("gone")
	require.Nil(t, b.computeGatewaySupportedVersions())
}

// covers the wiring: a connecting manager replaces versions cached earlier
func TestOnConfigChange_ConnectReplacesCachedVersions(t *testing.T) {
	up := fakeUpstream(t, "t1", "sess", 0)
	defer up.Close()

	b := NewBroker(slog.Default(), WithDiscoveryToolsEnabled(false)).(*mcpBrokerImpl)
	server := &config.MCPServer{Name: "server-one", URL: up.URL, Prefix: "s1_"}
	b.serverVersions.Store(server.ID(), []string{protocol.Version2026})

	b.OnConfigChange(context.Background(), &config.MCPServersConfig{Servers: []*config.MCPServer{server}})

	require.Eventually(t, func() bool {
		return !b.ServerSupportsVersion(server.ID(), protocol.Version2026) && b.ServerSupportsVersion(server.ID(), "2025-03-26")
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, b.Shutdown(context.Background()))
}

// rebuilding under mcpLock must not take the lock again: a waiting writer
// blocks the nested read lock, and both goroutines hang.
func TestOnUpstreamVersionsChanged_WaitingWriterDoesNotDeadlock(t *testing.T) {
	b := NewBroker(slog.Default(), WithDiscoveryToolsEnabled(false)).(*mcpBrokerImpl)
	b.serverVersions.Store(config.UpstreamMCPID("changed"), []string{"2025-11-25"})
	b.mcpServers["changed"] = &mockActiveServer{supportedVersions: []string{"2025-11-25", "2026-07-28"}}

	// the rebuild reads the uncached server's versions while a writer waits
	writerDone := make(chan struct{})
	b.mcpServers["uncached"] = &hookedVersionsServer{onRoutingRefresh: func() {
		go func() {
			b.mcpLock.Lock()
			defer b.mcpLock.Unlock()
			close(writerDone)
		}()
		// TryRLock fails once a writer is waiting
		for b.mcpLock.TryRLock() {
			b.mcpLock.RUnlock()
			time.Sleep(time.Millisecond)
		}
	}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.onUpstreamVersionsChanged("changed")
	}()
	for _, ch := range []chan struct{}{done, writerDone} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: rebuild re-entered mcpLock while a writer was waiting")
		}
	}
}

// hookedVersionsServer runs a hook the first time the routing table reads it
type hookedVersionsServer struct {
	mockActiveServer
	once             sync.Once
	onRoutingRefresh func()
}

func (s *hookedVersionsServer) SupportsVersion(string) bool {
	s.once.Do(s.onRoutingRefresh)
	return false
}

// a rebuild that read the old versions must not publish after the rebuild a
// version change triggered.
func TestRebuildProtocolCaches_OlderRebuildDoesNotPublishLast(t *testing.T) {
	b := NewBroker(slog.Default(), WithDiscoveryToolsEnabled(false)).(*mcpBrokerImpl)
	id := config.UpstreamMCPID("server1")
	paused, resume := make(chan struct{}), make(chan struct{})
	server := &pausingSchemaServer{
		negotiatedMockServer: negotiatedMockServer{
			mockActiveServer: mockActiveServer{supportedVersions: []string{"2025-11-25", "2026-07-28"}},
			negotiated:       "2026-07-28",
		},
		pause: func() {
			close(paused)
			<-resume
		},
	}
	b.serverVersions.Store(id, []string{"2025-11-25"})
	for _, name := range []string{"one", "two"} {
		b.gatewayServer.AddTools(upstream.GatewayTool{
			Tool:    mcp.Tool{Name: name, InputSchema: objectSchema, Meta: map[string]any{"kuadrant/id": string(id)}},
			Handler: upstream.NoopToolHandler,
		})
	}

	// registered last: adding tools rebuilds the caches too
	b.mcpServers[id] = server

	// pauses on the second tool, with the first already sorted by the old versions
	older := make(chan struct{})
	go func() {
		defer close(older)
		b.mcpLock.RLock()
		defer b.mcpLock.RUnlock()
		b.rebuildProtocolCaches()
	}()
	<-paused

	newer := make(chan struct{})
	go func() {
		defer close(newer)
		b.onUpstreamVersionsChanged(id)
	}()
	// let the newer rebuild finish, or wait for the older one
	select {
	case <-newer:
	case <-time.After(200 * time.Millisecond):
	}
	close(resume)
	<-older
	<-newer

	require.Len(t, b.toolsForProtocol(true), 2)
}

// pausingSchemaServer runs pause on the second StatefulOutputSchema call
type pausingSchemaServer struct {
	negotiatedMockServer
	calls atomic.Int32
	pause func()
}

func (s *pausingSchemaServer) StatefulOutputSchema(served string) (any, bool) {
	if s.calls.Add(1) == 2 {
		s.pause()
	}
	return s.negotiatedMockServer.StatefulOutputSchema(served)
}
