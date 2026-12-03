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

package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/test/util/config"
)

const cosmosReaderRole = "00000000-0000-0000-0000-000000000001"

type AdminCosmosQueryRequest struct {
	ContainerName string  `json:"containerName"`
	Query         string  `json:"query"`
	PartitionKey  *string `json:"partitionKey,omitempty"`
	MaxItems      int     `json:"maxItems,omitempty"`
}

type AdminCosmosQueryResponse struct {
	Results []json.RawMessage `json:"results"`
	Count   int               `json:"count"`
}

// AdminCosmosFixture owns only a newly created container. Operator and reader
// credentials are deliberately separate, including their construction paths.
type AdminCosmosFixture struct {
	ContainerName string
	Ingress       string
	Privileged    *azcosmos.ContainerClient
	Reader        *azcosmos.ContainerClient
	Seeds         []json.RawMessage
}

func containerEnv(container corev1.Container, name string) string {
	for _, env := range container.Env {
		if env.Name == name && env.ValueFrom == nil {
			return env.Value
		}
	}
	return ""
}

func adminServiceContainer(containers []corev1.Container) (corev1.Container, error) {
	for _, container := range containers {
		if container.Name == "service" {
			return container, nil
		}
	}
	return corev1.Container{}, fmt.Errorf("admin workload has no service container")
}

func verifyAdminReaderPod(reader, writer *appsv1.Deployment, pod *corev1.Pod, sa *corev1.ServiceAccount) (string, string, error) {
	if reader.Status.ReadyReplicas < 1 || writer.Status.ReadyReplicas < 1 {
		return "", "", fmt.Errorf("both admin Deployments must have ready replicas")
	}
	r, err := adminServiceContainer(reader.Spec.Template.Spec.Containers)
	if err != nil {
		return "", "", err
	}
	w, err := adminServiceContainer(writer.Spec.Template.Spec.Containers)
	if err != nil {
		return "", "", err
	}
	p, err := adminServiceContainer(pod.Spec.Containers)
	if err != nil {
		return "", "", err
	}
	hasMode := func(c corev1.Container, mode string) bool {
		for i, arg := range c.Args {
			if arg == "--mode="+mode || (arg == "--mode" && i+1 < len(c.Args) && c.Args[i+1] == mode) {
				return true
			}
		}
		return false
	}
	if !hasMode(r, "readonly") || !hasMode(p, "readonly") || !hasMode(w, "readwrite") ||
		r.Image == "" || !strings.Contains(r.Image, "@sha256:") || r.Image != w.Image || r.Image != p.Image {
		return "", "", fmt.Errorf("expected identical digest-pinned images and explicit readonly/readwrite modes")
	}
	if reader.Spec.Template.Spec.ServiceAccountName != "admin-api-readonly" ||
		pod.Spec.ServiceAccountName != "admin-api-readonly" || sa.Name != "admin-api-readonly" ||
		writer.Spec.Template.Spec.ServiceAccountName == sa.Name {
		return "", "", fmt.Errorf("reader must use distinct admin-api-readonly ServiceAccount")
	}
	ready := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if !ready || pod.DeletionTimestamp != nil || pod.UID == "" || pod.Labels["azure.workload.identity/use"] != "true" {
		return "", "", fmt.Errorf("reader pod must be ready, non-terminating and workload-identity injected")
	}
	clientID, tenantID := sa.Annotations["azure.workload.identity/client-id"], containerEnv(p, "AZURE_TENANT_ID")
	tokenPath := containerEnv(p, "AZURE_FEDERATED_TOKEN_FILE")
	injectedToken := false
	for _, volume := range pod.Spec.Volumes {
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.ServiceAccountToken == nil || source.ServiceAccountToken.Audience != "api://AzureADTokenExchange" {
				continue
			}
			for _, mount := range p.VolumeMounts {
				if mount.Name == volume.Name && tokenPath == mount.MountPath+"/"+source.ServiceAccountToken.Path {
					injectedToken = true
				}
			}
		}
	}
	if clientID == "" || tenantID == "" || containerEnv(p, "AZURE_CLIENT_ID") != clientID || !injectedToken ||
		containerEnv(p, "AZURE_TOKEN_CREDENTIALS") != "WorkloadIdentityCredential" {
		return "", "", fmt.Errorf("reader pod injected client/tenant/token metadata does not match ServiceAccount")
	}
	return clientID, tenantID, nil
}

// BoundAdminReaderCredential uses only a pod-bound TokenRequest assertion. It
// cannot fall back to the operator, a default credential chain, or an account key.
func BoundAdminReaderCredential(client kubernetes.Interface, pod *corev1.Pod, tenantID, clientID string) (*azidentity.ClientAssertionCredential, error) {
	return azidentity.NewClientAssertionCredential(tenantID, clientID, func(ctx context.Context) (string, error) {
		return requestBoundAdminReaderToken(ctx, client, pod)
	}, nil)
}

func requestBoundAdminReaderToken(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) (string, error) {
	token, err := client.CoreV1().ServiceAccounts(pod.Namespace).CreateToken(ctx, pod.Spec.ServiceAccountName, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences: []string{"api://AzureADTokenExchange"}, ExpirationSeconds: to.Ptr(int64(600)),
			BoundObjectRef: &authenticationv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("request reader pod-bound token (requires serviceaccounts/token permission): %w", err)
	}
	if token.Status.Token == "" {
		return "", fmt.Errorf("reader pod-bound TokenRequest returned an empty token")
	}
	return token.Status.Token, nil
}

type cosmosSQLRoleAssignment struct {
	Properties struct {
		PrincipalID      string `json:"principalId"`
		RoleDefinitionID string `json:"roleDefinitionId"`
		Scope            string `json:"scope"`
	} `json:"properties"`
}

func verifyCosmosReaderRoles(assignments []cosmosSQLRoleAssignment, principalID, accountID, database, container string) error {
	if principalID == "" {
		return fmt.Errorf("reader principal ID is empty")
	}
	found := false
	for _, assignment := range assignments {
		p := assignment.Properties
		if !strings.EqualFold(p.PrincipalID, principalID) {
			continue
		}
		if !strings.EqualFold(p.RoleDefinitionID, accountID+"/sqlRoleDefinitions/"+cosmosReaderRole) {
			return fmt.Errorf("reader principal has non-Reader role %q at scope %q", p.RoleDefinitionID, p.Scope)
		}
		if strings.EqualFold(p.Scope, accountID) || strings.EqualFold(p.Scope, accountID+"/dbs/"+database) ||
			strings.EqualFold(p.Scope, accountID+"/dbs/"+database+"/colls/"+container) {
			found = true
		}
		ginkgo.GinkgoLogr.Info("Verified reader role assignment", "principalID", principalID, "scope", p.Scope, "role", cosmosReaderRole)
	}
	if !found {
		return fmt.Errorf("reader principal has no built-in Reader role covering scratch container")
	}
	return nil
}

var adminCosmosARMEndpoint = cloud.AzurePublic.Services[cloud.ResourceManager].Endpoint

func adminCosmosARMGet(ctx context.Context, credential azcore.TokenCredential, address string, result any) error {
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Scheme+"://"+u.Host != adminCosmosARMEndpoint {
		return fmt.Errorf("refusing unexpected ARM address %q", address)
	}
	pipeline := runtime.NewPipeline("admin-cosmos-e2e", "v1.0.0", runtime.PipelineOptions{
		PerRetry: []policy.Policy{runtime.NewBearerTokenPolicy(credential, []string{adminCosmosARMEndpoint + "/.default"}, nil)},
	}, nil)
	req, err := runtime.NewRequest(ctx, http.MethodGet, address)
	if err != nil {
		return err
	}
	response, err := pipeline.Do(req)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return runtime.NewResponseError(response)
	}
	return runtime.UnmarshalAsJSON(response, result)
}

// NewAdminCosmosFixture fails closed outside personal dev. registerCleanup must
// register cleanup immediately; it is called before seeding or later validation.
func (tc *perItOrDescribeTestContext) NewAdminCosmosFixture(ctx context.Context, registerCleanup func(CleanupFunc)) (*AdminCosmosFixture, error) {
	cloud := os.Getenv("ARO_HCP_CLOUD")
	if cloud == "" {
		cloud = os.Getenv("CLOUD")
	}
	if !IsDevelopmentEnvironment() || cloud != "dev" || os.Getenv("DEPLOY_ENV") != "pers" {
		return nil, fmt.Errorf("admin-api/cosmos-readonly requires AROHCP_ENV=development, CLOUD=dev and DEPLOY_ENV=pers")
	}
	cfg, err := config.GetServiceConfig()
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, path := range []string{"svc.subscription.key", "svc.rg", "svc.aks.name", "frontend.cosmosDB.name", "adminApi.cert.san", "adminApi.k8s.namespace", "adminApi.readOnly.managedIdentityName", "adminApi.managedIdentityName"} {
		values[path], err = config.GetStringByPath(cfg, path)
		if err != nil {
			return nil, err
		}
	}
	if tc.perBinaryInvocationTestContext.subscriptionName != values["svc.subscription.key"] {
		return nil, fmt.Errorf("CUSTOMER_SUBSCRIPTION must match configured service subscription %q", values["svc.subscription.key"])
	}
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	raw, err := loading.Load()
	if err != nil {
		return nil, fmt.Errorf("load service-cluster kubeconfig: %w", err)
	}
	kubeContext := raw.Contexts[raw.CurrentContext]
	if kubeContext == nil || kubeContext.Cluster != values["svc.aks.name"] {
		return nil, fmt.Errorf("current Kubernetes context must target configured personal service cluster %q", values["svc.aks.name"])
	}
	restConfig, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	namespace := values["adminApi.k8s.namespace"]
	reader, err := kube.AppsV1().Deployments(namespace).Get(ctx, "admin-api-readonly", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get ready reader Deployment: %w", err)
	}
	writer, err := kube.AppsV1().Deployments(namespace).Get(ctx, "admin-api", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get writer Deployment: %w", err)
	}
	sa, err := kube.CoreV1().ServiceAccounts(namespace).Get(ctx, "admin-api-readonly", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	writerSA, err := kube.CoreV1().ServiceAccounts(namespace).Get(ctx, writer.Spec.Template.Spec.ServiceAccountName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=admin-api-readonly"})
	if err != nil {
		return nil, err
	}
	var pod *corev1.Pod
	var clientID, tenantID string
	for i := range pods.Items {
		clientID, tenantID, err = verifyAdminReaderPod(reader, writer, &pods.Items[i], sa)
		if err == nil {
			pod = &pods.Items[i]
			break
		}
	}
	if pod == nil {
		return nil, fmt.Errorf("no valid ready reader pod: %v", err)
	}
	if clientID == writerSA.Annotations["azure.workload.identity/client-id"] {
		return nil, fmt.Errorf("reader and writer ServiceAccounts use the same managed identity")
	}
	// Verify ownership through the live ReplicaSet, not just a user-settable label.
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return nil, fmt.Errorf("reader pod has no ReplicaSet controller")
	}
	rs, err := kube.AppsV1().ReplicaSets(namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	rsOwner := metav1.GetControllerOf(rs)
	if rs.UID != owner.UID || rsOwner == nil || rsOwner.UID != reader.UID {
		return nil, fmt.Errorf("reader pod is not owned by the deployed reader Deployment")
	}
	privilegedCredential, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return nil, err
	}
	identities, err := armmsi.NewUserAssignedIdentitiesClient(subscriptionID, privilegedCredential, nil)
	if err != nil {
		return nil, err
	}
	identity, err := identities.Get(ctx, values["svc.rg"], values["adminApi.readOnly.managedIdentityName"], nil)
	if err != nil {
		return nil, fmt.Errorf("resolve deployed reader managed identity: %w", err)
	}
	writerIdentity, err := identities.Get(ctx, values["svc.rg"], values["adminApi.managedIdentityName"], nil)
	if err != nil {
		return nil, fmt.Errorf("resolve writer managed identity: %w", err)
	}
	if identity.Properties == nil || identity.Properties.ClientID == nil || identity.Properties.PrincipalID == nil || identity.Properties.TenantID == nil ||
		writerIdentity.Properties == nil || writerIdentity.Properties.ClientID == nil || writerIdentity.Properties.PrincipalID == nil ||
		!strings.EqualFold(*identity.Properties.ClientID, clientID) ||
		!strings.EqualFold(*identity.Properties.TenantID, tenantID) ||
		!strings.EqualFold(*writerIdentity.Properties.ClientID, writerSA.Annotations["azure.workload.identity/client-id"]) ||
		strings.EqualFold(*identity.Properties.PrincipalID, *writerIdentity.Properties.PrincipalID) {
		return nil, fmt.Errorf("deployed managed identities do not match separate reader/writer ServiceAccounts")
	}
	podContainer, err := adminServiceContainer(pod.Spec.Containers)
	if err != nil {
		return nil, err
	}
	account := values["frontend.cosmosDB.name"]
	accountID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.DocumentDB/databaseAccounts/%s", subscriptionID, values["svc.rg"], account)
	var accountResponse struct {
		Properties struct {
			DocumentEndpoint string `json:"documentEndpoint"`
		} `json:"properties"`
	}
	if err := adminCosmosARMGet(ctx, privilegedCredential, adminCosmosARMEndpoint+accountID+"?api-version=2024-05-15", &accountResponse); err != nil {
		return nil, fmt.Errorf("resolve configured Cosmos account: %w", err)
	}
	endpoint := accountResponse.Properties.DocumentEndpoint
	if endpoint == "" || containerEnv(podContainer, "COSMOS_URL") != endpoint || containerEnv(podContainer, "COSMOS_NAME") != account {
		return nil, fmt.Errorf("reader Cosmos endpoint/database differs from configured personal-dev account")
	}
	fixture := &AdminCosmosFixture{ContainerName: "admin-readonly-e2e-" + rand.String(16), Ingress: "https://" + values["adminApi.cert.san"]}
	var assignments []cosmosSQLRoleAssignment
	next := adminCosmosARMEndpoint + accountID + "/sqlRoleAssignments?api-version=2024-05-15"
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("cosmos role assignment pagination cycle")
		}
		seen[next] = true
		var page struct {
			Value    []cosmosSQLRoleAssignment `json:"value"`
			NextLink string                    `json:"nextLink"`
		}
		if err := adminCosmosARMGet(ctx, privilegedCredential, next, &page); err != nil {
			return nil, fmt.Errorf("enumerate ALL account Cosmos SQL role assignments: %w", err)
		}
		assignments = append(assignments, page.Value...)
		next = page.NextLink
	}
	if err := verifyCosmosReaderRoles(assignments, *identity.Properties.PrincipalID, accountID, account, fixture.ContainerName); err != nil {
		return nil, err
	}
	fixtureClient, err := azcosmos.NewClient(endpoint, privilegedCredential, nil)
	if err != nil {
		return nil, err
	}
	database, err := fixtureClient.NewDatabase(account)
	if err != nil {
		return nil, err
	}
	fixture.Privileged, err = database.NewContainer(fixture.ContainerName)
	if err != nil {
		return nil, err
	}
	// Cosmos AAD credentials cannot perform container management in the data
	// plane. Use ARM only for the privileged fixture's container lifecycle.
	resources, err := armresources.NewClient(subscriptionID, privilegedCredential, nil)
	if err != nil {
		return nil, err
	}
	containerID := accountID + "/sqlDatabases/" + account + "/containers/" + fixture.ContainerName
	const apiVersion = "2024-05-15"
	if _, err := resources.GetByID(ctx, containerID, apiVersion, nil); err == nil {
		return nil, fmt.Errorf("scratch container collision: refusing to reuse %s", fixture.ContainerName)
	} else {
		var response *azcore.ResponseError
		if !errors.As(err, &response) || response.StatusCode != http.StatusNotFound {
			return nil, fmt.Errorf("check scratch container does not exist: %w", err)
		}
	}
	create, err := resources.BeginCreateOrUpdateByID(ctx, containerID, apiVersion, armresources.GenericResource{
		Properties: map[string]any{
			"resource": map[string]any{
				"id":           fixture.ContainerName,
				"partitionKey": map[string]any{"paths": []string{"/partition"}, "kind": "Hash"},
			},
		},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("create fresh ARM scratch container: %w", err)
	}
	registerCleanup(func(ctx context.Context) error {
		remove, err := resources.BeginDeleteByID(ctx, containerID, apiVersion, nil)
		if err != nil {
			return err
		}
		_, err = remove.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: time.Second})
		return err
	})
	if _, err := create.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: time.Second}); err != nil {
		return nil, fmt.Errorf("wait for scratch container creation: %w", err)
	}
	for _, seed := range []struct{ id, partition string }{{"seed-a", "a"}, {"seed-b", "b"}, {"seed-c", "a"}} {
		document := json.RawMessage(fmt.Sprintf(`{"id":%q,"partition":%q,"value":"synthetic"}`, seed.id, seed.partition))
		if _, err := fixture.Privileged.CreateItem(ctx, azcosmos.NewPartitionKeyString(seed.partition), document, nil); err != nil {
			return nil, fmt.Errorf("seed owned container: %w", err)
		}
		fixture.Seeds = append(fixture.Seeds, document)
	}
	readerCredential, err := BoundAdminReaderCredential(kube, pod, tenantID, clientID)
	if err != nil {
		return nil, err
	}
	readerClient, err := azcosmos.NewClient(endpoint, readerCredential, nil)
	if err != nil {
		return nil, err
	}
	readerDatabase, err := readerClient.NewDatabase(account)
	if err != nil {
		return nil, err
	}
	fixture.Reader, err = readerDatabase.NewContainer(fixture.ContainerName)
	return fixture, err
}

// VerifyCosmosWriteAuthorizationDenied rejects network/firewall failures and
// HTTP-only denials: the SDK must identify the exact forbidden data-plane action.
func VerifyCosmosWriteAuthorizationDenied(err error) error {
	var response *azcore.ResponseError
	if !errors.As(err, &response) || response.StatusCode != http.StatusForbidden {
		return fmt.Errorf("expected typed Cosmos 403 for valid CreateItem, got %v", err)
	}
	message := strings.ToLower(response.Error())
	if !strings.Contains(message, "microsoft.documentdb/databaseaccounts/sqldatabases/containers/items/create") {
		return fmt.Errorf("cosmos 403 lacks item-create authorization diagnostics (firewall denial is not proof): %w", err)
	}
	if !strings.Contains(message, "permission") && !strings.Contains(message, "authorized") && !strings.Contains(message, "rbac") {
		return fmt.Errorf("cosmos 403 lacks authorization-denial diagnostics: %w", err)
	}
	fields := []any{"status", response.StatusCode, "code", response.ErrorCode}
	if response.RawResponse != nil {
		fields = append(fields, "activityID", response.RawResponse.Header.Get("x-ms-activity-id"), "substatus", response.RawResponse.Header.Get("x-ms-substatus"))
	}
	ginkgo.GinkgoLogr.Info("Cosmos denied reader item-create", fields...)
	return nil
}
