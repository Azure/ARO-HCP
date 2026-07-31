// Copyright 2025 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
// Copyright 2025 Microsoft
// Licensed under the Apache License, Version 2.0.
package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

var _ = Describe("Customer", func() {
	BeforeEach(func() {
		// do nothing.  per test initialization usually ages better than shared.
	})

	It("should be able to create a cluster with an external auth config and get the external auth config",
		labels.RequireNothing,
		labels.Critical,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(50),
		func(ctx context.Context) {
			const (
				customerClusterName      = "ea-cluster"
				customerNodePoolName     = "ea-np-1"
				customerExternalAuthName = "external-auth"
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "external-auth-cluster", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for external auth cluster")

			// creating cluster parameters
			clusterParams := framework.NewDefaultClusterParams20260901()
			clusterParams.ClusterName = customerClusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources (infrastructure and managed identities) for cluster")
			clusterParams, err = tc.CreateClusterCustomerResources20260901(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for external auth cluster")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				nil,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for external auth test")

			By("getting credentials")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				customerClusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %s", customerClusterName)

			By("ensuring the cluster is viable")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster viability")

			By("creating the node pool")
			nodePoolParams := framework.NewDefaultNodePoolParams20260901()
			nodePoolParams.ClusterName = customerClusterName
			nodePoolParams.NodePoolName = customerNodePoolName

			err = tc.CreateNodePoolFromParam20260901(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				customerClusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %s", customerNodePoolName)

			By("creating an Entra external auth config with an explicit username prefix")
			authParams := framework.NewDefaultExternalAuthParams20260901()
			auth, err := tc.SetupEntraExternalAuth20260901(ctx, *resourceGroup.Name, customerClusterName, customerExternalAuthName, authParams)
			Expect(err).NotTo(HaveOccurred(), "failed to provision external auth %q", customerExternalAuthName)

			By("verifying ExternalAuth is in a Succeeded state")
			eaClient := tc.Get20260901ClientFactoryOrDie(ctx).NewExternalAuthsClient()
			eaResult, err := framework.GetExternalAuth20260901(ctx, eaClient, *resourceGroup.Name, customerClusterName, customerExternalAuthName)
			Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %s", customerExternalAuthName)
			Expect(eaResult.Properties).NotTo(BeNil(), "external auth properties were nil")
			Expect(eaResult.Properties.ProvisioningState).NotTo(BeNil(), "external auth provisioning state was nil")
			Expect(*eaResult.Properties.ProvisioningState).To(Equal(hcpsdk20260901preview.ExternalAuthProvisioningStateSucceeded), "external auth %s provisioning state should be Succeeded", customerExternalAuthName)

			By("creating a cluster role binding for the entra application")
			err = auth.GrantClusterAdmin(ctx, "entra-admins", adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create cluster role binding for entra application")

			By("creating a rest config using OIDC authentication")
			config, err := auth.GetRESTConfig(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to acquire OIDC credentials for the external subject")
			client, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client with OIDC token")

			// TODO (bvesel): ARO-21634
			// The kube-apiserver restarts on external auth config creation, so we need to wait
			// for it to completely restart. There doesn't appear to be a way to track this in the data plane
			By("confirming we can list namespaces using entra OIDC token")
			Eventually(func() error {
				_, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
				return err
			}, 5*time.Minute, 10*time.Second).Should(Succeed())

			By("creating the console OAuth client secret for external auth")
			adminClient, err := kubernetes.NewForConfig(adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create admin Kubernetes client")
			consoleOAuthSecretName := fmt.Sprintf("%s-console-openshift-console", customerExternalAuthName)
			consoleOAuthSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      consoleOAuthSecretName,
					Namespace: "openshift-config",
				},
				StringData: map[string]string{
					"clientSecret": auth.ClientSecret,
				},
			}
			_, err = adminClient.CoreV1().Secrets("openshift-config").Create(ctx, consoleOAuthSecret, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "failed to create console OAuth client secret %s", consoleOAuthSecretName)

			By("verifying cluster operators are available after external auth config creation")
			err = verifiers.VerifyAllClusterOperatorsAvailable().Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify cluster operators are available after external auth config creation")

			By("updating external auth to let the platform choose the username prefix")
			authParams.PrefixPolicy = hcpsdk20260901preview.UsernameClaimPrefixPolicyNone
			extAuth := framework.BuildEntraExternalAuth20260901(tc.TenantID(), auth.App.AppID, authParams)
			_, err = framework.CreateOrUpdateExternalAuthAndWait20260901(ctx,
				eaClient,
				*resourceGroup.Name, customerClusterName, customerExternalAuthName,
				extAuth, framework.ExternalAuthCreationTimeout)
			Expect(err).NotTo(HaveOccurred(), "failed to apply external auth config with prefix policy None")

			By("verifying the external auth config has no explicit username prefix")
			eaResult, err = framework.GetExternalAuth20260901(ctx,
				eaClient,
				*resourceGroup.Name, customerClusterName, customerExternalAuthName)
			Expect(err).NotTo(HaveOccurred(), "failed to get external auth config after changing the prefix policy")
			props := eaResult.Properties
			Expect(props).NotTo(BeNil(), "external auth properties were nil after changing the prefix policy")
			Expect(props.Claim).NotTo(BeNil(), "external auth claim was nil")
			Expect(props.Claim.Mappings).NotTo(BeNil(), "external auth claim mappings were nil")
			username := props.Claim.Mappings.Username
			Expect(username).NotTo(BeNil(), "external auth username mapping was nil")
			Expect(username.PrefixPolicy).NotTo(BeNil(), "external auth username prefix policy was nil")
			Expect(*username.PrefixPolicy).To(Equal(hcpsdk20260901preview.UsernameClaimPrefixPolicyNone),
				"external auth username prefix policy should be None")
			if username.Prefix != nil {
				Expect(*username.Prefix).To(BeEmpty(),
					"external auth username prefix should be empty with prefix policy None")
			}

			By("verifying the OIDC username changed from the explicit prefix")
			var platformUsername string
			Eventually(func() (string, error) {
				review, err := client.AuthenticationV1().SelfSubjectReviews().Create(ctx,
					&authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
				if err != nil {
					return "", err
				}
				platformUsername = review.Status.UserInfo.Username
				return platformUsername, nil
			}, 5*time.Minute, 10*time.Second).Should(And(Not(BeEmpty()), Not(Equal(auth.Subject))),
				"OIDC username should use the platform-selected prefix after the policy update")

			By("verifying the OIDC identity can still access the cluster")
			err = framework.CreateClusterRoleBindingForSubject(ctx, "entra-admins-platform-prefix", platformUsername, "cluster-admin", adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to bind the platform-prefixed OIDC username to cluster-admin")
			Eventually(func() error {
				_, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
				return err
			}, 5*time.Minute, 10*time.Second).Should(Succeed(),
				"OIDC identity should list namespaces after the prefix policy update")

			By("verifying Degraded condition via v20260901preview API")
			Eventually(func(g Gomega) {
				resp, err := eaClient.Get(ctx, *resourceGroup.Name, customerClusterName, customerExternalAuthName, nil)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get external auth via v20260901preview API")

				g.Expect(resp.Properties).NotTo(BeNil(), "external auth Properties was nil")

				g.Expect(resp.Properties.Status).NotTo(BeNil(), "external auth Properties.Status was nil")
				g.Expect(resp.Properties.Status.Conditions).NotTo(BeEmpty(), "external auth Properties.Status.Conditions was empty")

				condByType := make(map[string]*hcpsdk20260901preview.Condition)
				for _, c := range resp.Properties.Status.Conditions {
					if c != nil && c.Type != nil {
						condByType[string(*c.Type)] = c
					}
				}

				degraded := condByType["Degraded"]
				g.Expect(degraded).NotTo(BeNil(), "Degraded condition not found")

				g.Expect(degraded.Status).NotTo(BeNil(), "Degraded Status was nil")

				g.Expect(string(*degraded.Status)).To(Equal("False"),
					fmt.Sprintf("Degraded status should be False after secret creation, got %s (reason: %s, message: %s)",
						ptr.Deref((*string)(degraded.Status), "<nil>"),
						ptr.Deref(degraded.Reason, "<nil>"),
						ptr.Deref(degraded.Message, "<nil>")))
			}, 5*time.Minute, 15*time.Second).Should(Succeed(), "Degraded condition did not converge to False")
		})
})
