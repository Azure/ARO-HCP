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

package verifiers

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1 "github.com/openshift/api/config/v1"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// VerifyExternalAuthResources checks the CA ConfigMap copied to the hosted cluster.
// With management credentials it also checks the source ConfigMap and the
// customer-sourced Secret placeholder referenced by the HostedCluster.
func VerifyExternalAuthResources(clusterID, providerName, caBundle, secretName string, managementConfig *rest.Config, timeout time.Duration) HostedClusterVerifier {
	return externalAuthResourcesVerifier{
		clusterID: clusterID, providerName: providerName, caBundle: caBundle, secretName: secretName,
		managementConfig: managementConfig, timeout: timeout,
	}
}

type externalAuthResourcesVerifier struct {
	clusterID        string
	providerName     string
	caBundle         string
	secretName       string
	managementConfig *rest.Config
	timeout          time.Duration
}

func (v externalAuthResourcesVerifier) Name() string {
	return "VerifyExternalAuthResources"
}

func (v externalAuthResourcesVerifier) Verify(ctx context.Context, guestConfig *rest.Config) error {
	guest, err := kubernetes.NewForConfig(guestConfig)
	if err != nil {
		return fmt.Errorf("create hosted cluster Kubernetes client: %w", err)
	}
	guestAuth, err := configclient.NewForConfig(guestConfig)
	if err != nil {
		return fmt.Errorf("create hosted cluster OpenShift config client: %w", err)
	}
	var management client.Client
	if v.managementConfig != nil {
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			return err
		}
		if err := hypershiftv1beta1.AddToScheme(scheme); err != nil {
			return err
		}
		management, err = client.New(v.managementConfig, client.Options{Scheme: scheme})
		if err != nil {
			return fmt.Errorf("create management cluster client: %w", err)
		}
	}

	return pollUntilReady(ctx, v.Name(), v.timeout, DefaultPollInterval, guestConfig, 0, nil, func(ctx context.Context) error {
		auth, err := guestAuth.ConfigV1().Authentications().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get hosted cluster Authentication config: %w", err)
		}
		// HyperShift copies this bundle from the management cluster to openshift-config.
		caName, err := v.caConfigMapName(auth.Spec.OIDCProviders)
		if err != nil {
			return fmt.Errorf("hosted cluster Authentication config: %w", err)
		}
		ca, err := guest.CoreV1().ConfigMaps("openshift-config").Get(ctx, caName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get issuer CA ConfigMap openshift-config/%s copied to the hosted cluster: %w", caName, err)
		}
		if err := v.checkCABundle(ca); err != nil {
			return fmt.Errorf("hosted cluster: %w", err)
		}
		if management != nil {
			return v.checkManagementResources(ctx, management)
		}
		return nil
	})
}

func (v externalAuthResourcesVerifier) checkManagementResources(ctx context.Context, management client.Client) error {
	var clusters hypershiftv1beta1.HostedClusterList
	if err := management.List(ctx, &clusters); err != nil {
		return fmt.Errorf("list HostedClusters on the management cluster: %w", err)
	}
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		if !strings.EqualFold(cluster.Annotations[hypershiftv1beta1.ManagedAzureResourceIDAnnotation], v.clusterID) {
			continue
		}
		if cluster.Spec.Configuration == nil || cluster.Spec.Configuration.Authentication == nil {
			return fmt.Errorf("HostedCluster %s/%s has no Authentication configuration", cluster.Namespace, cluster.Name)
		}
		caName, err := v.caConfigMapName(cluster.Spec.Configuration.Authentication.OIDCProviders)
		if err != nil {
			return fmt.Errorf("HostedCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
		}
		var ca corev1.ConfigMap
		if err := management.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: caName}, &ca); err != nil {
			return fmt.Errorf("get management cluster issuer CA ConfigMap %s/%s: %w", cluster.Namespace, caName, err)
		}
		if err := v.checkCABundle(&ca); err != nil {
			return fmt.Errorf("management cluster: %w", err)
		}
		var secret corev1.Secret
		if err := management.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: v.secretName}, &secret); err != nil {
			return fmt.Errorf("get management cluster OIDC Secret %s/%s: %w", cluster.Namespace, v.secretName, err)
		}
		if secret.Annotations[hypershiftv1beta1.HostedClusterSourcedAnnotation] != "true" || len(secret.Data) != 0 {
			return fmt.Errorf("management cluster OIDC Secret %s/%s must be an empty hosted-cluster-sourced placeholder", secret.Namespace, secret.Name)
		}
		return nil
	}
	return fmt.Errorf("no HostedCluster on the management cluster has ARM resource ID %q", v.clusterID)
}

func (v externalAuthResourcesVerifier) caConfigMapName(providers []configv1.OIDCProvider) (string, error) {
	for _, provider := range providers {
		if provider.Name == v.providerName && provider.Issuer.CertificateAuthority.Name != "" {
			return provider.Issuer.CertificateAuthority.Name, nil
		}
	}
	return "", fmt.Errorf("OIDC provider %q has no issuer CA ConfigMap reference", v.providerName)
}

func (v externalAuthResourcesVerifier) checkCABundle(ca *corev1.ConfigMap) error {
	if strings.TrimSpace(ca.Data["ca-bundle.crt"]) != strings.TrimSpace(v.caBundle) {
		return fmt.Errorf("issuer CA ConfigMap %s/%s does not contain the submitted CA bundle at ca-bundle.crt", ca.Namespace, ca.Name)
	}
	return nil
}
