package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/Kuadrant/mcp-gateway/internal/transport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// Transport-level timeouts for upstream HTTP clients. We bound connection
// establishment and response-header reads instead of setting http.Client.Timeout,
// because the same client carries the long-lived SSE notification stream,
// which must not be capped.
var (
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	defaultExpectContinueTimeout = 1 * time.Second
	// the sdk sends subscriptions/listen inside Connect on a context detached
	// from ours, so only the header timeout bounds how long it holds Connect
	defaultListenHeaderTimeout = 5 * time.Second
)

// tokenRequestTimeout bounds a single token-endpoint round trip. the source is
// built per Connect, so a wedged AS fails the connect into the manager's
// backoff rather than blocking the health tick.
const tokenRequestTimeout = 10 * time.Second

// cache scope values for upstream list response hints
const (
	CacheScopePublic  = "public"
	CacheScopePrivate = "private"
)

// CacheMetadata holds per-result-type cache hints from upstream list responses.
type CacheMetadata struct {
	TTLMs            int
	CacheScope       string // CacheScopePublic or CacheScopePrivate
	UserSpecificList bool   // from CRD, carried through for scope aggregation
}

// MCPServer represents a connection to an upstream MCP server. It wraps the
// configuration and client, managing the connection lifecycle and storing
// initialization state from the MCP handshake.
type MCPServer struct {
	*config.MCPServer
	client           *mcp.Client
	session          *mcp.ClientSession
	sessionDone      <-chan struct{} // closed when a session without an ID ends; nil otherwise
	clientMu         sync.RWMutex
	headers          map[string]string
	init             *mcp.InitializeResult
	gatewayCACertPEM string
	logger           *slog.Logger

	// notification watcher state for the current session, guarded by
	// clientMu; at most one watcher per connected session
	watcher       *notificationWatcher
	watcherCancel context.CancelFunc

	// prevToolHints snapshots the live hint set when a paginated walk
	// opens; abandonToolHints restores it so a failed walk leaves no
	// partial hints behind.
	prevToolHints map[string]ToolHints
	// toolHints preserves raw annotation fidelity from the last tools/list
	// exchange, keyed by served (prefixed) tool name. populated by the
	// transport-level tee, replaced wholesale per listing. during a
	// paginated walk, pages accumulate in pendingToolHints instead, and
	// walkMu serializes concurrent ListTools calls so one walk cannot
	// commit or abandon another walk's pending hints.
	hintsMu          sync.RWMutex
	toolHints        map[string]ToolHints
	pendingToolHints map[string]ToolHints
	walkMu           sync.Mutex

	// cache metadata from the last tools/list and prompts/list responses,
	// guarded by clientMu
	toolsCacheMeta   CacheMetadata
	promptsCacheMeta CacheMetadata

	// notifyHandler receives list-changed notification methods. stored on
	// the upstream so it can be wired into each new client before its
	// session connects, leaving no registration gap.
	notifyMu      sync.RWMutex
	notifyHandler func(method string)

	// dc intercepts the SDK's server/discover response during Connect
	// to capture the upstream's SupportedVersions.
	dc *discoverCapture

	// client-credentials token source for OAuth2 upstreams, built on first use
	// so its cached token outlives a reconnect, and dropped by
	// invalidateTokenSource when the upstream rejects the token. tokenCtx
	// tracks cancellation so a later Connect can replace a stopped source.
	tokenMu  sync.Mutex
	tokenSrc oauth2.TokenSource
	tokenCtx context.Context
	// tokenRejected stays set even if another request mints a new token before
	// the manager retries Connect; the SDK session must still be replaced.
	tokenRejected bool

	// supportedVersions lists protocol versions this upstream supports.
	supportedVersions []string
}

// NewUpstreamMCP creates a new MCPServer instance from the provided
// configuration. A nil logger discards output.
func NewUpstreamMCP(config *config.MCPServer, gatewayCACertPEM string, logger *slog.Logger) *MCPServer {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	up := &MCPServer{
		MCPServer:        config,
		gatewayCACertPEM: gatewayCACertPEM,
		logger:           logger,
		toolsCacheMeta:   CacheMetadata{UserSpecificList: config.UserSpecificList},
		promptsCacheMeta: CacheMetadata{UserSpecificList: config.UserSpecificList},
	}
	up.headers = map[string]string{
		"user-agent":        "mcp-broker",
		"gateway-server-id": string(up.ID()),
		"x-client-id":       "broker",
	}
	// a token source owns Authorization; the two are mutually exclusive in the
	// CRD, but branch on OAuth2 first so a hand-written config cannot set both
	if up.OAuth2 == nil && up.Credential != "" {
		up.headers["Authorization"] = up.Credential
	}
	return up
}

// newTransport builds a round tripper for this upstream. the trust pool is
// built from system roots, plus the gateway-level CA bundle (if set), plus the
// per-server CACert (if set).
func (up *MCPServer) newTransport() (*http.Transport, error) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSHandshakeTimeout = defaultTLSHandshakeTimeout
	base.ExpectContinueTimeout = defaultExpectContinueTimeout
	// bounds header wait only, not SSE body streaming. without it a silent
	// upstream wedges the manager on any POST (initialize, tools/list).
	base.ResponseHeaderTimeout = defaultResponseHeaderTimeout

	if up.gatewayCACertPEM != "" || up.CACert != "" {
		rootCAs, err := x509.SystemCertPool()
		if err != nil {
			rootCAs = x509.NewCertPool()
		}
		if up.gatewayCACertPEM != "" {
			if !rootCAs.AppendCertsFromPEM([]byte(up.gatewayCACertPEM)) {
				return nil, fmt.Errorf("failed to parse gateway CA certificate bundle PEM")
			}
		}
		if up.CACert != "" {
			if !rootCAs.AppendCertsFromPEM([]byte(up.CACert)) {
				return nil, fmt.Errorf("failed to parse CA certificate PEM for upstream %s", up.Name)
			}
		}
		base.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
		}
	}
	return base, nil
}

// buildHTTPClient constructs the HTTP client used to talk to this upstream MCP
// server, with header injection via a custom round tripper. the discoverCapture
// is stored on up.dc to intercept the SDK's server/discover response during
// Connect.
func (up *MCPServer) buildHTTPClient(ctx context.Context) (*http.Client, error) {
	base, err := up.newTransport()
	if err != nil {
		return nil, err
	}

	listen := base.Clone()
	listen.ResponseHeaderTimeout = defaultListenHeaderTimeout

	// the token source sits below the header injector so oauth2.Transport sets
	// Authorization last and wins over anything in up.headers
	var inner http.RoundTripper = &listenRouter{base: base, listen: listen}
	if up.OAuth2 != nil {
		// resolve once so a bad token URL fails the connect rather than the
		// first request. the transport holds the indirection, not this source
		if _, err := up.tokenSource(ctx); err != nil {
			return nil, err
		}
		inner = &tokenInvalidator{base: &oauth2.Transport{Source: dynamicTokenSource{up: up, ctx: ctx}, Base: inner}, up: up}
	}

	up.dc = &discoverCapture{
		base: &toolHintsTee{
			base: &transport.HeaderRoundTripper{Base: inner, Headers: up.headers},
			sink: up.storeToolHints,
		},
	}
	return &http.Client{
		Transport: up.dc,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("upstream %s returned a redirect", up.Name)
		},
	}, nil
}

// ListToolsLegacy lists the upstream's tools over a throwaway session pinned
// to the 2025 (stateful) protocol family, the same handshake Router202511 uses
// for a 2025 client's tools/call (server/discover is short-circuited, so the
// client falls back to a legacy initialize). A dual-version upstream may
// advertise different tool definitions per protocol version: github-mcp-server
// v2 omits outputSchema (and structuredContent) on 2025 sessions. it uses the
// same TLS, header and oauth2 setup as the discovery client but neither
// touches up.dc nor harvests tool hints.
func (up *MCPServer) ListToolsLegacy(ctx context.Context) (*mcp.ListToolsResult, error) {
	base, err := up.newTransport()
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP transport: %w", err)
	}
	var inner http.RoundTripper = base
	if up.OAuth2 != nil {
		if _, err := up.tokenSource(ctx); err != nil {
			return nil, err
		}
		inner = &tokenInvalidator{base: &oauth2.Transport{Source: dynamicTokenSource{up: up, ctx: ctx}, Base: inner}, up: up}
	}
	httpC := &http.Client{
		Transport: &transport.DiscoverShortCircuit{
			Base: &transport.HeaderRoundTripper{Base: inner, Headers: up.headers},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("upstream %s returned a redirect", up.Name)
		},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcp-broker", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             up.URL,
		HTTPClient:           httpC,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("legacy connect: %w", err)
	}
	defer func() { _ = session.Close() }()
	if v := session.InitializeResult().ProtocolVersion; v >= protocol.Version2026 {
		return nil, fmt.Errorf("legacy session negotiated %s, not a 2025 revision", v)
	}
	var result mcp.ListToolsResult
	for page := 0; ; page++ {
		if page >= MaxListPages {
			return nil, fmt.Errorf("%w: legacy tools/list from upstream %q exceeded %d pages", ErrPageLimitExceeded, up.Name, MaxListPages)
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

// listenRouter sends subscriptions/listen over a transport with a shorter
// header timeout. an upstream behind a proxy that buffers SSE never sends the
// headers, and the sdk would hold Connect, and the manager loop with it, for
// the full ResponseHeaderTimeout. a listen that times out is non-fatal, like a
// rejected one, and polling covers freshness.
type listenRouter struct {
	base, listen http.RoundTripper
}

func (l *listenRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Mcp-Method") == "subscriptions/listen" {
		return l.listen.RoundTrip(req)
	}
	return l.base.RoundTrip(req)
}

// tokenInvalidator drops the cached token source when the upstream rejects the
// bearer token it carried. it sits above oauth2.Transport so it only sees
// responses to requests that actually presented a token.
type tokenInvalidator struct {
	base http.RoundTripper
	up   *MCPServer
}

func (t *tokenInvalidator) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.up.logger.Debug("upstream rejected access token, discarding cached token source",
			"upstream mcp server", t.up.ID())
		t.up.invalidateTokenSource()
	}
	return resp, err
}

// dynamicTokenSource resolves the upstream's source per request instead of
// capturing it when the transport is built. an oauth2.Transport holding the
// source directly would keep serving a token that invalidateTokenSource
// already dropped, since nothing re-reads up.tokenSrc until the next Connect
// and Connect normally reuses a live session.
type dynamicTokenSource struct {
	up  *MCPServer
	ctx context.Context
}

func (d dynamicTokenSource) Token() (*oauth2.Token, error) {
	ts, err := d.up.tokenSource(d.ctx)
	if err != nil {
		return nil, err
	}
	return ts.Token()
}

// sanitizedTokenSource replaces the oauth2 package's token error, which quotes
// the AS response body, with one naming the upstream only — the error becomes
// the /status Message. the detail is logged instead of dropped. it delegates
// caching to the wrapped ReuseTokenSource, so refresh still happens.
type sanitizedTokenSource struct {
	src    oauth2.TokenSource
	id     config.UpstreamMCPID
	logger *slog.Logger
}

func (s *sanitizedTokenSource) Token() (*oauth2.Token, error) {
	tok, err := s.src.Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			// ErrorCode is the parsed RFC 6749 "error" field, not the body: it
			// separates invalid_client from invalid_scope, and is empty in the
			// mislabelled-2xx case where the body would hold a token
			s.logger.Error("token request failed", "upstream mcp server", s.id,
				"status", re.Response.Status, "errorCode", re.ErrorCode)
		} else {
			s.logger.Error("token request failed", "upstream mcp server", s.id, "error", err)
		}
		return nil, fmt.Errorf("failed to obtain access token for upstream %s", s.id)
	}
	return tok, nil
}

// tokenSource returns this upstream's client-credentials source, building it on
// first use. it is cached so a reconnect reuses a still-valid token: Connect
// rebuilds the transport chain, and a source rebuilt alongside it would re-mint
// on every reconnect. a credential or CA change replaces the whole MCPServer,
// so config cannot make the cache stale; revocation can, which is what
// invalidateTokenSource handles.
func (up *MCPServer) tokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	up.tokenMu.Lock()
	defer up.tokenMu.Unlock()
	if up.tokenSrc != nil && up.tokenCtx.Err() == nil {
		return up.tokenSrc, nil
	}
	ts, err := up.newTokenSource(ctx)
	if err != nil {
		return nil, err
	}
	up.tokenSrc = ts
	up.tokenCtx = ctx
	return ts, nil
}

// invalidateTokenSource drops the cached source so the next transport build
// mints a fresh token. a revoked token is still unexpired, so the underlying
// ReuseTokenSource would otherwise serve it until expiry and every reconnect
// would fail the same way.
func (up *MCPServer) invalidateTokenSource() {
	up.tokenMu.Lock()
	up.tokenSrc = nil
	up.tokenCtx = nil
	up.tokenRejected = true
	up.tokenMu.Unlock()
}

// newTokenSource builds a client-credentials token source for this upstream.
// the AS is reached through a transport carrying the same trust pool as the
// upstream — so a private CA in the gateway bundle covers both — and
// deliberately not through the header chain: the AS is not an MCP server and
// must not see broker identity headers. the ReuseTokenSource underneath
// re-requests near expiry; wrapping it in another one would disable refresh.
func (up *MCPServer) newTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	// CEL guards the CRD, but the broker reads a mounted file
	if !strings.HasPrefix(up.OAuth2.TokenURL, "https://") {
		return nil, fmt.Errorf("token URL for upstream %s must use https", up.Name)
	}
	base, err := up.newTransport()
	if err != nil {
		return nil, err
	}
	cc := &clientcredentials.Config{
		ClientID:     up.OAuth2.ClientID,
		ClientSecret: up.OAuth2.ClientSecret,
		TokenURL:     up.OAuth2.TokenURL,
		Scopes:       up.OAuth2.Scopes,
	}
	// the https check above only covers the first hop. a 307 from the token
	// endpoint would re-POST the client secret wherever it points, plaintext
	// included, so no redirect is followed at all — token endpoints do not
	// legitimately redirect a client-credentials POST
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
		Transport: base,
		Timeout:   tokenRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("token endpoint for upstream %s returned a redirect", up.Name)
		},
	})
	return &sanitizedTokenSource{src: cc.TokenSource(ctx), id: up.ID(), logger: up.logger}, nil
}

// storeToolHints merges a page's hint harvest into the pending set for the
// current tools/list walk. The transport tee calls it once per response, so
// a later page that omits earlier tools must not drop their hints.
func (up *MCPServer) storeToolHints(raw map[string]ToolHints) {
	prefixed := make(map[string]ToolHints, len(raw))
	for name, h := range raw {
		prefixed[prefixedName(up.Prefix, name)] = h
	}
	up.hintsMu.Lock()
	defer up.hintsMu.Unlock()
	if up.pendingToolHints == nil {
		// No walk is open: the sdk reads page bodies on its own goroutines,
		// so this harvest can land after the walk committed. Merge into
		// the live set instead of replacing it, or a late page would drop
		// every other page's hints
		if up.toolHints == nil {
			up.toolHints = make(map[string]ToolHints, len(prefixed))
		}
		for name, h := range prefixed {
			up.toolHints[name] = h
		}
		return
	}
	// A walk is open. Pages fetched over HTTP land in the pending set and
	// the live set, so pages the SDK serves from its per-page TTL cache
	// (no HTTP round trip, no tee) still reflect the latest harvest, and
	// commitToolHints cannot erase hints observed before the walk. The
	// live set may still be nil on the very first walk.
	if up.toolHints == nil {
		up.toolHints = make(map[string]ToolHints, len(prefixed))
	}
	for name, h := range prefixed {
		up.pendingToolHints[name] = h
		up.toolHints[name] = h
	}
}

// beginToolHints opens a paginated tools/list walk: page harvests accumulate
// in a pending set until the walk ends.
func (up *MCPServer) beginToolHints() {
	up.hintsMu.Lock()
	up.pendingToolHints = make(map[string]ToolHints)
	up.prevToolHints = make(map[string]ToolHints, len(up.toolHints))
	for name, h := range up.toolHints {
		up.prevToolHints[name] = h
	}
	up.hintsMu.Unlock()
}

// commitToolHints installs the walk harvest as the hint set. listed is the
// set of served tool names the completed walk produced: previous hints are
// kept only for those tools (a page served from the SDK's per-page TTL
// cache produced no HTTP round trip, so its hint survives from the previous
// walk), while tools the fresh listing dropped lose their hints instead of
// lingering forever. Hints this walk observed over HTTP win over the
// previous listing: the previous value is only a fallback for served tools
// the walk did not re-observe.
func (up *MCPServer) commitToolHints(listed map[string]struct{}) {
	up.hintsMu.Lock()
	if up.pendingToolHints != nil {
		merged := make(map[string]ToolHints, len(up.pendingToolHints)+len(listed))
		for name := range listed {
			if h, ok := up.prevToolHints[name]; ok {
				merged[name] = h
			}
		}
		for name, h := range up.pendingToolHints {
			merged[name] = h
		}
		up.toolHints = merged
		up.pendingToolHints = nil
		up.prevToolHints = nil
	}
	up.hintsMu.Unlock()
}

// abandonToolHints drops a failed walk's pending set and restores the
// snapshot taken when the walk opened, so a failed walk leaves no partial
// hints behind.
func (up *MCPServer) abandonToolHints() {
	up.hintsMu.Lock()
	if up.pendingToolHints != nil {
		up.toolHints = up.prevToolHints
		if up.toolHints == nil {
			up.toolHints = make(map[string]ToolHints)
		}
		up.pendingToolHints = nil
		up.prevToolHints = nil
	}
	up.hintsMu.Unlock()
}

// mergeCacheScopes combines two pages' cache scopes the way AggregateCache
// combines upstreams: any private page keeps the merged listing private.
func mergeCacheScopes(a, b string) string {
	if a == CacheScopePrivate || b == CacheScopePrivate {
		return CacheScopePrivate
	}
	return CacheScopePublic
}

// minTTLMs combines two pages' TTL hints the way AggregateCache combines
// upstreams: min of non-zero values, and 0 wins (uncacheable page makes the
// whole listing uncacheable).
func minTTLMs(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	if a < b {
		return a
	}
	return b
}

// GetToolHints returns the raw annotation hints for a served (prefixed)
// tool name from the last tools/list exchange.
func (up *MCPServer) GetToolHints(served string) (ToolHints, bool) {
	up.hintsMu.RLock()
	defer up.hintsMu.RUnlock()
	h, ok := up.toolHints[served]
	return h, ok
}

// servedNames returns the served (prefixed) tool names of a completed
// listing.
func (up *MCPServer) servedNames(result *mcp.ListToolsResult) map[string]struct{} {
	names := make(map[string]struct{}, len(result.Tools))
	for _, t := range result.Tools {
		if t != nil {
			names[prefixedName(up.Prefix, t.Name)] = struct{}{}
		}
	}
	return names
}

// SetToolHintsForTesting seeds hints directly, keyed by served name.
// Only for use in tests.
func (up *MCPServer) SetToolHintsForTesting(hints map[string]ToolHints) {
	up.hintsMu.Lock()
	up.toolHints = hints
	up.hintsMu.Unlock()
}

// GetConfig return the config for the backend mcp server
func (up *MCPServer) GetConfig() config.MCPServer {
	var cat []string
	if len(up.Category) > 0 {
		cat = make([]string, len(up.Category))
		copy(cat, up.Category)
	}
	var tags []string
	if len(up.Tags) > 0 {
		tags = make([]string, len(up.Tags))
		copy(tags, up.Tags)
	}
	var guardrailsConfigIDs []string
	if len(up.GuardrailsConfigIDs) > 0 {
		guardrailsConfigIDs = make([]string, len(up.GuardrailsConfigIDs))
		copy(guardrailsConfigIDs, up.GuardrailsConfigIDs)
	}
	var supportedProtocolVersions []string
	if len(up.SupportedProtocolVersions) > 0 {
		supportedProtocolVersions = make([]string, len(up.SupportedProtocolVersions))
		copy(supportedProtocolVersions, up.SupportedProtocolVersions)
	}
	return config.MCPServer{
		Name:                up.Name,
		URL:                 up.URL,
		Prefix:              up.Prefix,
		State:               up.State,
		Hostname:            up.Hostname,
		Credential:          up.Credential,
		CACert:              up.CACert,
		TokenURLElicitation: up.TokenURLElicitation,
		OAuth2:              up.OAuth2,
		UserSpecificList:    up.UserSpecificList,
		Category:            cat,
		Hint:                up.Hint,
		Tags:                tags,
		GuardrailsConfigIDs: guardrailsConfigIDs,
		LegacyToolsMaxAge:   up.LegacyToolsMaxAge,

		SupportedProtocolVersions: supportedProtocolVersions,
	}
}

// IsEnabled returns true if the server should be connected to and have its tools registered.
func (up *MCPServer) IsEnabled() bool {
	return up.State == "" || up.State == string(mcpv1.ServerStateEnabled)
}

// ProtocolInfo returns the initialize result with the protocol information stored in it
func (up *MCPServer) ProtocolInfo() *mcp.InitializeResult {
	return up.initResult()
}

// initResult snapshots the initialize result under the lock: Connect replaces
// it on every reconnect while broker request goroutines read it.
func (up *MCPServer) initResult() *mcp.InitializeResult {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	return up.init
}

// GetPrefix returns the prefix for this server
func (up *MCPServer) GetPrefix() string {
	return up.Prefix
}

// GetName returns the name of the MCP Server
func (up *MCPServer) GetName() string {
	return up.Name
}

// SupportsToolsListChanged validates the mcp server supports tools/list_changed notifications.
func (up *MCPServer) SupportsToolsListChanged() bool {
	init := up.initResult()
	if init == nil || init.Capabilities == nil || init.Capabilities.Tools == nil {
		return false
	}
	return init.Capabilities.Tools.ListChanged
}

// Connect establishes a connection to the upstream MCP server using the
// official SDK's Client+ClientSession pattern.
func (up *MCPServer) Connect(ctx context.Context, onConnection func()) error {
	up.clientMu.RLock()
	connected := up.session != nil
	sessionDone := up.sessionDone
	up.clientMu.RUnlock()
	if connected {
		select {
		case <-sessionDone:
			// the sdk already closed the connection (e.g. a plain-text 4xx, or a
			// refused resume of a listen stream that sent an event id). stateless
			// upstreams have no connection-lost watcher, so reconnect here; the
			// close error of a dead session carries nothing new
			up.logger.Debug("upstream session closed, reconnecting", "upstream", up.ID())
			_ = up.Disconnect()
		default:
			up.tokenMu.Lock()
			rejected := up.tokenRejected
			up.tokenMu.Unlock()
			if !rejected {
				return nil
			}
			if err := up.Disconnect(); err != nil {
				return fmt.Errorf("failed to disconnect rejected upstream session: %w", err)
			}
		}
	}
	up.tokenMu.Lock()
	up.tokenRejected = false
	up.tokenMu.Unlock()

	httpC, err := up.buildHTTPClient(ctx)
	if err != nil {
		return fmt.Errorf("failed to build HTTP client: %w", err)
	}
	streamTransport := &mcp.StreamableClientTransport{
		Endpoint:   up.URL,
		HTTPClient: httpC,
		MaxRetries: 3,
		// the sdk opens the standalone GET SSE stream synchronously inside
		// Connect on a context detached from ours and treats its failure as
		// session-fatal (MaxRetries x ResponseHeaderTimeout blocked, ~125s).
		// upstreams that mishandle the GET must not poison the session, so
		// the sdk never owns that stream: the broker's notification watcher
		// holds it with non-fatal semantics, and the manager's periodic
		// re-list backstops freshness.
		DisableStandaloneSSE: true,
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "mcp-broker",
		Version: "0.0.1",
	}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{
			// roots.listChanged matches what mark3labs declared upstream;
			// deprecated in SEP-2577 but still what legacy upstreams expect
			RootsV2:     &mcp.RootCapabilities{ListChanged: true}, //nolint:staticcheck // deliberate parity with mark3labs
			Elicitation: &mcp.ElicitationCapabilities{},
		},
		// no-ops: setting them makes the sdk open subscriptions/listen on 2026
		// upstreams that advertise listChanged; dispatch happens in the
		// receiving middleware below. since go-sdk v1.8.0 a rejected listen
		// (e.g. a 404 from GitHub MCP or FastMCP 4.x) is non-fatal, and the TTL
		// poll covers freshness.
		ToolListChangedHandler:   func(context.Context, *mcp.ToolListChangedRequest) {},
		PromptListChangedHandler: func(context.Context, *mcp.PromptListChangedRequest) {},
	})
	// wire the notification handler before the session exists so nothing
	// arriving during or right after the handshake is missed
	client.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			up.logger.Debug("upstream receiving middleware", "upstream", up.ID(), "method", method)
			// next first: the sdk drops its cached 2026 list there, and the
			// manager re-lists as soon as it is notified
			res, err := next(ctx, method, req)
			if method == "notifications/tools/list_changed" || method == "notifications/prompts/list_changed" {
				up.logger.Debug("upstream notification received", "upstream", up.ID(), "notification", method)
				up.notify(method)
			}
			return res, err
		}
	})

	up.clientMu.Lock()
	up.client = client
	up.clientMu.Unlock()

	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	up.logger.Debug("connecting to upstream", "upstream", up.ID(), "endpoint", up.URL)
	session, err := client.Connect(connectCtx, streamTransport, nil)
	if err != nil {
		return fmt.Errorf("failed to connect client for upstream %s : %w", up.ID(), err)
	}

	// only sessions without an ID: OnConnectionLost owns the rest, and a
	// second observer would race it into closing the replacement session
	var done chan struct{}
	if session.ID() == "" {
		done = make(chan struct{})
		go func() { _ = session.Wait(); close(done) }()
	}

	up.clientMu.Lock()
	up.session = session
	up.sessionDone = done
	up.init = session.InitializeResult()
	up.clientMu.Unlock()

	negotiated := up.init.ProtocolVersion
	up.dc.SetConnected()
	// An operator override short-circuits discovery: skip the discover-capture
	// wait entirely and trust the configured list.
	var captured []string
	if len(up.SupportedProtocolVersions) == 0 {
		if c, verr := up.dc.Versions(); verr == nil {
			captured = c
		}
	}
	versions := resolveSupportedVersions(up.SupportedProtocolVersions, captured, negotiated)
	// published under the lock: other upstreams' manager loops rebuild the
	// routing table, reading these, while this one reconnects
	up.clientMu.Lock()
	up.supportedVersions = versions
	up.clientMu.Unlock()
	up.logger.Debug("upstream connected", "upstream", up.ID(), "negotiated-protocol", negotiated, "supported-versions", versions, "uses-stateless", up.UsesStatelessProtocol())

	// session-ful 2025 upstreams use the custom GET SSE notificationWatcher for
	// push notifications. 2026 upstreams push over the sdk's subscriptions/listen
	// stream (see client options above), backed up by TTL-based polling; the sdk
	// does not reopen that stream once it ends. a session-less 2025 upstream has
	// no Mcp-Session-Id to key the standalone GET SSE stream on and relies on
	// polling alone.
	if !up.UsesStatelessProtocol() {
		up.logger.Debug("starting GET SSE notification watcher", "upstream", up.ID(), "negotiated-protocol", negotiated)
		up.startNotificationWatcher(ctx, httpC, session)
	}

	// register notification and connection-lost handlers after session is
	// assigned so OnConnectionLost can start session.Wait() immediately
	onConnection()

	return nil
}

// startNotificationWatcher watches the upstream's standalone SSE stream
// for the lifetime of the session. ctx is the manager's: cancellation on
// manager stop ends the watch even without an explicit Disconnect.
func (up *MCPServer) startNotificationWatcher(ctx context.Context, httpC *http.Client, session *mcp.ClientSession) {
	watchCtx, cancel := context.WithCancel(ctx)
	w := &notificationWatcher{
		endpoint:   up.URL,
		httpClient: httpC,
		// the sdk exposes the server-assigned Mcp-Session-Id directly;
		// empty for stateless upstreams, which then see a bare GET
		sessionID:       session.ID(),
		protocolVersion: up.init.ProtocolVersion,
		serverID:        string(up.ID()),
		notify:          up.notify,
		logger:          up.logger,
		done:            make(chan struct{}),
	}
	up.clientMu.Lock()
	up.watcher = w
	up.watcherCancel = cancel
	up.clientMu.Unlock()
	go w.watch(watchCtx)
}

// stopNotificationWatcher cancels the current watcher, if any, and waits
// for its goroutine to exit. must not be called holding clientMu.
func (up *MCPServer) stopNotificationWatcher() {
	up.clientMu.Lock()
	w, cancel := up.watcher, up.watcherCancel
	up.watcher, up.watcherCancel = nil, nil
	up.clientMu.Unlock()
	if cancel != nil {
		cancel()
		<-w.done
	}
}

// Disconnect closes the connection to the upstream MCP server.
func (up *MCPServer) Disconnect() error {
	up.stopNotificationWatcher()

	up.clientMu.Lock()
	defer up.clientMu.Unlock()

	if up.session != nil {
		if err := up.session.Close(); err != nil {
			up.session = nil
			up.client = nil
			return fmt.Errorf("failed to close session %w", err)
		}
	}
	up.session = nil
	up.client = nil
	return nil
}

// currentSession snapshots the session pointer under the lock. callers use
// the snapshot without holding clientMu: holding an RLock across network
// I/O would block Disconnect, and the SDK session is safe for concurrent
// use after a racing Disconnect (calls just fail).
func (up *MCPServer) currentSession() *mcp.ClientSession {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	return up.session
}

// OnNotification registers the tool/prompt list changed notification
// handler. May be called before Connect: the handler is stored on the
// upstream and dispatched by middleware wired into every client this
// upstream creates, before its session is established.
func (up *MCPServer) OnNotification(handler func(method string)) {
	up.notifyMu.Lock()
	up.notifyHandler = handler
	up.notifyMu.Unlock()
}

// notify dispatches a notification method to the registered handler.
func (up *MCPServer) notify(method string) {
	up.notifyMu.RLock()
	handler := up.notifyHandler
	up.notifyMu.RUnlock()
	if handler != nil {
		handler(method)
	}
}

// OnConnectionLost registers a connection lost handler.
// In the official SDK, connection loss is observed via session.Wait().
// only upstreams that return an Mcp-Session-Id are watched. for stateless
// ones, Connect replaces a session the SDK has closed on the next tick,
// which already runs under the manager's backoff.
func (up *MCPServer) OnConnectionLost(handler func(err error)) {
	session := up.currentSession()
	if session == nil {
		return
	}
	if session.ID() == "" {
		up.logger.Debug("skipping connection-lost watcher, no session ID from upstream", "upstream", up.ID())
		return
	}
	go func() {
		if err := session.Wait(); err != nil {
			// only fire for the currently tracked session; a planned
			// Disconnect replaces up.session before the old Wait returns
			if up.currentSession() != session {
				up.logger.Debug("ignoring connection loss from superseded session", "upstream", up.ID())
				return
			}
			handler(err)
		}
	}()
}

// UsesStatelessProtocol returns true if the upstream is stateless: it either
// negotiated protocol version 2026-07-28 or later, or it issued no
// Mcp-Session-Id — an upstream on an older MCP SDK down-negotiates to an
// earlier 2025 revision and runs the streamable-HTTP transport in stateless
// mode. Returns false when not connected: nothing to classify yet.
func (up *MCPServer) UsesStatelessProtocol() bool {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	if up.init == nil {
		return false
	}
	if up.init.ProtocolVersion >= protocol.Version2026 {
		return true
	}
	return up.session != nil && up.session.ID() == ""
}

// resolveSupportedVersions determines the protocol versions the broker treats
// an upstream as supporting. An explicit operator override wins over the
// versions captured from server/discover, which in turn win over the single
// version negotiated at initialize. The negotiated version is always included,
// since the upstream demonstrably serves it. The returned slice never aliases
// the override or captured input.
func resolveSupportedVersions(override, captured []string, negotiated string) []string {
	var versions []string
	switch {
	case len(override) > 0:
		versions = slices.Clone(override)
	case len(captured) > 0:
		versions = slices.Clone(captured)
	}
	if negotiated != "" && !slices.Contains(versions, negotiated) {
		versions = append(versions, negotiated)
	}
	return versions
}

// SupportedVersions returns the list of protocol versions this upstream supports.
// Returns nil if not yet connected (init is nil).
func (up *MCPServer) SupportedVersions() []string {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	if len(up.supportedVersions) == 0 {
		return nil
	}
	// return a copy to prevent mutation
	result := make([]string, len(up.supportedVersions))
	copy(result, up.supportedVersions)
	return result
}

// SupportsVersion returns true if this upstream supports the given protocol version.
func (up *MCPServer) SupportsVersion(v string) bool {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	return slices.Contains(up.supportedVersions, v)
}

// Ping sends a ping request to the upstream MCP server to check connectivity.
// Returns nil for stateless upstreams: on 2026-07-28 the SDK does not inject
// the required _meta fields on ping requests (SDK bug), and a session-less
// upstream has no session to ping at all. For both, a successful Connect is
// sufficient proof of connectivity.
func (up *MCPServer) Ping(ctx context.Context) error {
	if up.UsesStatelessProtocol() {
		return nil
	}
	session := up.currentSession()
	if session == nil {
		return fmt.Errorf("client not connected")
	}
	return session.Ping(ctx, nil)
}

// ToolsCacheMetadata returns the cache metadata from the last tools/list response.
func (up *MCPServer) ToolsCacheMetadata() CacheMetadata {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	return up.toolsCacheMeta
}

// PromptsCacheMetadata returns the cache metadata from the last prompts/list response.
func (up *MCPServer) PromptsCacheMetadata() CacheMetadata {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	return up.promptsCacheMeta
}

// SetCacheMetadataForTesting sets cache metadata directly for testing.
func (up *MCPServer) SetCacheMetadataForTesting(toolsMeta, promptsMeta CacheMetadata) {
	up.clientMu.Lock()
	defer up.clientMu.Unlock()
	up.toolsCacheMeta = toolsMeta
	up.promptsCacheMeta = promptsMeta
}

// SupportsPrompts checks if the upstream server declared prompt capabilities
func (up *MCPServer) SupportsPrompts() bool {
	init := up.initResult()
	if init == nil || init.Capabilities == nil {
		return false
	}
	return init.Capabilities.Prompts != nil
}

// SupportsPromptsListChanged validates the mcp server supports prompts/list_changed notifications
func (up *MCPServer) SupportsPromptsListChanged() bool {
	init := up.initResult()
	if init == nil || init.Capabilities == nil || init.Capabilities.Prompts == nil {
		return false
	}
	return init.Capabilities.Prompts.ListChanged
}

// MaxListPages bounds the pagination loop over paginated upstream list
// responses so a misbehaving upstream cannot pin the broker in an endless
// cursor walk.
const MaxListPages = 100

// ErrPageLimitExceeded is returned when a list walk hits MaxListPages.
// Callers can test for it to avoid retrying what a reconnect cannot fix.
var ErrPageLimitExceeded = errors.New("list pages exceeded")

// listFetchTimeout bounds one full list walk (all pages), so upstream
// pagination cannot extend discovery past a fixed deadline.
const listFetchTimeout = 30 * time.Second

// listAllPrompts fetches every prompt page, following NextCursor. The
// returned result carries all prompts plus the shortest TTLMs (an
// uncacheable page makes the whole listing uncacheable, like
// AggregateCache) and the final page's CacheScope; nil prompts are
// preserved.
func (up *MCPServer) listAllPrompts(ctx context.Context, session *mcp.ClientSession) (*mcp.ListPromptsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, listFetchTimeout)
	defer cancel()
	var result mcp.ListPromptsResult
	for page := 0; ; page++ {
		if page >= MaxListPages {
			return nil, fmt.Errorf("%w: prompts/list from upstream %q exceeded %d pages", ErrPageLimitExceeded, up.Name, MaxListPages)
		}
		res, err := session.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: result.NextCursor})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return &result, nil
		}
		result.Prompts = append(result.Prompts, res.Prompts...)
		result.NextCursor = res.NextCursor
		if page == 0 {
			result.TTLMs = res.TTLMs
			result.CacheScope = res.CacheScope
		} else {
			result.TTLMs = minTTLMs(result.TTLMs, res.TTLMs)
			result.CacheScope = mergeCacheScopes(result.CacheScope, res.CacheScope)
		}
		if res.NextCursor == "" {
			return &result, nil
		}
	}
}

// listAllTools is the tools counterpart of listAllPrompts.
func (up *MCPServer) listAllTools(ctx context.Context, session *mcp.ClientSession) (*mcp.ListToolsResult, error) {
	// take the walk lock before starting the per-walk deadline: a queued
	// caller must not burn its list budget waiting for the previous walk
	// to release the lock
	up.walkMu.Lock()
	defer up.walkMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, listFetchTimeout)
	defer cancel()
	up.beginToolHints()
	var result mcp.ListToolsResult
	for page := 0; ; page++ {
		if page >= MaxListPages {
			up.abandonToolHints()
			return nil, fmt.Errorf("%w: tools/list from upstream %q exceeded %d pages", ErrPageLimitExceeded, up.Name, MaxListPages)
		}
		res, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: result.NextCursor})
		if err != nil {
			up.abandonToolHints()
			return nil, err
		}
		if res == nil {
			up.commitToolHints(up.servedNames(&result))
			return &result, nil
		}
		result.Tools = append(result.Tools, res.Tools...)
		result.NextCursor = res.NextCursor
		if page == 0 {
			result.TTLMs = res.TTLMs
			result.CacheScope = res.CacheScope
		} else {
			result.TTLMs = minTTLMs(result.TTLMs, res.TTLMs)
			result.CacheScope = mergeCacheScopes(result.CacheScope, res.CacheScope)
		}
		if res.NextCursor == "" {
			up.commitToolHints(up.servedNames(&result))
			return &result, nil
		}
	}
}

// listAllResources is the resources counterpart of listAllPrompts.
func (up *MCPServer) listAllResources(ctx context.Context, session *mcp.ClientSession) (*mcp.ListResourcesResult, error) {
	ctx, cancel := context.WithTimeout(ctx, listFetchTimeout)
	defer cancel()
	var result mcp.ListResourcesResult
	for page := 0; ; page++ {
		if page >= MaxListPages {
			return nil, fmt.Errorf("%w: resources/list from upstream %q exceeded %d pages", ErrPageLimitExceeded, up.Name, MaxListPages)
		}
		res, err := session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: result.NextCursor})
		if err != nil {
			return nil, err
		}
		// Re-use the accumulated NextCursor: pages that return no
		// resources do not clear progress.
		if res == nil {
			return &result, nil
		}
		result.Resources = append(result.Resources, res.Resources...)
		result.NextCursor = res.NextCursor
		if res.NextCursor == "" {
			return &result, nil
		}
	}
}

// ListPrompts retrieves the list of available prompts from the upstream MCP server
func (up *MCPServer) ListPrompts(ctx context.Context) (*mcp.ListPromptsResult, error) {
	session := up.currentSession()
	if session == nil {
		return nil, fmt.Errorf("client not connected")
	}
	result, err := up.listAllPrompts(ctx, session)
	if err != nil {
		return nil, err
	}
	// partial update: preserve UserSpecificList set at construction
	up.clientMu.Lock()
	up.promptsCacheMeta.TTLMs = result.TTLMs
	up.promptsCacheMeta.CacheScope = result.CacheScope
	up.clientMu.Unlock()
	return result, nil
}

// ListTools retrieves the list of available tools from the upstream MCP server
func (up *MCPServer) ListTools(ctx context.Context) (*mcp.ListToolsResult, error) {
	session := up.currentSession()
	if session == nil {
		return nil, fmt.Errorf("client not connected")
	}
	result, err := up.listAllTools(ctx, session)
	if err != nil {
		return nil, err
	}
	// partial update: preserve UserSpecificList set at construction
	up.clientMu.Lock()
	up.toolsCacheMeta.TTLMs = result.TTLMs
	up.toolsCacheMeta.CacheScope = result.CacheScope
	up.clientMu.Unlock()
	return result, nil
}

// SupportsResources checks if the upstream server declared resource capabilities
func (up *MCPServer) SupportsResources() bool {
	up.clientMu.RLock()
	defer up.clientMu.RUnlock()
	if up.init == nil || up.init.Capabilities == nil {
		return false
	}
	return up.init.Capabilities.Resources != nil
}

// ListResources retrieves the list of available resources from the upstream MCP server
func (up *MCPServer) ListResources(ctx context.Context) (*mcp.ListResourcesResult, error) {
	session := up.currentSession()
	if session == nil {
		return nil, fmt.Errorf("client not connected")
	}
	result, err := up.listAllResources(ctx, session)
	if err != nil {
		return nil, err
	}
	return result, nil
}
