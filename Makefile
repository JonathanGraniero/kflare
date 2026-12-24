# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# ENVTEST_K8S_VERSION is the Kubernetes version the envtest suites run against.
# kflare supports 1.34 and newer; CI also runs the suites on the newest release.
ENVTEST_K8S_VERSION ?= 1.34.1

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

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

##@ Development

.PHONY: codegen
codegen: ## Generate the API types of the kinds in generator/generator.yaml from cloudflare-go v7 (kflare-gen).
	go run ./generator

## The api-schemas commit generator/openapi comes from: the last openapi.json before the release of the
## cloudflare-go v7 that go.mod requires (v7.12.0, 2026-10-01). Move it with the SDK.
API_SCHEMAS_COMMIT ?= 7350e99238483c77d6379e1f4217c770433a4563
API_SCHEMAS_URL = https://raw.githubusercontent.com/cloudflare/api-schemas/$(API_SCHEMAS_COMMIT)

.PHONY: sync-spec
sync-spec: ## Rewrite generator/openapi from Cloudflare's OpenAPI spec at API_SCHEMAS_COMMIT (downloads 27 MB).
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	curl -sSfL -o "$$tmp/openapi.json" "$(API_SCHEMAS_URL)/openapi.json"; \
	curl -sSfL -o generator/openapi/LICENSE "$(API_SCHEMAS_URL)/LICENSE"; \
	go run ./generator sync-spec -from "$$tmp/openapi.json" \
		-source "https://github.com/cloudflare/api-schemas/blob/$(API_SCHEMAS_COMMIT)/openapi.json" \
		-config generator/generator.yaml -config generator/testdata/generator.yaml

.PHONY: manifests
manifests: codegen controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: codegen controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: fix
fix: ## Run go fix against code.
	go fix ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt fix vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
# Installs the manager with the Helm chart (needs helm) on the kind cluster in
# the current context ($KIND_CLUSTER names it for image loading). The Cloudflare specs also need CF_API_TOKEN and
# CF_ACCOUNT_ID, and CF_E2E_ZONE for Zone/DNSRecord; without them they skip.
.PHONY: test-e2e
test-e2e: kind ## Run the e2e suite against a kind cluster (and Cloudflare, when credentials are set).
	KIND=$(KIND) go test ./test/e2e/ -v -ginkgo.v -timeout 45m

# The e2e suite's upgrade specs: they install the chart of UPGRADE_FROM, by default the newest vX.Y.Z tag in HEAD's
# history, on the kind cluster in the current context, apply that release's test/e2e/testdata/upgrade.yaml, upgrade
# the chart to this checkout's and check every resource. With CF_API_TOKEN, CF_ACCOUNT_ID and CF_E2E_ZONE set, the
# resources reach Cloudflare. The tags must be fetched (git fetch --tags).
UPGRADE_FROM ?= $(shell git tag --merged HEAD --list --sort=-v:refname 'v*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$$' | \
	head -n 1)
.PHONY: test-e2e-upgrade
test-e2e-upgrade: kind ## Run the e2e suite's upgrade from the last release against a kind cluster (and Cloudflare).
	@test -n "$(UPGRADE_FROM)" || { echo "no release tag in HEAD's history: git fetch --tags, or set UPGRADE_FROM" >&2; \
		exit 1; }
	KIND=$(KIND) KFLARE_E2E_UPGRADE_FROM=$(UPGRADE_FROM) go test ./test/e2e/ -v -ginkgo.v -timeout 45m

# Runs the image in IMG in Docker against an envtest API server and reports its CPU and memory (hack/sizing), such
# as after make docker-build; SIZING_ARGS adds the command's flags (go run ./hack/sizing -h lists them).
.PHONY: sizing
sizing: envtest ## Measure the controller image's CPU and memory, for the chart's resources.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go run ./hack/sizing -image $(IMG) $(SIZING_ARGS)

# Builds the manager and times how long it takes to reconcile every resource once, with one reconcile at a time and
# with several, against an envtest API server and a stand-in for Cloudflare (hack/resync); RESYNC_ARGS adds the
# command's flags (go run ./hack/resync -h lists them).
.PHONY: resync
resync: envtest build ## Time a full resync with one reconcile at a time and with several (hack/resync).
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go run ./hack/resync -manager bin/manager $(RESYNC_ARGS)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter & yamllint
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

# govulncheck reports the known vulnerabilities in the modules and the Go standard library that kflare's code calls.
# The standard library's are those of the Go that runs it: CI runs it with the newest Go 1.26, which the Dockerfile's
# golang:1.26 builder also uses. VULNCHECK_ARGS="-mode=binary <file>" checks a built binary instead, against the Go
# and the modules it was built with.
VULNCHECK_ARGS ?= ./...
.PHONY: vulncheck
vulncheck: govulncheck ## Check the code for known vulnerabilities in what it calls
	$(GOVULNCHECK) $(VULNCHECK_ARGS)

# hack/crdcompat compares config/crd/bases with the CRDs of the newest vX.Y.Z tag in HEAD's history, and fails on a
# breaking change that CHANGELOG.md does not list under "Breaking changes". The tags must be fetched (git fetch
# --tags); CRDCOMPAT_ARGS="-base vX.Y.Z" compares with another release.
.PHONY: crd-compat
crd-compat: ## Report breaking changes to the CRDs since the last release
	go run ./hack/crdcompat $(CRDCOMPAT_ARGS)

##@ Build

.PHONY: build
build: manifests generate fmt fix vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt fix vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image built by
# docker-buildx. The Dockerfile cross-compiles on the build host, so this needs
# docker buildx but no emulation. The image is pushed to ${IMG}.
PLATFORMS ?= linux/amd64,linux/arm64
.PHONY: docker-buildx
docker-buildx: ## Build and push a multi-platform manager image.
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} .

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	@if [ -d "config/crd" ]; then \
		$(KUSTOMIZE) build config/crd > dist/install.yaml; \
	fi
	echo "---" >> dist/install.yaml  # Add a document separator before appending
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default >> dist/install.yaml

##@ Helm

HELM ?= helm
# Kubernetes versions the chart is linted and rendered for: the oldest
# supported release (the chart's kubeVersion floor) and the newest.
HELM_KUBE_VERSIONS ?= 1.34.0 1.37.0

.PHONY: helm
helm: manifests ## Regenerate the chart's CRDs and RBAC rules from config/, and its Artifact Hub annotations.
	./hack/sync-helm-chart.sh
	go run ./hack/chartrbac
	go run ./hack/chartannotations

# hack/releaseprep moves CHANGELOG.md's Unreleased into VERSION's section and sets the chart's version, the README's
# quickstart and the bug report's placeholder to it, refusing a VERSION that docs/versioning.md does not give the
# release. It edits files only: review the diff and open the release pull request yourself.
.PHONY: release-prep
release-prep: ## Prepare the release of VERSION (X.Y.Z) in the working tree, as a release pull request does.
	go run ./hack/releaseprep -version "$(VERSION)"
	$(MAKE) helm

.PHONY: helm-lint
helm-lint: helm ## Lint the chart and render it with default and non-default values.
	@set -e; for v in $(HELM_KUBE_VERSIONS); do \
		echo "==> Kubernetes $$v"; \
		$(HELM) lint --strict --namespace kflare --kube-version $$v helm/kflare; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set crds.enabled=false,leaderElection=false,defaultDeletionPolicy=retain \
			--set reconcileTimeout=90s,driftCheckInterval=30m,cloudflareRateLimit=6000000,renameGracePeriod=0s \
			--set metrics.serviceMonitor.enabled=true \
			--set autoscaling.enabled=false,replicaCount=2,networkPolicy.enabled=true \
			--set metrics.certSecret=kflare-metrics-tls \
			--set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set metrics.secure=false,metrics.serviceMonitor.enabled=true,replicaCount=2 \
			--set trustedCA.configMap=corporate-ca,trustedCA.key=bundle.pem \
			--set 'extraVolumes[0].name=scratch,extraVolumes[0].emptyDir.medium=Memory' \
			--set 'extraVolumeMounts[0].name=scratch,extraVolumeMounts[0].mountPath=/scratch' > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set trustedCA.secret=corporate-ca,metrics.certSecret=kflare-metrics-tls \
			--set 'extraEnv[0].name=HTTPS_PROXY,extraEnv[0].value=http://proxy:3128' > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set 'watchNamespaces={kflare,team-a}',crds.enabled=false,driftCheckInterval= \
			--set-string 'watchSelector=kflare.dev/instance in (team-a)' > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set 'watchNamespaces={team-a}',rbac.namespaced=false,leaderElectionID=kflare-team-a \
			--set instanceID=dev > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set 'secretNamespaces={team-a,team-b}' > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set rbac.clusterWideSecrets=true > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace default --kube-version $$v \
			--set allowDefaultNamespace=true > /dev/null; \
		if $(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v --set instanceID=Dev \
			> /dev/null 2>&1; then \
			echo "the chart rendered with an instanceID that is not a DNS label"; exit 1; \
		fi; \
		if $(HELM) template kflare helm/kflare --kube-version $$v > /dev/null 2>&1; then \
			echo "the chart rendered into the default namespace without allowDefaultNamespace"; exit 1; \
		fi; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set autoscaling.minReplicas=2,autoscaling.maxReplicas=4 \
			--set autoscaling.targetCPUUtilizationPercentage=null,autoscaling.targetMemoryUtilizationPercentage=90 \
			--set autoscaling.behavior.scaleDown.stabilizationWindowSeconds=600 > /dev/null; \
		$(HELM) template kflare helm/kflare --namespace kflare --kube-version $$v \
			--set metrics.serviceMonitor.enabled=true,metrics.prometheusRule.enabled=true \
			--set metrics.prometheusRule.labels.release=prometheus \
			--set metrics.prometheusRule.alerts.KflareDriftCorrected.enabled=false \
			--set metrics.prometheusRule.alerts.KflareDown.for=10m \
			--set metrics.grafanaDashboard.enabled=true,metrics.grafanaDashboard.namespace=monitoring > /dev/null; \
	done

# promtool comes with the Prometheus image: the one local/prometheus.sh's kube-prometheus-stack runs.
PROMTOOL_IMAGE ?= quay.io/prometheus/prometheus:v3.15.0
.PHONY: test-alerts
test-alerts: ## Unit-test the chart's alerts with promtool (test/alerts/alerts_test.yaml).
	@set -e; d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; chmod 755 "$$d"; \
	$(HELM) template kflare helm/kflare --namespace kflare --kube-version $(firstword $(HELM_KUBE_VERSIONS)) \
		--set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml \
		| sed -n '/^spec:/,$$p' | sed '1d;s/^  //' > "$$d/rules.yaml"; \
	cp test/alerts/alerts_test.yaml "$$d/"; chmod 644 "$$d"/*; \
	$(CONTAINER_TOOL) run --rm -v "$$d:/alerts:ro" --entrypoint promtool $(PROMTOOL_IMAGE) \
		test rules /alerts/alerts_test.yaml

# The Kyverno CLI, from its image. config/kyverno's tests also pass with v1.19.2, the oldest release deploy.md names.
KYVERNO_CLI_IMAGE ?= ghcr.io/kyverno/kyverno-cli:v1.20.0
.PHONY: test-kyverno
test-kyverno: ## Test config/kyverno's policy with the Kyverno CLI (config/kyverno/kyverno-test.yaml).
	$(CONTAINER_TOOL) run --rm -v "$(CURDIR)/config:/config:ro" $(KYVERNO_CLI_IMAGE) test /config/kyverno

.PHONY: helm-package
helm-package: helm ## Package the chart into dist/.
	$(HELM) package helm/kflare --destination dist

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize-$(KUSTOMIZE_VERSION)
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
ENVTEST ?= $(LOCALBIN)/setup-envtest-$(ENVTEST_VERSION)
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOVULNCHECK ?= $(LOCALBIN)/govulncheck-$(GOVULNCHECK_VERSION)
KIND ?= $(LOCALBIN)/kind-$(KIND_VERSION)

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.2
CONTROLLER_TOOLS_VERSION ?= v0.22.0
# setup-envtest is released with controller-runtime; keep them on the same version.
ENVTEST_VERSION ?= v0.25.2
GOLANGCI_LINT_VERSION ?= v2.14.0
GOVULNCHECK_VERSION ?= v1.9.0
# kind v0.30+ is needed for Kubernetes 1.34 node images (see local/kind-config.yaml).
KIND_VERSION ?= v0.33.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,${GOLANGCI_LINT_VERSION})

.PHONY: govulncheck
govulncheck: $(GOVULNCHECK) ## Download govulncheck locally if necessary.
$(GOVULNCHECK): $(LOCALBIN)
	$(call go-install-tool,$(GOVULNCHECK),golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))

.PHONY: kind-path
kind-path: ## Print the path of the pinned kind binary (run `make kind` to download it).
	@echo $(KIND)

.PHONY: kind
kind: $(KIND) ## Download kind locally if necessary.
$(KIND): $(LOCALBIN)
	$(call go-install-tool,$(KIND),sigs.k8s.io/kind,$(KIND_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary (ideally with version)
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f $(1) ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv "$$(echo "$(1)" | sed "s/-$(3)$$//")" $(1) ;\
}
endef
