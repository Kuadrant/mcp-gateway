package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/routing"
	"github.com/Kuadrant/mcp-gateway/internal/tests/server2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// MCPPort is the port the test server should listen on (TODO make dynamic?)
	MCPPort = "8088"

	// MCPAddr is the URL the client will use to contact the test server
	MCPAddr = "http://localhost:8088/mcp"

	// MCPAddrForgetAddr is the URL the client will use to force the server to forget a session
	MCPAddrForgetAddr = "http://localhost:8088/admin/forget"
)

var logger = slog.New(slog.NewTextHandler(os.Stdout, nil))

// mockGateway is a no-op ToolsAdderDeleter/PromptsAdderDeleter for tests that don't need real gateway behaviour.
type mockGateway struct{}

func newMockGateway() *mockGateway                                     { return &mockGateway{} }
func (m *mockGateway) AddTools(_ ...upstream.GatewayTool)              {}
func (m *mockGateway) DeleteTools(_ ...string)                         {}
func (m *mockGateway) ListTools() map[string]*upstream.GatewayTool     { return nil }
func (m *mockGateway) NotifyMetadataChanged()                          {}
func (m *mockGateway) AddPrompts(_ ...upstream.GatewayPrompt)          {}
func (m *mockGateway) DeletePrompts(_ ...string)                       {}
func (m *mockGateway) ListPrompts() map[string]*upstream.GatewayPrompt { return nil }

// TestMain starts an MCP server that we will run actual tests against
func TestMain(m *testing.M) {
	// Start an MCP server to test our broker client logic
	startFunc, shutdownFunc, err := server2.RunServer("http", MCPPort)

	if err != nil {
		fmt.Fprintf(os.Stderr, "Server setup error: %v\n", err)
		os.Exit(1)
	}

	go func() {
		// Start the server in a Goroutine
		_ = startFunc()
	}()

	// wait for server to be ready
	time.Sleep(100 * time.Millisecond)

	code := m.Run()

	err = shutdownFunc()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Server shutdown error: %v\n", err)
		// Don't fail if the server doesn't shut down; it might have open clients
		// os.Exit(1)
	}

	os.Exit(code)
}

func TestOnConfigChange(t *testing.T) {
	b := NewBroker(logger)
	conf := &config.MCPServersConfig{}
	server1 := &config.MCPServer{
		Name:   "test1",
		URL:    MCPAddr,
		Prefix: "test1_",
	}
	virtualServer1 := &config.VirtualServer{
		Name:  "test/test",
		Tools: []string{"test"},
	}
	b.OnConfigChange(context.TODO(), conf)
	servers := b.RegisteredMCPServers()
	require.Equal(t, 0, len(servers))
	if _, ok := servers[server1.ID()]; ok {
		t.Fatalf("expected server 1 not to be registered")
	}

	conf.Servers = append(conf.Servers, server1)
	conf.VirtualServers = append(conf.VirtualServers, virtualServer1)
	b.OnConfigChange(context.TODO(), conf)
	servers = b.RegisteredMCPServers()
	require.Equal(t, 1, len(servers))
	if _, ok := servers[server1.ID()]; !ok {
		t.Fatalf("expected server 1 to be registered")
	}

	vs, err := b.GetVirtualServerByHeader("test/test")
	require.Nil(t, err, "error should be nil from GetVirtualServerByHeader")
	if vs.Name != "test/test" {
		t.Fatalf("expected virtual server to have same name")
	}
	if len(vs.Tools) != 1 && vs.Tools[0] != "test" {
		t.Fatalf("expected the virtual server to have the test tool listed")
	}

	conf.Servers = []*config.MCPServer{}
	b.OnConfigChange(context.TODO(), conf)
	servers = b.RegisteredMCPServers()
	require.Equal(t, 0, len(servers))
	if _, ok := servers[server1.ID()]; ok {
		t.Fatalf("expected server 1 not to be registered")
	}

	_ = b.Shutdown(context.Background())
}

func TestOnConfigChange_VirtualServerRemoval(t *testing.T) {
	b := NewBroker(logger)

	vs1 := &config.VirtualServer{Name: "ns/vs-one", Tools: []string{"tool_a"}}
	vs2 := &config.VirtualServer{Name: "ns/vs-two", Tools: []string{"tool_b"}}

	// register both virtual servers
	conf := &config.MCPServersConfig{}
	conf.VirtualServers = []*config.VirtualServer{vs1, vs2}
	b.OnConfigChange(context.TODO(), conf)

	_, err := b.GetVirtualServerByHeader("ns/vs-one")
	require.NoError(t, err, "vs-one should be present after first config")
	_, err = b.GetVirtualServerByHeader("ns/vs-two")
	require.NoError(t, err, "vs-two should be present after first config")

	// remove vs-one from the config (simulates MCPVirtualServer deletion)
	conf.VirtualServers = []*config.VirtualServer{vs2}
	b.OnConfigChange(context.TODO(), conf)

	_, err = b.GetVirtualServerByHeader("ns/vs-one")
	require.Error(t, err, "vs-one should be removed after config update")

	remaining, err := b.GetVirtualServerByHeader("ns/vs-two")
	require.NoError(t, err, "vs-two should still be present")
	require.Equal(t, "ns/vs-two", remaining.Name)

	// remove all virtual servers
	conf.VirtualServers = []*config.VirtualServer{}
	b.OnConfigChange(context.TODO(), conf)

	_, err = b.GetVirtualServerByHeader("ns/vs-two")
	require.Error(t, err, "vs-two should be removed after empty config")
}

var _ http.ResponseWriter = &simpleResponseWriter{}

type simpleResponseWriter struct {
	Status  int
	Body    []byte
	Headers []http.Header
}

func (srw *simpleResponseWriter) Header() http.Header {
	h := http.Header{}
	srw.Headers = append(srw.Headers, h)
	return h
}

func (srw *simpleResponseWriter) WriteHeader(status int) {
	srw.Status = status
}
func (srw *simpleResponseWriter) Write(b []byte) (int, error) {
	srw.Body = b
	return len(b), nil
}

func TestOauthResourceHandler(t *testing.T) {
	var (
		resourceName = "mcp gateway"
		resource     = "https://test.com/mcp"
		idp          = "https://idp.com"
		bearerMethod = "header"
		scopes       = "groups,audience,roles"
	)
	t.Setenv(envOAuthResourceName, resourceName)
	t.Setenv(envOAuthResource, resource)
	t.Setenv(envOAuthAuthorizationServers, idp)
	t.Setenv(envOAuthBearerMethodsSupported, bearerMethod)
	t.Setenv(envOAuthScopesSupported, scopes)

	r := &http.Request{
		Method: http.MethodGet,
	}
	pr := &ProtectedResourceHandler{Logger: logger}
	recorder := &simpleResponseWriter{}
	pr.Handle(recorder, r)
	if recorder.Status != 200 {
		t.Fatalf("expected 200 status code got %v", recorder.Status)
	}
	config := &OAuthProtectedResource{}
	if err := json.Unmarshal(recorder.Body, config); err != nil {
		t.Fatalf("unexpected error %s", err)
	}
	if !slices.Contains(config.AuthorizationServers, idp) {
		t.Fatalf("expected %s to be in %v", idp, config.AuthorizationServers)
	}
	if config.Resource != resource {
		t.Fatalf("expected resource to be %s but was %s", resource, config.Resource)
	}
	if config.ResourceName != resourceName {
		t.Fatalf("expected resource to be %s but was %s", resourceName, config.ResourceName)
	}
	if !slices.ContainsFunc(config.ScopesSupported, func(val string) bool {
		return slices.Contains(strings.Split(scopes, ","), val)
	}) {
		t.Fatalf("expected %s to be in %v", scopes, config.ScopesSupported)
	}
	if !slices.Contains(config.BearerMethodsSupported, bearerMethod) {
		t.Fatalf("expected %s to be in %v", bearerMethod, config.BearerMethodsSupported)
	}

}

func TestGetServerInfo(t *testing.T) {
	b := NewBroker(logger)

	// Attach phony tools to the upstreams
	bImpl, ok := b.(*mcpBrokerImpl)
	require.True(t, ok)
	bImpl.mcpServers["test1"] = upstream.NewActiveForTesting(createTestManager(t, "test1", "", []mcp.Tool{
		{Name: "pour_chocolate"},
	}))
	bImpl.mcpServers["test2"] = upstream.NewActiveForTesting(createTestManager(t, "test2", "", []mcp.Tool{
		{Name: "restore_from_tape"},
	}))
	bImpl.mcpServers["test3"] = upstream.NewActiveForTesting(createTestManager(t, "test3", "t", []mcp.Tool{
		{Name: "restore_from_tape"},
	}))
	bImpl.mcpServers["test4"] = upstream.NewActiveForTesting(createTestManager(t, "test4", "tt", []mcp.Tool{}))

	svr, err := b.GetServerInfo("pour_chocolate")
	require.NotNil(t, svr)
	require.NoError(t, err)
	require.Equal(t, "test1", svr.Name)

	svr, err = b.GetServerInfo("restore_from_tape")
	require.NotNil(t, svr)
	require.NoError(t, err)
	require.Equal(t, "test2", svr.Name)

	// We used a prefix so that this tool exists
	svr, err = b.GetServerInfo("trestore_from_tape")
	require.NotNil(t, svr)
	require.NoError(t, err)
	require.Equal(t, "test3", svr.Name)

	// There is no tool, even though the prefix matches
	svr, err = b.GetServerInfo("tt_orbit_mars")
	require.Error(t, err)
	require.Nil(t, svr)
}

func TestGetServerInfo_UserSpecificLongestPrefix(t *testing.T) {
	b := NewBroker(logger)
	bImpl, ok := b.(*mcpBrokerImpl)
	require.True(t, ok)

	// two user-specific servers with overlapping prefixes
	bImpl.mcpServers["short"] = upstream.NewActiveForTesting(createTestManager(t, "short", "gh_", []mcp.Tool{}))
	bImpl.mcpServers["long"] = upstream.NewActiveForTesting(createTestManager(t, "long", "gh_repos_", []mcp.Tool{}))

	// mark both as user-specific so prefix fallback is used
	for id, srv := range bImpl.mcpServers {
		cfg := srv.Config()
		cfg.UserSpecificList = true
		bImpl.mcpServers[id] = upstream.NewActiveForTesting(createTestManagerFromConfig(t, cfg))
	}

	svr, err := b.GetServerInfo("gh_repos_search")
	require.NoError(t, err)
	require.NotNil(t, svr)
	require.Equal(t, "long", svr.Name, "should match longest prefix gh_repos_ not gh_")

	svr, err = b.GetServerInfo("gh_stars")
	require.NoError(t, err)
	require.NotNil(t, svr)
	require.Equal(t, "short", svr.Name, "should match gh_ when gh_repos_ doesn't match")
}

func TestGetServerInfoByResource(t *testing.T) {
	b := NewBroker(logger)
	bImpl, ok := b.(*mcpBrokerImpl)
	require.True(t, ok)

	bImpl.mcpServers["short"] = upstream.NewActiveForTesting(createTestManager(t, "short", "gh_", []mcp.Tool{}))
	bImpl.mcpServers["long"] = upstream.NewActiveForTesting(createTestManager(t, "long", "gh_repos_", []mcp.Tool{}))
	bImpl.mcpServers["noprefix"] = upstream.NewActiveForTesting(createTestManager(t, "noprefix", "", []mcp.Tool{}))

	svr, err := bImpl.GetServerInfoByResource("ui://gh_repos_search.html")
	require.NoError(t, err)
	require.NotNil(t, svr)
	assert.Equal(t, "long", svr.Name, "should match longest prefix gh_repos_ not gh_")

	svr, err = bImpl.GetServerInfoByResource("ui://gh_stars.html")
	require.NoError(t, err)
	require.NotNil(t, svr)
	assert.Equal(t, "short", svr.Name, "should match gh_ when gh_repos_ doesn't match")

	svr, err = bImpl.GetServerInfoByResource("ui://unregistered_thing.html")
	require.Error(t, err)
	assert.Nil(t, svr)

	// a registered server with no prefix must never match, even for a uri
	// that happens to start with its (empty) prefix
	svr, err = bImpl.GetServerInfoByResource("ui://anything.html")
	require.Error(t, err)
	assert.Nil(t, svr)
}

func TestResourceAuthority_MalformedURIFallsBackToRawString(t *testing.T) {
	// url.Parse rejects control characters; the authority extraction should
	// fall back to the original string rather than erroring, since callers
	// (GetServerInfoByResource) just want something to prefix-match against.
	malformed := "ui://\x7fbad"
	assert.Equal(t, malformed, routing.ResourceAuthority(malformed))
}

// createTestManagerMCP is createTestManager but also returns the underlying
// MCPServer so tests can seed tool hints.
func createTestManagerMCP(t *testing.T, serverName, prefix string, tools []mcp.Tool) (*upstream.MCPServer, *upstream.MCPManager) {
	t.Helper()
	mcpServer := upstream.NewUpstreamMCP(&config.MCPServer{
		Name:   serverName,
		Prefix: prefix,
		URL:    "http://test.local/mcp",
	}, "", nil)
	manager, err := upstream.NewUpstreamMCPManager(mcpServer, newMockGateway(), nil, slog.Default(), 0, upstream.InvalidToolPolicyFilterOut)
	require.NoError(t, err)
	manager.SetToolsForTesting(tools)
	return mcpServer, manager
}

func createTestManagerFromConfig(t *testing.T, cfg config.MCPServer) *upstream.MCPManager {
	t.Helper()
	mcpServer := upstream.NewUpstreamMCP(&cfg, "", nil)
	manager, err := upstream.NewUpstreamMCPManager(mcpServer, newMockGateway(), nil, slog.Default(), 0, upstream.InvalidToolPolicyFilterOut)
	require.NoError(t, err)
	return manager
}

func TestToolHints(t *testing.T) {
	b := NewBroker(logger,
		WithEnforceCapabilityFilter(true),
		WithManagerTickerInterval(time.Microsecond),
		WithTrustedHeadersPublicKey("abc"))
	require.NotNil(t, b)
	require.NotNil(t, b.MCPServer())

	// Attach phony tools to the upstreams
	bImpl, ok := b.(*mcpBrokerImpl)
	require.True(t, ok)
	mcpServer, manager := createTestManagerMCP(t, "test1", "", []mcp.Tool{
		{Name: "get_status"},
		{Name: "pour_chocolate"},
		{Name: "check_gauge"},
	})
	// hints as harvested from the raw upstream tools/list: explicit values
	// and absent (nil) hints must both survive
	boolPtr := func(v bool) *bool { return &v }
	mcpServer.SetToolHintsForTesting(map[string]upstream.ToolHints{
		"get_status": {
			ReadOnlyHint:   boolPtr(true),
			IdempotentHint: boolPtr(true),
			Raw:            []byte(`{"readOnlyHint":true,"idempotentHint":true}`),
		},
		"pour_chocolate": {
			ReadOnlyHint:   boolPtr(false),
			IdempotentHint: boolPtr(false),
			Raw:            []byte(`{"readOnlyHint":false,"idempotentHint":false}`),
		},
		// check_gauge has no harvested hints: all unspecified
	})
	bImpl.mcpServers["test1"] = upstream.NewActiveForTesting(manager)

	testCases := []struct {
		name       string
		serverName config.UpstreamMCPID
		toolName   string
		shouldFail bool
		readOnly   *bool
		idempotent *bool
	}{
		{
			name:       "status tool explicit true",
			serverName: "test1",
			toolName:   "get_status",
			readOnly:   boolPtr(true),
			idempotent: boolPtr(true),
		},
		{
			name:       "pour tool explicit false",
			serverName: "test1",
			toolName:   "pour_chocolate",
			readOnly:   boolPtr(false),
			idempotent: boolPtr(false),
		},
		{
			name:       "served tool without hints is all-unspecified",
			serverName: "test1",
			toolName:   "check_gauge",
		},
		{
			name:       "invalid tool",
			serverName: "test1",
			toolName:   "plant_rutabaga",
			shouldFail: true,
		},
		{
			name:       "invalid server",
			serverName: "miami",
			toolName:   "get_status",
			shouldFail: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hints, exists := b.ToolAnnotations(tc.serverName, tc.toolName)
			if tc.shouldFail {
				require.False(t, exists, "expected no hints to be found")
				return
			}
			require.True(t, exists, "expected hints to be found")
			require.Equal(t, tc.readOnly, hints.ReadOnlyHint, "readOnly mismatch: %#v", hints)
			require.Equal(t, tc.idempotent, hints.IdempotentHint, "idempotent mismatch: %#v", hints)
			require.Nil(t, hints.DestructiveHint)
			require.Nil(t, hints.OpenWorldHint)
		})
	}
}

func TestIsReady(t *testing.T) {
	attempted := time.Now()
	add := func(t *testing.T, b *mcpBrokerImpl, name string, state mcpv1.ServerState, status upstream.ServerValidationStatus) {
		t.Helper()
		mgr := createTestManagerFromConfig(t, config.MCPServer{Name: name, State: string(state)})
		status.Name = name
		mgr.SetStatusForTesting(status)
		b.mcpServers[config.UpstreamMCPID(name)] = upstream.NewActiveForTesting(mgr)
	}

	tests := []struct {
		name     string
		setup    func(t *testing.T, b *mcpBrokerImpl)
		expected bool
	}{
		{
			name:     "no servers configured",
			setup:    func(_ *testing.T, _ *mcpBrokerImpl) {},
			expected: true,
		},
		{
			name: "first attempt still in flight",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{})
			},
			expected: false,
		},
		{
			name: "one attempted, one still in flight",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{Ready: true, LastValidated: attempted})
				add(t, b, "s2", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{})
			},
			expected: false,
		},
		{
			name: "all attempted, none reachable",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{Ready: false, LastValidated: attempted})
				add(t, b, "s2", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{Ready: false, LastValidated: attempted})
			},
			expected: true,
		},
		{
			name: "all attempted, all healthy",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{Ready: true, LastValidated: attempted})
			},
			expected: true,
		},
		{
			name: "all servers disabled",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateDisabled, upstream.ServerValidationStatus{})
				add(t, b, "s2", mcpv1.ServerStateDisabled, upstream.ServerValidationStatus{})
			},
			expected: true,
		},
		{
			name: "disabled server in flight is not waited for",
			setup: func(t *testing.T, b *mcpBrokerImpl) {
				add(t, b, "s1", mcpv1.ServerStateDisabled, upstream.ServerValidationStatus{})
				add(t, b, "s2", mcpv1.ServerStateEnabled, upstream.ServerValidationStatus{Ready: false, LastValidated: attempted})
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBroker(logger).(*mcpBrokerImpl)
			tt.setup(t, b)
			require.Equal(t, tt.expected, b.IsReady())
		})
	}
}

// TestIsReadyStaysReady verifies readiness latches after warm-up: neither a
// backend going down nor a newly added server takes the broker out of service.
func TestIsReadyStaysReady(t *testing.T) {
	b := NewBroker(logger).(*mcpBrokerImpl)
	mgr := createTestManagerFromConfig(t, config.MCPServer{Name: "s1", State: string(mcpv1.ServerStateEnabled)})
	b.mcpServers["s1"] = upstream.NewActiveForTesting(mgr)
	require.False(t, b.IsReady(), "not ready before the first attempt")

	mgr.SetStatusForTesting(upstream.ServerValidationStatus{Name: "s1", Ready: true, LastValidated: time.Now()})
	require.True(t, b.IsReady())

	mgr.SetStatusForTesting(upstream.ServerValidationStatus{Name: "s1", Ready: false, LastValidated: time.Now(), ConsecutiveFailures: 5})
	require.True(t, b.IsReady(), "backend outage must not make the broker unready")

	added := createTestManagerFromConfig(t, config.MCPServer{Name: "s2", State: string(mcpv1.ServerStateEnabled)})
	b.mcpLock.Lock()
	b.mcpServers["s2"] = upstream.NewActiveForTesting(added)
	b.mcpLock.Unlock()
	require.True(t, b.IsReady(), "a newly added server must not make the broker unready")
}

// TestResourcePrefixAllowlist verifies the regex pattern accepts valid
// prefixes and rejects invalid ones. Pattern should match CRD validation
// (no leading underscore, but trailing underscore is optional since broker
// injects separator via ensureSeparator).
func TestResourcePrefixAllowlist(t *testing.T) {
	tests := []struct {
		prefix string
		valid  bool
		reason string
	}{
		// Happy path: valid prefixes
		{"fast_slow", true, "lowercase with underscore, no trailing underscore"},
		{"fast_slow_", true, "lowercase with underscores, including trailing"},
		{"pfx", true, "simple lowercase"},
		{"s1", true, "two characters"},
		{"server_123_prod", true, "multiple underscores"},
		{"a", true, "single character"},

		// Sad path: invalid prefixes
		{"_fast_slow", false, "leading underscore not allowed"},
		{"_pfx", false, "leading underscore rejected"},
		{"Fast_Slow", false, "uppercase not allowed"},
		{"fast-slow", false, "hyphens not allowed"},
		{"fast slow", false, "spaces not allowed"},
		{"", false, "empty string invalid"},
		{"123_pfx", true, "digit at start allowed"},

		// Edge cases
		{"9", true, "single digit allowed"},
		{"9_", true, "digit with trailing underscore"},
	}

	for _, tt := range tests {
		t.Run(tt.prefix, func(t *testing.T) {
			matches := resourcePrefixAllowlist.MatchString(tt.prefix)
			if tt.valid {
				assert.True(t, matches, "expected %q to match pattern (%s)", tt.prefix, tt.reason)
			} else {
				assert.False(t, matches, "expected %q to NOT match pattern (%s)", tt.prefix, tt.reason)
			}
		})
	}
}
