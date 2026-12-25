// Copyright 2025 Microsoft Corporation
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

package operations

import (
	"context"
	"fmt"
	"time"

	"github.com/blang/semver/v4"

	utilsclock "k8s.io/utils/clock"
	"k8s.io/utils/lru"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/internal/utils/apihelpers"
)

type clusterUpdateValidationCheck struct {
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	clock                        utilsclock.PassiveClock
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateValidationCheck)(nil)

func (c *clusterUpdateValidationCheck) GetSourceName() string {
	return "clusterValidation"
}

func (c *clusterUpdateValidationCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	serviceProviderCluster, err := c.serviceProviderClusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "serviceProviderCluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get service provider cluster from cache: %w", err))
	}

	return clusterValidationOperationState(serviceProviderCluster, operation.StartTime, c.clock.Now()), nil
}

type clusterUpdateDesiredVersionCheck struct {
	clusterLister                   corelisters.ClusterLister
	serviceProviderClusterLister    corelisters.ServiceProviderClusterLister
	clock                           utilsclock.PassiveClock
	desiredVersionMismatchFirstSeen *lru.Cache
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateDesiredVersionCheck)(nil)

func (c *clusterUpdateDesiredVersionCheck) GetSourceName() string {
	return "controlPlaneDesiredVersionResolution"
}

func (c *clusterUpdateDesiredVersionCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	existingCluster, err := c.clusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}

	spc, err := c.serviceProviderClusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "serviceProviderCluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get service provider cluster from cache: %w", err))
	}

	customerDesiredVersion, err := semver.ParseTolerant(existingCluster.CustomerProperties.Version.ID)
	if err != nil {
		return nil, utils.TrackError(err)
	}

	// Forced assignment takes precedence over initial, minor, and normal rollout
	// assignment. Report an incompatible override directly instead of waiting
	// for a resolution that the normal controllers intentionally will not make.
	forced := spc.Spec.PinnedVersion.ExactVersion
	if forced == nil {
		forced = existingCluster.ServiceProviderProperties.ExperimentalFeatures.ControlPlaneExactVersion
	}
	if forced != nil && (customerDesiredVersion.Major != forced.Major || customerDesiredVersion.Minor != forced.Minor) {
		c.desiredVersionMismatchFirstSeen.Remove(operation.ResourceID.String())
		return operationbase.NewFailedOperationState(coreapi.CloudErrorCodeInvalidRequestContent,
			fmt.Sprintf("requested cluster version %s conflicts with forced control plane version %s", existingCluster.CustomerProperties.Version.ID, forced), nil), nil
	}

	resultingDesiredVersion := spc.Spec.ControlPlaneVersion.DesiredVersion

	// What the resolved desired version has to match depends on how the customer expressed intent.
	// mismatchDetail names that target in the customer-facing messages below.
	var matched bool
	mismatchDetail := fmt.Sprintf("'%s' cluster version", existingCluster.CustomerProperties.Version.ID)
	if forced != nil {
		// A pinned cluster must converge on the pin itself, not merely on its release line.
		// version.id carries a bare MAJOR.MINOR, so the Major/Minor compare below would report
		// Succeeded the moment the pin was edited within a minor, while DesiredVersion still held
		// the previous z-stream. Comparing with EQ is safe: the forced-version precedence check
		// above already rejects a pin whose release line differs from version.id. forced follows
		// the same precedence ForcedClusterDesiredVersion applies, so an SRE PinnedVersion
		// is the target even when an experimental exact override is also set.
		matched = resultingDesiredVersion != nil && resultingDesiredVersion.EQ(*forced)
		mismatchDetail = fmt.Sprintf("pinned exact version %s", forced)
	} else {
		// version.id is only ever a release line, so a Major/Minor compare is all that is available.
		matched = resultingDesiredVersion != nil &&
			customerDesiredVersion.Major == resultingDesiredVersion.Major &&
			customerDesiredVersion.Minor == resultingDesiredVersion.Minor
	}

	if matched {
		c.desiredVersionMismatchFirstSeen.Remove(operation.ResourceID.String())
		return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, ""), nil
	}

	// An EUS two-minor upgrade (e.g. 4.20 -> 4.22) is walked one graph edge per completed release
	// (4.20.48 -> 4.20.49 -> 4.21.45 -> 4.22.25), so the resolved desired version sits at an
	// intermediate release below the requested even minor for several steps. That is correct
	// in-progress resolution, not a stuck assignment, so it must not be failed by the
	// assignment-resolution timeout; the overall update deadline bounds the stepping instead.
	if forced == nil && existingCluster.CustomerProperties.Version.ChannelGroup == metadataapi.ChannelGroupEus &&
		resultingDesiredVersion != nil &&
		resultingDesiredVersion.Major == customerDesiredVersion.Major &&
		resultingDesiredVersion.Minor < customerDesiredVersion.Minor {
		c.desiredVersionMismatchFirstSeen.Remove(operation.ResourceID.String())
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating,
			fmt.Sprintf("stepping control plane version through intermediate release %s toward %s",
				resultingDesiredVersion, existingCluster.CustomerProperties.Version.ID)), nil
	}

	// Initial and minor rollout assignment resolve the version on the SPC.
	// The removed ControlPlaneDesiredVersion controller no longer produces
	// IntentFailed; reading or creating its status document cannot report
	// progress. Bound the wait for the current assignment controllers instead.
	pending := operationbase.NewOperationState(coreapi.ProvisioningStateAccepted,
		fmt.Sprintf("resolved desired version does not match %s", mismatchDetail))
	firstSeen, ok := c.desiredVersionMismatchFirstSeen.Get(operation.ResourceID.String())
	if !ok {
		c.desiredVersionMismatchFirstSeen.Add(operation.ResourceID.String(), c.clock.Now())
		return pending, nil
	}
	if c.clock.Since(firstSeen.(time.Time)) <= operationbase.DesiredVersionResolutionTimeout {
		return pending, nil
	}
	msg := fmt.Sprintf(
		"timed out after %.0fs waiting for resolution of desired version from %s",
		operationbase.DesiredVersionResolutionTimeout.Seconds(),
		mismatchDetail,
	)
	c.desiredVersionMismatchFirstSeen.Remove(operation.ResourceID.String())
	return operationbase.NewFailedOperationState(coreapi.CloudErrorCodeInternalServerError, msg, nil), nil
}

type clusterUpdateClusterServiceStatusCheck struct {
	clusterLister        corelisters.ClusterLister
	clusterServiceClient ocm.ClusterServiceClientSpec
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateClusterServiceStatusCheck)(nil)

func (c *clusterUpdateClusterServiceStatusCheck) GetSourceName() string {
	return "clusterServiceClusterStatus"
}

func (c *clusterUpdateClusterServiceStatusCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	cluster, err := c.clusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}

	// Deletion may have cleared the ID since SynchronizeOperation read the cluster.
	if cluster.ServiceProviderProperties.ClusterServiceID == nil || len(cluster.ServiceProviderProperties.ClusterServiceID.String()) == 0 {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "cluster service ID is not set"), nil
	}
	csClusterGetter := input.ClusterServiceOnceGetter
	csCluster, err := csClusterGetter(ctx, cluster.ServiceProviderProperties.ClusterServiceID)
	if err != nil && ocm.IsOCMErrorStatus404(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "cluster service cluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster service cluster from cluster service: %w", err))
	}
	existingCSClusterStatus, clusterServiceID := csCluster.Status(), *cluster.ServiceProviderProperties.ClusterServiceID
	logger := utils.LoggerFromContext(ctx)

	csCtx, cancel := context.WithTimeout(ctx, controllerutils.CSReadTimeout)
	defer cancel()

	newOperationStatus, opError, err := operationbase.ConvertClusterStatus(csCtx, c.clusterServiceClient, operation, existingCSClusterStatus, clusterServiceID)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	logger.Info("new status via cluster-service", "newStatus", newOperationStatus, "newOperationError", opError)
	state := operationbase.NewOperationState(newOperationStatus, operationbase.ClusterServiceOperationMessage(existingCSClusterStatus, opError))
	if opError != nil {
		state.Message = opError.Message
		state.WithCloudErrorCode(opError.Code)
	}

	return state, nil
}

type clusterUpdateClusterServiceSpecCheck struct {
	clusterLister corelisters.ClusterLister
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateClusterServiceSpecCheck)(nil)

func (c *clusterUpdateClusterServiceSpecCheck) GetSourceName() string {
	return "clusterServiceClusterSpec"
}

func (c *clusterUpdateClusterServiceSpecCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	cluster, err := c.clusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}

	if cluster.ServiceProviderProperties.ClusterServiceID == nil || len(cluster.ServiceProviderProperties.ClusterServiceID.String()) == 0 {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "cluster service ID is not set"), nil
	}
	csClusterGetter := input.ClusterServiceOnceGetter
	csCluster, err := csClusterGetter(ctx, cluster.ServiceProviderProperties.ClusterServiceID)
	if err != nil && ocm.IsOCMErrorStatus404(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "cluster service cluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster service cluster from cluster service: %w", err))
	}

	if matches, message := c.clusterServiceClusterSpecMatchesDesired(cluster, csCluster); !matches {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, message), nil
	}
	return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, ""), nil
}

type clusterUpdateHostedClusterCheck struct {
	clusterLister                corelisters.ClusterLister
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateHostedClusterCheck)(nil)

func (c *clusterUpdateHostedClusterCheck) GetSourceName() string {
	return "hypershiftHostedCluster"
}

func (c *clusterUpdateHostedClusterCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	cluster, err := c.clusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get cluster from cache: %w", err))
	}

	spc, err := c.serviceProviderClusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "serviceProviderCluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get service provider cluster from cache: %w", err))
	}

	hostedCluster, _, err := kubeapplierhelpers.GetCachedHostedClusterForCluster(
		ctx,
		c.readDesireLister,
		cluster.ID.SubscriptionID,
		cluster.ID.ResourceGroupName,
		cluster.ID.Name,
	)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if hostedCluster == nil {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "Hypershift HostedCluster has not been observed yet"), nil
	}

	if matches, message := c.hypershiftHostedClusterSpecMatchesDesired(cluster, spc, hostedCluster); !matches {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, message), nil
	}

	// TODO: add hypershiftHostedClusterStatusMatchesDesired to perform checks against Hypershift's HostedCluster status.

	return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, ""), nil
}

type clusterUpdateAutoscalerCheck struct {
	serviceProviderClusterLister corelisters.ServiceProviderClusterLister
	readDesireLister             kubeapplierlisters.ReadDesireLister
}

var _ operationbase.OperationStatusCalculator[clusterUpdateOperationStatusInput] = (*clusterUpdateAutoscalerCheck)(nil)

func (c *clusterUpdateAutoscalerCheck) GetSourceName() string {
	return "hypershiftControlPlaneClusterAutoscaler"
}

func (c *clusterUpdateAutoscalerCheck) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, input clusterUpdateOperationStatusInput) (*operationbase.OperationState, error) {
	logger := utils.LoggerFromContext(ctx)

	spc, err := c.serviceProviderClusterLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name)
	if cosmosstorageutils.IsNotFoundError(err) {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "serviceProviderCluster is not available"), nil
	}
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get service provider cluster from cache: %w", err))
	}

	lowest, _ := apihelpers.FindLowestAndHighestClusterVersion(spc.Status.ControlPlaneVersion.ActiveVersions)
	if lowest == nil {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "control plane active versions not yet reported"), nil
	}
	// Compare major.minor only so pre-release builds (e.g. nightlies like
	// 4.20.0-0.nightly-...) still satisfy the 4.20+ autoscaler gate.
	lowestMajorMinor := semver.Version{Major: lowest.Major, Minor: lowest.Minor}
	if !lowestMajorMinor.GTE(semver.Version{Major: 4, Minor: 20}) {
		msg := fmt.Sprintf(
			`lowest active control plane version %q does not support ControlPlaneComponent cluster-autoscaler (requires 4.20+)`,
			lowest.String(),
		)
		return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, msg), nil
	}

	controlPlaneComponent, err := kubeapplierhelpers.GetCachedControlPlaneClusterAutoscalerForCluster(
		ctx, c.readDesireLister,
		operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Name,
	)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if controlPlaneComponent == nil {
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, "cluster autoscaler state not cached yet"), nil
	}
	if !c.isControlPlaneClusterAutoscalerReady(controlPlaneComponent) {
		message := c.controlPlaneClusterAutoscalerNotReadyMessage(controlPlaneComponent)
		logger.Info("cluster autoscaler ControlPlaneComponent is not ready", "message", message)
		return operationbase.NewOperationState(coreapi.ProvisioningStateUpdating, message), nil
	}
	return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, ""), nil
}
