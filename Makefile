include ./.bingo/Variables.mk
include ./.bingo/Symlinks.mk
include ./setup-env.mk
include ./tooling/templatize/Makefile
include ./tooling/yamlwrap/Makefile
include ./test/Makefile
SHELL = /bin/bash
PATH := $(GOBIN):$(PATH)

LINT_GOTAGS?='E2Etests'
TOOLS_BIN_DIR := tooling/bin
DEPLOY_ENV ?= pers
CONFIG_FILE ?= config/config.yaml
TOPOLOGY_FILE ?= topology.yaml
export AZURE_TOKEN_CREDENTIALS ?= dev
BUILD_SERVICES_OPTS ?= -j7

export GOTOOLCHAIN ?= local

.DEFAULT_GOAL := all

# There is currently no convenient way to run commands against a whole Go workspace
# https://github.com/golang/go/issues/50745
# Read workspace membership without loading dependencies, so tidy/vendor can
# repair an inconsistent vendor tree after dependency or workspace changes.
MODULE_DIRS := $(abspath $(shell go work edit -json | jq -r '.Use[].DiskPath'))
MODULES := $(addsuffix /...,$(MODULE_DIRS))
TIDY_MODULES := $(MODULES) $(abspath image-sync/oc-mirror/acrauth)/...

all: test lint
.PHONY: all

# There is currently no convenient way to run tests against a whole Go workspace
# https://github.com/golang/go/issues/50745
#
# `export` is needed (rather than the `VAR=value command` form) because the
# go list | xargs go test pipeline runs go test in a subprocess of xargs;
# without export the env var only reaches go list.
test: envtest-setup test-infrastructure
	@export KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path --bin-dir $(ENVTEST_BIN_DIR))"; \
		go list -f '{{.Dir}}/...' -m | xargs go test -timeout 1200s -cover
.PHONY: test

test-unit: envtest-setup test-infrastructure
	@export KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path --bin-dir $(ENVTEST_BIN_DIR))"; \
		go list -f '{{.Dir}}/...' -m | xargs go test -timeout 1200s -cover
.PHONY: test-unit

# envtest-setup downloads the kubebuilder envtest binaries (etcd +
# kube-apiserver) into $(ENVTEST_BIN_DIR) and prints their path on stdout.
# The kube-applier integration tests under test-integration/kube-applier/
# require KUBEBUILDER_ASSETS to point at this directory.
#
# Use as:   KUBEBUILDER_ASSETS=$(make -s envtest-setup) go test ./...
#
# The first run downloads ~50MB; subsequent runs just print the cached path.
ENVTEST_K8S_VERSION ?= 1.34.1
ENVTEST_BIN_DIR ?= $(abspath bin/envtest)
ENVTEST := $(GOBIN)/setup-envtest
# setup-envtest's release branches mirror controller-runtime's; pin to the
# branch matching the controller-runtime version we depend on.
ENVTEST_VERSION ?= release-0.22

$(ENVTEST):
	GOBIN=$(GOBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)

envtest-setup: $(ENVTEST)
	@mkdir -p $(ENVTEST_BIN_DIR)
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path --bin-dir $(ENVTEST_BIN_DIR)
.PHONY: envtest-setup

test-compile:
	go list -f '{{.Dir}}/...' -m |xargs go test -c -o /dev/null
.PHONY: test-compile

generate: mocks record-nonlocal-e2e
	$(MAKE) all-tidy
.PHONY: generate

verify-generate: generate
	./hack/verify.sh generate
.PHONY: verify-generate

generate-deepcopy: $(DEEPCOPY_GEN) $(GOIMPORTS)
	DEEPCOPY_GEN=$(DEEPCOPY_GEN) hack/update-deepcopy.sh
	$(GOIMPORTS) -w -local github.com/Azure/ARO-HCP arohcp-cosmos-client/api/coreapi/zz_generated.deepcopy.go arohcp-cosmos-client/api/metadataapi/zz_generated.deepcopy.go arohcp-cosmos-client/api/fleetapi/zz_generated.deepcopy.go arohcp-cosmos-client/api/kubeapplierapi/zz_generated.deepcopy.go arohcp-cosmos-client/api/azureresourcesapi/zz_generated.deepcopy.go
.PHONY: generate-deepcopy

deepcopy: generate-deepcopy
	$(MAKE) all-tidy
.PHONY: deepcopy

# Share the complete generation pass so both verification guards run after tidying.
verify-deepcopy: generate
	./hack/verify.sh deepcopy
.PHONY: verify-deepcopy

json-format: $(JQ)
	hack/update-json-format.sh $(JQ)
.PHONY: json-format

verify-json-format: $(JQ)
	hack/verify-json-format.sh $(JQ)
.PHONY: verify-json-format

verify-kql:
	hack/kql-verify.sh
.PHONY: verify-kql

verify-bicep-fixtures: $(JQ)
	hack/verify-bicep-fixtures.sh
.PHONY: verify-bicep-fixtures

update-bicep-golden: $(JQ)
	hack/generate-bicep-golden.sh
.PHONY: update-bicep-golden

verify-tool-versions:
	$(MAKE) -C dev-infrastructure/openshift-ci verify
.PHONY: verify-tool-versions

verify-tool-automation: $(JQ)
	PATH="$(dir $(JQ)):$$PATH" go test -C tooling/depctl -tags toolintegration -count=1 ./internal/consumers -run '^TestTool(UpdaterNetworkPolicy|ImageSmokeMissingTool)$$'
.PHONY: verify-tool-automation

verify-agentic-maintenance:
	go test -C tooling/depctl -timeout 600s . ./cmd/maintenance ./cmd/dependabot/... ./cmd/toolchain ./internal/toolchain ./internal/dependabot/... ./internal/policy ./internal/orchestration ./internal/forge/ghapi ./internal/repository ./internal/consumers
	@set -e; directory=$$(mktemp -d); trap 'rm -rf "$$directory"' EXIT; \
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 GOWORK=off $(MAKE) -C tooling/depctl build BINARY="$$directory/depctl-darwin-arm64"; \
		$(MAKE) -C tooling/depctl build BINARY="$$directory/depctl"
.PHONY: verify-agentic-maintenance

update: deepcopy json-format
.PHONY: update

verify: verify-deepcopy verify-json-format verify-generate verify-yamlfmt verify-materialize verify-gomega-assertions verify-gomega-cmpdiff verify-mi-containers verify-schema verify-bicep-fixtures verify-tool-versions verify-tool-automation verify-agentic-maintenance verify-image-updater-bundles
.PHONY: verify

verify-image-updater-bundles:
	go -C tooling/imgctl run . validate --config config.yaml
.PHONY: verify-image-updater-bundles

verify-schema:
	go run ./hack/verify-schema-additional-properties config/config.schema.json
.PHONY: verify-schema

verify-gomega-assertions:
	go run ./hack/verify-gomega-assertions ./test/e2e/ ./test/util/
.PHONY: verify-gomega-assertions

verify-gomega-cmpdiff:
	go run ./hack/verify-gomega-cmpdiff ./test/e2e ./test/util/...
.PHONY: verify-gomega-cmpdiff

verify-mi-containers:
	go run ./hack/verify-mi-containers ./test/e2e/
.PHONY: verify-mi-containers

verify-yamlfmt: yamlfmt
	./hack/verify.sh yamlfmt
.PHONY: verify-yamlfmt

mocks: generate-deepcopy $(MOCKGEN) $(GOIMPORTS)
	MOCKGEN=${MOCKGEN} go generate -run '\$$MOCKGEN\b' $(MODULES)
	find . -type d \( -name vendor -o -name .git -o -name .bingo \) -prune -o -type f -name 'mock_*.go' -exec $(GOIMPORTS) -w -local github.com/Azure/ARO-HCP {} +
.PHONY: mocks

install-tools: $(BINGO) $(HELM_LINK) $(YQ_LINK) $(JQ) $(ORAS_LINK)
.PHONY: install-tools

licenses: $(ADDLICENSE)
	find . -type d \( -name vendor -o -name .git -o -name .bingo \) -prune -o -type f -name '*.go' -exec $(ADDLICENSE) -c 'Microsoft Corporation' -l apache {} +
.PHONY: licenses

lint: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run -v --build-tags=$(LINT_GOTAGS) $(MODULES)
.PHONY: lint

lint-fix: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run -v --build-tags=$(LINT_GOTAGS) $(MODULES) --fix
.PHONY: lint-fix

fmt: $(GOIMPORTS)
	find $(MODULE_DIRS) -type d -name vendor -prune -o -type f -name '*.go' -exec $(GOIMPORTS) -w -local github.com/Azure/ARO-HCP {} +
.PHONY: fmt

yamlfmt: $(YAMLFMT) $(YAMLWRAP)
	# first, wrap all templated values in quotes, so they are correct YAML
	$(YAMLWRAP) wrap --dir . --no-validate-result
	# run the formatter
	$(YAMLFMT) -dstar -exclude './api/**' '**/*.{yaml,yml}'
	# "fix" any non-string fields we cast to strings for the formatting
	$(YAMLWRAP) unwrap --dir .
.PHONY: yamlfmt

work-sync:
	go work sync
.PHONY: work-sync

tidy: $(TIDY_MODULES:/...=.tidy)
	$(MAKE) work-sync
	# Sync may upgrade dependencies; tidy again to settle their checksum files.
	$(MAKE) $(TIDY_MODULES:/...=.tidy)
.PHONY: tidy

%.tidy:
	cd $(basename $@) && GOWORK=off go mod tidy

# Finish all module updates and workspace synchronization before vendoring,
# including when invoked with make -j.
vendor: tidy
	go work vendor
	cd image-sync/oc-mirror/acrauth && GOWORK=off go mod vendor
.PHONY: vendor

verify-vendor:
	bash hack/verify-vendor.sh
.PHONY: verify-vendor

bump-aro-tools: $(MODULES:/...=.bump-aro-tools) tidy

%.bump-aro-tools:
	cd $(basename $@) && go mod edit -json | jq --raw-output '.Require[] | select(.Path | contains("github.com/Azure/ARO-Tools") ) | .Path' | xargs -I{} go get {}@main

all-tidy: tidy fmt licenses

frontend-grant-ingress:
	make -C dev-infrastructure frontend-grant-ingress
.PHONY: frontend-grant-ingress

record-nonlocal-e2e: $(GOJQ)
	go run github.com/onsi/ginkgo/v2/ginkgo run \
		--no-color --tags E2Etests --label-filter='!ARO-HCP-RP-API-Compatible' --dry-run --output-dir=test/e2e --json-report=report.json test/e2e && \
		$(GOJQ) '[.[] | .SpecReports[]? | select(.State == "passed") | .LeafNodeText] | sort' test/e2e/report.json > ./nonlocal-e2e-specs.txt
.PHONY: record-nonlocal-e2e

build-hcpctl:
	$(MAKE) -C tooling/hcpctl build
.PHONY: build-hcpctl

build-depctl:
	$(MAKE) -C tooling/depctl build
.PHONY: build-depctl

e2e/local: e2e-local/setup build-hcpctl
	$(MAKE) e2e-local/run
.PHONY: e2e/local

e2e-local/setup:
	@SUBSCRIPTION_ID="$$(az account show --query id --output tsv)"; \
	TENANT_ID="$$(az account show --query tenantId --output tsv)"; \
	ADDRESS="$${FRONTEND_ADDRESS:-http://localhost:8443}"; \
	curl --silent --show-error --include \
		--insecure \
		--request PUT \
		--header "Content-Type: application/json" \
		--data '{"state":"Registered", "registrationDate": "now", "properties": { "tenantId": "'$${TENANT_ID}'", "registeredFeatures": [{"name": "Microsoft.RedHatOpenShift/ExperimentalReleaseFeatures", "state": "Registered"}]}}' \
		"$${ADDRESS}/subscriptions/$${SUBSCRIPTION_ID}?api-version=2.0"
.PHONY: e2e-local/setup

e2e-local/run: $(ARO_HCP_TESTS)
	export LOCATION="$${LOCATION:-westus3}"; \
	export AROHCP_ENV="development"; \
	export CUSTOMER_SUBSCRIPTION="$$(az account show --output tsv --query 'name')"; \
	export ARTIFACT_DIR=$${ARTIFACT_DIR:-_artifacts}; \
	export JUNIT_PATH=$${JUNIT_PATH:-$$ARTIFACT_DIR/junit.xml}; \
	export HTML_PATH=$${HTML_PATH:-$$ARTIFACT_DIR/extension-test-result-summary.html}; \
	export SKIP_CERT_VERIFICATION=$${SKIP_CERT_VERIFICATION:-false}; \
	export FRONTEND_ADDRESS=$${FRONTEND_ADDRESS:-http://localhost:8443}; \
	export ADMIN_API_ADDRESS=$${ADMIN_API_ADDRESS:-http://localhost:8444}; \
	export HCPCTL_BINARY="$$(pwd)/tooling/hcpctl/hcpctl"; \
	mkdir -p "$$ARTIFACT_DIR"; \
	$(ARO_HCP_TESTS) run-suite "$${ARO_HCP_E2E_SUITE:-rp-api-compat-all/parallel}" --junit-path="$$JUNIT_PATH" --html-path="$$HTML_PATH" --max-concurrency 100
.PHONY: e2e-local/run

e2e-local/run-test:
	$(MAKE) -C test -f E2ELocal.mk e2e-local/pf/run-test TEST_NAME="$$TEST_NAME"
.PHONY: e2e-local/run-test

mega-lint:
	$(CONTAINER_ENGINE) run --rm \
		-e FILTER_REGEX_EXCLUDE='(^|/)vendor/|hypershiftoperator/deploy/crds/|dev-infrastructure/global-pipeline.yaml|tooling/templatize/testdata/pipeline.yaml|hypershiftoperator/deploy/templates/cluster.clustersizingconfiguration.yaml' \
		-e REPORT_OUTPUT_FOLDER=/tmp/report \
		-v $${PWD}:/tmp/lint:Z \
		docker.io/oxsecurity/megalinter-ci_light:v9
.PHONY: mega-lint

#
# Infra
#

infra.region:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make region
.PHONY: infra.region

infra.svc:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make svc.init
.PHONY: infra.svc

infra.svc.aks.kubeconfig:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make -s svc.aks.kubeconfig
.PHONY: infra.svc.aks.kubeconfig

infra.svc.aks.kubeconfigfile:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make -s svc.aks.kubeconfigfile
.PHONY: infra.svc.aks.kubeconfigfile

infra.mgmt:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make mgmt.init
.PHONY: infra.mgmt

infra.mgmt.aks.kubeconfig:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make -s mgmt.aks.kubeconfig
.PHONY: infra.mgmt.aks.kubeconfig

infra.mgmt.aks.kubeconfigfile:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make -s mgmt.aks.kubeconfigfile
.PHONY: infra.mgmt.aks.kubeconfigfile

infra.kusto:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make kusto
.PHONY: infra.kusto

infra.monitoring:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make monitoring
.PHONY: infra.monitoring

infra.all:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make infra
.PHONY: infra.all

infra.svc.clean:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make svc.clean
.PHONY: infra.svc.clean

infra.mgmt.clean:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make mgmt.clean
.PHONY: infra.mgmt.clean

infra.region.clean:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make region.clean
.PHONY: infra.region.clean

infra.clean:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make clean
.PHONY: infra.clean

infra.cosmos.access:
	@cd dev-infrastructure && DEPLOY_ENV=$(DEPLOY_ENV) make cosmos.access
.PHONY: infra.cosmos.access

local-grafana-start: $(TEMPLATIZE) $(YQ_LINK)
	DEPLOY_ENV=$(DEPLOY_ENV) ./hack/local-grafana.sh start
.PHONY: local-grafana-start

local-grafana-stop:
	./hack/local-grafana.sh stop
.PHONY: local-grafana-stop

local-grafana-status:
	./hack/local-grafana.sh status
.PHONY: local-grafana-status

local-grafana-help:
	./hack/local-grafana.sh help
.PHONY: local-grafana-help

#
# Services
#

# Service Deployment Conventions:
#
# - Services are deployed in aks clusters (either svc or mgmt), which are
#   provisioned via infra section above
# - Makefile targets to deploy services ends with ".deploy" suffix
# - To deploy all services on svc or mgmt cluster, we have special targets
#   `svc.deployall` and `mgmt.deployall`, and `deployall` deploys everithing.
# - Placement of a service is controlled via services_svc and services_mgmt
#   variables
# - If the name of the service contains a dot, it's interpreted as directory
#   separator "/" (used for maestro only).

# Services deployed on "svc" aks cluster
services_svc =
# Services deployed on "mgmt" aks cluster(s)
services_mgmt =
# List of all services
services_all = $(join services_svc,services_mgmt)

.PHONY: $(addsuffix .deploy, $(services_all)) deployall svc.deployall mgmt.deployall listall list clean

# Service deployment on either svc or mgmt aks cluster, a service name
# needs to be listed either in services_svc or services_mgmt variable (wich
# defines where it will be deployed).
%.deploy:
	$(eval export dirname=$(subst .,/,$(basename $@)))
	@if [ $(words $(filter $(basename $@), $(services_svc))) = 1 ]; then\
	    ./svc-deploy.sh $(DEPLOY_ENV) $(dirname) svc;\
	elif [ $(words $(filter $(basename $@), $(services_mgmt))) = 1 ]; then\
	    ./svc-deploy.sh $(DEPLOY_ENV) $(dirname) mgmt;\
	else\
	    echo "'$(basename $@)' is not to be deployed on neither svc nor mgmt cluster";\
	    exit 1;\
	fi


# Pipelines section
# This sections is used to reference pipeline runs and should replace
# the usage of `svc-deploy.sh` script in the future.
services_svc_pipelines = backend frontend cluster-service maestro.server
services_mgmt_pipelines = secret-sync-controller hypershiftoperator mgmt-agent swift-recorder hcp-recovery
%.deploy_pipeline: $(ORAS_LINK) $(YQ)
	$(eval export dirname=$(subst .,/,$(basename $@)))
	./templatize.sh $(DEPLOY_ENV) -p $(shell $(YQ) .serviceGroup ./$(dirname)/pipeline.yaml) -P run

svc.deployall: $(ORAS_LINK) $(addsuffix .deploy_pipeline, $(services_svc_pipelines)) $(addsuffix .deploy, $(services_svc))
mgmt.deployall: $(ORAS_LINK) $(addsuffix .deploy, $(services_mgmt)) $(addsuffix .deploy_pipeline, $(services_mgmt_pipelines))
deployall: $(ORAS_LINK) svc.deployall mgmt.deployall

listall:
	@echo svc: ${services_svc}
	@echo mgmt: ${services_mgmt}

list:
	@grep '^[^#[:space:]].*:' Makefile

rebase:
	hack/rebase-n-materialize.sh
.PHONY: rebase

validate-config-pipelines: $(YQ) $(TEMPLATIZE)
	$(TEMPLATIZE) pipeline validate --topology-config-file topology.yaml --service-config-file "$(CONFIG_FILE)" --dev-mode --dev-region $(shell $(YQ) '.environments[] | select(.name == "dev") | .defaults.region' <tooling/templatize/settings.yaml) $(ONLY_CHANGED)

validate-config-pipelines-dev-ci: $(YQ) $(TEMPLATIZE)
	$(TEMPLATIZE) pipeline validate --topology-config-file topology-dev-ci.yaml --service-config-file config/config-dev-ci.yaml --skip-helm-param-budget-validation --dev-mode --dev-region $(shell $(YQ) '.environments[] | select(.name == "dev-ci") | .defaults.region' <tooling/templatize/settings.yaml)

validate-changed-config-pipelines:
	$(MAKE) validate-config-pipelines DEV_MODE="--dev-mode --dev-region uksouth" ONLY_CHANGED="--only-changed"

validate-config:
	$(MAKE) -C config/ validate

ARO-Tools:
	pushd tooling/templatize/; GOPROXY=direct go get github.com/Azure/ARO-Tools@main; popd; go work sync && make all-tidy
.PHONY: ARO-Tools

update-helm-fixtures:
	find . -type d \( -name vendor -o -name .git -o -name .bingo \) -prune -o -type f -name 'zz_fixture_TestHelmTemplate*' -exec rm -f {} +
	$(MAKE) -C tooling/helmtest update
.PHONY: update-helm-fixtures

test-infrastructure:
	BICEP="$(BICEP)" go test -C dev-infrastructure infrastructure_identities_test.go
.PHONY: test-infrastructure

test-helm-fixtures: test-infrastructure
	$(MAKE) -C tooling/helmtest test
	$(MAKE) -C observability/prometheus test
.PHONY: test-helmcharts

verify-materialize:
	$(MAKE) -C config/ detect-change
.PHONY: verify-materialize

#
# Generated SDKs
#
generate-kiota:
	@tooling/kiota/generate.sh
	$(MAKE) licenses
	$(MAKE) fmt
.PHONY: generate-kiota

#
# Build and push all in-repo service images, then record a combined override config
#
PERS_OVERRIDE_FILE ?= /tmp/personal-dev-override.yaml

build-services: $(TEMPLATIZE)
	$(MAKE) $(BUILD_SERVICES_OPTS) build-frontend build-backend build-admin build-sessiongate build-mgmt-agent build-swift-recorder build-kube-applier build-fleet build-aro-hcp-exporter build-hcp-recovery
.PHONY: build-services

build-frontend:
	$(MAKE) -C frontend build-and-push
.PHONY: build-frontend

build-backend:
	$(MAKE) -C backend build-and-push
.PHONY: build-backend

build-admin:
	$(MAKE) -C admin build-and-push
.PHONY: build-admin

build-sessiongate:
	$(MAKE) -C sessiongate build-and-push
.PHONY: build-sessiongate

build-mgmt-agent:
	$(MAKE) -C mgmt-agent build-and-push
.PHONY: build-mgmt-agent

build-swift-recorder:
	$(MAKE) -C swift-recorder build-and-push
.PHONY: build-swift-recorder

build-kube-applier:
	$(MAKE) -C kube-applier build-and-push
.PHONY: build-kube-applier

build-fleet:
	$(MAKE) -C fleet build-and-push
.PHONY: build-fleet

build-aro-hcp-exporter:
	$(MAKE) -C tooling/aro-hcp-exporter build-and-push
.PHONY: build-aro-hcp-exporter

build-hcp-recovery:
	$(MAKE) -C hcp-recovery/ build-and-push
.PHONY: build-hcp-recovery

record-services-override: $(YQ) $(ORAS)
	$(MAKE) -C frontend record-override OVERRIDE_CONFIG_FILE=/tmp/_frontend-override.yaml
	$(MAKE) -C backend record-override OVERRIDE_CONFIG_FILE=/tmp/_backend-override.yaml
	$(MAKE) -C admin record-override OVERRIDE_CONFIG_FILE=/tmp/_admin-override.yaml
	$(MAKE) -C sessiongate record-override OVERRIDE_CONFIG_FILE=/tmp/_sessiongate-override.yaml
	$(MAKE) -C mgmt-agent record-override OVERRIDE_CONFIG_FILE=/tmp/_mgmt-agent-override.yaml
	$(MAKE) -C swift-recorder record-override OVERRIDE_CONFIG_FILE=/tmp/_swift-recorder-override.yaml
	$(MAKE) -C kube-applier record-override OVERRIDE_CONFIG_FILE=/tmp/_kube-applier-override.yaml
	$(MAKE) -C fleet record-override OVERRIDE_CONFIG_FILE=/tmp/_fleet-override.yaml
	$(MAKE) -C tooling/aro-hcp-exporter record-override OVERRIDE_CONFIG_FILE=/tmp/_aro-hcp-exporter-override.yaml
	$(MAKE) -C hcp-recovery record-override OVERRIDE_CONFIG_FILE=/tmp/_hcp-recovery-override.yaml
	$(YQ) eval-all '. as $$item ireduce ({}; . * $$item)' \
	  /tmp/_frontend-override.yaml \
	  /tmp/_backend-override.yaml \
	  /tmp/_admin-override.yaml \
	  /tmp/_sessiongate-override.yaml \
	  /tmp/_mgmt-agent-override.yaml \
	  /tmp/_swift-recorder-override.yaml \
	  /tmp/_kube-applier-override.yaml \
	  /tmp/_fleet-override.yaml \
	  /tmp/_aro-hcp-exporter-override.yaml \
	  /tmp/_hcp-recovery-override.yaml \
	  > $(PERS_OVERRIDE_FILE)
.PHONY: record-services-override

#
# Query ACR for the latest image digest of each service (no build/push)
#
latest-services-override: $(YQ)
	$(MAKE) -C frontend record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_frontend-override.yaml &
	$(MAKE) -C backend record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_backend-override.yaml &
	$(MAKE) -C admin record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_admin-override.yaml &
	$(MAKE) -C sessiongate record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_sessiongate-override.yaml &
	$(MAKE) -C mgmt-agent record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_mgmt-agent-override.yaml &
	$(MAKE) -C swift-recorder record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_swift-recorder-override.yaml &
	$(MAKE) -C kube-applier record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_kube-applier-override.yaml &
	$(MAKE) -C fleet record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_fleet-override.yaml &
	$(MAKE) -C tooling/aro-hcp-exporter record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_aro-hcp-exporter-override.yaml &
	$(MAKE) -C hcp-recovery record-latest-override OVERRIDE_CONFIG_FILE=/tmp/_hcp-recovery-override.yaml &
	wait
	$(YQ) eval-all '. as $$item ireduce ({}; . * $$item)' \
	  /tmp/_frontend-override.yaml \
	  /tmp/_backend-override.yaml \
	  /tmp/_admin-override.yaml \
	  /tmp/_sessiongate-override.yaml \
	  /tmp/_mgmt-agent-override.yaml \
	  /tmp/_swift-recorder-override.yaml \
	  /tmp/_kube-applier-override.yaml \
	  /tmp/_fleet-override.yaml \
	  /tmp/_aro-hcp-exporter-override.yaml \
	  /tmp/_hcp-recovery-override.yaml \
	  > $(PERS_OVERRIDE_FILE)
.PHONY: latest-services-override

#
# One-Step Personal Dev Environment
#
ifeq ($(DEPLOY_ENV),$(filter $(DEPLOY_ENV),pers swft))
ifdef USE_LATEST_IMAGES
personal-dev-env: latest-services-override install-tools
	$(MAKE) entrypoint/Region OVERRIDE_CONFIG_FILE=$(PERS_OVERRIDE_FILE)
	$(MAKE) infra.svc.aks.kubeconfig infra.mgmt.aks.kubeconfig infra.cosmos.access
else
personal-dev-env: install-tools
	$(eval IMAGE_TAG := $(shell DETECT_DIRTY_GIT_WORKTREE=${DETECT_DIRTY_GIT_WORKTREE} DEPLOY_ENV=${DEPLOY_ENV} ./generate-tag.sh))
	$(eval ARO_HCP_REVISION := $(shell git rev-parse HEAD))
	$(eval export IMAGE_TAG ARO_HCP_REVISION)
	$(MAKE) build-services
	$(MAKE) record-services-override
	$(MAKE) entrypoint/Region OVERRIDE_CONFIG_FILE=$(PERS_OVERRIDE_FILE)
	$(MAKE) infra.svc.aks.kubeconfig infra.mgmt.aks.kubeconfig infra.cosmos.access
endif
else
personal-dev-env:
	$(error personal-dev-env: DEPLOY_ENV must be set to "pers" or "swft", not "$(DEPLOY_ENV)")
endif
.PHONY: personal-dev-env

#
# Dev CI topology local run
#
dev-ci-local-run:
	$(MAKE) local-run DEPLOY_ENV=dev-ci CONFIG_FILE=config/config-dev-ci.yaml TOPOLOGY_FILE=topology-dev-ci.yaml WHAT="--entrypoint Microsoft.Azure.ARO.HCP.DevCI.Unprivileged" STEP_CACHE_DIR=""
.PHONY: dev-ci-local-run

# PRIVILEGED, on-demand only. Applies the subscription-scoped custom role
# definitions and role assignments (requires Owner / User Access Administrator
# on the target subscriptions). Not part of the dev-ci postsubmit; run by an
# OWNERS-group member. See docs/ci/dev-ci-topology.md.
# The Shell steps of the privileged pipelines run the locally built
# tooling/entra-app-credentials binary, so (re)build it first; the tool's own
# Makefile only rebuilds when sources changed.
dev-ci-privileged-local-run:
	$(MAKE) -C tooling/entra-app-credentials
	$(MAKE) local-run DEPLOY_ENV=dev-ci CONFIG_FILE=config/config-dev-ci.yaml TOPOLOGY_FILE=topology-dev-ci.yaml WHAT="--entrypoint Microsoft.Azure.ARO.HCP.DevCI.Privileged" STEP_CACHE_DIR=""
.PHONY: dev-ci-privileged-local-run

#
# Local Cluster Service Development Environment
#
ifeq ($(DEPLOY_ENV),$(filter $(DEPLOY_ENV),pers swft))
local-pers-dev-env: personal-dev-env
	@echo ""
	@echo "===================================================================="
	@echo "Personal dev environment setup complete"
	@echo "===================================================================="
	@echo ""
	@echo "Granting local development permissions..."
	@$(MAKE) -C dev-infrastructure local-cs-permissions
	@echo ""
	@echo "===================================================================="
	@echo "Local CS permissions granted successfully"
	@echo "===================================================================="
	@echo "Generating local provision-shard config..."
	@echo ""
	@cd cluster-service && $(MAKE) local-deploy-provision-shard && $(MAKE) personal-runtime-config && $(MAKE) local-aro-hcp-ocp-versions-config && $(MAKE) local-azure-operators-managed-identities-config
	@echo ""
	@echo "===================================================================="
	@echo "Cluster service configuration files generated at:"
	@echo "cluster-service/local/"
	@echo "===================================================================="
else
local-pers-dev-env:
	$(error local-pers-dev-env: DEPLOY_ENV must be set to "pers" or "swft", not "$(DEPLOY_ENV)")
endif
.PHONY: local-pers-dev-env

ifeq ($(wildcard $(YQ)),$(YQ))
entrypoints = $(shell $(YQ) '.entrypoints[] | .identifier | sub("Microsoft.Azure.ARO.HCP.", "")' topology.yaml )
pipelines = $(shell $(YQ) '.services[] | .. | select(key == "serviceGroup") | sub("Microsoft.Azure.ARO.HCP.", "")' topology.yaml )
endif

ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix entrypoint/,$(entrypoints)):
endif
entrypoint/%:
	$(MAKE) local-run WHAT="--entrypoint Microsoft.Azure.ARO.HCP.$(notdir $@)" EXTRA_ARGS="--stamp-count-config-ref=mgmt.stamps.count $(EXTRA_ARGS)"

ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix pipeline/,$(pipelines)):
endif
pipeline/%:
	$(MAKE) local-run WHAT="--service-group Microsoft.Azure.ARO.HCP.$(notdir $@)"

LOG_LEVEL ?= 3
PERSIST ?= "false"
STEP_CACHE_DIR ?= .step-cache
TIMING_OUTPUT ?= timing/steps.yaml
ENTRYPOINT_JUNIT_OUTPUT ?= _artifacts/junit_entrypoint.xml
CONFIG_OUTPUT ?= _artifacts/config.yaml

local-run: $(TEMPLATIZE)
	$(TEMPLATIZE) entrypoint run --config-file "${CONFIG_FILE}" \
								     --config-file-override "${OVERRIDE_CONFIG_FILE}" \
	                                 --topology-config "$(TOPOLOGY_FILE)" \
	                                 --dev-settings-file tooling/templatize/settings.yaml \
	                                 --dev-environment $(DEPLOY_ENV) \
	                                 $(WHAT) $(EXTRA_ARGS) \
	                                 --step-cache-dir="$(STEP_CACHE_DIR)" \
	                                 --persist-tag=$(PERSIST) \
	                                 --verbosity=$(LOG_LEVEL) \
	                                 --timing-output=$(TIMING_OUTPUT) \
	                                 --junit-output=$(ENTRYPOINT_JUNIT_OUTPUT) \
	                                 --config-output=$(CONFIG_OUTPUT)


ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix graph/entrypoint/,$(entrypoints)):
endif
graph/entrypoint/%:
	$(MAKE) graph WHAT="--entrypoint Microsoft.Azure.ARO.HCP.$(notdir $@)"

ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix graph/pipeline/,$(pipelines)):
endif
graph/pipeline/%:
	$(MAKE) graph WHAT="--service-group Microsoft.Azure.ARO.HCP.$(notdir $@)"

graph: $(TEMPLATIZE)
	$(TEMPLATIZE) entrypoint graph --config-file "${CONFIG_FILE}" \
	                               --topology-config topology.yaml \
	                               --dev-settings-file tooling/templatize/settings.yaml \
	                               --dev-environment $(DEPLOY_ENV) \
	                               $(WHAT) \
	                               --output-dot .graph.dot \
	                               --output-html .graph.html

VISUALIZATION_OUTPUT ?= timing/

visualize: $(TEMPLATIZE)
	$(TEMPLATIZE) entrypoint visualize --timing-input $(TIMING_OUTPUT) --output $(VISUALIZATION_OUTPUT)

ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix cleanup-entrypoint/,$(entrypoints)):
endif
cleanup-entrypoint/%:
	$(MAKE) cleanup WHAT="--entrypoint Microsoft.Azure.ARO.HCP.$(notdir $@)" EXTRA_ARGS="--stamp-count-config-ref=mgmt.stamps.count $(EXTRA_ARGS)"

ifeq ($(wildcard $(YQ)),$(YQ))
$(addprefix cleanup-pipeline/,$(pipelines)):
endif
cleanup-pipeline/%:
	$(MAKE) cleanup WHAT="--service-group Microsoft.Azure.ARO.HCP.$(notdir $@)"

CLEANUP_DRY_RUN ?= true
CLEANUP_WAIT ?= true

cleanup: $(TEMPLATIZE)
	$(TEMPLATIZE) entrypoint cleanup --config-file "${CONFIG_FILE}" \
								     --config-file-override "${OVERRIDE_CONFIG_FILE}" \
								     --topology-config topology.yaml \
								     --dev-settings-file tooling/templatize/settings.yaml \
								     --dev-environment $(DEPLOY_ENV) \
								     $(WHAT) $(EXTRA_ARGS) \
								     --dry-run=$(CLEANUP_DRY_RUN) \
								     --only-regional \
								     --wait=$(CLEANUP_WAIT) \
								     --verbosity=$(LOG_LEVEL)

# Image Updater
image-updater:
	@$(MAKE) -C tooling/imgctl update
.PHONY: image-updater

# Component updater (shared version bumper; Istio wired today — tooling/component-updater/README.md)
COMPONENT ?=
SUBSCRIPTION_ID ?=
component-updater-check:
	@$(MAKE) -C tooling/component-updater check COMPONENT="$(COMPONENT)" SUBSCRIPTION_ID="$(SUBSCRIPTION_ID)"
.PHONY: component-updater-check

component-updater-update:
	@$(MAKE) -C tooling/component-updater update COMPONENT="$(COMPONENT)" SUBSCRIPTION_ID="$(SUBSCRIPTION_ID)"
.PHONY: component-updater-update

# Tool version bumper
update-tool-versions:
	@$(MAKE) -C dev-infrastructure/openshift-ci update-tool-versions
.PHONY: update-tool-versions
