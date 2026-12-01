// Copyright 2026 Microsoft Corporation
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

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
	"github.com/Azure/ARO-HCP/test/util/verifiers"
)

type initialExternalAuthPrefixCase struct {
	policy           hcpsdk20240610preview.UsernameClaimPrefixPolicy
	prefix           string
	expectedUsername func(issuerURL, servicePrincipalID string) string
}

var _ = Describe("Customer", func() {
	// Test every username prefix policy when creating an ExternalAuth resource for
	// the first time. In particular, NoPrefix must not rely on a policy transition,
	// because that would miss initial-create API serialization regressions.
	DescribeTable("should apply the requested username prefix policy when creating an external auth resource for the first time",
		labels.MIContainers(1),
		func(ctx context.Context, testCase initialExternalAuthPrefixCase) {
			const externalAuthName = "external-auth"
			clusterName := "ea-initial-" + rand.String(6)
			tc := framework.NewTestContext()

			if tc.UsePooledIdentities() {
				err := tc.AssignIdentityContainers(ctx, 1, framework.IdentityContainerAssignmentRetryInterval)
				Expect(err).NotTo(HaveOccurred(), "failed to assign pooled identity containers")
			}

			By("creating a resource group")
			resourceGroup, err := tc.NewResourceGroup(ctx, "external-auth-initial", tc.Location())
			Expect(err).NotTo(HaveOccurred(), "failed to create resource group for initial external auth creation")

			By("creating cluster customer resources")
			clusterParams := framework.NewDefaultClusterParams20240610()
			clusterParams.ClusterName = clusterName
			clusterParams.ManagedResourceGroupName = framework.SuffixName(*resourceGroup.Name, "-managed", 64)
			clusterParams, err = tc.CreateClusterCustomerResources20240610(
				ctx,
				resourceGroup,
				clusterParams,
				map[string]interface{}{},
				TestArtifactsFS,
				framework.RBACScopeResourceGroup,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create customer resources for initial external auth creation")

			By("creating the HCP cluster")
			err = tc.CreateHCPClusterFromParam20240610(
				ctx,
				GinkgoLogr,
				*resourceGroup.Name,
				clusterParams,
				framework.ClusterCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create HCP cluster for initial external auth creation")

			By("getting administrator credentials and verifying the cluster")
			adminRESTConfig, err := tc.GetAdminRESTConfigForHCPCluster20260901(
				ctx,
				tc.Get20260901ClientFactoryOrDie(ctx).NewHcpOpenShiftClustersClient(),
				*resourceGroup.Name,
				clusterName,
				framework.GetAdminRESTConfigTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to get administrator REST config for initial external auth cluster")
			err = verifiers.VerifyHCPCluster(ctx, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to verify HCP cluster before creating external auth")

			By("creating an Entra application registration and client secret")
			app, servicePrincipal, err := tc.NewAppRegistrationWithServicePrincipal(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to create Entra application registration with service principal")
			graphClient, err := tc.GetGraphClient(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to get Microsoft Graph client")
			baseTime := time.Now()
			password, err := graphClient.AddPassword(ctx, app.ID, "external-auth-pass", baseTime.Add(-5*time.Minute), baseTime.Add(24*time.Hour))
			Expect(err).NotTo(HaveOccurred(), "failed to add client secret to Entra application registration")

			issuerURL := fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", tc.TenantID())
			usernameMapping := &hcpsdk20240610preview.UsernameClaimProfile{
				Claim:        to.Ptr("sub"),
				PrefixPolicy: to.Ptr(testCase.policy),
			}
			if testCase.prefix != "" {
				usernameMapping.Prefix = to.Ptr(testCase.prefix)
			}
			externalAuth := hcpsdk20240610preview.ExternalAuth{
				Properties: &hcpsdk20240610preview.ExternalAuthProperties{
					Issuer: &hcpsdk20240610preview.TokenIssuerProfile{
						URL:       to.Ptr(issuerURL),
						Audiences: []*string{to.Ptr(app.AppID)},
					},
					Claim: &hcpsdk20240610preview.ExternalAuthClaimProfile{
						Mappings: &hcpsdk20240610preview.TokenClaimMappingsProfile{
							Username: usernameMapping,
							Groups:   &hcpsdk20240610preview.GroupClaimProfile{Claim: to.Ptr("groups")},
						},
					},
					Clients: []*hcpsdk20240610preview.ExternalAuthClientProfile{
						{
							ClientID: to.Ptr(app.AppID),
							Component: &hcpsdk20240610preview.ExternalAuthClientComponentProfile{
								Name:                to.Ptr("console"),
								AuthClientNamespace: to.Ptr("openshift-console"),
							},
							Type: to.Ptr(hcpsdk20240610preview.ExternalAuthClientTypeConfidential),
						},
						{
							ClientID: to.Ptr(app.AppID),
							Component: &hcpsdk20240610preview.ExternalAuthClientComponentProfile{
								Name:                to.Ptr("cli"),
								AuthClientNamespace: to.Ptr("openshift-console"),
							},
							Type: to.Ptr(hcpsdk20240610preview.ExternalAuthClientTypePublic),
						},
					},
				},
			}

			By(fmt.Sprintf("creating external auth with username prefix policy %s", testCase.policy))
			externalAuthClient := tc.Get20240610ClientFactoryOrDie(ctx).NewExternalAuthsClient()
			createdExternalAuth, err := framework.CreateOrUpdateExternalAuthAndWait20240610(
				ctx,
				externalAuthClient,
				*resourceGroup.Name,
				clusterName,
				externalAuthName,
				externalAuth,
				framework.ExternalAuthCreationTimeout,
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create external auth with username prefix policy %s", testCase.policy)
			Expect(createdExternalAuth.Properties).NotTo(BeNil(), "created external auth properties were nil")
			Expect(createdExternalAuth.Properties.ProvisioningState).NotTo(BeNil(), "created external auth provisioning state was nil")
			Expect(*createdExternalAuth.Properties.ProvisioningState).To(Equal(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded),
				"initial external auth create operation should succeed")

			By("verifying GET preserves the requested username prefix policy")
			getResponse, err := framework.GetExternalAuth20240610(ctx, externalAuthClient, *resourceGroup.Name, clusterName, externalAuthName)
			Expect(err).NotTo(HaveOccurred(), "failed to get initially created external auth")
			Expect(getResponse.Properties).NotTo(BeNil(), "got external auth properties were nil")
			Expect(getResponse.Properties.Claim).NotTo(BeNil(), "got external auth claim profile was nil")
			Expect(getResponse.Properties.Claim.Mappings).NotTo(BeNil(), "got external auth claim mappings were nil")
			Expect(getResponse.Properties.Claim.Mappings.Username).NotTo(BeNil(), "got external auth username mapping was nil")
			gotUsernameMapping := getResponse.Properties.Claim.Mappings.Username
			Expect(gotUsernameMapping.PrefixPolicy).NotTo(BeNil(), "got external auth username prefix policy was nil")
			Expect(*gotUsernameMapping.PrefixPolicy).To(Equal(testCase.policy), "GET should preserve the requested username prefix policy")
			if testCase.prefix == "" {
				Expect(gotUsernameMapping.Prefix).To(BeNil(), "GET should not return an explicit username prefix for policy %s", testCase.policy)
			} else {
				Expect(gotUsernameMapping.Prefix).NotTo(BeNil(), "GET should return the explicit username prefix for policy %s", testCase.policy)
				Expect(*gotUsernameMapping.Prefix).To(Equal(testCase.prefix), "GET should preserve the explicit username prefix")
			}

			By("obtaining an Entra OIDC token")
			Expect(tc.TenantID()).NotTo(BeEmpty(), "tenant ID must not be empty for OIDC authentication")
			credential, err := azidentity.NewClientSecretCredential(tc.TenantID(), app.AppID, password.SecretText, nil)
			Expect(err).NotTo(HaveOccurred(), "failed to create client secret credential for OIDC authentication")
			var accessToken azcore.AccessToken
			var lastTokenErr string
			Eventually(func() error {
				var tokenErr error
				accessToken, tokenErr = credential.GetToken(ctx, policy.TokenRequestOptions{
					Scopes: []string{fmt.Sprintf("%s/.default", app.AppID)},
				})
				if tokenErr != nil && tokenErr.Error() != lastTokenErr {
					GinkgoWriter.Printf("GetToken failed: %v\n", tokenErr)
					lastTokenErr = tokenErr.Error()
				}
				return tokenErr
			}, 2*time.Minute, 10*time.Second).Should(Succeed(), "Entra application should obtain an OIDC token")

			oidcConfig := &rest.Config{
				Host:        adminRESTConfig.Host,
				BearerToken: accessToken.Token,
				TLSClientConfig: rest.TLSClientConfig{
					Insecure: adminRESTConfig.Insecure,
					CAData:   adminRESTConfig.CAData,
					CAFile:   adminRESTConfig.CAFile,
				},
			}
			oidcClient, err := kubernetes.NewForConfig(oidcConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create Kubernetes client with Entra OIDC token")

			By("verifying the username resolved from the OIDC token")
			expectedUsername := testCase.expectedUsername(issuerURL, servicePrincipal.ID)
			var resolvedUsername string
			Eventually(func() (string, error) {
				review, reviewErr := oidcClient.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
				if reviewErr != nil {
					return "", reviewErr
				}
				resolvedUsername = review.Status.UserInfo.Username
				return resolvedUsername, nil
			}, 5*time.Minute, 10*time.Second).Should(Equal(expectedUsername),
				"OIDC username should follow the requested %s prefix policy", testCase.policy)

			By("granting the resolved OIDC username cluster API access")
			err = framework.CreateClusterRoleBinding(ctx, resolvedUsername, adminRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to bind resolved OIDC username %q to cluster-admin", resolvedUsername)
			Eventually(func() error {
				_, listErr := oidcClient.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
				return listErr
			}, 5*time.Minute, 10*time.Second).Should(Succeed(),
				"resolved OIDC username should list namespaces after its ClusterRoleBinding is created")
		},
		Entry("with NoPrefix", labels.RequireNothing, labels.High, labels.Positive, labels.AroRpApiCompatible,
			initialExternalAuthPrefixCase{
				policy: hcpsdk20240610preview.UsernameClaimPrefixPolicyNoPrefix,
				expectedUsername: func(_ string, servicePrincipalID string) string {
					return servicePrincipalID
				},
			}),
		Entry("with an explicit Prefix", labels.RequireNothing, labels.High, labels.Positive, labels.AroRpApiCompatible,
			initialExternalAuthPrefixCase{
				policy: hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix,
				prefix: "initial-",
				expectedUsername: func(_ string, servicePrincipalID string) string {
					return "initial-" + servicePrincipalID
				},
			}),
		Entry("with None", labels.RequireNothing, labels.High, labels.Positive, labels.AroRpApiCompatible,
			initialExternalAuthPrefixCase{
				policy: hcpsdk20240610preview.UsernameClaimPrefixPolicyNone,
				expectedUsername: func(issuerURL, servicePrincipalID string) string {
					return issuerURL + "#" + servicePrincipalID
				},
			}),
	)
})
