IMG ?= ghcr.io/praxis-proxy/gateway-controller:latest

# kind-up builds and loads this tag rather than IMG, so a local kind cluster
# is never accidentally running an image meant for a registry.
KIND_CLUSTER_NAME ?= gateway-controller-dev
KIND_IMG ?= gateway-controller:dev
# IPv6-primary dual-stack cluster for the IPv6 e2e spec (kind-up-ipv6).
KIND_CLUSTER_NAME_IPV6 ?= gateway-controller-ipv6

KUBECTL ?= kubectl

CONTAINER_ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)

.PHONY: all
all: build

.PHONY: require-container-engine
require-container-engine:
	@if [ -z "$(CONTAINER_ENGINE)" ]; then \
		echo "ERROR: No container engine found. Install podman or docker"; \
		exit 1; \
	fi

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

##@ Development

# CRD and object generation read ./api/... rather than ./...: controller-gen
# walks the filesystem instead of expanding Go patterns, so a recursive root
# path descends into examples/praxis-core-consumer and loads it as its own
# module. All CRD and object markers live under api/.
#
# RBAC is generated once per API layer rather than once for the whole tree.
# The two layers are sibling packages, so each path selects one of them
# without having to exclude the other.
#
# The praxis core path is the same one a downstream controller importing
# this layer runs, which makes config/rbac/role.yaml the reference copy of
# the praxis core role: a change to its RBAC markers shows up there for
# review before it can reach a consumer.
.PHONY: manifests
manifests: controller-gen ## Generate CRD and RBAC manifests.
	$(CONTROLLER_GEN) crd paths="./api/..." output:crd:artifacts:config=config/crd/bases
	$(CONTROLLER_GEN) rbac:roleName=manager-role paths="./pkg/controller/praxis/..." \
		output:rbac:artifacts:config=config/rbac
	$(CONTROLLER_GEN) rbac:roleName=aigateway-manager-role paths="./pkg/controller/aigateway/..." \
		output:rbac:artifacts:config=config/rbac/aigateway

.PHONY: generate
generate: controller-gen ## Generate deepcopy implementations.
	$(CONTROLLER_GEN) object paths="./api/..."

# The verify-* targets are intended for CI against a clean checkout, and are
# run individually so a failure names the step that produced it. They check
# untracked files too: new generated output would otherwise pass unnoticed.
.PHONY: verify-manifests
verify-manifests: manifests ## Fail if generated manifests are not committed.
	$(call verify-clean,config,manifests)

.PHONY: verify-generate
verify-generate: generate ## Fail if generated deepcopy code is not committed.
	$(call verify-clean,'*zz_generated*',generate)

# Covers the nested example module too. A root-only tidy leaves it resolving
# shared dependencies at versions it does not list, which fails every target
# that loads it.
GO_MOD_FILES := go.mod go.sum \
                examples/praxis-core-consumer/go.mod \
                examples/praxis-core-consumer/go.sum

.PHONY: verify-tidy
verify-tidy: tidy ## Fail if go.mod or go.sum are not tidy, in either module.
	$(call verify-clean,$(GO_MOD_FILES),tidy)

# The praxis core layer can be imported as a library by downstream controllers
# (docs/PRAXIS_CORE_IMPORT.md). examples/praxis-core-consumer is a nested
# module that consumes it the way they do, so a break in the contract — an
# unexported symbol, a changed signature, a package moved back under
# internal/, drifted CRDs or RBAC — fails here rather than in their
# repository.
.PHONY: verify-praxis-core-consumer
verify-praxis-core-consumer: controller-gen ## Fail if the praxis core layer cannot be consumed as a module.
	$(MAKE) -C examples/praxis-core-consumer all CONTROLLER_GEN=$(CONTROLLER_GEN)

.PHONY: verify
verify: verify-manifests verify-generate verify-tidy verify-praxis-core-consumer ## Run all verify-* targets.

# verify-clean fails when pathspec $1 has uncommitted or untracked changes,
# naming the make target $2 that regenerates it.
define verify-clean
@out="$$(git status --porcelain --untracked-files=all -- $(1))"; \
if [ -n "$$out" ]; then \
	echo "$(1) is out of date; run 'make $(2)' and commit the result:"; \
	echo "$$out"; \
	exit 1; \
fi
endef

.PHONY: fmt
fmt: ## Format Go sources.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: lint
lint: golangci-lint ## Run golangci-lint.
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint and apply fixes.
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify the golangci-lint configuration.
	$(GOLANGCI_LINT) config verify

.PHONY: lint-extra
lint-extra: actionlint shellcheck ## Lint things Go tooling does not cover.
	$(ACTIONLINT)
	$(SHELLCHECK) hack/*.sh

.PHONY: tidy
tidy: ## Tidy go.mod and go.sum, including the nested example module.
	go mod tidy
	cd examples/praxis-core-consumer && go mod tidy

##@ Test

GINKGO_PARALLEL ?= false
GINKGO_PROCS ?= 2
GINKGO_FLAGS := -v --race --randomize-all --randomize-suites
ifeq ($(GINKGO_PARALLEL),true)
	GINKGO_FLAGS += -p --procs=$(GINKGO_PROCS)
endif

.PHONY: test
test: verify lint lint-extra test-unit test-integration kind-up test-e2e ## Run comprehensive test suite (all checks).
	@echo "✅ All checks passed!"

# Unit tests are hermetic: no cluster, no envtest binaries, no network.
.PHONY: test-unit
test-unit: ## Run unit tests.
	go test -race -v $(GO_TEST_FLAGS) ./api/... ./cmd/... ./pkg/...

.PHONY: test-integration
test-integration: manifests generate setup-envtest ginkgo ## Run integration tests against envtest.
	@K8S_VERSION="$(ENVTEST_K8S_VERSION)"; \
	if [ -z "$$K8S_VERSION" ]; then echo "ERROR: Failed to detect Kubernetes version"; exit 1; fi; \
	KUBEBUILDER_ASSETS="$$("$(ENVTEST)" use "$$K8S_VERSION" --bin-dir "$(LOCALBIN)" -p path)" || { \
		echo "ERROR: Failed to locate envtest assets for Kubernetes $$K8S_VERSION"; exit 1; \
	}; \
	if [ -z "$$KUBEBUILDER_ASSETS" ]; then \
		echo "ERROR: envtest reported no asset path for Kubernetes $$K8S_VERSION"; exit 1; \
	fi; \
	export KUBEBUILDER_ASSETS; \
	echo "$(GINKGO) $(GINKGO_FLAGS) ./test/integration/..."; \
	$(GINKGO) $(GINKGO_FLAGS) ./test/integration/...

# PRAXIS_IMAGE overrides the Praxis runtime for the Proxy resources the e2e
# suite authors itself. It has no default here: unset, the suite falls back to
# the digest pinned in pkg/controller/aigateway, which is also the image the
# AIGateway controller renders, so the tests and the product cannot drift onto
# different runtimes. It does not reach the deployed manager, which kind-up
# installs with no image override, so a Proxy rendered from an AIGateway always
# runs the pinned default. make exports command-line and environment
# definitions to recipes, so both of these reach the suite without the target
# naming the variable:
#   make test-e2e PRAXIS_IMAGE=ghcr.io/praxis-proxy/praxis@sha256:...
#   PRAXIS_IMAGE=ghcr.io/praxis-proxy/praxis@sha256:... make test-e2e

# Pinned curl 8.9.1 the IPv6-primary spec drives ClusterIP traffic with.
# Override for local builds or mirroring.
E2E_CLIENT_IMAGE ?= curlimages/curl@sha256:8addc281f0ea517409209f76832b6ddc2cabc3264feb1ebbec2a2521ffad24e4

# The published default image has no OTLP exporter. A supplied image must
# already be available to the cluster, just like a PRAXIS_IMAGE override.
ifeq ($(strip $(PRAXIS_OTEL_IMAGE)),)
PRAXIS_OTEL_IMAGE := gateway-controller-praxis-otel:v0.8.0
test-e2e: load-praxis-otel
endif

.PHONY: build-praxis-otel
build-praxis-otel: require-container-engine ## Build the pinned Praxis runtime with OTLP export for tests.
	$(CONTAINER_ENGINE) build -t "$(PRAXIS_OTEL_IMAGE)" -f test/e2e/praxis-otel.Containerfile test/e2e

.PHONY: load-praxis-otel
load-praxis-otel: build-praxis-otel kind ## Load the OTLP test runtime into the selected kind cluster.
	@set -eu; \
	provider="$$(basename "$(CONTAINER_ENGINE)")"; \
	if [ "$$provider" = podman ]; then \
		archive="$$(mktemp -t praxis-otel-XXXXXX.tar)"; \
		trap 'rm -f "$$archive"' EXIT; \
		"$(CONTAINER_ENGINE)" tag "localhost/$(PRAXIS_OTEL_IMAGE)" "docker.io/library/$(PRAXIS_OTEL_IMAGE)"; \
		"$(CONTAINER_ENGINE)" save -o "$$archive" "docker.io/library/$(PRAXIS_OTEL_IMAGE)"; \
		KIND_EXPERIMENTAL_PROVIDER=podman "$(KIND)" load image-archive "$$archive" --name "$(KIND_CLUSTER_NAME)"; \
	else \
		"$(KIND)" load docker-image "$(PRAXIS_OTEL_IMAGE)" --name "$(KIND_CLUSTER_NAME)"; \
	fi

.PHONY: test-e2e
test-e2e: ginkgo ## Run e2e tests against a kind cluster (see kind-up).
	E2E_CLIENT_IMAGE="$(E2E_CLIENT_IMAGE)" PRAXIS_OTEL_IMAGE="$(PRAXIS_OTEL_IMAGE)" \
		$(GINKGO) $(GINKGO_FLAGS) --timeout=30m ./test/e2e/...

.PHONY: coverage
coverage: setup-envtest ## Run unit and integration tests with coverage.
	@K8S_VERSION="$(ENVTEST_K8S_VERSION)"; \
	if [ -z "$$K8S_VERSION" ]; then echo "ERROR: Failed to detect Kubernetes version"; exit 1; fi; \
	KUBEBUILDER_ASSETS="$$("$(ENVTEST)" use "$$K8S_VERSION" --bin-dir "$(LOCALBIN)" -p path)" || { \
		echo "ERROR: Failed to locate envtest assets for Kubernetes $$K8S_VERSION"; exit 1; \
	}; \
	if [ -z "$$KUBEBUILDER_ASSETS" ]; then \
		echo "ERROR: envtest reported no asset path for Kubernetes $$K8S_VERSION"; exit 1; \
	fi; \
	export KUBEBUILDER_ASSETS; \
	go test -coverprofile=cover.out -covermode=atomic -coverpkg=./api/...,./pkg/... \
		./api/... ./cmd/... ./pkg/... ./test/integration/... && \
	go tool cover -func=cover.out | tail -1

KIND_CONFIG ?= hack/kind-config.yaml

.PHONY: kind-up
kind-up: kind ## Create a kind cluster with the manager built and deployed.
	$(MAKE) docker-build IMG=$(KIND_IMG)
	IMG=$(KIND_IMG) CONTAINER_ENGINE=$(CONTAINER_ENGINE) KIND=$(KIND) \
		KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) KIND_CONFIG=$(KIND_CONFIG) bash hack/setup-kind.sh

.PHONY: kind-up-ipv6
kind-up-ipv6: kind ## Create an IPv6-primary dual-stack kind cluster with the manager deployed.
	$(MAKE) kind-up KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME_IPV6) KIND_CONFIG=hack/kind-config-ipv6.yaml

.PHONY: kind-down
kind-down: kind ## Delete the kind cluster.
	IMG=$(KIND_IMG) CONTAINER_ENGINE=$(CONTAINER_ENGINE) KIND=$(KIND) \
		KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) bash hack/teardown-kind.sh

.PHONY: kind-down-ipv6
kind-down-ipv6: kind ## Delete the IPv6-primary kind cluster.
	$(MAKE) kind-down KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME_IPV6)

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build the manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run the manager against the configured cluster.
	go run cmd/main.go

.PHONY: docker-build
docker-build: require-container-engine ## Build the manager image.
	$(CONTAINER_ENGINE) build -t ${IMG} .

.PHONY: docker-push
docker-push: require-container-engine ## Push the manager image.
	$(CONTAINER_ENGINE) push ${IMG}

##@ Deployment

.PHONY: install
install: manifests kustomize ## Install the CRDs into the target cluster.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Remove the CRDs from the target cluster.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy the manager to the target cluster.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -
	cd config/manager && $(KUSTOMIZE) edit set image controller=ghcr.io/praxis-proxy/gateway-controller:latest

.PHONY: undeploy
undeploy: kustomize ## Remove the manager from the target cluster.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
# go install rejects a relative GOBIN, and a relative symlink target would
# resolve against the link's own directory, so normalise an override once here
# rather than at each use. Prefixing CURDIR rather than calling abspath leaves
# the value as a single word; abspath splits on whitespace.
override LOCALBIN := $(if $(filter /%,$(LOCALBIN)),$(LOCALBIN),$(CURDIR)/$(LOCALBIN))
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint
ENVTEST ?= $(LOCALBIN)/setup-envtest
KUSTOMIZE ?= $(LOCALBIN)/kustomize
ACTIONLINT ?= $(LOCALBIN)/actionlint
SHELLCHECK ?= $(LOCALBIN)/shellcheck
KIND ?= $(LOCALBIN)/kind
GINKGO ?= $(LOCALBIN)/ginkgo

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.23.0
GOLANGCI_LINT_VERSION ?= v2.16.0
KUSTOMIZE_VERSION ?= v5.8.2
ACTIONLINT_VERSION ?= v1.7.12
SHELLCHECK_VERSION ?= v0.12.0
KIND_VERSION ?= v0.33.0
# Resolved from go.mod so ginkgo version matches the test suite
GINKGO_VERSION ?= $(call gomodver,github.com/onsi/ginkgo/v2)
# Resolved from go.mod so the envtest tooling cannot drift from the libraries
# it must match.
ENVTEST_VERSION ?= $(call gomodver,sigs.k8s.io/controller-runtime)
ENVTEST_K8S_VERSION ?= $(shell printf '%s' '$(call gomodver,k8s.io/api)' | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

# Recheck managed tools when their pins change, even if the symlink already exists.
.PHONY: $(filter $(LOCALBIN)/kustomize,$(KUSTOMIZE))
.PHONY: $(filter $(LOCALBIN)/golangci-lint,$(GOLANGCI_LINT))
.PHONY: $(filter $(LOCALBIN)/shellcheck,$(SHELLCHECK))

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Install kustomize.
$(KUSTOMIZE): | $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

# shellcheck ships per-OS/arch tarballs rather than as a Go module, so it
# cannot use go-install-tool.
.PHONY: shellcheck
shellcheck: $(SHELLCHECK) ## Install shellcheck.
$(SHELLCHECK): | $(LOCALBIN)
	@set -e; \
	if [ -f "$@-$(SHELLCHECK_VERSION)" ]; then \
		ln -sf "$@-$(SHELLCHECK_VERSION)" "$@"; \
		exit 0; \
	fi; \
	rm -f "$@"; \
	os="$$(uname -s | tr '[:upper:]' '[:lower:]')" ;\
	arch="$$(uname -m)"; [ "$$arch" = "arm64" ] && arch=aarch64 ;\
	echo "Downloading shellcheck $(SHELLCHECK_VERSION) ($$os.$$arch)" ;\
	curl -sSL "https://github.com/koalaman/shellcheck/releases/download/$(SHELLCHECK_VERSION)/shellcheck-$(SHELLCHECK_VERSION).$$os.$$arch.tar.xz" \
		| tar xJ -C "$(LOCALBIN)" --strip-components=1 "shellcheck-$(SHELLCHECK_VERSION)/shellcheck" ;\
	mv "$(LOCALBIN)/shellcheck" "$@-$(SHELLCHECK_VERSION)" ;\
	ln -sf "$@-$(SHELLCHECK_VERSION)" "$@"

.PHONY: actionlint
actionlint: $(ACTIONLINT) ## Install actionlint.
$(ACTIONLINT): | $(LOCALBIN)
	$(call go-install-tool,$(ACTIONLINT),github.com/rhysd/actionlint/cmd/actionlint,$(ACTIONLINT_VERSION))


.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Install controller-gen.
$(CONTROLLER_GEN): | $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Install golangci-lint.
$(GOLANGCI_LINT): | $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST.
	@K8S_VERSION="$(ENVTEST_K8S_VERSION)"; \
	if [ -z "$$K8S_VERSION" ]; then echo "ERROR: Failed to detect Kubernetes version"; exit 1; fi; \
	echo "Setting up envtest binaries for Kubernetes version $$K8S_VERSION..."; \
	"$(ENVTEST)" use $$K8S_VERSION --bin-dir "$(LOCALBIN)" -p path > /dev/null || { \
		echo "Error: Failed to set up envtest binaries for version $$K8S_VERSION."; \
		exit 1; \
	}

# Check cached links against the pins on every run. Leave explicit tool paths alone.
.PHONY: $(filter $(LOCALBIN)/setup-envtest,$(ENVTEST))
.PHONY: $(filter $(LOCALBIN)/kind,$(KIND))
.PHONY: $(filter $(LOCALBIN)/ginkgo,$(GINKGO))

.PHONY: envtest
envtest: $(ENVTEST) ## Install setup-envtest locally if necessary.
$(ENVTEST): | $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: kind
kind: $(KIND) ## Install kind locally if necessary.
$(KIND): | $(LOCALBIN)
	$(call go-install-tool,$(KIND),sigs.k8s.io/kind,$(KIND_VERSION))

.PHONY: ginkgo
ginkgo: $(GINKGO) ## Install ginkgo locally if necessary.
$(GINKGO): | $(LOCALBIN)
	$(call go-install-tool,$(GINKGO),github.com/onsi/ginkgo/v2/ginkgo,$(GINKGO_VERSION))

# go-install-tool installs $2@$3 as $1-$3 and links $1 to it, so that changing
# a pinned version reinstalls rather than silently reusing the old binary.
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$(1)-$(3)" "$(1)"
endef
