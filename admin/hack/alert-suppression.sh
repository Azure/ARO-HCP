#!/bin/bash
#
# THIS SCRIPT IS ONLY INTENDED TO BE RUN IN PERSONAL DEV ENVIRONMENTS
#
# Suppress (or clear) alert suppressions on a set of services- and hcps-scoped
# alert rules via the Admin API.
#
#   suppress   - declares a suppression on each alert rule
#   unsuppress - clears them again (null PUT)
#   list       - prints the full catalog response for $SCOPE
#
# Reach the admin API first, e.g.:
#   kubectl -n aro-hcp-admin-api port-forward svc/admin-api 8443:8443
# The admin API pod itself serves plain HTTP (TLS terminates at Istio), so a
# port-forwarded connection must use http://, not https://.

set -euo pipefail

URL="${URL:-http://localhost:8443}"
# SCOPE selects which catalog "list" prints; suppress/unsuppress act on both
# the services and hcps scopes defined below.
SCOPE="${SCOPE:-hcps}"
JIRA="ARO-12345"
REASON="planned maintenance: suppress noisy alerts"
# Each suppression's window is randomized within this inclusive range (hours):
# 1h to 2d (48h).
MIN_DURATION_HOURS=1
MAX_DURATION_HOURS=48

# The admin API attributes every call to a client principal. In production
# MISE injects this header after validating the Geneva Actions token; a direct
# port-forward bypasses MISE, so supply it here (used for audit attribution at
# this layer). Defaults to the az-logged-in user, then $USER.
PRINCIPAL="${PRINCIPAL:-$(az account show --query user.name -o tsv 2>/dev/null || echo "${USER:-unknown}")}"

# Alert rules to act on, grouped by their Azure Monitor Workspace scope.
# suppress/unsuppress iterate over both scopes; list uses $SCOPE.
services_alert_rules=(
	"svc-kubernetes-apps/KubeContainerWaiting"
	"svc-kubernetes-apps/KubeDaemonSetMisScheduled"
	"svc-kubernetes-apps/KubeDaemonSetNotScheduled"
	"svc-kubernetes-apps/KubeDaemonSetRolloutStuck"
	"svc-kubernetes-apps/KubeDeploymentGenerationMismatch"
	"svc-kubernetes-apps/KubeDeploymentReplicasMismatch"
	"svc-kubernetes-apps/KubeDeploymentRolloutStuck"
	"svc-kubernetes-apps/KubeHpaMaxedOut"
	"svc-kubernetes-apps/KubeHpaReplicasMismatch"
	"svc-kubernetes-apps/KubeJobFailed"
	"svc-kubernetes-apps/KubeJobNotCompleted"
	"svc-kubernetes-apps/KubePodCrashLooping"
	"svc-kubernetes-apps/KubePodNotReady"
	"svc-kubernetes-apps/KubeStatefulSetGenerationMismatch"
	"svc-kubernetes-apps/KubeStatefulSetReplicasMismatch"
	"svc-kubernetes-apps/KubeStatefulSetUpdateNotRolledOut"
)

hcps_alert_rules=(
	"hcp-cluster-operators-rules/HCPClusterOperatorDegraded"
	"hcp-cluster-operators-rules/HCPClusterOperatorUnavailable"
	"hcp-cluster-operators-rules/HCPClusterVersionFailing"
	"hypershift-cpo-monitor-rules/hypershiftCPODown"
	"kube-applier/KubeApplierApplyFailing"
	"kube-applier/KubeApplierDesiresMetricNotPresent"
	"kube-applier/KubeApplierReadFailing"

)

filters='["cluster-0001","cluster-0002","cluster-0003","cluster-0004","cluster-0005","cluster-0006","cluster-0007","cluster-0008","cluster-0009","cluster-0010"]'

mode="${1:-list}"

curl_flags=(--silent --show-error --fail-with-body
            --request PUT --header "Content-Type: application/json"
            --header "X-Ms-Client-Principal-Name: ${PRINCIPAL}")

if [[ "$mode" == "list" ]]; then
  # Print the whole catalog response for the scope. On error, show the raw
  # response body (and HTTP status) so a routing 404 ("route not found",
  # meaning the running admin API predates these routes) is distinguishable
  # from a real empty catalog.
  resp=$(curl --silent --show-error --write-out '\n%{http_code}' \
    --header "X-Ms-Client-Principal-Name: ${PRINCIPAL}" \
    "${URL}/admin/v1/alertrules/${SCOPE}") || true
  code=$(tail -n1 <<< "$resp")
  body=$(sed '$d' <<< "$resp")
  if [[ "$code" != "200" ]]; then
    echo "list failed: HTTP ${code}" >&2
    echo "${body}" >&2
    exit 1
  fi
  # Pretty-print the full body, falling back to raw text if it is not JSON.
  jq . <<< "$body" 2>/dev/null || echo "$body"
  exit 0
fi

if [[ "$mode" != "suppress" && "$mode" != "unsuppress" ]]; then
  echo "usage: $0 [suppress|unsuppress|list]   (list prints the full catalog response)" >&2
  exit 2
fi

# suppress_body builds a suppression declaration whose window spans from a
# random point in the past to a random point in the future: start is
# [MIN_DURATION_HOURS, MAX_DURATION_HOURS] hours before now, end is the same
# range after now. end is therefore always in the future, as the API requires.
suppress_body() {
  local span=$((MAX_DURATION_HOURS - MIN_DURATION_HOURS + 1))
  local past_hours=$((MIN_DURATION_HOURS + RANDOM % span))
  local future_hours=$((MIN_DURATION_HOURS + RANDOM % span))
  local start end
  start=$(date -u -d "-${past_hours} hours" +%Y-%m-%dT%H:%M:%SZ)
  end=$(date -u -d "+${future_hours} hours" +%Y-%m-%dT%H:%M:%SZ)
  echo "  window: -${past_hours}h -> +${future_hours}h (${start} -> ${end})" >&2
  jq -nc --argjson filters "$filters" --arg jira "$JIRA" --arg reason "$REASON" \
     --arg start "$start" --arg end "$end" \
     '{suppression: {filters: $filters, jira: $jira, reason: $reason, start: $start, end: $end}}'
}

# process_scope <scope> <alert rule>...  applies the current mode to every
# alert rule in one scope.
process_scope() {
  local scope="$1"; shift
  local alert
  for alert in "$@"; do
    echo "[${mode}] ${scope}/${alert}"
    local body
    if [[ "$mode" == "suppress" ]]; then
      body=$(suppress_body)
    else
      body='{"suppression": null}'
    fi
    curl "${curl_flags[@]}" --data "$body" "${URL}/admin/v1/alertrules/${scope}/${alert}" \
      | jq '{alertRuleName, generation, suppression, renderedAPRs, conditions}'
  done
}

process_scope services "${services_alert_rules[@]}"
process_scope hcps "${hcps_alert_rules[@]}"
