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
