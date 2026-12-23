MODULE_DIR := $(dir $(lastword $(MAKEFILE_LIST)))

SHELL = /bin/bash

include $(MODULE_DIR)../../hack/bicep.mk

# Compiles the canonical dev-ci per-subscription templates that
# pkg/subscriptions embeds. The compiled files are committed; `make verify`
# recompiles them (hack/verify-bicep-fixtures.sh) and fails on drift, and
# hack/generate-bicep-golden.sh regenerates them. Track the module dependencies
# of each template as well, so a change to a shared module is never missed.
BICEP_OUTPUT_DIR ?= $(MODULE_DIR)pkg/subscriptions/templates/

TEMPLATE_DIR := $(MODULE_DIR)../../dev-infrastructure/templates
TEMPLATE_SOURCES := $(shell find $(MODULE_DIR)../../dev-infrastructure/templates $(MODULE_DIR)../../dev-infrastructure/modules -name '*.bicep')
TEMPLATE_OUTPUTS := $(addprefix $(BICEP_OUTPUT_DIR),ci-bot-rbac-subscription.json e2e-subscription-rbac-assignment-subscription.json)

$(BICEP_OUTPUT_DIR)%.json: $(TEMPLATE_DIR)/%.bicep $(TEMPLATE_SOURCES)
	@mkdir -p $(dir $@)
	$(call bicep_build,$<,$@)

bicep-fixtures: $(TEMPLATE_OUTPUTS)
.PHONY: bicep-fixtures

BINARY = subscription-management
SOURCES = $(shell find $(MODULE_DIR) -name '*.go')
# The commit lands in the User-Agent of every ARM request (internal/azsdk).
ARO_HCP_REVISION ?= $(shell git rev-parse HEAD)

$(MODULE_DIR)$(BINARY): $(SOURCES) $(MODULE_DIR)go.mod $(MODULE_DIR)go.sum force-go-build
	cd $(MODULE_DIR) && CGO_ENABLED=0 go build -ldflags="-s -w -X github.com/Azure/ARO-HCP/internal/version.CommitSHA=$(ARO_HCP_REVISION)" -o $(BINARY) .

# Runs `ensure` for one CI environment. The command only takes a subscription
# list; this target is the adapter that derives it from the dev-ci config (the
# environment's e2eSubscriptions and infrastructureSubscriptions). The future
# privileged dev-ci entrypoint does the same translation in the pipeline.
#
#   make -C tooling/subscription-management subscription-access ENV=int ARGS="--dry-run --renew"
CONFIG_FILE ?= $(MODULE_DIR)../../config/config-dev-ci.yaml
YQ ?= yq
ARGS ?=

subscription-access: $(MODULE_DIR)$(BINARY)
	@test -n "$(ENV)" || { echo "ENV is required: dev, int, stg or prod" >&2; exit 1; }
	$(MODULE_DIR)$(BINARY) ensure $(ARGS) --subscriptions "$$($(YQ) '.clouds.dev.defaults.ci.$(ENV) | (.e2eSubscriptions // "") + "," + (.infrastructureSubscriptions // "")' $(CONFIG_FILE))"
.PHONY: subscription-access

clean:
	rm -f $(MODULE_DIR)$(BINARY)
.PHONY: clean

# Always consult Go's build cache, including for dependency-only changes.
.PHONY: force-go-build
force-go-build:
