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
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azurecheckaccessv2client "github.com/Azure/checkaccess-v2-go-sdk/client"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/internal/azure"
	controllerutil "github.com/Azure/ARO-HCP/internal/controllerutils"
)

// Failed validations recheck after 60-90 seconds. A missed recheck is
// insufficient evidence even if the displayed condition is still False.
const missingRouteTableJoinLifetime = 2 * nonpassedRetryBase

// ResultRecorder is implemented by validations that keep more than a condition.
// The controller calls it for every result, before the Replace that also stores
// the condition, so a check that raced with another write records nothing.
type ResultRecorder interface {
	RecordResult(result ValidationResult, status *coreapi.ServiceProviderClusterStatus)
}

// RecordResult keeps the original start time only while consecutive checks of one
// operation report the same missing grant. Any other result, including an
// inconclusive one, clears the record. So does a check while recording is off,
// since a later one can't tell what that check found.
func (v *ControlPlaneIdentitiesPermissionsClusterValidation) RecordResult(result ValidationResult, status *coreapi.ServiceProviderClusterStatus) {
	if !v.recordMissingRouteTableJoin {
		status.MissingRouteTableJoin = nil
		return
	}
	previous, current := status.MissingRouteTableJoin, result.missingRouteTableJoin
	if current != nil && previous != nil && sameMissingGrant(previous, current) {
		if gap := current.LastObservedTime.Sub(previous.LastObservedTime.Time); gap >= 0 && gap <= missingRouteTableJoinLifetime {
			current = current.DeepCopy()
			current.FirstObservedTime = previous.FirstObservedTime
		}
	}
	status.MissingRouteTableJoin = current
}

func sameMissingGrant(a, b *coreapi.MissingRouteTableJoin) bool {
	return a.OperationID == b.OperationID && strings.EqualFold(a.TenantID, b.TenantID) &&
		controllerutil.ResourceIDsEqual(a.IdentityResourceID, b.IdentityResourceID) &&
		controllerutil.ResourceIDsEqual(a.SubnetResourceID, b.SubnetResourceID) &&
		controllerutil.ResourceIDsEqual(a.RouteTableResourceID, b.RouteTableResourceID)
}

// observeMissingRouteTableJoin returns nil unless the cloud controller manager
// lacks the join grant on a customer-owned route table. An explicit deny isn't a
// missing grant, and other missing permissions only make it not the sole one.
func observeMissingRouteTableJoin(cluster *coreapi.Cluster, tenantID string, missing []*identityResourceMissingPermissions, checkedAt time.Time) *coreapi.MissingRouteTableJoin {
	if tenantID == "" || checkedAt.IsZero() || cluster.ServiceProviderProperties.ActiveOperationID == "" {
		return nil
	}
	var grant *identityResourceMissingPermissions
	ccm := cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)]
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
	if grant == nil {
		return nil
	}
	// Cosmos keeps whole seconds.
	observedAt := metav1.NewTime(checkedAt.Truncate(time.Second))
	observed := &coreapi.MissingRouteTableJoin{
		OperationID:           cluster.ServiceProviderProperties.ActiveOperationID,
		TenantID:              tenantID,
		IdentityResourceID:    coreapi.DeepCopyResourceID(grant.Identity),
		SubnetResourceID:      coreapi.DeepCopyResourceID(cluster.CustomerProperties.Platform.SubnetID),
		RouteTableResourceID:  coreapi.DeepCopyResourceID(grant.Resource),
		SoleMissingPermission: len(missing) == 1 && len(grant.Decisions) == 1,
		FirstObservedTime:     observedAt,
		LastObservedTime:      observedAt,
	}
	if !missingGrantMatchesCluster(observed, cluster) {
		return nil
	}
	return observed
}

// missingGrantMatchesCluster requires the record to describe the cluster's
// current identity and subnet, all of them customer-owned.
func missingGrantMatchesCluster(record *coreapi.MissingRouteTableJoin, cluster *coreapi.Cluster) bool {
	platform := cluster.CustomerProperties.Platform
	identities := platform.OperatorsAuthentication.UserAssignedIdentities
	ccm := identities.ControlPlaneOperators[string(azure.ClusterOperatorIdentifierCloudControllerManager)]
	customerOwned := func(id *azcorearm.ResourceID, resourceType string) bool {
		return id != nil && id.ResourceGroupName != "" && strings.EqualFold(id.ResourceType.String(), resourceType) &&
			strings.EqualFold(id.SubscriptionID, cluster.ID.SubscriptionID) && !strings.EqualFold(id.ResourceGroupName, platform.ManagedResourceGroup)
	}
	return platform.ManagedResourceGroup != "" && identities.ServiceManagedIdentity != nil &&
		customerOwned(record.IdentityResourceID, "Microsoft.ManagedIdentity/userAssignedIdentities") &&
		customerOwned(record.SubnetResourceID, "Microsoft.Network/virtualNetworks/subnets") &&
		customerOwned(record.RouteTableResourceID, "Microsoft.Network/routeTables") &&
		controllerutil.ResourceIDsEqual(record.IdentityResourceID, ccm) && !controllerutil.ResourceIDsEqual(ccm, identities.ServiceManagedIdentity) &&
		controllerutil.ResourceIDsEqual(record.SubnetResourceID, platform.SubnetID)
}

// MissingRouteTableJoinConfirmed reports whether the record covers this operation
// and cluster, lasted the whole grace period, and was refreshed recently.
func MissingRouteTableJoinConfirmed(record *coreapi.MissingRouteTableJoin, op *coreapi.Operation, cluster *coreapi.Cluster, now time.Time, grace time.Duration) bool {
	if record == nil || !record.SoleMissingPermission || op.OperationID == nil || record.OperationID != op.OperationID.Name ||
		!strings.EqualFold(record.TenantID, op.TenantID) || !controllerutil.ResourceIDsEqual(op.ExternalID, cluster.ID) ||
		cluster.ServiceProviderProperties.DeletionTimestamp != nil || !missingGrantMatchesCluster(record, cluster) {
		return false
	}
	age := now.Sub(record.LastObservedTime.Time)
	return now.Sub(record.FirstObservedTime.Time) >= grace && age >= 0 && age <= missingRouteTableJoinLifetime
}
