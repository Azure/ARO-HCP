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

package framework

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	hcpsdk "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
)

const IdentityConsumerGuardEnvvar = leaseenv.IdentityConsumerGuardMode

// IdentityConsumerGuardMode validates the configured policy, defaulting to disabled.
func IdentityConsumerGuardMode(mode string) (string, error) {
	if mode == "" {
		mode = "disabled"
	}
	if mode != "disabled" && mode != "enforce" && mode != "audit" {
		return "", fmt.Errorf("%s must be disabled, audit or enforce, got %q", IdentityConsumerGuardEnvvar, mode)
	}
	return mode, nil
}

// FilterIdentityConsumers20261001 skips disabled scans and excludes referenced containers in enforce mode.
func FilterIdentityConsumers20261001(ctx context.Context, factory *hcpsdk.ClientFactory, subscriptionID string, containers []string, phase, mode string) ([]string, error) {
	mode, err := IdentityConsumerGuardMode(mode)
	if err != nil {
		return nil, err
	}
	if mode == "disabled" {
		return containers, ctx.Err()
	}
	logger := logr.FromContextOrDiscard(ctx).WithValues(
		"phase", phase, "guardMode", mode, "subscriptionID", subscriptionID,
		"identityContainers", containers, "job", os.Getenv("JOB_NAME"), "buildID", os.Getenv("BUILD_ID"),
	)
	referencedContainers := map[string]bool{}
	stats, err := checkIdentityConsumers20261001(ctx, factory, subscriptionID, containers, func(reference *identityConsumerReferenceError) {
		referencedContainers[reference.container] = true
		logger.Error(reference, "Identity container is still referenced",
			"identity", reference.identity, "consumer", reference.consumer, "container", reference.container, "blocked", mode == "enforce")
	})
	if err != nil {
		logger.Error(err, "Identity consumer guard could not establish safe cleanup and reuse",
			"blocked", mode == "enforce" || ctx.Err() != nil,
			"clustersScanned", stats.clustersScanned,
			"nodePoolsScanned", stats.nodePoolsScanned,
			"identityReferencesChecked", stats.identityReferencesChecked,
		)
		if mode == "enforce" || ctx.Err() != nil {
			return nil, err
		}
		return containers, nil
	}
	available := make([]string, 0, len(containers))
	for _, container := range containers {
		if mode == "audit" || !referencedContainers[container] {
			available = append(available, container)
		}
	}
	logger.Info("Identity consumer inventory completed",
		"clustersScanned", stats.clustersScanned,
		"nodePoolsScanned", stats.nodePoolsScanned,
		"identityReferencesChecked", stats.identityReferencesChecked,
		"referencedContainers", len(referencedContainers),
		"availableContainers", len(available),
		"blocked", len(available) != len(containers),
	)
	return available, nil
}

type identityConsumerScanStats struct {
	clustersScanned           int
	nodePoolsScanned          int
	identityReferencesChecked int
}

type identityConsumerReferenceError struct {
	identity  string
	consumer  string
	container string
}

// Error identifies the consumer preventing identity cleanup and reuse.
func (e *identityConsumerReferenceError) Error() string {
	return fmt.Sprintf("identity %q is still referenced by consumer %q", e.identity, e.consumer)
}

// Checks every HCP and node-pool page before declaring the inventory safe.
func checkIdentityConsumers20261001(ctx context.Context, factory *hcpsdk.ClientFactory, subscriptionID string, containers []string, onReference func(*identityConsumerReferenceError)) (identityConsumerScanStats, error) {
	var stats identityConsumerScanStats
	if factory == nil || subscriptionID == "" || len(containers) == 0 {
		return stats, errors.New("consumer check requires an HCP client, resolved subscription and identity containers")
	}
	identityNames := append(NewDefaultIdentities().ToSlice(), OptionalIdentityNames()...)
	leased := map[string]string{}
	for _, group := range containers {
		for _, name := range identityNames {
			id := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.ManagedIdentity/userAssignedIdentities/%s", subscriptionID, group, name)
			leased[strings.ToLower(id)] = group
		}
	}
	clusters := factory.NewHcpOpenShiftClustersClient().NewListBySubscriptionPager(nil)
	for clusters.More() {
		page, err := clusters.NextPage(ctx)
		if err != nil {
			return stats, fmt.Errorf("failed listing HCP consumers in subscription %q: %w", subscriptionID, err)
		}
		if page.Value == nil {
			return stats, errors.New("HCP consumer list has no value array")
		}
	clusterLoop:
		for _, cluster := range page.Value {
			if cluster == nil || cluster.ID == nil {
				return stats, errors.New("HCP consumer list contains an entry without an ID")
			}
			id, err := azcorearm.ParseResourceID(*cluster.ID)
			if err != nil || !strings.EqualFold(id.SubscriptionID, subscriptionID) || !strings.EqualFold(id.ResourceType.String(), "Microsoft.RedHatOpenShift/hcpOpenShiftClusters") {
				return stats, fmt.Errorf("HCP consumer list contains an invalid cluster ID %q", *cluster.ID)
			}
			if cluster.Properties == nil || cluster.Properties.Platform == nil ||
				cluster.Properties.Platform.OperatorsAuthentication == nil ||
				cluster.Properties.Platform.OperatorsAuthentication.UserAssignedIdentities == nil {
				return stats, fmt.Errorf("cannot inspect operator identities for HCP %q", *cluster.ID)
			}
			profile := cluster.Properties.Platform.OperatorsAuthentication.UserAssignedIdentities
			if profile.ServiceManagedIdentity == nil || len(profile.ControlPlaneOperators) == 0 || len(profile.DataPlaneOperators) == 0 {
				return stats, fmt.Errorf("incomplete operator identity profile for HCP %q", *cluster.ID)
			}
			references := []*string{profile.ServiceManagedIdentity}
			var clusterReferences []*identityConsumerReferenceError
			collectReference := func(reference *identityConsumerReferenceError) {
				clusterReferences = append(clusterReferences, reference)
			}
			if registry := cluster.Properties.Platform.ContainerRegistry; registry != nil {
				references = append(references, registry.ManagedIdentity)
			}
			for _, identity := range profile.ControlPlaneOperators {
				references = append(references, identity)
			}
			for _, identity := range profile.DataPlaneOperators {
				references = append(references, identity)
			}
			checked, err := checkConsumerIdentities(*cluster.ID, cluster.Identity, references, leased, collectReference)
			stats.identityReferencesChecked += checked
			if err != nil {
				return stats, err
			}

			// All provisioning states count, including Failed and Deleting.
			var clusterNodePools int
			nodePools := factory.NewNodePoolsClient().NewListByParentPager(id.ResourceGroupName, id.Name, nil)
			for nodePools.More() {
				page, err := nodePools.NextPage(ctx)
				if err != nil {
					var responseErr *azcore.ResponseError
					if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
						_, parentErr := factory.NewHcpOpenShiftClustersClient().Get(ctx, id.ResourceGroupName, id.Name, nil)
						if parentErr != nil {
							if errors.As(parentErr, &responseErr) && responseErr.StatusCode == http.StatusNotFound &&
								(responseErr.ErrorCode == "ResourceNotFound" || responseErr.ErrorCode == "ResourceGroupNotFound") {
								continue clusterLoop
							}
							return stats, fmt.Errorf("failed verifying HCP %q after node pool list failure: %w", *cluster.ID, parentErr)
						}
					}
					return stats, fmt.Errorf("failed listing node pool consumers for HCP %q: %w", *cluster.ID, err)
				}
				if page.Value == nil {
					return stats, fmt.Errorf("node pool consumer list for HCP %q has no value array", *cluster.ID)
				}
				for _, nodePool := range page.Value {
					if nodePool == nil || nodePool.ID == nil {
						return stats, fmt.Errorf("node pool consumer list for HCP %q contains an entry without an ID", *cluster.ID)
					}
					nodeID, err := azcorearm.ParseResourceID(*nodePool.ID)
					if err != nil || nodeID.Parent == nil || !strings.EqualFold(nodeID.Parent.String(), id.String()) ||
						!strings.EqualFold(nodeID.ResourceType.String(), "Microsoft.RedHatOpenShift/hcpOpenShiftClusters/nodePools") {
						return stats, fmt.Errorf("invalid node pool consumer ID %q for HCP %q", *nodePool.ID, *cluster.ID)
					}
					checked, err := checkConsumerIdentities(*nodePool.ID, nodePool.Identity, nil, leased, collectReference)
					stats.identityReferencesChecked += checked
					if err != nil {
						return stats, err
					}
					clusterNodePools++
				}
			}
			stats.clustersScanned++
			stats.nodePoolsScanned += clusterNodePools
			for _, reference := range clusterReferences {
				onReference(reference)
			}
		}
	}
	return stats, ctx.Err()
}

// Validates explicit identity references and reports any consumer of the leased inventory.
func checkConsumerIdentities(consumer string, identity *hcpsdk.ManagedServiceIdentity, references []*string, leased map[string]string, onReference func(*identityConsumerReferenceError)) (int, error) {
	if identity != nil {
		if identity.Type == nil {
			return 0, fmt.Errorf("incomplete managed identity profile for consumer %q", consumer)
		}
		switch *identity.Type {
		case hcpsdk.ManagedServiceIdentityTypeNone, hcpsdk.ManagedServiceIdentityTypeSystemAssigned:
		case hcpsdk.ManagedServiceIdentityTypeUserAssigned, hcpsdk.ManagedServiceIdentityTypeSystemAssignedUserAssigned:
			if len(identity.UserAssignedIdentities) == 0 {
				return 0, fmt.Errorf("incomplete managed identity profile for consumer %q", consumer)
			}
		default:
			return 0, fmt.Errorf("unknown managed identity type %q for consumer %q", *identity.Type, consumer)
		}
		for reference := range identity.UserAssignedIdentities {
			references = append(references, &reference)
		}
	}
	checked := 0
	for _, reference := range references {
		if reference == nil || *reference == "" || strings.TrimSpace(*reference) != *reference {
			return checked, fmt.Errorf("consumer %q has an empty or malformed identity reference", consumer)
		}
		id, err := azcorearm.ParseResourceID(*reference)
		if err != nil || id.SubscriptionID == "" || id.ResourceGroupName == "" || !strings.EqualFold(id.ResourceType.String(), "Microsoft.ManagedIdentity/userAssignedIdentities") {
			return checked, fmt.Errorf("consumer %q has an invalid managed identity ID %q", consumer, *reference)
		}
		checked++
		if container, found := leased[strings.ToLower(id.String())]; found {
			onReference(&identityConsumerReferenceError{identity: *reference, consumer: consumer, container: container})
		}
	}
	return checked, nil
}
