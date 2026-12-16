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

package prometheus

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// HCPIdentity is the identity of the cluster that owns a hosted control plane,
// as carried by the _id and resource_id labels of its series.
type HCPIdentity struct {
	// ClusterID is the value of the _id label, the HostedCluster spec.clusterID.
	ClusterID string
	// ResourceID is the value of the resource_id label, the Azure resource ID
	// of the cluster.
	ResourceID string
}

func identityOf(seriesLabels map[string]string) HCPIdentity {
	return HCPIdentity{ClusterID: seriesLabels["_id"], ResourceID: seriesLabels["resource_id"]}
}

// complete reports whether both identity labels are set.
func (i HCPIdentity) complete() bool {
	return i.ClusterID != "" && i.ResourceID != ""
}

// agreesWith reports whether each identity label that is set equals the
// corresponding label of want. Azure resource IDs are case-insensitive.
func (i HCPIdentity) agreesWith(want HCPIdentity) bool {
	return (i.ClusterID == "" || i.ClusterID == want.ClusterID) &&
		(i.ResourceID == "" || strings.EqualFold(i.ResourceID, want.ResourceID))
}

func (i HCPIdentity) String() string {
	return fmt.Sprintf("_id=%q resource_id=%q", i.ClusterID, i.ResourceID)
}

// HostedClusterIdentities returns the identities that series of the management
// cluster kube-state-metrics, such as the hostedClusterAPI_* series, report for
// each HostedCluster, keyed by the name of the control plane namespace of the
// HostedCluster. HyperShift derives that name from the namespace and name of
// the HostedCluster, and the per-HCP kube-state-metrics series carry it as
// their hostedcontrolplane label. Series without a complete identity are
// ignored.
func HostedClusterIdentities(series []Result) map[string][]HCPIdentity {
	identities := map[string][]HCPIdentity{}
	for _, s := range series {
		namespace, name := s.Metric["namespace"], s.Metric["name"]
		identity := identityOf(s.Metric)
		if namespace == "" || name == "" || !identity.complete() {
			continue
		}
		controlPlaneNamespace := namespace + "-" + strings.ReplaceAll(name, ".", "-")
		if !slices.Contains(identities[controlPlaneNamespace], identity) {
			identities[controlPlaneNamespace] = append(identities[controlPlaneNamespace], identity)
		}
	}
	return identities
}

// HCPIdentityCheck is the result of comparing the identity labels of per-HCP
// series with the identities of their HostedClusters.
type HCPIdentityCheck struct {
	// Verified lists, sorted, the control plane namespaces that have a series
	// with the complete identity of their own HostedCluster.
	Verified []string
	// Mismatches describe, sorted, the series with an identity label that
	// differs from the identity of their own HostedCluster.
	Mismatches []string
	// Incomplete counts the series of known HostedClusters that lack one or
	// both identity labels. The labels are omitted while the identity is not
	// known yet.
	Incomplete int
	// Unknown counts the series whose HostedCluster has no identity, so they
	// cannot be verified.
	Unknown int
}

// CheckHCPIdentities compares the identity labels of each series with the
// identity of the HostedCluster that owns the control plane namespace in the
// hostedcontrolplane label of the series. A series is only verified by the
// identity of its own HostedCluster, so a series that carries the identity of
// another cluster is reported as a mismatch.
func CheckHCPIdentities(series []Result, hostedClusters map[string][]HCPIdentity) HCPIdentityCheck {
	var check HCPIdentityCheck
	verified := map[string]bool{}
	mismatches := map[string]bool{}
	for _, s := range series {
		controlPlaneNamespace := s.Metric["hostedcontrolplane"]
		got := identityOf(s.Metric)
		want, known := hostedClusters[controlPlaneNamespace]
		switch {
		case !known:
			check.Unknown++
		case !slices.ContainsFunc(want, got.agreesWith):
			wantStrings := make([]string, 0, len(want))
			for _, w := range want {
				wantStrings = append(wantStrings, w.String())
			}
			mismatches[fmt.Sprintf("hostedcontrolplane %q has %s, its HostedCluster has %s",
				controlPlaneNamespace, got, strings.Join(wantStrings, " or "))] = true
		case !got.complete():
			check.Incomplete++
		default:
			verified[controlPlaneNamespace] = true
		}
	}
	check.Verified = slices.Sorted(maps.Keys(verified))
	check.Mismatches = slices.Sorted(maps.Keys(mismatches))
	return check
}
