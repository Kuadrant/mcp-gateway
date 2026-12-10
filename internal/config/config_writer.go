// Package config provides configuration management for MCP Gateway.
//
// This package handles reading and writing the broker configuration that is shared
// between multiple controllers. The configuration is stored in a Kubernetes Secret
// and contains both MCP server registrations and virtual server definitions.
//
// # Concurrent Access
//
// Multiple controllers (MCPServerRegistration, MCPVirtualServer) may update the
// configuration simultaneously. To handle this safely, the SecretReaderWriter uses
// a read-modify-write pattern with automatic retry on conflict:
//
//  1. Read the existing Secret (or create if missing)
//  2. Parse the existing BrokerConfig from the Secret's data
//  3. Update only the relevant section (servers OR virtualServers)
//  4. Write the updated config back to the Secret
//  5. If a conflict occurs (another controller modified it), retry from step 1
//
// This ensures that each controller only modifies its own section while preserving
// changes made by other controllers.
//
// # Secret Data vs StringData
//
// When reading a Kubernetes Secret, the actual content is in the Data field (as []byte).
// The StringData field is write-only and always empty when reading. This package handles
// this by copying Data to StringData before modifications.
package config

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// SecretReaderWriter provides methods for reading and writing MCP Gateway configuration
// to a Kubernetes Secret. It supports concurrent access from multiple controllers by
// using optimistic locking with automatic retry on conflicts.
type SecretReaderWriter struct {
	Client          client.Client
	DirectAPIReader client.Reader
	Scheme          *runtime.Scheme
	Logger          *slog.Logger
}

// DefaultNamespaceName is the default location for the MCP Gateway config secret.
var DefaultNamespaceName = types.NamespacedName{Namespace: "mcp-system", Name: "mcp-gateway-config"}

// NamespaceName returns the NamespacedName for the config secret in the given namespace.
// The secret name is always "mcp-gateway-config".
func NamespaceName(ns string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: "mcp-gateway-config"}
}

const (
	// configFileName is the key in the Secret's data map containing the YAML config.
	configFileName = "config.yaml"
	// emptyConfigFile is the initial content for a newly created config secret.
	emptyConfigFile = "servers: []\nvirtualServers: []\n"
)

// ErrGatewayGuardrailsNotApplied is returned by UpsertMCPServer when a server
// has per-server guardrails config IDs but the target config has no valid global
// guardrails, so the router would have no checker to enforce them.
var ErrGatewayGuardrailsNotApplied = stderrors.New("gateway guardrails config not applied")

// WriteVirtualServerConfig updates the virtualServers section of the config secret.
// It uses a read-modify-write pattern to preserve the servers section while updating
// virtualServers. Automatically retries on conflict errors caused by concurrent updates.
func (srw *SecretReaderWriter) WriteVirtualServerConfig(ctx context.Context, virtualServers []VirtualServerConfig, namespaceName types.NamespacedName) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		existingConfig, backingSecret, err := srw.readOrCreateConfigSecret(ctx, namespaceName)
		if err != nil {
			return fmt.Errorf("mcpvirtualserver failed to read config secret: %w", err)
		}

		existingConfig.VirtualServers = virtualServers
		updated, err := yaml.Marshal(existingConfig)
		if err != nil {
			return fmt.Errorf("mcpvirtualserver failed to marshal config: %w", err)
		}

		backingSecret.StringData[configFileName] = string(updated)
		return srw.Client.Update(ctx, backingSecret)
	})
}

// readOrCreateConfigSecret reads the config secret or creates it if it doesn't exist.
// It returns the parsed BrokerConfig and the Secret object (for subsequent updates).
//
// This method handles a Kubernetes Secret quirk: when reading a Secret, the actual
// content is in Data ([]byte), not StringData (which is write-only). We copy Data
// to StringData so the caller can modify StringData and call Update().
//
// If the secret doesn't exist, an empty one is created. If creation fails with
// AlreadyExists (race condition), the existing secret is fetched instead.
func (srw *SecretReaderWriter) readOrCreateConfigSecret(ctx context.Context, namespaceName types.NamespacedName) (*BrokerConfig, *corev1.Secret, error) {
	srw.Logger.Info("SecretReaderWriter readOrCreateConfigSecret")
	configSecret := &corev1.Secret{}
	err := srw.Client.Get(ctx, namespaceName, configSecret)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("failed to read config secret: %w", err)
		}
		// create empty secret
		configSecret = &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      namespaceName.Name,
				Namespace: namespaceName.Namespace,
				Labels: map[string]string{
					"app":                        "mcp-gateway",
					"mcp.kuadrant.io/aggregated": "true",
					"mcp.kuadrant.io/secret":     "true",
				},
			},
			StringData: map[string]string{
				configFileName: emptyConfigFile,
			},
		}
		if err := srw.Client.Create(ctx, configSecret); err != nil {
			if !errors.IsAlreadyExists(err) {
				return nil, nil, fmt.Errorf("failed to create config secret: %w", err)
			}
			// re-fetch if already exists
			if err := srw.Client.Get(ctx, namespaceName, configSecret); err != nil {
				return nil, nil, fmt.Errorf("failed to get config secret after create: %w", err)
			}
		}
	}

	existingConfig, err := readConfigFromSecret(configSecret)
	if err != nil {
		return nil, nil, err
	}
	return existingConfig, configSecret, nil
}

func readConfigFromSecret(configSecret *corev1.Secret) (*BrokerConfig, error) {
	if configSecret.StringData == nil {
		configSecret.StringData = map[string]string{}
	}
	// copy Data to StringData for update
	if configSecret.Data != nil {
		if _, ok := configSecret.StringData[configFileName]; !ok {
			if data, ok := configSecret.Data[configFileName]; ok {
				configSecret.StringData[configFileName] = string(data)
			}
		}
	}

	existingConfig := &BrokerConfig{}
	if configYAML := configSecret.StringData[configFileName]; configYAML != "" {
		if err := yaml.Unmarshal([]byte(configYAML), existingConfig); err != nil {
			return nil, fmt.Errorf("failed to unmarshal broker config: %w", err)
		}
	}

	return existingConfig, nil
}

// UpsertMCPServer updates or inserts a single MCPServer in the config secret.
// If a server with the same Name already exists, it is replaced. Otherwise, the
// server is appended to the list. This uses a read-modify-write pattern with
// automatic retry on conflict errors. Returns ErrGatewayGuardrailsNotApplied if
// the server has guardrails config IDs but the config has no valid global
// guardrails.
func (srw *SecretReaderWriter) UpsertMCPServer(ctx context.Context, server MCPServer, namespaceName types.NamespacedName) error {
	srw.Logger.Info("SecretReaderWriter UpsertMCPServer", "secret", namespaceName, "name", server.Name)
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		existingConfig, backingSecret, err := srw.readOrCreateConfigSecret(ctx, namespaceName)
		if err != nil {
			return fmt.Errorf("upsert mcpserver failed to read config secret: %w", err)
		}

		if len(server.GuardrailsConfigIDs) > 0 {
			if existingConfig.GlobalGuardrails == nil {
				return fmt.Errorf("%w in %s", ErrGatewayGuardrailsNotApplied, namespaceName)
			}
			if err := existingConfig.GlobalGuardrails.Validate(); err != nil {
				return fmt.Errorf("%w in %s: %w", ErrGatewayGuardrailsNotApplied, namespaceName, err)
			}
		}

		// find and replace existing server, or append if not found
		found := false
		for i, existing := range existingConfig.Servers {

			if existing.Name == server.Name {
				if !server.ConfigChanged(existing) {
					// config unchanged, skip write to avoid unnecessary secret updates
					// that trigger broker config reloads
					srw.Logger.Info("SecretReaderWriter UpsertMCPServer config unchanged, skipping write", "name", server.Name)
					return nil
				}
				existingConfig.Servers[i] = server
				found = true
				break
			}
		}
		if !found {
			existingConfig.Servers = append(existingConfig.Servers, server)
		}

		updated, err := yaml.Marshal(existingConfig)
		if err != nil {
			return fmt.Errorf("upsert mcpserver failed to marshal config: %w", err)
		}
		srw.Logger.Info("SecretReaderWriter total servers now", "total", len(existingConfig.Servers))
		backingSecret.StringData[configFileName] = string(updated)
		return srw.Client.Update(ctx, backingSecret)
	})
}

// RemoveMCPServer removes a single MCPServer by name from managed config secrets
// outside the supplied namespaces.
// This uses a read-modify-write pattern with automatic retry on conflict errors.
func (srw *SecretReaderWriter) RemoveMCPServer(ctx context.Context, serverName string, keepNamespaces ...string) error {
	// read current config so cache lag cannot skip a recently published server
	srw.Logger.Info("SecretReaderWriter RemoveMCPServer")
	secretList := &corev1.SecretList{}
	selector := labels.SelectorFromSet(labels.Set{
		"mcp.kuadrant.io/aggregated": "true",
		"mcp.kuadrant.io/secret":     "true",
	})
	if err := srw.DirectAPIReader.List(ctx, secretList, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return fmt.Errorf("remove mcpserver failed to list config secrets: %w", err)
	}

	var lastErr error
	for i := range secretList.Items {
		backingSecret := &secretList.Items[i]
		if slices.Contains(keepNamespaces, backingSecret.Namespace) {
			continue
		}
		key := client.ObjectKeyFromObject(backingSecret)
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			existingConfig, err := readConfigFromSecret(backingSecret)
			if err != nil {
				return fmt.Errorf("remove mcpserver failed to read config secret: %w", err)
			}

			// skip update if server wasn't in this config
			if !slices.ContainsFunc(existingConfig.Servers, func(s MCPServer) bool {
				return s.Name == serverName
			}) {
				return nil
			}

			existingConfig.Servers = slices.DeleteFunc(existingConfig.Servers, func(s MCPServer) bool {
				return s.Name == serverName
			})
			updated, err := yaml.Marshal(existingConfig)
			if err != nil {
				return fmt.Errorf("remove mcpserver failed to marshal config: %w", err)
			}

			backingSecret.StringData[configFileName] = string(updated)
			err = srw.Client.Update(ctx, backingSecret)
			if errors.IsConflict(err) {
				backingSecret = &corev1.Secret{}
				if readErr := srw.DirectAPIReader.Get(ctx, key, backingSecret); readErr != nil {
					return client.IgnoreNotFound(readErr)
				}
				if !selector.Matches(labels.Set(backingSecret.Labels)) {
					return nil
				}
			}
			return client.IgnoreNotFound(err)
		})
		if err != nil {
			lastErr = err
			srw.Logger.Error("failed to remove server from config secret",
				"error", err, "serverName", serverName, "namespace", key.Namespace)
		}
	}

	return lastErr
}

// WriteGatewayConfig updates both gatewayCACertPEM and globalGuardrails fields
// of the config secret in a single read-modify-write cycle.
func (srw *SecretReaderWriter) WriteGatewayConfig(ctx context.Context, gwCfg *GatewayConfig, namespaceName types.NamespacedName) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		existingConfig, backingSecret, err := srw.readOrCreateConfigSecret(ctx, namespaceName)
		if err != nil {
			return fmt.Errorf("write gateway config failed to read config secret: %w", err)
		}

		caCert := ""
		var guardrails *GuardrailsConfig
		var maxBody int64
		if gwCfg != nil {
			caCert = gwCfg.CACertPEM
			guardrails = gwCfg.Guardrails
			maxBody = gwCfg.MaxBodyBytes
		}

		if existingConfig.GatewayCACertPEM == caCert &&
			globalGuardrailsEqual(existingConfig.GlobalGuardrails, guardrails) &&
			existingConfig.MaxBodyBytes == maxBody {
			return nil
		}

		existingConfig.GatewayCACertPEM = caCert
		existingConfig.GlobalGuardrails = guardrails
		existingConfig.MaxBodyBytes = maxBody
		updated, err := yaml.Marshal(existingConfig)
		if err != nil {
			return fmt.Errorf("write gateway config failed to marshal config: %w", err)
		}

		backingSecret.StringData[configFileName] = string(updated)
		return srw.Client.Update(ctx, backingSecret)
	})
}

// GatewayGuardrailsResolved reports whether WriteGatewayConfig has stored a
// resolved globalGuardrails config in the config secret. A missing secret is
// reported as unresolved.
func (srw *SecretReaderWriter) GatewayGuardrailsResolved(ctx context.Context, namespaceName types.NamespacedName) (bool, error) {
	configSecret := &corev1.Secret{}
	if err := srw.Client.Get(ctx, namespaceName, configSecret); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read config secret: %w", err)
	}
	raw := configSecret.Data[configFileName]
	if s, ok := configSecret.StringData[configFileName]; ok {
		raw = []byte(s)
	}
	cfg := &BrokerConfig{}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return false, fmt.Errorf("failed to unmarshal broker config: %w", err)
	}
	return cfg.GlobalGuardrails != nil, nil
}

// ServerNames returns the names of the servers in a config secret, which are
// the servers that namespace's broker is configured to serve.
func ServerNames(configSecret *corev1.Secret) (map[string]struct{}, error) {
	raw := configSecret.Data[configFileName]
	if s, ok := configSecret.StringData[configFileName]; ok {
		raw = []byte(s)
	}
	cfg := &BrokerConfig{}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal broker config: %w", err)
	}
	names := make(map[string]struct{}, len(cfg.Servers))
	for i := range cfg.Servers {
		names[cfg.Servers[i].Name] = struct{}{}
	}
	return names, nil
}

// globalGuardrailsEqual reports whether two possibly-nil GuardrailsConfig
// values are equivalent, to avoid a no-op Secret update.
func globalGuardrailsEqual(a, b *GuardrailsConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.URL != b.URL || a.Model != b.Model || a.FailMode != b.FailMode {
		return false
	}
	return slices.Equal(a.ConfigIDs, b.ConfigIDs)
}

// DeleteConfig deletes the entire config secret. If the secret doesn't exist,
// this is a no-op and returns nil.
func (srw *SecretReaderWriter) DeleteConfig(ctx context.Context, namespaceName types.NamespacedName) error {
	srw.Logger.Debug("deleting config", "namespacename", namespaceName)
	configSecret := &corev1.Secret{}
	err := srw.Client.Get(ctx, namespaceName, configSecret)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get config secret for deletion: %w", err)
	}
	if err := srw.Client.Delete(ctx, configSecret); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to delete config secret: %w", err)
	}
	return nil
}

// WriteEmptyConfig overwrites the config secret with an empty configuration.
// This clears all servers and virtual servers from the config.
// Uses a read-modify-write pattern with automatic retry on conflict errors.
// If the secret doesn't exist, this is a no-op: there is nothing to clear, and
// creating it would fail in a terminating namespace.
func (srw *SecretReaderWriter) WriteEmptyConfig(ctx context.Context, namespaceName types.NamespacedName) error {
	srw.Logger.Info("SecretReaderWriter WriteEmptyConfig", "secret", namespaceName)
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		backingSecret := &corev1.Secret{}
		if err := srw.Client.Get(ctx, namespaceName, backingSecret); err != nil {
			if errors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("write empty config failed to read config secret: %w", err)
		}

		backingSecret.StringData = map[string]string{configFileName: emptyConfigFile}
		return srw.Client.Update(ctx, backingSecret)
	})
}
