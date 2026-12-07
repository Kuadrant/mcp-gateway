package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Kuadrant/mcp-gateway/internal/broker"
	"github.com/Kuadrant/mcp-gateway/internal/broker/upstream"
	internaljwt "github.com/Kuadrant/mcp-gateway/internal/jwt"
	mcpRouter "github.com/Kuadrant/mcp-gateway/internal/mcp-router"
	"github.com/Kuadrant/mcp-gateway/internal/protocol"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func (a *app) createBroker() {
	invalidToolPolicy := upstream.InvalidToolPolicy(a.brokerCfg.invalidToolPolicy)
	if invalidToolPolicy != upstream.InvalidToolPolicyFilterOut && invalidToolPolicy != upstream.InvalidToolPolicyRejectServer {
		panic("--invalid-tool-policy must be FilterOut or RejectServer")
	}

	managerTickerInterval := time.Duration(a.brokerCfg.managerTickerIntervalSecs) * time.Second
	if managerTickerInterval <= 0 {
		panic("flag mcp-check-interval cannot be 0 or less seconds")
	}

	if a.brokerCfg.legacyToolsMaxAge <= 0 {
		panic("flag legacy-tools-max-age must be greater than 0")
	}

	brokerOpts := []broker.Option{
		broker.WithEnforceCapabilityFilter(a.brokerCfg.enforceCapabilityFiltering),
		broker.WithTrustedHeadersPublicKey(os.Getenv("TRUSTED_HEADER_PUBLIC_KEY")),
		broker.WithManagerTickerInterval(managerTickerInterval),
		broker.WithLegacyToolsMaxAge(a.brokerCfg.legacyToolsMaxAge),
		broker.WithInvalidToolPolicy(invalidToolPolicy),
		broker.WithElicitationEnabled(a.brokerCfg.enableURLElicitation),
		broker.WithDiscoveryToolsEnabled(a.brokerCfg.discoveryToolsEnabled),
		broker.WithDiscoveryToolThreshold(a.brokerCfg.discoveryToolThreshold),
		broker.WithSessionCache(a.sessionCache),
		broker.WithVersion(version),
	}
	if a.jwtMgr != nil {
		brokerOpts = append(brokerOpts,
			broker.WithSessionIDGenerator(a.jwtMgr.Generate),
			broker.WithSessionValidator(a.jwtMgr.Validate),
			broker.WithSessionTerminator(a.jwtMgr.Terminate),
		)
	}
	a.mcpBroker = broker.NewBroker(a.logger.With("component", "broker"), brokerOpts...)
	a.tokenHandler = broker.NewTokenHandler(a.sessionCache, a.tokenElicitMap, *a.logger)
	a.elicitHandler = &broker.ElicitationHandler{
		ElicitationMap: a.tokenElicitMap,
		Config:         a.mcpConfig,
	}
	a.setUpHTTPServer()
	a.setUpMetricsServer()
}

func (a *app) setUpHTTPServer() {
	cfg := &a.brokerCfg
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "Hello, World!  BTW, the MCP server is on /mcp")
	})

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !a.mcpBroker.IsReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	oauthHandler := broker.ProtectedResourceHandler{Logger: a.logger}
	mux.HandleFunc("/.well-known/oauth-protected-resource", oauthHandler.Handle)
	mux.HandleFunc("/.well-known/oauth-protected-resource/", oauthHandler.Handle)

	// WriteTimeout of 0 (disabled) is important for SSE connections (GET /mcp).
	// SSE streams notifications indefinitely - any write timeout would kill the connection.
	writeTimeout := time.Duration(cfg.writeTimeoutSecs) * time.Second

	httpSrv := &http.Server{
		Addr:         cfg.addr,
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: writeTimeout,
	}

	mux.HandleFunc("OPTIONS /mcp", func(w http.ResponseWriter, r *http.Request) {
		a.logger.Debug("Handling OPTIONS", "session", internaljwt.LogSafeSessionID(r.Header.Get("Mcp-Session-Id")))
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/status", a.mcpBroker.HandleStatusRequest)
	mux.HandleFunc("/status/", a.mcpBroker.HandleStatusRequest)
	if cfg.enableURLElicitation {
		mux.Handle("/tokens", a.tokenHandler)
		mux.Handle("/mcp/elicitation", a.elicitHandler)
	}
	mcpHandler := traceContextMiddleware(a.mcpBroker.MCPHandler())
	mux.Handle("/mcp", mcpHandler)
	// stateful and stateless handlers let clients target each protocol separately if they wish, vs the joint /mcp that offers both
	mux.Handle("/mcp/stateful", mcpHandler)
	mux.Handle("/mcp/stateless", mcpHandler)

	a.brokerServer = httpSrv
}

func (a *app) setUpMetricsServer() {
	mux := http.NewServeMux()
	if a.metricsHandler != nil {
		mux.Handle("/metrics", a.metricsHandler)
	} else {
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		})
	}
	mux.HandleFunc(protocol.UsagePath, a.handleProtocolUsage)
	a.metricsServer = &http.Server{
		Addr:              a.brokerCfg.metricsAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
}

func traceContextMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// handleProtocolUsage serves the protocol versions used and supported per upstream for the controller
func (a *app) handleProtocolUsage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(protocol.Usage{
		Used:       mcpRouter.UsedProtocolVersions(),
		Discovered: a.mcpBroker.DiscoveredProtocolVersions(),
	}); err != nil {
		a.logger.Debug("failed to write protocol usage", "error", err)
	}
}
