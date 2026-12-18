package controller

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// broker-router deployment constants
	brokerRouterName     = "mcp-gateway"
	gatewayHTTPRouteName = "mcp-gateway-route"
	tokensHTTPRouteName  = "mcp-gateway-tokens-route" //nolint:gosec // not a credential
	labelHTTPRoute       = "mcp.kuadrant.io/httproute"
	labelHTTPRouteValue  = "true"

	// DefaultBrokerRouterImage is the default image for the broker-router deployment
	DefaultBrokerRouterImage = "ghcr.io/kuadrant/mcp-gateway:latest"

	// broker-router ports
	brokerHTTPPort    = 8080
	brokerGRPCPort    = 50051
	brokerConfigPort  = 8181
	brokerMetricsPort = 9090
)

// managedCommandFlags are the flags the controller owns and reconciles.
// Any flag not in this list is user-managed and preserved as-is.
// `--mcp-router-key` and `--gateway-ca-cert` are kept in the list (without
// being generated) so they are stripped on the next reconcile rather than
// preserved as "user flags": `--mcp-router-key` from deployments running an
// old controller image, `--gateway-ca-cert` from deployments that added it
// manually per the pre-v1 docs. The broker binary no longer defines
// `--gateway-ca-cert`, so leaving it would crash the pod at flag parse.
var managedCommandFlags = []string{
	"--mcp-broker-public-address",
	"--mcp-gateway-private-host",
	"--mcp-gateway-config",
	"--mcp-check-interval",
	"--mcp-gateway-public-host",
	"--mcp-router-key",
	"--enable-url-elicitation",
	"--log-level",
	"--gateway-ca-cert", // no longer generated; see comment above
}

// managedVolumeNames are the volume names the controller owns and reconciles.
// Any volume not in this list is user-managed and preserved as-is.
// `gateway-ca` was the volume/mount name the pre-v1 docs told users to add by
// hand alongside `--gateway-ca-cert`. It is reclaimed here so the now-orphaned
// volume and mount are stripped on the next reconcile.
var managedVolumeNames = []string{
	"config-volume",
	"gateway-ca", // no longer generated; stripped from manual pre-v1 setups
}

// managedEnvVarNames are the env var names the controller owns and reconciles.
// Any env var not in this list is user-managed and preserved as-is.
var managedEnvVarNames = []string{
	"TRUSTED_HEADER_PUBLIC_KEY",
	"CACHE_CONNECTION_STRING",
	sessionSigningKeyEnvVar,
	"OAUTH_RESOURCE_NAME",
	"OAUTH_RESOURCE",
	"OAUTH_AUTHORIZATION_SERVERS",
	"OAUTH_BEARER_METHODS_SUPPORTED",
	"OAUTH_SCOPES_SUPPORTED",
}

// logLevelFlagValues maps spec.logLevel to the numeric value expected by the
// broker-router's --log-level flag, following Go's slog level convention
// (debug=-4, info=0, warn=4, error=8).
var logLevelFlagValues = map[mcpv1.LogLevel]string{
	mcpv1.LogLevelDebug: "-4",
	mcpv1.LogLevelInfo:  "0",
	mcpv1.LogLevelWarn:  "4",
	mcpv1.LogLevelError: "8",
}

func brokerRouterLabels() map[string]string {
	return map[string]string{
		labelAppName:   brokerRouterName,
		labelManagedBy: labelManagedByValue,
	}
}

func (r *MCPGatewayExtensionReconciler) buildBrokerRouterDeployment(mcpExt *mcpv1.MCPGatewayExtension, publicHost, internalHost string) *appsv1.Deployment {
	labels := brokerRouterLabels()
	replicas := int32(1)

	command := []string{"./mcp_gateway", fmt.Sprintf("--mcp-broker-public-address=0.0.0.0:%d", brokerHTTPPort),
		"--mcp-gateway-private-host=" + internalHost,
		"--mcp-gateway-config=/config/config.yaml"}
	// only override the binary's default (60s) when explicitly set in spec
	if mcpExt.Spec.BackendPingIntervalSeconds != nil {
		command = append(command, fmt.Sprintf("--mcp-check-interval=%d", *mcpExt.Spec.BackendPingIntervalSeconds))
	}
	command = append(command, "--mcp-gateway-public-host="+publicHost)
	urlElicitationEnabled := mcpExt.Spec.URLElicitation == mcpv1.URLElicitationEnabled
	if urlElicitationEnabled {
		command = append(command, "--enable-url-elicitation")
	}
	if v, ok := logLevelFlagValues[mcpExt.Spec.LogLevel]; ok {
		command = append(command, "--log-level="+v)
	} else if r.BrokerRouterLogLevel != "" {
		command = append(command, "--log-level="+r.BrokerRouterLogLevel)
	}

	envVars := []corev1.EnvVar{
		{
			Name: sessionSigningKeyEnvVar,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: sessionSigningKeySecretName,
					},
					Key: sessionSigningKeyDataKey,
				},
			},
		},
	}
	if mcpExt.Spec.TrustedHeadersKey != nil {
		envVars = append(envVars, corev1.EnvVar{
			Name: "TRUSTED_HEADER_PUBLIC_KEY",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: mcpExt.Spec.TrustedHeadersKey.SecretName,
					},
					Key: "key",
				},
			},
		})
	}
	if mcpExt.Spec.SessionStore != nil {
		envVars = append(envVars, corev1.EnvVar{
			Name: "CACHE_CONNECTION_STRING",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: mcpExt.Spec.SessionStore.SecretName,
					},
					Key: "CACHE_CONNECTION_STRING",
				},
			},
		})
	}
	if opr := mcpExt.Spec.OAuthProtectedResource; opr != nil {
		resourceName := "MCP Server"
		if opr.ResourceName != "" {
			resourceName = opr.ResourceName
		}
		resource := "https://" + publicHost + "/mcp"
		if opr.Resource != "" {
			resource = opr.Resource
		}
		bearerMethods := []string{"header"}
		if len(opr.BearerMethodsSupported) > 0 {
			bearerMethods = opr.BearerMethodsSupported
		}
		scopes := []string{"basic"}
		if len(opr.ScopesSupported) > 0 {
			scopes = opr.ScopesSupported
		}
		envVars = append(envVars,
			corev1.EnvVar{Name: "OAUTH_RESOURCE_NAME", Value: resourceName},
			corev1.EnvVar{Name: "OAUTH_RESOURCE", Value: resource},
			corev1.EnvVar{Name: "OAUTH_AUTHORIZATION_SERVERS", Value: strings.Join(opr.AuthorizationServers, ",")},
			corev1.EnvVar{Name: "OAUTH_BEARER_METHODS_SUPPORTED", Value: strings.Join(bearerMethods, ",")},
			corev1.EnvVar{Name: "OAUTH_SCOPES_SUPPORTED", Value: strings.Join(scopes, ",")},
		)
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerRouterName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:           brokerRouterName,
					AutomountServiceAccountToken: ptr.To(false),
					Containers: []corev1.Container{
						{
							Name:            brokerRouterName,
							Image:           r.BrokerRouterImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         command,
							Env:             envVars,
							Ports: []corev1.ContainerPort{
								{
									Name:          "http",
									ContainerPort: brokerHTTPPort,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "grpc",
									ContainerPort: brokerGRPCPort,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "config",
									ContainerPort: brokerConfigPort,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "metrics",
									ContainerPort: brokerMetricsPort,
									Protocol:      corev1.ProtocolTCP,
								},
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "config-volume",
									MountPath: "/config",
									ReadOnly:  true,
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/readyz",
										Port:   intstr.FromString("http"),
										Scheme: corev1.URISchemeHTTP,
									},
								},
								InitialDelaySeconds: 5,
								TimeoutSeconds:      1,
								PeriodSeconds:       10,
								SuccessThreshold:    1,
								FailureThreshold:    3,
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "config-volume",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{ //nolint:gosec // G101 false positive: not a credential, just a resource name
									SecretName:  "mcp-gateway-config",
									DefaultMode: ptr.To(int32(420)), // 0644 octal
								},
							},
						},
					},
				},
			},
		},
	}
}

func (r *MCPGatewayExtensionReconciler) buildBrokerRouterServiceAccount(mcpExt *mcpv1.MCPGatewayExtension) *corev1.ServiceAccount {
	labels := brokerRouterLabels()
	automount := false

	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerRouterName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		AutomountServiceAccountToken: &automount,
	}
}

func (r *MCPGatewayExtensionReconciler) buildBrokerRouterService(mcpExt *mcpv1.MCPGatewayExtension) *corev1.Service {
	labels := brokerRouterLabels()

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerRouterName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Selector: brokerRouterLabels(),
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       brokerHTTPPort,
					TargetPort: intstr.FromInt(brokerHTTPPort),
					Protocol:   corev1.ProtocolTCP,
				},
				{
					Name:       "grpc",
					Port:       brokerGRPCPort,
					TargetPort: intstr.FromInt(brokerGRPCPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

// targetGatewayNamespace returns the namespace of the targeted Gateway,
// falling back to the extension's own namespace when TargetRef.Namespace is empty.
func targetGatewayNamespace(mcpExt *mcpv1.MCPGatewayExtension) string {
	namespace := mcpExt.Spec.TargetRef.Namespace
	if namespace == "" {
		namespace = mcpExt.Namespace
	}
	return namespace
}

func (r *MCPGatewayExtensionReconciler) buildBrokerRouterNetworkPolicy(mcpExt *mcpv1.MCPGatewayExtension) *networkingv1.NetworkPolicy {
	labels := brokerRouterLabels()
	gatewayNamespace := targetGatewayNamespace(mcpExt)
	tcp := corev1.ProtocolTCP
	httpPort := intstr.FromInt(brokerHTTPPort)
	grpcPort := intstr.FromInt(brokerGRPCPort)
	metricsPort := intstr.FromInt(brokerMetricsPort)

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      brokerRouterName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: labels,
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					// gateway namespace only: gRPC (ext_proc) and HTTP (MCP)
					From: []networkingv1.NetworkPolicyPeer{
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"kubernetes.io/metadata.name": gatewayNamespace,
								},
							},
						},
					},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &httpPort},
						{Protocol: &tcp, Port: &grpcPort},
					},
				},
				{
					// no From = all sources: metrics stay open for monitoring
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &metricsPort},
					},
				},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{{}},
		},
	}
}

// networkPolicyNeedsUpdate checks if the network policy needs to be updated
// returns (needsUpdate, reason) where reason describes what changed
func networkPolicyNeedsUpdate(desired, existing *networkingv1.NetworkPolicy) (bool, string) {
	if !equality.Semantic.DeepEqual(desired.Spec.PodSelector, existing.Spec.PodSelector) {
		return true, "podSelector changed"
	}
	if !equality.Semantic.DeepEqual(desired.Spec.PolicyTypes, existing.Spec.PolicyTypes) {
		return true, fmt.Sprintf("policyTypes changed: %v -> %v", existing.Spec.PolicyTypes, desired.Spec.PolicyTypes)
	}
	if !equality.Semantic.DeepEqual(desired.Spec.Ingress, existing.Spec.Ingress) {
		return true, "ingress rules changed"
	}
	if !equality.Semantic.DeepEqual(desired.Spec.Egress, existing.Spec.Egress) {
		return true, "egress rules changed"
	}
	if !equality.Semantic.DeepEqual(desired.Labels, existing.Labels) {
		return true, fmt.Sprintf("labels changed: %v -> %v", existing.Labels, desired.Labels)
	}
	return false, ""
}

// stripPort removes port suffix from a host string (e.g. "example.com:8001" -> "example.com")
func stripPort(host string) string {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	return h
}

// derivePublicHost determines the public host for the MCP Gateway.
// priority: annotation override > listener hostname.
// For wildcard hostnames (*.example.com), we use mcp.example.com as the default subdomain.
// Any port suffix is stripped since HTTPRoute hostnames don't allow ports.
func derivePublicHost(listenerConfig *ListenerConfig, annotationOverride string) (string, error) {
	var hostname string
	// annotation takes precedence for backwards compatibility
	if annotationOverride != "" {
		if strings.Contains(annotationOverride, "://") {
			return "", fmt.Errorf("invalid public host %q: must be a hostname, not a URL", annotationOverride)
		}
		hostname = stripPort(annotationOverride)
	} else if listenerConfig != nil && listenerConfig.Hostname != "" {
		hostname = listenerConfig.Hostname
		// handle wildcard hostnames: *.example.com -> mcp.example.com
		if strings.HasPrefix(hostname, "*.") {
			hostname = "mcp" + hostname[1:]
		}
	}
	if hostname == "" {
		return "", fmt.Errorf("unable to derive public host: no hostname available")
	}
	if errs := validation.IsDNS1123Subdomain(hostname); len(errs) > 0 {
		return "", fmt.Errorf("invalid public host %q: %s", hostname, strings.Join(errs, "; "))
	}
	return hostname, nil
}

// derivePrivateHost returns the value passed to --mcp-gateway-private-host,
// which the broker uses when hairpinning the internal initialize request back
// through the gateway. When the user explicitly sets spec.privateHost, that
// value is honoured verbatim (so an operator can override scheme, host, and
// port). Otherwise the host is computed from the targetRef and listener port,
// and an https:// scheme prefix is added when the listener is HTTPS so the
// broker hairpin doesn't send plain HTTP to a TLS-only port (issue #917).
func derivePrivateHost(mcpExt *mcpv1.MCPGatewayExtension, listenerConfig *ListenerConfig, gatewayClassName string) string {
	if mcpExt.Spec.PrivateHost != "" {
		return mcpExt.Spec.PrivateHost
	}
	host := mcpExt.InternalHost(listenerConfig.Port, gatewayClassName)
	// listener.Protocol is the Gateway API protocol string, e.g. "HTTPS".
	if strings.EqualFold(listenerConfig.Protocol, "HTTPS") {
		return "https://" + host
	}
	return host
}

func (r *MCPGatewayExtensionReconciler) reconcileBrokerRouter(ctx context.Context, mcpExt *mcpv1.MCPGatewayExtension, listenerConfig *ListenerConfig, gatewayClassName string) (bool, error) {
	// derive values from listener config before building resources
	publicHost, err := derivePublicHost(listenerConfig, mcpExt.Spec.PublicHost)
	if err != nil {
		return false, newValidationError(mcpv1.ConditionReasonInvalid, err.Error())
	}
	internalHost := derivePrivateHost(mcpExt, listenerConfig, gatewayClassName)

	// reconcile service account (must exist before deployment)
	serviceAccount := r.buildBrokerRouterServiceAccount(mcpExt)
	if err := controllerutil.SetControllerReference(mcpExt, serviceAccount, r.Scheme); err != nil {
		return false, fmt.Errorf("failed to set controller reference on service account: %w", err)
	}

	existingServiceAccount := &corev1.ServiceAccount{}
	if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, client.ObjectKeyFromObject(serviceAccount), existingServiceAccount, labelManagedBy, labelManagedByValue); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Info("creating broker-router service account", "namespace", mcpExt.Namespace)
			if err := r.Create(ctx, serviceAccount); err != nil {
				return false, fmt.Errorf("failed to create service account: %w", err)
			}
		} else {
			return false, fmt.Errorf("failed to get service account: %w", err)
		}
	} else if needsUpdate, reason := serviceAccountNeedsUpdate(serviceAccount, existingServiceAccount); needsUpdate {
		r.log.Info("updating broker-router service account", "namespace", mcpExt.Namespace, "reason", reason)
		existingServiceAccount.AutomountServiceAccountToken = serviceAccount.AutomountServiceAccountToken
		if err := r.Update(ctx, existingServiceAccount); err != nil {
			return false, fmt.Errorf("failed to update service account: %w", err)
		}
	}

	// reconcile network policy (must exist before deployment so the pod is never
	// briefly unprotected on first creation)
	networkPolicy := r.buildBrokerRouterNetworkPolicy(mcpExt)
	if err := controllerutil.SetControllerReference(mcpExt, networkPolicy, r.Scheme); err != nil {
		return false, fmt.Errorf("failed to set controller reference on network policy: %w", err)
	}

	existingNetworkPolicy := &networkingv1.NetworkPolicy{}
	if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, client.ObjectKeyFromObject(networkPolicy), existingNetworkPolicy, labelManagedBy, labelManagedByValue); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Info("creating broker-router network policy", "namespace", mcpExt.Namespace)
			if err := r.Create(ctx, networkPolicy); err != nil {
				return false, fmt.Errorf("failed to create network policy: %w", err)
			}
		} else {
			return false, fmt.Errorf("failed to get network policy: %w", err)
		}
	} else if needsUpdate, reason := networkPolicyNeedsUpdate(networkPolicy, existingNetworkPolicy); needsUpdate {
		r.log.Info("updating broker-router network policy", "namespace", mcpExt.Namespace, "reason", reason)
		existingNetworkPolicy.Labels = networkPolicy.Labels
		existingNetworkPolicy.Spec = networkPolicy.Spec
		if err := r.Update(ctx, existingNetworkPolicy); err != nil {
			return false, fmt.Errorf("failed to update network policy: %w", err)
		}
	}

	// reconcile deployment
	deployment := r.buildBrokerRouterDeployment(mcpExt, publicHost, internalHost)
	if err := controllerutil.SetControllerReference(mcpExt, deployment, r.Scheme); err != nil {
		return false, fmt.Errorf("failed to set controller reference on deployment: %w", err)
	}

	existingDeployment := &appsv1.Deployment{}
	if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, client.ObjectKeyFromObject(deployment), existingDeployment, labelManagedBy, labelManagedByValue); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Info("creating broker-router deployment", "namespace", mcpExt.Namespace)
			if err := r.Create(ctx, deployment); err != nil {
				return false, fmt.Errorf("failed to create deployment: %w", err)
			}
			return false, nil // deployment just created, not ready yet
		}
		return false, fmt.Errorf("failed to get deployment: %w", err)
	}

	if needsUpdate, reason := deploymentNeedsUpdate(deployment, existingDeployment); needsUpdate {
		r.log.Info("updating broker-router deployment", "namespace", mcpExt.Namespace, "reason", reason)
		desiredContainer := deployment.Spec.Template.Spec.Containers[0]
		existingContainer := existingDeployment.Spec.Template.Spec.Containers[0]
		// merge command: update managed flags, preserve user flags
		existingContainer.Command = mergeCommand(desiredContainer.Command, existingContainer.Command)
		existingContainer.Image = desiredContainer.Image
		existingContainer.Ports = desiredContainer.Ports
		existingContainer.Env = mergeEnvVars(desiredContainer.Env, existingContainer.Env)
		existingContainer.VolumeMounts = mergeVolumeMounts(desiredContainer.VolumeMounts, existingContainer.VolumeMounts)
		existingContainer.ReadinessProbe = desiredContainer.ReadinessProbe
		existingDeployment.Spec.Template.Spec.Containers[0] = existingContainer
		existingDeployment.Spec.Template.Spec.Volumes = mergeVolumes(deployment.Spec.Template.Spec.Volumes, existingDeployment.Spec.Template.Spec.Volumes)
		if err := r.Update(ctx, existingDeployment); err != nil {
			return false, fmt.Errorf("failed to update deployment: %w", err)
		}
		return false, nil // deployment updated, requeue to get fresh status
	}

	// reconcile service
	service := r.buildBrokerRouterService(mcpExt)
	if err := controllerutil.SetControllerReference(mcpExt, service, r.Scheme); err != nil {
		return false, fmt.Errorf("failed to set controller reference on service: %w", err)
	}

	existingService := &corev1.Service{}
	if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, client.ObjectKeyFromObject(service), existingService, labelManagedBy, labelManagedByValue); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Info("creating broker-router service", "namespace", mcpExt.Namespace)
			if err := r.Create(ctx, service); err != nil {
				return false, fmt.Errorf("failed to create service: %w", err)
			}
		} else {
			return false, fmt.Errorf("failed to get service: %w", err)
		}
	} else if needsUpdate, reason := serviceNeedsUpdate(service, existingService); needsUpdate {
		r.log.Info("updating broker-router service", "namespace", mcpExt.Namespace, "reason", reason)
		existingService.Spec.Ports = service.Spec.Ports
		existingService.Spec.Selector = service.Spec.Selector
		if err := r.Update(ctx, existingService); err != nil {
			return false, fmt.Errorf("failed to update service: %w", err)
		}
	}

	// reconcile gateway HTTPRoute (unless disabled by spec)
	if !mcpExt.HTTPRouteDisabled() {
		httpRoute := r.buildGatewayHTTPRoute(mcpExt, publicHost)
		if err := controllerutil.SetControllerReference(mcpExt, httpRoute, r.Scheme); err != nil {
			return false, fmt.Errorf("failed to set controller reference on httproute: %w", err)
		}

		existingHTTPRoute := &gatewayv1.HTTPRoute{}
		if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, client.ObjectKeyFromObject(httpRoute), existingHTTPRoute, labelHTTPRoute, labelHTTPRouteValue); err != nil {
			if apierrors.IsNotFound(err) {
				r.log.Info("creating gateway httproute", "namespace", mcpExt.Namespace)
				if err := r.Create(ctx, httpRoute); err != nil {
					return false, fmt.Errorf("failed to create httproute: %w", err)
				}
			} else {
				return false, fmt.Errorf("failed to get httproute: %w", err)
			}
		} else if needsUpdate, reason := httpRouteNeedsUpdate(httpRoute, existingHTTPRoute); needsUpdate {
			r.log.Info("updating gateway httproute", "namespace", mcpExt.Namespace, "reason", reason)
			existingHTTPRoute.Spec.ParentRefs = httpRoute.Spec.ParentRefs
			existingHTTPRoute.Spec.Hostnames = httpRoute.Spec.Hostnames
			existingHTTPRoute.Spec.Rules = httpRoute.Spec.Rules
			if err := r.Update(ctx, existingHTTPRoute); err != nil {
				return false, fmt.Errorf("failed to update httproute: %w", err)
			}
		}
	}

	// reconcile tokens HTTPRoute for URL elicitation (unless route management is disabled)
	if !mcpExt.HTTPRouteDisabled() {
		if err := r.reconcileTokensHTTPRoute(ctx, mcpExt, publicHost); err != nil {
			return false, err
		}
	}

	// check deployment readiness
	deploymentReady := existingDeployment.Status.ReadyReplicas > 0 &&
		existingDeployment.Status.ReadyReplicas == existingDeployment.Status.Replicas

	return deploymentReady, nil
}

// serviceNeedsUpdate checks if the service needs to be updated
// returns (needsUpdate, reason) where reason describes what changed
func serviceNeedsUpdate(desired, existing *corev1.Service) (bool, string) {
	if !equality.Semantic.DeepEqual(desired.Spec.Ports, existing.Spec.Ports) {
		return true, fmt.Sprintf("ports changed: %+v -> %+v", existing.Spec.Ports, desired.Spec.Ports)
	}
	if !equality.Semantic.DeepEqual(desired.Spec.Selector, existing.Spec.Selector) {
		return true, fmt.Sprintf("selector changed: %v -> %v", existing.Spec.Selector, desired.Spec.Selector)
	}
	return false, ""
}

// serviceAccountNeedsUpdate checks if the service account needs to be updated
// returns (needsUpdate, reason) where reason describes what changed
func serviceAccountNeedsUpdate(desired, existing *corev1.ServiceAccount) (bool, string) {
	if !equality.Semantic.DeepEqual(desired.AutomountServiceAccountToken, existing.AutomountServiceAccountToken) {
		return true, fmt.Sprintf("automountServiceAccountToken changed: %v -> %v",
			existing.AutomountServiceAccountToken, desired.AutomountServiceAccountToken)
	}
	return false, ""
}

// deploymentNeedsUpdate checks if the deployment needs to be updated
// returns (needsUpdate, reason) where reason describes what changed
func deploymentNeedsUpdate(desired, existing *appsv1.Deployment) (bool, string) {
	if len(desired.Spec.Template.Spec.Containers) == 0 || len(existing.Spec.Template.Spec.Containers) == 0 {
		return false, ""
	}
	desiredContainer := desired.Spec.Template.Spec.Containers[0]
	existingContainer := existing.Spec.Template.Spec.Containers[0]

	if desiredContainer.Image != existingContainer.Image {
		return true, fmt.Sprintf("image changed: %q -> %q", existingContainer.Image, desiredContainer.Image)
	}
	// only compare flags the controller manages; user-added flags are preserved
	desiredCmd := filterManagedFlags(desiredContainer.Command)
	existingCmd := filterManagedFlags(existingContainer.Command)
	if !equality.Semantic.DeepEqual(desiredCmd, existingCmd) {
		return true, fmt.Sprintf("command changed: %v -> %v", existingCmd, desiredCmd)
	}
	if !equality.Semantic.DeepEqual(desiredContainer.Ports, existingContainer.Ports) {
		return true, fmt.Sprintf("ports changed: %+v -> %+v", existingContainer.Ports, desiredContainer.Ports)
	}
	// only compare volumes/mounts the controller manages; user-added ones are preserved
	desiredMounts := filterManagedVolumeMounts(desiredContainer.VolumeMounts)
	existingMounts := filterManagedVolumeMounts(existingContainer.VolumeMounts)
	if !equality.Semantic.DeepEqual(desiredMounts, existingMounts) {
		return true, fmt.Sprintf("volumeMounts changed: %+v -> %+v", existingMounts, desiredMounts)
	}
	if !equality.Semantic.DeepEqual(desiredContainer.ReadinessProbe, existingContainer.ReadinessProbe) {
		return true, fmt.Sprintf("readinessProbe changed: %+v -> %+v", existingContainer.ReadinessProbe, desiredContainer.ReadinessProbe)
	}
	desiredVolumes := filterManagedVolumes(desired.Spec.Template.Spec.Volumes)
	existingVolumes := filterManagedVolumes(existing.Spec.Template.Spec.Volumes)
	if !equality.Semantic.DeepEqual(desiredVolumes, existingVolumes) {
		return true, fmt.Sprintf("volumes changed: %+v -> %+v", existingVolumes, desiredVolumes)
	}
	// only compare env vars the controller manages; user-added env vars are preserved
	desiredEnv := filterManagedEnvVars(desiredContainer.Env)
	existingEnv := filterManagedEnvVars(existingContainer.Env)
	if !equality.Semantic.DeepEqual(desiredEnv, existingEnv) {
		return true, fmt.Sprintf("env changed: %+v -> %+v", existingEnv, desiredEnv)
	}
	return false, ""
}

// commandEntry represents a single logical entry in a container command:
// either the binary name, a "--flag=value" token, or a "--flag value" pair
// spanning two tokens.
type commandEntry struct {
	tokens   []string
	flagName string
}

// extractFlagName extracts the flag name from a "--flag" or "--flag=value" token.
func extractFlagName(arg string) string {
	if idx := strings.Index(arg, "="); idx != -1 {
		return arg[:idx]
	}
	return arg
}

// isManagedFlag reports whether name (e.g. "--log-level") is a controller-managed flag.
func isManagedFlag(name string) bool {
	return slices.Contains(managedCommandFlags, name)
}

// parseCommandEntries splits a container command into logical entries,
// grouping "--flag value" split-form flags into a single entry with their
// value token.
func parseCommandEntries(command []string) []commandEntry {
	var entries []commandEntry
	for i := 0; i < len(command); i++ {
		arg := command[i]
		if !strings.HasPrefix(arg, "--") {
			entries = append(entries, commandEntry{tokens: []string{arg}})
			continue
		}
		name := extractFlagName(arg)
		if strings.Contains(arg, "=") {
			entries = append(entries, commandEntry{tokens: []string{arg}, flagName: name})
			continue
		}
		if i+1 < len(command) && !strings.HasPrefix(command[i+1], "--") {
			entries = append(entries, commandEntry{tokens: []string{arg, command[i+1]}, flagName: name})
			i++
			continue
		}
		entries = append(entries, commandEntry{tokens: []string{arg}, flagName: name})
	}
	return entries
}

// filterManagedFlags returns the binary name and the controller-managed flags
// (with their values) as a flat token slice.
func filterManagedFlags(command []string) []string {
	var out []string
	for _, entry := range parseCommandEntries(command) {
		if entry.flagName == "" || isManagedFlag(entry.flagName) {
			out = append(out, entry.tokens...)
		}
	}
	return out
}

// mergeCommand takes the desired command from the controller and the existing
// command from the deployment. It returns a merged command that preserves any
// user-added flags (including split "--flag value" entries) while updating
// controller-managed flags.
func mergeCommand(desired, existing []string) []string {
	var userFlags []string
	for _, entry := range parseCommandEntries(existing) {
		if entry.flagName == "" {
			continue
		}
		if !isManagedFlag(entry.flagName) {
			userFlags = append(userFlags, entry.tokens...)
		}
	}
	return slices.Concat(desired, userFlags)
}

// filterManagedEnvVars returns only env vars the controller manages.
func filterManagedEnvVars(envVars []corev1.EnvVar) []corev1.EnvVar {
	var out []corev1.EnvVar
	for _, ev := range envVars {
		if slices.Contains(managedEnvVarNames, ev.Name) {
			out = append(out, ev)
		}
	}
	return out
}

// mergeEnvVars takes the desired env vars from the controller and the existing
// env vars from the deployment. It returns a merged list that preserves any
// user-added env vars while updating controller-managed env vars.
func mergeEnvVars(desired, existing []corev1.EnvVar) []corev1.EnvVar {
	var userEnvVars []corev1.EnvVar
	for _, ev := range existing {
		if !slices.Contains(managedEnvVarNames, ev.Name) {
			userEnvVars = append(userEnvVars, ev)
		}
	}
	return slices.Concat(desired, userEnvVars)
}

// filterManagedVolumes returns only volumes the controller manages.
func filterManagedVolumes(volumes []corev1.Volume) []corev1.Volume {
	var out []corev1.Volume
	for _, v := range volumes {
		if slices.Contains(managedVolumeNames, v.Name) {
			out = append(out, v)
		}
	}
	return out
}

// mergeVolumes preserves user-added volumes while updating controller-managed ones.
func mergeVolumes(desired, existing []corev1.Volume) []corev1.Volume {
	var userVolumes []corev1.Volume
	for _, v := range existing {
		if !slices.Contains(managedVolumeNames, v.Name) {
			userVolumes = append(userVolumes, v)
		}
	}
	return slices.Concat(desired, userVolumes)
}

// filterManagedVolumeMounts returns only volume mounts the controller manages.
func filterManagedVolumeMounts(mounts []corev1.VolumeMount) []corev1.VolumeMount {
	var out []corev1.VolumeMount
	for _, m := range mounts {
		if slices.Contains(managedVolumeNames, m.Name) {
			out = append(out, m)
		}
	}
	return out
}

// mergeVolumeMounts preserves user-added volume mounts while updating controller-managed ones.
func mergeVolumeMounts(desired, existing []corev1.VolumeMount) []corev1.VolumeMount {
	var userMounts []corev1.VolumeMount
	for _, m := range existing {
		if !slices.Contains(managedVolumeNames, m.Name) {
			userMounts = append(userMounts, m)
		}
	}
	return slices.Concat(desired, userMounts)
}

func (r *MCPGatewayExtensionReconciler) buildGatewayHTTPRoute(mcpExt *mcpv1.MCPGatewayExtension, publicHost string) *gatewayv1.HTTPRoute {
	labels := brokerRouterLabels()
	labels[labelHTTPRoute] = labelHTTPRouteValue
	pathType := gatewayv1.PathMatchPathPrefix
	mcpPath := "/mcp"
	wellKnownPath := "/.well-known/oauth-protected-resource"
	statusPath := "/status"
	port := gatewayv1.PortNumber(brokerHTTPPort)
	gatewayNamespace := gatewayv1.Namespace(mcpExt.Spec.TargetRef.Namespace)
	sectionName := gatewayv1.SectionName(mcpExt.Spec.TargetRef.SectionName)

	stripRouterHeaders := []gatewayv1.HTTPRouteFilter{
		{
			Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier,
			RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{
				Remove: []string{"mcp-init-host", "router-key"},
			},
		},
	}

	// set Group, Kind, and Weight explicitly to match API server defaults,
	// otherwise DeepEqual sees nil vs defaulted values on every reconcile
	weight := int32(1)
	backendRefs := []gatewayv1.HTTPBackendRef{
		{
			BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{
					Group: ptr.To(gatewayv1.Group("")),
					Kind:  ptr.To(gatewayv1.Kind("Service")),
					Name:  gatewayv1.ObjectName(brokerRouterName),
					Port:  &port,
				},
				Weight: &weight,
			},
		},
	}

	var mcpRuleName, wellKnownRuleName, statusRuleName *gatewayv1.SectionName
	if r.supportsRuleNames {
		mcpRuleName = ptr.To(gatewayv1.SectionName("mcp"))
		wellKnownRuleName = ptr.To(gatewayv1.SectionName("well-known"))
		statusRuleName = ptr.To(gatewayv1.SectionName("status"))
	}

	rules := []gatewayv1.HTTPRouteRule{
		{
			Name: mcpRuleName,
			Matches: []gatewayv1.HTTPRouteMatch{
				{
					Path: &gatewayv1.HTTPPathMatch{
						Type:  &pathType,
						Value: &mcpPath,
					},
				},
			},
			Filters:     stripRouterHeaders,
			BackendRefs: backendRefs,
		},
		{
			Name: wellKnownRuleName,
			Matches: []gatewayv1.HTTPRouteMatch{
				{
					Path: &gatewayv1.HTTPPathMatch{
						Type:  &pathType,
						Value: &wellKnownPath,
					},
				},
			},
			BackendRefs: backendRefs,
		},
		{
			Name: statusRuleName,
			Matches: []gatewayv1.HTTPRouteMatch{
				{
					Path: &gatewayv1.HTTPPathMatch{
						Type:  &pathType,
						Value: &statusPath,
					},
				},
			},
			BackendRefs: backendRefs,
		},
	}

	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayHTTPRouteName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Group:       ptr.To(gatewayv1.Group("gateway.networking.k8s.io")),
						Kind:        ptr.To(gatewayv1.Kind("Gateway")),
						Name:        gatewayv1.ObjectName(mcpExt.Spec.TargetRef.Name),
						Namespace:   &gatewayNamespace,
						SectionName: &sectionName,
					},
				},
			},
			Hostnames: []gatewayv1.Hostname{
				gatewayv1.Hostname(publicHost),
			},
			Rules: rules,
		},
	}
}

// httpRouteNeedsUpdate checks if the HTTPRoute needs to be updated
func httpRouteNeedsUpdate(desired, existing *gatewayv1.HTTPRoute) (bool, string) {
	if !equality.Semantic.DeepEqual(desired.Spec.ParentRefs, existing.Spec.ParentRefs) {
		return true, "parentRefs changed"
	}
	if !equality.Semantic.DeepEqual(desired.Spec.Hostnames, existing.Spec.Hostnames) {
		return true, fmt.Sprintf("hostnames changed: %v -> %v", existing.Spec.Hostnames, desired.Spec.Hostnames)
	}
	if !equality.Semantic.DeepEqual(desired.Spec.Rules, existing.Spec.Rules) {
		return true, "rules changed"
	}
	return false, ""
}

func (r *MCPGatewayExtensionReconciler) buildTokensHTTPRoute(mcpExt *mcpv1.MCPGatewayExtension, publicHost string) *gatewayv1.HTTPRoute {
	labels := brokerRouterLabels()
	labels[labelHTTPRoute] = labelHTTPRouteValue
	pathType := gatewayv1.PathMatchPathPrefix
	tokensPath := "/tokens"
	port := gatewayv1.PortNumber(brokerHTTPPort)
	gatewayNamespace := gatewayv1.Namespace(mcpExt.Spec.TargetRef.Namespace)
	sectionName := gatewayv1.SectionName(mcpExt.Spec.TargetRef.SectionName)

	var tokensRuleName *gatewayv1.SectionName
	if r.supportsRuleNames {
		tokensRuleName = ptr.To(gatewayv1.SectionName("tokens"))
	}

	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tokensHTTPRouteName,
			Namespace: mcpExt.Namespace,
			Labels:    labels,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Group:       ptr.To(gatewayv1.Group("gateway.networking.k8s.io")),
						Kind:        ptr.To(gatewayv1.Kind("Gateway")),
						Name:        gatewayv1.ObjectName(mcpExt.Spec.TargetRef.Name),
						Namespace:   &gatewayNamespace,
						SectionName: &sectionName,
					},
				},
			},
			Hostnames: []gatewayv1.Hostname{
				gatewayv1.Hostname(publicHost),
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Name: tokensRuleName,
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &tokensPath,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: ptr.To(gatewayv1.Group("")),
									Kind:  ptr.To(gatewayv1.Kind("Service")),
									Name:  gatewayv1.ObjectName(brokerRouterName),
									Port:  &port,
								},
								Weight: ptr.To(int32(1)),
							},
						},
					},
				},
			},
		},
	}
}

func (r *MCPGatewayExtensionReconciler) reconcileTokensHTTPRoute(ctx context.Context, mcpExt *mcpv1.MCPGatewayExtension, publicHost string) error {
	key := client.ObjectKey{Name: tokensHTTPRouteName, Namespace: mcpExt.Namespace}
	existing := &gatewayv1.HTTPRoute{}
	exists := true
	if err := getResourceWithLabel(ctx, r.Client, r.DirectAPIReader, key, existing, labelHTTPRoute, labelHTTPRouteValue); err != nil {
		if apierrors.IsNotFound(err) {
			exists = false
		} else {
			return fmt.Errorf("failed to get tokens httproute: %w", err)
		}
	}

	urlElicitationEnabled := mcpExt.Spec.URLElicitation == mcpv1.URLElicitationEnabled
	if !urlElicitationEnabled {
		if exists {
			r.log.Info("deleting tokens httproute (url elicitation disabled)", "namespace", mcpExt.Namespace)
			if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete tokens httproute: %w", err)
			}
		}
		return nil
	}

	desired := r.buildTokensHTTPRoute(mcpExt, publicHost)
	if err := controllerutil.SetControllerReference(mcpExt, desired, r.Scheme); err != nil {
		return fmt.Errorf("failed to set controller reference on tokens httproute: %w", err)
	}

	if !exists {
		r.log.Info("creating tokens httproute", "namespace", mcpExt.Namespace)
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("failed to create tokens httproute: %w", err)
		}
		return nil
	}

	if needsUpdate, reason := httpRouteNeedsUpdate(desired, existing); needsUpdate {
		r.log.Info("updating tokens httproute", "namespace", mcpExt.Namespace, "reason", reason)
		existing.Spec.ParentRefs = desired.Spec.ParentRefs
		existing.Spec.Hostnames = desired.Spec.Hostnames
		existing.Spec.Rules = desired.Spec.Rules
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("failed to update tokens httproute: %w", err)
		}
	}
	return nil
}
