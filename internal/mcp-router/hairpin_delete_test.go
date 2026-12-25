package mcprouter

import (
	"log/slog"
	"os"
	"sync/atomic"
	"testing"

	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/routing"
	"github.com/Kuadrant/mcp-gateway/internal/session"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcV3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"
)

// TestProcess_HairpinDelete covers the header-phase routing of the DELETE the
// router sends to close a backend session it opened through the hairpin. It has
// no body, so without header-phase routing it lands on the broker, which
// answers 200 and never tells the upstream.
func TestProcess_HairpinDelete(t *testing.T) {
	const (
		backendHost  = "backend.mcp.local"
		externalHost = "mcp.example.com"
	)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cache, err := session.NewCache()
	require.NoError(t, err)
	jwtMgr, err := session.NewJWTManager("0123456789abcdef0123456789abcdef", 0, logger, cache)
	require.NoError(t, err)

	newServer := func() *ExtProcServer {
		cfg := &config.MCPServersConfig{MCPGatewayExternalHostname: externalHost}
		rc := atomic.Pointer[config.MCPServersConfig]{}
		rc.Store(cfg)
		srv := &ExtProcServer{Logger: logger, SessionCache: cache}
		srv.RoutingConfig.Store(cfg)
		srv.Router = &routing.Router202511{
			RoutingConfig: &rc,
			Table:         func() routing.RoutingTable { return routing.NewTableBuilder().Build() },
			SessionCache:  cache,
			JWTManager:    jwtMgr,
			Logger:        logger,
		}
		srv.ResponseHandler = &routing.ResponseHandler202511{RoutingConfig: &srv.RoutingConfig, SessionCache: cache, Logger: logger}
		return srv
	}
	hdr := func(k, v string) *corev3.HeaderValue { return &corev3.HeaderValue{Key: k, RawValue: []byte(v)} }
	opt := func(k, v string) *corev3.HeaderValueOption { return &corev3.HeaderValueOption{Header: hdr(k, v)} }
	deleteHeaders := func(extra ...*corev3.HeaderValue) *extProcV3.ProcessingRequest {
		hs := append([]*corev3.HeaderValue{hdr(":method", "DELETE"), hdr(":path", "/mcp"), hdr("mcp-session-id", "backend-session")}, extra...)
		return &extProcV3.ProcessingRequest{Request: &extProcV3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extProcV3.HttpHeaders{EndOfStream: true, Headers: &corev3.HeaderMap{Headers: hs}},
		}}
	}
	headersResponse := func(authority string, remove ...string) []*extProcV3.ProcessingResponse {
		return []*extProcV3.ProcessingResponse{{Response: &extProcV3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extProcV3.HeadersResponse{Response: &extProcV3.CommonResponse{
				HeaderMutation: &extProcV3.HeaderMutation{
					SetHeaders:    []*corev3.HeaderValueOption{opt(":authority", authority)},
					RemoveHeaders: remove,
				},
			}},
		}}}
	}

	t.Run("valid token routes the DELETE to the backend host", func(t *testing.T) {
		token, err := jwtMgr.GenerateBackendInitToken(backendHost)
		require.NoError(t, err)
		mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{{
			msg: deleteHeaders(hdr("mcp-init-host", backendHost), hdr("router-key", token)),
			resp: headersResponse(backendHost,
				"mcp-init-host", "router-key", "x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"),
		}, responseHeadersStep()})
		require.NoError(t, newServer().Process(mock))
		mock.verifyAllResponsesConsumed()
	})

	t.Run("token bound to another host is rejected", func(t *testing.T) {
		token, err := jwtMgr.GenerateBackendInitToken("other.mcp.local")
		require.NoError(t, err)
		mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{{
			msg:  deleteHeaders(hdr("mcp-init-host", backendHost), hdr("router-key", token)),
			resp: []*extProcV3.ProcessingResponse{immediateResponse(typev3.StatusCode_BadRequest)},
		}})
		require.NoError(t, newServer().Process(mock))
		mock.verifyAllResponsesConsumed()
	})

	t.Run("a client DELETE without mcp-init-host still goes to the gateway", func(t *testing.T) {
		mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{{
			msg:  deleteHeaders(),
			resp: headersResponse(externalHost, "x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"),
		}, responseHeadersStep()})
		require.NoError(t, newServer().Process(mock))
		mock.verifyAllResponsesConsumed()
	})
}
