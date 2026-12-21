package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	internaljwt "github.com/Kuadrant/mcp-gateway/internal/jwt"
	mcpotel "github.com/Kuadrant/mcp-gateway/internal/otel"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/Kuadrant/mcp-gateway/internal/transport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

const gatewaySessionHeader = "Mcp-Session-Id"

// userSpecificServer holds the minimal info needed to fetch tools from a userSpecificList server
type userSpecificServer struct {
	id     config.UpstreamMCPID
	name   string
	url    string
	prefix string
	caCert string
}

// userSessionKey builds the pool key for a per-user upstream session.
func userSessionKey(gatewaySessionID, serverName string) string {
	return gatewaySessionID + "/" + serverName
}

// cachedUserSession holds a reusable upstream client session for a specific
// user + server combination. the session is kept alive across tools/list
// calls and closed on ListTools error, gateway session end or broker
// shutdown. headers are resolved per request from the holder so a client
// that refreshes its token mid-session always reaches the upstream with
// the current one, as mark3labs did by connecting fresh per fetch.
type cachedUserSession struct {
	session *mcp.ClientSession
	headers atomic.Pointer[map[string]string]
}

// FetchUserSpecificTools fetches tools from servers that need per-request
// fetching and merges them into the result before FilterTools runs.
// Sources: CRD-declared userSpecificList (precomputed in startManagers) and
// 2026 upstreams whose cache metadata indicates fresh fetching.
func (broker *mcpBrokerImpl) FetchUserSpecificTools(ctx context.Context, headers http.Header, result *mcp.ListToolsResult) {
	var freshFetchServers []userSpecificServer
	if isStatelessProtocol(headers) {
		if cached := broker.statelessTools.Load(); cached != nil {
			freshFetchServers = cached.freshFetchServers
		}
	}
	broker.fetchUserSpecificTools(ctx, headers, result, freshFetchServers)
}

func (broker *mcpBrokerImpl) fetchUserSpecificTools(ctx context.Context, headers http.Header, result *mcp.ListToolsResult, freshFetchServers []userSpecificServer) {
	clientVersion := protocol.Version2025
	handler := broker.handler2025
	if isStatelessProtocol(headers) {
		clientVersion = protocol.Version2026
		handler = broker.handler2026
	}

	// collect CRD-declared userSpecificList servers
	broker.mcpLock.RLock()
	crdServers := broker.userSpecificServers
	broker.mcpLock.RUnlock()

	seen := make(map[config.UpstreamMCPID]bool, len(crdServers))
	var matching []userSpecificServer
	for _, srv := range crdServers {
		// stateful clients are served by any upstream in the 2025 family;
		// the stateless (2026) route stays an exact match.
		var matches bool
		if clientVersion == protocol.Version2026 {
			matches = broker.ServerSupportsVersion(srv.id, protocol.Version2026)
		} else {
			matches = broker.serverServesOnStatefulRoute(srv.id)
		}
		if matches {
			matching = append(matching, srv)
		}
		seen[srv.id] = true
	}

	// for 2026 clients, include the fresh-fetch servers from the same
	// protocol-cache snapshot that supplied the initial tool list.
	if clientVersion == protocol.Version2026 {
		for _, srv := range freshFetchServers {
			if !seen[srv.id] {
				matching = append(matching, srv)
			}
		}
	}

	if len(matching) == 0 {
		return
	}

	// backstop against a rebuildProtocolCaches race: a server whose cacheScope
	// metadata was not yet populated at the last rebuild can still be scheduled
	// here. drop private-scope, no-prefix servers whose tools are unroutable.
	matching = broker.filterUnroutablePrivateScope(matching)
	if len(matching) == 0 {
		return
	}
	protoVersion := protocol.Version2025
	if v := headers.Get("Mcp-Protocol-Version"); v != "" {
		protoVersion = v
	}

	ctx, span := brokerTracer().Start(ctx, "broker.user-specific-tools.fetch-all",
		trace.WithAttributes(
			attribute.Int("mcp.user_specific.server_count", len(matching)),
			attribute.String("mcp.user_specific.client_version", clientVersion),
			attribute.String("protocol.version", protoVersion),
		),
	)
	defer span.End()

	broker.logger.Debug("fetching user-specific tools", "serverCount", len(matching), "clientVersion", clientVersion)

	// 2025 stateful fetches require a gateway session ID
	if clientVersion == protocol.Version2025 && headers.Get(gatewaySessionHeader) == "" {
		broker.logger.Error("no gateway session ID for user-specific tool fetch")
		span.SetStatus(codes.Error, "missing gateway session ID")
		return
	}

	before := len(result.Tools)
	handler.FetchUserSpecificTools(ctx, matching, headers, result)
	span.SetAttributes(attribute.Int("mcp.user_specific.tools_fetched", len(result.Tools)-before))
}

func (broker *mcpBrokerImpl) fetchToolsStateful(ctx context.Context, srv userSpecificServer, userHeaders map[string]string, gatewaySessionID string) ([]mcp.Tool, error) {
	tools, err := broker.doFetchTools(ctx, srv, userHeaders, gatewaySessionID)
	if err != nil {
		return nil, err
	}

	// cache the upstream session ID for reuse by tools/call routing
	if broker.sessionCache != nil {
		sessionID := tools.sessionID
		if sessionID != "" {
			ttl := gatewaySessionTTL(gatewaySessionID)
			if ttl > 0 {
				if _, storeErr := broker.sessionCache.AddSession(ctx, gatewaySessionID, srv.name, sessionID, ttl); storeErr != nil {
					broker.logger.Error("failed to cache user-specific session", "server", srv.name, "error", storeErr)
				}
			}
		}
	}

	return tools.tools, nil
}

type fetchResult struct {
	tools     []mcp.Tool
	sessionID string
}

func (broker *mcpBrokerImpl) doFetchTools(ctx context.Context, srv userSpecificServer, userHeaders map[string]string, gatewaySessionID string) (result *fetchResult, retErr error) {
	ctx, span := brokerTracer().Start(ctx, "broker.user-specific-tools.fetch-server",
		trace.WithAttributes(
			attribute.String("mcp.server.name", srv.name),
			attribute.String("mcp.server.url", srv.url),
		),
	)
	defer func() {
		if retErr != nil {
			mcpotel.SpanError(span, retErr, retErr.Error())
		} else if result != nil {
			span.SetAttributes(attribute.Int("mcp.user_specific.tools_count", len(result.tools)))
		}
		span.End()
	}()

	fetchCtx, cancel := context.WithTimeout(ctx, broker.userSpecificFetchTimeout)
	defer cancel()

	session, err := broker.getOrCreateUserSession(fetchCtx, srv, userHeaders, gatewaySessionID)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	toolsResult, err := broker.listAllUserTools(fetchCtx, session)
	if err != nil && !errors.Is(err, upstream.ErrPageLimitExceeded) {
		// stale session; evict and retry once. page-limit errors are a
		// property of the upstream listing, not the session: a reconnect
		// would only repeat the same capped walk
		broker.evictUserSession(gatewaySessionID, srv.name)
		session, err = broker.getOrCreateUserSession(fetchCtx, srv, userHeaders, gatewaySessionID)
		if err != nil {
			return nil, fmt.Errorf("reconnect: %w", err)
		}
		toolsResult, err = broker.listAllUserTools(fetchCtx, session)
		if err != nil {
			// a page-limit failure describes the upstream listing shape,
			// not the replacement session: evicting it would close a valid
			// session and make the next request repeat the same capped walk
			if !errors.Is(err, upstream.ErrPageLimitExceeded) {
				broker.evictUserSession(gatewaySessionID, srv.name)
			}
			return nil, fmt.Errorf("list tools: %w", err)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("list tools: %w", err)
	}

	// dereference pointer tools from result
	valueTools := make([]mcp.Tool, 0, len(toolsResult.Tools))
	for _, t := range toolsResult.Tools {
		if t != nil {
			valueTools = append(valueTools, *t)
		}
	}

	validTools, invalids := upstream.ValidateTools(valueTools)
	if len(invalids) > 0 {
		switch broker.invalidToolPolicy {
		case upstream.InvalidToolPolicyFilterOut:
			broker.logger.Error("invalid user-specific tools filtered", "server", srv.name, "count", len(invalids))
		case upstream.InvalidToolPolicyRejectServer:
			broker.logger.Error("user-specific server rejected due to invalid tools", "server", srv.name, "count", len(invalids))
			return nil, fmt.Errorf("server %s rejected: %d invalid tools", srv.id, len(invalids))
		}
	}

	for i := range validTools {
		validTools[i].Name = srv.prefix + validTools[i].Name
		validTools[i].Meta = mcp.Meta{
			"kuadrant/id": string(srv.id),
		}
	}

	return &fetchResult{tools: validTools, sessionID: session.ID()}, nil
}

// fetchToolsStateless creates a fresh connection, lists tools, and closes
// immediately. no session pool, no caching — each call is independent.
func (broker *mcpBrokerImpl) fetchToolsStateless(ctx context.Context, srv userSpecificServer, userHeaders map[string]string) ([]mcp.Tool, error) {
	ctx, span := brokerTracer().Start(ctx, "broker.user-specific-tools.fetch-server-stateless",
		trace.WithAttributes(
			attribute.String("mcp.server.name", srv.name),
			attribute.String("mcp.server.url", srv.url),
		),
	)
	defer span.End()

	fetchCtx, cancel := context.WithTimeout(ctx, broker.userSpecificFetchTimeout)
	defer cancel()

	base, err := broker.buildStatelessTransport(srv.caCert)
	if err != nil {
		span.SetStatus(codes.Error, "tls setup failed")
		return nil, fmt.Errorf("failed to build TLS transport for %s: %w", srv.name, err)
	}
	httpClient := &http.Client{
		Transport: &transport.DynamicHeaderRoundTripper{
			Base:    base,
			Headers: func() map[string]string { return userHeaders },
		},
	}

	t := &mcp.StreamableClientTransport{
		Endpoint:             srv.url,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{
		Name:    "mcp-broker",
		Version: "0.0.1",
	}, nil)

	session, err := mcpClient.Connect(fetchCtx, t, nil)
	if err != nil {
		mcpotel.SpanError(span, err, err.Error())
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = session.Close() }()

	toolsResult, err := broker.listAllUserTools(fetchCtx, session)
	if err != nil {
		mcpotel.SpanError(span, err, err.Error())
		return nil, fmt.Errorf("list tools: %w", err)
	}

	valueTools := make([]mcp.Tool, 0, len(toolsResult.Tools))
	for _, tool := range toolsResult.Tools {
		if tool != nil {
			valueTools = append(valueTools, *tool)
		}
	}

	validTools, invalids := upstream.ValidateTools(valueTools)
	if len(invalids) > 0 {
		switch broker.invalidToolPolicy {
		case upstream.InvalidToolPolicyFilterOut:
			broker.logger.Error("invalid user-specific tools filtered", "server", srv.name, "count", len(invalids))
		case upstream.InvalidToolPolicyRejectServer:
			span.SetStatus(codes.Error, "invalid tools")
			return nil, fmt.Errorf("server %s rejected: %d invalid tools", srv.id, len(invalids))
		}
	}

	for i := range validTools {
		validTools[i].Name = srv.prefix + validTools[i].Name
		validTools[i].Meta = mcp.Meta{
			"kuadrant/id": string(srv.id),
		}
	}

	span.SetAttributes(attribute.Int("mcp.user_specific.tools_count", len(validTools)))
	return validTools, nil
}

// listAllUserTools walks every tools/list page on a user session, following
// NextCursor, so user-specific listings do not drop pages after the first
// the same way managed discovery did.
func (broker *mcpBrokerImpl) listAllUserTools(ctx context.Context, session *mcp.ClientSession) (*mcp.ListToolsResult, error) {
	var result mcp.ListToolsResult
	for page := 0; ; page++ {
		if page >= upstream.MaxListPages {
			return nil, fmt.Errorf(
				"%w: tools/list exceeded %d pages",
				upstream.ErrPageLimitExceeded,
				upstream.MaxListPages,
			)
		}
		res, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: result.NextCursor})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return &result, nil
		}
		result.Tools = append(result.Tools, res.Tools...)
		result.NextCursor = res.NextCursor
		if res.NextCursor == "" {
			return &result, nil
		}
	}
}

// getOrCreateUserSession returns a cached upstream session or creates a new
// one. the session is kept alive in the pool for reuse by subsequent calls;
// the caller's current headers replace the pooled ones on every call so
// reuse never pins a stale Authorization.
func (broker *mcpBrokerImpl) getOrCreateUserSession(ctx context.Context, srv userSpecificServer, userHeaders map[string]string, gatewaySessionID string) (*mcp.ClientSession, error) {
	key := userSessionKey(gatewaySessionID, srv.name)

	if val, ok := broker.userSessionPool.Load(key); ok {
		cached := val.(*cachedUserSession)
		cached.headers.Store(&userHeaders)
		return cached.session, nil
	}

	cached := &cachedUserSession{}
	cached.headers.Store(&userHeaders)

	httpClient := &http.Client{
		Transport: &transport.DynamicHeaderRoundTripper{
			Base:    http.DefaultTransport,
			Headers: func() map[string]string { return *cached.headers.Load() },
		},
	}

	t := &mcp.StreamableClientTransport{
		Endpoint:   srv.url,
		HTTPClient: httpClient,
		// these sessions only serve per-user tools/list; nothing consumes
		// server pushes, and the sdk opens the standalone SSE GET
		// synchronously inside Connect and treats its failure as
		// session-fatal. skip it: saves a round trip per session and keeps
		// a mishandled GET from failing the user's request.
		DisableStandaloneSSE: true,
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{
		Name:    "mcp-broker",
		Version: "0.0.1",
	}, nil)

	session, err := mcpClient.Connect(ctx, t, nil)
	if err != nil {
		return nil, err
	}

	cached.session = session
	// if another goroutine raced us, close ours and use theirs with our
	// headers, which are at least as fresh
	if existing, loaded := broker.userSessionPool.LoadOrStore(key, cached); loaded {
		_ = session.Close()
		winner := existing.(*cachedUserSession)
		winner.headers.Store(&userHeaders)
		return winner.session, nil
	}

	return session, nil
}

// evictUserSession removes and closes a cached upstream session.
func (broker *mcpBrokerImpl) evictUserSession(gatewaySessionID, serverName string) {
	broker.closePoolEntry(userSessionKey(gatewaySessionID, serverName))
}

// evictUserSessions removes and closes every pooled upstream session
// belonging to the given gateway session. called when the session ends.
func (broker *mcpBrokerImpl) evictUserSessions(gatewaySessionID string) {
	prefix := gatewaySessionID + "/"
	broker.userSessionPool.Range(func(key, _ any) bool {
		k, ok := key.(string)
		if !ok || !strings.HasPrefix(k, prefix) {
			return true
		}
		if upstreamID := broker.closePoolEntry(k); upstreamID != "" {
			broker.forgetUpstreamSession(gatewaySessionID, strings.TrimPrefix(k, prefix), upstreamID)
		}
		return true
	})
}

// forgetUpstreamSession drops the shared cache mapping for an upstream
// session the broker just closed, so tools/call routing does not reuse a
// terminated ID. a mapping the router has since replaced is left alone.
func (broker *mcpBrokerImpl) forgetUpstreamSession(gatewaySessionID, serverName, upstreamID string) {
	if broker.sessionCache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessions, err := broker.sessionCache.GetSession(ctx, gatewaySessionID)
	if err != nil {
		broker.logger.Debug("failed to read session cache for closed user session", "server", serverName, "error", err)
		return
	}
	if sessions[serverName] != upstreamID {
		return
	}
	if err := broker.sessionCache.RemoveServerSession(ctx, gatewaySessionID, serverName); err != nil {
		broker.logger.Debug("failed to remove closed user session from cache", "server", serverName, "error", err)
	}
}

// drainUserSessionPool closes every pooled upstream session. called on
// broker shutdown.
func (broker *mcpBrokerImpl) drainUserSessionPool() {
	broker.userSessionPool.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok {
			broker.closePoolEntry(k)
		}
		return true
	})
}

// closePoolEntry closes and removes a pooled session, returning its
// upstream session ID, or "" if the key was not pooled.
func (broker *mcpBrokerImpl) closePoolEntry(key string) string {
	val, loaded := broker.userSessionPool.LoadAndDelete(key)
	if !loaded {
		return ""
	}
	cached := val.(*cachedUserSession)
	if err := cached.session.Close(); err != nil {
		broker.logger.Debug("failed to close pooled user session", "error", err)
	}
	return cached.session.ID()
}

// gatewaySessionTTL extracts the remaining TTL from a gateway session JWT
// without verifying the signature (the router already validated it).
func gatewaySessionTTL(gatewaySessionID string) time.Duration {
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if !internaljwt.DecodePayload(gatewaySessionID, &claims) || claims.Exp == 0 {
		return 0
	}
	ttl := time.Until(time.Unix(int64(claims.Exp), 0))
	if ttl <= 0 {
		return 0
	}
	return ttl
}

// filterUnroutablePrivateScope drops private-scope, no-prefix servers from the
// per-request fetch set, reusing the same predicate as rebuildProtocolCaches so
// tools excluded from the cached listing cannot reappear on the per-request
// merge. Skips silently (Debug at most) — the warning is emitted once at
// rebuild, never per request. Filters in place; the caller owns matching.
func (broker *mcpBrokerImpl) filterUnroutablePrivateScope(matching []userSpecificServer) []userSpecificServer {
	broker.mcpLock.RLock()
	defer broker.mcpLock.RUnlock()
	filtered := matching[:0]
	for _, srv := range matching {
		// prefixed servers are always routable; short-circuit before touching the
		// manager to avoid the Config() allocation on the common per-request path.
		if srv.prefix != "" {
			filtered = append(filtered, srv)
			continue
		}
		if mgr, ok := broker.mcpServers[srv.id]; ok && isPrivateScopeWithoutPrefix(mgr) {
			broker.logger.Debug("excluding private-scope server without prefix from user-specific fetch", "server", srv.name)
			continue
		}
		filtered = append(filtered, srv)
	}
	return filtered
}

// isUserSpecificByCRD checks if the server's CRD config declares userSpecificList.
func (broker *mcpBrokerImpl) isUserSpecificByCRD(srv userSpecificServer) bool {
	broker.mcpLock.RLock()
	defer broker.mcpLock.RUnlock()
	mgr, ok := broker.mcpServers[srv.id]
	if !ok {
		return false
	}
	return mgr.Config().UserSpecificList
}

// fetchStatefulUserTools fetches tools from the given servers using the stateful
// session pool and merges them into result. Extracted for reuse by ProtocolHandler2025.
func (broker *mcpBrokerImpl) fetchStatefulUserTools(ctx context.Context, servers []userSpecificServer, headers http.Header, result *mcp.ListToolsResult) {
	gatewaySessionID := headers.Get(gatewaySessionHeader)
	if gatewaySessionID == "" {
		broker.logger.Error("no gateway session ID for user-specific tool fetch")
		return
	}

	userHeaders := filterUserHeaders(headers)

	var mu sync.Mutex
	var allTools []mcp.Tool

	g, gCtx := errgroup.WithContext(ctx)
	for _, srv := range servers {
		g.Go(func() error {
			tools, err := broker.fetchToolsStateful(gCtx, srv, userHeaders, gatewaySessionID)
			if err != nil {
				broker.logger.Error("failed to fetch user-specific tools", "server", srv.name, "error", err)
				return nil
			}
			broker.logger.Debug("fetched user-specific tools", "server", srv.name, "toolCount", len(tools))
			mu.Lock()
			allTools = append(allTools, tools...)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()

	appendTools(result, allTools)
}

// fetchStatelessUserTools fetches tools from the given servers using stateless
// connect-list-close and merges them into result. Extracted for reuse by ProtocolHandler2026.
func (broker *mcpBrokerImpl) fetchStatelessUserTools(ctx context.Context, servers []userSpecificServer, headers http.Header, result *mcp.ListToolsResult) {
	userHeaders := filterUserHeaders(headers)

	var mu sync.Mutex
	var allTools []mcp.Tool

	g, gCtx := errgroup.WithContext(ctx)
	for _, srv := range servers {
		g.Go(func() error {
			tools, err := broker.fetchToolsStateless(gCtx, srv, userHeaders)
			if err != nil {
				broker.logger.Error("failed to fetch user-specific tools (stateless)", "server", srv.name, "error", err)
				return nil
			}
			broker.logger.Debug("fetched user-specific tools", "server", srv.name, "toolCount", len(tools))
			mu.Lock()
			allTools = append(allTools, tools...)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()

	appendTools(result, allTools)
}
func appendTools(result *mcp.ListToolsResult, tools []mcp.Tool) {
	for i := range tools {
		result.Tools = append(result.Tools, &tools[i])
	}
}

// sensitiveForwardHeaders are client headers that must never be forwarded to
// upstream MCP servers. cookie and proxy-authorization are scoped to the
// gateway origin/hop, not the upstream, so forwarding them would leak
// gateway-scoped credentials to every user-specific upstream queried.
var sensitiveForwardHeaders = map[string]struct{}{
	"cookie":              {},
	"proxy-authorization": {},
}

// filterUserHeaders returns user headers suitable for forwarding to upstream,
// stripping internal gateway headers and gateway-scoped credentials. the
// client's Authorization header is intentionally preserved: user-specific
// servers rely on it to return a per-user tool list.
// transportHeaders are set by the SDK transport and must not be overridden
// by user headers forwarded to upstream servers.
var transportHeaders = map[string]struct{}{
	"accept":               {},
	"content-type":         {},
	"content-length":       {},
	"mcp-protocol-version": {},
	"mcp-session-id":       {},
	"mcp-method":           {},
	"mcp-name":             {},
}

func filterUserHeaders(h http.Header) map[string]string {
	headers := make(map[string]string, len(h))
	for key, vals := range h {
		lower := strings.ToLower(key)
		if _, skip := transportHeaders[lower]; skip {
			continue
		}
		if strings.HasPrefix(lower, "x-mcp-") {
			continue
		}
		if _, sensitive := sensitiveForwardHeaders[lower]; sensitive {
			continue
		}
		if len(vals) > 0 {
			headers[key] = vals[0]
		}
	}
	return headers
}

// buildStatelessTransport returns a cached http.RoundTripper with the gateway
// CA bundle and per-server CA appended to the system trust pool. The transport
// is built once per unique (gatewayCACert, serverCACert) pair and reused for
// connection pooling across requests.
func (broker *mcpBrokerImpl) buildStatelessTransport(serverCACert string) (http.RoundTripper, error) {
	gatewayCACert := broker.gatewayCACertPEM
	if gatewayCACert == "" && serverCACert == "" {
		return http.DefaultTransport, nil
	}
	key := gatewayCACert + "|" + serverCACert
	if cached, ok := broker.statelessTransports.Load(key); ok {
		return cached.(http.RoundTripper), nil
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		rootCAs = x509.NewCertPool()
	}
	if gatewayCACert != "" {
		if !rootCAs.AppendCertsFromPEM([]byte(gatewayCACert)) {
			return nil, fmt.Errorf("failed to parse gateway CA certificate bundle PEM")
		}
	}
	if serverCACert != "" {
		if !rootCAs.AppendCertsFromPEM([]byte(serverCACert)) {
			return nil, fmt.Errorf("failed to parse per-server CA certificate PEM")
		}
	}
	base.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
	}
	broker.statelessTransports.Store(key, base)
	return base, nil
}
