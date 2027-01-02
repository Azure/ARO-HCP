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

package k8sresources

import (
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const ExternalAuthConfidentialClientSecretControllerName = "ExternalAuthConfidentialClientSecretApplyDesire"

func NewExternalAuthConfidentialClientSecretController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	return newExternalAuthApplyController(
		ExternalAuthConfidentialClientSecretControllerName,
		kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName,
		"secrets",
		resourcesDBClient,
		kubeApplierDBClients,
		informers,
		kubeApplierInformers,
		buildClientSecret,
	)
}

func buildClientSecret(externalAuth *coreapi.ExternalAuth, clusterServiceClusterID, clusterName, namespace string) (runtime.Object, string, error) {
	secret, _, err := clientSecret(externalAuth, clusterServiceClusterID, clusterName, namespace)
	if secret == nil {
		return nil, "", utils.TrackError(err)
	}
	return secret, secret.Name, nil
}
