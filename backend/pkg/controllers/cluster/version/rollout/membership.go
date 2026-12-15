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

package rollout

import (
	"context"
	"fmt"
	"strings"

	"github.com/blang/semver/v4"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// clusterMinor returns the minor version that places a cluster in a rollout: the
// desired version's minor when set, otherwise the earliest active version's
// minor. The boolean is false when neither is known.
func clusterMinor(serviceProviderCluster *coreapi.ServiceProviderCluster) (string, bool) {
	if desired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion; desired != nil {
		return minorString(*desired), true
	}
	if active := earliestActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions); active != nil {
		return minorString(*active), true
	}
	return "", false
}

// serviceProviderClustersForChannel returns every ServiceProviderCluster that
// belongs to the given y-stream channel: its cluster's channel group matches and
// its effective minor (see clusterMinor) equals the channel's minor. Clusters
// whose backing Cluster is gone or deleting, or which have no
// channel group, are not matched (there is no default channel group).
//
// It returns two sets. The first is the full accounting membership: every cluster
// that belongs to the channel, used for rollout status counts and the failure
// budget so a stalled EUS cluster still trips the budget. The second is the
// assignable membership: the accounting set minus EUS clusters still owned by the
// minor-upgrade controller mid-bridge, used for progressive z-stream assignment.
func serviceProviderClustersForChannel(ctx context.Context, serviceProviderClusterLister corelisters.ServiceProviderClusterLister, clusterLister corelisters.ClusterLister, yStreamChannel string) ([]*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, error) {
	clusters, err := clusterLister.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list Clusters: %w", err)
	}
	serviceProviderClusters, err := serviceProviderClusterLister.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list ServiceProviderClusters: %w", err)
	}
	return filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, yStreamChannel)
}

// filterServiceProviderClustersForChannel returns the accounting membership and the assignable
// membership for a channel (see serviceProviderClustersForChannel).
func filterServiceProviderClustersForChannel(ctx context.Context, clusters []*coreapi.Cluster, serviceProviderClusters []*coreapi.ServiceProviderCluster, yStreamChannel string) ([]*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, error) {
	logger := utils.LoggerFromContext(ctx).WithValues("ystreamChannel", yStreamChannel)
	profile, err := fleetapihelpers.RolloutVersionFromName(yStreamChannel)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid y-stream channel %q: %w", yStreamChannel, err)
	}
	channelGroup, minor := profile.ChannelGroup, profile.ID
	channelMinorVersion, channelMinorErr := semver.ParseTolerant(minor)

	// A cluster with no channel group is not defaulted to any group; it simply
	// matches no rollout channel.
	channelGroupByClusterID := make(map[string]string, len(clusters))
	requestedVersionByClusterID := make(map[string]semver.Version, len(clusters))
	for _, cluster := range clusters {
		if cluster.ID == nil || cluster.ServiceProviderProperties.DeletionTimestamp != nil {
			continue
		}
		idKey := strings.ToLower(cluster.ID.String())
		channelGroupByClusterID[idKey] = cluster.CustomerProperties.Version.ChannelGroup
		if requestedVersion, err := semver.ParseTolerant(cluster.CustomerProperties.Version.ID); err == nil {
			requestedVersionByClusterID[idKey] = requestedVersion
		}
	}

	logger.Info("Matching clusters to rollout channel", "clusterCount", len(clusters), "serviceProviderClusterCount", len(serviceProviderClusters))
	var matched, assignable []*coreapi.ServiceProviderCluster
	for _, serviceProviderCluster := range serviceProviderClusters {
		clusterMinorVersion, ok := clusterMinor(serviceProviderCluster)
		if !ok || clusterMinorVersion != minor {
			logger.V(1).Info("Excluding cluster from rollout: minor version unknown or does not match", "resourceID", serviceProviderCluster.ResourceID, "minorKnown", ok, "clusterMinor", clusterMinorVersion, "channelMinor", minor, "desiredVersion", versionString(serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion), "activeVersion", versionString(earliestActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions)))
			continue
		}
		if serviceProviderCluster.ResourceID == nil || serviceProviderCluster.ResourceID.Parent == nil {
			logger.V(1).Info("Excluding cluster from rollout: missing cluster resource ID", "resourceID", serviceProviderCluster.ResourceID)
			continue
		}
		parentKey := strings.ToLower(serviceProviderCluster.ResourceID.Parent.String())
		clusterChannelGroup, ok := channelGroupByClusterID[parentKey]
		if !ok || clusterChannelGroup != channelGroup {
			logger.V(1).Info("Excluding cluster from rollout: backing cluster missing, deleting, or channel group does not match", "resourceID", serviceProviderCluster.ResourceID, "clusterFound", ok, "clusterChannelGroup", clusterChannelGroup, "channelGroup", channelGroup)
			continue
		}
		// An EUS cluster mid-bridge is owned by the minor-upgrade controller, which walks the bridge one
		// minor at a time, so progressive z-stream rollout must not compete for it and overwrite an
		// in-flight bridge step with a release that may have no route onward to the requested minor. Such
		// a cluster is excluded from the assignable set only; it stays in the accounting membership so a
		// stalled bridge still counts toward the channel's mismatched/failed totals and failure budget.
		// Two cases flag ownership:
		//   1. The customer-requested minor is above this channel's minor: the cluster is bridging up
		//      through a lower channel and has not reached its destination minor yet.
		//   2. The control plane has completed only a lower minor of the same major than this channel's:
		//      the cluster matched this (destination) channel by its desired version, but the entry hop
		//      into this minor is still in flight. Handing it to progressive rollout now would let that
		//      rollout jump desired to the channel best and skip the bridge edge the minor-upgrade
		//      controller selected. Ownership releases once the control plane completes this minor.
		assignableCluster := true
		if channelGroup == metadataapi.ChannelGroupEus && channelMinorErr == nil {
			if requestedVersion, ok := requestedVersionByClusterID[parentKey]; ok && requestedVersion.Major == channelMinorVersion.Major && requestedVersion.Minor > channelMinorVersion.Minor {
				logger.V(1).Info("Excluding cluster from assignment: EUS minor upgrade in progress is owned by the minor-upgrade controller", "resourceID", serviceProviderCluster.ResourceID, "requestedVersion", requestedVersion.String(), "channelMinor", minor)
				assignableCluster = false
			} else if highestCompleted := highestCompletedActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions); highestCompleted != nil && highestCompleted.Major == channelMinorVersion.Major && highestCompleted.Minor < channelMinorVersion.Minor {
				logger.V(1).Info("Excluding cluster from assignment: EUS bridge entry hop into this minor is still in flight", "resourceID", serviceProviderCluster.ResourceID, "highestCompletedVersion", highestCompleted.String(), "channelMinor", minor)
				assignableCluster = false
			}
		}
		logger.V(1).Info("Including cluster in rollout channel", "resourceID", serviceProviderCluster.ResourceID, "assignable", assignableCluster)
		matched = append(matched, serviceProviderCluster)
		if assignableCluster {
			assignable = append(assignable, serviceProviderCluster)
		}
	}
	return matched, assignable, nil
}
