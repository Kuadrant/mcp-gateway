/*
Package main is that starting point for the mcp controller
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

This package contains the main of the mcp controller
*/
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/go-logr/logr"

	goenv "github.com/caitlinelfring/go-env-default"
	istionetv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	mcpv1alpha1 "github.com/Kuadrant/mcp-gateway/api/v1alpha1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	"github.com/Kuadrant/mcp-gateway/internal/controller"
)

func init() {
	runtime.Must(apiextensionsv1.AddToScheme(scheme.Scheme))
	runtime.Must(mcpv1.AddToScheme(scheme.Scheme))
	runtime.Must(mcpv1alpha1.AddToScheme(scheme.Scheme))
	runtime.Must(gatewayv1.Install(scheme.Scheme))
	runtime.Must(gatewayv1beta1.Install(scheme.Scheme))
	runtime.Must(istionetv1alpha3.AddToScheme(scheme.Scheme))
	runtime.Must(apiextensionsv1.AddToScheme(scheme.Scheme))
}

func main() {
	var loglevel int
	var logFormat string
	flag.IntVar(&loglevel, "log-level", int(slog.LevelInfo), "log level: 0=info, 4=warn, 8=error, -4=debug")
	flag.StringVar(&logFormat, "log-format", "txt", "log format: txt or json")
	flag.Parse()

	// flag value is a raw slog.Level (info=0, warn=4, error=8, debug=-4)
	loggerOpts := &slog.HandlerOptions{Level: slog.Level(loglevel)}

	var slogger *slog.Logger
	if logFormat == "json" {
		slogger = slog.New(slog.NewJSONHandler(os.Stdout, loggerOpts))
	} else {
		slogger = slog.New(slog.NewTextHandler(os.Stdout, loggerOpts))
	}

	ctrl.SetLogger(logr.FromSlogHandler(slogger.Handler()))
	slogger.Info("Controller starting (health: :8081, metrics: :8082)...")
	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()
	kubeConfig := ctrl.GetConfigOrDie()
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(kubeConfig)
	if err != nil {
		panic("unable to create Kubernetes discovery client: " + err.Error())
	}
	envoyFilterInstalled, err := controller.EnvoyFilterAvailable(discoveryClient)
	if err != nil {
		panic("unable to start manager : " + err.Error())
	}
	mgr, err := ctrl.NewManager(kubeConfig, ctrl.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: ":8082"},
		LeaderElection:         false,
		HealthProbeBindAddress: ":8081",
		Cache:                  controller.CacheOptions(envoyFilterInstalled),
		Client: client.Options{
			Cache: &client.CacheOptions{DisableFor: []client.Object{&gatewayv1.Gateway{}}},
		},
	})
	if err != nil {
		panic("unable to start manager : " + err.Error())
	}

	configReaderWriter := config.SecretReaderWriter{
		Client:          mgr.GetClient(),
		DirectAPIReader: mgr.GetAPIReader(),
		Scheme:          mgr.GetScheme(),
		Logger:          slogger,
	}

	mcpExtFinderValidator := &controller.MCPGatewayExtensionValidator{
		Client:          mgr.GetClient(),
		DirectAPIReader: mgr.GetAPIReader(),
		Logger:          slogger,
	}

	if err = (&controller.MCPReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		DirectAPIReader:       mgr.GetAPIReader(),
		ConfigReaderWriter:    &configReaderWriter,
		MCPExtFinderValidator: mcpExtFinderValidator,
	}).SetupWithManager(ctx, mgr); err != nil {
		panic("unable to start manager : " + err.Error())
	}

	brokerRouterImage := goenv.GetDefault("RELATED_IMAGE_ROUTER_BROKER", controller.DefaultBrokerRouterImage)
	brokerRouterLogLevel := goenv.GetDefault("BROKER_ROUTER_LOG_LEVEL", "")
	// the broker parses --log-level as an integer, so a bad value here would
	// crash-loop the data plane rather than the controller; fail fast instead
	if brokerRouterLogLevel != "" {
		if _, err := strconv.Atoi(brokerRouterLogLevel); err != nil {
			panic("invalid BROKER_ROUTER_LOG_LEVEL " + strconv.Quote(brokerRouterLogLevel) + " : must be an integer")
		}
	}

	if err = (&controller.MCPGatewayExtensionReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		DirectAPIReader:       mgr.GetAPIReader(),
		ConfigWriterDeleter:   &configReaderWriter,
		MCPExtFinderValidator: mcpExtFinderValidator,
		BrokerRouterImage:     brokerRouterImage,
		BrokerRouterLogLevel:  brokerRouterLogLevel,
		Shutdown:              cancel,
	}).SetupWithManager(ctx, mgr, envoyFilterInstalled); err != nil {
		panic("unable to start manager : " + err.Error())
	}

	if err = (&controller.MCPVirtualServerReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		DirectAPIReader:       mgr.GetAPIReader(),
		ConfigReaderWriter:    &configReaderWriter,
		MCPExtNamespaceLister: mcpExtFinderValidator,
	}).SetupWithManager(ctx, mgr); err != nil {
		panic("unable to start manager : " + err.Error())
	}

	// protocol versions used with and supported by each upstream, recorded in status for Red Hat Insights; "0" disables
	usageInterval, err := time.ParseDuration(goenv.GetDefault("PROTOCOL_USAGE_INTERVAL", "1h"))
	if err != nil {
		panic("invalid PROTOCOL_USAGE_INTERVAL: " + err.Error())
	}
	if usageInterval > 0 {
		if err := mgr.Add(&controller.ProtocolUsageCollector{
			Client:   mgr.GetClient(),
			Reader:   mgr.GetAPIReader(),
			Logger:   slogger.With("component", "protocol-usage"),
			Interval: usageInterval,
		}); err != nil {
			panic("unable to start manager : " + err.Error())
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		panic("unable to start manager : " + err.Error())
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		panic("unable to start manager : " + err.Error())
	}

	if err := mgr.Start(ctx); err != nil {
		panic("unable to start manager : " + err.Error())
	}
}
