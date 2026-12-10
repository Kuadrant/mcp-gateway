package controller

import (
	"context"
	"fmt"

	istionetv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// CacheOptions returns the cache configuration for the controller manager.
func CacheOptions(envoyFilterInstalled bool) cache.Options {
	managedBy := labels.SelectorFromSet(labels.Set{labelManagedBy: labelManagedByValue})
	options := cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&appsv1.Deployment{}:        {Label: managedBy},
			&corev1.Service{}:           {Label: managedBy},
			&corev1.ServiceAccount{}:    {Label: managedBy},
			&networking.NetworkPolicy{}: {Label: managedBy},
			&gatewayv1.HTTPRoute{}:      {Label: labels.SelectorFromSet(labels.Set{labelHTTPRoute: labelHTTPRouteValue})},
			&apiextensions.CustomResourceDefinition{}: {
				Field: fields.OneTermEqualSelector("metadata.name", envoyFilterCRDName),
			},
			&corev1.Secret{}: {
				Label: labels.SelectorFromSet(labels.Set{
					ManagedSecretLabel: ManagedSecretValue,
				}),
			},
		},
	}
	if envoyFilterInstalled {
		options.ByObject[&istionetv1alpha3.EnvoyFilter{}] = cache.ByObject{Label: managedBy}
	}
	return options
}

func getResourceWithLabel(ctx context.Context, cachedClient client.Client, liveReader client.Reader, key client.ObjectKey, obj client.Object, labelKey, labelValue string) error {
	if err := getResourceFromCacheOrAPI(ctx, cachedClient, liveReader, key, obj); err != nil {
		return err
	}
	return ensureResourceLabel(ctx, cachedClient, obj, labelKey, labelValue)
}

func getResourceFromCacheOrAPI(ctx context.Context, cachedReader, liveReader client.Reader, key client.ObjectKey, obj client.Object) error {
	err := cachedReader.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		return liveReader.Get(ctx, key, obj)
	}
	return err
}

func ensureResourceLabel(ctx context.Context, writer client.Writer, obj client.Object, labelKey, labelValue string) error {
	labels := obj.GetLabels()
	if value, ok := labels[labelKey]; ok && value == labelValue {
		return nil
	}
	writeLabel := func() error { return writer.Update(ctx, obj) }
	if route, ok := obj.(*gatewayv1.HTTPRoute); ok {
		patch := client.MergeFromWithOptions(route.DeepCopy(), client.MergeFromWithOptimisticLock{})
		writeLabel = func() error { return writer.Patch(ctx, route, patch) }
	}
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[labelKey] = labelValue
	obj.SetLabels(labels)
	if err := writeLabel(); err != nil {
		return fmt.Errorf("failed to set label %q: %w", labelKey, err)
	}
	return nil
}
