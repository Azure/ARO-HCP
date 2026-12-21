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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Customer", func() {
	It("should verify Insights Operator becomes enabled after token injection (conformance)", labels.StartPriority(40),
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.RolloutGatingOnly,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const (
				customerClusterName  = "insights-hcp-cluster"
				customerNodePoolName = "insights-np"
				pullSecretName       = "additional-pull-secret"
				pullSecretNamespace  = "kube-system"
				cloudOpenShiftHost   = "cloud.openshift.com"

				pullSecretMergeTimeout = 10 * time.Minute
				insightsHealthTimeout  = 5 * time.Minute
				insightsEnabledTimeout = 10 * time.Minute
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "insights-test", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for Insights Operator test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20260901()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20260901(ctx,
				resourceGroup,
				clusterParams,
				map[string]any{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for Insights Operator cluster")

			By("creating the cluster")
			err = tc.CreateHCPClusterFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for Insights Operator test")

			By("creating the node pool (insights-operator runs on the hosted cluster and needs worker nodes)")
			nodePoolParams := framework.NewDefaultNodePoolParams20260901()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName
			nodePoolParams.Replicas = int32(2)

			err = tc.CreateNodePoolFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q for Insights Operator cluster %q",
				customerNodePoolName, customerClusterName)

			By("getting credentials")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for Insights Operator cluster")

			By("ensuring the cluster is viable")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster viability")

			By("waiting for the Insights Operator to start reporting conditions")
			err = verifiers.VerifyInsightsOperatorHealthy(insightsHealthTimeout).
				Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "Insights Operator did not become healthy")

			By("checking for cloud.openshift.com token")
			cloudTokenPath := filepath.Join(tc.PullSecretPath(), "cloud-openshift-token")
			cloudTokenData, cloudTokenErr := os.ReadFile(cloudTokenPath)

			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes client")

			By("inspecting openshift-config/pull-secret for existing cloud.openshift.com token")
			pullSecret, err := kubeClient.CoreV1().Secrets("openshift-config").Get(ctx, "pull-secret", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to read openshift-config/pull-secret")

			var existingConfig framework.DockerConfigJSON
			err = json.Unmarshal(pullSecret.Data[corev1.DockerConfigJsonKey], &existingConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to unmarshal openshift-config/pull-secret")

			for host := range existingConfig.Auths {
				fmt.Fprintf(GinkgoWriter, "openshift-config/pull-secret: has auth for %s\n", host)
			}

			// The insights operator reads its cloud.openshift.com token from
			// two places: first from openshift-config/pull-secret (primary),
			// and if absent there, from kube-system/global-pull-secret (fallback).
			// When the token is not in the primary, we exercise the fallback by
			// writing kube-system/additional-pull-secret and waiting for HCCO to
			// merge it into global-pull-secret. If token present through the
			// primary path, we cannot verify it used the fallback, so we just
			// verify the final state.
			_, tokenAlreadyPresent := existingConfig.Auths[cloudOpenShiftHost]
			if tokenAlreadyPresent {
				fmt.Fprintf(GinkgoWriter, "cloud.openshift.com token already present in openshift-config/pull-secret, skipping injection\n")
			} else {
				Expect(cloudTokenErr).NotTo(HaveOccurred(), "cloud.openshift.com token not in pull-secret and cloud-openshift-token file not available at %s", cloudTokenPath)

				var cloudOpenShiftAuth framework.RegistryAuth
				err = json.Unmarshal(cloudTokenData, &cloudOpenShiftAuth)
				Expect(err).NotTo(HaveOccurred(), "failed to parse cloud-openshift-token file")

				By("creating additional-pull-secret with cloud.openshift.com token")
				dockerConfigBytes, err := json.Marshal(framework.DockerConfigJSON{
					Auths: map[string]framework.RegistryAuth{
						cloudOpenShiftHost: cloudOpenShiftAuth,
					},
				})
				Expect(err).NotTo(HaveOccurred(), "failed to marshal docker config for cloud.openshift.com")

				cloudPullSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pullSecretName,
						Namespace: pullSecretNamespace,
					},
					Type: corev1.SecretTypeDockerConfigJson,
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: dockerConfigBytes,
					},
				}

				_, err = kubeClient.CoreV1().Secrets(pullSecretNamespace).Create(ctx, cloudPullSecret, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "failed to create additional-pull-secret with cloud.openshift.com token")

				By("waiting for HCCO to merge cloud.openshift.com token into global-pull-secret")
				err = verifiers.VerifyPullSecretMergedIntoGlobal(cloudOpenShiftHost, pullSecretMergeTimeout).
					Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "failed to wait for cloud.openshift.com token to be merged into global-pull-secret by HCCO")
			}

			By("verifying the Insights Operator is no longer Disabled after token injection")
			err = verifiers.VerifyInsightsOperatorEnabled(insightsEnabledTimeout).
				Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "Insights Operator did not become enabled after token injection")
		})

	It("should be able to see an HCP cluster registered with console.redhat.com via the Insights Operator", labels.StartPriority(40),
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.RolloutExcluded,
		labels.MIContainers(1),
		func(ctx context.Context) {
			const (
				customerClusterName  = "insights-hcp-cluster"
				customerNodePoolName = "insights-np"
				pullSecretName       = "additional-pull-secret"
				pullSecretNamespace  = "kube-system"
				cloudOpenShiftHost   = "cloud.openshift.com"

				pullSecretMergeTimeout   = 10 * time.Minute
				insightsHealthTimeout    = 5 * time.Minute
				insightsEnabledTimeout   = 10 * time.Minute
				consoleVisibilityTimeout = 10 * time.Minute
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "insights-test", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for Insights Operator test")

			By("creating cluster parameters")
			clusterParams := framework.NewDefaultClusterParams20260901()
			clusterParams.ClusterName = customerClusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)

			By("creating customer resources")
			clusterParams, err = tc.CreateClusterCustomerResources20260901(ctx,
				resourceGroup,
				clusterParams,
				map[string]any{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for Insights Operator cluster")

			By("creating the cluster")
			err = tc.CreateHCPClusterFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for Insights Operator test")

			By("creating the node pool (insights-operator runs on the hosted cluster and needs worker nodes)")
			nodePoolParams := framework.NewDefaultNodePoolParams20260901()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName
			nodePoolParams.Replicas = int32(2)

			err = tc.CreateNodePoolFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams.ManagedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %q for Insights Operator cluster %q",
				customerNodePoolName, customerClusterName)

			By("getting credentials")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for Insights Operator cluster")

			By("ensuring the cluster is viable")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster viability")

			By("waiting for the Insights Operator to start reporting conditions")
			err = verifiers.VerifyInsightsOperatorHealthy(insightsHealthTimeout).
				Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "Insights Operator did not become healthy")

			By("checking for cloud.openshift.com token")
			cloudTokenPath := filepath.Join(tc.PullSecretPath(), "cloud-openshift-token")
			cloudTokenData, cloudTokenErr := os.ReadFile(cloudTokenPath)

			kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes client")

			By("inspecting openshift-config/pull-secret for existing cloud.openshift.com token")
			pullSecret, err := kubeClient.CoreV1().Secrets("openshift-config").Get(ctx, "pull-secret", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to read openshift-config/pull-secret")

			var existingConfig framework.DockerConfigJSON
			err = json.Unmarshal(pullSecret.Data[corev1.DockerConfigJsonKey], &existingConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to unmarshal openshift-config/pull-secret")

			for host := range existingConfig.Auths {
				fmt.Fprintf(GinkgoWriter, "openshift-config/pull-secret: has auth for %s\n", host)
			}

			// The insights operator reads its cloud.openshift.com token from
			// two places: first from openshift-config/pull-secret (primary),
			// and if absent there, from kube-system/global-pull-secret (fallback).
			// When the token is not in the primary, we exercise the fallback by
			// writing kube-system/additional-pull-secret and waiting for HCCO to
			// merge it into global-pull-secret. If token present through the
			// primary path, we cannot verify it used the fallback, so we just
			// verify the final state.
			_, tokenAlreadyPresent := existingConfig.Auths[cloudOpenShiftHost]
			if tokenAlreadyPresent {
				fmt.Fprintf(GinkgoWriter, "cloud.openshift.com token already present in openshift-config/pull-secret, skipping injection\n")
			} else {
				Expect(cloudTokenErr).NotTo(HaveOccurred(), "cloud.openshift.com token not in pull-secret and cloud-openshift-token file not available at %s", cloudTokenPath)

				var cloudOpenShiftAuth framework.RegistryAuth
				err = json.Unmarshal(cloudTokenData, &cloudOpenShiftAuth)
				Expect(err).NotTo(HaveOccurred(), "failed to parse cloud-openshift-token file")

				By("creating additional-pull-secret with cloud.openshift.com token")
				dockerConfigBytes, err := json.Marshal(framework.DockerConfigJSON{
					Auths: map[string]framework.RegistryAuth{
						cloudOpenShiftHost: cloudOpenShiftAuth,
					},
				})
				Expect(err).NotTo(HaveOccurred(), "failed to marshal docker config for cloud.openshift.com")

				cloudPullSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pullSecretName,
						Namespace: pullSecretNamespace,
					},
					Type: corev1.SecretTypeDockerConfigJson,
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: dockerConfigBytes,
					},
				}

				_, err = kubeClient.CoreV1().Secrets(pullSecretNamespace).Create(ctx, cloudPullSecret, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "failed to create additional-pull-secret with cloud.openshift.com token")

				By("waiting for HCCO to merge cloud.openshift.com token into global-pull-secret")
				err = verifiers.VerifyPullSecretMergedIntoGlobal(cloudOpenShiftHost, pullSecretMergeTimeout).
					Verify(ctx, adminRESTConfig)
				Expect(err).NotTo(HaveOccurred(), "failed to wait for cloud.openshift.com token to be merged into global-pull-secret by HCCO")
			}

			By("verifying the Insights Operator is no longer Disabled after token injection")
			err = verifiers.VerifyInsightsOperatorEnabled(insightsEnabledTimeout).
				Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "Insights Operator did not become enabled after token injection")

			By("reading OCM credentials")
			ocmCredentialsPath := filepath.Join(tc.PullSecretPath(), "ocm-credentials")
			ocmCredentialsData, err := os.ReadFile(ocmCredentialsPath)
			Expect(err).NotTo(HaveOccurred(), "failed to read OCM credentials file from %s", ocmCredentialsPath)

			var ocmCredentials struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
			}
			err = json.Unmarshal(ocmCredentialsData, &ocmCredentials)
			Expect(err).NotTo(HaveOccurred(), "failed to parse OCM credentials file")

			By("verifying the cluster is visible in console.redhat.com")
			err = verifiers.VerifyClusterVisibleInConsole(ocmCredentials.ClientID, ocmCredentials.ClientSecret, consoleVisibilityTimeout).
				Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "cluster did not become visible in console.redhat.com")
		})
})
