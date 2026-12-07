package broker

import (
	"context"
	"testing"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
)

// cacheHintResourceServer returns a fixed resource list with the given cache
// hints and advertises the given protocol versions.
type cacheHintResourceServer struct {
	resourceCapableMockServer
	versions []string
	result   *mcp.ListResourcesResult
}

func (m *cacheHintResourceServer) SupportedVersions() []string { return m.versions }
func (m *cacheHintResourceServer) ListResources(context.Context) (*mcp.ListResourcesResult, error) {
	copied := *m.result
	return &copied, nil
}

func newCacheHintServer(name string, versions []string, ttlMs int, scope string, userSpecific bool) *cacheHintResourceServer {
	return &cacheHintResourceServer{
		resourceCapableMockServer: resourceCapableMockServer{
			cfg:               config.MCPServer{Name: name, Prefix: name + "_", UserSpecificList: userSpecific},
			supportsResources: true,
		},
		versions: versions,
		result: &mcp.ListResourcesResult{
			Resources: []*mcp.Resource{{Name: name, URI: "ui://" + name + ".html"}},
			Cacheable: mcp.Cacheable{TTLMs: ttlMs, CacheScope: scope},
			Meta:      mcp.Meta{"upstream/only": name},
		},
	}
}

func newCacheTestBroker(servers ...*cacheHintResourceServer) *mcpBrokerImpl {
	b := newResourcesTestBroker(5 * time.Second)
	b.handler2026 = NewProtocolHandler2026(b)
	for _, s := range servers {
		b.mcpServers[config.UpstreamMCPID(s.cfg.Name)] = s
	}
	return b
}

var (
	only2025 = []string{protocol.Version2025}
	only2026 = []string{protocol.Version2026}
	both     = []string{protocol.Version2025, protocol.Version2026}
)

func TestFetchResources_StatelessAggregatesCacheHints(t *testing.T) {
	tests := []struct {
		name      string
		servers   []*cacheHintResourceServer
		wantTTL   int
		wantScope string
	}{
		{
			name: "min ttl across public upstreams",
			servers: []*cacheHintResourceServer{
				newCacheHintServer("a", only2026, 60000, upstream.CacheScopePublic, false),
				newCacheHintServer("b", only2026, 30000, upstream.CacheScopePublic, false),
			},
			wantTTL:   30000,
			wantScope: upstream.CacheScopePublic,
		},
		{
			name: "any private upstream makes the merged list private",
			servers: []*cacheHintResourceServer{
				newCacheHintServer("a", only2026, 60000, upstream.CacheScopePublic, false),
				newCacheHintServer("b", both, 30000, upstream.CacheScopePrivate, false),
			},
			wantTTL:   30000,
			wantScope: upstream.CacheScopePrivate,
		},
		{
			name: "any zero ttl upstream makes the merged list uncacheable",
			servers: []*cacheHintResourceServer{
				newCacheHintServer("a", only2026, 60000, upstream.CacheScopePublic, false),
				newCacheHintServer("b", only2026, 0, upstream.CacheScopePublic, false),
			},
			wantTTL:   0,
			wantScope: upstream.CacheScopePrivate,
		},
		{
			name: "userSpecificList upstream makes the merged list private",
			servers: []*cacheHintResourceServer{
				newCacheHintServer("a", only2026, 60000, upstream.CacheScopePublic, true),
			},
			wantTTL:   60000,
			wantScope: upstream.CacheScopePrivate,
		},
		{
			name: "2025-only upstream hints do not contribute",
			servers: []*cacheHintResourceServer{
				newCacheHintServer("a", only2026, 60000, upstream.CacheScopePublic, false),
				newCacheHintServer("b", only2025, 0, upstream.CacheScopePrivate, false),
			},
			wantTTL:   60000,
			wantScope: upstream.CacheScopePublic,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newCacheTestBroker(tt.servers...)
			result := &mcp.ListResourcesResult{}
			b.FetchResources(context.Background(), true, result)
			assert.Equal(t, tt.wantTTL, result.TTLMs)
			assert.Equal(t, tt.wantScope, result.CacheScope)
			assert.Nil(t, result.Meta, "upstream result _meta must not leak into the merged result")
		})
	}
}

func TestFetchResources_ProtocolFiltering(t *testing.T) {
	b := newCacheTestBroker(
		newCacheHintServer("old", only2025, 60000, upstream.CacheScopePublic, false),
		newCacheHintServer("new", only2026, 60000, upstream.CacheScopePublic, false),
		newCacheHintServer("dual", both, 60000, upstream.CacheScopePublic, false),
	)

	stateless := &mcp.ListResourcesResult{}
	b.FetchResources(context.Background(), true, stateless)
	assert.ElementsMatch(t, []string{"ui://new_new.html", "ui://dual_dual.html"}, resourceURIs(stateless))

	// stateful clients keep seeing every resource-capable upstream and get
	// no cache hints
	stateful := &mcp.ListResourcesResult{}
	b.FetchResources(context.Background(), false, stateful)
	assert.ElementsMatch(t, []string{"ui://old_old.html", "ui://new_new.html", "ui://dual_dual.html"}, resourceURIs(stateful))
	assert.Zero(t, stateful.TTLMs)
	assert.Empty(t, stateful.CacheScope)
}

func TestFetchResources_StatelessNoContributors(t *testing.T) {
	b := newCacheTestBroker(newCacheHintServer("old", only2025, 60000, upstream.CacheScopePublic, false))
	result := &mcp.ListResourcesResult{}
	b.FetchResources(context.Background(), true, result)
	assert.NotNil(t, result.Resources)
	assert.Empty(t, result.Resources)
	assert.Zero(t, result.TTLMs)
	assert.Equal(t, upstream.CacheScopePublic, result.CacheScope)
}
