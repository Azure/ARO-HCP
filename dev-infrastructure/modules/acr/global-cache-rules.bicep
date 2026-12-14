/*
Pull-through cache rules for the global ACRs.

Shared by global-acr-config.bicep (creates the credential sets and cache rules
in a deployment stack) and global-acr-config-permissions.bicep (grants each
credential set's identity read access to its pull secret in the global KV), so
both steps always agree on the list of rules.

Never reuse the ruleName of a removed rule: removing a rule deletes its
credential set (and identity) but not the role assignment, whose name is
derived from the ruleName. A new credential set under the same ruleName gets a
new principal and the old role assignment blocks it
(RoleAssignmentUpdateNotPermitted). Pick a new ruleName instead.
*/

@export()
var ocpCacheRules = [
  {
    ruleName: 'openshiftReleaseDev'
    sourceRepo: 'quay.io/openshift-release-dev/*'
    targetRepo: 'openshift-release-dev/*'
    userIdentifier: 'quay-username'
    passwordIdentifier: 'quay-password'
    loginServer: 'quay.io'
  }
  {
    ruleName: 'redhat-user-workloads-crt-redhat-acm-tenant'
    sourceRepo: 'quay.io/redhat-user-workloads/crt-redhat-acm-tenant/*'
    targetRepo: 'quay-cache/redhat-user-workloads/crt-redhat-acm-tenant/*'
    userIdentifier: 'quay-username'
    passwordIdentifier: 'quay-password'
    loginServer: 'quay.io'
  }
]

@export()
var ocpRedhatProdCacheRules = [
  {
    ruleName: 'redhat-prod-redhat-operator-index'
    sourceRepo: 'quay.io/redhat-prod/redhat----redhat-operator-index'
    targetRepo: 'rrio/redhat/redhat-operator-index'
    userIdentifier: 'redhat-prod-quay-username'
    passwordIdentifier: 'redhat-prod-quay-password'
    loginServer: 'quay.io'
  }
]

@export()
var ocpRedhatPendingCacheRules = [
  {
    ruleName: 'redhat-pending-certified-operator-index'
    sourceRepo: 'quay.io/redhat-pending/redhat----certified-operator-index'
    targetRepo: 'rrio/redhat/certified-operator-index'
    userIdentifier: 'redhat-pending-quay-username'
    passwordIdentifier: 'redhat-pending-quay-password'
    loginServer: 'quay.io'
  }
  {
    ruleName: 'redhat-pending-community-operator-index'
    sourceRepo: 'quay.io/redhat-pending/redhat----community-operator-index'
    targetRepo: 'rrio/redhat/community-operator-index'
    userIdentifier: 'redhat-pending-quay-username'
    passwordIdentifier: 'redhat-pending-quay-password'
    loginServer: 'quay.io'
  }
  {
    ruleName: 'redhat-pending-redhat-marketplace-index'
    sourceRepo: 'quay.io/redhat-pending/redhat----redhat-marketplace-index'
    targetRepo: 'rrio/redhat/redhat-marketplace-index'
    userIdentifier: 'redhat-pending-quay-username'
    passwordIdentifier: 'redhat-pending-quay-password'
    loginServer: 'quay.io'
  }
]

// Pull-through cache of the embargoed (private) openshift-release-dev
// repositories. Uses a dedicated quay pull secret (quay-priv-username /
// quay-priv-password) rather than the quay-username/quay-password pair used
// by the public OCP rules above.
@export()
var ocpControlPlaneEmbargoCacheRules = [
  {
    ruleName: 'ocp-v4-0-art-dev-priv'
    sourceRepo: 'quay.io/openshift-release-dev/ocp-v4.0-art-dev-priv'
    targetRepo: 'openshift-release-dev/ocp-v4.0-art-dev-priv'
    userIdentifier: 'quay-priv-username'
    passwordIdentifier: 'quay-priv-password'
    loginServer: 'quay.io'
  }
  {
    ruleName: 'ocp-v5-0-art-dev-priv'
    sourceRepo: 'quay.io/openshift-release-dev/ocp-v5.0-art-dev-priv'
    targetRepo: 'openshift-release-dev/ocp-v5.0-art-dev-priv'
    userIdentifier: 'quay-priv-username'
    passwordIdentifier: 'quay-priv-password'
    loginServer: 'quay.io'
  }
  {
    ruleName: 'ocp-release-priv'
    sourceRepo: 'quay.io/openshift-release-dev/ocp-release-priv'
    targetRepo: 'openshift-release-dev/ocp-release-priv'
    userIdentifier: 'quay-priv-username'
    passwordIdentifier: 'quay-priv-password'
    loginServer: 'quay.io'
  }
]

@export()
var svcCacheRules = [
  {
    ruleName: 'acm-d-multicluster-engine'
    sourceRepo: 'quay.io/acm-d/*'
    targetRepo: 'acm-d-cache/*'
    userIdentifier: 'acm-d-username'
    passwordIdentifier: 'acm-d-password'
    loginServer: 'quay.io'
  }
  // Keep a distinct fixed target so this source can override the acm-d wildcard mapping.
  {
    ruleName: 'governance-policy-propagator-acm-216'
    sourceRepo: 'quay.io/redhat-user-workloads/crt-redhat-acm-tenant/governance-policy-propagator-acm-216'
    targetRepo: 'acm-d-cache/governance-policy-propagator-acm-216'
    userIdentifier: 'quay-username'
    passwordIdentifier: 'quay-password'
    loginServer: 'quay.io'
  }
]
