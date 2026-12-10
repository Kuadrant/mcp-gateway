//go:build integration

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	istionetv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
	"github.com/Kuadrant/mcp-gateway/internal/config"
)

const (
	testTimeout       = 10 * time.Second
	testRetryInterval = 100 * time.Millisecond
)

// createTestNamespace creates a namespace for testing
func createTestNamespace(ctx context.Context, name string) {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
	Expect(client.IgnoreAlreadyExists(testK8sClient.Create(ctx, ns))).To(Succeed())
}

// createTestGateway creates a Gateway for testing. An optional hostname can be
// provided to set the listener hostname (used when HTTPRoute creation is under test).
func createTestGateway(name, namespace string, hostname ...string) *gatewayv1.Gateway {
	listener := gatewayv1.Listener{
		Name:     "http",
		Port:     80,
		Protocol: gatewayv1.HTTPProtocolType,
	}
	hn := gatewayv1.Hostname("test.example.com")
	if len(hostname) > 0 && hostname[0] != "" {
		hn = gatewayv1.Hostname(hostname[0])
	}
	listener.Hostname = &hn
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "test-class",
			Listeners:        []gatewayv1.Listener{listener},
		},
	}
}

// createTestGatewayAllowAll creates a Gateway that allows routes from all namespaces
func createTestGatewayAllowAll(name, namespace string, hostname ...string) *gatewayv1.Gateway {
	gw := createTestGateway(name, namespace, hostname...)
	fromAll := gatewayv1.NamespacesFromAll
	gw.Spec.Listeners[0].AllowedRoutes = &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{
			From: &fromAll,
		},
	}
	return gw
}

// createTestReferenceGrant creates a ReferenceGrant allowing MCPGatewayExtension to reference Gateways
func createTestReferenceGrant(name, namespace, fromNamespace string, gatewayName *string) *gatewayv1beta1.ReferenceGrant {
	var nameRef *gatewayv1beta1.ObjectName
	if gatewayName != nil {
		// name is optional and this will result in an empty string if not set
		ref := gatewayv1beta1.ObjectName(*gatewayName)
		nameRef = &ref
	}

	refGrant := &gatewayv1beta1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{
				{
					Group:     gatewayv1beta1.Group(mcpv1.GroupVersion.Group),
					Kind:      "MCPGatewayExtension",
					Namespace: gatewayv1beta1.Namespace(fromNamespace),
				},
			},
			To: []gatewayv1beta1.ReferenceGrantTo{
				{
					Group: gatewayv1beta1.Group(gatewayv1.GroupVersion.Group),
					Kind:  "Gateway",
					Name:  nameRef,
				},
			},
		},
	}
	return refGrant
}

// createTestMCPGatewayExtension creates an MCPGatewayExtension targeting a Gateway listener
func createTestMCPGatewayExtension(name, namespace, gatewayName, gatewayNamespace string) *mcpv1.MCPGatewayExtension {
	resource := &mcpv1.MCPGatewayExtension{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: mcpv1.MCPGatewayExtensionSpec{
			TargetRef: mcpv1.MCPGatewayExtensionTargetReference{
				Group:       "gateway.networking.k8s.io",
				Kind:        "Gateway",
				Name:        gatewayName,
				Namespace:   gatewayNamespace,
				SectionName: "http", // matches the listener name in createTestGateway
			},
		},
	}
	return resource
}

// deleteTestGateway deletes a Gateway if it exists
func deleteTestGateway(ctx context.Context, name, namespace string) {
	gateway := &gatewayv1.Gateway{}
	err := testK8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, gateway)
	if err == nil {
		_ = testK8sClient.Delete(ctx, gateway)
	}
}

// forceDeleteTestMCPGatewayExtension removes the finalizer and deletes the MCPGatewayExtension without going through the reconciler.
// It also cleans up the session signing key secret since envtest does not run garbage collection.
func forceDeleteTestMCPGatewayExtension(ctx context.Context, name, namespace string) {
	nn := types.NamespacedName{Name: name, Namespace: namespace}
	resource := &mcpv1.MCPGatewayExtension{}
	err := testK8sClient.Get(ctx, nn, resource)
	if err != nil {
		Expect(client.IgnoreNotFound(err)).To(Succeed())
	} else {
		if controllerutil.ContainsFinalizer(resource, mcpGatewayFinalizer) {
			controllerutil.RemoveFinalizer(resource, mcpGatewayFinalizer)
			Expect(testK8sClient.Update(ctx, resource)).To(Succeed())
		}
		Expect(client.IgnoreNotFound(testK8sClient.Delete(ctx, resource))).To(Succeed())
		Eventually(func(g Gomega) {
			err := testK8sClient.Get(ctx, nn, resource)
			g.Expect(errors.IsNotFound(err)).To(BeTrue())
		}, testTimeout, testRetryInterval).Should(Succeed())
	}

	// always clean up reconciler-created resources (envtest has no GC controller)
	deleteAndWait := func(obj client.Object, key types.NamespacedName) {
		if err := testK8sClient.Get(ctx, key, obj); err == nil {
			Expect(client.IgnoreNotFound(testK8sClient.Delete(ctx, obj))).To(Succeed())
			Eventually(func(g Gomega) {
				err := testK8sClient.Get(ctx, key, obj)
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testRetryInterval).Should(Succeed())
		}
	}
	deleteAndWait(&corev1.Secret{}, types.NamespacedName{Name: sessionSigningKeySecretName, Namespace: namespace})
	deleteAndWait(&appsv1.Deployment{}, types.NamespacedName{Name: brokerRouterName, Namespace: namespace})
	deleteAndWait(&corev1.Service{}, types.NamespacedName{Name: brokerRouterName, Namespace: namespace})
	deleteAndWait(&networkingv1.NetworkPolicy{}, types.NamespacedName{Name: brokerRouterName, Namespace: namespace})
	deleteAndWait(&gatewayv1.HTTPRoute{}, types.NamespacedName{Name: gatewayHTTPRouteName, Namespace: namespace})
	deleteAndWait(&gatewayv1.HTTPRoute{}, types.NamespacedName{Name: tokensHTTPRouteName, Namespace: namespace})
}

// deleteTestReferenceGrant deletes a ReferenceGrant if it exists
func deleteTestReferenceGrant(ctx context.Context, name, namespace string) error {
	refGrant := &gatewayv1beta1.ReferenceGrant{}
	err := testK8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, refGrant)
	if err == nil {
		return testK8sClient.Delete(ctx, refGrant)
	}
	return err
}

// mockConfigWriterDeleter is a mock implementation of ConfigWriterDeleter for testing
type mockConfigWriterDeleter struct{}

func (m *mockConfigWriterDeleter) DeleteConfig(ctx context.Context, namespaceName types.NamespacedName) error {
	return nil
}

func (m *mockConfigWriterDeleter) WriteEmptyConfig(ctx context.Context, namespaceName types.NamespacedName) error {
	return nil
}

func (m *mockConfigWriterDeleter) WriteGatewayConfig(ctx context.Context, gwCfg *config.GatewayConfig, namespaceName types.NamespacedName) error {
	return nil
}

// newTestReconciler creates a new MCPGatewayExtensionReconciler for testing
func newTestReconciler() *MCPGatewayExtensionReconciler {
	cachedClient := liveReadGuardClient{Client: testIndexedClient}
	return &MCPGatewayExtensionReconciler{
		Client:              cachedClient,
		Scheme:              testK8sClient.Scheme(),
		ConfigWriterDeleter: &mockConfigWriterDeleter{},
		BrokerRouterImage:   DefaultBrokerRouterImage,
		DirectAPIReader:     testK8sClient,
		MCPExtFinderValidator: &MCPGatewayExtensionValidator{
			Client:          cachedClient,
			DirectAPIReader: testK8sClient,
			Logger:          slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
		},
		log: slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

// waitForCacheSync waits for the cache to see an MCPGatewayExtension
func waitForCacheSync(ctx context.Context, nn types.NamespacedName) {
	Eventually(func(g Gomega) {
		cached := &mcpv1.MCPGatewayExtension{}
		g.Expect(testIndexedClient.Get(ctx, nn, cached)).To(Succeed())
	}, testTimeout, testRetryInterval).Should(Succeed())
}

// setGatewayListenerStatus populates the gateway listener status so that the reconciler
// can update the listener condition. In envtest no gateway controller does this automatically.
func setGatewayListenerStatus(ctx context.Context, name, namespace, listenerName string) {
	gw := &gatewayv1.Gateway{}
	gwNN := types.NamespacedName{Name: name, Namespace: namespace}
	Eventually(func(g Gomega) {
		g.Expect(testK8sClient.Get(ctx, gwNN, gw)).To(Succeed())
	}, testTimeout, testRetryInterval).Should(Succeed())

	gw.Status.Listeners = []gatewayv1.ListenerStatus{
		{
			Name:           gatewayv1.SectionName(listenerName),
			AttachedRoutes: 0,
			Conditions: []metav1.Condition{
				{
					Type:               string(gatewayv1.ListenerConditionAccepted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             string(gatewayv1.ListenerReasonAccepted),
				},
			},
			SupportedKinds: []gatewayv1.RouteGroupKind{
				{
					Group: ptr.To(gatewayv1.Group("gateway.networking.k8s.io")),
					Kind:  "HTTPRoute",
				},
			},
		},
	}
	Expect(testK8sClient.Status().Update(ctx, gw)).To(Succeed())
}

// setDeploymentStatus updates the broker-router deployment status to simulate readiness in envtest
func setDeploymentStatus(ctx context.Context, namespace string, replicas, readyReplicas int32) {
	deployment := &appsv1.Deployment{}
	deploymentNN := types.NamespacedName{Name: brokerRouterName, Namespace: namespace}
	Eventually(func(g Gomega) {
		g.Expect(testK8sClient.Get(ctx, deploymentNN, deployment)).To(Succeed())
	}, testTimeout, testRetryInterval).Should(Succeed())

	deployment.Status.Replicas = replicas
	deployment.Status.ReadyReplicas = readyReplicas
	Expect(testK8sClient.Status().Update(ctx, deployment)).To(Succeed())
}

var _ = Describe("MCPGatewayExtension Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"
		const gatewayName = "test-gateway"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			gw := createTestGateway(gatewayName, "default")
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should successfully reconcile the resource", func() {
			reconciler := newTestReconciler()
			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: mcpExtNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("rechecks a missing Gateway after 30 seconds", func() {
			waitForCacheSync(ctx, mcpExtNamespacedName)
			deleteTestGateway(ctx, gatewayName, "default")
			reconciler := newTestReconciler()
			request := reconcile.Request{NamespacedName: mcpExtNamespacedName}

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				result, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				extension := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, extension)).To(Succeed())
				g.Expect(meta.IsStatusConditionFalse(extension.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())
				g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When managing finalizers", func() {
		const resourceName = "test-finalizer-resource"
		const gatewayName = "test-finalizer-gateway"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			gw := createTestGateway(gatewayName, "default")
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should add finalizer on first reconcile", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: mcpExtNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				updated := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(updated, mcpGatewayFinalizer)).To(BeTrue())
			}, testTimeout, testRetryInterval).Should(Succeed())
		})

		It("should remove finalizer on deletion", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: mcpExtNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// trigger deletion
			resource := &mcpv1.MCPGatewayExtension{}
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, resource)).To(Succeed())
			Expect(testK8sClient.Delete(ctx, resource)).To(Succeed())

			// wait for cache to see deletion timestamp
			Eventually(func(g Gomega) {
				cached := &mcpv1.MCPGatewayExtension{}
				err := testIndexedClient.Get(ctx, mcpExtNamespacedName, cached)
				if errors.IsNotFound(err) {
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cached.DeletionTimestamp).NotTo(BeNil())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// reconcile to remove finalizer
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: mcpExtNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			Eventually(func(g Gomega) {
				deleted := &mcpv1.MCPGatewayExtension{}
				err := testK8sClient.Get(ctx, mcpExtNamespacedName, deleted)
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When multiple MCPGatewayExtensions target the same Gateway", func() {
		const resourceName1 = "test-conflict-resource-1"
		const resourceName2 = "test-conflict-resource-2"
		const gatewayName = "test-conflict-gateway"

		ctx := context.Background()

		mcpExtNamespacedName1 := types.NamespacedName{
			Name:      resourceName1,
			Namespace: "default",
		}
		mcpExtNamespacedName2 := types.NamespacedName{
			Name:      resourceName2,
			Namespace: "default",
		}

		BeforeEach(func() {
			gw := createTestGateway(gatewayName, "default")
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName1, "default")
			forceDeleteTestMCPGatewayExtension(ctx, resourceName2, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should mark the second MCPGatewayExtension as not ready due to conflict", func() {
			ext1 := createTestMCPGatewayExtension(resourceName1, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext1)).To(Succeed())

			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName1)

			// reconcile until status is set (handles finalizer add + cache sync)
			// in envtest, deployments don't become ready so we expect DeploymentNotReady
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName1,
				})
				g.Expect(err).NotTo(HaveOccurred())

				updated1 := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName1, updated1)).To(Succeed())
				condition := meta.FindStatusCondition(updated1.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonDeploymentNotReady))
			}, testTimeout, testRetryInterval).Should(Succeed())

			// ensure distinct CreationTimestamp for second extension
			time.Sleep(1100 * time.Millisecond)

			ext2 := createTestMCPGatewayExtension(resourceName2, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext2)).To(Succeed())

			// wait for cache to sync and see both extensions via field index
			Eventually(func(g Gomega) {
				cached := &mcpv1.MCPGatewayExtension{}
				g.Expect(testIndexedClient.Get(ctx, mcpExtNamespacedName2, cached)).To(Succeed())
				extList := &mcpv1.MCPGatewayExtensionList{}
				g.Expect(testIndexedClient.List(ctx, extList,
					client.MatchingFields{gatewayIndexKey: fmt.Sprintf("%s/%s", "default", gatewayName)},
				)).To(Succeed())
				g.Expect(len(extList.Items)).To(Equal(2), "both extensions should be indexed")
			}, testTimeout, testRetryInterval).Should(Succeed())

			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName2,
				})
				g.Expect(err).NotTo(HaveOccurred())

				updated2 := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName2, updated2)).To(Succeed())
				condition := meta.FindStatusCondition(updated2.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonInvalid))
				g.Expect(condition.Message).To(ContainSubstring("conflict"))
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When checking ReferenceGrant for cross-namespace references", func() {
		const resourceName = "test-cross-ns-resource"
		const gatewayName = "test-cross-ns-gateway"
		const gatewayNamespace = "gateway-system"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			createTestNamespace(ctx, gatewayNamespace)
			gw := createTestGatewayAllowAll(gatewayName, gatewayNamespace)
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, gatewayNamespace)
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, gatewayNamespace)
		})

		It("should set RefGrantRequired status when no ReferenceGrant exists", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until status is set (handles finalizer add + cache sync)
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName,
				})
				g.Expect(err).NotTo(HaveOccurred())

				updated := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonRefGrantRequired))
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When a valid ReferenceGrant exists for cross-namespace reference", func() {
		const resourceName = "test-refgrant-valid-resource"
		const gatewayName = "test-refgrant-valid-gateway"
		const gatewayNamespace = "refgrant-ns"
		const refGrantName = "allow-mcp-extension"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			createTestNamespace(ctx, gatewayNamespace)
			gw := createTestGatewayAllowAll(gatewayName, gatewayNamespace)
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			Expect(deleteTestReferenceGrant(ctx, refGrantName, gatewayNamespace)).To(Succeed())
			deleteTestGateway(ctx, gatewayName, gatewayNamespace)
		})

		Context("with wildcard ReferenceGrant", func() {
			BeforeEach(func() {
				refGrant := createTestReferenceGrant(refGrantName, gatewayNamespace, "default", nil)
				Expect(testK8sClient.Create(ctx, refGrant)).To(Succeed())
				ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, gatewayNamespace)
				Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
			})

			It("should become Ready when ReferenceGrant allows cross-namespace reference", func() {
				reconciler := newTestReconciler()
				waitForCacheSync(ctx, mcpExtNamespacedName)

				// reconcile until deployment is created
				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{
						NamespacedName: mcpExtNamespacedName,
					})
					g.Expect(err).NotTo(HaveOccurred())

					deployment := &appsv1.Deployment{}
					g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: "default"}, deployment)).To(Succeed())
				}, testTimeout, testRetryInterval).Should(Succeed())

				// simulate deployment readiness and gateway listener status
				var replicas, readyReplicas int32 = 1, 1
				setDeploymentStatus(ctx, "default", replicas, readyReplicas)
				setGatewayListenerStatus(ctx, gatewayName, gatewayNamespace, "http")

				// reconcile again to pick up deployment readiness
				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{
						NamespacedName: mcpExtNamespacedName,
					})
					g.Expect(err).NotTo(HaveOccurred())

					updated := &mcpv1.MCPGatewayExtension{}
					g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
					condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
					g.Expect(condition).NotTo(BeNil())
					g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonSuccess))
				}, testTimeout, testRetryInterval).Should(Succeed())
			})
		})

		Context("with specific Gateway name in ReferenceGrant", func() {
			BeforeEach(func() {
				gwName := gatewayName
				refGrant := createTestReferenceGrant(refGrantName, gatewayNamespace, "default", &gwName)
				Expect(testK8sClient.Create(ctx, refGrant)).To(Succeed())
				ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, gatewayNamespace)
				Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
			})

			It("should become Ready when ReferenceGrant specifies a specific Gateway name", func() {
				reconciler := newTestReconciler()
				waitForCacheSync(ctx, mcpExtNamespacedName)

				// reconcile until deployment is created
				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{
						NamespacedName: mcpExtNamespacedName,
					})
					g.Expect(err).NotTo(HaveOccurred())

					deployment := &appsv1.Deployment{}
					g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: "default"}, deployment)).To(Succeed())
				}, testTimeout, testRetryInterval).Should(Succeed())

				// simulate deployment readiness and gateway listener status
				var replicas, readyReplicas int32 = 1, 1
				setDeploymentStatus(ctx, "default", replicas, readyReplicas)
				setGatewayListenerStatus(ctx, gatewayName, gatewayNamespace, "http")

				// reconcile again to pick up deployment readiness
				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{
						NamespacedName: mcpExtNamespacedName,
					})
					g.Expect(err).NotTo(HaveOccurred())

					updated := &mcpv1.MCPGatewayExtension{}
					g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
					condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
					g.Expect(condition).NotTo(BeNil())
					g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonSuccess))
				}, testTimeout, testRetryInterval).Should(Succeed())
			})
		})
	})

	Context("When target Gateway does not exist", func() {
		const resourceName = "test-no-gateway-resource"
		const gatewayName = "nonexistent-gateway"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
		})

		It("should mark MCPGatewayExtension as invalid when Gateway does not exist", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until status is set (handles finalizer add + cache sync)
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName,
				})
				g.Expect(err).NotTo(HaveOccurred())

				updated := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonInvalid))
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When the target Gateway is deleted", func() {
		const resourceName = "test-gateway-deleted-resource"
		const gatewayName = "test-gateway-deleted-gateway"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		var gateway *gatewayv1.Gateway

		BeforeEach(func() {
			gateway = createTestGateway(gatewayName, "default")
			Expect(testK8sClient.Create(ctx, gateway)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should mark MCPGatewayExtension as invalid when Gateway is deleted", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until deployment is created (handles finalizer add + cache sync)
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName,
				})
				g.Expect(err).NotTo(HaveOccurred())

				deployment := &appsv1.Deployment{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: "default"}, deployment)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// simulate deployment readiness and gateway listener status
			var replicas, readyReplicas int32 = 1, 1
			setDeploymentStatus(ctx, "default", replicas, readyReplicas)
			setGatewayListenerStatus(ctx, gatewayName, "default", "http")

			// reconcile again to pick up deployment readiness
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: mcpExtNamespacedName,
				})
				g.Expect(err).NotTo(HaveOccurred())
			}, testTimeout, testRetryInterval).Should(Succeed())

			Eventually(func(g Gomega) {
				updated := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonSuccess))
			}, testTimeout, testRetryInterval).Should(Succeed())

			Expect(testK8sClient.Delete(ctx, gateway)).To(Succeed())

			gatewayNN := types.NamespacedName{Name: gatewayName, Namespace: "default"}
			Eventually(func(g Gomega) {
				deleted := &gatewayv1.Gateway{}
				err := testK8sClient.Get(ctx, gatewayNN, deleted)
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// use direct client for post-deletion reconcile (bypasses cache sync issues)
			directReconciler := &MCPGatewayExtensionReconciler{
				Client:              testK8sClient,
				Scheme:              testK8sClient.Scheme(),
				ConfigWriterDeleter: &mockConfigWriterDeleter{},
				BrokerRouterImage:   DefaultBrokerRouterImage,
				DirectAPIReader:     testK8sClient,
				log:                 slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
			}

			_, err := directReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: mcpExtNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				updated := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonInvalid))
			}, testTimeout, testRetryInterval).Should(Succeed())
		})
	})

	Context("When reconciling broker-router resources", func() {
		const resourceName = "test-broker-router-resource"
		const gatewayName = "test-broker-router-gateway"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		BeforeEach(func() {
			gw := createTestGateway(gatewayName, "default")
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should create broker-router deployment and service", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until deployment and service are created
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNamespacedName})
				g.Expect(err).NotTo(HaveOccurred())
				// check if deployment and service exist
				deployment := &appsv1.Deployment{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, deployment)).To(Succeed())
				service := &corev1.Service{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, service)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// verify deployment details
			deployment := &appsv1.Deployment{}
			Expect(testK8sClient.Get(ctx, types.NamespacedName{
				Name:      brokerRouterName,
				Namespace: "default",
			}, deployment)).To(Succeed())
			Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal(DefaultBrokerRouterImage))

			// verify service details
			service := &corev1.Service{}
			Expect(testK8sClient.Get(ctx, types.NamespacedName{
				Name:      brokerRouterName,
				Namespace: "default",
			}, service)).To(Succeed())
			Expect(service.Spec.Ports).To(HaveLen(2))
		})

		DescribeTable("should restore the managed-by label on the broker-router without interrupting readiness", func(object client.Object, withQuota bool) {
			reconciler := newTestReconciler()
			request := reconcile.Request{NamespacedName: mcpExtNamespacedName}
			key := types.NamespacedName{Name: brokerRouterName, Namespace: "default"}
			waitForCacheSync(ctx, mcpExtNamespacedName)

			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testK8sClient.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())
			setDeploymentStatus(ctx, "default", 1, 1)
			setGatewayListenerStatus(ctx, gatewayName, "default", "http")

			expectReady := func(g Gomega) {
				result, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))

				extension := &mcpv1.MCPGatewayExtension{}
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, extension)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(extension.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())

				cached := &mcpv1.MCPGatewayExtension{}
				g.Expect(testIndexedClient.Get(ctx, mcpExtNamespacedName, cached)).To(Succeed())
				g.Expect(cached.ResourceVersion).To(Equal(extension.ResourceVersion))
			}
			Eventually(expectReady, testTimeout, testRetryInterval).Should(Succeed())

			Eventually(func() error {
				return testIndexedClient.Get(ctx, key, object)
			}, testTimeout, testRetryInterval).Should(Succeed())
			if withQuota {
				hard := corev1.ResourceList{"count/deployments.apps": resource.MustParse("1")}
				quota := &corev1.ResourceQuota{
					ObjectMeta: metav1.ObjectMeta{Name: "deployment-cap", Namespace: key.Namespace},
					Spec:       corev1.ResourceQuotaSpec{Hard: hard},
				}
				Expect(testK8sClient.Create(ctx, quota)).To(Succeed())
				DeferCleanup(testK8sClient.Delete, quota)
				// envtest runs without the resource quota controller
				quota.Status = corev1.ResourceQuotaStatus{Hard: hard, Used: hard.DeepCopy()}
				Expect(testK8sClient.Status().Update(ctx, quota)).To(Succeed())

				// wait until admission enforces the quota before exercising recovery
				duplicate := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
					Spec:       *object.(*appsv1.Deployment).Spec.DeepCopy(),
				}
				Eventually(func() bool {
					return errors.IsForbidden(testK8sClient.Create(ctx, duplicate.DeepCopy(), client.DryRunAll))
				}, testTimeout, testRetryInterval).Should(BeTrue())
			}
			labels := object.GetLabels()
			Expect(labels).To(HaveKeyWithValue(labelManagedBy, labelManagedByValue))
			uid, generation := object.GetUID(), object.GetGeneration()
			delete(labels, labelManagedBy)
			object.SetLabels(labels)
			Expect(testK8sClient.Update(ctx, object)).To(Succeed())
			Eventually(func() error {
				return testIndexedClient.Get(ctx, key, object)
			}, testTimeout, testRetryInterval).Should(MatchError(errors.IsNotFound, "IsNotFound"))

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			extension := &mcpv1.MCPGatewayExtension{}
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, extension)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(extension.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue(), "conditions after restoring the label: %v", extension.Status.Conditions)
			Eventually(expectReady, testTimeout, testRetryInterval).Should(Succeed())

			Expect(testK8sClient.Get(ctx, key, object)).To(Succeed())
			Expect(object.GetLabels()).To(HaveKeyWithValue(labelManagedBy, labelManagedByValue))
			Expect(object.GetUID()).To(Equal(uid))
			Expect(object.GetGeneration()).To(Equal(generation))
		},
			Entry("deployment", &appsv1.Deployment{}, false),
			Entry("service", &corev1.Service{}, false),
			Entry("deployment at its namespace quota", &appsv1.Deployment{}, true),
		)

		It("should set owner reference on deployment and service", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until deployment and service are created
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNamespacedName})
				g.Expect(err).NotTo(HaveOccurred())
				// check if deployment and service exist
				deployment := &appsv1.Deployment{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, deployment)).To(Succeed())
				service := &corev1.Service{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, service)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// get the MCPGatewayExtension to check UID
			mcpExt := &mcpv1.MCPGatewayExtension{}
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, mcpExt)).To(Succeed())

			// verify deployment owner reference
			deployment := &appsv1.Deployment{}
			Expect(testK8sClient.Get(ctx, types.NamespacedName{
				Name:      brokerRouterName,
				Namespace: "default",
			}, deployment)).To(Succeed())
			Expect(deployment.OwnerReferences).To(HaveLen(1))
			Expect(deployment.OwnerReferences[0].UID).To(Equal(mcpExt.UID))

			// verify service owner reference
			service := &corev1.Service{}
			Expect(testK8sClient.Get(ctx, types.NamespacedName{
				Name:      brokerRouterName,
				Namespace: "default",
			}, service)).To(Succeed())
			Expect(service.OwnerReferences).To(HaveLen(1))
			Expect(service.OwnerReferences[0].UID).To(Equal(mcpExt.UID))

			// verify network policy owner reference
			networkPolicy := &networkingv1.NetworkPolicy{}
			Expect(testK8sClient.Get(ctx, types.NamespacedName{
				Name:      brokerRouterName,
				Namespace: "default",
			}, networkPolicy)).To(Succeed())
			Expect(networkPolicy.OwnerReferences).To(HaveLen(1))
			Expect(networkPolicy.OwnerReferences[0].UID).To(Equal(mcpExt.UID))
		})
	})

	Context("When reconciling EnvoyFilter for cross-namespace Gateway", func() {
		const resourceName = "test-envoyfilter-resource"
		const gatewayName = "test-envoyfilter-gateway"
		const gatewayNamespace = "envoyfilter-gateway-ns"
		const refGrantName = "allow-mcp-extension-envoyfilter"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		filterKey := types.NamespacedName{Name: "mcp-ext-proc-default-gateway", Namespace: gatewayNamespace}
		request := reconcile.Request{NamespacedName: mcpExtNamespacedName}
		var reconciler *MCPGatewayExtensionReconciler
		var envoyFilter *istionetv1alpha3.EnvoyFilter

		BeforeEach(func() {
			createTestNamespace(ctx, gatewayNamespace)
			gw := createTestGatewayAllowAll(gatewayName, gatewayNamespace)
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			refGrant := createTestReferenceGrant(refGrantName, gatewayNamespace, "default", nil)
			Expect(testK8sClient.Create(ctx, refGrant)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, gatewayNamespace)
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
			reconciler = newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, &appsv1.Deployment{})).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())
			setDeploymentStatus(ctx, "default", 1, 1)
			setGatewayListenerStatus(ctx, gatewayName, gatewayNamespace, "http")

			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, ext)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(ext.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())

				cached := &mcpv1.MCPGatewayExtension{}
				g.Expect(testIndexedClient.Get(ctx, mcpExtNamespacedName, cached)).To(Succeed())
				g.Expect(cached.ResourceVersion).To(Equal(ext.ResourceVersion))
			}, testTimeout, testRetryInterval).Should(Succeed())
			envoyFilter = &istionetv1alpha3.EnvoyFilter{}
			Eventually(func() error {
				return testIndexedClient.Get(ctx, filterKey, envoyFilter)
			}, testTimeout, testRetryInterval).Should(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			_ = deleteTestReferenceGrant(ctx, refGrantName, gatewayNamespace)
			deleteTestGateway(ctx, gatewayName, gatewayNamespace)
			// clean up EnvoyFilter (not handled by forceDeleteTestMCPGatewayExtension)
			envoyFilterList := &istionetv1alpha3.EnvoyFilterList{}
			if err := testK8sClient.List(ctx, envoyFilterList, client.InNamespace(gatewayNamespace)); err == nil {
				for _, ef := range envoyFilterList.Items {
					_ = testK8sClient.Delete(ctx, ef)
				}
			}
		})

		It("should create EnvoyFilter in the Gateway namespace", func() {
			Expect(envoyFilter.Labels[labelManagedBy]).To(Equal(labelManagedByValue))
			Expect(envoyFilter.Labels[labelExtensionName]).To(Equal(resourceName))
			Expect(envoyFilter.Labels[labelExtensionNamespace]).To(Equal("default"))
		})

		Context("when the EnvoyFilter loses its managed-by label", func() {
			BeforeEach(func() {
				delete(envoyFilter.Labels, labelManagedBy)
				Expect(testK8sClient.Update(ctx, envoyFilter)).To(Succeed())
				Eventually(func() error {
					return testIndexedClient.Get(ctx, filterKey, &istionetv1alpha3.EnvoyFilter{})
				}, testTimeout, testRetryInterval).Should(MatchError(errors.IsNotFound, "IsNotFound"))
			})

			It("should restore the label without interrupting readiness", func() {
				uid, generation := envoyFilter.UID, envoyFilter.Generation
				result, err := reconciler.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(30 * time.Second))

				Expect(testK8sClient.Get(ctx, filterKey, envoyFilter)).To(Succeed())
				Expect(envoyFilter.Labels).To(HaveKeyWithValue(labelManagedBy, labelManagedByValue))
				Expect(envoyFilter.UID).To(Equal(uid))
				Expect(envoyFilter.Generation).To(Equal(generation))
				ext := &mcpv1.MCPGatewayExtension{}
				Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, ext)).To(Succeed())
				Expect(meta.IsStatusConditionTrue(ext.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())
			})

			It("should delete the unlabeled EnvoyFilter when the extension is deleted", func() {
				ext := &mcpv1.MCPGatewayExtension{}
				Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, ext)).To(Succeed())
				Expect(testK8sClient.Delete(ctx, ext)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(testIndexedClient.Get(ctx, mcpExtNamespacedName, ext)).To(Succeed())
					g.Expect(ext.DeletionTimestamp.IsZero()).To(BeFalse())
				}, testTimeout, testRetryInterval).Should(Succeed())
				Eventually(func() error {
					_, err := reconciler.Reconcile(ctx, request)
					return err
				}, testTimeout, testRetryInterval).Should(Succeed())
				Expect(testK8sClient.Get(ctx, filterKey, envoyFilter)).To(MatchError(errors.IsNotFound, "IsNotFound"))
			})
		})
	})

	Context("MCPGatewayExtension TrustedHeaders", func() {
		ctx := context.Background()

		Context("when generate is Enabled", func() {
			const resourceName = "th-gen-ext"
			const gatewayName = "th-gen-gw"
			const namespace = "th-gen-test"
			const secretName = "test-keypair"

			mcpExtNN := types.NamespacedName{Name: resourceName, Namespace: namespace}

			BeforeEach(func() {
				createTestNamespace(ctx, namespace)
				gw := createTestGateway(gatewayName, namespace, "mcp.example.com")
				Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
				refGrant := createTestReferenceGrant("allow-th-gen", namespace, namespace, nil)
				Expect(testK8sClient.Create(ctx, refGrant)).To(Succeed())

				ext := createTestMCPGatewayExtension(resourceName, namespace, gatewayName, namespace)
				ext.Spec.TrustedHeadersKey = &mcpv1.TrustedHeadersKey{
					SecretName: secretName,
					Generate:   mcpv1.KeyGenerationEnabled,
				}
				Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
			})

			AfterEach(func() {
				forceDeleteTestMCPGatewayExtension(ctx, resourceName, namespace)
				deleteTestGateway(ctx, gatewayName, namespace)
				_ = deleteTestReferenceGrant(ctx, "allow-th-gen", namespace)
				for _, n := range []string{secretName, secretName + "-private"} {
					s := &corev1.Secret{}
					if err := testK8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: namespace}, s); err == nil {
						_ = testK8sClient.Delete(ctx, s)
					}
				}
				deployment := &appsv1.Deployment{}
				if err := testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: namespace}, deployment); err == nil {
					_ = testK8sClient.Delete(ctx, deployment)
				}
				service := &corev1.Service{}
				if err := testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: namespace}, service); err == nil {
					_ = testK8sClient.Delete(ctx, service)
				}
			})

			It("should generate key pair secrets when generate is Enabled", func() {
				reconciler := newTestReconciler()
				waitForCacheSync(ctx, mcpExtNN)

				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNN})
					g.Expect(err).NotTo(HaveOccurred())

					pubSecret := &corev1.Secret{}
					g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, pubSecret)).To(Succeed())
					g.Expect(pubSecret.Data).To(HaveKey("key"))

					privSecret := &corev1.Secret{}
					g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: secretName + "-private", Namespace: namespace}, privSecret)).To(Succeed())
					g.Expect(privSecret.Data).To(HaveKey("key"))

					deployment := &appsv1.Deployment{}
					g.Expect(testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: namespace}, deployment)).To(Succeed())
					containers := deployment.Spec.Template.Spec.Containers
					g.Expect(containers).NotTo(BeEmpty())
					var found bool
					for _, env := range containers[0].Env {
						if env.Name == "TRUSTED_HEADER_PUBLIC_KEY" {
							found = true
							g.Expect(env.ValueFrom).NotTo(BeNil())
							g.Expect(env.ValueFrom.SecretKeyRef).NotTo(BeNil())
							g.Expect(env.ValueFrom.SecretKeyRef.Name).To(Equal(secretName))
							g.Expect(env.ValueFrom.SecretKeyRef.Key).To(Equal("key"))
						}
					}
					g.Expect(found).To(BeTrue(), "TRUSTED_HEADER_PUBLIC_KEY env var not found")
				}, testTimeout, testRetryInterval).Should(Succeed())
			})
		})

		Context("when generate is Disabled and BYO secret is invalid", func() {
			const resourceName = "th-byo-ext"
			const gatewayName = "th-byo-gw"
			const namespace = "th-byo-test"
			const secretName = "byo-key"

			mcpExtNN := types.NamespacedName{Name: resourceName, Namespace: namespace}

			BeforeEach(func() {
				createTestNamespace(ctx, namespace)
				gw := createTestGateway(gatewayName, namespace, "mcp.example.com")
				Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
				refGrant := createTestReferenceGrant("allow-th-byo", namespace, namespace, nil)
				Expect(testK8sClient.Create(ctx, refGrant)).To(Succeed())

				badSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      secretName,
						Namespace: namespace,
					},
					Data: map[string][]byte{
						"secret": []byte("wrong"),
					},
				}
				Expect(testK8sClient.Create(ctx, badSecret)).To(Succeed())

				ext := createTestMCPGatewayExtension(resourceName, namespace, gatewayName, namespace)
				ext.Spec.TrustedHeadersKey = &mcpv1.TrustedHeadersKey{
					SecretName: secretName,
					Generate:   mcpv1.KeyGenerationDisabled,
				}
				Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
			})

			AfterEach(func() {
				forceDeleteTestMCPGatewayExtension(ctx, resourceName, namespace)
				deleteTestGateway(ctx, gatewayName, namespace)
				_ = deleteTestReferenceGrant(ctx, "allow-th-byo", namespace)
				s := &corev1.Secret{}
				if err := testK8sClient.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, s); err == nil {
					_ = testK8sClient.Delete(ctx, s)
				}
				deployment := &appsv1.Deployment{}
				if err := testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: namespace}, deployment); err == nil {
					_ = testK8sClient.Delete(ctx, deployment)
				}
				service := &corev1.Service{}
				if err := testK8sClient.Get(ctx, types.NamespacedName{Name: brokerRouterName, Namespace: namespace}, service); err == nil {
					_ = testK8sClient.Delete(ctx, service)
				}
			})

			It("should report error when BYO secret is missing required key", func() {
				reconciler := newTestReconciler()
				waitForCacheSync(ctx, mcpExtNN)

				Eventually(func(g Gomega) {
					_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNN})
					g.Expect(err).NotTo(HaveOccurred())

					updated := &mcpv1.MCPGatewayExtension{}
					g.Expect(testK8sClient.Get(ctx, mcpExtNN, updated)).To(Succeed())
					condition := meta.FindStatusCondition(updated.Status.Conditions, mcpv1.ConditionTypeReady)
					g.Expect(condition).NotTo(BeNil())
					g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(condition.Reason).To(Equal(mcpv1.ConditionReasonSecretInvalid))
				}, testTimeout, testRetryInterval).Should(Succeed())
			})
		})
	})

	Context("When reconciling owned HTTPRoutes", func() {
		const resourceName = "test-httproute-resource"
		const gatewayName = "test-httproute-gateway"
		const testHostname = "mcp.example.com"
		const routeLabel = "mcp.kuadrant.io/httproute"

		ctx := context.Background()

		mcpExtNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}

		httpRouteNN := types.NamespacedName{
			Name:      gatewayHTTPRouteName,
			Namespace: "default",
		}
		tokensRouteNN := types.NamespacedName{Name: tokensHTTPRouteName, Namespace: "default"}

		BeforeEach(func() {
			// ensure no stale HTTPRoute from previous tests
			staleRoute := &gatewayv1.HTTPRoute{}
			if err := testK8sClient.Get(ctx, httpRouteNN, staleRoute); err == nil {
				Expect(testK8sClient.Delete(ctx, staleRoute)).To(Succeed())
				Eventually(func(g Gomega) {
					err := testK8sClient.Get(ctx, httpRouteNN, staleRoute)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, testTimeout, testRetryInterval).Should(Succeed())
			}

			gw := createTestGateway(gatewayName, "default", testHostname)
			Expect(testK8sClient.Create(ctx, gw)).To(Succeed())
			ext := createTestMCPGatewayExtension(resourceName, "default", gatewayName, "default")
			ext.Spec.URLElicitation = mcpv1.URLElicitationEnabled
			Expect(testK8sClient.Create(ctx, ext)).To(Succeed())
		})

		AfterEach(func() {
			forceDeleteTestMCPGatewayExtension(ctx, resourceName, "default")
			deleteTestGateway(ctx, gatewayName, "default")
		})

		It("should create labeled gateway and tokens HTTPRoutes with the correct gateway route spec", func() {
			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// reconcile until HTTPRoute is created
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNamespacedName})
				g.Expect(err).NotTo(HaveOccurred())

				httpRoute := &gatewayv1.HTTPRoute{}
				g.Expect(testK8sClient.Get(ctx, httpRouteNN, httpRoute)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// verify HTTPRoute details
			httpRoute := &gatewayv1.HTTPRoute{}
			Expect(testK8sClient.Get(ctx, httpRouteNN, httpRoute)).To(Succeed())
			Expect(httpRoute.Labels).To(HaveKeyWithValue(routeLabel, "true"))
			tokensRoute := &gatewayv1.HTTPRoute{}
			Expect(testK8sClient.Get(ctx, tokensRouteNN, tokensRoute)).To(Succeed())
			Expect(tokensRoute.Labels).To(HaveKeyWithValue(routeLabel, "true"))

			// verify hostname
			Expect(httpRoute.Spec.Hostnames).To(HaveLen(1))
			Expect(string(httpRoute.Spec.Hostnames[0])).To(Equal(testHostname))

			// verify parentRef
			Expect(httpRoute.Spec.ParentRefs).To(HaveLen(1))
			Expect(string(httpRoute.Spec.ParentRefs[0].Name)).To(Equal(gatewayName))
			Expect(httpRoute.Spec.ParentRefs[0].SectionName).NotTo(BeNil())
			Expect(string(*httpRoute.Spec.ParentRefs[0].SectionName)).To(Equal("http"))

			// verify owner reference
			mcpExt := &mcpv1.MCPGatewayExtension{}
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, mcpExt)).To(Succeed())
			Expect(httpRoute.OwnerReferences).To(HaveLen(1))
			Expect(httpRoute.OwnerReferences[0].UID).To(Equal(mcpExt.UID))
		})

		DescribeTable("should restore the HTTPRoute label without changing the spec", func(key types.NamespacedName) {
			reconciler := newTestReconciler()
			request := reconcile.Request{NamespacedName: mcpExtNamespacedName}
			waitForCacheSync(ctx, mcpExtNamespacedName)

			route := &gatewayv1.HTTPRoute{}
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testIndexedClient.Get(ctx, key, route)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			setDeploymentStatus(ctx, "default", 1, 1)
			setGatewayListenerStatus(ctx, gatewayName, "default", "http")
			extension := &mcpv1.MCPGatewayExtension{}
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, extension)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(extension.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())
			}, testTimeout, testRetryInterval).Should(Succeed())

			spec, uid := route.Spec.DeepCopy(), route.UID
			delete(route.Labels, routeLabel)
			Expect(testK8sClient.Update(ctx, route)).To(Succeed())
			Eventually(func() error {
				return testIndexedClient.Get(ctx, key, &gatewayv1.HTTPRoute{})
			}, testTimeout, testRetryInterval).Should(MatchError(errors.IsNotFound, "IsNotFound"))

			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, request)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(testK8sClient.Get(ctx, key, route)).To(Succeed())
				g.Expect(route.Labels).To(HaveKeyWithValue(routeLabel, "true"))
			}, testTimeout, testRetryInterval).Should(Succeed())
			Expect(route.Spec).To(Equal(*spec))
			Expect(route.UID).To(Equal(uid))
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, extension)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(extension.Status.Conditions, mcpv1.ConditionTypeReady)).To(BeTrue())
		},
			Entry("gateway", httpRouteNN),
			Entry("tokens", tokensRouteNN),
		)

		It("should not create HTTPRoute when disabled by spec", func() {
			// set HTTPRouteManagement to Disabled before reconciling
			ext := &mcpv1.MCPGatewayExtension{}
			Expect(testK8sClient.Get(ctx, mcpExtNamespacedName, ext)).To(Succeed())
			ext.Spec.HTTPRouteManagement = mcpv1.HTTPRouteManagementDisabled
			Expect(testK8sClient.Update(ctx, ext)).To(Succeed())

			reconciler := newTestReconciler()
			waitForCacheSync(ctx, mcpExtNamespacedName)

			// wait for cache to see the spec update
			Eventually(func(g Gomega) {
				cached := &mcpv1.MCPGatewayExtension{}
				g.Expect(testIndexedClient.Get(ctx, mcpExtNamespacedName, cached)).To(Succeed())
				g.Expect(cached.Spec.HTTPRouteManagement).To(Equal(mcpv1.HTTPRouteManagementDisabled))
			}, testTimeout, testRetryInterval).Should(Succeed())

			// reconcile multiple times to ensure HTTPRoute is never created
			Eventually(func(g Gomega) {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mcpExtNamespacedName})
				g.Expect(err).NotTo(HaveOccurred())

				// verify deployment was created (reconciliation proceeded)
				deployment := &appsv1.Deployment{}
				g.Expect(testK8sClient.Get(ctx, types.NamespacedName{
					Name:      brokerRouterName,
					Namespace: "default",
				}, deployment)).To(Succeed())
			}, testTimeout, testRetryInterval).Should(Succeed())

			// verify HTTPRoute does NOT exist
			httpRoute := &gatewayv1.HTTPRoute{}
			err := testK8sClient.Get(ctx, httpRouteNN, httpRoute)
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})
	})
})
