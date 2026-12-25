// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validationutils

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azurecheckaccessv2client "github.com/Azure/checkaccess-v2-go-sdk/client"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/azure"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
)

// routeTableJoinMaxCheckGap allows for one late recheck, since a failed validation
// is normally rechecked after 60 to 90 seconds.
const routeTableJoinMaxCheckGap = 2 * nonpassedRetryBase

// ResultRecorder is implemented by validations that keep more than their own
// condition. The controller calls it for every result and saves both together.
type ResultRecorder interface {
	RecordResult(result ValidationResult, status *coreapi.ServiceProviderClusterStatus)
}

// RecordResult keeps RouteTableJoinMissing only while consecutive checks find the
// grant missing, so its LastTransitionTime is when that started. Any other result
// removes it, including an inconclusive one, which can leave the validation's own
// condition False. After a long gap between checks the condition starts over.
func (v *ControlPlaneIdentitiesPermissionsClusterValidation) RecordResult(result ValidationResult, status *coreapi.ServiceProviderClusterStatus) {
	if !v.recordRouteTableJoin || result.routeTableJoinMissing == nil {
		meta.RemoveStatusCondition(&status.FailureAttributionConditions, coreapi.RouteTableJoinMissingConditionType)
		status.RouteTableJoinLastMissingTime = nil
		return
	}
	now := metav1.Now()
	if !RouteTableJoinRecentlyMissing(status, now.Time) {
		meta.RemoveStatusCondition(&status.FailureAttributionConditions, coreapi.RouteTableJoinMissingConditionType)
	}
	status.RouteTableJoinLastMissingTime = &now
	meta.SetStatusCondition(&status.FailureAttributionConditions, *result.routeTableJoinMissing)
}

// RouteTableJoinRecentlyMissing reports whether the last check that found the grant
// missing is recent enough to assume it still is.
func RouteTableJoinRecentlyMissing(status *coreapi.ServiceProviderClusterStatus, now time.Time) bool {
	return status.RouteTableJoinLastMissingTime != nil && now.Sub(status.RouteTableJoinLastMissingTime.Time) <= routeTableJoinMaxCheckGap
}

// routeTableJoinMissing returns nil unless the cloud controller manager lacks the
// join grant on a customer-owned route table. An explicit deny isn't a missing grant.
func routeTableJoinMissing(cluster *coreapi.Cluster, missing []*identityResourceMissingPermissions) *metav1.Condition {
	platform := cluster.CustomerProperties.Platform
	identities := platform.OperatorsAuthentication.UserAssignedIdentities
	ccm := identities.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)]
	var grant *identityResourceMissingPermissions
	for _, candidate := range missing {
		if candidate == nil || !controllerutil.ResourceIDsEqual(candidate.Identity, ccm) {
			continue
		}
		for _, decision := range candidate.Decisions {
			if decision == nil || decision.IsDataAction || !strings.EqualFold(decision.ActionID, routeTableJoinAction) {
				continue
			}
			if decision.AccessDecision != azurecheckaccessv2client.NotAllowed || grant != nil {
				return nil
			}
			grant = candidate
		}
	}
	customerOwned := func(id *azcorearm.ResourceID) bool {
		return id != nil && id.ResourceGroupName != "" && strings.EqualFold(id.SubscriptionID, cluster.ID.SubscriptionID) &&
			!strings.EqualFold(id.ResourceGroupName, platform.ManagedResourceGroup)
	}
	if grant == nil || platform.ManagedResourceGroup == "" || controllerutil.ResourceIDsEqual(ccm, identities.ServiceManagedIdentity) ||
		!customerOwned(ccm) || !customerOwned(platform.SubnetID) || !customerOwned(grant.Resource) {
		return nil
	}
	reason := coreapi.RouteTableJoinMissingReasonOnlyMissingPermission
	if len(missing) != 1 || len(grant.Decisions) != 1 {
		reason = coreapi.RouteTableJoinMissingReasonOtherPermissionsMissing
	}
	return &metav1.Condition{
		Type:    coreapi.RouteTableJoinMissingConditionType,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: fmt.Sprintf("The cloud controller manager identity can't join route table %s", grant.Resource),
	}
}
