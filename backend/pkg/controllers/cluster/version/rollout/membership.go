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

// serviceProviderClustersForChannel returns the ServiceProviderClusters that belong to the given
// y-stream channel. A cluster belongs when its backing cluster's channel group matches and its
// membership minor equals the channel's minor. For EUS clusters the membership minor is the
// customer-requested (destination) minor, so a cluster bridging up (e.g. 4.20 -> 4.22) is attributed to
// its destination channel (eus-4.22) rather than an intermediate one. For other groups it is the
// effective minor (see clusterMinor). Clusters whose backing Cluster is gone or deleting, or which have
// no channel group, are not matched (there is no default channel group).
//
// It returns three sets. The first is the full accounting membership: every cluster that belongs to the
// channel, used for rollout status counts and the failure budget so a stalled EUS cluster still trips the
// budget. The second is the assignable membership: the accounting set minus EUS clusters still owned by
// the minor-upgrade controller mid-bridge, used for progressive z-stream assignment. The third is the
// bridging set (accounting minus assignable): EUS clusters mid-bridge to this channel's minor, whose
// transient desired version must be folded into the destination best version for accounting.
func serviceProviderClustersForChannel(ctx context.Context, serviceProviderClusterLister corelisters.ServiceProviderClusterLister, clusterLister corelisters.ClusterLister, yStreamChannel string) ([]*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, error) {
	clusters, err := clusterLister.List(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to list Clusters: %w", err)
	}
	serviceProviderClusters, err := serviceProviderClusterLister.List(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to list ServiceProviderClusters: %w", err)
	}
	return filterServiceProviderClustersForChannel(ctx, clusters, serviceProviderClusters, yStreamChannel)
}

// filterServiceProviderClustersForChannel returns the accounting, assignable, and bridging memberships
// for a channel (see serviceProviderClustersForChannel).
func filterServiceProviderClustersForChannel(ctx context.Context, clusters []*coreapi.Cluster, serviceProviderClusters []*coreapi.ServiceProviderCluster, yStreamChannel string) ([]*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, []*coreapi.ServiceProviderCluster, error) {
	logger := utils.LoggerFromContext(ctx).WithValues("ystreamChannel", yStreamChannel)
	profile, err := fleetapihelpers.RolloutVersionFromName(yStreamChannel)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("invalid y-stream channel %q: %w", yStreamChannel, err)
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
	var matched, assignable, bridging []*coreapi.ServiceProviderCluster
	for _, serviceProviderCluster := range serviceProviderClusters {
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
		requestedVersion, hasRequested := requestedVersionByClusterID[parentKey]
		// EUS clusters are attributed to their customer-requested (destination) minor so a cluster
		// bridging up counts against its destination rollout's budget, not an intermediate channel. Other
		// groups use the effective minor (desired, else earliest active).
		var membershipMinor string
		if channelGroup == metadataapi.ChannelGroupEus {
			if !hasRequested {
				logger.V(1).Info("Excluding cluster from rollout: EUS requested version unknown", "resourceID", serviceProviderCluster.ResourceID)
				continue
			}
			membershipMinor = minorString(requestedVersion)
		} else {
			effectiveMinor, ok := clusterMinor(serviceProviderCluster)
			if !ok {
				logger.V(1).Info("Excluding cluster from rollout: minor version unknown", "resourceID", serviceProviderCluster.ResourceID, "desiredVersion", versionString(serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion), "activeVersion", versionString(earliestActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions)))
				continue
			}
			membershipMinor = effectiveMinor
		}
		if membershipMinor != minor {
			logger.V(1).Info("Excluding cluster from rollout: minor version does not match", "resourceID", serviceProviderCluster.ResourceID, "clusterMinor", membershipMinor, "channelMinor", minor)
			continue
		}
		// An EUS cluster mid-bridge is owned by the minor-upgrade controller, which walks the bridge one
		// minor at a time, so progressive z-stream rollout must not compete for it and overwrite an
		// in-flight bridge step with a release that may have no route onward to the destination minor. Such
		// a cluster is excluded from the assignable set only; it stays in the accounting membership (as a
		// bridging cluster) so a stalled bridge still counts toward this destination channel's failure
		// budget. Two states flag a bridge still in flight to this channel's minor:
		//   1. The desired version is still below this channel's minor (same major): the cluster is
		//      stepping up and has not reached its destination minor yet.
		//   2. The control plane has completed only a lower minor of the same major than this channel's:
		//      desired may have reached this minor (entry hop), but the hop into it is not finished.
		//      Handing it to progressive rollout now would let that rollout jump desired to the channel
		//      best and skip the bridge edge the minor-upgrade controller selected. Ownership releases
		//      once the control plane completes a release in this minor.
		assignableCluster := true
		if channelGroup == metadataapi.ChannelGroupEus && channelMinorErr == nil {
			desired := serviceProviderCluster.Spec.ControlPlaneVersion.DesiredVersion
			highestCompleted := highestCompletedActiveVersion(serviceProviderCluster.Status.ControlPlaneVersion.ActiveVersions)
			if desired != nil && desired.Major == channelMinorVersion.Major && desired.Minor < channelMinorVersion.Minor {
				logger.V(1).Info("Excluding cluster from assignment: EUS bridge stepping up to this minor is owned by the minor-upgrade controller", "resourceID", serviceProviderCluster.ResourceID, "desiredVersion", versionString(desired), "channelMinor", minor)
				assignableCluster = false
			} else if highestCompleted != nil && highestCompleted.Major == channelMinorVersion.Major && highestCompleted.Minor < channelMinorVersion.Minor {
				logger.V(1).Info("Excluding cluster from assignment: EUS bridge entry hop into this minor is still in flight", "resourceID", serviceProviderCluster.ResourceID, "highestCompletedVersion", highestCompleted.String(), "channelMinor", minor)
				assignableCluster = false
			}
		}
		logger.V(1).Info("Including cluster in rollout channel", "resourceID", serviceProviderCluster.ResourceID, "assignable", assignableCluster)
		matched = append(matched, serviceProviderCluster)
		if assignableCluster {
			assignable = append(assignable, serviceProviderCluster)
		} else {
			bridging = append(bridging, serviceProviderCluster)
		}
	}
	return matched, assignable, bridging, nil
}
