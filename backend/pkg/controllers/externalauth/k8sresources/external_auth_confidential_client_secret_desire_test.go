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
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

func TestClientSecret(t *testing.T) {
	consoleConfidential := coreapi.ExternalAuthClientProfile{
		Component: coreapi.ExternalAuthClientComponentProfile{
			Name:                coreapi.ExternalAuthConsoleClientComponentName,
			AuthClientNamespace: coreapi.ExternalAuthConsoleClientComponentNamespace,
		},
		Type: metadataapi.ExternalAuthClientTypeConfidential,
	}
	consolePublic := consoleConfidential
	consolePublic.Type = metadataapi.ExternalAuthClientTypePublic
	otherConfidential := coreapi.ExternalAuthClientProfile{
		Component: coreapi.ExternalAuthClientComponentProfile{Name: "other", AuthClientNamespace: "openshift-config"},
		Type:      metadataapi.ExternalAuthClientTypeConfidential,
	}

	t.Run("console confidential client", func(t *testing.T) {
		require.True(t, ClientSecretRequired(externalAuthWithClients(consoleConfidential)))
		secret, wanted, err := clientSecret(externalAuthWithClients(consoleConfidential), "abc123", "cluster", "hosted-cluster-namespace")
		require.NoError(t, err)
		require.True(t, wanted)
		require.Equal(t, "myauth-console-openshift-console", secret.Name)
		require.Equal(t, "hosted-cluster-namespace", secret.Namespace)
		require.Equal(t, corev1.SecretTypeOpaque, secret.Type)
		require.Empty(t, secret.Data)
		require.Equal(t, "true", secret.Annotations["hypershift.openshift.io/hosted-cluster-sourced"])
		require.Equal(t, "abc123", secret.Labels["api.openshift.com/id"])
		require.Equal(t, "cluster", secret.Labels["api.openshift.com/name"])
		require.Equal(t, "ext-auth", secret.Labels["api.openshift.com/type"])
	})

	t.Run("public client is skipped", func(t *testing.T) {
		require.False(t, ClientSecretRequired(externalAuthWithClients(consolePublic)))
		secret, wanted, err := clientSecret(externalAuthWithClients(consolePublic), "abc123", "cluster", "hosted-cluster-namespace")
		require.NoError(t, err)
		require.False(t, wanted)
		require.Nil(t, secret)
	})

	t.Run("no clients", func(t *testing.T) {
		require.False(t, ClientSecretRequired(externalAuthWithClients()))
		secret, wanted, err := clientSecret(externalAuthWithClients(), "abc123", "cluster", "hosted-cluster-namespace")
		require.NoError(t, err)
		require.False(t, wanted)
		require.Nil(t, secret)
	})

	t.Run("public client does not replace the confidential console secret", func(t *testing.T) {
		secret, wanted, err := clientSecret(externalAuthWithClients(consolePublic, consoleConfidential), "abc123", "cluster", "hosted-cluster-namespace")
		require.NoError(t, err)
		require.True(t, wanted)
		require.Equal(t, "myauth-console-openshift-console", secret.Name)
	})

	t.Run("repeated console clients share one secret name", func(t *testing.T) {
		secret, wanted, err := clientSecret(externalAuthWithClients(consoleConfidential, consoleConfidential), "abc123", "cluster", "hosted-cluster-namespace")
		require.NoError(t, err)
		require.True(t, wanted)
		require.Equal(t, "myauth-console-openshift-console", secret.Name)
	})

	t.Run("unsupported confidential client", func(t *testing.T) {
		require.True(t, ClientSecretRequired(externalAuthWithClients(otherConfidential)))
		secret, wanted, err := clientSecret(externalAuthWithClients(otherConfidential), "abc123", "cluster", "hosted-cluster-namespace")
		require.ErrorContains(t, err, "not supported")
		require.False(t, wanted)
		require.Nil(t, secret)
	})
}

func externalAuthWithClients(clients ...coreapi.ExternalAuthClientProfile) *coreapi.ExternalAuth {
	return &coreapi.ExternalAuth{
		ProxyResource: coreapi.ProxyResource{Resource: coreapi.Resource{Name: "MyAuth"}},
		Properties:    coreapi.ExternalAuthProperties{Clients: clients},
	}
}
