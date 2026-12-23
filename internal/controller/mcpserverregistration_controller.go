package controller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// MCPControllerName identifies the RouteParentStatus entries this controller owns.
	// Gateway API namespaces parent status by (parentRef, controllerName).
	MCPControllerName gatewayv1.GatewayController = "mcp.kuadrant.io/mcp-gateway"

	programmedConditionType = "Programmed"

	// ManagedSecretLabel is the required label for secrets the controller watches (credentials, session store).
	// Only secrets with this label are cached by the informer.
	ManagedSecretLabel = "mcp.kuadrant.io/secret" //nolint:gosec // not a credential, just a label name
	// ManagedSecretValue is the required value for the managed secret label
	ManagedSecretValue = "true"
	// maxCACertSize is the maximum allowed size for CA certificate PEM data (64 KiB)
	// single CA cert; see maxCACertBundleSize for multi-cert bundles
	maxCACertSize = 64 * 1024
	// oauth2ClientIDKey and oauth2ClientSecretKey are the fixed keys read from the secret
	// referenced by oauth2ClientCredentials.secretRef
	oauth2ClientIDKey     = "clientID"
	oauth2ClientSecretKey = "clientSecret"
	// HTTPRouteIndex used to find MCPServerRegistrations
	HTTPRouteIndex = "spec.targetRef.httproute"
	// ProgrammedHTTPRouteIndex used to find programmed httproutes
	ProgrammedHTTPRouteIndex = "status.hasProgrammedCondition"
	// PrefixIndex used to find MCPServerRegistrations sharing a prefix, for conflict detection
	PrefixIndex = "spec.prefix"

	// conditionReasonReady is the reason used when the MCPServerRegistration is ready
	conditionReasonReady = "Ready"
	// conditionReasonNotReady is the reason used when the MCPServerRegistration is not ready
	conditionReasonNotReady = "NotReady"
	// conditionReasonDisabled is the reason used when the MCPServerRegistration is disabled
	conditionReasonDisabled = "Disabled"
	// conditionReasonPrefixConflict is the reason used when another active MCPServerRegistration
	// feeding the same MCPGatewayExtension already uses this prefix
	conditionReasonPrefixConflict = "PrefixConflict"
	// conditionReasonGatewayGuardrailsNotConfigured is used when the gateway
	// can't enforce the rails this registration requires
	conditionReasonGatewayGuardrailsNotConfigured = "GatewayGuardrailsNotConfigured"

	// ManagedGuardrailsAnnotation is the annotation for the guardrails config IDs
	ManagedGuardrailsAnnotation     = "mcp.kuadrant.io/guardrails-config-ids"
	disableHTTPRouteCacheAnnotation = "mcp.kuadrant.io/disable-httproute-cache"
	httpRouteLabelAddedAnnotation   = "mcp.kuadrant.io/httproute-label-added"

	// LegacyToolsMaxAgeAnnotation overrides the broker's --legacy-tools-max-age
	// for this server, as a Go duration such as "10m"
	LegacyToolsMaxAgeAnnotation = "mcp.kuadrant.io/legacy-tools-max-age"

	// guardrailsNotAppliedRequeueTime polls for the gateway config write, which
	// may land without an MCPGatewayExtension change event
	guardrailsNotAppliedRequeueTime = 10 * time.Second
	// guardrailsUnresolvedRequeueTime polls for the gateway config write, which
	// may land without an MCPGatewayExtension change event
	guardrailsUnresolvedRequeueTime = 10 * time.Second
	httpRouteRequeueTime            = 30 * time.Second
)

var errGatewayGuardrailsUnresolved = errors.New("guardrails configuration not yet resolved")

// ServerInfo holds server information
type ServerInfo struct {
	ID                 string
	Endpoint           string
	Hostname           string
	Prefix             string
	HTTPRouteName      string
	HTTPRouteNamespace string
	Credential         string
}

// MCPServerConfigReaderWriter adds and removes MCPServers to the config
type MCPServerConfigReaderWriter interface {
	UpsertMCPServer(ctx context.Context, server config.MCPServer, namespaceName types.NamespacedName) error
	// RemoveMCPServer removes a server from config secrets outside keepNamespaces
	RemoveMCPServer(ctx context.Context, serverName string, keepNamespaces ...string) error
	// GatewayGuardrailsResolved reports whether gateway-level guardrails have
	// been written to the config secret
	GatewayGuardrailsResolved(ctx context.Context, namespaceName types.NamespacedName) (bool, error)
}

// MCPReconciler reconciles both MCPServerRegistration and MCPVirtualServer resources
type MCPReconciler struct {
	client.Client
	Scheme                *runtime.Scheme
	DirectAPIReader       client.Reader // uncached reader
	ConfigReaderWriter    MCPServerConfigReaderWriter
	MCPExtFinderValidator MCPGatewayExtensionFinderValidator
}

// +kubebuilder:rbac:groups=mcp.kuadrant.io,resources=mcpserverregistrations,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=mcp.kuadrant.io,resources=mcpserverregistrations/status,verbs=get;update
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get

// Reconcile reconciles both MCPServerRegistration and MCPVirtualServer resources
func (r *MCPReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := logf.FromContext(ctx).WithValues("resource", "mcpserverregistration")
	logger.V(1).Info("Reconciling", "mcpregistrationname", req.Name, "namespace", req.Namespace)

	mcpsr := &mcpv1.MCPServerRegistration{}
	if err := r.Get(ctx, req.NamespacedName, mcpsr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	logger.V(1).Info("found", "mcpregistrationname", mcpsr.Name, "namespace", mcpsr.Namespace)

	// handle deletion
	if !mcpsr.DeletionTimestamp.IsZero() {
		logger.Info("deleting", "mcpregistrationname", mcpsr.Name, "namespace", mcpsr.Namespace)
		if controllerutil.ContainsFinalizer(mcpsr, mcpGatewayFinalizer) {
			if err := r.ConfigReaderWriter.RemoveMCPServer(ctx, mcpServerName(mcpsr)); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.releaseHTTPRouteStatus(ctx, mcpsr); err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}
				return ctrl.Result{}, fmt.Errorf("failed to update HTTPRoute status during deletion: %w", err)
			}
			if err := r.releaseUnusedHTTPRoutes(ctx, mcpsr.Namespace); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to release unused HTTPRoutes: %w", err)
			}
			controllerutil.RemoveFinalizer(mcpsr, mcpGatewayFinalizer)
			if err := r.Update(ctx, mcpsr); err != nil {
				if apierrors.IsConflict(err) {
					logger.V(1).Info("conflict err requeuing to retry")
					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	// add finalizer if not present
	if !controllerutil.ContainsFinalizer(mcpsr, mcpGatewayFinalizer) {
		logger.V(1).Info("no finalizer adding", "mcpregistrationname", mcpsr.Name)
		if controllerutil.AddFinalizer(mcpsr, mcpGatewayFinalizer) {
			if err := r.Update(ctx, mcpsr); err != nil {
				if apierrors.IsConflict(err) {
					logger.V(1).Info("conflict err requeuing to retry")
					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}
				return ctrl.Result{}, err
			}
			logger.V(1).Info("finalizer added", "mcpregistrationname", mcpsr.Name)
			return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
		}
	}
	logger.V(1).Info("main reconcile logic starting for", "mcpregistrationname", mcpsr.Name)

	skipRouteLabel := mcpsr.Annotations[disableHTTPRouteCacheAnnotation] == "true"
	pollRoute := ctrl.Result{}
	if skipRouteLabel {
		pollRoute.RequeueAfter = httpRouteRequeueTime
	}
	// get the HTTPRoute and gateway(s) this MCPServerRegistration targets
	targetRoute, err := r.getTargetHTTPRoute(ctx, mcpsr)
	if err != nil {
		if apierrors.IsNotFound(err) && !hasUnpublishedSpecChange(mcpsr) {
			if err := r.ConfigReaderWriter.RemoveMCPServer(ctx, mcpServerName(mcpsr)); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, err.Error()); err != nil {
			if apierrors.IsConflict(err) {
				// don't log these as they are just noise
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: httpRouteRequeueTime}, nil
		}
		return ctrl.Result{}, fmt.Errorf("reconcile failed %w", err)
	}
	if value, hasLabel := targetRoute.Labels[labelHTTPRoute]; !skipRouteLabel && value != labelHTTPRouteValue {
		patch := client.MergeFromWithOptions(targetRoute.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if targetRoute.Labels == nil {
			targetRoute.Labels = make(map[string]string)
		}
		targetRoute.Labels[labelHTTPRoute] = labelHTTPRouteValue
		if !hasLabel {
			if targetRoute.Annotations == nil {
				targetRoute.Annotations = make(map[string]string)
			}
			targetRoute.Annotations[httpRouteLabelAddedAnnotation] = "true"
		}
		if err := r.Patch(ctx, targetRoute, patch); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			// an unlabeled route sends no events, so poll it rather than skip the checks below
			logger.Error(err, "failed to label target HTTPRoute, polling it instead", "route", targetRoute.Name)
			pollRoute.RequeueAfter = httpRouteRequeueTime
		}
	}
	logger.V(1).Info("target route found ", "mcpregistrationname", targetRoute.Name)

	// find gateways that have accepted the httproute
	validGateways, missingGateway, err := r.findValidGatewaysForMCPServer(ctx, targetRoute)
	if err != nil {
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, err.Error()); err != nil {
			if apierrors.IsConflict(err) {
				// don't log these as they are just noise
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		return ctrl.Result{}, fmt.Errorf("reconcile failed %w", err)
	}

	if missingGateway {
		pollRoute.RequeueAfter = httpRouteRequeueTime
	}

	// wait for a Gateway to accept the route
	if len(validGateways) == 0 {
		if err := r.withdrawPublishedConfig(ctx, mcpsr); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, "no valid gateways for httproute"); err != nil {
			if apierrors.IsConflict(err) {
				// don't log these as they are just noise
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		return pollRoute, nil
	}
	logger.V(1).Info("valid gateways discovered ", "total", len(validGateways), "mcpregistrationname", mcpsr.Name)
	// check for valid MCPGatewayExtension
	validNamespaces := []string{}
	var validExts []*mcpv1.MCPGatewayExtension
	var mcpParentRefs []gatewayv1.ParentReference
	hasExts := false
	for _, vg := range validGateways {
		mcpGatewayExtensions, err := r.MCPExtFinderValidator.FindValidMCPGatewayExtsForGateway(ctx, vg)
		if err != nil {
			logger.Error(err, "failed to find valid mcpgatewayextension ", "gateway", vg, "mcpserverregistration", mcpsr)
			if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, err.Error()); err != nil {
				if apierrors.IsConflict(err) {
					// don't log these as they are just noise
					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}
				return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed %w", err)
		}
		if len(mcpGatewayExtensions) == 0 {
			// other gateways that accepted the route may still have an extension
			continue
		}
		hasExts = true
		for _, vext := range mcpGatewayExtensions {
			// only include extensions whose listener matches the HTTPRoute
			attached := listenerParentRefs(targetRoute, vg, vext)
			if len(attached) == 0 {
				logger.V(1).Info("skipping mcpgatewayextension: httproute does not attach to targeted listener",
					"extension", vext.Name, "namespace", vext.Namespace, "sectionName", vext.Spec.TargetRef.SectionName)
				continue
			}
			validNamespaces = append(validNamespaces, vext.Namespace)
			validExts = append(validExts, vext)
			mcpParentRefs = append(mcpParentRefs, attached...)
		}
	}

	if !hasExts {
		// this is not an error so we are going to exit
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, "no valid mcpgatewayextensions configured"); err != nil {
			if apierrors.IsConflict(err) {
				// don't log these as they are just noise
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, err
		}
		return pollRoute, nil
	}

	if len(validNamespaces) == 0 {
		if err := r.withdrawPublishedConfig(ctx, mcpsr); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, "no matching mcpgatewayextensions for attached listener"); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		return pollRoute, nil
	}
	if err := r.checkPrefixConflict(ctx, mcpsr, validNamespaces); err != nil {
		if errors.Is(err, errPrefixConflict) {
			if err := r.withdrawPublishedConfig(ctx, mcpsr); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.setNotReady(ctx, mcpsr, conditionReasonPrefixConflict, err.Error()); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		return pollRoute, nil
	}

	if err := requireGatewayGuardrails(validExts, parseGuardrailsConfigIDs(mcpsr.Annotations)); err != nil {
		return r.rejectForGuardrails(ctx, mcpsr, err, pollRoute)
	}
	if err := r.requireResolvedGatewayGuardrails(ctx, validExts); err != nil {
		if errors.Is(err, errGatewayGuardrailsUnresolved) {
			return r.rejectForGuardrails(ctx, mcpsr, err, ctrl.Result{RequeueAfter: guardrailsUnresolvedRequeueTime})
		}
		return ctrl.Result{}, err
	}

	mcpServerconfig, err := r.buildMCPServerConfig(ctx, targetRoute, mcpsr)
	if err != nil {
		if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, err.Error()); err != nil {
			if apierrors.IsConflict(err) {
				// don't log these as they are just noise
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
		return reconcile.Result{}, fmt.Errorf("failed to reconcile %s %w", mcpsr.Name, err)
	}
	for _, configNs := range validNamespaces {
		if err := r.ConfigReaderWriter.UpsertMCPServer(ctx, *mcpServerconfig, config.NamespaceName(configNs)); err != nil {
			if errors.Is(err, config.ErrGatewayGuardrailsNotApplied) {
				return r.rejectForGuardrails(ctx, mcpsr, err, ctrl.Result{RequeueAfter: guardrailsNotAppliedRequeueTime})
			}
			if err := r.setNotReady(ctx, mcpsr, conditionReasonNotReady, err.Error()); err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
				}
				return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
			}
			return reconcile.Result{}, fmt.Errorf("failed to reconcile %s %w", mcpsr.Name, err)
		}
	}

	pruneErr := r.ConfigReaderWriter.RemoveMCPServer(ctx, mcpServerName(mcpsr), validNamespaces...)
	if hasUnpublishedSpecChange(mcpsr) {
		if pruneErr != nil {
			return ctrl.Result{}, pruneErr
		}
		if err := r.releaseUnusedHTTPRoutes(ctx, mcpsr.Namespace); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to release unused HTTPRoutes: %w", err)
		}
	}

	// config written, set status to ready
	if mcpsr.Spec.State == mcpv1.ServerStateDisabled {
		if err := r.updateStatus(ctx, mcpsr, false, conditionReasonDisabled, "server is disabled"); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
	} else {
		if err := r.updateStatus(ctx, mcpsr, true, conditionReasonReady, "config written successfully"); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
		}
	}

	if err := r.updateHTTPRouteStatus(ctx, mcpsr, mcpParentRefs); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
		}
		return ctrl.Result{}, fmt.Errorf("reconcile failed: HTTPRoute status update failed %w", err)
	}
	if pruneErr != nil {
		return ctrl.Result{}, pruneErr
	}

	return pollRoute, nil
}

// TODO: share this format with the broker package
func mcpServerName(mcp *mcpv1.MCPServerRegistration) string {
	return fmt.Sprintf(
		"%s/%s",
		mcp.Namespace,
		mcp.Name,
	)
}

func (r *MCPReconciler) withdrawPublishedConfig(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) error {
	if !holdsHTTPRoute(mcpsr) || hasUnpublishedSpecChange(mcpsr) {
		return nil
	}
	return r.ConfigReaderWriter.RemoveMCPServer(ctx, mcpServerName(mcpsr))
}

func hasUnpublishedSpecChange(mcpsr *mcpv1.MCPServerRegistration) bool {
	// The initial spec cannot have left config for an earlier target.
	if mcpsr.Generation <= 1 {
		return false
	}
	ready := meta.FindStatusCondition(mcpsr.Status.Conditions, "Ready")
	return ready == nil || ready.ObservedGeneration != mcpsr.Generation || !holdsHTTPRoute(mcpsr)
}

// rejectForGuardrails withdraws the server from every config and marks the
// registration GatewayGuardrailsNotConfigured, returning result on success.
func (r *MCPReconciler) rejectForGuardrails(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration, cause error, result ctrl.Result) (ctrl.Result, error) {
	if err := r.ConfigReaderWriter.RemoveMCPServer(ctx, mcpServerName(mcpsr)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.setNotReady(ctx, mcpsr, conditionReasonGatewayGuardrailsNotConfigured, cause.Error()); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
		}
		return ctrl.Result{}, fmt.Errorf("reconcile failed: status update failed %w", err)
	}
	return result, nil
}

// requireResolvedGatewayGuardrails returns errGatewayGuardrailsUnresolved when
// an extension sets guardrails-ref but its config has no resolved gateway
// guardrails, e.g. because an earlier extension validation failed before
// WriteGatewayConfig. Without this, servers would be published unchecked.
func (r *MCPReconciler) requireResolvedGatewayGuardrails(ctx context.Context, exts []*mcpv1.MCPGatewayExtension) error {
	for _, ext := range exts {
		if ext.Annotations[labelGuardrailsReference] == "" {
			continue
		}
		resolved, err := r.ConfigReaderWriter.GatewayGuardrailsResolved(ctx, config.NamespaceName(ext.Namespace))
		if err != nil {
			return err
		}
		if !resolved {
			return fmt.Errorf("MCPGatewayExtension %s/%s: %w", ext.Namespace, ext.Name, errGatewayGuardrailsUnresolved)
		}
	}
	return nil
}

// parseGuardrailsConfigIDs splits ManagedGuardrailsAnnotation into trimmed,
// non-empty config IDs. Returns nil when unset and a non-nil empty slice when
// set but containing no usable IDs.
func parseGuardrailsConfigIDs(annotations map[string]string) []string {
	raw, ok := annotations[ManagedGuardrailsAnnotation]
	if !ok {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseLegacyToolsMaxAge returns LegacyToolsMaxAgeAnnotation as a normalized
// duration, or "" when unset. An invalid or non-positive value returns an
// error and "", so the broker default applies.
func parseLegacyToolsMaxAge(annotations map[string]string) (string, error) {
	raw, ok := annotations[LegacyToolsMaxAgeAnnotation]
	if !ok {
		return "", nil
	}
	maxAge, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid %s annotation %q: %w", LegacyToolsMaxAgeAnnotation, raw, err)
	}
	if maxAge <= 0 {
		return "", fmt.Errorf("invalid %s annotation %q: must be positive", LegacyToolsMaxAgeAnnotation, raw)
	}
	return maxAge.String(), nil
}

// requireGatewayGuardrails fails closed when the gateway can't run the rails
// this registration needs: an unresolved guardrails secret evicts everything
// on that gateway; per-server IDs additionally require guardrails-ref, since
// they only extend a gateway-level policy. Checks the dedicated
// GuardrailsResolved condition rather than Ready, since Ready can be false
// for reasons unrelated to guardrails (a bad CA bundle, trusted headers
// secret, etc.) that must not block a registration that only depends on
// guardrails being resolved.
func requireGatewayGuardrails(exts []*mcpv1.MCPGatewayExtension, perServerIDs []string) error {
	if perServerIDs != nil && len(perServerIDs) == 0 {
		return fmt.Errorf("%s annotation contains no config IDs", ManagedGuardrailsAnnotation)
	}
	for _, ext := range exts {
		if cond := meta.FindStatusCondition(ext.Status.Conditions, mcpv1.ConditionTypeGuardrailsResolved); cond != nil &&
			cond.Status == metav1.ConditionFalse {
			return fmt.Errorf("MCPGatewayExtension %s/%s guardrails unresolved: %s",
				ext.Namespace, ext.Name, cond.Message)
		}
		if len(perServerIDs) > 0 && ext.Annotations[labelGuardrailsReference] == "" {
			return fmt.Errorf("MCPGatewayExtension %s/%s has no %s annotation required by %s",
				ext.Namespace, ext.Name, labelGuardrailsReference, ManagedGuardrailsAnnotation)
		}
	}
	return nil
}

// mcpServerRegistrationPredicate reconciles on generation changes plus the
// guardrails and legacy-tools-max-age annotations, which don't bump generation.
func mcpServerRegistrationPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return true
			}
			oldAnnotations, newAnnotations := e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()
			for _, key := range [...]string{ManagedGuardrailsAnnotation, disableHTTPRouteCacheAnnotation, LegacyToolsMaxAgeAnnotation} {
				oldValue, oldOK := oldAnnotations[key]
				newValue, newOK := newAnnotations[key]
				if oldOK != newOK || oldValue != newValue {
					return true
				}
			}
			return false
		},
	}
}

// findValidGatewaysForMCPServer returns the route's accepted Gateways and reports
// whether any of those parents could not be found.
func (r *MCPReconciler) findValidGatewaysForMCPServer(ctx context.Context, targetHTTPRoute *gatewayv1.HTTPRoute) ([]*gatewayv1.Gateway, bool, error) {
	logger := logf.FromContext(ctx).WithName("findValidGatewaysForMCPServer")
	var validGateways = []*gatewayv1.Gateway{}
	var missingGateway bool
	if len(targetHTTPRoute.Status.Parents) > 0 {
		// lets fetch the parents that are valid
		for _, parent := range targetHTTPRoute.Status.Parents {
			acceptedCond := meta.FindStatusCondition(parent.Conditions, string(gatewayv1.GatewayConditionAccepted))
			if acceptedCond != nil && acceptedCond.Status == metav1.ConditionTrue {
				pr := parent.ParentRef.DeepCopy()
				if pr.Namespace == nil {
					pr.Namespace = ptr.To(gatewayv1.Namespace(targetHTTPRoute.Namespace))
				}
				pg, err := r.getTargetGatewaysFromParentRef(ctx, pr)
				if err != nil {
					if apierrors.IsNotFound(err) {
						missingGateway = true
						logger.V(1).Info("parent Gateway not found", "gateway", pr.Name, "namespace", *pr.Namespace)
						continue
					}
					//unexpected error
					return nil, false, fmt.Errorf("unexpected error getting gateway from httproute %w", err)
				}
				// as this httproute was accepted by the gateway lets add it valid gateways
				validGateways = append(validGateways, pg)
			}
		}
	}
	return validGateways, missingGateway, nil
}

func (r *MCPReconciler) getTargetHTTPRoute(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) (*gatewayv1.HTTPRoute, error) {
	namespaceName := types.NamespacedName{Namespace: mcpsr.Namespace, Name: mcpsr.Spec.TargetRef.Name}
	logger := logf.FromContext(ctx).WithValues("method", "getTargetHTTPRoute")
	logger.V(1).Info("httproute target ", "namespacename ", namespaceName)
	targetRoute := &gatewayv1.HTTPRoute{}
	if err := getResourceFromCacheOrAPI(ctx, r.Client, r.DirectAPIReader, namespaceName, targetRoute); err != nil {
		return nil, fmt.Errorf("failed to get targeted httproute %w", err)
	}
	return targetRoute, nil

}

func (r *MCPReconciler) getTargetGatewaysFromParentRef(ctx context.Context, parent *gatewayv1.ParentReference) (*gatewayv1.Gateway, error) {
	namespaceName := types.NamespacedName{Namespace: string(*parent.Namespace), Name: string(parent.Name)}
	g := &gatewayv1.Gateway{}
	if err := r.DirectAPIReader.Get(ctx, namespaceName, g); err != nil {
		return nil, fmt.Errorf("failed to get parent gateway for httproute: %w", err)
	}
	return g, nil
}

// resolveValidNamespaces resolves the set of MCPGatewayExtension namespaces mcpsr's
// config would be written into: its target HTTPRoute's accepted parent gateways,
// filtered to extensions whose listener the route actually attaches to. Returns nil
// on any resolution failure rather than an error - callers needing config-writing to
// succeed already surface those failures separately in Reconcile; this is also used
// for conflict detection on sibling registrations, where an unresolvable sibling
// simply can't conflict with anything yet.
func (r *MCPReconciler) resolveValidNamespaces(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) []string {
	targetRoute, err := r.getTargetHTTPRoute(ctx, mcpsr)
	if err != nil {
		return nil
	}
	validGateways, _, err := r.findValidGatewaysForMCPServer(ctx, targetRoute)
	if err != nil {
		return nil
	}
	var validNamespaces []string
	for _, vg := range validGateways {
		mcpGatewayExtensions, err := r.MCPExtFinderValidator.FindValidMCPGatewayExtsForGateway(ctx, vg)
		if err != nil {
			continue
		}
		for _, vext := range mcpGatewayExtensions {
			if !httpRouteAttachesToListener(targetRoute, vg, vext) {
				continue
			}
			validNamespaces = append(validNamespaces, vext.Namespace)
		}
	}
	return validNamespaces
}

var errPrefixConflict = errors.New("conflict")

// checkPrefixConflict checks whether mcpsr's prefix exactly duplicates another active
// MCPServerRegistration's prefix within any MCPGatewayExtension namespace mcpsr's own
// config would be written into (validNamespaces). Two registrations whose configs never
// reach the same broker/router instance can't actually collide - a single Gateway can
// host multiple independent extensions, each with its own broker and its own federated
// server list - so this only compares against siblings sharing at least one such
// namespace, not every registration cluster-wide. The oldest (by creation timestamp)
// registration wins, matching checkNamespaceConflict/checkListenerConflict in
// mcpgatewayextension_controller.go. Substring-prefix collisions are not handled here;
// see the design doc's Longest-prefix match section for why.
func (r *MCPReconciler) checkPrefixConflict(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration, validNamespaces []string) error {
	if mcpsr.Spec.Prefix == "" || len(validNamespaces) == 0 {
		return nil
	}

	ownNamespaces := make(map[string]bool, len(validNamespaces))
	for _, ns := range validNamespaces {
		ownNamespaces[ns] = true
	}

	siblings := &mcpv1.MCPServerRegistrationList{}
	if err := r.List(ctx, siblings, client.MatchingFields{PrefixIndex: mcpsr.Spec.Prefix}); err != nil {
		return fmt.Errorf("failed to list registrations for prefix conflict check: %w", err)
	}

	for i := range siblings.Items {
		sibling := &siblings.Items[i]
		if sibling.GetUID() == mcpsr.GetUID() || sibling.DeletionTimestamp != nil {
			continue
		}

		overlaps := false
		for _, ns := range r.resolveValidNamespaces(ctx, sibling) {
			if ownNamespaces[ns] {
				overlaps = true
				break
			}
		}
		if !overlaps {
			continue
		}

		oldest := findOldestMCPServerRegistration([]mcpv1.MCPServerRegistration{*mcpsr, *sibling})
		if oldest.GetUID() != mcpsr.GetUID() {
			return fmt.Errorf("%w: prefix %q is already used by MCPServerRegistration %s/%s in the same MCPGatewayExtension",
				errPrefixConflict, mcpsr.Spec.Prefix, sibling.Namespace, sibling.Name)
		}
	}

	return nil
}

func findOldestMCPServerRegistration(regs []mcpv1.MCPServerRegistration) *mcpv1.MCPServerRegistration {
	oldest := &regs[0]
	for i := 1; i < len(regs); i++ {
		if isOlderMCPServerRegistration(&regs[i], oldest) {
			oldest = &regs[i]
		}
	}
	return oldest
}

// isOlderMCPServerRegistration reports whether a should be treated as older than b.
// CreationTimestamp only has second granularity, so two registrations created within
// the same second compare equal there; breaking the tie on UID keeps the result
// symmetric - both registrations agree on the same winner regardless of which one is
// reconciling and therefore at index 0 of the comparison slice. Without this, an
// index-0-wins tie-break (as in findOldestExtension) lets both sides see themselves
// as oldest, so both a conflicting pair reconciled within the same second could reach
// Ready.
func isOlderMCPServerRegistration(a, b *mcpv1.MCPServerRegistration) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.UID < b.UID
}

func (r *MCPReconciler) buildMCPServerConfig(ctx context.Context, targetRoute *gatewayv1.HTTPRoute, mcpsr *mcpv1.MCPServerRegistration) (*config.MCPServer, error) {
	if mcpsr.DeletionTimestamp != nil {
		// don't add deleting mcpserver
		return nil, fmt.Errorf("cant generate config for deleting server %s/%s", mcpsr.Namespace, mcpsr.Name)
	}
	serverInfo, err := r.buildServerInfoFromHTTPRoute(ctx, targetRoute, mcpsr.Spec.Path)
	if err != nil {
		return nil, err
	}

	// cspell:ignore mcpsr
	serverName := mcpServerName(mcpsr)
	// a per-server CA cert is an explicit signal the upstream is HTTPS, so upgrade the
	// scheme. the gateway CA bundle is shared trust material only and must not change the
	// scheme: a plain-HTTP backend on a gateway that has a bundle stays HTTP. the upstream
	// scheme otherwise comes from the service port (appProtocol/name https) in determineProtocol.
	endpoint := serverInfo.Endpoint
	if mcpsr.Spec.CACertSecretRef != nil {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("failed to parse endpoint URL %q: %w", endpoint, err)
		}
		if strings.EqualFold(u.Scheme, "http") {
			u.Scheme = "https"
			endpoint = u.String()
		}
	}

	userSpecificListEnabled := mcpsr.Spec.UserSpecificList == mcpv1.UserSpecificListEnabled

	serverConfig := config.MCPServer{
		Name:                      serverName,
		URL:                       endpoint,
		Hostname:                  serverInfo.Hostname,
		Prefix:                    mcpsr.Spec.Prefix,
		State:                     string(mcpsr.Spec.State),
		Category:                  append([]string(nil), mcpsr.Spec.Category...),
		Hint:                      mcpsr.Spec.Hint,
		UserSpecificList:          userSpecificListEnabled,
		Tags:                      append([]string(nil), mcpsr.Spec.Tags...),
		SupportedProtocolVersions: append([]string(nil), mcpsr.Spec.SupportedProtocolVersions...),
		GuardrailsConfigIDs:       parseGuardrailsConfigIDs(mcpsr.Annotations),
	}

	legacyToolsMaxAge, err := parseLegacyToolsMaxAge(mcpsr.Annotations)
	if err != nil {
		logf.FromContext(ctx).Error(err, "ignoring annotation, the broker default applies", "mcpserverregistration", client.ObjectKeyFromObject(mcpsr))
	}
	serverConfig.LegacyToolsMaxAge = legacyToolsMaxAge

	if mcpsr.Spec.TokenURLElicitation != nil {
		serverConfig.TokenURLElicitation = &config.TokenURLElicitationConfig{
			URL: mcpsr.Spec.TokenURLElicitation.URL,
		}
	}

	// add credential env var if configured
	if mcpsr.Spec.CredentialRef != nil {
		secret, err := r.getManagedSecret(ctx, mcpsr.Spec.CredentialRef.Name, mcpsr.Namespace, "credential")
		if err != nil {
			return nil, err
		}

		val, ok := secret.Data[mcpsr.Spec.CredentialRef.Key]
		if !ok {
			return nil, fmt.Errorf("credential secret %s missing key %s", mcpsr.Spec.CredentialRef.Name, mcpsr.Spec.CredentialRef.Key)
		}
		serverConfig.Credential = string(val)

	}

	if mcpsr.Spec.CACertSecretRef != nil {
		caSecret, err := r.getManagedSecret(ctx, mcpsr.Spec.CACertSecretRef.Name, mcpsr.Namespace, "CA certificate")
		if err != nil {
			return nil, err
		}

		key := mcpsr.Spec.CACertSecretRef.Key
		if key == "" {
			key = "ca.crt"
		}
		val, ok := caSecret.Data[key]
		if !ok {
			return nil, fmt.Errorf("CA certificate secret %s missing key %s", mcpsr.Spec.CACertSecretRef.Name, key)
		}
		if len(val) > maxCACertSize {
			return nil, fmt.Errorf("CA certificate data in secret %s exceeds maximum size (%d bytes)", mcpsr.Spec.CACertSecretRef.Name, maxCACertSize)
		}
		if err := validateCACertPEM(val); err != nil {
			return nil, fmt.Errorf("CA certificate in secret %s is invalid: %w", mcpsr.Spec.CACertSecretRef.Name, err)
		}
		serverConfig.CACert = string(val)
	}

	if mcpsr.Spec.OAuth2ClientCredentials != nil {
		oauth2Creds, err := r.resolveOAuth2ClientCredentials(ctx, mcpsr)
		if err != nil {
			return nil, err
		}
		serverConfig.OAuth2 = oauth2Creds
	}

	return &serverConfig, nil
}

// getManagedSecret reads a secret from the registration's namespace and enforces the
// managed-secret label. desc names the reference in errors, which surface verbatim as the
// Ready condition message, so they name the secret only, never a value.
func (r *MCPReconciler) getManagedSecret(ctx context.Context, name, namespace, desc string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	if err := r.DirectAPIReader.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%s secret %s not found", desc, name)
		}
		return nil, fmt.Errorf("failed to get %s secret: %w", desc, err)
	}
	if secret.Labels[ManagedSecretLabel] != ManagedSecretValue {
		return nil, fmt.Errorf("%s secret %s is missing required label %s=%s",
			desc, name, ManagedSecretLabel, ManagedSecretValue)
	}
	return secret, nil
}

// resolveOAuth2ClientCredentials reads the client credentials the broker uses to mint its own
// access tokens for this upstream. errors surface verbatim as the Ready condition message, so
// they name the secret and the offending key only, never a value.
// mcpsr.Spec.OAuth2ClientCredentials must be non-nil.
func (r *MCPReconciler) resolveOAuth2ClientCredentials(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) (*config.OAuth2ClientCredentials, error) {
	cc := mcpsr.Spec.OAuth2ClientCredentials

	secret, err := r.getManagedSecret(ctx, cc.SecretRef.Name, mcpsr.Namespace, "oauth2 client credentials")
	if err != nil {
		return nil, err
	}

	// an empty value would reach the AS as an empty credential and surface only as the
	// broker's sanitized "failed to obtain access token", which does not name the cause
	clientID, ok := secret.Data[oauth2ClientIDKey]
	if !ok || len(clientID) == 0 {
		return nil, fmt.Errorf("oauth2 client credentials secret %s missing or empty key %s", cc.SecretRef.Name, oauth2ClientIDKey)
	}
	clientSecret, ok := secret.Data[oauth2ClientSecretKey]
	if !ok || len(clientSecret) == 0 {
		return nil, fmt.Errorf("oauth2 client credentials secret %s missing or empty key %s", cc.SecretRef.Name, oauth2ClientSecretKey)
	}

	return &config.OAuth2ClientCredentials{
		TokenURL:     cc.TokenURL,
		ClientID:     string(clientID),
		ClientSecret: string(clientSecret),
		Scopes:       append([]string(nil), cc.Scopes...),
	}, nil
}

func (r *MCPReconciler) buildServerInfoFromHTTPRoute(ctx context.Context, httpRoute *gatewayv1.HTTPRoute, path string) (*ServerInfo, error) {
	route := WrapHTTPRoute(httpRoute)

	if err := route.Validate(); err != nil {
		return nil, err
	}

	var endpoint, routingHostname string

	if route.IsHostnameBackend() {
		logf.FromContext(ctx).V(1).Info("processing external service via Hostname backendRef", "host", route.BackendName())

		if !isValidHostname(route.BackendName()) {
			return nil, fmt.Errorf("invalid hostname in backendRef: %s", route.BackendName())
		}

		port := "443"
		if route.BackendPort() != nil {
			port = fmt.Sprintf("%d", *route.BackendPort())
		}

		endpoint = fmt.Sprintf("https://%s%s", net.JoinHostPort(route.BackendName(), port), path)
		routingHostname = route.FirstHostname()

	} else if route.IsServiceBackend() {
		service := &corev1.Service{}
		if err := r.DirectAPIReader.Get(ctx, types.NamespacedName{
			Name:      route.BackendName(),
			Namespace: route.BackendNamespace(),
		}, service); err != nil {
			return nil, fmt.Errorf("failed to get service %s: %w", route.BackendName(), err)
		}

		endpoint, routingHostname = r.buildServiceEndpoint(route, service, path)

	} else {
		return nil, fmt.Errorf("unsupported backend reference kind: %s", route.BackendKind())
	}

	return &ServerInfo{
		Endpoint:           endpoint,
		Hostname:           routingHostname,
		HTTPRouteName:      route.Name,
		HTTPRouteNamespace: route.Namespace,
		Credential:         "",
	}, nil
}

// buildServiceEndpoint builds the endpoint URL and routing hostname for a Service backend
func (r *MCPReconciler) buildServiceEndpoint(route *HTTPRouteWrapper, service *corev1.Service, path string) (endpoint, routingHostname string) {
	isExternal := service.Spec.Type == corev1.ServiceTypeExternalName

	var hostAndPort string
	if isExternal {
		hostAndPort = service.Spec.ExternalName
	} else {
		hostAndPort = fmt.Sprintf("%s.%s.svc.cluster.local", route.BackendName(), route.BackendNamespace())
	}

	if route.BackendPort() != nil {
		hostAndPort = fmt.Sprintf("%s:%d", hostAndPort, *route.BackendPort())
	}

	protocol := r.determineProtocol(route, service)
	endpoint = fmt.Sprintf("%s://%s%s", protocol, hostAndPort, path)

	if isExternal {
		if idx := strings.LastIndex(hostAndPort, ":"); idx != -1 {
			routingHostname = hostAndPort[:idx]
		} else {
			routingHostname = hostAndPort
		}
	} else {
		routingHostname = route.FirstHostname()
	}

	return endpoint, routingHostname
}

// determineProtocol determines the protocol (http/https) for the service endpoint
// from the matching service port. A port whose appProtocol or name is "https" is a
// TLS upstream; this applies to both internal and external services. Trust material
// (per-server caCertSecretRef or the gateway CA bundle) is layered on separately and
// does not by itself change the scheme.
func (r *MCPReconciler) determineProtocol(route *HTTPRouteWrapper, service *corev1.Service) string {
	for _, port := range service.Spec.Ports {
		if route.BackendPort() != nil && port.Port == *route.BackendPort() {
			if port.AppProtocol != nil && strings.EqualFold(*port.AppProtocol, "https") {
				return "https"
			}
			if strings.EqualFold(port.Name, "https") {
				return "https"
			}
			break
		}
	}
	return "http"
}

// isValidHostname validates the hostname to prevent path injection
func isValidHostname(hostname string) bool {
	if hostname == "" {
		return false
	}
	u, err := url.Parse("//" + hostname)
	if err != nil {
		return false
	}
	return u.Host == hostname
}

// desiredRouteParents prunes legacy Programmed conditions and manages MCP's own entries.
// only accepted parents matching mcpRefs get an entry; empty mcpRefs removes them all.
// it never mutates parents and always returns a non-nil slice.
func desiredRouteParents(parents []gatewayv1.RouteParentStatus, routeNamespace string,
	generation int64, now metav1.Time, mcpRefs []gatewayv1.ParentReference) []gatewayv1.RouteParentStatus {
	out := make([]gatewayv1.RouteParentStatus, 0, len(parents)+2)
	for i := range parents {
		p := parents[i].DeepCopy()
		if p.ControllerName != MCPControllerName {
			condition := meta.FindStatusCondition(p.Conditions, programmedConditionType)
			if condition != nil && condition.Reason == "InUseByMCPServerRegistration" &&
				condition.Message == "HTTPRoute is referenced by at least one MCPServerRegistration" && pruneProgrammed(p) {
				continue
			}
		}
		out = append(out, *p)
	}

	refs := acceptedParentRefs(out)
	relevant := make([]gatewayv1.ParentReference, 0, len(refs))
	for i := range refs {
		matches := func(ref gatewayv1.ParentReference) bool {
			return sameParentRef(ref, refs[i], routeNamespace)
		}
		if slices.ContainsFunc(mcpRefs, matches) && !slices.ContainsFunc(relevant, matches) {
			relevant = append(relevant, refs[i])
		}
	}

	retained := out[:0]
	for i := range out {
		p := &out[i]
		if p.ControllerName == MCPControllerName {
			keep := slices.ContainsFunc(relevant, func(ref gatewayv1.ParentReference) bool {
				return sameParentRef(ref, p.ParentRef, routeNamespace)
			})
			if !keep && pruneProgrammed(p) {
				continue
			}
		}
		retained = append(retained, *p)
	}
	out = retained

	condition := metav1.Condition{
		Type: programmedConditionType, Status: metav1.ConditionTrue, ObservedGeneration: generation,
		LastTransitionTime: now, Reason: "InUseByMCPServerRegistration",
		Message: "HTTPRoute is referenced by at least one MCPServerRegistration",
	}
	for i := range relevant {
		index := slices.IndexFunc(out, func(p gatewayv1.RouteParentStatus) bool {
			return p.ControllerName == MCPControllerName && sameParentRef(p.ParentRef, relevant[i], routeNamespace)
		})
		if index >= 0 {
			meta.SetStatusCondition(&out[index].Conditions, condition)
		} else {
			out = append(out, gatewayv1.RouteParentStatus{
				ParentRef: relevant[i], ControllerName: MCPControllerName, Conditions: []metav1.Condition{condition},
			})
		}
	}
	return out
}

func acceptedParentRefs(parents []gatewayv1.RouteParentStatus) []gatewayv1.ParentReference {
	refs := make([]gatewayv1.ParentReference, 0, len(parents))
	for i := range parents {
		if parents[i].ControllerName != MCPControllerName && meta.IsStatusConditionTrue(parents[i].Conditions, "Accepted") {
			refs = append(refs, parents[i].ParentRef)
		}
	}
	return refs
}

func sameParentRef(a, b gatewayv1.ParentReference, routeNamespace string) bool {
	return defaultedGroup(a.Group) == defaultedGroup(b.Group) &&
		defaultedKind(a.Kind) == defaultedKind(b.Kind) &&
		defaultedNamespace(a.Namespace, routeNamespace) == defaultedNamespace(b.Namespace, routeNamespace) &&
		a.Name == b.Name && ptr.Equal(a.SectionName, b.SectionName) && ptr.Equal(a.Port, b.Port)
}

func defaultedGroup(g *gatewayv1.Group) gatewayv1.Group {
	return ptr.Deref(g, gatewayv1.Group(gatewayv1.GroupName))
}

func defaultedKind(k *gatewayv1.Kind) gatewayv1.Kind {
	return ptr.Deref(k, gatewayv1.Kind("Gateway"))
}

func defaultedNamespace(ns *gatewayv1.Namespace, routeNamespace string) gatewayv1.Namespace {
	return ptr.Deref(ns, gatewayv1.Namespace(routeNamespace))
}

func pruneProgrammed(e *gatewayv1.RouteParentStatus) (drop bool) {
	meta.RemoveStatusCondition(&e.Conditions, programmedConditionType)
	return len(e.Conditions) == 0
}

func (r *MCPReconciler) updateHTTPRouteStatus(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration, mcpRefs []gatewayv1.ParentReference) error {
	if mcpsr.Spec.TargetRef.Kind != "HTTPRoute" {
		return nil
	}

	httpRoute, err := r.getTargetHTTPRoute(ctx, mcpsr)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	return r.updateHTTPRouteParents(ctx, httpRoute, mcpRefs)
}

func (r *MCPReconciler) updateHTTPRouteParents(ctx context.Context, route *gatewayv1.HTTPRoute, mcpRefs []gatewayv1.ParentReference) error {
	parents := desiredRouteParents(route.Status.Parents, route.Namespace, route.Generation, metav1.Now(), mcpRefs)
	if equality.Semantic.DeepEqual(route.Status.Parents, parents) {
		return nil
	}
	route.Status.Parents = parents
	return r.Status().Update(ctx, route)
}

func (r *MCPReconciler) releaseUnusedHTTPRoutes(ctx context.Context, namespace string) error {
	routes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, routes, client.InNamespace(namespace)); err != nil {
		return err
	}

nextRoute:
	for i := range routes.Items {
		cached := &routes.Items[i]
		if cached.Labels[labelManagedBy] == labelManagedByValue {
			continue
		}

		registrations := &mcpv1.MCPServerRegistrationList{}
		indexKey := httpRouteIndexValue(namespace, cached.Name)
		if err := r.List(ctx, registrations, client.MatchingFields{HTTPRouteIndex: indexKey}); err != nil {
			return err
		}
		for j := range registrations.Items {
			if registrations.Items[j].DeletionTimestamp.IsZero() {
				continue nextRoute
			}
		}

		// deletion can have just updated the route status, so read the current version
		route := &gatewayv1.HTTPRoute{}
		if err := r.DirectAPIReader.Get(ctx, client.ObjectKeyFromObject(cached), route); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if route.Labels[labelManagedBy] == labelManagedByValue || route.Labels[labelHTTPRoute] != labelHTTPRouteValue {
			continue
		}
		if err := r.updateHTTPRouteParents(ctx, route, nil); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if route.Annotations[httpRouteLabelAddedAnnotation] == "true" {
			patch := client.MergeFromWithOptions(route.DeepCopy(), client.MergeFromWithOptimisticLock{})
			delete(route.Labels, labelHTTPRoute)
			delete(route.Annotations, httpRouteLabelAddedAnnotation)
			if err := client.IgnoreNotFound(r.Patch(ctx, route, patch)); err != nil {
				return err
			}
		}
	}
	return nil
}

// setNotReady marks mcpsr not ready and releases its HTTPRoute status
func (r *MCPReconciler) setNotReady(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration, reason, message string) error {
	if err := r.updateStatus(ctx, mcpsr, false, reason, message); err != nil {
		return err
	}
	return r.releaseHTTPRouteStatus(ctx, mcpsr)
}

// releaseHTTPRouteStatus removes MCP's route entries unless another registration still holds the route.
// leaving held entries alone stops registrations on a shared route from undoing each other's writes.
func (r *MCPReconciler) releaseHTTPRouteStatus(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) error {
	held, err := r.routeHeldByOtherRegistration(ctx, mcpsr)
	if err != nil {
		return err
	}
	if held {
		return nil
	}
	return r.updateHTTPRouteStatus(ctx, mcpsr, nil)
}

func (r *MCPReconciler) routeHeldByOtherRegistration(ctx context.Context, mcpsr *mcpv1.MCPServerRegistration) (bool, error) {
	registrations := &mcpv1.MCPServerRegistrationList{}
	indexKey := httpRouteIndexValue(mcpsr.Namespace, mcpsr.Spec.TargetRef.Name)
	if err := r.List(ctx, registrations, client.MatchingFields{HTTPRouteIndex: indexKey}); err != nil {
		return false, fmt.Errorf("failed to list MCPServerRegistrations targeting HTTPRoute: %w", err)
	}

	for i := range registrations.Items {
		candidate := &registrations.Items[i]
		if candidate.Name == mcpsr.Name && candidate.Namespace == mcpsr.Namespace {
			continue
		}
		// skip cached non-holders; a stale skip self-heals as the route write re-enqueues them
		if !holdsHTTPRoute(candidate) {
			continue
		}
		// confirm holders uncached so a stale cache can't keep entries after the last holder is gone
		registration := &mcpv1.MCPServerRegistration{}
		if err := r.DirectAPIReader.Get(ctx, client.ObjectKeyFromObject(candidate), registration); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("failed to get MCPServerRegistration: %w", err)
		}
		if holdsHTTPRoute(registration) {
			return true, nil
		}
	}
	return false, nil
}

// holdsHTTPRoute reports whether the registration's config is written, which keeps MCP's route entries
func holdsHTTPRoute(mcpsr *mcpv1.MCPServerRegistration) bool {
	ready := meta.FindStatusCondition(mcpsr.Status.Conditions, "Ready")
	return mcpsr.DeletionTimestamp.IsZero() && ready != nil &&
		(ready.Status == metav1.ConditionTrue || ready.Reason == conditionReasonDisabled)
}

func (r *MCPReconciler) updateStatus(
	ctx context.Context,
	mcpsr *mcpv1.MCPServerRegistration,
	ready bool,
	reason string,
	message string,
) error {
	condition := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: mcpsr.Generation,
		LastTransitionTime: metav1.Now(),
	}

	if ready {
		condition.Status = metav1.ConditionTrue
		condition.Reason = conditionReasonReady
	}

	statusChanged := false
	found := false
	for i, cond := range mcpsr.Status.Conditions {
		if cond.Type == condition.Type {
			// only update LastTransitionTime if the STATUS actually changed (True->False or False->True)
			if cond.Status == condition.Status {
				condition.LastTransitionTime = cond.LastTransitionTime
			}
			if cond.Status != condition.Status || cond.Reason != condition.Reason || cond.Message != condition.Message ||
				cond.ObservedGeneration != condition.ObservedGeneration {
				statusChanged = true
			}
			mcpsr.Status.Conditions[i] = condition
			found = true
			break
		}
	}
	if !found {
		mcpsr.Status.Conditions = append(mcpsr.Status.Conditions, condition)
		statusChanged = true
	}

	if !statusChanged {
		return nil
	}

	return r.Status().Update(ctx, mcpsr)
}

// SetupWithManager sets up the reconciler
func (r *MCPReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := setupIndexMCPRegistrationToHTTPRoute(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("failed to setup required index from MCPServerRegistration to httproutes %w", err)
	}

	if err := setupIndexProgrammedHTTPRoutes(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("failed to setup required index for programmed httproutes %w", err)
	}

	if err := setupIndexMCPRegistrationToPrefix(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("failed to setup required index from MCPServerRegistration to prefix %w", err)
	}

	controller := ctrl.NewControllerManagedBy(mgr).
		For(&mcpv1.MCPServerRegistration{}, builder.WithPredicates(mcpServerRegistrationPredicate())).
		Watches(
			&gatewayv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.findMCPServerRegistrationsForHTTPRoute),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findMCPServerRegistrationsForSecret),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				// TODO add a cache filter
				secret := obj.(*corev1.Secret)
				return secret.Labels != nil && secret.Labels[ManagedSecretLabel] == ManagedSecretValue
			})),
		).
		Watches(
			&mcpv1.MCPGatewayExtension{},
			handler.EnqueueRequestsFromMapFunc(r.findMCPServerRegistrationsForMCPGatewayExtension),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		)

	return controller.Complete(r)
}

func httpRouteIndexValue(namespace, name string) string {
	return fmt.Sprintf("%s/%s", namespace, name)
}

func setupIndexProgrammedHTTPRoutes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &gatewayv1.HTTPRoute{}, ProgrammedHTTPRouteIndex, func(rawObj client.Object) []string {
		httpRoute := rawObj.(*gatewayv1.HTTPRoute)
		for _, parentStatus := range httpRoute.Status.Parents {
			for _, condition := range parentStatus.Conditions {
				if condition.Type == "Programmed" && condition.Status == metav1.ConditionTrue {
					return []string{"true"}
				}
			}
		}
		return []string{"false"}
	}); err != nil {
		return err
	}
	return nil
}

func setupIndexMCPRegistrationToHTTPRoute(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &mcpv1.MCPServerRegistration{}, HTTPRouteIndex, func(rawObj client.Object) []string {
		mcpsr := rawObj.(*mcpv1.MCPServerRegistration)
		targetRef := mcpsr.Spec.TargetRef
		if targetRef.Kind == "HTTPRoute" {
			return []string{httpRouteIndexValue(mcpsr.Namespace, targetRef.Name)}
		}
		return []string{}
	}); err != nil {
		return err
	}
	return nil
}

func setupIndexMCPRegistrationToPrefix(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &mcpv1.MCPServerRegistration{}, PrefixIndex, func(rawObj client.Object) []string {
		mcpsr := rawObj.(*mcpv1.MCPServerRegistration)
		if mcpsr.Spec.Prefix == "" {
			return []string{}
		}
		return []string{mcpsr.Spec.Prefix}
	}); err != nil {
		return err
	}
	return nil
}

// findMCPServerRegistrationsForHTTPRoute finds all MCPServerRegistrations that reference the given HTTPRoute
func (r *MCPReconciler) findMCPServerRegistrationsForHTTPRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	httpRoute := obj.(*gatewayv1.HTTPRoute)
	log := logf.FromContext(ctx).WithValues("HTTPRoute", httpRoute.Name, "namespace", httpRoute.Namespace)

	indexKey := httpRouteIndexValue(httpRoute.Namespace, httpRoute.Name)
	mcpsrList := &mcpv1.MCPServerRegistrationList{}
	if err := r.List(ctx, mcpsrList, client.MatchingFields{HTTPRouteIndex: indexKey}); err != nil {
		log.Error(err, "Failed to list MCPServerRegistrations using index")
		return nil
	}

	var requests []reconcile.Request
	for _, mcpsr := range mcpsrList.Items {
		log.V(1).Info("Found MCPServerRegistration referencing HTTPRoute via index",
			"MCPServerRegistration", mcpsr.Name,
			"MCPServerRegistrationNamespace", mcpsr.Namespace)
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      mcpsr.Name,
				Namespace: mcpsr.Namespace,
			},
		})
	}

	return requests
}

// validateCACertPEM checks that the data contains at least one valid PEM-encoded
// CA certificate. Certificates that explicitly declare BasicConstraints CA:FALSE
// are rejected; certificates that omit BasicConstraints entirely are accepted,
// since older root CAs and dev certs often don't set it.
func validateCACertPEM(data []byte) error {
	rest := data
	found := false
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("unexpected PEM block type %q, expected CERTIFICATE", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("failed to parse certificate: %w", err)
		}
		if cert.BasicConstraintsValid && !cert.IsCA {
			return fmt.Errorf("certificate for %q is not a CA certificate", cert.Subject.CommonName)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("no valid PEM certificate blocks found")
	}
	return nil
}

// mcpsrReferencesSecret checks whether a MCPServerRegistration references the named secret
// via credentialRef, caCertSecretRef, or oauth2ClientCredentials.secretRef.
func mcpsrReferencesSecret(spec mcpv1.MCPServerRegistrationSpec, secretName string) bool {
	return (spec.CredentialRef != nil && spec.CredentialRef.Name == secretName) ||
		(spec.CACertSecretRef != nil && spec.CACertSecretRef.Name == secretName) ||
		(spec.OAuth2ClientCredentials != nil && spec.OAuth2ClientCredentials.SecretRef.Name == secretName)
}

// findMCPServerRegistrationsForSecret finds MCPServerRegistrations referencing the given secret
func (r *MCPReconciler) findMCPServerRegistrationsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret := obj.(*corev1.Secret)
	log := logf.FromContext(ctx).WithValues("Secret", secret.Name, "namespace", secret.Namespace)

	// list mcpservers in same namespace
	mcpsrList := &mcpv1.MCPServerRegistrationList{}
	if err := r.List(ctx, mcpsrList, client.InNamespace(secret.Namespace)); err != nil {
		log.Error(err, "Failed to list MCPServerRegistrations")
		return nil
	}
	log.Info("findMCPServerRegistrationsForSecret", "total mcpserverregistrations", len(mcpsrList.Items))
	var requests []reconcile.Request
	for _, mcpsr := range mcpsrList.Items {
		if mcpsrReferencesSecret(mcpsr.Spec, secret.Name) {
			log.Info("findMCPServerRegistrationsForSecret", "requeue", mcpsr.Name)
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      mcpsr.Name,
					Namespace: mcpsr.Namespace,
				},
			})
		}
	}

	// mcpvirtualservers don't have credentials

	return requests
}

// findMCPServerRegistrationsForMCPGatewayExtension finds registrations whose cached
// HTTPRoute attaches to the extension's Gateway. Registrations with uncached routes
// poll them or wait for their own events.
func (r *MCPReconciler) findMCPServerRegistrationsForMCPGatewayExtension(ctx context.Context, obj client.Object) []reconcile.Request {
	mcpExt := obj.(*mcpv1.MCPGatewayExtension)
	logger := logf.FromContext(ctx).WithValues("MCPGatewayExtension", mcpExt.Name, "namespace", mcpExt.Namespace)
	gateway := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: mcpExt.Spec.TargetRef.Name, Namespace: mcpExt.Spec.TargetRef.Namespace}}
	if gateway.Namespace == "" {
		gateway.Namespace = mcpExt.Namespace
	}

	registrations := &mcpv1.MCPServerRegistrationList{}
	if err := r.List(ctx, registrations); err != nil {
		logger.Error(err, "Failed to list MCPServerRegistrations for MCPGatewayExtension")
		return nil
	}

	var requests []reconcile.Request
	for i := range registrations.Items {
		registration := &registrations.Items[i]
		routeKey := types.NamespacedName{Namespace: registration.Namespace, Name: registration.Spec.TargetRef.Name}
		route := &gatewayv1.HTTPRoute{}
		if err := r.Get(ctx, routeKey, route); err != nil {
			if !apierrors.IsNotFound(err) {
				logger.Error(err, "Failed to get HTTPRoute for MCPServerRegistration", "HTTPRoute", routeKey)
			}
			continue
		}
		if slices.ContainsFunc(route.Spec.ParentRefs, func(ref gatewayv1.ParentReference) bool {
			return parentRefMatchesGateway(ref, gateway, route.Namespace)
		}) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(registration)})
		}
	}
	return requests
}
