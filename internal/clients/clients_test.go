/*
Package clients provides a set of clients for use with the gateway code
*/
package clients

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestBuildHairpinURL(t *testing.T) {
	tests := []struct {
		name        string
		gatewayHost string
		mcpPath     string
		want        string
	}{
		{
			name:        "bare host gets http:// for backwards compatibility",
			gatewayHost: "mcp-gateway-istio.gateway-system.svc.cluster.local:8080",
			mcpPath:     "/mcp",
			want:        "http://mcp-gateway-istio.gateway-system.svc.cluster.local:8080/mcp",
		},
		{
			name:        "https scheme prefix is preserved (HTTPS listener case, issue #917)",
			gatewayHost: "https://mcp-gateway-istio.gateway-system.svc.cluster.local:443",
			mcpPath:     "/mcp",
			want:        "https://mcp-gateway-istio.gateway-system.svc.cluster.local:443/mcp",
		},
		{
			name:        "explicit http:// scheme prefix is preserved",
			gatewayHost: "http://my-internal-host:8081",
			mcpPath:     "/mcp",
			want:        "http://my-internal-host:8081/mcp",
		},
		{
			name:        "custom path is appended",
			gatewayHost: "https://mcp-gw.example.com:443",
			mcpPath:     "/v1/special/mcp",
			want:        "https://mcp-gw.example.com:443/v1/special/mcp",
		},
		{
			name:        "uppercase scheme is recognized and not double-prefixed",
			gatewayHost: "HTTPS://mcp-gateway-istio.gateway-system.svc.cluster.local:443",
			mcpPath:     "/mcp",
			want:        "HTTPS://mcp-gateway-istio.gateway-system.svc.cluster.local:443/mcp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildHairpinURL(tt.gatewayHost, tt.mcpPath)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestInitialize(t *testing.T) {
	testCases := []struct {
		name               string
		gatewayHost        string
		conf               *config.MCPServer
		passThroughHeaders map[string]string
		expectedError      bool
	}{
		{
			name:        "standard initialization",
			gatewayHost: "%invalid",
			conf: &config.MCPServer{
				Name:     "test-server",
				Prefix:   "test_",
				Hostname: "test.mcp.local",
			},
			passThroughHeaders: map[string]string{},
			expectedError:      true,
		},
		// TODO: Register a mock server to test successful initialization
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pool := &HairpinClientPool{
				defaultClient: &http.Client{},
				clients:       make(map[string]*http.Client),
			}
			client, err := Initialize(context.Background(), tc.gatewayHost, tc.conf, tc.passThroughHeaders, false, pool, nil)
			if tc.expectedError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, client)
		})
	}
}

// TestInitializeAgainstLegacyServer runs Initialize against a stateful SDK
// server behind a counting proxy. It pins the hairpin hot-path contract to
// exactly what mark3labs cost: two POSTs (initialize +
// notifications/initialized), no server/discover probe (short-circuited
// in-process) and no standalone SSE GET (each extra request here is a full
// gateway round trip inside the first tools/call of a session).
func TestInitializeAgainstLegacyServer(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test-backend", Version: "0.0.1"}, nil)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)

	var gets atomic.Int64
	var mu sync.Mutex
	var methods []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var msg struct {
				Method string `json:"method"`
			}
			require.NoError(t, json.Unmarshal(body, &msg))
			mu.Lock()
			methods = append(methods, msg.Method)
			mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	pool := &HairpinClientPool{
		defaultClient: &http.Client{},
		clients:       make(map[string]*http.Client),
	}
	conf := &config.MCPServer{
		Name:     "test-server",
		URL:      ts.URL + "/mcp",
		Hostname: u.Host,
	}

	session, err := Initialize(context.Background(), u.Host, conf, map[string]string{}, false, pool, nil)
	require.NoError(t, err)
	require.NotEmpty(t, session.ID(), "hairpin init must yield a backend session id")

	mu.Lock()
	seen := append([]string(nil), methods...)
	mu.Unlock()
	require.Equal(t, []string{"initialize", "notifications/initialized"}, seen,
		"hairpin init must cost exactly the requests mark3labs made")
	require.Zero(t, gets.Load(), "hairpin init must not open a standalone SSE stream")
	require.NoError(t, session.Close())
}

func TestBuildHairpinHTTPClientPool(t *testing.T) {
	t.Run("returns plain pool for HTTP private host", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("http://gw.svc:8080", "mcp.example.com", "")
		require.NoError(t, err)
		require.NotNil(t, pool)
		require.Nil(t, pool.baseTLSConfig)
		require.NotNil(t, pool.Get(""))
	})

	t.Run("returns plain pool for bare host without scheme", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("gw.svc:8080", "mcp.example.com", "")
		require.NoError(t, err)
		require.NotNil(t, pool)
		require.Nil(t, pool.baseTLSConfig)
	})

	t.Run("HTTPS sets default ServerName and TLS minimum version", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)
		require.NotNil(t, pool)

		c := pool.Get("")
		tr, ok := c.Transport.(*http.Transport)
		require.True(t, ok)
		require.Equal(t, "mcp.example.com", tr.TLSClientConfig.ServerName)
		require.Equal(t, uint16(tls.VersionTLS12), tr.TLSClientConfig.MinVersion)
	})

	t.Run("HTTPS strips port from publicHost for ServerName", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com:8443", "")
		require.NoError(t, err)

		c := pool.Get("")
		tr, ok := c.Transport.(*http.Transport)
		require.True(t, ok)
		require.Equal(t, "mcp.example.com", tr.TLSClientConfig.ServerName)
	})

	t.Run("Get with override returns client with different SNI", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)

		defaultClient := pool.Get("")
		overrideClient := pool.Get("server.mcp-alt.local")
		require.NotEqual(t, defaultClient, overrideClient)

		tr, ok := overrideClient.Transport.(*http.Transport)
		require.True(t, ok)
		require.Equal(t, "server.mcp-alt.local", tr.TLSClientConfig.ServerName)
	})

	t.Run("Get with override strips port", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)

		c := pool.Get("server.mcp-alt.local:8443")
		tr, ok := c.Transport.(*http.Transport)
		require.True(t, ok)
		require.Equal(t, "server.mcp-alt.local", tr.TLSClientConfig.ServerName)
	})

	t.Run("Get with override is cached", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)

		c1 := pool.Get("server.mcp-alt.local")
		c2 := pool.Get("server.mcp-alt.local")
		require.Same(t, c1, c2)
	})

	t.Run("Get with override on HTTP pool returns default", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("http://gw.svc:8080", "mcp.example.com", "")
		require.NoError(t, err)

		defaultClient := pool.Get("")
		overrideClient := pool.Get("server.mcp-alt.local")
		require.Same(t, defaultClient, overrideClient)
	})

	t.Run("HTTPS with valid PEM CA succeeds", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", string(generateHairpinTestCAPEM(t)))
		require.NoError(t, err)
		require.NotNil(t, pool.baseTLSConfig)
		require.NotNil(t, pool.baseTLSConfig.RootCAs)
	})

	t.Run("errors on invalid PEM content", func(t *testing.T) {
		_, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "not a certificate")
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to parse gateway CA cert PEM")
	})
}

func TestHairpinClientPoolRebuild(t *testing.T) {
	t.Run("Rebuild applies HTTPS and PEM to an HTTP pool", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("http://gw.svc:8080", "mcp.example.com", "")
		require.NoError(t, err)
		require.Nil(t, pool.baseTLSConfig)

		require.NoError(t, pool.Rebuild("https://gw.svc:443", "mcp.example.com", string(generateHairpinTestCAPEM(t))))
		require.NotNil(t, pool.baseTLSConfig)
		c := pool.Get("")
		tr, ok := c.Transport.(*http.Transport)
		require.True(t, ok)
		require.Equal(t, "mcp.example.com", tr.TLSClientConfig.ServerName)
	})

	t.Run("Rebuild with invalid PEM leaves pool unchanged", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)
		before := pool.Get("")

		err = pool.Rebuild("https://gw.svc:443", "mcp.example.com", "not a certificate")
		require.Error(t, err)
		require.Same(t, before, pool.Get(""))
	})

	t.Run("Rebuild drops cached SNI clients", func(t *testing.T) {
		pool, err := BuildHairpinHTTPClientPool("https://gw.svc:443", "mcp.example.com", "")
		require.NoError(t, err)
		cached := pool.Get("server.mcp-alt.local")

		require.NoError(t, pool.Rebuild("https://gw.svc:443", "mcp.example.com", ""))
		rebuilt := pool.Get("server.mcp-alt.local")
		require.NotSame(t, cached, rebuilt)
	})
}

func generateHairpinTestCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hairpin-test-ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
}

// TestInitialize_MintsHeadersPerRequest pins that headers from the minter are
// resolved for every request on the session, including the DELETE sent by
// Close, instead of being fixed when the session is created. The backend-init
// token expires within seconds, so replaying the initialize token on close is
// rejected by the router.
func TestInitialize_MintsHeadersPerRequest(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string // "METHOD:router-key"
	)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+":"+r.Header.Get("Router-Key"))
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	var n atomic.Int32
	mint := func() (map[string]string, error) {
		return map[string]string{"router-key": fmt.Sprintf("token-%d", n.Add(1))}, nil
	}
	pool := &HairpinClientPool{defaultClient: &http.Client{}, clients: make(map[string]*http.Client)}
	conf := &config.MCPServer{Name: "b", Hostname: "b.mcp.local", URL: ts.URL + "/mcp"}
	// a static router-key must lose to the minted one
	headers := map[string]string{"router-key": "stale-static", "mcp-init-host": "b.mcp.local"}

	cs, err := Initialize(context.Background(), ts.URL, conf, headers, false, pool, mint)
	require.NoError(t, err)
	require.NoError(t, cs.Close())

	mu.Lock()
	defer mu.Unlock()
	require.NotContains(t, seen, "POST:stale-static")
	require.NotContains(t, seen, "DELETE:stale-static")
	var deleteKey string
	postKeys := map[string]bool{}
	for _, s := range seen {
		method, key, _ := strings.Cut(s, ":")
		switch method {
		case http.MethodDelete:
			deleteKey = key
		case http.MethodPost:
			postKeys[key] = true
		}
	}
	require.NotEmpty(t, deleteKey, "Close must send a DELETE to the hairpin target")
	require.NotContains(t, postKeys, deleteKey, "the close DELETE must carry a freshly minted key, not one used by initialize")
}

// TestInitialize_MintError aborts the request rather than sending it without
// the routing key.
func TestInitialize_MintError(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer ts.Close()
	pool := &HairpinClientPool{defaultClient: &http.Client{}, clients: make(map[string]*http.Client)}
	conf := &config.MCPServer{Name: "b", Hostname: "b.mcp.local", URL: ts.URL + "/mcp"}
	_, err := Initialize(context.Background(), ts.URL, conf, map[string]string{}, false, pool,
		func() (map[string]string, error) { return nil, errors.New("sign failed") })
	require.ErrorContains(t, err, "sign failed")
	require.Zero(t, hits.Load(), "no request may leave without the minted headers")
}
