package controller

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	mcpv1 "github.com/Kuadrant/mcp-gateway/api/v1"
)

func TestBuildTrustedHeadersSecrets(t *testing.T) {
	mcpExt := &mcpv1.MCPGatewayExtension{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ext",
			Namespace: "test-ns",
		},
		Spec: mcpv1.MCPGatewayExtensionSpec{
			TrustedHeadersKey: &mcpv1.TrustedHeadersKey{
				SecretName: "my-keys",
				Generate:   mcpv1.KeyGenerationEnabled,
			},
		},
	}

	pubSecret, privSecret, err := buildTrustedHeadersSecrets(mcpExt)
	if err != nil {
		t.Fatalf("buildTrustedHeadersSecrets() error: %v", err)
	}

	t.Run("public secret name and namespace", func(t *testing.T) {
		if pubSecret.Name != "my-keys" {
			t.Errorf("public secret name = %q, want %q", pubSecret.Name, "my-keys")
		}
		if pubSecret.Namespace != "test-ns" {
			t.Errorf("public secret namespace = %q, want %q", pubSecret.Namespace, "test-ns")
		}
	})

	t.Run("private secret name and namespace", func(t *testing.T) {
		if privSecret.Name != "my-keys-private" {
			t.Errorf("private secret name = %q, want %q", privSecret.Name, "my-keys-private")
		}
		if privSecret.Namespace != "test-ns" {
			t.Errorf("private secret namespace = %q, want %q", privSecret.Namespace, "test-ns")
		}
	})

	t.Run("public secret has key data entry", func(t *testing.T) {
		if _, ok := pubSecret.Data["key"]; !ok {
			t.Error("public secret missing \"key\" data entry")
		}
		if len(pubSecret.Data["key"]) == 0 {
			t.Error("public secret \"key\" data is empty")
		}
	})

	t.Run("private secret has key data entry", func(t *testing.T) {
		if _, ok := privSecret.Data["key"]; !ok {
			t.Error("private secret missing \"key\" data entry")
		}
		if len(privSecret.Data["key"]) == 0 {
			t.Error("private secret \"key\" data is empty")
		}
	})

	t.Run("managed-by labels", func(t *testing.T) {
		if pubSecret.Labels[labelManagedBy] != labelManagedByValue {
			t.Errorf("public secret managed-by label = %q, want %q", pubSecret.Labels[labelManagedBy], labelManagedByValue)
		}
		if privSecret.Labels[labelManagedBy] != labelManagedByValue {
			t.Errorf("private secret managed-by label = %q, want %q", privSecret.Labels[labelManagedBy], labelManagedByValue)
		}
	})
}

func TestValidateTrustedHeadersSecret(t *testing.T) {
	tests := []struct {
		name       string
		secret     *corev1.Secret
		wantErr    bool
		wantReason string
	}{
		{
			name: "valid secret",
			secret: &corev1.Secret{
				Data: map[string][]byte{
					"key": []byte("some-key-data"),
				},
			},
			wantErr: false,
		},
		{
			name: "missing key entry",
			secret: &corev1.Secret{
				Data: map[string][]byte{
					"other": []byte("data"),
				},
			},
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretInvalid,
		},
		{
			name: "empty data map",
			secret: &corev1.Secret{
				Data: map[string][]byte{},
			},
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretInvalid,
		},
		{
			name:       "nil data",
			secret:     &corev1.Secret{},
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretInvalid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			valErr := validateTrustedHeadersSecret(tt.secret, "test-secret")
			if tt.wantErr && valErr == nil {
				t.Error("expected error, got nil")
			}
			if !tt.wantErr && valErr != nil {
				t.Errorf("expected no error, got: %v", valErr)
			}
			if tt.wantErr && valErr != nil && valErr.reason != tt.wantReason {
				t.Errorf("error reason = %q, want %q", valErr.reason, tt.wantReason)
			}
		})
	}
}

const (
	thPubName  = "my-keys"
	thPrivName = "my-keys-private"
)

var errInjected = errors.New("injected api error")

func trustedHeadersExt(generate mcpv1.KeyGenerationPolicy) *mcpv1.MCPGatewayExtension {
	ext := testMCPExt()
	ext.Spec.TrustedHeadersKey = &mcpv1.TrustedHeadersKey{
		SecretName: thPubName,
		Generate:   generate,
	}
	return ext
}

func trustedHeadersSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"},
		Data:       data,
	}
}

// failGet returns an interceptor that fails Get for the named object
func failGet(name string) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return errInjected
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
}

// failCreate returns an interceptor that fails Create for the named object
func failCreate(name string) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == name {
				return errInjected
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

// secretNames lists the secrets in the fake cluster
func secretNames(t *testing.T, r *MCPGatewayExtensionReconciler) []string {
	t.Helper()
	list := &corev1.SecretList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatalf("failed to list secrets: %v", err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	return names
}

// assertMatchingKeyPair verifies both secrets exist, are owned by mcpExt and hold a matching ecdsa pair
func assertMatchingKeyPair(t *testing.T, r *MCPGatewayExtensionReconciler, mcpExt *mcpv1.MCPGatewayExtension) (pubPEM, privPEM []byte) {
	t.Helper()
	ctx := context.Background()

	pub, priv := &corev1.Secret{}, &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: thPubName, Namespace: "test-ns"}, pub); err != nil {
		t.Fatalf("public secret not found: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKey{Name: thPrivName, Namespace: "test-ns"}, priv); err != nil {
		t.Fatalf("private secret not found: %v", err)
	}

	for _, s := range []*corev1.Secret{pub, priv} {
		if !metav1.IsControlledBy(s, mcpExt) {
			t.Errorf("secret %s owner references = %v, want controller ref to %s", s.Name, s.OwnerReferences, mcpExt.UID)
		}
		if s.Labels[labelManagedBy] != labelManagedByValue {
			t.Errorf("secret %s managed-by label = %q, want %q", s.Name, s.Labels[labelManagedBy], labelManagedByValue)
		}
	}

	pubBlock, _ := pem.Decode(pub.Data["key"])
	if pubBlock == nil {
		t.Fatal("public key is not valid PEM")
	}
	pubKey, err := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	if err != nil {
		t.Fatalf("failed to parse public key: %v", err)
	}
	privBlock, _ := pem.Decode(priv.Data["key"])
	if privBlock == nil {
		t.Fatal("private key is not valid PEM")
	}
	privKey, err := x509.ParseECPrivateKey(privBlock.Bytes)
	if err != nil {
		t.Fatalf("failed to parse private key: %v", err)
	}
	if !privKey.PublicKey.Equal(pubKey) {
		t.Error("public and private key secrets do not form a matching pair")
	}

	return pub.Data["key"], priv.Data["key"]
}

func TestReconcileTrustedHeaders(t *testing.T) {
	validData := map[string][]byte{"key": []byte("byo-public-key")}

	tests := []struct {
		name       string
		ext        *mcpv1.MCPGatewayExtension
		objs       []client.Object
		funcs      interceptor.Funcs
		wantErr    bool
		wantReason string // empty means a non-validation error is expected
		wantPair   bool
	}{
		{
			name: "no trusted headers key configured",
			ext:  testMCPExt(),
		},
		{
			name: "byo secret valid",
			ext:  trustedHeadersExt(mcpv1.KeyGenerationDisabled),
			objs: []client.Object{trustedHeadersSecret(thPubName, validData)},
		},
		{
			name:       "byo secret not found",
			ext:        trustedHeadersExt(mcpv1.KeyGenerationDisabled),
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretNotFound,
		},
		{
			name:       "byo secret missing key entry",
			ext:        trustedHeadersExt(mcpv1.KeyGenerationDisabled),
			objs:       []client.Object{trustedHeadersSecret(thPubName, map[string][]byte{"other": []byte("x")})},
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretInvalid,
		},
		{
			name:       "byo secret with no data",
			ext:        trustedHeadersExt(mcpv1.KeyGenerationDisabled),
			objs:       []client.Object{trustedHeadersSecret(thPubName, nil)},
			wantErr:    true,
			wantReason: mcpv1.ConditionReasonSecretInvalid,
		},
		{
			name:    "byo secret get fails",
			ext:     trustedHeadersExt(mcpv1.KeyGenerationDisabled),
			funcs:   failGet(thPubName),
			wantErr: true,
		},
		{
			name:     "generate enabled delegates to generated path",
			ext:      trustedHeadersExt(mcpv1.KeyGenerationEnabled),
			wantPair: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconcilerWithInterceptor(tt.funcs, tt.objs...)
			before := secretNames(t, r)
			err := r.reconcileTrustedHeaders(context.Background(), tt.ext)

			if tt.wantPair {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				assertMatchingKeyPair(t, r, tt.ext)
				return
			}
			// only the generate path may create or delete secrets
			if after := secretNames(t, r); !slices.Equal(before, after) {
				t.Errorf("secrets changed: before %v, after %v", before, after)
			}
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var valErr *validationError
			isValErr := errors.As(err, &valErr)
			if tt.wantReason == "" {
				if isValErr {
					t.Errorf("expected api error, got validation error: %v", err)
				}
				if !errors.Is(err, errInjected) {
					t.Errorf("expected wrapped injected error, got: %v", err)
				}
				return
			}
			if !isValErr {
				t.Fatalf("expected validation error, got: %v", err)
			}
			if valErr.reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", valErr.reason, tt.wantReason)
			}
		})
	}
}

func TestReconcileGeneratedTrustedHeaders(t *testing.T) {
	orphanPub := []byte("orphan-public")
	orphanPriv := []byte("orphan-private")

	tests := []struct {
		name string
		objs []client.Object
		// stale data that must be replaced by a fresh pair
		stalePub, stalePriv []byte
	}{
		{
			name: "no secrets exist",
		},
		{
			name:     "orphaned public key",
			objs:     []client.Object{trustedHeadersSecret(thPubName, map[string][]byte{"key": orphanPub})},
			stalePub: orphanPub,
		},
		{
			name:      "orphaned private key",
			objs:      []client.Object{trustedHeadersSecret(thPrivName, map[string][]byte{"key": orphanPriv})},
			stalePriv: orphanPriv,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconcilerWithInterceptor(interceptor.Funcs{}, tt.objs...)
			ext := trustedHeadersExt(mcpv1.KeyGenerationEnabled)

			if err := r.reconcileGeneratedTrustedHeaders(context.Background(), ext); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			pub, priv := assertMatchingKeyPair(t, r, ext)
			if tt.stalePub != nil && bytes.Equal(pub, tt.stalePub) {
				t.Error("orphaned public key was not replaced")
			}
			if tt.stalePriv != nil && bytes.Equal(priv, tt.stalePriv) {
				t.Error("orphaned private key was not replaced")
			}
		})
	}
}

func TestReconcileGeneratedTrustedHeaders_ExistingPairIsNoop(t *testing.T) {
	pubData := map[string][]byte{"key": []byte("existing-public")}
	privData := map[string][]byte{"key": []byte("existing-private")}
	r := testReconcilerWithInterceptor(interceptor.Funcs{},
		trustedHeadersSecret(thPubName, pubData),
		trustedHeadersSecret(thPrivName, privData))

	if err := r.reconcileGeneratedTrustedHeaders(context.Background(), trustedHeadersExt(mcpv1.KeyGenerationEnabled)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for name, want := range map[string][]byte{thPubName: pubData["key"], thPrivName: privData["key"]} {
		s := &corev1.Secret{}
		if err := r.Get(context.Background(), client.ObjectKey{Name: name, Namespace: "test-ns"}, s); err != nil {
			t.Fatalf("secret %s missing: %v", name, err)
		}
		if !bytes.Equal(s.Data["key"], want) {
			t.Errorf("secret %s was modified: got %q, want %q", name, s.Data["key"], want)
		}
	}
}

// the orphan may be removed by someone else while the controller is replacing it
func TestReconcileGeneratedTrustedHeaders_OrphanVanishes(t *testing.T) {
	secretGR := schema.GroupResource{Resource: "secrets"}

	// removes the orphan just before it is re-fetched, so the re-fetch returns NotFound.
	// counting is the only way to reach that branch, as the first Get must still find the orphan.
	vanishBeforeRefetch := func(orphan string) interceptor.Funcs {
		gets := 0
		return interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == orphan {
					gets++
					if gets == 2 {
						s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: orphan, Namespace: key.Namespace}}
						if err := c.Delete(ctx, s); err != nil {
							return err
						}
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}
	}
	// the orphan is removed by someone else as the controller deletes it, so Delete returns NotFound
	vanishDuringDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			return apierrors.NewNotFound(secretGR, obj.GetName())
		},
	}

	for _, orphan := range []string{thPubName, thPrivName} {
		for name, funcs := range map[string]interceptor.Funcs{
			"before re-fetch": vanishBeforeRefetch(orphan),
			"during delete":   vanishDuringDelete,
		} {
			t.Run(orphan+"/"+name, func(t *testing.T) {
				r := testReconcilerWithInterceptor(funcs, trustedHeadersSecret(orphan, map[string][]byte{"key": []byte("orphan")}))
				ext := trustedHeadersExt(mcpv1.KeyGenerationEnabled)

				if err := r.reconcileGeneratedTrustedHeaders(context.Background(), ext); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				assertMatchingKeyPair(t, r, ext)
			})
		}
	}
}

func TestReconcileGeneratedTrustedHeaders_Errors(t *testing.T) {
	orphanPub := trustedHeadersSecret(thPubName, map[string][]byte{"key": []byte("orphan")})
	orphanPriv := trustedHeadersSecret(thPrivName, map[string][]byte{"key": []byte("orphan")})

	// fails the second Get of name, which is the orphan re-fetch; the first must succeed
	// so the orphan is detected, which is why the calls are counted
	failSecondGet := func(name string) interceptor.Funcs {
		gets := 0
		return interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == name {
					gets++
					if gets == 2 {
						return errInjected
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}
	}
	failDelete := interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
			return errInjected
		},
	}

	tests := []struct {
		name    string
		objs    []client.Object
		funcs   interceptor.Funcs
		wantMsg string
	}{
		{
			name:    "public secret lookup fails",
			funcs:   failGet(thPubName),
			wantMsg: "failed to check trusted headers secret",
		},
		{
			name:    "private secret lookup fails",
			funcs:   failGet(thPrivName),
			wantMsg: "failed to check trusted headers private secret",
		},
		{
			name:    "orphaned public key re-fetch fails",
			objs:    []client.Object{orphanPub},
			funcs:   failSecondGet(thPubName),
			wantMsg: "failed to get orphaned public key secret",
		},
		{
			name:    "orphaned private key re-fetch fails",
			objs:    []client.Object{orphanPriv},
			funcs:   failSecondGet(thPrivName),
			wantMsg: "failed to get orphaned private key secret",
		},
		{
			name:    "orphaned public key delete fails",
			objs:    []client.Object{orphanPub},
			funcs:   failDelete,
			wantMsg: "failed to delete orphaned public key secret",
		},
		{
			name:    "orphaned private key delete fails",
			objs:    []client.Object{orphanPriv},
			funcs:   failDelete,
			wantMsg: "failed to delete orphaned private key secret",
		},
		{
			name:    "public secret create fails",
			funcs:   failCreate(thPubName),
			wantMsg: "failed to create public key secret",
		},
		{
			name:    "private secret create fails",
			funcs:   failCreate(thPrivName),
			wantMsg: "failed to create private key secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconcilerWithInterceptor(tt.funcs, tt.objs...)
			err := r.reconcileGeneratedTrustedHeaders(context.Background(), trustedHeadersExt(mcpv1.KeyGenerationEnabled))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !errors.Is(err, errInjected) {
				t.Errorf("expected wrapped injected error, got: %v", err)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantMsg)
			}
		})
	}
}
