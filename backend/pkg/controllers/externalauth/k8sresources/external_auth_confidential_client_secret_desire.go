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
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// clientSecret is the empty Secret for the console confidential client
// (console/openshift-console). The customer creates the credential on the hosted cluster.
// ConfidentialClientSecretObjectName is the Secret name referenced by a confidential client.
// wanted is false for a public client. An unsupported confidential client returns an error.
func ConfidentialClientSecretObjectName(externalAuthName string, client coreapi.ExternalAuthClientProfile) (string, bool, error) {
	if client.Type != metadataapi.ExternalAuthClientTypeConfidential {
		return "", false, nil
	}
	suffix, ok := confidentialClientSecretSuffix(client.Component)
	if !ok {
		return "", false, utils.TrackError(fmt.Errorf("confidential external auth client %s/%s is not supported", client.Component.Name, client.Component.AuthClientNamespace))
	}
	return strings.ToLower(externalAuthName) + "-" + suffix, true, nil
}

// ClientSecretRequired reports whether the external auth has a confidential client.
func ClientSecretRequired(externalAuth *coreapi.ExternalAuth) bool {
	return slices.ContainsFunc(externalAuth.Properties.Clients, func(client coreapi.ExternalAuthClientProfile) bool {
		return client.Type == metadataapi.ExternalAuthClientTypeConfidential
	})
}

func clientSecret(externalAuth *coreapi.ExternalAuth, clusterServiceClusterID, clusterName, namespace string) (*corev1.Secret, bool, error) {
	id := strings.ToLower(externalAuth.Name)
	var secretName string
	for _, client := range externalAuth.Properties.Clients {
		name, wanted, err := ConfidentialClientSecretObjectName(externalAuth.Name, client)
		if err != nil {
			return nil, false, utils.TrackError(err)
		}
		if !wanted {
			continue
		}
		if len(secretName) != 0 && secretName != name {
			return nil, false, utils.TrackError(fmt.Errorf("external auth %q has more than one confidential client secret", id))
		}
		secretName = name
	}
	if len(secretName) == 0 {
		return nil, false, nil
	}
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
			Labels:    externalAuthLabels(clusterServiceClusterID, clusterName),
			// Marker for a Secret the customer creates on the created hosted control plane cluster.
			// HyperShift uses the annotation only to skip copying the Secret down.
			Annotations: map[string]string{"hypershift.openshift.io/hosted-cluster-sourced": "true"},
		},
		Type: corev1.SecretTypeOpaque,
	}, true, nil
}

// confidentialClientSecretSuffix maps console/openshift-console to its secret-name suffix.
// Any other confidential component is not allowed.
func confidentialClientSecretSuffix(component coreapi.ExternalAuthClientComponentProfile) (string, bool) {
	if component.Name == coreapi.ExternalAuthConsoleClientComponentName &&
		component.AuthClientNamespace == coreapi.ExternalAuthConsoleClientComponentNamespace {
		return "console-openshift-console", true
	}
	return "", false
}
