# Shared by the Makefiles that compile Bicep into committed or embedded ARM JSON.
# Include it, then `$(call bicep_build,<source.bicep>,<output.json>)` in a rule.

BICEP ?= bicep
BICEP_MAX_ATTEMPTS ?= 3
BICEP_RETRY_DELAY ?= 10

export AZURE_BICEP_CHECK_VERSION := False

define bicep_build
	for attempt in $$(seq 1 $(BICEP_MAX_ATTEMPTS)); do \
		if $(BICEP) build $(1) --outfile $(2); then \
			break; \
		fi; \
		if [ "$$attempt" -eq "$(BICEP_MAX_ATTEMPTS)" ]; then \
			echo "ERROR: $(BICEP) build failed after $(BICEP_MAX_ATTEMPTS) attempts"; \
			exit 1; \
		fi; \
		echo "WARNING: $(BICEP) build attempt $$attempt/$(BICEP_MAX_ATTEMPTS) failed, retrying in $(BICEP_RETRY_DELAY)s..."; \
		sleep $(BICEP_RETRY_DELAY); \
	done
endef
