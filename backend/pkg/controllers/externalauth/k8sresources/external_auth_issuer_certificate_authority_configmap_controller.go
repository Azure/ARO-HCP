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
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const ExternalAuthIssuerCertificateAuthorityConfigMapControllerName = "ExternalAuthIssuerCertificateAuthorityConfigMapApplyDesire"

func NewExternalAuthIssuerCertificateAuthorityConfigMapController(
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	informers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
) controllerutils.Controller {
	return newExternalAuthApplyController(
		ExternalAuthIssuerCertificateAuthorityConfigMapControllerName,
		kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName,
		"configmaps",
		resourcesDBClient,
		kubeApplierDBClients,
		informers,
		kubeApplierInformers,
		buildIssuerCAConfigMap,
	)
}

// IssuerCAConfigMapObjectName is the ConfigMap name referenced by the issuer CA.
func IssuerCAConfigMapObjectName(externalAuthName string) string {
	return strings.ToLower(externalAuthName) + "-ca"
}

// IssuerCAConfigMapRequired reports whether the external auth needs an issuer CA ConfigMap.
func IssuerCAConfigMapRequired(externalAuth *coreapi.ExternalAuth) bool {
	return len(externalAuth.Properties.Issuer.CA) != 0
}

// buildIssuerCAConfigMap builds the issuer CA ConfigMap. It exists only when the issuer CA is set.
// Its name is the lower-cased external auth name plus "-ca".
func buildIssuerCAConfigMap(externalAuth *coreapi.ExternalAuth, clusterServiceClusterID, clusterName, namespace string) (runtime.Object, string, error) {
	issuerCA := externalAuth.Properties.Issuer.CA
	if !IssuerCAConfigMapRequired(externalAuth) {
		return nil, "", nil
	}
	name := IssuerCAConfigMapObjectName(externalAuth.Name)
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    externalAuthLabels(clusterServiceClusterID, clusterName),
		},
		Data: map[string]string{"ca-bundle.crt": issuerCA},
	}, name, nil
}

// IssuerCAConfigMapMatches reports whether desire carries the issuer certificate authority currently set on externalAuth.
// A desire with no manifest does not match.
func IssuerCAConfigMapMatches(externalAuth *coreapi.ExternalAuth, desire *kubeapplierapi.ApplyDesire) (bool, error) {
	if desire == nil || desire.Spec.ServerSideApply == nil || desire.Spec.ServerSideApply.KubeContent == nil || len(desire.Spec.ServerSideApply.KubeContent.Raw) == 0 {
		return false, nil
	}
	var configMap corev1.ConfigMap
	if err := json.Unmarshal(desire.Spec.ServerSideApply.KubeContent.Raw, &configMap); err != nil {
		return false, utils.TrackError(fmt.Errorf("unmarshal issuer certificate authority ConfigMap: %w", err))
	}
	return configMap.Name == IssuerCAConfigMapObjectName(externalAuth.Name) &&
		configMap.Data["ca-bundle.crt"] == externalAuth.Properties.Issuer.CA, nil
}
