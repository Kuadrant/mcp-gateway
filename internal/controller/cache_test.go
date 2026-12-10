package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	istionetv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestCacheOptionsWithoutIstio(t *testing.T) {
	for obj := range CacheOptions(false).ByObject {
		require.IsNotType(t, &istionetv1alpha3.EnvoyFilter{}, obj)
	}
}

func TestGetResourceWithLabel_CacheHit(t *testing.T) {
	const labelKey = "example.com/cache"
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	for _, tt := range []struct {
		name  string
		value string
	}{
		{name: "nonempty value", value: "true"},
		{name: "empty value", value: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
				Name:      "route",
				Namespace: "default",
				Labels:    map[string]string{"app": "example"},
			}}
			cachedClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(route).Build()
			key := client.ObjectKeyFromObject(route)
			wantLabels := map[string]string{"app": "example", labelKey: tt.value}

			var got gatewayv1.HTTPRoute
			require.NoError(t, getResourceWithLabel(t.Context(), cachedClient, nil, key, &got, labelKey, tt.value))
			require.Equal(t, wantLabels, got.Labels)

			var saved gatewayv1.HTTPRoute
			require.NoError(t, cachedClient.Get(t.Context(), key, &saved))
			require.Equal(t, wantLabels, saved.Labels)
		})
	}
}

func TestHTTPRouteLabelPatchesOnlyMetadata(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name: "route", Namespace: "default", ResourceVersion: "42",
			Labels: map[string]string{"app": "example"},
		},
		Spec: gatewayv1.HTTPRouteSpec{Hostnames: []gatewayv1.Hostname{"example.com"}},
	}
	var patched bool
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(route).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			require.NoError(t, err)
			require.Equal(t, types.MergePatchType, patch.Type())
			require.JSONEq(t, `{"metadata":{"labels":{"mcp.kuadrant.io/httproute":"true"},"resourceVersion":"42"}}`, string(data))
			patched = true
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	current := &gatewayv1.HTTPRoute{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(route), current))
	require.NoError(t, ensureResourceLabel(t.Context(), c, current, labelHTTPRoute, labelHTTPRouteValue))
	require.True(t, patched)
}
