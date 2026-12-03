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
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"

	"github.com/Azure/ARO-HCP/admin/server/handlers/hcp"
	"github.com/Azure/ARO-HCP/admin/server/handlers/stamp"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/test/util/config"
)

// WaitForOnDemandBackupCompleted waits for the named backup, failing early on a terminal backup failure.
func WaitForOnDemandBackupCompleted(ctx context.Context, httpClient *http.Client, adminAPIAddress, resourceID, backupName string) (hcp.OnDemandBackupDetail, error) {
	var completed hcp.OnDemandBackupDetail
	var lastObservation string
	err := wait.PollUntilContextTimeout(ctx, BackupWaitInterval, BackupWaitTimeout, true, func(ctx context.Context) (bool, error) {
		resp, err := DoAdminAPIRequest[hcp.OnDemandBackupResponse](ctx, httpClient, http.MethodGet,
			fmt.Sprintf("%s/admin/v1/hcp%s/backups", adminAPIAddress, resourceID), http.StatusOK, nil)
		found := false
		observation := "not yet observed"
		if err != nil {
			observation = fmt.Sprintf("lookup failed: %v", err)
		} else {
			for _, b := range resp.Backups {
				if b.Name != backupName {
					continue
				}
				completed = b
				found = true
				observation = fmt.Sprintf("phase %q", b.Phase)
				break
			}
		}
		if observation != lastObservation {
			GinkgoLogr.Info("waiting for backup to complete", "backup", backupName,
				"observed", observation, "expectedPhase", "Completed")
			lastObservation = observation
		}
		if !found {
			return false, nil
		}
		switch completed.Phase {
		case "Failed", "PartiallyFailed", "FailedValidation":
			return false, fmt.Errorf("backup %s ended in %s; expected Completed", backupName, completed.Phase)
		}
		return completed.Phase == "Completed", nil
	})
	if err != nil {
		return hcp.OnDemandBackupDetail{}, fmt.Errorf("waiting for backup %s to complete (last observed: %s): %w", backupName, lastObservation, err)
	}
	return completed, nil
}

const (
	// clientPrincipalNameHeader is the header Geneva Actions sets to identify the calling principal.
	clientPrincipalNameHeader = "X-Ms-Client-Principal-Name"
	// clientAADTypeHeader is the header Geneva Actions sets to identify the calling principal type.
	clientAADTypeHeader = "X-Ms-Client-Principal-Type"

	// adminAPIRequestTimeout is the timeout for individual HTTP requests to the admin API.
	adminAPIRequestTimeout = 30 * time.Second
	// sessionReadyTimeout is the maximum time to wait for a breakglass session to become
	// ready. Sessiongate deregisters a management-cluster (MC) provider when the MC has
	// zero sessions. A Session created immediately afterward takes the cold registration
	// path, rebuilding the remote AKS client and informers and waiting for informer cache
	// sync before requeuing the Session. See registerMCProvider and
	// MCProviderCacheSyncTimeout (about 30s) in sessiongate/pkg/controller. Together with
	// Session reconciliation, this needs headroom beyond the observed roughly 2.5-minute
	// cold MC-provider build, so allow three minutes.
	sessionReadyTimeout = 3 * time.Minute
	// sessionReadyTTLBuffer accounts for the TTL clock starting at CR creation,
	// while readiness polling starts only after the create POST returns. Without
	// this safety margin, the session could be deleted before the poll budget elapses.
	// The TTL must exceed the readiness budget and leave time for verification.
	sessionReadyTTLBuffer = 30 * time.Second
	// SessionReadyTTL is the TTL for sessions created and awaited for readiness,
	// with a safety margin beyond the readiness timeout.
	SessionReadyTTL = sessionReadyTimeout + sessionReadyTTLBuffer
	// sessionReadyPollInterval is how frequently to poll the session status endpoint
	// while waiting for readiness.
	sessionReadyPollInterval = 5 * time.Second
)

// PrincipalType represents the type of Azure AD principal.
type PrincipalType string

const (
	PrincipalTypeDSTSUser            PrincipalType = "dstsUser"
	PrincipalTypeAADServicePrincipal PrincipalType = "aadServicePrincipal"
)

type AzureIdentityDetails struct {
	PrincipalName string
	PrincipalType PrincipalType
	ObjectID      string
}

// GetCurrentAzureIdentityDetails extracts the current Azure identity from the
// credentials configured for this test run. Callers should call this once and
// pass the result to CreateSREBreakglassCredentials rather than re-fetching per call.
func (tc *perBinaryInvocationTestContext) GetCurrentAzureIdentityDetails(ctx context.Context) (*AzureIdentityDetails, error) {
	cred, err := tc.getAzureCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{"https://management.azure.com/.default"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get Azure token: %w", err)
	}

	// We use ParseUnverified because Azure AD token signature verification
	// requires fetching JWKS keys from the Azure AD discovery endpoint, which is
	// unnecessary here — we trust the token returned by the Azure SDK's own
	// credential flow. We only need to extract claims for identity details.
	parsed, _, err := jwt.NewParser().ParseUnverified(token.Token, jwt.MapClaims{})
	if err != nil {
		return nil, fmt.Errorf("failed to parse JWT token: %w", err)
	}

	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("unexpected JWT claims type %T", parsed.Claims)
	}

	oid, ok := claims["oid"].(string)
	if !ok {
		return nil, fmt.Errorf("oid claim missing or not a string in token")
	}

	idType, ok := claims["idtyp"].(string)
	if !ok {
		return nil, fmt.Errorf("idtyp claim missing or not a string in token")
	}
	if idType == "user" {
		upn, ok := claims["upn"].(string)
		if !ok {
			return nil, fmt.Errorf("upn claim missing or not a string for user identity")
		}
		return &AzureIdentityDetails{
			PrincipalName: upn,
			PrincipalType: PrincipalTypeDSTSUser,
			ObjectID:      oid,
		}, nil
	}
	if idType == "app" {
		return &AzureIdentityDetails{
			PrincipalName: oid,
			PrincipalType: PrincipalTypeAADServicePrincipal,
			ObjectID:      oid,
		}, nil
	}
	return nil, fmt.Errorf("unknown identity type %q in token claims", idType)
}

// clientPrincipalTransport simulates the Geneva Actions gateway by injecting
// client principal headers that identify the authenticated user or service
// principal. In production, these headers are set by Geneva Actions based on
// Azure AD authentication and cannot be set by clients directly. This transport
// is only for testing the admin API's consumption of these headers.
type clientPrincipalTransport struct {
	base            http.RoundTripper
	identityDetails *AzureIdentityDetails
}

func (t *clientPrincipalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set(clientPrincipalNameHeader, t.identityDetails.PrincipalName)
	req.Header.Set(clientAADTypeHeader, string(t.identityDetails.PrincipalType))
	return t.base.RoundTrip(req)
}

func createSREBreakglassSession(ctx context.Context, httpClient *http.Client, breakglassEndpoint string, accessLevel string, ttl time.Duration) (string, error) {
	requestBody, err := json.Marshal(map[string]string{
		"group": accessLevel,
		"ttl":   ttl.String(),
	})
	if err != nil {
		return "", fmt.Errorf("failed to marshal request body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, breakglassEndpoint, bytes.NewReader(requestBody))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return "", fmt.Errorf("expected status 202 Accepted, got %d (failed to read body: %w)", resp.StatusCode, readErr)
		}
		return "", fmt.Errorf("expected status 202 Accepted, got %d: %s", resp.StatusCode, string(body))
	}

	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("no Location header in response")
	}
	return location, nil
}

// pollSessionStatus performs a single poll of the session status endpoint.
// It returns the response body, status code, and Expires header value.
func pollSessionStatus(ctx context.Context, httpClient *http.Client, kubeconfigEndpoint string) (body []byte, statusCode int, expiresAt string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, kubeconfigEndpoint, nil)
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to send request: %w", err)
	}

	body, err = io.ReadAll(resp.Body)
	expiresAt = resp.Header.Get("Expires")
	resp.Body.Close()
	if err != nil {
		return nil, 0, "", fmt.Errorf("failed to read response body: %w", err)
	}

	return body, resp.StatusCode, expiresAt, nil
}

// parseKubeconfigResponse parses a successful session response into a
// kubeconfig and its expiration time.
func parseKubeconfigResponse(body []byte, expiresAt string) (*clientcmdapi.Config, time.Time, error) {
	config, err := clientcmd.Load(body)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	expiresAtTime, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to parse expiration header: %w", err)
	}
	return config, expiresAtTime, nil
}

func waitForSREBreakglassSessionReady(ctx context.Context, httpClient *http.Client, kubeconfigEndpoint string) (*clientcmdapi.Config, time.Time, error) {
	timeout := time.NewTimer(sessionReadyTimeout)
	defer timeout.Stop()

	ticker := time.NewTicker(sessionReadyPollInterval)
	defer ticker.Stop()

	var previousStatus map[string]any
	for {
		body, statusCode, expiresAt, err := pollSessionStatus(ctx, httpClient, kubeconfigEndpoint)
		if err != nil {
			return nil, time.Time{}, err
		}

		switch statusCode {
		case http.StatusAccepted:
			// Session not ready yet - log status changes (skip the initial observation)
			statusBody := map[string]any{}
			if json.Unmarshal(body, &statusBody) == nil {
				if previousStatus != nil {
					diff := cmp.Diff(previousStatus, statusBody)
					if diff != "" {
						fmt.Fprintf(GinkgoWriter, "Session status changed: %s\n", diff)
					}
				}
				previousStatus = statusBody
			}
		case http.StatusOK:
			return parseKubeconfigResponse(body, expiresAt)
		default:
			return nil, time.Time{}, fmt.Errorf("unexpected status %d from session endpoint: %s", statusCode, string(body))
		}

		select {
		case <-ctx.Done():
			return nil, time.Time{}, ctx.Err()
		case <-timeout.C:
			previousStatusJSON, marshalErr := json.Marshal(previousStatus)
			if marshalErr != nil {
				return nil, time.Time{}, fmt.Errorf("timeout waiting for session to become ready (failed to marshal last status: %w)", marshalErr)
			}
			return nil, time.Time{}, fmt.Errorf("timeout waiting for session to become ready (last status: %s)", string(previousStatusJSON))
		case <-ticker.C:
		}
	}
}

// GetCurrentAzureIdentityDetails returns the identity details for the current
// Azure credentials configured on the per-invocation test context.
func (tc *perItOrDescribeTestContext) GetCurrentAzureIdentityDetails(ctx context.Context) (*AzureIdentityDetails, error) {
	return tc.perBinaryInvocationTestContext.GetCurrentAzureIdentityDetails(ctx)
}

func createAdminAPIHTTPClient(identityDetails *AzureIdentityDetails) *http.Client {
	tlsConfig := &tls.Config{}
	if IsDevelopmentEnvironment() {
		tlsConfig.InsecureSkipVerify = true
	}
	return &http.Client{
		Transport: &clientPrincipalTransport{
			base: &http.Transport{
				TLSClientConfig: tlsConfig,
			},
			identityDetails: identityDetails,
		},
		Timeout: adminAPIRequestTimeout,
	}
}

func (tc *perItOrDescribeTestContext) NewAdminAPIHTTPClient(ctx context.Context) (*http.Client, string, error) {
	identityDetails, err := tc.GetCurrentAzureIdentityDetails(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get Azure identity details: %w", err)
	}
	httpClient := createAdminAPIHTTPClient(identityDetails)
	return httpClient, tc.perBinaryInvocationTestContext.adminAPIAddress, nil
}

func (tc *perItOrDescribeTestContext) CreateSREBreakglassCredentials(ctx context.Context, resourceID string, ttl time.Duration, accessLevel string, identityDetails *AzureIdentityDetails) (*rest.Config, time.Time, error) {
	httpClient := createAdminAPIHTTPClient(identityDetails)

	adminAPIEndpoint := tc.perBinaryInvocationTestContext.adminAPIAddress

	breakglassEndpoint := fmt.Sprintf("%s/admin/v1/hcp%s/breakglass",
		adminAPIEndpoint,
		resourceID,
	)
	By(fmt.Sprintf("reaching out to the admin API to create a breakglass session for %s with %s permissions: %s", resourceID, accessLevel, breakglassEndpoint))
	kubeconfigReqPath, err := createSREBreakglassSession(ctx, httpClient, breakglassEndpoint, accessLevel, ttl)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to create SRE breakglass session: %w", err)
	}

	By(fmt.Sprintf("waiting for SRE breakglass session to be ready at %s", kubeconfigReqPath))
	kubeconfigEndpoint := fmt.Sprintf("%s%s",
		adminAPIEndpoint,
		kubeconfigReqPath,
	)
	kubeconfig, expiresAt, err := waitForSREBreakglassSessionReady(ctx, httpClient, kubeconfigEndpoint)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to get ready session kubeconfig from %s: %w", kubeconfigReqPath, err)
	}

	restConfig, err := clientcmd.NewDefaultClientConfig(*kubeconfig, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to create rest config from kubeconfig: %w", err)
	}
	// Skip TLS verification for development environments with self-signed certificates
	if IsDevelopmentEnvironment() {
		restConfig.Insecure = true
	}
	return restConfig, expiresAt, nil
}

func (tc *perItOrDescribeTestContext) GetFirstVMFromManagedResourceGroup(ctx context.Context, managedResourceGroupName string) (string, error) {
	cred, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return "", fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription ID: %w", err)
	}

	computeClient, err := armcompute.NewVirtualMachinesClient(subscriptionID, cred, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create compute client: %w", err)
	}

	pager := computeClient.NewListPager(managedResourceGroupName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to list VMs: %w", err)
		}
		if len(page.Value) > 0 {
			if page.Value[0].Name != nil {
				return *page.Value[0].Name, nil
			}
		}
	}

	return "", fmt.Errorf("no VMs found in managed resource group %s", managedResourceGroupName)
}

func (tc *perItOrDescribeTestContext) DisableVMBootDiagnostics(ctx context.Context, managedResourceGroupName string, vmName string) error {
	cred, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}

	computeClient, err := armcompute.NewVirtualMachinesClient(subscriptionID, cred, nil)
	if err != nil {
		return fmt.Errorf("failed to create compute client: %w", err)
	}

	By(fmt.Sprintf("disabling boot diagnostics for VM %s", vmName))

	vmUpdate := armcompute.VirtualMachineUpdate{
		Properties: &armcompute.VirtualMachineProperties{
			DiagnosticsProfile: &armcompute.DiagnosticsProfile{
				BootDiagnostics: &armcompute.BootDiagnostics{
					Enabled: to.Ptr(false),
				},
			},
		},
	}

	poller, err := computeClient.BeginUpdate(ctx, managedResourceGroupName, vmName, vmUpdate, nil)
	if err != nil {
		return fmt.Errorf("failed to begin VM update: %w", err)
	}

	pollCtx, pollCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer pollCancel()
	_, err = poller.PollUntilDone(pollCtx, &runtime.PollUntilDoneOptions{
		Frequency: StandardPollInterval,
	})
	if err != nil {
		return fmt.Errorf("failed to disable boot diagnostics: %w", err)
	}

	return nil
}

func (tc *perItOrDescribeTestContext) GetSerialConsoleLogs(ctx context.Context, resourceID string, vmName string, identityDetails *AzureIdentityDetails) (string, error) {
	httpClient := createAdminAPIHTTPClient(identityDetails)

	adminAPIEndpoint := tc.perBinaryInvocationTestContext.adminAPIAddress

	serialConsoleEndpoint := fmt.Sprintf("%s/admin/v1/hcp%s/serialconsole",
		adminAPIEndpoint,
		resourceID,
	)

	By(fmt.Sprintf("reaching out to the admin API to retrieve serial console logs for VM %s", vmName))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serialConsoleEndpoint, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	q := req.URL.Query()
	q.Add("vmName", vmName)
	req.URL.RawQuery = q.Encode()

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Limit error response body to 1MB for test error messages
		limitedReader := io.LimitReader(resp.Body, 1*1024*1024)
		body, readErr := io.ReadAll(limitedReader)
		if readErr != nil {
			return "", fmt.Errorf("expected status 200 OK, got %d (failed to read body: %w)", resp.StatusCode, readErr)
		}
		return "", fmt.Errorf("expected status 200 OK, got %d: %s", resp.StatusCode, string(body))
	}

	// Limit response body to 10MB for serial console logs in tests
	limitedReader := io.LimitReader(resp.Body, 10*1024*1024)
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	return string(body), nil
}

func (tc *perItOrDescribeTestContext) ListStamps(ctx context.Context, identityDetails *AzureIdentityDetails) ([]stamp.Stamp, error) {
	endpoint := fmt.Sprintf("%s/admin/v1/stamps", tc.perBinaryInvocationTestContext.adminAPIAddress)

	By(fmt.Sprintf("listing stamps via admin API: %s", endpoint))
	body, err := adminAPIGet(ctx, createAdminAPIHTTPClient(identityDetails), endpoint)
	if err != nil {
		return nil, err
	}

	var stamps []stamp.Stamp
	if err := json.Unmarshal(body, &stamps); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stamps: %w", err)
	}
	return stamps, nil
}

func (tc *perItOrDescribeTestContext) GetStamp(ctx context.Context, stampIdentifier string, identityDetails *AzureIdentityDetails) (*stamp.Stamp, error) {
	endpoint := fmt.Sprintf("%s/admin/v1/stamps/%s", tc.perBinaryInvocationTestContext.adminAPIAddress, stampIdentifier)

	By(fmt.Sprintf("getting stamp %s via admin API: %s", stampIdentifier, endpoint))
	body, err := adminAPIGet(ctx, createAdminAPIHTTPClient(identityDetails), endpoint)
	if err != nil {
		return nil, err
	}

	var result stamp.Stamp
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stamp: %w", err)
	}
	return &result, nil
}

func (tc *perItOrDescribeTestContext) GetManagementCluster(ctx context.Context, stampIdentifier string, managementClusterName string, identityDetails *AzureIdentityDetails) (*stamp.ManagementCluster, error) {
	endpoint := fmt.Sprintf("%s/admin/v1/stamps/%s/managementclusters/%s", tc.perBinaryInvocationTestContext.adminAPIAddress, stampIdentifier, managementClusterName)

	By(fmt.Sprintf("getting management cluster %s for stamp %s via admin API: %s", managementClusterName, stampIdentifier, endpoint))
	body, err := adminAPIGet(ctx, createAdminAPIHTTPClient(identityDetails), endpoint)
	if err != nil {
		return nil, err
	}

	var result stamp.ManagementCluster
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal management cluster: %w", err)
	}
	return &result, nil
}

func (tc *perItOrDescribeTestContext) GetManagementClusterScheduling(ctx context.Context, stampIdentifier string, managementClusterName string, identityDetails *AzureIdentityDetails) (*fleetapi.ManagementClusterSchedulingStatus, error) {
	endpoint := fmt.Sprintf("%s/admin/v1/stamps/%s/managementclusters/%s/scheduling", tc.perBinaryInvocationTestContext.adminAPIAddress, stampIdentifier, managementClusterName)

	By(fmt.Sprintf("getting scheduling for management cluster %s in stamp %s via admin API: %s", managementClusterName, stampIdentifier, endpoint))
	body, err := adminAPIGet(ctx, createAdminAPIHTTPClient(identityDetails), endpoint)
	if err != nil {
		return nil, err
	}

	var result fleetapi.ManagementClusterSchedulingStatus
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal management cluster scheduling: %w", err)
	}
	return &result, nil
}

func (tc *perItOrDescribeTestContext) GetHCPResourceRequirements(ctx context.Context, name string, identityDetails *AzureIdentityDetails) (*fleetapi.HCPResourceRequirementsStatus, error) {
	endpoint := fmt.Sprintf("%s/admin/v1/hcpresourcerequirements/%s", tc.perBinaryInvocationTestContext.adminAPIAddress, name)

	By(fmt.Sprintf("getting HCP resource requirements %q via admin API: %s", name, endpoint))
	body, err := adminAPIGet(ctx, createAdminAPIHTTPClient(identityDetails), endpoint)
	if err != nil {
		return nil, err
	}

	var result fleetapi.HCPResourceRequirementsStatus
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal HCP resource requirements: %w", err)
	}
	return &result, nil
}

// DoAdminAPIRequest sends an HTTP request to the admin API, checks the status code, and
// JSON-decodes the response body into T.
func DoAdminAPIRequest[T any](ctx context.Context, httpClient *http.Client, method, url string, expectedStatus int, body io.Reader) (T, error) {
	var zero T

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return zero, fmt.Errorf("failed to create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return zero, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != expectedStatus {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
		return zero, fmt.Errorf("expected status %d, got %d: %s", expectedStatus, resp.StatusCode, string(respBody))
	}

	// 204 No Content has no body by definition (e.g. DELETE); don't attempt to
	// decode it. For any other status an empty body is still a decode error, so a
	// handler that unexpectedly returns no payload is caught.
	if resp.StatusCode == http.StatusNoContent {
		return zero, nil
	}

	var result T
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return zero, fmt.Errorf("failed to decode response: %w", err)
	}
	return result, nil
}

func adminAPIGet(ctx context.Context, httpClient *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("expected status 200 OK, got %d: %s", resp.StatusCode, string(body))
	}

	return body, nil
}

// AlertProcessingRuleRequest is the test API for alert processing rule operations.
// Unwanted dependencies are avoided by duplicating this contract.
type AlertProcessingRuleRequest struct {
	AlertRuleName     string   `json:"alertRuleName"`
	ResourceFilter    string   `json:"resourceFilter,omitempty"`
	StartTime         string   `json:"startTime"`
	EndTime           string   `json:"endTime"`
	Description       string   `json:"description,omitempty"`
	IncidentReference string   `json:"incidentReference,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	Scopes            []string `json:"scopes"`
}

// AlertProcessingRuleSummary is the response from the alert processing rules API.
// Unwanted dependencies are avoided by duplicating this contract.
type AlertProcessingRuleSummary struct {
	Name           string            `json:"name"`
	ID             string            `json:"id"`
	Enabled        bool              `json:"enabled"`
	Description    string            `json:"description,omitempty"`
	Scopes         []string          `json:"scopes,omitempty"`
	EffectiveFrom  string            `json:"effectiveFrom,omitempty"`
	EffectiveUntil string            `json:"effectiveUntil,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
}

// AlertProcessingRuleListResponse is the response from the list alert processing rules API.
type AlertProcessingRuleListResponse struct {
	Value []AlertProcessingRuleSummary `json:"value"`
}

// GetServicesAMWResourceID constructs the services Azure Monitor Workspace resource ID
func (tc *perItOrDescribeTestContext) GetServicesAMWResourceID(ctx context.Context) (string, error) {
	serviceConfig, err := config.GetServiceConfig()
	if err != nil {
		return "", fmt.Errorf("failed to load service config: %w", err)
	}

	// The admin API's configured AMW lives in the regional/infrastructure
	// subscription the service was deployed into, NOT the customer/hosted-clusters
	// subscription returned by tc.SubscriptionID. Resolve that subscription by
	// display name so the scope matches what the admin API was configured with.
	clientFactory, err := tc.GetARMSubscriptionsClientFactory()
	if err != nil {
		return "", fmt.Errorf("failed to get ARM subscriptions client factory: %w", err)
	}
	svcSubscriptionName, err := config.GetStringByPath(serviceConfig, "svc.subscription.key")
	if err != nil {
		return "", fmt.Errorf("failed to resolve svc.subscription.key: %w", err)
	}
	subscriptionID, err := GetSubscriptionID(ctx, clientFactory.NewClient(), svcSubscriptionName)
	if err != nil {
		return "", err
	}

	regionRG, err := config.GetStringByPath(serviceConfig, "regionRG")
	if err != nil {
		return "", fmt.Errorf("failed to resolve regionRG: %w", err)
	}

	svcWorkspaceName, err := config.GetStringByPath(serviceConfig, "monitoring.svcWorkspaceName")
	if err != nil {
		return "", fmt.Errorf("failed to resolve monitoring.svcWorkspaceName: %w", err)
	}

	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Monitor/accounts/%s", subscriptionID, regionRG, svcWorkspaceName), nil
}

// CreateAlertProcessingRule creates an alert processing rule via the admin API.
func (tc *perItOrDescribeTestContext) CreateAlertProcessingRule(ctx context.Context, ruleName string, req AlertProcessingRuleRequest, expectedStatus int) (AlertProcessingRuleSummary, error) {
	httpClient, adminAPIAddr, err := tc.NewAdminAPIHTTPClient(ctx)
	if err != nil {
		return AlertProcessingRuleSummary{}, err
	}
	return createAlertProcessingRuleWithClient(ctx, httpClient, adminAPIAddr, ruleName, req, expectedStatus)
}

// GetAlertProcessingRule retrieves an alert processing rule via the admin API.
func (tc *perItOrDescribeTestContext) GetAlertProcessingRule(ctx context.Context, ruleName string, expectedStatus int) (AlertProcessingRuleSummary, error) {
	httpClient, adminAPIAddr, err := tc.NewAdminAPIHTTPClient(ctx)
	if err != nil {
		return AlertProcessingRuleSummary{}, err
	}
	return getAlertProcessingRuleWithClient(ctx, httpClient, adminAPIAddr, ruleName, expectedStatus)
}

// ListAlertProcessingRules lists alert processing rules via the admin API.
func (tc *perItOrDescribeTestContext) ListAlertProcessingRules(ctx context.Context, expectedStatus int) (AlertProcessingRuleListResponse, error) {
	httpClient, adminAPIAddr, err := tc.NewAdminAPIHTTPClient(ctx)
	if err != nil {
		return AlertProcessingRuleListResponse{}, err
	}
	return listAlertProcessingRulesWithClient(ctx, httpClient, adminAPIAddr, expectedStatus)
}

// UpdateAlertProcessingRule updates an alert processing rule via the admin API.
func (tc *perItOrDescribeTestContext) UpdateAlertProcessingRule(ctx context.Context, ruleName string, req AlertProcessingRuleRequest, expectedStatus int) (AlertProcessingRuleSummary, error) {
	httpClient, adminAPIAddr, err := tc.NewAdminAPIHTTPClient(ctx)
	if err != nil {
		return AlertProcessingRuleSummary{}, err
	}
	return createAlertProcessingRuleWithClient(ctx, httpClient, adminAPIAddr, ruleName, req, expectedStatus)
}

// DeleteAlertProcessingRule deletes an alert processing rule via the admin API.
func (tc *perItOrDescribeTestContext) DeleteAlertProcessingRule(ctx context.Context, ruleName string, expectedStatus int) error {
	httpClient, adminAPIAddr, err := tc.NewAdminAPIHTTPClient(ctx)
	if err != nil {
		return err
	}
	return deleteAlertProcessingRuleWithClient(ctx, httpClient, adminAPIAddr, ruleName, expectedStatus)
}

func createAlertProcessingRuleWithClient(ctx context.Context, httpClient *http.Client, adminAPIAddr, ruleName string, req AlertProcessingRuleRequest, expectedStatus int) (AlertProcessingRuleSummary, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return AlertProcessingRuleSummary{}, err
	}

	return DoAdminAPIRequest[AlertProcessingRuleSummary](
		ctx,
		httpClient,
		http.MethodPut,
		fmt.Sprintf("%s/admin/v1/alertprocessingrules/%s", adminAPIAddr, ruleName),
		expectedStatus,
		bytes.NewBuffer(body),
	)
}

func getAlertProcessingRuleWithClient(ctx context.Context, httpClient *http.Client, adminAPIAddr, ruleName string, expectedStatus int) (AlertProcessingRuleSummary, error) {
	return DoAdminAPIRequest[AlertProcessingRuleSummary](
		ctx,
		httpClient,
		http.MethodGet,
		fmt.Sprintf("%s/admin/v1/alertprocessingrules/%s", adminAPIAddr, ruleName),
		expectedStatus,
		nil,
	)
}

func listAlertProcessingRulesWithClient(ctx context.Context, httpClient *http.Client, adminAPIAddr string, expectedStatus int) (AlertProcessingRuleListResponse, error) {
	return DoAdminAPIRequest[AlertProcessingRuleListResponse](
		ctx,
		httpClient,
		http.MethodGet,
		fmt.Sprintf("%s/admin/v1/alertprocessingrules", adminAPIAddr),
		expectedStatus,
		nil,
	)
}

func deleteAlertProcessingRuleWithClient(ctx context.Context, httpClient *http.Client, adminAPIAddr, ruleName string, expectedStatus int) error {
	_, err := DoAdminAPIRequest[any](
		ctx,
		httpClient,
		http.MethodDelete,
		fmt.Sprintf("%s/admin/v1/alertprocessingrules/%s", adminAPIAddr, ruleName),
		expectedStatus,
		nil,
	)
	return err
}
