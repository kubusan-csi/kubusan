# SPDX-License-Identifier: Apache-2.0

# Image URL to use all building/pushing image targets
IMG ?= kubusan:latest
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.29.0

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.16.5
# release-0.17 fetched kubebuilder-tools from the deprecated GCS bucket (401);
# release-0.20 uses the envtest-releases index on GitHub.
ENVTEST_VERSION ?= release-0.20
GOLANGCI_LINT_VERSION ?= v2.15.0

## Tool Binaries
KUBECTL ?= kubectl
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
ENVTEST ?= $(LOCALBIN)/setup-envtest-$(ENVTEST_VERSION)
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Set CONTAINER_PLATFORMS=--all-platforms to see if this static list needs to grow
CONTAINER_TOOL ?= podman
CONTAINER_PLATFORMS ?= --platform=linux/amd64,linux/ppc64le,linux/s390x,linux/arm64

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Build

.PHONY: build
build: .generate.timestamp vet lint bin/kubusan ## Generate files and build the KubuSAN image locally.

# Even though bin/kubusan is a real file, we don't want to spell out all of
# the .go file dependencies; it's easier to just run go build unconditionally.
.PHONY: bin/kubusan
bin/kubusan: ## Build just the KubuSAN image, locally or in a container.
	go build -mod=vendor --ldflags "-s -w" -a -o bin/kubusan cmd/main.go

.PHONY: container
container: ## Build a single-arch KubuSAN container, for testing.
	$(CONTAINER_TOOL) build -t $(IMG) .

.PHONY: container-multiarch
container-multiarch: ## Build a multi-arch KubuSAN container, for release.
	$(CONTAINER_TOOL) manifest create --amend $(IMG)
	$(CONTAINER_TOOL) build $(CONTAINER_PLATFORMS) --manifest $(IMG) .

# The OpenShift Console plugin (issue #385): consoleplugin/web/dist is
# built by node/webpack and checked in so the Go pipeline stays
# node-free; the Containerfile's plugin-assets stage rebuilds it for
# the image with the release version (PLUGIN_VERSION, issue #383).
# Run this after changing anything under consoleplugin/web and commit
# the result; CI's console-plugin job enforces the match
# (make console-plugin-check reproduces the gate locally).
.PHONY: console-plugin
console-plugin: ## Rebuild the console plugin dist (needs node >= 22.18 and npm).
	cd consoleplugin/web && npm ci --no-audit --no-fund && npm run verify

.PHONY: console-plugin-check
console-plugin-check: ## Verify the checked-in console plugin dist matches the build.
	./hack/check-console-plugin-dist.sh

.PHONY: console-plugin-selftest
console-plugin-selftest: ## Selftest the dist gate: location change passes, meaningful change fails.
	bash hack/test-check-console-plugin-dist.sh

# The console dashboard enabler embeds the canonical dashboard
# (issue #495) because go:embed cannot reach deploy/; CI's
# console-plugin job enforces the match (see
# hack/check-console-dashboard.sh).
.PHONY: console-dashboard-check
console-dashboard-check: ## Verify the embedded console dashboard matches deploy/kubernetes/metrics/dashboard.yaml.
	./hack/check-console-dashboard.sh

##@ Development

.PHONY: generate
generate: controller-gen .generate.timestamp ## Regenerate the YAML and Go files derived from the API types and RBAC markers.

GROUPVERSION_INFO=api/v1alpha1/groupversion_info.go
CRD_TYPES:=$(wildcard api/v1alpha1/*_types.go)

.generate.timestamp: $(CONTROLLER_GEN) $(GROUPVERSION_INFO) $(CRD_TYPES) ## Generate ClusterRole and CustomResourceDefinition YAML, and corresponding DeepCopy*() methods.
	$(CONTROLLER_GEN) \
		object:headerFile="hack/header.go.txt" \
		crd:headerFile="hack/header.yaml.txt" \
		rbac:roleName=kubusan-manager-role,headerFile="hack/header.yaml.txt" \
		output:crd:artifacts:config=deploy/kubernetes/crd \
		output:rbac:artifacts:config=deploy/kubernetes/rbac \
		paths="./..."
	touch $@

.PHONY: fmt
fmt: ## Run go fmt.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

# WATCH_NAMESPACE is required because the config package resolves
# config.Namespace during package init (tests fail without it).
GO_TEST_ENV = WATCH_NAMESPACE=$${WATCH_NAMESPACE:-kubusan-system} KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"

.PHONY: test-unit
test-unit: vet lint envtest ## Run unit tests.
	$(GO_TEST_ENV) go test ./...

.PHONY: test-cover
test-cover: vet lint envtest ## Run unit tests writing a coverage profile (cover.out).
	$(GO_TEST_ENV) go test ./... -covermode=atomic -coverprofile=cover.out
	go tool cover -func=cover.out | tail -1

.PHONY: test-e2e
test-e2e: vet lint ## Run end-to-end tests (tests/run.sh all).
	tests/run.sh all

.PHONY: lint
lint: golangci-lint ## Run the golangci-lint linter.
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run the golangci-lint linter and perform fixes.
	$(GOLANGCI_LINT) run --fix

.PHONY: tidy
tidy:  ## Clean up go.mod.
	go mod tidy

.PHONY: vendor
vendor: tidy  ## Update the vendor directory.
	go mod vendor

##@ Dependencies

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,${GOLANGCI_LINT_VERSION})

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary (ideally with version)
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f $(1) ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
GOBIN=$(LOCALBIN) go install -mod=readonly $${package} ;\
mv "$$(echo "$(1)" | sed "s/-$(3)$$//")" $(1) ;\
}
endef

##@ Operator bundle (OperatorHub)

# bundle/ is generated from deploy/kubernetes through the config/operator
# overlay; see docs/5-operator.md before editing anything here.
BUNDLE_VERSION ?= 0.25.12
BUNDLE_IMAGE ?= ghcr.io/kubusan-csi/kubusan:v$(BUNDLE_VERSION)
BUNDLE_IMG ?= localhost/kubusan-bundle:v$(BUNDLE_VERSION)
OPERATOR_SDK_VERSION ?= v1.42.3
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk-$(OPERATOR_SDK_VERSION)

.PHONY: operands
operands: ## Regenerate the operator's embedded operand manifests.
	hack/generate-operands.sh

.PHONY: bundle
bundle: ## Regenerate the OLM bundle, the extras and the embedded operands.
	hack/generate-bundle.sh --version $(BUNDLE_VERSION) --image $(BUNDLE_IMAGE) $(if $(BUNDLE_REPLACES),--replaces $(BUNDLE_REPLACES),)

.PHONY: bundle-build
bundle-build: bundle ## Build the operator bundle image $(BUNDLE_IMG).
	$(CONTAINER_TOOL) build -t $(BUNDLE_IMG) -f bundle.Dockerfile .

.PHONY: bundle-validate
bundle-validate: bundle $(OPERATOR_SDK) ## Validate the bundle against OperatorHub requirements.
# Same optional-check selection as the verified docs/6-public-migration.md
# Step 3 run ('name in (...)' — operator-sdk >= 1.40 replaced --select-all).
# The weaker --select-optional name=operatorhub let OperatorHub-CI complaints
# through that this stricter set catches locally.
	$(OPERATOR_SDK) bundle validate bundle --select-optional 'name in (operatorhubv2,operatorhub,community,capabilities,categories)' --optional-values k8s-version=1.31

.PHONY: operator-sdk
operator-sdk: $(OPERATOR_SDK) ## Download operator-sdk.
$(OPERATOR_SDK): | $(LOCALBIN)
	@[ -f $@ ] || { \
	set -e; \
	echo "Downloading operator-sdk $(OPERATOR_SDK_VERSION)" ;\
	curl -fL --retry 3 "https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_linux_amd64" -o "$@.tmp" || { rm -f "$@.tmp" ; exit 1 ; } ;\
	echo "887a3bb0d63ccc4ca47a522d0c8ffac56d9d5246f6a2bd886b4ed23eb2e2672f  $@.tmp" | sha256sum -c - ;\
	chmod +x "$@.tmp" ;\
	mv "$@.tmp" $@ ;\
	}
