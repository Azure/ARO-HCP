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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

// This spec validates the custom-issuer ExternalAuth path end to end using the
// ephemeral Dex issuer fixture: a self-signed issuer CA delivered through
// issuer.ca, a confidential console client plus its openshift-config secret, and
// email/groups claim mappings. It asserts the ExternalAuth resource reaches
// Succeeded with a healthy (False) Degraded condition, that the cluster trusts the
// custom issuer CA (direct OIDC bearer-token authentication to the kube-apiserver),
// and that Console login succeeds through the configured external issuer. Every
// check uses the customer-facing admin REST config and the Console proxy; it never
// uses break-glass access or inspects internal management-cluster ConfigMaps.
var _ = Describe("Customer", func() {
	It("should configure ExternalAuth with a custom issuer CA and authenticate end to end",
		labels.RequireNothing,
		labels.High,
		labels.Positive,
		labels.AroRpApiCompatible,
		labels.MIContainers(1),
		labels.StartPriority(50),
		func(ctx context.Context) {
			const (
				clusterName  = "ea-ci-cluster"
				nodePoolName = "ea-ci-np-1"
			)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "external-auth-custom-issuer", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for custom-issuer external auth cluster")

			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = clusterName
			managedResourceGroupName := framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams.ManagedResourceGroupName = managedResourceGroupName

			By("creating customer resources (infrastructure and managed identities) for cluster")
			clusterParams, err = tc.CreateClusterCustomerResources20240610(ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for custom-issuer external auth cluster")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for custom-issuer external auth test")

			By("getting admin credentials")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				clusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get admin REST config for cluster %s", clusterName)

			By("ensuring the cluster is viable")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster viability")

			By("creating the node pool")
			nodePoolParams := framework.NewDefaultNodePoolParams20240610()
			nodePoolParams.ClusterName = clusterName
			nodePoolParams.NodePoolName = nodePoolName
			err = tc.CreateNodePoolFromParam20240610(ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				managedResourceGroupName,
				clusterName,
				nodePoolParams,
				framework.NodePoolCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create node pool %s", nodePoolName)

			By("verifying worker nodes are Ready so the Dex issuer and Console can schedule")
			err = verifiers.VerifyNodesReady().Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "all nodes should be Ready in cluster %s", clusterName)

			// The fixture configures ExternalAuth with a self-signed issuer CA
			// (issuer.ca), a confidential console client plus its openshift-config
			// secret, and email/groups claim mappings, then waits for the RP to
			// finish provisioning. The ExternalAuth resource is named after the
			// fixture namespace.
			By("configuring custom-issuer ExternalAuth through the ephemeral Dex fixture")
			fixture, err := tc.SetupConsoleFixture20240610(ctx, *resourceGroup.Name, clusterName, adminRESTConfig, 15*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to set up the Dex custom-issuer ExternalAuth fixture for cluster %s", clusterName)
			externalAuthName := fixture.Namespace

			By("verifying the ExternalAuth resource is in a Succeeded state")
			eaResult, err := framework.GetExternalAuth20240610(ctx,
				tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient(),
				*resourceGroup.Name, clusterName, externalAuthName)
			Expect(err).NotTo(HaveOccurred(), "failed to get external auth config %s", externalAuthName)
			Expect(eaResult.Properties).NotTo(BeNil(), "external auth %s Properties was nil", externalAuthName)
			Expect(ptr.Deref(eaResult.Properties.ProvisioningState, "")).To(
				Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded),
				"external auth %s provisioning state should be Succeeded", externalAuthName)

			By("verifying the ExternalAuth Degraded condition is healthy (False) via v20260901preview API")
			eaClient20260901 := tc.Get20260901ClientFactoryOrDie(ctx).NewExternalAuthsClient()
			Eventually(func(g Gomega) {
				resp, err := eaClient20260901.Get(ctx, *resourceGroup.Name, clusterName, externalAuthName, nil)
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
					fmt.Sprintf("Degraded status should be False, got %s (reason: %s, message: %s)",
						ptr.Deref((*string)(degraded.Status), "<nil>"),
						ptr.Deref(degraded.Reason, "<nil>"),
						ptr.Deref(degraded.Message, "<nil>")))
			}, 5*time.Minute, 15*time.Second).Should(Succeed(), "Degraded condition did not converge to False")

			By("acquiring an OIDC token from the custom issuer")
			idToken, err := fixture.AcquireOIDCIDToken(ctx, 2*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to acquire an OIDC token from the custom Dex issuer")

			// A bearer-token request the kube-apiserver accepts proves the cluster
			// trusts the custom issuer CA and validates the issuer's tokens. The
			// kube-apiserver restarts when ExternalAuth is configured, so poll.
			oidcConfig := &rest.Config{
				Host:        adminRESTConfig.Host,
				BearerToken: idToken,
				TLSClientConfig: rest.TLSClientConfig{
					Insecure: adminRESTConfig.Insecure,
					CAData:   adminRESTConfig.CAData,
					CAFile:   adminRESTConfig.CAFile,
				},
			}
			oidcClient, err := kubernetes.NewForConfig(oidcConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client with the OIDC bearer token")

			By("verifying the cluster trusts the custom issuer CA via direct OIDC authentication")
			expectedUsername := fixture.Namespace + ":" + fixture.Username
			Eventually(func() (string, error) {
				review, err := oidcClient.AuthenticationV1().SelfSubjectReviews().Create(ctx,
					&authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
				if err != nil {
					return "", err
				}
				return review.Status.UserInfo.Username, nil
			}, 5*time.Minute, 10*time.Second).Should(Equal(expectedUsername),
				"the OIDC identity should authenticate with the email claim mapped through the configured prefix")

			By("verifying the authenticated OIDC identity is authorized against the data-plane kube-apiserver")
			// The fixture bound <namespace>:<username> to a Role granting get on the
			// marker ConfigMap. Reading it with the bearer token confirms authorization.
			Eventually(func(g Gomega) {
				cm, err := oidcClient.CoreV1().ConfigMaps(fixture.Namespace).Get(ctx, fixture.ConfigMapName, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred(), "OIDC identity should read the marker ConfigMap")
				g.Expect(cm.Data["marker"]).To(Equal(fixture.Marker), "marker ConfigMap content should match the fixture marker")
			}, 5*time.Minute, 10*time.Second).Should(Succeed(),
				"the OIDC identity should read the marker ConfigMap through the data-plane kube-apiserver")

			By("verifying Console login succeeds through the configured external issuer")
			err = verifiers.VerifyConsoleLogin(fixture, 15*time.Minute).Verify(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify Console login through the custom issuer for cluster %s", clusterName)
		})
})
