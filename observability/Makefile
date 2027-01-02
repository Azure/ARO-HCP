UPSTREAM_RULE := alerts/kubernetesControlPlane-prometheusRule.upstream.yaml
LOCAL_RULE := alerts/kubernetesControlPlane-prometheusRule.yaml
LOCAL_DIFF := alerts/kubernetesControlPlane-prometheusRule.yaml.diff

$(UPSTREAM_RULE): alerts-kusto-services.yaml
	PROMETHEUS_OPERATOR_REF=$$(yq -r '.prometheusRules.prometheusOperatorVersion' alerts-kusto-services.yaml) && \
	wget --quiet --output-document=$@ \
	https://raw.githubusercontent.com/prometheus-operator/kube-prometheus/$${PROMETHEUS_OPERATOR_REF}/manifests/kubernetesControlPlane-prometheusRule.yaml

$(LOCAL_RULE): $(UPSTREAM_RULE) $(wildcard $(LOCAL_DIFF))
	cp $(UPSTREAM_RULE) $(LOCAL_RULE)
	@if [ -s $(LOCAL_DIFF) ]; then \
		patch $(LOCAL_RULE) $(LOCAL_DIFF); \
	fi

$(LOCAL_DIFF): $(UPSTREAM_RULE) $(LOCAL_RULE)
	diff -u --label upstream/kubernetesControlPlane-prometheusRule.yaml --label alerts/kubernetesControlPlane-prometheusRule.yaml \
		$(UPSTREAM_RULE) $(LOCAL_RULE) > $(LOCAL_DIFF); \
	DIFF_EXIT=$$?; \
	if [ $${DIFF_EXIT} -eq 0 ]; then \
		rm -f $(LOCAL_DIFF); \
	elif [ $${DIFF_EXIT} -ne 1 ]; then \
		rm -f $(LOCAL_DIFF); \
		exit $${DIFF_EXIT}; \
	fi

verify-rule: $(LOCAL_RULE)
	@if [ -n "$$(git status --short $(LOCAL_RULE))" ]; then \
		echo "The following file is out of date after refreshing the upstream rule:"; \
		echo; \
		git diff $(LOCAL_RULE); \
		echo; \
		echo "===================================================="; \
		echo "Run 'make -B -C observability alerts/kubernetesControlPlane-prometheusRule.yaml.diff' and commit the changes."; \
		echo "===================================================="; \
		exit 1; \
	fi
.PHONY: verify-rule

alerts: verify-no-prom-alerts-in-bicep verify-alert-metrics
	EXTRA_FLAGS=$(GENERATOR_FLAGS) make -C ../tooling/prometheus-rules alerts
.PHONY: alerts

# The observability-prometheus presubmit runs `make test-alerts` when that target
# exists and only falls back to `make alerts` (see the aro-hcp-observability-
# prometheus step in openshift/release). test-alerts therefore must not bypass the
# verify prerequisites: keep it depending on alerts, or on a target that includes
# both verifies, whenever it gains a real recipe.
test-alerts: alerts
.PHONY: test-alerts

verify-alert-metrics:
	make -C ../tooling/prometheus-rules verify-alert-metrics
.PHONY: verify-alert-metrics

correlation-map:
	@make -C ../tooling/prometheus-rules correlation-map OUTPUT=$(OUTPUT)
.PHONY: correlation-map

recording-rules:
	EXTRA_FLAGS=$(GENERATOR_FLAGS) make -C ../tooling/prometheus-rules recording-rules
.PHONY: recording-rules

verify: verify-rule
	go run ../tooling/grafanactl/main.go verify dashboards --config-file observability.yaml
.PHONY: verify

verify-no-prom-alerts-in-bicep:
	@if grep -rFl --include='*.bicep' 'Microsoft.AlertsManagement/prometheusRuleGroups' \
		../dev-infrastructure/ 2>/dev/null | grep -qv -e '/generated' -e '/defaultRecordingRuleGroups.bicep' -e '/underlay-clusters-metric.bicep'; then \
		echo "ERROR: Prom alerts need to be added with mechanisms in observability/"; \
		grep -rFl --include='*.bicep' 'Microsoft.AlertsManagement/prometheusRuleGroups' \
			../dev-infrastructure/ 2>/dev/null | grep -v -e '/generated' -e '/defaultRecordingRuleGroups.bicep' -e '/underlay-clusters-metric.bicep'; \
		exit 1; \
	fi
.PHONY: verify-no-prom-alerts-in-bicep
