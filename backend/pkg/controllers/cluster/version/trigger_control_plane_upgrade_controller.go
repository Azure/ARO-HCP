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

package version

import (
	"context"
	"time"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
)

const TriggerControlPlaneUpgradeControllerName = "TriggerControlPlaneUpgrade"

// NewTriggerControlPlaneUpgradeController keeps the legacy controller registered
// so successful reconciles clear any previously reported Degraded condition.
func NewTriggerControlPlaneUpgradeController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	controller := controllerutils.NewClusterWatchingController(
		TriggerControlPlaneUpgradeControllerName,
		resourcesDBClient,
		informers,
		kubeApplierInformers,
		time.Minute,
		triggerControlPlaneUpgradeSyncer{},
	)
	controller.AddInterestingResource(coreapi.ClusterResourceType, "*")
	return controller
}

type triggerControlPlaneUpgradeSyncer struct{}

func (triggerControlPlaneUpgradeSyncer) SyncOnce(context.Context, controllerutils.HCPClusterKey) error {
	return nil
}
