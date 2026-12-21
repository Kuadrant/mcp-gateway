package broker

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/session"
	"github.com/stretchr/testify/require"
)

const sharedStateServer = "github"

// newSharedSessionHarness wires the production session stack: a real
// JWTManager whose terminator deletes from the session cache the router
// shares with the broker.
func newSharedSessionHarness(t *testing.T, compose func(*brokerHarness) http.Handler) (*brokerHarness, *session.Cache, *session.JWTManager) {
	t.Helper()
	cache, err := session.NewCache()
	require.NoError(t, err)
	jwtMgr, err := session.NewJWTManager("0123456789abcdef0123456789abcdef", 0, slog.Default(), cache)
	require.NoError(t, err)
	h := newBrokerHarness(t, compose,
		WithSessionIDGenerator(jwtMgr.Generate),
		WithSessionValidator(jwtMgr.Validate),
		WithSessionTerminator(jwtMgr.Terminate),
		WithSessionCache(cache),
	)
	return h, cache, jwtMgr
}

// seedRouterState writes what the router keeps for a gateway session: a
// lazily created upstream session, an elicited user token and the client
// elicitation flag.
func seedRouterState(t *testing.T, cache *session.Cache, sid string) {
	t.Helper()
	ctx := context.Background()
	_, err := cache.AddSession(ctx, sid, sharedStateServer, "upstream-sess-1", time.Hour)
	require.NoError(t, err)
	require.NoError(t, cache.SetUserToken(ctx, sid, sharedStateServer, "Bearer user-pat", time.Hour))
	require.NoError(t, cache.SetClientElicitation(ctx, sid, time.Hour))
}

func requireRouterStateCleared(t *testing.T, cache *session.Cache, sid string) {
	t.Helper()
	ctx := context.Background()
	sessions, err := cache.GetSession(ctx, sid)
	require.NoError(t, err)
	_, hasToken, err := cache.GetUserToken(ctx, sid, sharedStateServer)
	require.NoError(t, err)
	elicitation, err := cache.GetClientElicitation(ctx, sid)
	require.NoError(t, err)
	_, hasUpstream := sessions[sharedStateServer]
	require.False(t, hasUpstream, "upstream session mapping")
	require.False(t, hasToken, "user token")
	require.False(t, elicitation, "client elicitation flag")
}

// requireRouterStateKept checks the state survives for a window, since
// session-end cleanup runs asynchronously after the SDK session closes.
func requireRouterStateKept(t *testing.T, cache *session.Cache, sid string) {
	t.Helper()
	ctx := context.Background()
	require.Never(t, func() bool {
		sessions, _ := cache.GetSession(ctx, sid)
		_, hasToken, _ := cache.GetUserToken(ctx, sid, sharedStateServer)
		elicitation, _ := cache.GetClientElicitation(ctx, sid)
		_, hasUpstream := sessions[sharedStateServer]
		return !hasUpstream || !hasToken || !elicitation
	}, time.Second, 20*time.Millisecond, "router session state must survive broker idle eviction")
}

// 2025-11-25 tools/call goes router -> upstream and never reaches the
// broker, so broker idle eviction says nothing about the gateway session.
// closing the SDK session must leave the router's state alone.
func TestBrokerIdleEviction_KeepsRouterSessionState_SDKSession(t *testing.T) {
	const idle = 300 * time.Millisecond
	h, cache, jwtMgr := newSharedSessionHarness(t, func(h *brokerHarness) http.Handler {
		return newIdleResurrectionStack(h, idle)
	})
	cs := h.connect(t)
	sid := cs.ID()
	seedRouterState(t, cache, sid)

	require.Eventually(t, func() bool {
		return h.serverSessionCount(sid) == 0
	}, 5*time.Second, 20*time.Millisecond, "idle timeout must close the SDK session")

	invalid, err := jwtMgr.Validate(sid)
	require.NoError(t, err)
	require.False(t, invalid, "gateway JWT is still valid")
	requireRouterStateKept(t, cache, sid)
}

func TestBrokerIdleEviction_KeepsRouterSessionState_ResurrectedSession(t *testing.T) {
	const idle = 300 * time.Millisecond
	h, cache, jwtMgr := newSharedSessionHarness(t, func(h *brokerHarness) http.Handler {
		return newIdleResurrectionStack(h, idle)
	})
	sid := jwtMgr.Generate()
	seedRouterState(t, cache, sid)

	res := h.postToolsList(t, sid)
	require.Equal(t, http.StatusOK, res.status)
	require.Equal(t, 1, h.liveSize())

	require.Eventually(t, func() bool {
		return h.liveSize() == 0
	}, 5*time.Second, 20*time.Millisecond, "wrapper idle timer must close the session")

	requireRouterStateKept(t, cache, sid)
}

// the broker closes its pooled upstream session on idle eviction, so the
// mapping it cached for tools/call reuse must go with it; the router's own
// state for other servers stays.
func TestBrokerIdleEviction_ForgetsClosedPooledUpstreamSession(t *testing.T) {
	const idle = 300 * time.Millisecond
	h, cache, jwtMgr := newSharedSessionHarness(t, func(h *brokerHarness) http.Handler {
		return newIdleResurrectionStack(h, idle)
	})
	sid := jwtMgr.Generate()
	seedRouterState(t, cache, sid)

	var initCount atomic.Int32
	upstreamTS := newTestMCPServer(&initCount, "upstream-sess")
	defer upstreamTS.Close()
	srv := userSpecificServer{id: "ns/user-server", name: "user-server", url: upstreamTS.URL, prefix: "us_"}

	res := h.postToolsList(t, sid)
	require.Equal(t, http.StatusOK, res.status)
	pooled := seedUserSession(t, h.b, srv, sid)
	_, err := cache.AddSession(context.Background(), sid, srv.name, pooled.ID(), time.Hour)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		sessions, _ := cache.GetSession(context.Background(), sid)
		_, mapped := sessions[srv.name]
		return h.liveSize() == 0 && poolSize(h.b) == 0 && !mapped
	}, 5*time.Second, 20*time.Millisecond, "closed pooled session mapping must be removed")

	requireRouterStateKept(t, cache, sid)
}

// an explicit DELETE ends the gateway session, so the router's state goes
// with it.
func TestBrokerDelete_ClearsRouterSessionState(t *testing.T) {
	h, cache, _ := newSharedSessionHarness(t, func(h *brokerHarness) http.Handler {
		ch := h.b.MCPHandler().(*protocolRouter).legacy
		h.wrapped = ch.next.(*sessionResurrectionHandler)
		return ch
	})
	sid := h.initialize(t)
	seedRouterState(t, cache, sid)

	res := h.do(t, http.MethodDelete, sid, "", nil)
	require.Equal(t, http.StatusOK, res.status)

	requireRouterStateCleared(t, cache, sid)
}
