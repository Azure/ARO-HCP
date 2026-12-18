// Copyright 2025 Microsoft Corporation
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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"golang.org/x/crypto/ssh"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20251223preview "github.com/Azure/ARO-HCP/test/sdk/v20251223preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260630preview "github.com/Azure/ARO-HCP/test/sdk/v20260630preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20261001 "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
)

// checkOperationResult ensures the result model returned by a runtime.Poller
// matches the resource model returned from a GET request.
func checkOperationResult(expectModel, resultModel any) error {
	diff := cmp.Diff(expectModel, resultModel,
		// Add per-model fields that should be ignored in the comparison. For example
		// read-only values that change on their own, or are computed asynchronously
		// and may not be immediately available in the operation result response.
		//
		// Note: I'm anticipating adding "Identity.UserAssignedIdentities" here once
		// the RP takes over fetching client and principal IDs from the Managed Identity
		// service. That would be a concrete example of asynchronously computed fields.
		cmpopts.IgnoreFields(hcpsdk20240610preview.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20240610preview.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20240610preview.ExternalAuth{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20251223preview.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20251223preview.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20251223preview.ExternalAuth{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260630preview.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260630preview.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260630preview.ExternalAuth{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260901preview.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260901preview.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20260901preview.ExternalAuth{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20261001.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20261001.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20261001.ExternalAuth{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20270201.HcpOpenShiftCluster{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20270201.NodePool{}, "SystemData"),
		cmpopts.IgnoreFields(hcpsdk20270201.ExternalAuth{}, "SystemData"),
	)

	if len(diff) > 0 {
		return fmt.Errorf("operation result model did not match expected model for type %T:\n%s", resultModel, diff)
	}

	return nil
}

// stateConflictBackoff is the retry config for transient state conflicts (ARO-25884).
var stateConflictBackoff = wait.Backoff{
	Steps:    5,               // up to 5 attempts total
	Duration: 1 * time.Minute, // initial wait before first retry
	Factor:   2.0,             // double the wait each retry (1m, 2m, 4m, 8m)
	Jitter:   0.1,             // ±10% randomization to avoid thundering herd
}

// csStateConflictPattern matches the cluster-service error message format:
// "Cluster '<id>' is in state '<state>', can't update"
var csStateConflictPattern = regexp.MustCompile(`is in state '[^']+', can't update`)

// isTransientDeleteError detects transient write conflicts during cluster deletion.
// Only matches ConflictingConcurrentWriteNotAllowed, which is caused by optimistic
// concurrency control in the backend and resolves on retry.
func isTransientDeleteError(err error) bool {
	if err == nil {
		return false
	}
	var responseError *azcore.ResponseError
	if !errors.As(err, &responseError) {
		return false
	}
	return responseError.StatusCode == http.StatusConflict &&
		responseError.ErrorCode == "ConflictingConcurrentWriteNotAllowed"
}

// isTransientUpdateError detects errors worth retrying during cluster updates:
//   - HTTP 500: e.g. Cosmos DB ETag conflict after cluster-service commit
//   - HTTP 409: Conflict
//   - HTTP 400: cluster-service state conflict when cluster is in a transitional state
func isTransientUpdateError(err error) bool {
	if err == nil {
		return false
	}
	var responseError *azcore.ResponseError
	if !errors.As(err, &responseError) {
		return false
	}
	if responseError.StatusCode == http.StatusInternalServerError ||
		responseError.StatusCode == http.StatusConflict {
		return true
	}
	if responseError.StatusCode == http.StatusBadRequest &&
		csStateConflictPattern.MatchString(responseError.Error()) {
		return true
	}
	return false
}

// IsAPINotDeployedError returns true if the error indicates the API version
// has not been rolled out to this region yet.
// It matches HTTP 404 (generic not-found), the ARM "NoRegisteredProviderFound"
// error code, and the frontend's HTTP 400 "InvalidResourceType" response for
// unrecognized API versions.
func IsAPINotDeployedError(err error) bool {
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) {
		return false
	}
	if respErr.StatusCode == http.StatusNotFound {
		return true
	}
	if strings.Contains(respErr.ErrorCode, "NoRegisteredProviderFound") {
		return true
	}
	if respErr.StatusCode == http.StatusBadRequest &&
		respErr.ErrorCode == coreapi.CloudErrorCodeInvalidResourceType {
		return true
	}
	return false
}

// IsAPIVersionNotServed returns true only when the error states that the API
// version is not served.
//
// It returns true only for HTTP 400 with the exact code InvalidResourceType or
// NoRegisteredProviderFound. It does not match a bare 404. It does not match
// another status code with one of these codes, for example a 500.
func IsAPIVersionNotServed(err error) bool {
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusBadRequest {
		return false
	}
	switch respErr.ErrorCode {
	case coreapi.CloudErrorCodeInvalidResourceType, "NoRegisteredProviderFound":
		return true
	}
	return false
}

// classifyAPIVersionProbeError classifies the error from a probe request for a
// resource that does not exist. It returns true when the service serves the API
// version. A 404 with a known not-found code counts as served. The function
// returns all other errors, so that the caller fails and does not skip.
func classifyAPIVersionProbeError(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if IsAPIVersionNotServed(err) {
		return false, nil
	}
	var respErr *azcore.ResponseError
	if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
		switch respErr.ErrorCode {
		case coreapi.CloudErrorCodeResourceGroupNotFound, coreapi.CloudErrorCodeResourceNotFound, coreapi.CloudErrorCodeNotFound:
			return true, nil
		}
	}
	return false, fmt.Errorf("failed to probe the v20270201 API: %w", err)
}

type NonConformingClustersError struct {
	clusters []string
}

func (e *NonConformingClustersError) Error() string {
	return fmt.Sprintf("the following clusters did not have tags[%s]=%s: %v; we require end-to-end tests to opt into this tag to ensure that the control planes we provision during automated test runs have minimal footprints on our production infrastructure", metadataapi.TagClusterSizeOverride, coreapi.MinimalControlPlanePodSizing, e.clusters)
}

// CreateClusterRoleBinding grants cluster-admin to subject using the entra-admins binding.
func CreateClusterRoleBinding(ctx context.Context, subject string, adminRESTConfig *rest.Config) error {
	return CreateClusterRoleBindingForSubject(ctx, "entra-admins", subject, "cluster-admin", adminRESTConfig)
}

// CreateClusterRoleBindingForSubject binds a named cluster role to a single Kubernetes user.
func CreateClusterRoleBindingForSubject(ctx context.Context, bindingName, subject, clusterRoleName string, adminRESTConfig *rest.Config) error {
	if adminRESTConfig == nil {
		return fmt.Errorf("admin REST config is required to create cluster role binding %q", bindingName)
	}
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return consoleFixtureAPIError("create Kubernetes client for role binding", err)
	}

	_, err = kubeClient.RbacV1().ClusterRoleBindings().Create(ctx, &v1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: bindingName,
		},
		RoleRef: v1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     clusterRoleName,
		},
		Subjects: []v1.Subject{
			{
				APIGroup: "rbac.authorization.k8s.io",
				Kind:     "User",
				Name:     subject,
			},
		},
	}, metav1.CreateOptions{})

	if err != nil {
		// Preserve the API status for callers such as apierrors.IsAlreadyExists,
		// while keeping response bodies out of test failure output.
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			s := status.Status()
			return &apierrors.StatusError{ErrStatus: metav1.Status{
				Code: s.Code, Reason: s.Reason,
				Message: fmt.Sprintf("create cluster role binding %q: HTTP %d (%s)", bindingName, s.Code, s.Reason),
			}}
		}
		return consoleFixtureAPIError("create cluster role binding", err)
	}

	return nil
}

// Helper to generate SSH key pair
func GenerateSSHKeyPair() (publicKey string, privateKey string, err error) {
	// Generate RSA key pair
	privateKeyData, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}

	// Encode private key to PEM format
	privateKeyPEM := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKeyData),
	}
	privateKeyStr := string(pem.EncodeToMemory(privateKeyPEM))

	// Generate public key in SSH format
	pub, err := ssh.NewPublicKey(&privateKeyData.PublicKey)
	if err != nil {
		return "", "", err
	}
	publicKeyStr := string(ssh.MarshalAuthorizedKey(pub))

	return publicKeyStr, privateKeyStr, nil
}

// Helper to generate kubeconfig
func GenerateKubeconfig(restConfig *rest.Config) (string, error) {
	// Create kubeconfig using proper types
	config := clientcmdapi.NewConfig()

	// Define cluster
	clusterName := "cluster"
	cluster := clientcmdapi.NewCluster()
	cluster.Server = restConfig.Host

	// In development environments, CAData is cleared and Insecure is set to true
	// We need to handle this case by adding insecure-skip-tls-verify
	if len(restConfig.CAData) == 0 || restConfig.Insecure {
		cluster.InsecureSkipTLSVerify = true
	} else {
		cluster.CertificateAuthorityData = restConfig.CAData
	}
	config.Clusters[clusterName] = cluster

	// Define user
	userName := "admin"
	authInfo := clientcmdapi.NewAuthInfo()
	// Support both certificate and token authentication
	if restConfig.BearerToken != "" {
		authInfo.Token = restConfig.BearerToken
	} else {
		authInfo.ClientCertificateData = restConfig.CertData
		authInfo.ClientKeyData = restConfig.KeyData
	}
	config.AuthInfos[userName] = authInfo

	// Define context
	contextName := "admin@cluster"
	context := clientcmdapi.NewContext()
	context.Cluster = clusterName
	context.AuthInfo = userName
	config.Contexts[contextName] = context

	// Set current context
	config.CurrentContext = contextName

	// Marshal to YAML
	kubeconfigBytes, err := clientcmd.Write(*config)
	if err != nil {
		return "", fmt.Errorf("failed to marshal kubeconfig: %w", err)
	}

	return string(kubeconfigBytes), nil
}

// convertViaJSON converts between structurally identical types from different SDK versions
// by JSON round-tripping. This is necessary because ClusterParams stores the old SDK types
// but we need to produce new SDK types.
func convertViaJSON[T any](src any) (*T, error) {
	b, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal for type conversion: %w", err)
	}
	var dst T
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&dst); err != nil {
		return nil, fmt.Errorf("failed to unmarshal for type conversion: %w", err)
	}
	return &dst, nil
}

func HasNodeLabel(nodes []corev1.Node, key, value string, expectedCount ...int) bool {
	count := 0
	for _, node := range nodes {
		if node.Labels[key] == value {
			count++
		}
	}

	if len(expectedCount) == 0 {
		return count > 0
	}

	return count == expectedCount[0]
}

func HasNodeTaint(nodes []corev1.Node, key, value string, effect corev1.TaintEffect, expectedCount ...int) bool {
	count := 0
	for _, node := range nodes {
		for _, taint := range node.Spec.Taints {
			if taint.Key == key && taint.Value == value && taint.Effect == effect {
				count++
				break
			}
		}
	}

	if len(expectedCount) == 0 {
		return count > 0
	}

	return count == expectedCount[0]
}
