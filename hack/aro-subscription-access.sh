#!/usr/bin/env bash
# Ensure the intended access on the ARO-managed subscriptions of one ARO-HCP CI
# environment (dev, int, stg or prod). Per subscription it enforces:
#
#   1. Direct, permanent Owner for each user in OWNER_USERS (the Service
#      Lifecycle principal engineers). Backup path if PIM is unavailable.
#   2. Direct, permanent Reader for each group in READER_GROUPS (currently
#      "aro-hcp-engineering-App Developer").
#   3. A PIM-eligible Owner assignment for the aro-hcp-owners group.
#
# Steps 1 and 2 run first; if either cannot be ensured the subscription is
# skipped, so a failed run never leaves a sub with PIM as its only Owner path.
# Idempotent: existing assignments are left alone. Only an open-ended,
# non-activated, unconditioned assignment at the subscription itself counts as
# present (a PIM activation does not). A matching assignment that carries an ABAC
# condition is updated in place to drop the condition (a conditioned Owner cannot
# hand out Owner, and a second unconditioned one would conflict with it).
# Nothing is ever deleted, except that --renew makes PIM replace the group's
# permanent Owner (observed on dev, ARO-28101).
#
# --renew gives the group's eligibility a fresh window (AdminExtend on the
# existing eligibility, AdminAssign when there is none), bypassing the
# "already eligible" skip.
#
# The caller needs Owner (or User Access Administrator) on each subscription:
# activate the PIM-eligible Owner of aro-hcp-owners first when that is all you hold.
#
# Subscriptions come from config/config-dev-ci.yaml:
#   clouds.dev.defaults.ci.<env>.{e2eSubscriptions,infrastructureSubscriptions}
#
# Usage: hack/aro-subscription-access.sh --env dev|int|stg|prod [--config FILE] [--group ID]
#                                        [--duration P365D] [--reason TEXT] [--renew] [--dry-run]
set -euo pipefail

OWNER_ROLE_ID="8e3af657-a8ff-443c-a75c-2fe8c4bcb635"
READER_ROLE_ID="acdd72a7-3385-48ef-bd42-f606fba81ae7"
GROUP_ID="30cac221-bded-4c8f-8746-c2ae1ea4777d" # aro-hcp-owners (PIM-eligible Owner)
OWNER_USERS=(rvazquez@redhat.com rgarciaa@redhat.com mmazur@redhat.com)
READER_GROUPS=("aro-hcp-engineering-App Developer")
REASON="ARO-28101: PIM-eligible Owner for aro-hcp-owners"
DURATION="P365D" # policy Expiration_Admin_Eligibility maximum
DRY_RUN=false
RENEW=false
CONFIG=""
ENVIRONMENT=""

while [ $# -gt 0 ]; do
  case "$1" in
    --env)      ENVIRONMENT="$2"; shift 2 ;;
    --config)   CONFIG="$2"; shift 2 ;;
    --group)    GROUP_ID="$2"; shift 2 ;;
    --duration) DURATION="$2"; shift 2 ;;
    --reason)   REASON="$2"; shift 2 ;;
    --renew)    RENEW=true; shift ;;
    --dry-run)  DRY_RUN=true; shift ;;
    -h|--help)  sed -n 2,32p "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

case "$ENVIRONMENT" in
  dev|int|stg|prod) ;;
  "") echo "ERROR: --env dev|int|stg|prod is required" >&2; exit 2 ;;
  *)  echo "ERROR: invalid --env '$ENVIRONMENT' (expected dev, int, stg or prod)" >&2; exit 2 ;;
esac

for tool in az yq jq uuidgen; do
  command -v "$tool" >/dev/null || { echo "ERROR: $tool is required" >&2; exit 1; }
done

if [ -z "$CONFIG" ]; then
  root="$(git rev-parse --show-toplevel 2>/dev/null || true)"
  CONFIG="${root:+$root/}config/config-dev-ci.yaml"
fi
[ -f "$CONFIG" ] || { echo "ERROR: config not found: $CONFIG (use --config)" >&2; exit 1; }

mapfile -t PAIRS < <(
  ENVIRONMENT="$ENVIRONMENT" yq -r '.clouds.dev.defaults.ci[strenv(ENVIRONMENT)] | (.e2eSubscriptions, .infrastructureSubscriptions) | select(. != null and . != "")' "$CONFIG" \
    | tr ',' '\n' | awk -F= 'NF && !seen[$1]++'
)
[ "${#PAIRS[@]}" -gt 0 ] || { echo "ERROR: no subscriptions for env '$ENVIRONMENT' in $CONFIG" >&2; exit 1; }
echo "Found ${#PAIRS[@]} subscriptions for env '$ENVIRONMENT' in $CONFIG"

az account show -o none 2>/dev/null || { echo "ERROR: not logged in (az login)" >&2; exit 1; }
START="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# Desired direct assignments as parallel arrays: label, principal id, type, role.
LABELS=(); PIDS=(); PTYPES=(); ROLES=()
add_desired() { LABELS+=("$1"); PIDS+=("$2"); PTYPES+=("$3"); ROLES+=("$4"); }

for upn in "${OWNER_USERS[@]}"; do
  id="$(az ad user show --id "$upn" --query id -o tsv 2>&1)" \
    || { echo "ERROR: cannot resolve user $upn: $id" >&2; exit 1; }
  add_desired "Owner:${upn%%@*}" "$id" User "$OWNER_ROLE_ID"
done
for g in "${READER_GROUPS[@]}"; do
  id="$(az ad group show --group "$g" --query id -o tsv 2>&1)" \
    || { echo "ERROR: cannot resolve group '$g': $id" >&2; exit 1; }
  add_desired "Reader:$g" "$id" Group "$READER_ROLE_ID"
done
echo "Ensuring direct: ${LABELS[*]}"

# ensure_access SUB: echoes a summary, returns non-zero on any failure.
ensure_access() {
  local sub="$1" i added="" pending="" present out body cond_name
  for i in "${!LABELS[@]}"; do
    local label="${LABELS[$i]}" pid="${PIDS[$i]}" ptype="${PTYPES[$i]}" role="${ROLES[$i]}"
    body="$(jq -nc --arg p "$pid" --arg t "$ptype" --arg r "/subscriptions/$sub/providers/Microsoft.Authorization/roleDefinitions/$role" \
      '{properties:{principalId:$p,roleDefinitionId:$r,principalType:$t}}')"
    # Drop the ABAC condition from an existing matching assignment (PUT with the
    # same name and no condition updates it in place).
    if ! cond_name="$(az rest --method GET -o tsv \
        --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleAssignments?api-version=2022-04-01&\$filter=principalId eq '$pid'" \
        --query "value[?ends_with(properties.roleDefinitionId, '$role') && properties.scope=='/subscriptions/$sub' && properties.condition!=null] | [0].name" 2>&1)"; then
      echo "cannot list conditioned assignments for $label: ${cond_name//$'\n'/ }"; return 1
    fi
    if [ -n "$cond_name" ] && [ "$cond_name" != "None" ]; then
      if $DRY_RUN; then added="$added ~$label(would uncondition)"; continue; fi
      if out="$(az rest --method PUT -o none \
          --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleAssignments/$cond_name?api-version=2022-04-01" \
          --body "$body" 2>&1)"; then
        added="$added ~$label(unconditioned)"; continue
      fi
      echo "cannot remove condition for $label: ${out//$'\n'/ }"; return 1
    fi
    # Schedule instances, not plain roleAssignments: PIM activations also show
    # up as role assignments but expire; only a non-activated, open-ended,
    # unconditioned "Assigned" instance at the subscription itself counts as
    # present (an ABAC-conditioned Owner cannot hand out Owner, so it is not one).
    if ! present="$(az rest --method GET -o tsv \
        --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleAssignmentScheduleInstances?api-version=2020-10-01&\$filter=principalId eq '$pid'" \
        --query "length(value[?ends_with(properties.roleDefinitionId, '$role') && properties.assignmentType=='Assigned' && properties.endDateTime==null && properties.condition==null && properties.scope=='/subscriptions/$sub'])" 2>&1)"; then
      echo "cannot list assignments for $label: ${present//$'\n'/ }"; return 1
    fi
    [ "${present:-0}" -gt 0 ] && continue
    if $DRY_RUN; then added="$added +$label(would add)"; continue; fi
    if out="$(az rest --method PUT -o none \
        --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleAssignments/$(uuidgen --sha1 --namespace @oid --name "$sub/$pid/$role")?api-version=2022-04-01" \
        --body "$body" 2>&1)"; then
      added="$added +$label"
    elif grep -qE 'RoleAssignmentExists|Conflict' <<<"$out"; then
      # Azure allows one assignment per principal+role+scope: a PIM activation
      # (or a conditioned assignment) of the same role blocks the direct one.
      pending="$pending $label"
    else
      echo "cannot add $label: ${out//$'\n'/ }"; return 1
    fi
  done
  if [ -n "$pending" ]; then
    echo "access INCOMPLETE ($added ) - blocked by an existing/PIM-activated assignment of the same role, re-run as another owner or after it expires:$pending"
    return 2
  fi
  echo "access ok${added:+ ($added )}"
}

ok=0; failed=0; incomplete=0
for pair in "${PAIRS[@]}"; do
  sub="${pair%%=*}"; name="${pair#*=}"
  printf '%-38s %s ... ' "$sub" "$name"

  rc=0; access="$(ensure_access "$sub")" || rc=$?
  if [ "$rc" -eq 1 ]; then
    echo "FAILED (direct access)"; echo "  $access" >&2; failed=$((failed+1)); continue
  fi
  [ "$rc" -eq 2 ] && incomplete=$((incomplete+1))
  printf '%s; ' "$access"

  if ! existing="$(az rest --method GET -o tsv \
      --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleEligibilitySchedules?api-version=2020-10-01&\$filter=principalId eq '$GROUP_ID'" \
      --query "value[?ends_with(properties.roleDefinitionId, '$OWNER_ROLE_ID') && properties.status=='Provisioned'] | [0].[properties.endDateTime, name]" 2>&1)"; then
    echo "FAILED (listing eligibility)"; echo "  ${existing//$'\n'/$'\n  '}" >&2; failed=$((failed+1)); continue
  fi
  ends=""; schedule_id=""
  if [ -n "$existing" ] && [ "$existing" != "None" ]; then
    { read -r ends; read -r schedule_id; } <<<"$existing"
  fi
  if [ -n "$ends" ] && ! $RENEW; then
    echo "already eligible (ends $ends)"; ok=$((ok+1)); continue
  fi
  request_type="AdminAssign"; [ -n "$schedule_id" ] && request_type="AdminExtend"
  if $DRY_RUN; then echo "would ${request_type#Admin} ($DURATION${ends:+, currently ends $ends})"; continue; fi

  body="$(jq -nc --arg p "$GROUP_ID" --arg r "/subscriptions/$sub/providers/Microsoft.Authorization/roleDefinitions/$OWNER_ROLE_ID" \
    --arg j "$REASON" --arg s "$START" --arg d "$DURATION" --arg t "$request_type" --arg id "$schedule_id" \
    '{properties:({principalId:$p,roleDefinitionId:$r,requestType:$t,justification:$j,
      scheduleInfo:{startDateTime:$s,expiration:{type:"AfterDuration",duration:$d}}}
      + (if $id != "" then {targetRoleEligibilityScheduleId:$id} else {} end))}')"

  if out="$(az rest --method PUT -o tsv \
      --url "https://management.azure.com/subscriptions/$sub/providers/Microsoft.Authorization/roleEligibilityScheduleRequests/$(uuidgen)?api-version=2020-10-01" \
      --body "$body" --query properties.status 2>&1)"; then
    echo "granted ($out)"; ok=$((ok+1))
  else
    echo "FAILED"; echo "  ${out//$'\n'/$'\n  '}" >&2; failed=$((failed+1))
  fi
done

echo "Done: $ok ok, $failed failed, $incomplete incomplete."
[ "$failed" -eq 0 ] && [ "$incomplete" -eq 0 ]
