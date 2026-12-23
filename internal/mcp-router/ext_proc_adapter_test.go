// Package mcprouter ext proc process
package mcprouter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Kuadrant/mcp-gateway/internal/config"
	api "github.com/Kuadrant/mcp-gateway/internal/guardrails/api"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"github.com/Kuadrant/mcp-gateway/internal/routing"
	"github.com/Kuadrant/mcp-gateway/internal/session"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprochttp "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extProcV3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/metadata"
)

type mockProcessServerMessageAndErr struct {
	msg     *extProcV3.ProcessingRequest
	msgErr  error
	resp    []*extProcV3.ProcessingResponse
	sendErr error // if set, Send returns this error for any response in this step
}

type mockProcessServer struct {
	t              *testing.T
	requestCursor  int
	serverStream   []mockProcessServerMessageAndErr
	responseCursor int
}

// verifyAllResponsesConsumed checks that every step's expected responses were fully sent
// that every step was reached and all its expected responses were sent.
// Earlier steps are validated inline by Send; this catches the last step having fewer sends
// than expected and any steps that were never reached at all.
func (m *mockProcessServer) verifyAllResponsesConsumed() {
	for i, step := range m.serverStream {
		if step.msgErr != nil {
			// error steps don't produce responses
			continue
		}
		if i > m.requestCursor {
			require.Failf(m.t, "unreached step", "step %d was never processed (stopped at step %d)", i, m.requestCursor)
		}
		if i == m.requestCursor {
			require.Equal(m.t, len(step.resp), m.responseCursor,
				"step %d: expected %d responses but only %d were sent", i, len(step.resp), m.responseCursor)
		}
	}
}

// this ensures that mockProcessServer implements the MCPBroker interface
var _ extProcV3.ExternalProcessor_ProcessServer = &mockProcessServer{}

func TestProcess_InvalidBody(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		// invalid MCP body (missing jsonrpc 2.0) triggers ImmediateResponse(400)
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        []byte("{}"),
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				immediateResponse(400),
			},
		},
		// nil response headers triggers ImmediateResponse(500)
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseHeaders{},
			},
			resp: []*extProcV3.ProcessingResponse{
				immediateResponse(500),
			},
		},
	})

	err := srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no response headers or request headers")
	mock.verifyAllResponsesConsumed()
}

// a body repeating a JSON-RPC member under another case is rejected: the router
// would read the merged value while a case-sensitive upstream reads the original
func TestProcess_RejectsCaseVariantMembers(t *testing.T) {
	// issue #1671: on 2026-07-28 an unprefixed tools/call is forwarded as the
	// original bytes, so guardrails would check the PARAMS decoy while the
	// upstream runs params
	toolCall2026 := `{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
		`"params":{"name":"s1_echo","arguments":{"sql":"DROP TABLE users"}},` +
		`"PARAMS":{"name":"s1_echo","arguments":{"sql":"SELECT 1"}}}`

	tests := []struct {
		name    string
		headers func() mockProcessServerMessageAndErr
		body    string
	}{
		{
			// would otherwise be passed to the broker as tools/list
			name:    "2025 params decoy",
			headers: requestHeadersStep,
			body:    `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{},"PARAMS":{"cursor":"x"}}`,
		},
		{
			name:    "2025 method decoy",
			headers: requestHeadersStep,
			body:    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"},"METHOD":"tools/list"}`,
		},
		{
			name:    "2026 tools/call params decoy",
			headers: requestHeadersStep202607,
			body:    toolCall2026,
		},
		{
			name:    "2026 tools/call params decoy first",
			headers: requestHeadersStep202607,
			body: `{"PARAMS":{"name":"s1_echo","arguments":{"sql":"SELECT 1"}},` +
				`"jsonrpc":"2.0","id":1,"method":"tools/call",` +
				`"params":{"name":"s1_echo","arguments":{"sql":"DROP TABLE users"}}}`,
		},
		{
			name:    "2026 tools/call method decoy",
			headers: requestHeadersStep202607,
			body:    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}},"Method":"tools/list"}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			// rejection must happen before routing, where guardrails run
			srv.Router = &routerMustNotRun{t: t}
			srv.Router202607 = &routerMustNotRun{t: t}
			srv.ResponseHandler2026 = &stubResponseHandler{}
			mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
				tc.headers(),
				{
					msg: &extProcV3.ProcessingRequest{
						Request: &extProcV3.ProcessingRequest_RequestBody{
							RequestBody: &extProcV3.HttpBody{Body: []byte(tc.body), EndOfStream: true},
						},
					},
					resp: []*extProcV3.ProcessingResponse{immediateResponse(400)},
				},
				{msgErr: io.EOF},
			})
			require.ErrorIs(t, srv.Process(mock), io.EOF)
			mock.verifyAllResponsesConsumed()
		})
	}
}

func TestProcess_HappyPath(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		// valid MCP request routed to broker
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{
									SetHeaders: []*corev3.HeaderValueOption{
										{Header: &corev3.HeaderValue{Key: "x-mcp-method", RawValue: []byte("tools/list")}},
										{Header: &corev3.HeaderValue{Key: "x-mcp-servername", RawValue: []byte("mcpBroker")}},
									},
								},
							},
						},
					},
				},
			},
		},
		responseHeadersStep(),
	})

	err := srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

func TestProcess_EmptyBody(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        []byte{},
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{},
						},
					},
				},
			},
		},
		responseHeadersStep(),
	})

	err := srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

func TestProcess_UnmarshalError(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        []byte("not json at all"),
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				immediateResponse(400),
			},
		},
		responseHeadersStep(),
	})

	err := srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

func TestProcess_NilRequestHeaders(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestHeaders{},
			},
			resp: []*extProcV3.ProcessingResponse{
				immediateResponse(500),
			},
		},
	})

	err := srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no request headers present")
	mock.verifyAllResponsesConsumed()
}

func TestProcess_RecvError(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		{
			msgErr: fmt.Errorf("connection reset"),
		},
	})

	err := srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "connection reset")
}

func TestProcess_EndOfStream(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		// headers with EndOfStream=true (GET request)
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcV3.HttpHeaders{
						EndOfStream: true,
						Headers: &corev3.HeaderMap{
							Headers: []*corev3.HeaderValue{
								{Key: ":method", Value: "GET"},
								{Key: ":path", Value: "/mcp"},
							},
						},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestHeaders{
						RequestHeaders: &extProcV3.HeadersResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{
									SetHeaders: []*corev3.HeaderValueOption{
										{Header: &corev3.HeaderValue{Key: ":authority"}},
									},
									RemoveHeaders: []string{"x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"},
								},
							},
						},
					},
				},
			},
		},
		// body phase arrives despite EndOfStream — should get do-nothing response
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{},
						},
					},
				},
			},
		},
		responseHeadersStep(),
	})

	err := srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

func TestProcess_SendError(t *testing.T) {
	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{
							Headers: []*corev3.HeaderValue{},
						},
					},
				},
			},
			sendErr: fmt.Errorf("broken pipe"),
		},
	})

	err := srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "broken pipe")
}

func TestProcessSpanEnded(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	srv := newTestServer(t)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		responseHeadersStep(),
	})

	err := srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()

	spans := exporter.GetSpans()
	found := false
	for _, s := range spans {
		if s.Name == "mcp-router.process" {
			found = true
			require.False(t, s.EndTime.IsZero(), "span should have end time set")
			require.False(t, s.EndTime.Before(s.StartTime), "span end should not precede start (sync tracer may use equal timestamps)")
		}
	}
	require.True(t, found, "expected mcp-router.process span to be recorded")
}

func TestProcess_BufferedBodyExceedsMaxSize(t *testing.T) {
	srv := newTestServer(t)

	oversized := bytes.Repeat([]byte{'x'}, int(config.DefaultMaxBodyBytes)+1)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        oversized,
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				immediateResponse(413),
			},
		},
	})

	err := srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "request body too large")
	mock.verifyAllResponsesConsumed()
}

func newTestServer(t *testing.T) *ExtProcServer {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cache, err := session.NewCache()
	require.NoError(t, err)

	serverConfigs := []*config.MCPServer{
		{
			Name:     "dummy",
			URL:      "http://localhost:9090",
			Prefix:   "",
			State:    "Enabled",
			Hostname: "dummy",
		},
	}

	table := routing.NewTableBuilder().Build()
	routingConfig := atomic.Pointer[config.MCPServersConfig]{}
	routingConfig.Store(&config.MCPServersConfig{Servers: serverConfigs})

	router := &routing.Router202511{
		RoutingConfig: &routingConfig,
		Table:         func() routing.RoutingTable { return table },
		SessionCache:  cache,
		Logger:        logger,
	}

	mcpConfig := &config.MCPServersConfig{Servers: serverConfigs}

	server := &ExtProcServer{
		Logger:       logger,
		SessionCache: cache,
		Router:       router,
	}
	server.RoutingConfig.Store(mcpConfig)
	server.ResponseHandler = &routing.ResponseHandler202511{
		RoutingConfig:      &server.RoutingConfig,
		SessionCache:       cache,
		ElicitationEnabled: false,
		Logger:             logger,
	}
	return server
}

// requestHeadersStep returns a standard request headers step
func requestHeadersStep() mockProcessServerMessageAndErr {
	return mockProcessServerMessageAndErr{
		msg: &extProcV3.ProcessingRequest{
			Request: &extProcV3.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcV3.HttpHeaders{
					Headers: &corev3.HeaderMap{
						Headers: []*corev3.HeaderValue{
							{Key: "content-type", RawValue: []byte("application/json")},
						},
					},
				},
			},
		},
		resp: []*extProcV3.ProcessingResponse{
			{
				Response: &extProcV3.ProcessingResponse_RequestHeaders{
					RequestHeaders: &extProcV3.HeadersResponse{
						Response: &extProcV3.CommonResponse{
							HeaderMutation: &extProcV3.HeaderMutation{
								SetHeaders: []*corev3.HeaderValueOption{
									{Header: &corev3.HeaderValue{Key: ":authority"}},
								},
								RemoveHeaders: []string{"x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"},
							},
						},
					},
				},
			},
		},
	}
}

// requestHeadersStep202607 returns a request headers step for the
// 2026-07-28 header-based routing protocol. All callers route to the same
// "s1_echo" test tool.
func requestHeadersStep202607() mockProcessServerMessageAndErr {
	return mockProcessServerMessageAndErr{
		msg: &extProcV3.ProcessingRequest{
			Request: &extProcV3.ProcessingRequest_RequestHeaders{
				RequestHeaders: &extProcV3.HttpHeaders{
					Headers: &corev3.HeaderMap{
						Headers: []*corev3.HeaderValue{
							{Key: "content-type", RawValue: []byte("application/json")},
							{Key: "mcp-protocol-version", RawValue: []byte(protocol.Version2026)},
							{Key: "mcp-method", RawValue: []byte(routing.MethodToolCall)},
							{Key: "mcp-name", RawValue: []byte("s1_echo")},
						},
					},
				},
			},
		},
		resp: []*extProcV3.ProcessingResponse{
			{
				Response: &extProcV3.ProcessingResponse_RequestHeaders{
					RequestHeaders: &extProcV3.HeadersResponse{
						Response: &extProcV3.CommonResponse{
							HeaderMutation: &extProcV3.HeaderMutation{
								SetHeaders: []*corev3.HeaderValueOption{
									{Header: &corev3.HeaderValue{Key: ":authority"}},
								},
								RemoveHeaders: []string{"x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"},
							},
						},
					},
				},
			},
		},
	}
}

// responseHeadersStep returns a standard response headers step with 200 status
func responseHeadersStep() mockProcessServerMessageAndErr {
	return mockProcessServerMessageAndErr{
		msg: &extProcV3.ProcessingRequest{
			Request: &extProcV3.ProcessingRequest_ResponseHeaders{
				ResponseHeaders: &extProcV3.HttpHeaders{
					Headers: &corev3.HeaderMap{
						Headers: []*corev3.HeaderValue{
							{Key: ":status", Value: "200"},
						},
					},
				},
			},
		},
		resp: []*extProcV3.ProcessingResponse{
			{
				Response: &extProcV3.ProcessingResponse_ResponseHeaders{
					ResponseHeaders: &extProcV3.HeadersResponse{},
				},
			},
		},
	}
}

// immediateResponse returns an expected ImmediateResponse with the given status code
func immediateResponse(code typev3.StatusCode) *extProcV3.ProcessingResponse {
	return &extProcV3.ProcessingResponse{
		Response: &extProcV3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extProcV3.ImmediateResponse{
				Body:   []byte("dummy"),
				Status: &typev3.HttpStatus{Code: code},
				Headers: &extProcV3.HeaderMutation{
					SetHeaders: []*corev3.HeaderValueOption{
						{Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte("text/plain")}},
					},
				},
			},
		},
	}
}

func makeMockProcessServer(t *testing.T, expected []mockProcessServerMessageAndErr) *mockProcessServer {
	return &mockProcessServer{
		t:             t,
		requestCursor: -1,
		serverStream:  expected,
	}
}

// Context implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) Context() context.Context {
	return context.Background()
}

// Recv implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) Recv() (*extProcV3.ProcessingRequest, error) {
	m.requestCursor++
	m.responseCursor = 0
	step := m.serverStream[m.requestCursor]

	if step.msgErr != nil {
		return nil, step.msgErr
	}

	fmt.Printf("Mocking ext proc request of %#v\n", step.msg.Request)
	return step.msg, nil
}

// RecvMsg implements ext_procv3.ExternalProcessor_ProcessServer.
func (*mockProcessServer) RecvMsg(_ any) error {
	panic("unimplemented")
}

// Send implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) Send(actualResp *extProcV3.ProcessingResponse) error {
	require.NotNil(m.t, actualResp)

	fmt.Printf("On step %d/%d, Handling actual response of %#v\n", m.requestCursor, m.responseCursor, actualResp.Response)

	step := m.serverStream[m.requestCursor]
	if step.sendErr != nil {
		return step.sendErr
	}

	require.Less(m.t, m.responseCursor, len(step.resp), "no more expected responses left in the mock stream")
	expectedResponse := step.resp[m.responseCursor]
	require.NotNil(m.t, expectedResponse)

	switch v := expectedResponse.Response.(type) {
	case *extProcV3.ProcessingResponse_RequestHeaders:
		actualRequestHeaders, ok := actualResp.Response.(*extProcV3.ProcessingResponse_RequestHeaders)
		require.True(m.t, ok, "expected response type to be RequestHeaders, but it was a %T", actualResp.Response)
		require.Equal(m.t, v.RequestHeaders.Response.Status, actualRequestHeaders.RequestHeaders.Response.Status)
		requireMatchingCommonHeaderMutation(m.t, v.RequestHeaders.Response, actualRequestHeaders.RequestHeaders.Response)
	case *extProcV3.ProcessingResponse_RequestBody:
		actualRequestBody, ok := actualResp.Response.(*extProcV3.ProcessingResponse_RequestBody)
		require.True(m.t, ok, "expected response type to be RequestBody, but it was a %T", actualResp.Response)
		require.NotNil(m.t, v.RequestBody, "expected response needs body")
		require.NotNil(m.t, v.RequestBody.Response, "expected response needs response")
		if actualRequestBody.RequestBody.Response != nil && actualRequestBody.RequestBody.Response.Status != 0 {
			require.NotNil(m.t, v.RequestBody.Response)
			require.Equal(m.t, v.RequestBody.Response.Status, actualRequestBody.RequestBody.Response.Status)
		}
		requireMatchingCommonHeaderMutation(m.t, v.RequestBody.Response, actualRequestBody.RequestBody.Response)
		requireMatchingBodyMutation(m.t, v.RequestBody.Response, actualRequestBody.RequestBody.Response)
	case *extProcV3.ProcessingResponse_ResponseHeaders:
		actualRespHeaders, ok := actualResp.Response.(*extProcV3.ProcessingResponse_ResponseHeaders)
		require.True(m.t, ok, "expected response type to be ResponseHeaders, but it was a %T", actualResp.Response)
		_ = actualRespHeaders
		// only assert ModeOverride when the expected step specifies one
		if expectedResponse.ModeOverride != nil {
			require.Equal(m.t, expectedResponse.ModeOverride, actualResp.ModeOverride)
		}
	case *extProcV3.ProcessingResponse_ResponseBody:
		actualRespBody, ok := actualResp.Response.(*extProcV3.ProcessingResponse_ResponseBody)
		require.True(m.t, ok, "expected response type to be ResponseBody, but it was a %T", actualResp.Response)
		requireMatchingBodyMutation(m.t, v.ResponseBody.Response, actualRespBody.ResponseBody.Response)
	case *extProcV3.ProcessingResponse_ImmediateResponse:
		actualImmediateBody, ok := actualResp.Response.(*extProcV3.ProcessingResponse_ImmediateResponse)
		require.True(m.t, ok, "expected response type to be ImmediateResponse, but it was a %T", actualResp.Response)
		require.NotNil(m.t, actualImmediateBody.ImmediateResponse, "expected response needs body")
		require.NotNil(m.t, actualImmediateBody.ImmediateResponse.Body, "expected response needs body response")
		require.NotNil(m.t, v.ImmediateResponse.Body, "expected response needs body")
		// when the expected body is a real payload (not the "dummy" sentinel), assert
		// it exactly — this lets a test distinguish, e.g., a -32700 from a -32600 body
		if string(v.ImmediateResponse.Body) != "dummy" {
			require.Equal(m.t, string(v.ImmediateResponse.Body), string(actualImmediateBody.ImmediateResponse.Body))
		}
		requireMatchingHeaderMutation(m.t, v.ImmediateResponse.Headers, actualImmediateBody.ImmediateResponse.Headers)
		require.Equal(m.t, v.ImmediateResponse.GrpcStatus, actualImmediateBody.ImmediateResponse.GrpcStatus)
		requireMatchingHTTPStatus(m.t, v.ImmediateResponse.Status, actualImmediateBody.ImmediateResponse.Status)
	default:
		m.t.Fatalf("Unexpected response type %T", v)
		return nil
	}

	m.responseCursor++
	return nil
}

// SendHeader implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) SendHeader(metadata.MD) error {
	panic("unimplemented")
}

// SendMsg implements ext_procv3.ExternalProcessor_ProcessServer.
func (*mockProcessServer) SendMsg(_ any) error {
	panic("unimplemented")
}

// SetHeader implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) SetHeader(metadata.MD) error {
	panic("unimplemented")
}

// SetTrailer implements ext_procv3.ExternalProcessor_ProcessServer.
func (m *mockProcessServer) SetTrailer(metadata.MD) {
	panic("unimplemented")
}

func requireMatchingCommonHeaderMutation(t *testing.T, expected, actual *extProcV3.CommonResponse) {
	if expected == nil || expected.HeaderMutation == nil {
		if actual != nil {
			require.Nil(t, actual.HeaderMutation, "expected no response, got %+v", actual)
		}
		return
	}

	requireMatchingHeaderMutation(t, expected.HeaderMutation, actual.HeaderMutation)
}

func requireMatchingHeaderMutation(t *testing.T, expected, actual *extProcV3.HeaderMutation) {
	if expected == nil {
		if actual != nil {
			require.Nil(t, actual)
		}
		return
	}

	require.Equal(t, expected.RemoveHeaders, actual.RemoveHeaders)

	if len(expected.SetHeaders) < len(actual.SetHeaders) {
		for _, headerValueOption := range actual.SetHeaders {
			fmt.Printf("Unexpected set header difference, actual set header: %+v\n", headerValueOption)
		}
	}
	require.Equal(t, len(expected.SetHeaders), len(actual.SetHeaders))
	actualByKey := make(map[string]*corev3.HeaderValue, len(actual.SetHeaders))
	for _, h := range actual.SetHeaders {
		actualByKey[h.Header.Key] = h.Header
	}
	for _, expOpt := range expected.SetHeaders {
		exp := expOpt.Header
		act, ok := actualByKey[exp.Key]
		require.True(t, ok, "expected header %q not found in actual headers", exp.Key)
		if exp.Value != "" || act.Value != "" {
			require.Equal(t, exp.Value, act.Value, "mismatch on header %q Value", act.Key)
		}
		if len(exp.RawValue) > 0 || len(act.RawValue) > 0 {
			require.Equal(t, string(exp.RawValue), string(act.RawValue), "mismatch on header %q RawValue", act.Key)
		}
	}
}

func requireMatchingBodyMutation(t *testing.T, expected, actual *extProcV3.CommonResponse) {
	require.NotNil(t, expected, "expected response needs response")
	if expected.BodyMutation == nil {
		if actual != nil {
			require.Nil(t, actual.BodyMutation,
				"expected response needs body mutation; actual response has %+v",
				actual.BodyMutation)
		}
		return
	}

	require.Equal(t, expected.BodyMutation, actual.BodyMutation)
}

func requireMatchingHTTPStatus(t *testing.T, expected, actual *typev3.HttpStatus) {
	require.NotNil(t, expected, "actual HTTP status is %d", actual.Code)
	require.NotNil(t, actual)
	require.Equal(t, expected.Code, actual.Code)
}

// auditLogRecord holds fields captured from a single slog record.
type auditLogRecord struct {
	msg   string
	attrs map[string]string
}

// captureLogHandler is a minimal slog.Handler that calls fn for every record at Info+.
type captureLogHandler struct {
	fn func(slog.Record)
}

func (c *captureLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (c *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	c.fn(r)
	return nil
}

func (c *captureLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return c }
func (c *captureLogHandler) WithGroup(_ string) slog.Handler      { return c }

// stubRouter is a Router that always returns a successful passthrough decision.
type stubRouter struct{}

func (s *stubRouter) RouteRequest(_ context.Context, _ *routing.Request) *routing.Decision {
	return &routing.Decision{}
}

// stubErrorRouter is a Router that always returns an error decision with the given status code.
type stubErrorRouter struct{ statusCode int }

func (s *stubErrorRouter) RouteRequest(_ context.Context, _ *routing.Request) *routing.Decision {
	return &routing.Decision{Error: &routing.Error{StatusCode: s.statusCode, Message: "routing error"}}
}

// routerMustNotRun fails the test if a request reaches routing.
type routerMustNotRun struct{ t *testing.T }

func (r *routerMustNotRun) RouteRequest(_ context.Context, req *routing.Request) *routing.Decision {
	r.t.Errorf("request reached routing: %s", req.Body)
	return &routing.Decision{}
}

// stubResponseHandler is a ResponseHandler that always returns an empty decision.
type stubResponseHandler struct{}

func (s *stubResponseHandler) HandleResponse(_ context.Context, _ *routing.ResponseInput) *routing.ResponseDecision {
	return &routing.ResponseDecision{SetHeaders: map[string]string{}}
}

// bufferedResponseHandler simulates a ResponseDecision with guardrails buffering active.
type bufferedResponseHandler struct{}

func (b *bufferedResponseHandler) HandleResponse(_ context.Context, _ *routing.ResponseInput) *routing.ResponseDecision {
	return &routing.ResponseDecision{
		StreamBody:         true,
		BufferResponseBody: true,
		SetHeaders:         map[string]string{},
	}
}

// stubRouterGuardrails is a Router that stamps GuardrailsConfigIDs and ServerPrefix
// onto the parsed request so the response handler activates buffering.
type stubRouterGuardrails struct {
	configIDs    []string
	serverPrefix string
}

func (s *stubRouterGuardrails) RouteRequest(_ context.Context, req *routing.Request) *routing.Decision {
	if req != nil && req.Parsed != nil {
		req.Parsed.GuardrailsConfigIDs = s.configIDs
		req.Parsed.ServerPrefix = s.serverPrefix
	}
	return &routing.Decision{}
}

// allowAllChecker is an api.Checker that unconditionally allows every check.
type allowAllChecker struct{}

func (a *allowAllChecker) CheckRequest(_ context.Context, _ string, _ json.RawMessage, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (a *allowAllChecker) CheckResponse(_ context.Context, _ string, _ []byte, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (a *allowAllChecker) Close() error { return nil }

// blockAllChecker is an api.Checker that allows requests but blocks every response check.
type blockAllChecker struct{}

func (b *blockAllChecker) CheckRequest(_ context.Context, _ string, _ json.RawMessage, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (b *blockAllChecker) CheckResponse(_ context.Context, _ string, _ []byte, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusBlocked}, nil
}

func (b *blockAllChecker) Close() error { return nil }

type modifyAllChecker struct{ content string }

func (m *modifyAllChecker) CheckRequest(_ context.Context, _ string, _ json.RawMessage, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (m *modifyAllChecker) CheckResponse(_ context.Context, _ string, _ []byte, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusModified, Content: m.content}, nil
}

func (m *modifyAllChecker) Close() error { return nil }

// guardrailsModeOverride is the ProcessingMode the adapter sends whenever
// StreamBody is true, including when guardrails are active. Always STREAMED:
// buffering the response with Envoy's BUFFERED mode would stall an in-band
// elicitation/create round-trip, so guardrails withholds only the terminal
// tools/call result at the application level (see guardrailsResponseBuffer).
var guardrailsModeOverride = &extprochttp.ProcessingMode{
	RequestHeaderMode:   extprochttp.ProcessingMode_SEND,
	ResponseHeaderMode:  extprochttp.ProcessingMode_SEND,
	RequestBodyMode:     extprochttp.ProcessingMode_STREAMED,
	ResponseBodyMode:    extprochttp.ProcessingMode_STREAMED,
	RequestTrailerMode:  extprochttp.ProcessingMode_SKIP,
	ResponseTrailerMode: extprochttp.ProcessingMode_SKIP,
}

// makeTestBearer builds a minimal unsigned JWT with the given sub claim, sufficient
// for ExtractSubClaim (which does not validate signatures).
func makeTestBearer(sub string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `"}`))
	return "Bearer " + hdr + "." + payload + ".sig"
}

// TestProcess_ToolCallAuditLog verifies that an Info-level "tool call" audit log entry
// is emitted when a tools/call request reaches the response headers phase, and that
// it carries user, tool, server, status, request_id, and session fields.
func TestProcess_ToolCallAuditLog(t *testing.T) {
	var mu sync.Mutex
	var logs []auditLogRecord

	captureHandler := &captureLogHandler{fn: func(r slog.Record) {
		attrs := make(map[string]string)
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		mu.Lock()
		logs = append(logs, auditLogRecord{msg: r.Message, attrs: attrs})
		mu.Unlock()
	}}

	cache, err := session.NewCache()
	require.NoError(t, err)

	srv := &ExtProcServer{
		Logger:          slog.New(captureHandler),
		SessionCache:    cache,
		Router:          &stubRouter{},
		ResponseHandler: &stubResponseHandler{},
	}
	srv.RoutingConfig.Store(&config.MCPServersConfig{})

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"myserver__echo","arguments":{}}}`)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{
							Headers: []*corev3.HeaderValue{
								{Key: "content-type", RawValue: []byte("application/json")},
								{Key: "x-request-id", RawValue: []byte("req-abc")},
								{Key: "authorization", RawValue: []byte(makeTestBearer("alice@example.com"))},
								{Key: "mcp-session-id", RawValue: []byte("gw-sess-1")},
							},
						},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestHeaders{
						RequestHeaders: &extProcV3.HeadersResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{
									SetHeaders: []*corev3.HeaderValueOption{
										{Header: &corev3.HeaderValue{Key: ":authority"}},
										{Header: &corev3.HeaderValue{Key: "x-mcp-verified-sub", RawValue: []byte("alice@example.com")}},
									},
									RemoveHeaders: []string{"x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"},
								},
							},
						},
					},
				},
			},
		},
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        toolCallBody,
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{},
							},
						},
					},
				},
			},
		},
		// response headers — use RawValue so getSingleValueHeader picks it up
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseHeaders{
					ResponseHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{
							Headers: []*corev3.HeaderValue{
								{Key: ":status", RawValue: []byte("200")},
							},
						},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_ResponseHeaders{
						ResponseHeaders: &extProcV3.HeadersResponse{},
					},
				},
			},
		},
	})

	err = srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()

	mu.Lock()
	defer mu.Unlock()
	var found *auditLogRecord
	for i := range logs {
		if logs[i].msg == "tool call" {
			found = &logs[i]
			break
		}
	}
	require.NotNil(t, found, "expected 'tool call' audit log entry")
	require.Equal(t, "true", found.attrs["audit"])
	require.Equal(t, "alice@example.com", found.attrs["user"])
	require.Equal(t, "200", found.attrs["status"])
	require.Equal(t, "req-abc", found.attrs["request_id"])
	require.NotEmpty(t, found.attrs["tool"])
	require.Empty(t, found.attrs["server"]) // stub router does not populate ServerName
	// session must be the log-safe form (jti: or sha256: prefix), never a raw JWT
	session := found.attrs["session"]
	require.True(t,
		strings.HasPrefix(session, "jti:") || strings.HasPrefix(session, "sha256:"),
		"session field must be log-safe, got: %s", session)
}

// TestProcess_ToolCallAuditLog_RouterError verifies that an audit log entry is
// emitted even when the router returns an error decision (e.g. session init
// failure), where the response headers phase is never reached.
func TestProcess_ToolCallAuditLog_RouterError(t *testing.T) {
	var mu sync.Mutex
	var logs []auditLogRecord

	captureHandler := &captureLogHandler{fn: func(r slog.Record) {
		attrs := make(map[string]string)
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		mu.Lock()
		logs = append(logs, auditLogRecord{msg: r.Message, attrs: attrs})
		mu.Unlock()
	}}

	cache, err := session.NewCache()
	require.NoError(t, err)

	srv := &ExtProcServer{
		Logger:          slog.New(captureHandler),
		SessionCache:    cache,
		Router:          &stubErrorRouter{statusCode: 500},
		ResponseHandler: &stubResponseHandler{},
	}
	srv.RoutingConfig.Store(&config.MCPServersConfig{})

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"myserver__echo","arguments":{}}}`)

	mock := makeMockProcessServer(t, []mockProcessServerMessageAndErr{
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestHeaders{
					RequestHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{
							Headers: []*corev3.HeaderValue{
								{Key: "content-type", RawValue: []byte("application/json")},
								{Key: "x-request-id", RawValue: []byte("req-err-001")},
								{Key: "authorization", RawValue: []byte(makeTestBearer("alice@example.com"))},
							},
						},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestHeaders{
						RequestHeaders: &extProcV3.HeadersResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{
									SetHeaders: []*corev3.HeaderValueOption{
										{Header: &corev3.HeaderValue{Key: ":authority"}},
										{Header: &corev3.HeaderValue{Key: "x-mcp-verified-sub", RawValue: []byte("alice@example.com")}},
									},
									RemoveHeaders: []string{"x-mcp-authorized", "x-mcp-virtualserver", "x-mcp-verified-sub"},
								},
							},
						},
					},
				},
			},
		},
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        toolCallBody,
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_ImmediateResponse{
						ImmediateResponse: &extProcV3.ImmediateResponse{
							Body:   []byte("dummy"),
							Status: &typev3.HttpStatus{Code: typev3.StatusCode_InternalServerError},
							Headers: &extProcV3.HeaderMutation{
								SetHeaders: []*corev3.HeaderValueOption{
									{Header: &corev3.HeaderValue{Key: "content-type", RawValue: []byte("text/plain")}},
								},
							},
						},
					},
				},
			},
		},
	})

	// After the immediate response, Process loops back to Recv. Signal stream end.
	mock.serverStream = append(mock.serverStream, mockProcessServerMessageAndErr{
		msgErr: fmt.Errorf("EOF"),
	})

	err = srv.Process(mock)
	require.Error(t, err)
	require.Contains(t, err.Error(), "EOF")

	mu.Lock()
	defer mu.Unlock()
	var found *auditLogRecord
	for i := range logs {
		if logs[i].msg == "tool call" {
			found = &logs[i]
			break
		}
	}
	require.NotNil(t, found, "expected 'tool call' audit log entry for error path")
	require.Equal(t, "true", found.attrs["audit"])
	require.Equal(t, "alice@example.com", found.attrs["user"])
	require.Equal(t, "500", found.attrs["status"])
	require.Equal(t, "req-err-001", found.attrs["request_id"])
	require.NotEmpty(t, found.attrs["tool"])
	require.Empty(t, found.attrs["server"]) // stub router does not populate ServerName
	// session is empty on the error path when no gateway session was established
	require.Empty(t, found.attrs["session"])
}

// guardrailsResponseSteps returns the shared RequestBody → ResponseHeaders →
// ResponseBody mock steps for the guardrails allow/block tests. An empty
// contentType omits the header entirely.
func guardrailsResponseSteps(toolCallBody, toolResultBody, wantBody []byte, contentType string) []mockProcessServerMessageAndErr {
	responseHeaders := []*corev3.HeaderValue{{Key: ":status", RawValue: []byte("200")}}
	if contentType != "" {
		responseHeaders = append(responseHeaders, &corev3.HeaderValue{Key: "content-type", RawValue: []byte(contentType)})
	}
	return []mockProcessServerMessageAndErr{
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{
						Body:        toolCallBody,
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								HeaderMutation: &extProcV3.HeaderMutation{},
							},
						},
					},
				},
			},
		},
		// response headers: assert the ModeOverride is STREAMED (not just type-checked).
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseHeaders{
					ResponseHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{
							Headers: responseHeaders,
						},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response:     &extProcV3.ProcessingResponse_ResponseHeaders{ResponseHeaders: &extProcV3.HeadersResponse{}},
					ModeOverride: guardrailsModeOverride,
				},
			},
		},
		// mock delivers the whole result in one ResponseBody message
		// (endOfStream=true); guardrailsResponseBuffer withholds it internally
		// until it can be checked, same as it would across multiple STREAMED chunks.
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcV3.HttpBody{
						Body:        toolResultBody,
						EndOfStream: true,
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_ResponseBody{
						ResponseBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								BodyMutation: &extProcV3.BodyMutation{
									Mutation: &extProcV3.BodyMutation_Body{
										Body: wantBody,
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// verifies that when guardrails allow a response (nil replacement), the body
// passes through unchanged and rewriter/resourceRewriter are not nilled out.
func TestProcess_GuardrailsAllowed_BodyPassthrough(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	// config with an ALLOWED guardrails checker
	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &allowAllChecker{})

	srv := &ExtProcServer{
		Logger:          logger,
		SessionCache:    cache,
		Router:          &stubRouterGuardrails{configIDs: []string{"cfg-1"}, serverPrefix: "s1_"},
		ResponseHandler: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	// a plain JSON-RPC tool result with text content — no resource URIs so resourceRewriter is a no-op
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"hello world"}]}}`)

	steps := append([]mockProcessServerMessageAndErr{requestHeadersStep()},
		guardrailsResponseSteps(toolCallBody, toolResultBody, toolResultBody, "application/json")...)
	mock := makeMockProcessServer(t, steps)

	err = srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

// verifies that when guardrails block a response, the replacement isError
// body matches the response's media type: an SSE "data: ...\n\n" body for
// text/event-stream, a plain JSON-RPC body for application/json - a
// mismatched builder would leave the client unable to parse the framing.
func TestProcess_GuardrailsBlocked_ReplacementBody(t *testing.T) {
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}]}}`)

	tests := []struct {
		name        string
		contentType string
		blockedBody []byte
	}{
		{"SSE", "", []byte(routing.BuildSSEToolError(1, "blocked by guardrails"))},
		{"JSON", "application/json", []byte(routing.BuildJSONToolError(1, "blocked by guardrails"))},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := session.NewCache()
			require.NoError(t, err)
			logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

			cfg := &config.MCPServersConfig{}
			cfg.ApplyReload([]*config.MCPServer{{
				Name:                "s1",
				GuardrailsConfigIDs: []string{"cfg-1"},
			}}, nil, "", 0, nil, &blockAllChecker{})

			srv := &ExtProcServer{
				Logger:          logger,
				SessionCache:    cache,
				Router:          &stubRouterGuardrails{configIDs: []string{"cfg-1"}, serverPrefix: "s1_"},
				ResponseHandler: &bufferedResponseHandler{},
			}
			srv.RoutingConfig.Store(cfg)

			// blockAllChecker blocks every response; adapter must send this replacement.
			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep()},
				guardrailsResponseSteps(toolCallBody, toolResultBody, tc.blockedBody, tc.contentType)...)
			mock := makeMockProcessServer(t, steps)

			err = srv.Process(mock)
			require.NoError(t, err)
			mock.verifyAllResponsesConsumed()
		})
	}
}

// verifies malformed framing on a declared SSE response reaches the client as
// a complete SSE event with the client's request id, and that an unparseable
// body fails closed (issue #1542).
func TestProcess_GuardrailsMalformedSSE(t *testing.T) {
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	framed := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}}\n\n")

	bareJSON := []byte(`{"jsonrpc":"2.0","id":99,"result":{"content":[{"type":"text","text":"hi"}]}}`)

	tests := []struct {
		name         string
		contentType  string
		responseBody []byte
		wantBody     []byte
	}{
		{
			name:         "bare JSON with upstream id",
			contentType:  "text/event-stream",
			responseBody: bareJSON,
			wantBody:     framed,
		},
		{
			// a missing content-type is treated as SSE, matching the SSE
			// error replacements the router already sends in that case
			name:         "bare JSON with missing content-type",
			responseBody: bareJSON,
			wantBody:     framed,
		},
		{
			name:         "event missing blank-line delimiter",
			contentType:  "text/event-stream",
			responseBody: []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}}\n"),
			wantBody:     framed,
		},
		{
			name:         "event truncated mid-JSON",
			contentType:  "text/event-stream",
			responseBody: []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"res"),
			wantBody:     routing.GuardrailsExtractionFailed(1, routing.BuildSSEToolError),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := session.NewCache()
			require.NoError(t, err)

			cfg := &config.MCPServersConfig{}
			cfg.ApplyReload([]*config.MCPServer{{
				Name:                "s1",
				GuardrailsConfigIDs: []string{"cfg-1"},
			}}, nil, "", 0, nil, &allowAllChecker{})

			srv := &ExtProcServer{
				Logger:          slog.New(slog.NewTextHandler(os.Stdout, nil)),
				SessionCache:    cache,
				Router:          &stubRouterGuardrails{configIDs: []string{"cfg-1"}, serverPrefix: "s1_"},
				ResponseHandler: &bufferedResponseHandler{},
			}
			srv.RoutingConfig.Store(cfg)

			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep()},
				guardrailsResponseSteps(toolCallBody, tc.responseBody, tc.wantBody, tc.contentType)...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

// TestExtProcServer_OnConfigChange_DataRace exercises a config-reload landing
// concurrently with a request-handler read of RoutingConfig. The race detector
// is the assertion; run with go test -race ./internal/mcp-router/...
// verifies the fix for the elicitation stall: guardrails buffering must
// forward an in-band elicitation/create event as soon as it arrives, not
// withhold it until the response ends. Buffering the whole response (as
// Envoy's BUFFERED processing mode would) deadlocks the upstream, which
// waits for the client's elicitation reply before producing the tool result.
func TestProcess_GuardrailsBuffering_ForwardsElicitationBeforeResult(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &blockAllChecker{})

	srv := &ExtProcServer{
		Logger:          logger,
		SessionCache:    cache,
		Router:          &stubRouterGuardrails{configIDs: []string{"cfg-1"}, serverPrefix: "s1_"},
		ResponseHandler: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)

	// first chunk: a control event (elicitation/create) unrelated to the
	// tool call's own id=1 - must be forwarded immediately, not withheld.
	elicitationEvent := []byte(`event: message
data: {"jsonrpc":"2.0","id":99,"method":"elicitation/create","params":{}}

`)
	// second chunk: the terminal tools/call result matching id=1 - blockAllChecker
	// blocks it, so the adapter replaces it, but only once it arrives.
	toolResultEvent := []byte(`event: message
data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret"}]}}

`)
	blockedBody := []byte(routing.BuildSSEToolError(1, "blocked by guardrails"))

	steps := []mockProcessServerMessageAndErr{
		requestHeadersStep(),
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_RequestBody{
					RequestBody: &extProcV3.HttpBody{Body: toolCallBody, EndOfStream: true},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_RequestBody{
						RequestBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{HeaderMutation: &extProcV3.HeaderMutation{}},
						},
					},
				},
			},
		},
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseHeaders{
					ResponseHeaders: &extProcV3.HttpHeaders{
						Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":status", Value: "200"}}},
					},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response:     &extProcV3.ProcessingResponse_ResponseHeaders{ResponseHeaders: &extProcV3.HeadersResponse{}},
					ModeOverride: guardrailsModeOverride,
				},
			},
		},
		// the elicitation event must be forwarded as soon as this chunk arrives,
		// well before the tool result (and endOfStream) shows up.
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcV3.HttpBody{Body: elicitationEvent, EndOfStream: false},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_ResponseBody{
						ResponseBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								BodyMutation: &extProcV3.BodyMutation{
									Mutation: &extProcV3.BodyMutation_Body{Body: elicitationEvent},
								},
							},
						},
					},
				},
			},
		},
		{
			msg: &extProcV3.ProcessingRequest{
				Request: &extProcV3.ProcessingRequest_ResponseBody{
					ResponseBody: &extProcV3.HttpBody{Body: toolResultEvent, EndOfStream: true},
				},
			},
			resp: []*extProcV3.ProcessingResponse{
				{
					Response: &extProcV3.ProcessingResponse_ResponseBody{
						ResponseBody: &extProcV3.BodyResponse{
							Response: &extProcV3.CommonResponse{
								BodyMutation: &extProcV3.BodyMutation{
									Mutation: &extProcV3.BodyMutation_Body{Body: blockedBody},
								},
							},
						},
					},
				},
			},
		},
	}

	mock := makeMockProcessServer(t, steps)
	err = srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

// TestProcess202607_GuardrailsAllowed_BodyPassthrough mirrors
// TestProcess_GuardrailsAllowed_BodyPassthrough for the 2026-07-28 protocol.
func TestProcess202607_GuardrailsAllowed_BodyPassthrough(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &allowAllChecker{})

	srv := &ExtProcServer{
		Logger:              logger,
		SessionCache:        cache,
		Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
		ResponseHandler2026: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	// a plain JSON-RPC tool result with text content
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"hello world"}]}}`)

	steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
		guardrailsResponseSteps(toolCallBody, toolResultBody, toolResultBody, "application/json")...)
	mock := makeMockProcessServer(t, steps)

	err = srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

// TestProcess202607_GuardrailsBlocked_ReplacementBody mirrors
// TestProcess_GuardrailsBlocked_ReplacementBody for the 2026-07-28 protocol:
// a JSON response gets a plain JSON replacement, not an SSE event.
func TestProcess202607_GuardrailsBlocked_ReplacementBody(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &blockAllChecker{})

	srv := &ExtProcServer{
		Logger:              logger,
		SessionCache:        cache,
		Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
		ResponseHandler2026: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}]}}`)
	// blockAllChecker blocks every response; adapter must send this replacement,
	// framed as plain JSON (not an SSE event) with resultType for 2026-07-28.
	blockedBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true,"resultType":"complete"}}`)

	steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
		guardrailsResponseSteps(toolCallBody, toolResultBody, blockedBody, "application/json")...)
	mock := makeMockProcessServer(t, steps)

	err = srv.Process(mock)
	require.NoError(t, err)
	mock.verifyAllResponsesConsumed()
}

func TestProcess202607_GuardrailsBlocked_MissingContentTypeUsesJSON(t *testing.T) {
	// missing/non-standard Content-Type must still produce a JSON replacement.
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &blockAllChecker{})

	srv := &ExtProcServer{
		Logger:              logger,
		SessionCache:        cache,
		Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
		ResponseHandler2026: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}]}}`)
	blockedBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true,"resultType":"complete"}}`)

	for _, tc := range []struct {
		name        string
		contentType string
	}{
		{name: "missing", contentType: ""},
		{name: "problem_json", contentType: "application/problem+json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
				guardrailsResponseSteps(toolCallBody, toolResultBody, blockedBody, tc.contentType)...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

func TestProcess202607_GuardrailsModified_ReplacementBody(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &modifyAllChecker{content: "redacted"})

	srv := &ExtProcServer{
		Logger:              logger,
		SessionCache:        cache,
		Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
		ResponseHandler2026: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)

	for _, tc := range []struct {
		name       string
		toolResult string
		want       string
	}{
		{
			name:       "success",
			toolResult: `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}]}}`,
			want:       `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"redacted"}],"resultType":"complete"}}`,
		},
		{
			// redacting a failed call must not make it look successful
			name:       "isError",
			toolResult: `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}],"isError":true}}`,
			want:       `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"redacted"}],"isError":true,"resultType":"complete"}}`,
		},
		{
			// the replacement drops inputRequests/requestState, so it can't
			// claim to be input_required, and complete would be a lie
			name:       "input_required",
			toolResult: `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}],"inputRequests":{"a":{"method":"elicitation/create"}},"requestState":"s1","resultType":"input_required"}}`,
			want:       `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"redacted"}],"isError":true,"resultType":"complete"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
				guardrailsResponseSteps(toolCallBody, []byte(tc.toolResult), []byte(tc.want), "application/json")...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

// 2025-11-25 has no MRTR, so a stray resultType from a 2025 upstream must not
// turn a redacted success into a failure.
func TestProcess_GuardrailsModified_IgnoresResultTypeOn2025(t *testing.T) {
	cache, err := session.NewCache()
	require.NoError(t, err)

	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload([]*config.MCPServer{{
		Name:                "s1",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}, nil, "", 0, nil, &modifyAllChecker{content: "redacted"})

	srv := &ExtProcServer{
		Logger:          slog.New(slog.NewTextHandler(os.Stdout, nil)),
		SessionCache:    cache,
		Router:          &stubRouterGuardrails{configIDs: []string{"cfg-1"}, serverPrefix: "s1_"},
		ResponseHandler: &bufferedResponseHandler{},
	}
	srv.RoutingConfig.Store(cfg)

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResult := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}],"resultType":"input_required"}}`)
	want := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"redacted"}]}}`)

	steps := append([]mockProcessServerMessageAndErr{requestHeadersStep()},
		guardrailsResponseSteps(toolCallBody, toolResult, want, "application/json")...)
	mock := makeMockProcessServer(t, steps)

	require.NoError(t, srv.Process(mock))
	mock.verifyAllResponsesConsumed()
}

// the size-limit and unparseable-body replacements go through the same
// builder switch as blocked/modified ones, so check them for 2026 as well.
func TestProcess202607_GuardrailsFailClosedReplacementBody(t *testing.T) {
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)

	for _, tc := range []struct {
		name         string
		maxBodyBytes int64
		toolResult   string
		want         string
	}{
		{
			// the limit covers the request body too, so it has to let the
			// tools/call through and only trip on the bigger response
			name:         "oversized",
			maxBodyBytes: int64(len(toolCallBody)),
			toolResult:   `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + strings.Repeat("x", len(toolCallBody)) + `"}]}}`,
			want:         `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"response body exceeds configured size limit"}],"isError":true,"resultType":"complete"}}`,
		},
		{
			name:       "extraction failed",
			toolResult: `{"jsonrpc":"2.0","id":1,"result":"not an object"}`,
			want:       `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"guardrails check failed"}],"isError":true,"resultType":"complete"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := session.NewCache()
			require.NoError(t, err)

			cfg := &config.MCPServersConfig{}
			cfg.ApplyReload([]*config.MCPServer{{
				Name:                "s1",
				GuardrailsConfigIDs: []string{"cfg-1"},
			}}, nil, "", tc.maxBodyBytes, nil, &allowAllChecker{})

			srv := &ExtProcServer{
				Logger:              slog.New(slog.NewTextHandler(os.Stdout, nil)),
				SessionCache:        cache,
				Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
				ResponseHandler2026: &bufferedResponseHandler{},
			}
			srv.RoutingConfig.Store(cfg)

			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
				guardrailsResponseSteps(toolCallBody, []byte(tc.toolResult), []byte(tc.want), "application/json")...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

// 2026-07-28 upstreams may answer with text/event-stream; the replacement must
// keep that framing or the client never sees a result (issue #1680). bodies are
// literal so a builder mix-up fails here.
func TestProcess202607_GuardrailsSSE_ReplacementBody(t *testing.T) {
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	sseEvent := func(result string) string {
		return "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":" + result + "}\n\n"
	}
	secret := sseEvent(`{"content":[{"type":"text","text":"secret data"}],"resultType":"complete"}`)

	for _, tc := range []struct {
		name         string
		contentType  string
		checker      api.Checker
		maxBodyBytes int64
		toolResult   string
		want         string
	}{
		{
			name:        "allowed",
			contentType: "text/event-stream",
			checker:     &allowAllChecker{},
			toolResult:  secret,
			want:        secret,
		},
		{
			name:        "blocked",
			contentType: "text/event-stream",
			checker:     &blockAllChecker{},
			toolResult:  secret,
			want:        "\n" + sseEvent(`{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true,"resultType":"complete"}`),
		},
		{
			name:        "blocked with charset",
			contentType: "Text/Event-Stream; charset=utf-8",
			checker:     &blockAllChecker{},
			toolResult:  secret,
			want:        "\n" + sseEvent(`{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true,"resultType":"complete"}`),
		},
		{
			// declared SSE but sent a bare JSON body: framed to match the header
			name:        "allowed bare JSON body",
			contentType: "text/event-stream",
			checker:     &allowAllChecker{},
			toolResult:  `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}],"resultType":"complete"}}`,
			want:        secret,
		},
		{
			name:        "blocked bare JSON body",
			contentType: "text/event-stream",
			checker:     &blockAllChecker{},
			toolResult:  `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}],"resultType":"complete"}}`,
			want:        "\n" + sseEvent(`{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true,"resultType":"complete"}`),
		},
		{
			name:        "modified",
			contentType: "text/event-stream",
			checker:     &modifyAllChecker{content: "redacted"},
			toolResult:  secret,
			want:        "\n" + sseEvent(`{"content":[{"type":"text","text":"redacted"}],"resultType":"complete"}`),
		},
		{
			name:        "modified input_required",
			contentType: "text/event-stream",
			checker:     &modifyAllChecker{content: "redacted"},
			toolResult:  sseEvent(`{"content":[{"type":"text","text":"secret data"}],"inputRequests":{"a":{"method":"elicitation/create"}},"requestState":"s1","resultType":"input_required"}`),
			want:        "\n" + sseEvent(`{"content":[{"type":"text","text":"redacted"}],"isError":true,"resultType":"complete"}`),
		},
		{
			name:         "oversized",
			contentType:  "text/event-stream",
			checker:      &allowAllChecker{},
			maxBodyBytes: int64(len(toolCallBody)),
			toolResult:   sseEvent(`{"content":[{"type":"text","text":"` + strings.Repeat("x", len(toolCallBody)) + `"}],"resultType":"complete"}`),
			want:         "\n" + sseEvent(`{"content":[{"type":"text","text":"response body exceeds configured size limit"}],"isError":true,"resultType":"complete"}`),
		},
		{
			// complete event, but not JSON-RPC: checked and failed closed, not forwarded
			name:        "undecodable event",
			contentType: "text/event-stream",
			checker:     &allowAllChecker{},
			toolResult:  "event: message\ndata: secret data\n\n",
			want:        string(routing.GuardrailsExtractionFailed(1, routing.BuildSSE202607ToolError)),
		},
		{
			name:        "extraction failed",
			contentType: "text/event-stream",
			checker:     &allowAllChecker{},
			toolResult:  "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"res",
			want:        string(routing.GuardrailsExtractionFailed(1, routing.BuildSSE202607ToolError)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := session.NewCache()
			require.NoError(t, err)

			cfg := &config.MCPServersConfig{}
			cfg.ApplyReload([]*config.MCPServer{{
				Name:                "s1",
				GuardrailsConfigIDs: []string{"cfg-1"},
			}}, nil, "", tc.maxBodyBytes, nil, tc.checker)

			srv := &ExtProcServer{
				Logger:              slog.New(slog.NewTextHandler(os.Stdout, nil)),
				SessionCache:        cache,
				Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
				ResponseHandler2026: &bufferedResponseHandler{},
			}
			srv.RoutingConfig.Store(cfg)

			steps := append([]mockProcessServerMessageAndErr{requestHeadersStep202607()},
				guardrailsResponseSteps(toolCallBody, []byte(tc.toolResult), []byte(tc.want), tc.contentType)...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

// blockContainingChecker blocks response text containing word.
type blockContainingChecker struct{ word string }

func (b *blockContainingChecker) CheckRequest(_ context.Context, _ string, _ json.RawMessage, _ []string) (*api.Decision, error) {
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (b *blockContainingChecker) CheckResponse(_ context.Context, _ string, content []byte, _ []string) (*api.Decision, error) {
	if bytes.Contains(content, []byte(b.word)) {
		return &api.Decision{Status: api.StatusBlocked}, nil
	}
	return &api.Decision{Status: api.StatusAllowed}, nil
}

func (b *blockContainingChecker) Close() error { return nil }

// an SSE tools/call response is held until the result arrives so every event
// is checked first, except that server-to-client requests are released once
// checked, since the upstream is waiting on the client's answer.
func TestProcess_GuardrailsSSE_HoldsEarlierEvents(t *testing.T) {
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	event := func(msg string) string {
		return "event: message\ndata: " + msg + "\n\n"
	}
	notification := func(method, params string) string {
		return event(`{"jsonrpc":"2.0","method":"` + method + `","params":` + params + `}`)
	}
	request := func(method, params string) string {
		return event(`{"jsonrpc":"2.0","id":99,"method":"` + method + `","params":` + params + `}`)
	}
	progress := notification("notifications/progress", `{"progressToken":"p1","progress":1,"message":"working"}`)
	elicit := request("elicitation/create", `{"message":"pick one","requestedSchema":{"type":"object","properties":{"choice":{"type":"string"}}}}`)
	result := event(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"done"}],"resultType":"complete"}}`)
	allowAll := &allowAllChecker{}
	blockSecret := &blockContainingChecker{word: "secret"}

	type chunk struct{ in, want string }
	for _, tc := range []struct {
		name    string
		checker api.Checker
		chunks  []chunk // the last one ends the stream
	}{
		{
			name:    "notifications held until the result",
			checker: allowAll,
			chunks:  []chunk{{progress, ""}, {result, progress + result}},
		},
		{
			name:    "blocked result still releases checked notifications",
			checker: &blockContainingChecker{word: "done"},
			chunks:  []chunk{{progress, ""}, {result, progress + "BLOCKED"}},
		},
		{
			name:    "blocked progress message blocks the call",
			checker: blockSecret,
			chunks: []chunk{
				{notification("notifications/progress", `{"progressToken":"p1","progress":1,"message":"secret"}`), ""},
				{result, "BLOCKED"},
			},
		},
		{
			name:    "blocked log data blocks the call",
			checker: blockSecret,
			chunks: []chunk{
				{notification("notifications/message", `{"level":"info","data":{"leak":["secret"]}}`), ""},
				{result, "BLOCKED"},
			},
		},
		{
			name:    "unknown notification has every string checked",
			checker: blockSecret,
			chunks: []chunk{
				{notification("notifications/custom", `{"a":{"b":["secret"]}}`), ""},
				{result, "BLOCKED"},
			},
		},
		{
			name:    "redacted notification is blocked",
			checker: &modifyAllChecker{content: "redacted"},
			chunks:  []chunk{{progress, ""}, {result, "BLOCKED"}},
		},
		{
			name:    "elicitation released with held events once checked",
			checker: allowAll,
			chunks:  []chunk{{progress, ""}, {elicit, progress + elicit}, {result, result}},
		},
		{
			name:    "blocked elicitation message ends the call",
			checker: blockSecret,
			chunks: []chunk{
				{request("elicitation/create", `{"message":"secret","requestedSchema":{"type":"object"}}`), "BLOCKED"},
				{result, ""},
			},
		},
		{
			name:    "blocked elicitation schema ends the call",
			checker: blockSecret,
			chunks: []chunk{
				{request("elicitation/create", `{"message":"pick","requestedSchema":{"properties":{"x":{"description":"secret"}}}}`), "BLOCKED"},
				{result, ""},
			},
		},
		{
			name:    "earlier notification blocks the elicitation",
			checker: blockSecret,
			chunks: []chunk{
				{notification("notifications/progress", `{"progressToken":"p1","progress":1,"message":"secret"}`), ""},
				{elicit, "BLOCKED"},
				{result, ""},
			},
		},
		{
			name:    "sampling request released once checked",
			checker: blockSecret,
			chunks: []chunk{
				{request("sampling/createMessage", `{"messages":[{"role":"user","content":{"type":"text","text":"hi"}}],"maxTokens":10}`),
					request("sampling/createMessage", `{"messages":[{"role":"user","content":{"type":"text","text":"hi"}}],"maxTokens":10}`)},
				{result, result},
			},
		},
		{
			name:    "blocked sampling message ends the call",
			checker: blockSecret,
			chunks: []chunk{
				{request("sampling/createMessage", `{"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"secret"}]}]}],"maxTokens":10}`), "BLOCKED"},
				{result, ""},
			},
		},
		{
			name:    "blocked sampling system prompt ends the call",
			checker: blockSecret,
			chunks: []chunk{
				{request("sampling/createMessage", `{"messages":[],"systemPrompt":"secret","maxTokens":10}`), "BLOCKED"},
				{result, ""},
			},
		},
		{
			name:    "unknown request released once checked",
			checker: blockSecret,
			chunks:  []chunk{{request("roots/list", `{}`), request("roots/list", `{}`)}, {result, result}},
		},
		{
			name:    "blocked unknown request ends the call",
			checker: blockSecret,
			chunks:  []chunk{{request("custom/ask", `{"q":"secret"}`), "BLOCKED"}, {result, ""}},
		},
		{
			name:    "keep-alive forwarded straight away",
			checker: allowAll,
			chunks:  []chunk{{progress + ": ping\n\n", ": ping\n\n"}, {result, progress + result}},
		},
		{
			name:    "event clients read differently fails closed",
			checker: allowAll,
			chunks:  []chunk{{progress, ""}, {": ka\r" + strings.TrimPrefix(result, "event: message\n"), "FAILED"}},
		},
		{
			name:    "indented data line hiding a duplicate key fails closed",
			checker: blockSecret,
			chunks: []chunk{
				{"data: {\"jsonrpc\":\"2.0\",\"id\":99,\"method\":\"elicitation/create\",\"params\":{\"message\":\"secret\"}\n" +
					" data: ,\"params\":{\"message\":\"safe\"}\ndata: }\n\n", "FAILED"},
				{result, ""},
			},
		},
		{
			name:    "notification params riding on a result fails closed",
			checker: blockSecret,
			chunks: []chunk{
				{"event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"data\":\"secret\"},\"result\":{\"content\":[]}}\n\n", "FAILED"},
			},
		},
		{
			name:    "case-variant params hiding notification text fails closed",
			checker: blockSecret,
			chunks: []chunk{
				{"event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"data\":\"secret\"},\"PARAMS\":{}}\n\n", ""},
				{result, "FAILED"},
			},
		},
		{
			name:    "form feed before a result fails closed",
			checker: allowAll,
			chunks:  []chunk{{strings.Replace(result, "\ndata:", "\n\fdata:", 1), "FAILED"}},
		},
	} {
		for _, proto := range []struct {
			name    string
			headers mockProcessServerMessageAndErr
			blocked string
			failed  string
		}{
			{"2025", requestHeadersStep(), routing.BuildSSEToolError(1, "blocked by guardrails"), string(routing.GuardrailsExtractionFailed(1, routing.BuildSSEToolError))},
			{"2026", requestHeadersStep202607(), routing.BuildSSE202607ToolError(1, "blocked by guardrails"), string(routing.GuardrailsExtractionFailed(1, routing.BuildSSE202607ToolError))},
		} {
			t.Run(proto.name+"/"+tc.name, func(t *testing.T) {
				cache, err := session.NewCache()
				require.NoError(t, err)

				cfg := &config.MCPServersConfig{}
				cfg.ApplyReload([]*config.MCPServer{{
					Name:                "s1",
					GuardrailsConfigIDs: []string{"cfg-1"},
				}}, nil, "", 0, nil, tc.checker)

				router := &stubRouterGuardrails{configIDs: []string{"cfg-1"}}
				srv := &ExtProcServer{
					Logger:              slog.New(slog.NewTextHandler(os.Stdout, nil)),
					SessionCache:        cache,
					Router:              router,
					Router202607:        router,
					ResponseHandler:     &bufferedResponseHandler{},
					ResponseHandler2026: &bufferedResponseHandler{},
				}
				srv.RoutingConfig.Store(cfg)

				steps := append([]mockProcessServerMessageAndErr{proto.headers},
					guardrailsResponseSteps(toolCallBody, nil, nil, "text/event-stream")[:2]...)
				for i, c := range tc.chunks {
					want := []byte(strings.NewReplacer("BLOCKED", proto.blocked, "FAILED", proto.failed).Replace(c.want))
					if len(want) == 0 {
						want = nil
					}
					steps = append(steps, mockProcessServerMessageAndErr{
						msg: &extProcV3.ProcessingRequest{
							Request: &extProcV3.ProcessingRequest_ResponseBody{
								ResponseBody: &extProcV3.HttpBody{Body: []byte(c.in), EndOfStream: i == len(tc.chunks)-1},
							},
						},
						resp: []*extProcV3.ProcessingResponse{{
							Response: &extProcV3.ProcessingResponse_ResponseBody{
								ResponseBody: &extProcV3.BodyResponse{
									Response: &extProcV3.CommonResponse{
										BodyMutation: &extProcV3.BodyMutation{
											Mutation: &extProcV3.BodyMutation_Body{Body: want},
										},
									},
								},
							},
						}},
					})
				}
				mock := makeMockProcessServer(t, steps)

				require.NoError(t, srv.Process(mock))
				mock.verifyAllResponsesConsumed()
			})
		}
	}
}

func TestProcess_StatefulPathOverrides2026Header_Uses2025Replacement(t *testing.T) {
	// /mcp/stateful + a 2026 protocol header must stay on the 2025 path:
	// 2025 builders (no resultType) and the 2025 response handler (session
	// rewrite). bodies are literal so a reordered builder switch fails here.
	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret data"}]}}`)

	for _, tc := range []struct {
		name        string
		contentType string
		want        string
	}{
		{
			name: "SSE",
			want: "\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"blocked by guardrails\"}],\"isError\":true}}\n\n",
		},
		{
			name:        "JSON",
			contentType: "application/json",
			want:        `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"blocked by guardrails"}],"isError":true}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := session.NewCache()
			require.NoError(t, err)

			cfg := &config.MCPServersConfig{}
			cfg.ApplyReload([]*config.MCPServer{{
				Name:                "s1",
				GuardrailsConfigIDs: []string{"cfg-1"},
			}}, nil, "", 0, nil, &blockAllChecker{})

			srv := &ExtProcServer{
				Logger:              slog.New(slog.NewTextHandler(os.Stdout, nil)),
				SessionCache:        cache,
				Router:              &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
				ResponseHandler:     &bufferedResponseHandler{},
				Router202607:        &stubRouterGuardrails{configIDs: []string{"cfg-1"}},
				ResponseHandler2026: &stubResponseHandler{},
			}
			srv.RoutingConfig.Store(cfg)

			headers := requestHeadersStep()
			headers.msg.GetRequestHeaders().Headers.Headers = append(
				headers.msg.GetRequestHeaders().Headers.Headers,
				&corev3.HeaderValue{Key: ":path", RawValue: []byte("/mcp" + protocol.PathSuffixStateful)},
				&corev3.HeaderValue{Key: "mcp-protocol-version", RawValue: []byte(protocol.Version2026)},
			)

			steps := append([]mockProcessServerMessageAndErr{headers},
				guardrailsResponseSteps(toolCallBody, toolResultBody, []byte(tc.want), tc.contentType)...)
			mock := makeMockProcessServer(t, steps)

			require.NoError(t, srv.Process(mock))
			mock.verifyAllResponsesConsumed()
		})
	}
}

func TestProcess202607_RealRouterStampsPrefixAndRewritesResource(t *testing.T) {
	// production Router202607 + ResponseHandler202607, not the test stubs.
	cache, err := session.NewCache()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	servers := []*config.MCPServer{{
		Name:                "s1",
		URL:                 "http://localhost:8080/mcp",
		Prefix:              "s1_",
		Hostname:            "localhost",
		GuardrailsConfigIDs: []string{"cfg-1"},
	}}
	cfg := &config.MCPServersConfig{}
	cfg.ApplyReload(servers, nil, "", 0, nil, &allowAllChecker{})

	table := routing.NewTableBuilder().AddTool("s1_echo", &routing.ServerRoute{
		Name:                "s1",
		Host:                "localhost",
		Prefix:              "s1_",
		Path:                "/mcp",
		URL:                 "http://localhost:8080/mcp",
		GuardrailsConfigIDs: []string{"cfg-1"},
		Stateless:           true,
	}).Build()

	router := &routing.Router202607{
		Table:         func() routing.RoutingTable { return table },
		Logger:        logger,
		RoutingConfig: &atomic.Pointer[config.MCPServersConfig]{},
	}
	respHandler := &routing.ResponseHandler202607{Logger: logger}

	srv := &ExtProcServer{
		Logger:              logger,
		SessionCache:        cache,
		Router202607:        router,
		ResponseHandler2026: respHandler,
	}
	srv.RoutingConfig.Store(cfg)
	router.RoutingConfig = &srv.RoutingConfig
	respHandler.RoutingConfig = &srv.RoutingConfig

	toolCallBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"s1_echo","arguments":{}}}`)
	toolResultBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}],"_meta":{"ui":{"resourceUri":"ui://doc"}}}}`)

	var parsed routing.MCPRequest
	require.NoError(t, json.Unmarshal(toolCallBody, &parsed))
	parsed.ReWriteToolName("echo")
	wantReqBody, err := parsed.ToBytes()
	require.NoError(t, err)

	wantRespBody := []byte(`{"jsonrpc":"2.0","id":1,"result":{"_meta":{"ui":{"resourceUri":"ui://s1_doc"}},"content":[{"type":"text","text":"ok"}]}}`)

	reqBodyStep := mockProcessServerMessageAndErr{
		msg: &extProcV3.ProcessingRequest{
			Request: &extProcV3.ProcessingRequest_RequestBody{
				RequestBody: &extProcV3.HttpBody{Body: toolCallBody, EndOfStream: true},
			},
		},
		resp: []*extProcV3.ProcessingResponse{{
			Response: &extProcV3.ProcessingResponse_RequestBody{
				RequestBody: &extProcV3.BodyResponse{
					Response: &extProcV3.CommonResponse{
						HeaderMutation: &extProcV3.HeaderMutation{
							SetHeaders: []*corev3.HeaderValueOption{
								{Header: &corev3.HeaderValue{Key: ":authority", RawValue: []byte("localhost")}},
								{Header: &corev3.HeaderValue{Key: ":path", RawValue: []byte("/mcp")}},
								{Header: &corev3.HeaderValue{Key: routing.MethodHeader, RawValue: []byte(routing.MethodToolCall)}},
								{Header: &corev3.HeaderValue{Key: routing.ToolHeader, RawValue: []byte("echo")}},
								{Header: &corev3.HeaderValue{Key: routing.MCPServerNameHeader, RawValue: []byte("s1")}},
								{Header: &corev3.HeaderValue{Key: "mcp-name", RawValue: []byte("echo")}},
								{Header: &corev3.HeaderValue{Key: "content-length", RawValue: []byte(fmt.Sprintf("%d", len(wantReqBody)))}},
							},
							RemoveHeaders: routing.InternalOnlyHeaders,
						},
						BodyMutation: &extProcV3.BodyMutation{
							Mutation: &extProcV3.BodyMutation_Body{Body: wantReqBody},
						},
					},
				},
			},
		}},
	}

	steps := []mockProcessServerMessageAndErr{requestHeadersStep202607(), reqBodyStep}
	steps = append(steps, guardrailsResponseSteps(toolCallBody, toolResultBody, wantRespBody, "application/json")[1:]...)
	mock := makeMockProcessServer(t, steps)

	require.NoError(t, srv.Process(mock))
	mock.verifyAllResponsesConsumed()
}

func TestExtProcServer_OnConfigChange_DataRace(t *testing.T) {
	server := &ExtProcServer{
		Logger: slog.Default(),
	}
	server.RoutingConfig.Store(&config.MCPServersConfig{
		MCPGatewayExternalHostname: "initial.gateway",
	})

	const iterations = 5000

	var wg sync.WaitGroup
	start := make(chan struct{})

	// reader: invoke a handler that reads RoutingConfig.Load() on the hot path
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			if _, err := server.HandleRequestHeaders(context.Background(), nil); err != nil {
				t.Errorf("HandleRequestHeaders returned error during race exercise: %v", err)
				return
			}
		}
	}()

	// writer: mirror OnConfigChange firing repeatedly from viper fsnotify
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			server.OnConfigChange(context.Background(), &config.MCPServersConfig{
				MCPGatewayExternalHostname: "replacement.gateway",
			})
		}
	}()

	// release both goroutines together for deterministic concurrent exercise of Load/Store
	close(start)
	wg.Wait()
}
