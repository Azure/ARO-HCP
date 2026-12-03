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
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

func TestAdminCosmosReaderRoles(t *testing.T) {
	const account = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/account"
	assignment := func(principal, role, scope string) cosmosSQLRoleAssignment {
		a := cosmosSQLRoleAssignment{}
		a.Properties.PrincipalID, a.Properties.RoleDefinitionID, a.Properties.Scope = principal, account+"/sqlRoleDefinitions/"+role, scope
		return a
	}
	reader := assignment("reader", cosmosReaderRole, account)
	for _, tt := range []struct {
		name    string
		roles   []cosmosSQLRoleAssignment
		wantErr bool
	}{
		{"account reader", []cosmosSQLRoleAssignment{reader}, false},
		{"database reader", []cosmosSQLRoleAssignment{assignment("reader", cosmosReaderRole, account+"/dbs/db")}, false},
		{"container reader", []cosmosSQLRoleAssignment{assignment("reader", cosmosReaderRole, account+"/dbs/db/colls/scratch")}, false},
		{"unrelated contributor", []cosmosSQLRoleAssignment{reader, assignment("operator", "contributor", account)}, false},
		{"no assignments", nil, true},
		{"other container only", []cosmosSQLRoleAssignment{assignment("reader", cosmosReaderRole, account+"/dbs/db/colls/other")}, true},
		{"hidden container contributor", []cosmosSQLRoleAssignment{reader, assignment("reader", "00000000-0000-0000-0000-000000000002", account+"/dbs/db/colls/other")}, true},
		{"unknown custom role", []cosmosSQLRoleAssignment{reader, assignment("reader", "custom", account)}, true},
		{"role suffix spoof", []cosmosSQLRoleAssignment{assignment("reader", "custom/"+cosmosReaderRole, account)}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyCosmosReaderRoles(tt.roles, "reader", account, "db", "scratch")
			if (err != nil) != tt.wantErr {
				t.Fatalf("role verification error = %v, wantErr=%v", err, tt.wantErr)
			}
		})
	}
	if err := verifyCosmosReaderRoles([]cosmosSQLRoleAssignment{reader}, "", account, "db", "scratch"); err == nil {
		t.Fatal("empty principal must not be accepted")
	}
}

func TestAdminCosmosPodBoundToken(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reader-pod", Namespace: "admin", UID: "actual-pod-uid"}, Spec: corev1.PodSpec{ServiceAccountName: "admin-api-readonly"}}
	for _, tt := range []struct {
		name, token string
		apiError    error
	}{
		{"success", "in-memory-assertion", nil},
		{"empty assertion", "", nil},
		{"permission denied", "", errors.New("forbidden")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			called := false
			client.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				called = true
				create := action.(k8stesting.CreateAction)
				if action.GetSubresource() != "token" || action.GetNamespace() != pod.Namespace {
					t.Fatalf("unexpected TokenRequest target: %#v", action)
				}
				request := create.GetObject().(*authenticationv1.TokenRequest)
				bound := request.Spec.BoundObjectRef
				if bound == nil || bound.Kind != "Pod" || bound.APIVersion != "v1" || bound.Name != pod.Name || bound.UID != pod.UID ||
					len(request.Spec.Audiences) != 1 || request.Spec.Audiences[0] != "api://AzureADTokenExchange" ||
					request.Spec.ExpirationSeconds == nil || *request.Spec.ExpirationSeconds > 600 {
					t.Fatalf("request is not a short-lived actual-pod assertion: %#v", request.Spec)
				}
				return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: tt.token}}, tt.apiError
			})
			token, err := requestBoundAdminReaderToken(context.Background(), client, pod)
			wantErr := tt.token == "" || tt.apiError != nil
			if !called || (err != nil) != wantErr || (!wantErr && token != tt.token) {
				t.Fatalf("TokenRequest = (%q, %v), called=%v", token, err, called)
			}
		})
	}
}

func TestAdminCosmosWriteDenialDiagnostics(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		valid  bool
	}{
		{"write authorization", 403, `{"code":"Forbidden","message":"Request blocked by Auth reader does not have required RBAC permissions for action [Microsoft.DocumentDB/databaseAccounts/sqlDatabases/containers/items/create]"}`, true},
		{"firewall", 403, `{"code":"Forbidden","message":"Request blocked by firewall"}`, false},
		{"read action", 403, `{"code":"Forbidden","message":"RBAC permissions for Microsoft.DocumentDB/databaseAccounts/sqlDatabases/containers/items/read"}`, false},
		{"unauthenticated", 401, `{"code":"Unauthorized","message":"invalid token"}`, false},
		{"invalid document", 400, `{"code":"BadRequest","message":"missing id"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := runtime.NewResponseError(&http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(tt.body)), Header: http.Header{}})
			if got := VerifyCosmosWriteAuthorizationDenied(err); (got == nil) != tt.valid {
				t.Fatalf("authorization verification = %v, valid=%v", got, tt.valid)
			}
		})
	}
	for _, err := range []error{nil, errors.New("network failure")} {
		if VerifyCosmosWriteAuthorizationDenied(err) == nil {
			t.Fatalf("accepted non-Cosmos failure: %v", err)
		}
	}
}

func TestAdminCosmosReaderPodVerification(t *testing.T) {
	template := corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		ServiceAccountName: "admin-api-readonly",
		Containers: []corev1.Container{{Name: "service", Image: "admin@sha256:abc", Args: []string{"--mode=readonly"},
			Env: []corev1.EnvVar{
				{Name: "AZURE_CLIENT_ID", Value: "reader-client"}, {Name: "AZURE_TENANT_ID", Value: "tenant"},
				{Name: "AZURE_FEDERATED_TOKEN_FILE", Value: "/tokens/token"}, {Name: "AZURE_TOKEN_CREDENTIALS", Value: "WorkloadIdentityCredential"},
			}, VolumeMounts: []corev1.VolumeMount{{Name: "azure-token", MountPath: "/tokens"}}}},
		Volumes: []corev1.Volume{{Name: "azure-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: "api://AzureADTokenExchange", Path: "token"}},
		}}}}},
	}}
	reader := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: template}, Status: appsv1.DeploymentStatus{ReadyReplicas: 1}}
	writer := reader.DeepCopy()
	writer.Spec.Template.Spec.ServiceAccountName = "admin-api"
	writer.Spec.Template.Spec.Containers[0].Args = []string{"--mode=readwrite"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-uid", Labels: map[string]string{"azure.workload.identity/use": "true"}},
		Spec: *template.Spec.DeepCopy(), Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "admin-api-readonly", Annotations: map[string]string{"azure.workload.identity/client-id": "reader-client"}}}
	for _, tt := range []struct {
		name   string
		mutate func(*appsv1.Deployment, *corev1.Pod, *corev1.ServiceAccount)
	}{
		{"valid", func(_ *appsv1.Deployment, _ *corev1.Pod, _ *corev1.ServiceAccount) {}},
		{"unready", func(_ *appsv1.Deployment, p *corev1.Pod, _ *corev1.ServiceAccount) { p.Status.Conditions = nil }},
		{"identity mismatch", func(_ *appsv1.Deployment, _ *corev1.Pod, s *corev1.ServiceAccount) {
			s.Annotations["azure.workload.identity/client-id"] = "writer"
		}},
		{"missing injection", func(_ *appsv1.Deployment, p *corev1.Pod, _ *corev1.ServiceAccount) { p.Spec.Volumes = nil }},
		{"wrong audience", func(_ *appsv1.Deployment, p *corev1.Pod, _ *corev1.ServiceAccount) {
			p.Spec.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience = "wrong"
		}},
		{"wrong mode", func(r *appsv1.Deployment, _ *corev1.Pod, _ *corev1.ServiceAccount) {
			r.Spec.Template.Spec.Containers[0].Args = nil
		}},
		{"different image", func(_ *appsv1.Deployment, p *corev1.Pod, _ *corev1.ServiceAccount) {
			p.Spec.Containers[0].Image = "other@sha256:abc"
		}},
		{"writer SA", func(_ *appsv1.Deployment, p *corev1.Pod, _ *corev1.ServiceAccount) {
			p.Spec.ServiceAccountName = "admin-api"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, p, s := reader.DeepCopy(), pod.DeepCopy(), sa.DeepCopy()
			tt.mutate(r, p, s)
			_, _, err := verifyAdminReaderPod(r, writer, p, s)
			if (err != nil) != (tt.name != "valid") {
				t.Fatalf("pod verification = %v", err)
			}
		})
	}
}

func TestAdminCosmosReaderAddressHasNoFallback(t *testing.T) {
	for _, address := range []string{"", "http://localhost:8444", "http://localhost:8444/", "not-a-url", "ftp://localhost:8445", "http://localhost:8445/admin", "http://localhost:8445?ignored=true"} {
		tc := &perItOrDescribeTestContext{perBinaryInvocationTestContext: &perBinaryInvocationTestContext{adminAPIAddress: "http://localhost:8444", adminAPIReadOnlyAddress: address}}
		if _, _, err := tc.NewReadOnlyAdminAPIHTTPClient(context.Background()); err == nil {
			t.Fatalf("reader address %q must fail before credential acquisition", address)
		}
	}

}

type adminCosmosRoundTripper func(*http.Request) (*http.Response, error)

func (transport adminCosmosRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestAdminCosmosMuxResponsePreservesRouteEvidence(t *testing.T) {
	for _, body := range []string{"404 page not found\n", `{"error":{"code":"ResourceNotFound"}}`} {
		client := &http.Client{Transport: adminCosmosRoundTripper(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		})}
		response, err := DoAdminAPIRequest[AdminAPITextResponse](context.Background(), client, http.MethodGet, "http://reader/admin/v1/stamps", http.StatusNotFound, nil)
		if err != nil || string(response) != body {
			t.Fatalf("raw response = (%q, %v), want original body %q", response, err, body)
		}
		if _, err := DoAdminAPIRequest[AdminAPITextResponse](context.Background(), client, http.MethodGet, "http://reader/admin/v1/stamps", http.StatusOK, nil); err == nil {
			t.Fatal("raw response must still enforce expected status")
		}
	}
}
