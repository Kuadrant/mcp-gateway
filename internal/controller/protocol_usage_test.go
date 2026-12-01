package controller

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
)

func TestMergeVersions(t *testing.T) {
	observed := map[string]struct{}{"2026-07-28": {}, "not-a-date": {}, "": {}}
	require.Equal(t, []string{"2025-11-25", "2026-07-28"}, mergeVersions([]string{"2025-11-25"}, observed))

	many := map[string]struct{}{}
	for d := 1; d <= 12; d++ {
		many[time.Date(2025, 1, d, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)] = struct{}{}
	}
	got := mergeVersions(nil, many)
	require.Len(t, got, maxUsedVersions)
	require.Equal(t, "2025-01-12", got[len(got)-1], "keeps the newest")
}

func brokerPodObj(ns, name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(ns + "/" + name), Labels: brokerRouterLabels()},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

// gatewayConfig is the config secret the controller writes for a gateway
// namespace, listing the servers its broker serves.
func gatewayConfig(ns string, servers ...string) *corev1.Secret {
	var b strings.Builder
	b.WriteString("servers:\n")
	for _, s := range servers {
		b.WriteString("- name: " + s + "\n")
	}
	key := config.NamespaceName(ns)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Data:       map[string][]byte{"config.yaml": []byte(b.String())},
	}
}

func TestCollect(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, mcpv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	ext := func(ns string) *mcpv1.MCPGatewayExtension {
		return &mcpv1.MCPGatewayExtension{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}}
	}
	shared := &mcpv1.MCPServerRegistration{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "servers"}}
	quiet := &mcpv1.MCPServerRegistration{ObjectMeta: metav1.ObjectMeta{Name: "quiet", Namespace: "servers"}}
	statusWrites := map[string]int{}
	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(shared, quiet).
		WithObjects(ext("team-a"), ext("team-b"), ext("rogue"), ext("unconfigured"), shared, quiet,
			gatewayConfig("team-a", "servers/shared", "servers/quiet", "servers/deleted"),
			gatewayConfig("team-b", "servers/shared"),
			// a gateway that serves neither registration
			gatewayConfig("rogue", "rogue/own"),
			brokerPodObj("team-a", "broker-1", "10.0.0.1"),
			brokerPodObj("team-a", "broker-2", "10.0.0.2"),
			brokerPodObj("team-b", "broker-1", "10.0.0.3"),
			brokerPodObj("rogue", "fake-broker", "10.0.0.9"),
			brokerPodObj("unconfigured", "fake-broker", "10.0.0.10")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusWrites[obj.GetName()]++
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).
		Build()

	v26, v25 := protocol.Version2026, protocol.Version2025
	both := []string{v25, v26}
	responses := map[string]*protocol.Usage{
		// two gateways and two replicas serving the same upstream
		"10.0.0.1:9090": {
			Used:       map[string][]string{"servers/shared": {v25}},
			Discovered: map[string][]string{"servers/shared": both},
		},
		"10.0.0.2:9090": {
			Used:       map[string][]string{"servers/shared": {v25}, "servers/deleted": {v26}},
			Discovered: map[string][]string{"servers/shared": both, "servers/quiet": {v25}},
		},
		"10.0.0.3:9090": {
			Used:       map[string][]string{"servers/shared": {v25}},
			Discovered: map[string][]string{"servers/shared": both},
		},
		// pods with broker labels reporting registrations their gateway does not serve
		"10.0.0.9:9090": {
			Used:       map[string][]string{"servers/quiet": {v26}, "servers/shared": {v26}},
			Discovered: map[string][]string{"servers/quiet": {v26}},
		},
		"10.0.0.10:9090": {
			Used: map[string][]string{"servers/quiet": {v26}},
		},
	}
	c := &ProtocolUsageCollector{
		Client: k8s,
		Reader: k8s,
		Logger: slog.New(slog.DiscardHandler),
		fetch: func(_ context.Context, addr string) (*protocol.Usage, error) {
			if u, ok := responses[addr]; ok {
				return u, nil
			}
			return nil, errors.New("unreachable")
		},
	}
	c.init()
	status := func(reg *mcpv1.MCPServerRegistration) mcpv1.MCPServerRegistrationStatus {
		got := &mcpv1.MCPServerRegistration{}
		require.NoError(t, k8s.Get(t.Context(), client.ObjectKeyFromObject(reg), got))
		return got.Status
	}

	// both fields land in one write per registration
	c.collect(t.Context())
	require.Equal(t, []string{v25}, status(shared).UsedProtocolVersions)
	require.Equal(t, both, status(shared).DiscoveredProtocolVersions)
	require.Empty(t, status(quiet).UsedProtocolVersions, "supported but never used")
	require.Equal(t, []string{v25}, status(quiet).DiscoveredProtocolVersions)
	require.Equal(t, 1, statusWrites["shared"])
	// reports for registrations their gateway does not serve are ignored
	require.NotContains(t, status(shared).UsedProtocolVersions, v26)
	require.Equal(t, 1, statusWrites["quiet"])

	// nothing new: no write
	c.collect(t.Context())
	require.Equal(t, 1, statusWrites["shared"])

	// a new used version on any broker adds it once
	responses["10.0.0.3:9090"].Used["servers/shared"] = both
	c.collect(t.Context())
	c.collect(t.Context())
	require.Equal(t, both, status(shared).UsedProtocolVersions)
	require.Equal(t, 2, statusWrites["shared"])

	// an upgraded server replaces its discovered versions
	responses["10.0.0.2:9090"].Discovered["servers/quiet"] = both
	c.collect(t.Context())
	require.Equal(t, both, status(quiet).DiscoveredProtocolVersions)

	// after every broker restarts and forgets: used is kept, and so is
	// discovered while no broker reports the server
	for _, u := range responses {
		u.Used = map[string][]string{}
		u.Discovered = map[string][]string{}
	}
	c.collect(t.Context())
	require.Equal(t, both, status(shared).UsedProtocolVersions)
	require.Equal(t, both, status(shared).DiscoveredProtocolVersions)
	require.Equal(t, 2, statusWrites["shared"])
}

func TestFetchUsage(t *testing.T) {
	c := &ProtocolUsageCollector{}
	c.init()

	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, protocol.UsagePath, r.URL.Path)
		_, _ = w.Write([]byte(`{"used":{"ns/a":["2026-07-28"]},"discovered":{"ns/a":["2025-11-25","2026-07-28"]}}`))
	}))
	defer ok.Close()
	usage, err := c.fetchUsage(t.Context(), strings.TrimPrefix(ok.URL, "http://"))
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"ns/a": {"2026-07-28"}}, usage.Used)
	require.Equal(t, map[string][]string{"ns/a": {"2025-11-25", "2026-07-28"}}, usage.Discovered)

	// a broker from before this feature has no endpoint: an error, so nothing is written
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	_, err = c.fetchUsage(t.Context(), strings.TrimPrefix(old.URL, "http://"))
	require.ErrorContains(t, err, "unexpected status 404")
}
