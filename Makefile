# Platform detection
OS := $(shell uname -s | tr '[:upper:]' '[:lower:]')
ARCH := $(shell uname -m | tr '[:upper:]' '[:lower:]')
ifeq ($(ARCH),x86_64)
    ARCH = amd64
endif
ifeq ($(ARCH),aarch64)
    ARCH = arm64
endif

LOG_LEVEL ?= -4

# Container engine
CONTAINER_ENGINE ?= docker
ifeq (podman,$(CONTAINER_ENGINE))
	CONTAINER_ENGINE_EXTRA_FLAGS ?= --load
endif

WAIT_TIME ?=150s
BROKER_ROUTER_NAME ?=mcp-gateway

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
GIT_SHA := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
GIT_DIRTY := $(shell git diff --quiet 2>/dev/null && echo "" || echo "-dirty")
LDFLAGS := -X main.version=$(VERSION) -X main.gitSHA=$(GIT_SHA) -X main.dirty=$(GIT_DIRTY)

.PHONY: print-ldflags
print-ldflags: # print Go LDFLAGS so CI image build steps use the same values as build-image
	@echo $(LDFLAGS)

# Image tag and bundle version derivation (matches kuadrant-operator pattern)
DEFAULT_IMAGE_TAG = latest
is_semantic_version = $(shell echo "$(1)" | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+(-.+)?$$' && echo "true")
version_is_semantic := $(call is_semantic_version,$(VERSION))
ifeq (0.0.0,$(VERSION))
IMAGE_TAG = latest
else ifeq ($(version_is_semantic),true)
IMAGE_TAG = v$(VERSION)
else
IMAGE_TAG ?= $(DEFAULT_IMAGE_TAG)
endif

REGISTRY ?= ghcr.io
ORG ?= kuadrant
IMAGE_TAG_BASE ?= $(REGISTRY)/$(ORG)/mcp-controller
GATEWAY_IMG ?= $(REGISTRY)/$(ORG)/mcp-gateway:$(IMAGE_TAG)


## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)


ENVTEST ?= $(LOCALBIN)/setup-envtest
ENVTEST_K8S_VERSION ?= 1.31.0

# Gateway API version for CRDs
GATEWAY_API_VERSION ?= v1.4.1

# The KIND cluster name must match ./build/kind.mk
KIND_CLUSTER_NAME ?= mcp-gateway
MCP_GATEWAY_NAMESPACE ?= mcp-system

# Detect the namespace where Kuadrant is installed (kuadrant-system for the Kuadrant Operator, mcp-system for standalone Helm).
# Usage in recipes: $(call detect-kuadrant-ns) sets $$KUADRANT_NS
detect-kuadrant-ns = if kubectl get namespace kuadrant-system >/dev/null 2>&1; then KUADRANT_NS=kuadrant-system; else KUADRANT_NS=mcp-system; fi

MCP_GATEWAY_SUBDOMAIN ?= mcp
MCP_GATEWAY_HOST ?= $(MCP_GATEWAY_SUBDOMAIN).127-0-0-1.sslip.io
MCP_GATEWAY_NAME ?= mcp-gateway

# E2E configuration variables
E2E_DOMAIN ?= 127-0-0-1.sslip.io
GATEWAY_CLASS_NAME ?= istio
E2E_PLATFORM ?= kind
GATEWAY_TLS_SECRET ?= mcp-gateway-tls-cert
GATEWAY_TLS_LISTENER_HOSTNAME ?= *.mcp-gateway.local

.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

.PHONY: build clean mcp-broker-router controller

# Build the combined broker and router
mcp-broker-router:
	go build -race -ldflags "$(LDFLAGS)" -o bin/mcp-broker-router ./cmd/mcp-broker-router

# Build the controller
controller:
	go build -race -o bin/mcp-controller ./cmd

# Build all binaries
build: mcp-broker-router controller

# Clean build artifacts
clean:
	rm -rf bin/

# Run the broker/router (standalone mode)
run: mcp-broker-router
	./bin/mcp-broker-router --log-level=${LOG_LEVEL}

# Run the broker and router with debug logging (alias for backwards compatibility)
run-mcp-broker-router: run

# Run the controller (discovers MCP servers from Kubernetes)
run-controller: controller
	./bin/mcp-controller --log-level=${LOG_LEVEL}

# controller-gen version
CONTROLLER_GEN_VERSION ?= v0.20.0

# Install controller-gen
.PHONY: controller-gen
controller-gen: ## Install controller-gen to ./bin/
	@mkdir -p bin
	@if [ ! -f bin/controller-gen ]; then \
		echo "Installing controller-gen $(CONTROLLER_GEN_VERSION)..."; \
		GOBIN=$(shell pwd)/bin go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION); \
	fi

# Generate code (deepcopy, RBAC, etc.)
generate: controller-gen ## Generate code including deepcopy functions
	bin/controller-gen object paths="./api/..."
	bin/controller-gen rbac:roleName=mcp-gateway-role paths="./internal/controller/..." output:dir=config/rbac

# Sync RBAC rules from generated config/rbac/role.yaml to kustomize and helm chart
sync-rbac: generate yq ## Sync generated RBAC rules to kustomize and helm chart
	hack/sync-helm-rbac.sh

# Check if RBAC rules are synchronized across all locations
check-rbac-sync: yq ## Check if kustomize and helm chart RBAC rules match generated RBAC
	@echo "Checking RBAC synchronization..."
	@GENERATED_RULES=$$(bin/yq -o=json '.rules' config/rbac/role.yaml | bin/yq -P 'sort_by(.apiGroups[0], .resources[0])'); \
	HELM_RULES=$$(sed -n '/^rules:/,/^---/p' charts/mcp-gateway/templates/rbac.yaml | sed '1d;$$d' | sed 's/^  //' | bin/yq -o=json '.' | bin/yq -P 'sort_by(.apiGroups[0], .resources[0])'); \
	KUSTOMIZE_RULES=$$(bin/yq 'select(di == 1).rules' config/mcp-gateway/components/controller/rbac-controller.yaml | bin/yq -o=json '.' | bin/yq -P 'sort_by(.apiGroups[0], .resources[0])'); \
	SYNC_ERROR=0; \
	if [ "$$GENERATED_RULES" != "$$HELM_RULES" ]; then \
		echo "Helm chart RBAC rules are out of sync"; \
		SYNC_ERROR=1; \
	fi; \
	if [ "$$GENERATED_RULES" != "$$KUSTOMIZE_RULES" ]; then \
		echo "Kustomize RBAC rules are out of sync"; \
		SYNC_ERROR=1; \
	fi; \
	if [ $$SYNC_ERROR -eq 1 ]; then \
		echo "Run 'make sync-rbac' to update."; \
		exit 1; \
	else \
		echo "RBAC rules are synchronized"; \
	fi

# Run all sync checks
check: check-crd-sync check-rbac-sync ## Check all generated resources are synchronized

# Generate CRDs from Go types
generate-crds: generate ## Generate CRD manifests from Go types
	bin/controller-gen crd paths="./api/..." output:dir=config/crd

# Update Helm chart CRDs from generated ones
update-helm-crds: generate-crds ## Update Helm chart CRDs (run after generate-crds)
	@echo "Copying CRDs to Helm chart..."
	@mkdir -p charts/mcp-gateway/crds
	cp config/crd/mcp.kuadrant.io_*.yaml charts/mcp-gateway/crds/
	@echo "✅ Helm chart CRDs updated"

# Generate all code, CRDs, and sync RBAC and CRDs to kustomize and helm chart
generate-all: update-helm-crds sync-rbac ## Generate code, CRDs, and sync everything
	@echo "All generated resources synchronized"

# Check if CRDs are synchronized between config/crd and charts/
check-crd-sync: ## Check if CRDs are synchronized between config/crd and charts/mcp-gateway/crds
	@echo "Checking CRD synchronization..."
	@if [ ! -d "charts/mcp-gateway/crds" ]; then \
		echo "❌ Helm CRDs directory doesn't exist. Run 'make update-helm-crds'"; \
		exit 1; \
	fi
	@# Only compare actual CRD files, not kustomization.yaml
	@SYNC_ERROR=0; \
	for crd in config/crd/mcp.kuadrant.io_*.yaml; do \
		crd_name=$$(basename "$$crd"); \
		if [ ! -f "charts/mcp-gateway/crds/$$crd_name" ]; then \
			echo "❌ Missing CRD in Helm chart: $$crd_name"; \
			SYNC_ERROR=1; \
		elif ! diff "$$crd" "charts/mcp-gateway/crds/$$crd_name" >/dev/null 2>&1; then \
			echo "❌ CRD differs: $$crd_name"; \
			SYNC_ERROR=1; \
		fi; \
	done; \
	if [ $$SYNC_ERROR -eq 1 ]; then \
		echo ""; \
		echo "Run 'make update-helm-crds' to sync, or 'make generate-all' to regenerate and sync"; \
		exit 1; \
	else \
		echo "✅ CRDs are synchronized"; \
	fi


# Install CRD
install-crd: ## Install MCPServerRegistration and MCPVirtualServer CRDs
	kubectl apply -f config/crd/mcp.kuadrant.io_mcpserverregistrations.yaml
	kubectl apply -f config/crd/mcp.kuadrant.io_mcpvirtualservers.yaml
	kubectl apply -f config/crd/mcp.kuadrant.io_mcpgatewayextensions.yaml

# Deploy mcp-gateway components (controller deploys broker-router via MCPGatewayExtension)
deploy: install-crd deploy-namespaces deploy-controller ## Deploy controller to mcp-system namespace

# Deploy a new gateway httproute and broker instance configured to work with the new gateway
deploy-gateway-instance-helm: install-crd ## Deploy only the broker/router (without controller)

	$(KUBECTL) create ns $(MCP_GATEWAY_NAMESPACE) --dry-run=client -o yaml | kubectl apply -f -
	$(HELM) install mcp-gateway ./charts/mcp-gateway \
  --namespace $(MCP_GATEWAY_NAMESPACE) \
  --set gateway.create=true \
  --set gateway.name=$(MCP_GATEWAY_NAME) \
  --set gateway.namespace=gateway-system \
  --set envoyFilter.create=true \
  --set controller.enabled=false \
  --set envoyFilter.namespace=istio-system \
  --set envoyFilter.name=$(MCP_GATEWAY_NAMESPACE) \
  --set broker.checkInterval=10\
  --set gateway.publicHost=$(MCP_GATEWAY_HOST) \
  --set gateway.nodePort.create=true \
  --set mcpGatewayExtension.gatewayRef.name=$(MCP_GATEWAY_NAME) \
  --set mcpGatewayExtension.gatewayRef.namespace=gateway-system

.PHONY: deploy-redis
deploy-redis: ## deploy redis to mcp-system namespace
	kubectl apply -f config/mcp-gateway/overlays/mcp-system/redis-deployment.yaml -n $(MCP_GATEWAY_NAMESPACE)
	kubectl apply -f config/mcp-gateway/overlays/mcp-system/redis-service.yaml -n $(MCP_GATEWAY_NAMESPACE)
	kubectl rollout status deployment/redis -n $(MCP_GATEWAY_NAMESPACE) --timeout=60s

.PHONY: configure-redis
configure-redis: deploy-redis ## deploy redis and configure MCPGatewayExtension session store
	kubectl create secret generic redis-session-store \
		--from-literal=CACHE_CONNECTION_STRING=redis://redis.$(MCP_GATEWAY_NAMESPACE).svc.cluster.local:6379 \
		-n $(MCP_GATEWAY_NAMESPACE) --dry-run=client -o yaml | kubectl apply -f -
	kubectl label secret redis-session-store mcp.kuadrant.io/secret=true -n $(MCP_GATEWAY_NAMESPACE) --overwrite
	kubectl patch mcpgatewayextension mcp-gateway-extension -n $(MCP_GATEWAY_NAMESPACE) --type=merge \
		-p '{"spec":{"sessionStore":{"secretName":"redis-session-store"}}}'
	kubectl wait --for=condition=Ready mcpgatewayextension/mcp-gateway-extension -n $(MCP_GATEWAY_NAMESPACE) --timeout=$(WAIT_TIME)

# Deploy only the controller
deploy-controller: install-crd ## Deploy only the controller
	kubectl apply -k config/mcp-gateway/overlays/mcp-system/
	@echo "Waiting for controller to be ready..."
	@kubectl wait --for=condition=Available deployment/mcp-gateway-controller -n mcp-system --timeout=$(WAIT_TIME)
	@echo "Waiting for MCPGatewayExtension to be ready..."
	@kubectl wait --for=condition=Ready mcpgatewayextension/mcp-gateway-extension -n mcp-system --timeout=$(WAIT_TIME)
	@echo "Controller and broker-router are ready"

define load-image
	echo "Loading image $(1) into Kind cluster..."
	$(eval TMP_DIR := $(shell mktemp -d))
	$(CONTAINER_ENGINE) save -o $(TMP_DIR)/image.tar $(1) \
	   && KIND_EXPERIMENTAL_PROVIDER=$(CONTAINER_ENGINE) $(KIND) load image-archive $(TMP_DIR)/image.tar --name $(KIND_CLUSTER_NAME) ; \
	   EXITVAL=$$? ; \
	   rm -rf $(TMP_DIR) ;\
	   exit $${EXITVAL}
endef

.PHONY: restart-all
restart-all:
	kubectl rollout restart deployment/$(BROKER_ROUTER_NAME) -n $(MCP_GATEWAY_NAMESPACE) 2>/dev/null || true
	kubectl rollout restart deployment/mcp-gateway-controller -n $(MCP_GATEWAY_NAMESPACE) 2>/dev/null || true

.PHONY: build-and-load-image
build-and-load-image: kind build-image load-image restart-all  ## Build & load router/broker/controller image into the Kind cluster and restart

.PHONY: load-image
load-image: kind ## Load the mcp-gateway image into the kind cluster
	$(call load-image,$(GATEWAY_IMG))
	$(call load-image,$(IMAGE_TAG_BASE):$(IMAGE_TAG))

.PHONY: build-image
build-image: kind ## Build the mcp-gateway image
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) --build-arg LDFLAGS="$(LDFLAGS)" -t $(GATEWAY_IMG) .
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) --file Dockerfile.controller -t $(IMAGE_TAG_BASE):$(IMAGE_TAG) .

# Deploy example MCPServerRegistration
deploy-example: install-crd ## Deploy example MCPServerRegistration resource
	@echo "Waiting for test servers to be ready..."
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-server1 --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-server2 --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-server3 --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-api-key-server --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-custom-path-server --timeout=$(WAIT_TIME) 2>/dev/null || true
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-oidc-server --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=everything-server --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-custom-response --timeout=$(WAIT_TIME)
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-stateless-server --timeout=$(WAIT_TIME) 2>/dev/null || true
	@echo "All test servers ready, deploying MCPServerRegistration resources..."
	kubectl apply -f config/samples/mcpserverregistration-test-servers-base.yaml
	kubectl apply -f config/samples/mcpserverregistration-test-servers-extended.yaml
	@echo "Waiting for broker-router to be ready..."
	@kubectl wait --for=condition=Available deployment/$(BROKER_ROUTER_NAME) -n $(MCP_GATEWAY_NAMESPACE) --timeout=$(WAIT_TIME)

# Deploy example MCPServerRegistration for everything server only
deploy-example-minimal: install-crd ## Deploy MCPServerRegistration for everything server
	@echo "Waiting for everything server to be ready..."
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=everything-server --timeout=$(WAIT_TIME)
	@echo "Deploying MCPServerRegistration for everything server..."
	kubectl apply -f config/samples/mcpserverregistration-everything-server.yaml
	@echo "Waiting for MCPServerRegistration to be ready..."
	@kubectl wait --for=condition=Ready mcpserverregistration/everything-server -n mcp-test --timeout=240s

# Build everything server image only
build-everything-server: ## Build everything server Docker image
	@echo "Building everything server image..."
	cd tests/servers/everything-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-everything-server:latest .

# Build test server Docker images
build-test-servers: ## Build test server Docker images locally
	@echo "Building test server images..."
	cd tests/servers/server1 && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-server1:latest .
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -f tests/servers/server2/Dockerfile -t ghcr.io/kuadrant/mcp-gateway/test-server2:latest .
	cd tests/servers/server3 && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-server3:latest .
	cd tests/servers/api-key-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-api-key-server:latest .
	cd tests/servers/broken-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-broken-server:latest .
	cd tests/servers/custom-path-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-custom-path-server:latest .
	cd tests/servers/oidc-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-oidc-server:latest .
	cd tests/servers/everything-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-everything-server:latest .
	cd tests/servers/custom-response-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-custom-response-server:latest .
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -f tests/servers/user-specific-server/Dockerfile -t ghcr.io/kuadrant/mcp-gateway/test-user-specific-server:latest .
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -f tests/servers/stateless-server/Dockerfile -t ghcr.io/kuadrant/mcp-gateway/test-stateless-server:latest .
	cd tests/servers/a2a-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-a2a-server:latest .

# Build conformance server Docker image
.PHONY: build-conformance-server
build-conformance-server: ## Build conformance server Docker image locally
	@echo "Building conformance server image..."
	cd tests/servers/conformance-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-conformance-server:latest .

# Load test server images into Kind cluster
kind-load-test-servers: kind build-test-servers ## Build test server images locally and load them into Kind
	@echo "Loading test server images into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-server1:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-server2:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-server3:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-api-key-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-broken-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-custom-path-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-oidc-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-everything-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-custom-response-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-user-specific-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-stateless-server:latest)
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-a2a-server:latest)

# TEST_SERVER_IMAGE_REPO/TAG and TEST_SERVER_IMAGES live in build/ci-node.mk
# so the baked CI node image tag hashes them

# pull pre-built images straight into containerd on the kind node, in parallel,
# avoiding both the local rebuild and the docker save + kind load tax.
# each image gets one retry to ride out transient registry hiccups.
define pull-images-into-kind
	@set -e; pids=""; \
	for img in $(1); do \
		ref="$(TEST_SERVER_IMAGE_REPO)/$$img:$(TEST_SERVER_IMAGE_TAG)"; \
		echo "Pulling $$ref into Kind node..."; \
		( $(CONTAINER_ENGINE) exec $(KIND_CLUSTER_NAME)-control-plane \
			ctr -n k8s.io images pull "$$ref" >/dev/null \
			|| { echo "Retrying pull of $$ref..."; sleep 2; \
				$(CONTAINER_ENGINE) exec $(KIND_CLUSTER_NAME)-control-plane \
					ctr -n k8s.io images pull "$$ref" >/dev/null; } ) & \
		pids="$$pids $$!"; \
	done; \
	rc=0; \
	for pid in $$pids; do wait "$$pid" || rc=1; done; \
	if [ "$$rc" -ne 0 ]; then echo "ERROR: failed to pull one or more test server images"; exit 1; fi
endef

.PHONY: kind-pull-test-servers
kind-pull-test-servers: ## Pull pre-built test server images from ghcr.io into Kind
	$(call pull-images-into-kind,$(TEST_SERVER_IMAGES))
	@echo "Test server images pulled"

.PHONY: kind-pull-tls-server
kind-pull-tls-server: ## Pull pre-built TLS test server image from ghcr.io into Kind
	$(call pull-images-into-kind,test-tls-server)

# Load everything server image into Kind cluster
kind-load-everything-server: kind build-everything-server ## Load everything server image into Kind cluster
	@echo "Loading everything server image into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-everything-server:latest)

# Load conformance server image into Kind cluster
.PHONY: kind-load-conformance-server
kind-load-conformance-server: kind build-conformance-server ## Load conformance server image into Kind cluster
	@echo "Loading conformance server image into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-conformance-server:latest)

# Build TLS test server Docker image
.PHONY: build-tls-server
build-tls-server: ## Build TLS test server Docker image locally
	@echo "Building TLS test server image..."
	cd tests/servers/tls-server && $(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -t ghcr.io/kuadrant/mcp-gateway/test-tls-server:latest .

# Load TLS test server image into Kind cluster
.PHONY: kind-load-tls-server
kind-load-tls-server: kind build-tls-server ## Build TLS test server image locally and load it into Kind
	@echo "Loading TLS test server image into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-tls-server:latest)

# How test server images reach the Kind cluster: "build" (default) builds them
# locally and loads via kind load, "pull" fetches the pre-built images published
# to ghcr.io on merges to main, "baked" skips loading entirely because the
# cluster was created from the baked CI node image (build/ci-node/Dockerfile)
# that already carries them. CI uses pull or baked unless the change touches
# tests/servers/** or internal/tests/**, which are not published from PRs.
TEST_SERVER_IMAGE_SOURCE ?= build

.PHONY: load-test-servers load-tls-server
ifeq ($(TEST_SERVER_IMAGE_SOURCE),pull)
load-test-servers: kind-pull-test-servers
load-tls-server: kind-pull-tls-server
else ifeq ($(TEST_SERVER_IMAGE_SOURCE),build)
load-test-servers: kind-load-test-servers
load-tls-server: kind-load-tls-server
else ifeq ($(TEST_SERVER_IMAGE_SOURCE),baked)
load-test-servers:
	@echo "Test server images pre-seeded in the baked CI node image, skipping load"
load-tls-server:
	@echo "TLS test server image pre-seeded in the baked CI node image, skipping load"
else
$(error TEST_SERVER_IMAGE_SOURCE must be "build", "pull" or "baked", got "$(TEST_SERVER_IMAGE_SOURCE)")
endif

# Deploy TLS test server with cert-manager CA chain
.PHONY: deploy-tls-test-server
deploy-tls-test-server: load-tls-server cert-manager-install ## Deploy TLS test server with cert-manager certificates
	@echo "Setting up cert-manager CA and issuing TLS certificate..."
	$(KUBECTL) apply -f config/test-servers/namespace.yaml
	$(KUBECTL) apply -f config/test-servers/tls-server-cert-manager.yaml
	@$(KUBECTL) wait --for=condition=Ready certificate/private-ca -n cert-manager --timeout=60s
	@$(KUBECTL) wait --for=condition=Ready certificate/mcp-gateway-tls-cert -n gateway-system --timeout=60s
	@$(KUBECTL) wait --for=condition=Ready certificate/tls-test-server-cert -n mcp-test --timeout=60s
	@echo "Deploying TLS test server..."
	$(KUBECTL) apply -f config/test-servers/tls-server-deployment.yaml
	@$(KUBECTL) wait --for=condition=available --timeout=120s deployment/mcp-tls-server -n mcp-test
	@echo "TLS test server ready"

# NeMo guardrails + judge-model simulator, only used by [Full,NemoGuardrails] e2e specs
.PHONY: deploy-nemo-guardrails-test-servers
deploy-nemo-guardrails-test-servers: ## Deploy NeMo guardrails and llm-d-inference-sim test servers
	$(KUBECTL) apply -f config/test-servers/namespace.yaml
	$(KUBECTL) apply -k config/test-servers/nemo-guardrails/
	@$(KUBECTL) wait --for=condition=available --timeout=300s deployment/llm-d-inference-sim -n mcp-test
	@$(KUBECTL) wait --for=condition=available --timeout=300s deployment/nemo-guardrails-custom -n mcp-test
	@echo "NeMo guardrails test servers ready"

# Deploy everything server only (for local dev)
deploy-everything-server: kind-load-everything-server ## Deploy only the everything server for local dev
	@echo "Deploying everything server..."
	kubectl apply -f config/test-servers/namespace.yaml
	kubectl apply -f config/test-servers/everything-server-deployment.yaml -n mcp-test
	kubectl apply -f config/test-servers/everything-server-service.yaml -n mcp-test
	kubectl apply -f config/test-servers/everything-server-httproute.yaml -n mcp-test

# Build and load stateless server image
.PHONY: build-stateless-server
build-stateless-server: ## Build stateless server Docker image
	@echo "Building stateless server image..."
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -f tests/servers/stateless-server/Dockerfile -t ghcr.io/kuadrant/mcp-gateway/test-stateless-server:latest .

.PHONY: kind-load-stateless-server
kind-load-stateless-server: kind build-stateless-server ## Load stateless server image into Kind cluster
	@echo "Loading stateless server image into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-stateless-server:latest)

# Deploy stateless server only (for dual-protocol demo)
.PHONY: deploy-stateless-server
deploy-stateless-server: kind-load-stateless-server ## Deploy the stateless test server for dual-protocol demo
	@echo "Deploying stateless server..."
	kubectl apply -f config/test-servers/namespace.yaml
	kubectl apply -f config/test-servers/stateless-server-deployment.yaml -n mcp-test
	kubectl apply -f config/test-servers/stateless-server-service.yaml -n mcp-test
	kubectl apply -f config/test-servers/stateless-server-httproute.yaml -n mcp-test
	@echo "Waiting for stateless server to be ready..."
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-stateless-server --timeout=$(WAIT_TIME)
	@echo "Deploying MCPServerRegistration for stateless server..."
	kubectl apply -f demos/dual-protocol/mcpserverregistration-stateless.yaml
	@echo "Waiting for MCPServerRegistration to be ready..."
	@kubectl wait --for=condition=Ready mcpserverregistration/stateless-server -n mcp-test --timeout=240s

# Build and load user-specific server image
.PHONY: build-user-specific-server
build-user-specific-server: ## Build user-specific server Docker image
	@echo "Building user-specific server image..."
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) -f tests/servers/user-specific-server/Dockerfile -t ghcr.io/kuadrant/mcp-gateway/test-user-specific-server:latest .

.PHONY: kind-load-user-specific-server
kind-load-user-specific-server: kind build-user-specific-server ## Load user-specific server image into Kind cluster
	@echo "Loading user-specific server image into Kind cluster..."
	$(call load-image,ghcr.io/kuadrant/mcp-gateway/test-user-specific-server:latest)

.PHONY: deploy-user-specific-server
deploy-user-specific-server: kind-load-user-specific-server ## Deploy the user-specific test server
	@echo "Deploying user-specific server..."
	kubectl apply -f config/test-servers/namespace.yaml
	kubectl apply -f config/test-servers/user-specific-server-deployment.yaml -n mcp-test
	@echo "Waiting for user-specific server to be ready..."
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=mcp-test-user-specific-server --timeout=$(WAIT_TIME)
	@echo "Deploying HTTPRoute and MCPServerRegistration for user-specific server..."
	kubectl apply -f config/test-servers/user-specific-server-httproute.yaml -n mcp-test
	kubectl apply -f config/test-servers/user-specific-server-mcpserverregistration.yaml
	@echo "Waiting for MCPServerRegistration to be ready..."
	@kubectl wait --for=condition=Ready mcpserverregistration/test-user-specific-server -n mcp-test --timeout=240s

# Deploy test servers
deploy-test-servers: kind-load-test-servers ## Deploy test MCP servers for local testing
	@echo "Deploying test MCP servers..."
	kubectl apply -k config/test-servers/
	@echo "Patching OIDC-enabled MCP server to be able to connect to Keycloak..."
	@kubectl create configmap mcp-gateway-keycloak-cert -n mcp-test --from-file=keycloak.crt=./out/certs/ca.crt 2>/dev/null || true
	@kubectl wait --for=condition=Programmed gateway/mcp-gateway -n gateway-system --timeout=${WAIT_TIME}
	@export GATEWAY_ADDRESS=$$(kubectl get gateway/mcp-gateway -n gateway-system -o jsonpath='{.status.addresses[0].value}'); \
	  export GATEWAY_IP=$$(./utils/resolve_ip.sh $$GATEWAY_ADDRESS); \
	  if [ -z "$$GATEWAY_IP" ]; then exit 1; fi; \
	  echo "Gateway IP: $$GATEWAY_IP"; \
	  kubectl patch deployment mcp-oidc-server -n mcp-test --type='json' -p="$$(cat config/keycloak/patch-hostaliases.json | envsubst)"

# Deploy conformance server
.PHONY: deploy-conformance-server
deploy-conformance-server: kind-load-conformance-server ## Deploy conformance MCP server
	@echo "Deploying conformance MCP server..."
	kubectl apply -k config/test-servers/conformance-server/
	@echo "Waiting for conformance server to be ready..."
	@kubectl wait --for=condition=Available deployment -n mcp-test -l app=conformance-server --timeout=60s
	@echo "Conformance server ready, deploying MCPServerRegistration resource..."
	kubectl apply -f config/samples/mcpserverregistration-conformance-server.yaml
	@echo "Waiting for MCPServerRegistration to be Ready..."
	@kubectl wait --for=condition=Ready mcpsr/conformance-server -n mcp-test --timeout=120s

# Generate e2e gateway configs from templates
.PHONY: generate-e2e-config
generate-e2e-config: ## Generate e2e gateway configs from templates (E2E_DOMAIN=..., GATEWAY_CLASS_NAME=..., E2E_PLATFORM=kind|openshift)
	@echo "Generating e2e config with E2E_DOMAIN=$(E2E_DOMAIN), GATEWAY_CLASS_NAME=$(GATEWAY_CLASS_NAME), E2E_PLATFORM=$(E2E_PLATFORM)"
	@export E2E_DOMAIN=$(E2E_DOMAIN) GATEWAY_CLASS_NAME=$(GATEWAY_CLASS_NAME) GATEWAY_TLS_SECRET=$(GATEWAY_TLS_SECRET) GATEWAY_TLS_LISTENER_HOSTNAME=$(GATEWAY_TLS_LISTENER_HOSTNAME) && \
	  envsubst < config/e2e/gateway-1.yaml.template > config/e2e/gateway-1.yaml && \
	  envsubst < config/e2e/gateway-2.yaml.template > config/e2e/gateway-2.yaml && \
	  envsubst < config/e2e/gateway-elicitation.yaml.template > config/e2e/gateway-elicitation.yaml && \
	  envsubst < config/e2e/gateway-shared.yaml.template > config/e2e/gateway-shared.yaml
	@cp config/e2e/kustomization-$(E2E_PLATFORM).yaml config/e2e/kustomization.yaml
	@echo "E2E config generated successfully"

# Deploy e2e test gateways (two separate gateways for multi-gateway testing)
.PHONY: deploy-e2e-gateways
deploy-e2e-gateways: generate-e2e-config ## Deploy two gateways for e2e multi-gateway tests
	@echo "Deploying e2e test gateways..."
	kubectl apply -k config/e2e/
	@echo "Waiting for e2e-1 to be programmed..."
	@kubectl wait --for=condition=Programmed gateway/e2e-1 -n gateway-system --timeout=$(WAIT_TIME)
	@echo "Waiting for e2e-2 to be programmed..."
	@kubectl wait --for=condition=Programmed gateway/e2e-2 -n gateway-system --timeout=$(WAIT_TIME)
	@echo "Waiting for e2e-elicitation to be programmed..."
	@kubectl wait --for=condition=Programmed gateway/e2e-elicitation -n gateway-system --timeout=$(WAIT_TIME)
	@echo "Waiting for shared gateway to be programmed..."
	@kubectl wait --for=condition=Programmed gateway/shared-gateway -n gateway-system --timeout=$(WAIT_TIME)
	@echo "E2E gateways ready: e2e-1, e2e-2, e2e-elicitation, and shared-gateway"

# Deploy e2e gateways for OpenShift
.PHONY: deploy-e2e-gateways-openshift
deploy-e2e-gateways-openshift: ## Deploy e2e gateways for OpenShift (requires E2E_DOMAIN env var)
	@if [ -z "$(E2E_DOMAIN)" ] || [ "$(E2E_DOMAIN)" = "127-0-0-1.sslip.io" ]; then \
		echo "Error: E2E_DOMAIN must be set to your OpenShift cluster domain"; \
		echo "Example: make deploy-e2e-gateways-openshift E2E_DOMAIN=apps.my-cluster.example.com"; \
		exit 1; \
	fi
	$(MAKE) deploy-e2e-gateways E2E_DOMAIN=$(E2E_DOMAIN) GATEWAY_CLASS_NAME=openshift-default E2E_PLATFORM=openshift

# Build and push container image TODO we have this and build-image lets just use one
docker-build: ## Build container image locally
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) --build-arg LDFLAGS="$(LDFLAGS)" -t $(GATEWAY_IMG) .
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) --file Dockerfile.controller -t $(IMAGE_TAG_BASE):$(IMAGE_TAG) .

.PHONY: docker-push
docker-push: ## Push container images to registry
	$(CONTAINER_ENGINE) push $(GATEWAY_IMG)
	$(CONTAINER_ENGINE) push $(IMAGE_TAG_BASE):$(IMAGE_TAG)

# Common reload steps
define reload-image
	@docker tag mcp-gateway:local $(GATEWAY_IMG)
	@$(call load-image,$(GATEWAY_IMG))
endef

.PHONY: reload-controller
reload-controller: build kind ## Build, load to Kind, and restart controller
	$(CONTAINER_ENGINE) build $(CONTAINER_ENGINE_EXTRA_FLAGS) --file Dockerfile.controller -t $(IMAGE_TAG_BASE):$(IMAGE_TAG) .
	$(call load-image,$(IMAGE_TAG_BASE):$(IMAGE_TAG))
	@kubectl rollout restart -n $(MCP_GATEWAY_NAMESPACE) deployment/mcp-gateway-controller
	@kubectl rollout status -n $(MCP_GATEWAY_NAMESPACE) deployment/mcp-gateway-controller --timeout=60s

.PHONY: reload-broker
reload-broker: build docker-build kind ## Build, load to Kind, and restart broker
	$(call reload-image)
	@kubectl rollout restart -n $(MCP_GATEWAY_NAMESPACE) deployment/$(BROKER_ROUTER_NAME)
	@kubectl rollout status -n $(MCP_GATEWAY_NAMESPACE) deployment/$(BROKER_ROUTER_NAME) --timeout=60s

.PHONY: reload
reload: build docker-build kind ## Build, load to Kind, and restart both controller and broker
	$(call reload-image)
	@kubectl rollout restart -n $(MCP_GATEWAY_NAMESPACE) deployment/mcp-gateway-controller deployment/$(BROKER_ROUTER_NAME)
	@kubectl rollout status -n $(MCP_GATEWAY_NAMESPACE) deployment/mcp-gateway-controller --timeout=60s
	@kubectl rollout status -n $(MCP_GATEWAY_NAMESPACE) deployment/$(BROKER_ROUTER_NAME) --timeout=60s

##@ Build

# Build multi-platform image
docker-buildx: ## Build multi-platform container image
	$(CONTAINER_ENGINE) buildx build --platform linux/amd64,linux/arm64 $(CONTAINER_ENGINE_EXTRA_FLAGS) -t mcp-gateway:local .

# Download dependencies
deps:
	go mod download

# Update dependencies
update:
	go mod tidy
	go get -u ./...

# Lint

.PHONY: fmt
fmt:
	find . -name '*.go' ! -name '*deepcopy*.go' ! -path './vendor/*' -print0 | xargs -0 goimports -w

.PHONY: vet
vet:
	go vet $$(go list ./... | grep -v /zz_generated)

.PHONY: golangci-lint
golangci-lint:
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	elif [ -f bin/golangci-lint ]; then \
		bin/golangci-lint run ./...; \
	else \
		"$(MAKE)" golangci-lint-bin && bin/golangci-lint run ./...; \
	fi

KUBE_API_LINTER_VERSION ?= v0.0.0-20261030144752-d90122c89087

##@ Linting

.PHONY: kube-api-linter
kube-api-linter: bin/golangci-lint-kube-api-linter ## Run kube-api-linter on API types
	bin/golangci-lint-kube-api-linter run --config .golangci-kube-api-linter.yml ./api/...

bin/golangci-lint-kube-api-linter:
	@echo "Installing kube-api-linter $(KUBE_API_LINTER_VERSION)..."
	GOBIN=$(shell pwd)/bin go install sigs.k8s.io/kube-api-linter/cmd/golangci-lint-kube-api-linter@$(KUBE_API_LINTER_VERSION)

# To install cspell, do `npm install -g cspell@latest`.
# If this reports "Unknown word" for valid spellings, do
# `cspell --words-only --unique . | sort --ignore-case >> project-words.txt`
# to add new words to the list.
.PHONY: spell
spell:
	cspell --quiet .

.PHONY: lint-go
lint-go: check-gofmt check-goimports check-newlines fmt vet golangci-lint kube-api-linter ## Run Go linting and style checks
	@echo "All Go lint checks passed!"

.PHONY: lint
lint: lint-go spell ## Run all linting and style checks
	@echo "All lint checks passed!"

# Code style checks
.PHONY: check-style
check-style: check-gofmt check-goimports check-newlines

.PHONY: check-gofmt
check-gofmt:
	@echo "Checking gofmt..."
	@if [ -n "$$(gofmt -s -l . | grep -v '^vendor/' | grep -v '\.deepcopy\.go')" ]; then \
		echo "Files need gofmt -s:"; \
		gofmt -s -l . | grep -v '^vendor/' | grep -v '\.deepcopy\.go'; \
		echo "Run 'make fmt' to fix."; \
		exit 1; \
	fi

.PHONY: check-goimports
check-goimports:
	@echo "Checking goimports..."
	@if [ -n "$$(goimports -l . | grep -v '^vendor/' | grep -v '\.deepcopy\.go')" ]; then \
		echo "Files need goimports:"; \
		goimports -l . | grep -v '^vendor/' | grep -v '\.deepcopy\.go'; \
		echo "Run 'make fmt' to fix."; \
		exit 1; \
	fi

.PHONY: check-newlines
check-newlines:
	@set -e; \
	echo "Checking for missing EOF newlines..."; \
	LINT_FILES=$$(git ls-files | \
		git check-attr --stdin linguist-generated | grep -Ev ': (set|true)$$' | cut -d: -f1 | \
		git check-attr --stdin linguist-vendored  | grep -Ev ': (set|true)$$' | cut -d: -f1 | \
		grep -Ev '^(third_party/|.github|docs/)' | \
		grep -v '\.ai$$' | \
		grep -v '\.svg$$'); \
	FAIL=0; \
	for x in $$LINT_FILES; do \
		if [ -f "$$x" ]; then \
			if [ -s "$$x" ] && [ -n "$$(tail -c 1 "$$x")" ]; then \
				echo "Missing newline at end of file: $$x"; \
				echo "Try fixing with 'make fix-newlines'"; \
				FAIL=1; \
			fi; \
		fi; \
	done; \
	exit $$FAIL

.PHONY: fix-newlines
fix-newlines:
	@echo "Fixing missing EOF newlines..."
	@LINT_FILES=$$(git ls-files | \
		git check-attr --stdin linguist-generated | grep -Ev ': (set|true)$$' | cut -d: -f1 | \
		git check-attr --stdin linguist-vendored  | grep -Ev ': (set|true)$$' | cut -d: -f1 | \
		grep -Ev '^(third_party/|.github|docs/)' | \
		grep -v '\.ai$$' | \
		grep -v '\.svg$$'); \
	for x in $$LINT_FILES; do \
		if [ -f "$$x" ]; then \
			if [ -s "$$x" ] && [ -n "$$(tail -c 1 "$$x")" ]; then \
				echo "" >> "$$x"; \
				echo "Fixed: $$x"; \
			fi; \
		fi; \
	done


##@ Testing

test-unit: ## Run unit tests
	go test -v -race ./...

.PHONY: test-controller-integration
test-controller-integration: envtest ginkgo gateway-api-crds ## Run controller integration tests
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" $(GINKGO) -v --race -tags=integration ./internal/controller


.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

.PHONY: gateway-api-crds
gateway-api-crds: ## Download Gateway API CRDs for integration tests
	@mkdir -p config/crd/gateway-api
	@if [ ! -f config/crd/gateway-api/standard.yaml ]; then \
		echo "Downloading Gateway API CRDs $(GATEWAY_API_VERSION)..."; \
		curl -sL https://github.com/kubernetes-sigs/gateway-api/releases/download/$(GATEWAY_API_VERSION)/standard-install.yaml -o config/crd/gateway-api/standard.yaml; \
	fi

.PHONY: tools
tools: ## Install all required tools (kind, helm, kustomize, yq, istioctl, controller-gen) to ./bin/
	@echo "Checking and installing required tools to ./bin/ ..."
	@if [ -f bin/kind ]; then echo "[OK] kind already installed"; else echo "Installing kind..."; "$(MAKE)" -s kind; fi
	@if [ -f bin/helm ]; then echo "[OK] helm already installed"; else echo "Installing helm..."; "$(MAKE)" -s helm; fi
	@if [ -f bin/kustomize ]; then echo "[OK] kustomize already installed"; else echo "Installing kustomize..."; "$(MAKE)" -s kustomize; fi
	@if [ -f bin/yq ]; then echo "[OK] yq already installed"; else echo "Installing yq..."; "$(MAKE)" -s yq; fi
	@if [ -f bin/istioctl ]; then echo "[OK] istioctl already installed"; else echo "Installing istioctl..."; "$(MAKE)" -s istioctl; fi
	@if [ -f bin/controller-gen ]; then echo "[OK] controller-gen already installed"; else echo "Installing controller-gen..."; "$(MAKE)" -s controller-gen; fi
	@echo "All tools ready!"

.PHONY: local-env-setup
local-env-setup: setup-cluster-base ## Setup complete local demo environment with Kind, Istio, MCP Gateway, and test servers
	@echo "========================================="
	@echo "Setting up Local Demo Environment"
	@echo "========================================="
	"$(MAKE)" deploy-gateway
	"$(MAKE)" deploy-local
	"${MAKE}" add-jwt-key
	# Deploy everything server (2025), stateless server (2026), and user-specific server
	"$(MAKE)" deploy-everything-server
	"$(MAKE)" deploy-example-minimal
	"$(MAKE)" deploy-stateless-server
	"$(MAKE)" deploy-user-specific-server
	@"$(MAKE)" -s local-env-setup-complete-message


.PHONY: local-env-setup-complete-message
local-env-setup-complete-message:
	@echo ""
	@echo "========================================="
	@echo "Local environment setup complete"
	@echo ""
	@echo "MCP Gateway is available at:"
	@echo "  http://$(MCP_GATEWAY_HOST):$(KIND_HOST_PORT_MCP_GATEWAY)/mcp"
	@echo ""
	@echo "Run 'make urls' to see all service URLs."
	@echo "Run 'make info' for more setup info."
	@echo "(Optional) Run 'make envoy-admin-forward' to access the Envoy Admin UI."
	@echo "========================================="

.PHONY: local-bare-setup
local-bare-setup: setup-cluster-base ## Setup minimal cluster infrastructure (no MCP components)
	@echo "Bare cluster setup complete (no MCP components deployed)"

.PHONY: local-env-teardown
local-env-teardown: ## Tear down the local Kind cluster
	"$(MAKE)" kind-delete-cluster


.PHONY: add-jwt-key
add-jwt-key: #add the public key needed to validate any incoming jwt based headers such as x-mcp-authorized
	@kubectl apply -f config/mcp-system/trusted-header-public-key.yaml -n $(MCP_GATEWAY_NAMESPACE)
	@kubectl patch mcpgatewayextension mcp-gateway-extension -n $(MCP_GATEWAY_NAMESPACE) --type='merge' \
		-p='{"spec":{"trustedHeadersKey":{"secretName":"trusted-headers-public-key"}}}'

.PHONY: dev
dev: ## Setup cluster for local development (binaries run on host)
	"$(MAKE)" dev-setup
	@echo ""
	@echo "Ready for local development! Run these in separate terminals:"
	@echo "  1. make run-mcp-broker-router"
	@echo "  2. make dev-gateway-forward"
	@echo "  (Optional) Run 'make envoy-admin-forward' to access the Envoy Admin UI."
	@echo ""
	@echo "Then test with: make dev-test"

##@ Getting Started

.PHONY: info
info: ## Show quick setup info and useful commands
	@"$(MAKE)" -s -f build/info.mk info-impl

##@ Inspection

.PHONY: urls
urls: ## Show all available service URLs
	@"$(MAKE)" -s -f build/inspect.mk urls-impl

.PHONY: status
status: ## Show status of all MCP components
	@"$(MAKE)" -s -f build/inspect.mk status-impl


##@ Verify

RATCHET ?= $(LOCALBIN)/ratchet
RATCHET_VERSION ?= v0.11.4

.PHONY: ratchet
ratchet: $(LOCALBIN) ## Download ratchet locally if necessary.
	@if [ ! -f $(RATCHET) ]; then \
		echo "Installing ratchet $(RATCHET_VERSION)..."; \
		GOBIN=$(LOCALBIN) go install github.com/sethvargo/ratchet@$(RATCHET_VERSION); \
	fi

.PHONY: ratchet-pin
ratchet-pin: ratchet ## Pin GitHub Actions to commit SHAs.
	$(RATCHET) pin $$(find .github/workflows \( -name '*.yaml' -o -name '*.yml' \) ! -name 'issue-triage.yaml')

.PHONY: ratchet-update-all
ratchet-update-all: ratchet ## Update all pinned GitHub Actions to latest SHAs.
	$(RATCHET) update $$(find .github/workflows \( -name '*.yaml' -o -name '*.yml' \) ! -name 'issue-triage.yaml')

.PHONY: verify-ratchet
verify-ratchet: ratchet ## Verify GitHub Actions are pinned to commit SHAs.
	$(RATCHET) lint $$(find .github/workflows \( -name '*.yaml' -o -name '*.yml' \) ! -name 'issue-triage.yaml')

##@ Tools

.PHONY: istioctl
istioctl: ## Download and install istioctl
	@"$(MAKE)" -s -f build/istio.mk istioctl-impl

.PHONY: cert-manager-install
cert-manager-install: ## Install cert-manager for TLS certificate management
	@echo "Installing Cert-manager"
	@"$(MAKE)" -s -f build/cert-manager.mk cert-manager-install-impl

.PHONY: keycloak-install
keycloak-install: ## Install Keycloak IdP for development
	@echo "Installing Keycloak - using official image with dev-file database"
	@"$(MAKE)" -s -f build/keycloak.mk keycloak-install-impl

.PHONY: keycloak-status
keycloak-status: ## Show Keycloak URLs, credentials, and OIDC endpoints
	@"$(MAKE)" -s -f build/keycloak.mk keycloak-status-impl

.PHONY: kuadrant-install
kuadrant-install: ## Install Kuadrant operator for API gateway policies
	@"$(MAKE)" -s -f build/kuadrant.mk kuadrant-install-impl

.PHONY: kuadrant-install-local
kuadrant-install-local: load-image kuadrant-install ## Install Kuadrant and have it deploy the locally built MCP Gateway images
	kubectl set env deployment/kuadrant-operator-controller-manager -n $(KUADRANT_NAMESPACE) \
		RELATED_IMAGE_MCP_GATEWAY=$(IMAGE_TAG_BASE):$(IMAGE_TAG) \
		RELATED_IMAGE_MCP_GATEWAY_BROKER=$(GATEWAY_IMG)
	kubectl rollout status deployment/kuadrant-operator-controller-manager -n $(KUADRANT_NAMESPACE) --timeout=$(WAIT_TIME)
# the operator creates its controller asynchronously, and kubectl wait fails on a missing resource
	@for i in $$(seq 1 30); do kubectl get deployment/mcp-gateway-controller -n $(KUADRANT_NAMESPACE) >/dev/null 2>&1 && break; sleep 5; done
	kubectl get deployment/mcp-gateway-controller -n $(KUADRANT_NAMESPACE)
	kubectl wait deployment/mcp-gateway-controller -n $(KUADRANT_NAMESPACE) --timeout=$(WAIT_TIME) \
		--for=jsonpath='{.spec.template.spec.containers[0].image}'=$(IMAGE_TAG_BASE):$(IMAGE_TAG)
# the tag does not change between builds, so restart to pick up a new one
	kubectl rollout restart deployment/mcp-gateway-controller -n $(KUADRANT_NAMESPACE)
	kubectl rollout status deployment/mcp-gateway-controller -n $(KUADRANT_NAMESPACE) --timeout=$(WAIT_TIME)
# last, so a failure above keeps the local controller running
# skipped when both use the same namespace, since that controller is the operator's own
	if [ "$(MCP_GATEWAY_NAMESPACE)" != "$(KUADRANT_NAMESPACE)" ]; then \
		if kubectl get deployment/mcp-gateway-controller -n $(MCP_GATEWAY_NAMESPACE) >/dev/null 2>&1; then \
			kubectl scale deployment/mcp-gateway-controller -n $(MCP_GATEWAY_NAMESPACE) --replicas=0; \
		fi; \
	else \
		echo "skipping scale-down: the gateway and Kuadrant share namespace $(KUADRANT_NAMESPACE)"; \
	fi

.PHONY: kuadrant-status
kuadrant-status: ## Show Kuadrant operator status and available CRDs
	@"$(MAKE)" -s -f build/kuadrant.mk kuadrant-status-impl

.PHONY: kuadrant-configure
kuadrant-configure: ## Apply Kuadrant configuration from config/kuadrant
	@"$(MAKE)" -s -f build/kuadrant.mk kuadrant-configure-impl

##@ Debug

.PHONY: envoy-admin-forward
envoy-admin-forward: ## Port-forward the Envoy admin UI to localhost:15000
	@echo "Envoy Admin UI available at: http://localhost:15000"
	@kubectl port-forward -n gateway-system deployment/mcp-gateway-istio 15000:15000

.PHONY: debug-envoy
debug-envoy: ## Enable debug logging for Istio gateway
	@"$(MAKE)" -s -f build/debug.mk debug-envoy-impl

.PHONY: istio-clusters
istio-clusters: ## Show all registered clusters in the gateway
	@"$(MAKE)" -s -f build/istio-debug.mk istio-clusters-impl

.PHONY: istio-config
istio-config: ## Show all proxy configurations
	@"$(MAKE)" -s -f build/istio-debug.mk istio-config-impl

.PHONY: debug-envoy-off
debug-envoy-off: ## Disable debug logging for Istio gateway
	@"$(MAKE)" -s -f build/debug.mk debug-envoy-off-impl

.PHONY: logs
logs: ## Tail Istio gateway logs
	@"$(MAKE)" -s -f build/debug.mk debug-logs-gateway-impl

-include build/*.mk

##@ OpenTelemetry Observability Stack

OTEL_COLLECTOR_HOST ?= otel-collector.observability.svc.cluster.local
OTEL_COLLECTOR_GRPC ?= rpc://$(OTEL_COLLECTOR_HOST):4317
OTEL_COLLECTOR_HTTP ?= http://$(OTEL_COLLECTOR_HOST):4318
ISTIO_TRACING ?= 0
AUTH_TRACING ?= 0

.PHONY: otel
otel: ## Deploy OpenTelemetry observability stack. Use ISTIO_TRACING=1, AUTH_TRACING=1.
	kubectl apply -f examples/otel/namespace.yaml -f examples/otel/tempo.yaml -f examples/otel/loki.yaml -f examples/otel/otel-collector.yaml -f examples/otel/grafana.yaml
	@kubectl wait --for=condition=Available deployment -n observability --all --timeout=120s
ifeq ($(ISTIO_TRACING),1)
	kubectl apply -f examples/otel/istio-telemetry.yaml
	kubectl patch istio default --type='merge' \
		-p='{"spec":{"values":{"meshConfig":{"accessLogFile":"/dev/stdout","enableTracing":true,"defaultConfig":{"tracing":{}},"extensionProviders":[{"name":"tempo-otlp","opentelemetry":{"port":4317,"service":"$(OTEL_COLLECTOR_HOST)"}}]}}}}'
	@sleep 5
endif
	kubectl set env deployment/mcp-gateway -n $(MCP_GATEWAY_NAMESPACE) \
		OTEL_EXPORTER_OTLP_ENDPOINT="$(OTEL_COLLECTOR_HTTP)" OTEL_EXPORTER_OTLP_INSECURE="true"
	@kubectl rollout status deployment/mcp-gateway -n $(MCP_GATEWAY_NAMESPACE) --timeout=120s
ifeq ($(AUTH_TRACING),1)
	@if ! kubectl get authorino -n kuadrant-system 2>/dev/null | grep -q authorino; then \
		$(MAKE) auth-example-setup; \
	fi
	@AUTHORINO_NAME=$$(kubectl get authorino -n kuadrant-system -o jsonpath='{.items[0].metadata.name}'); \
	kubectl patch authorino "$$AUTHORINO_NAME" -n kuadrant-system --type='merge' \
		-p='{"spec":{"tracing":{"endpoint":"$(OTEL_COLLECTOR_GRPC)","insecure":true}}}'
	@kubectl rollout status deployment/authorino -n kuadrant-system --timeout=120s
	kubectl apply -f https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/main/example/prometheus-operator-crd/monitoring.coreos.com_servicemonitors.yaml
	kubectl apply -f https://raw.githubusercontent.com/prometheus-operator/prometheus-operator/main/example/prometheus-operator-crd/monitoring.coreos.com_podmonitors.yaml
	kubectl patch kuadrant kuadrant -n kuadrant-system --type='merge' \
		-p='{"spec":{"observability":{"enable":true,"dataPlane":{"defaultLevels":[{"debug":"true"}],"httpHeaderIdentifier":"x-request-id"},"tracing":{"defaultEndpoint":"$(OTEL_COLLECTOR_GRPC)","insecure":true}}}}'
	kubectl rollout restart deployment/kuadrant-operator-controller-manager -n kuadrant-system
	@kubectl rollout status deployment/kuadrant-operator-controller-manager -n kuadrant-system --timeout=120s
	@sleep 30
	@kubectl get envoyfilter -n gateway-system | grep -q tracing && echo "EnvoyFilter for tracing: OK" || echo "WARNING: tracing EnvoyFilter not found"
	@kubectl get wasmplugin kuadrant-mcp-gateway -n gateway-system -o jsonpath='{.spec.pluginConfig.services.tracing-service}' 2>/dev/null | grep -q tracing && echo "WasmPlugin tracing-service: OK" || echo "WARNING: tracing-service not found"
endif
	@echo "OTEL stack deployed. Run 'make otel-forward' for port-forwards."

.PHONY: otel-delete
otel-delete: ## Delete OpenTelemetry observability stack
	-kubectl delete -f examples/otel/istio-telemetry.yaml --ignore-not-found
	-kubectl patch istio default --type='merge' \
		-p='{"spec":{"values":{"meshConfig":{"enableTracing":false,"defaultConfig":{"tracing":null},"extensionProviders":null}}}}'
	-kubectl delete -f examples/otel/grafana.yaml -f examples/otel/otel-collector.yaml -f examples/otel/loki.yaml -f examples/otel/tempo.yaml -f examples/otel/namespace.yaml --ignore-not-found

.PHONY: otel-status
otel-status: ## Show status of OpenTelemetry observability stack
	@kubectl get pods -n observability 2>/dev/null || echo "Namespace 'observability' not found. Run 'make otel' to deploy."

.PHONY: otel-forward
otel-forward: ## Port-forward Grafana (3000)
	@echo "Grafana: http://localhost:3000"
	@kubectl port-forward -n observability svc/grafana 3000:3000


.PHONY: testwithcoverage
testwithcoverage:
	go test -race ./... -coverprofile=coverage.out

.PHONY: coverage
coverage: testwithcoverage
	@echo "test coverage: $(shell go tool cover -func coverage.out | grep total | awk '{print substr($$3, 1, length($$3)-1)}')"

.PHONY: htmlcov
htmlcov: coverage
	go tool cover -html=coverage.out
