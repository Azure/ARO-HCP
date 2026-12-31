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
	"context"
	"crypto/tls"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/runtime" // contains init() function which populates ARM cloud services

	"github.com/onsi/ginkgo/v2/types"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions"

	"github.com/Azure/ARO-HCP/internal/azsdk"
	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/azclient"
)

type perBinaryInvocationTestContext struct {
	artifactDir              string
	sharedDir                string
	subscriptionName         string
	tenantID                 string
	testUserClientID         string
	location                 string
	pullSecretPath           string
	frontendAddress          string
	adminAPIAddress          string
	resourceManagerEndpoint  string
	skipCertVerification     bool
	isDevelopmentEnvironment bool
	skipCleanup              bool
	pooledIdentities         bool
	compressTimingMetadata   bool

	contextLock          sync.RWMutex
	pendingCleanupLeases []leasedIdentityLease
	subscriptionID       string
	azureCredentials     azcore.TokenCredential
	identityPoolState    *leasedIdentityPoolState
	defaultTransport     *http.Transport
	// virtualMachineResourceSKUsByLocation memoizes the slow Resource SKUs API
	// for the duration of the whole e2e suite run. All specs in one invocation
	// target the same location, so a suite-wide cache avoids repeatedly burning
	// per-test timeout budget on the same ARM call.
	virtualMachineResourceSKUsByLocation map[string][]*armcompute.ResourceSKU
}

type CleanupFunc func(ctx context.Context) error

var (
	invocationContextInstance *perBinaryInvocationTestContext
	initializeOnce            sync.Once
)

const (
	StandardPollInterval            = 10 * time.Second
	StandardResourceGroupExpiration = 4 * time.Hour
	// keyVaultPurgeTimeout bounds the best-effort soft-deleted Key Vault purge
	// on resource-group teardown so a stalled purge (or Azure control-plane
	// stall) can never hang the cleanup goroutine and flake the overall E2E
	// teardown.
	keyVaultPurgeTimeout = 5 * time.Minute
)

// azureRetryOptions configures the Azure SDK retry policy for e2e tests.
// The defaults (3 retries, 800ms delay) are insufficient when Azure throttles
// requests with Retry-After values of 60+ seconds.
var azureRetryOptions = policy.RetryOptions{
	MaxRetries:    6,
	MaxRetryDelay: 10 * time.Minute,
}

// StandaloneARMClientOptions returns ARM client options for e2e-managed ARM clients built
// outside a per-test context. It carries the framework retry budget and throttling instrumentation
// and intentionally keeps the SDK default transport for real Azure RP calls.
func StandaloneARMClientOptions() *azcorearm.ClientOptions {
	return clientFactoryOptions("")
}

// InvocationContext requires the following env vars
// CUSTOMER_SUBSCRIPTION
// AZURE_TENANT_ID
// AZURE_CLIENT_ID
// AZURE_CLIENT_SECRET
func invocationContext() *perBinaryInvocationTestContext {
	initializeOnce.Do(func() {
		if _, err := vmFamilyPolicyFromEnv(); err != nil {
			panic(err)
		}
		invocationContextInstance = &perBinaryInvocationTestContext{
			artifactDir:                          artifactDir(),
			sharedDir:                            SharedDir(),
			subscriptionName:                     subscriptionName(),
			tenantID:                             tenantID(),
			testUserClientID:                     testUserClientID(),
			location:                             location(),
			pullSecretPath:                       pullSecretPath(),
			frontendAddress:                      frontendAddress(),
			adminAPIAddress:                      adminAPIAddress(),
			resourceManagerEndpoint:              resourceManagerEndpoint(),
			skipCertVerification:                 skipCertVerification(),
			isDevelopmentEnvironment:             IsDevelopmentEnvironment(),
			skipCleanup:                          skipCleanup(),
			pooledIdentities:                     pooledIdentities(),
			compressTimingMetadata:               compressTimingMetadata(),
			defaultTransport:                     defaultHTTPTransport(),
			virtualMachineResourceSKUsByLocation: make(map[string][]*armcompute.ResourceSKU),
		}
	})
	return invocationContextInstance
}

func (tc *perBinaryInvocationTestContext) getAzureCredentials() (azcore.TokenCredential, error) {
	tc.contextLock.RLock()
	if tc.azureCredentials != nil {
		defer tc.contextLock.RUnlock()
		return tc.azureCredentials, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	if tc.azureCredentials != nil {
		return tc.azureCredentials, nil
	}

	if tc.isDevelopmentEnvironment {
		// The development environment flag controls endpoint routing and relaxed security
		// (talking directly to the RP frontend rather than ARM); it is intentionally decoupled
		// from credential acquisition. When service principal env vars are present (as they are
		// in CI), prefer a pure-Go ClientSecretCredential. AzureCLICredential.GetToken() spawns
		// an `az` subprocess on every Azure API call, which does not scale under high test
		// parallelism (dozens of concurrent Python processes) and leads to OOM kills. The CLI
		// credential is only needed for genuine local `az login`-only developer runs.
		if clientID, clientSecret, tenantID := os.Getenv("AZURE_CLIENT_ID"), os.Getenv("AZURE_CLIENT_SECRET"), os.Getenv("AZURE_TENANT_ID"); clientID != "" && clientSecret != "" && tenantID != "" {
			azureCredentials, err := azidentity.NewClientSecretCredential(tenantID, clientID, clientSecret, nil)
			if err != nil {
				return nil, fmt.Errorf("failed building development environment client secret credential: %w", err)
			}
			tc.azureCredentials = azureCredentials

			return tc.azureCredentials, nil
		}

		azureCredentials, err := azidentity.NewAzureCLICredential(nil)
		if err != nil {
			return nil, fmt.Errorf("failed building development environment CLI credential: %w", err)
		}
		tc.azureCredentials = azureCredentials

		return tc.azureCredentials, nil
	}

	// if we find a desire to use the zero-dep e2e testing everywhere, we can extend this credential creation to include
	// other options for non-Azure endpoints.  It's worth remembering that the value-add using the same library isn't in the
	// ten lines of creation, it's in using a common credential library for golang compatibility.
	azureCredentials, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{RequireAzureTokenCredentials: true})
	if err != nil {
		return nil, fmt.Errorf("failed building environment credential: %w", err)
	}
	tc.azureCredentials = azureCredentials

	return tc.azureCredentials, nil
}

func (tc *perBinaryInvocationTestContext) getClientFactoryOptions() *azcorearm.ClientOptions {
	// ARM provider calls hit real Azure endpoints and must not inherit the development
	// proxy transport or its certificate verification setting. Tests inject a transport explicitly.
	return clientFactoryOptions(tc.resourceManagerEndpoint)
}

func clientFactoryOptions(resourceManagerEndpoint string) *azcorearm.ClientOptions {
	clientOpts := azsdk.NewClientOptions(azsdk.ComponentE2E)
	clientOpts.Retry = azureRetryOptions
	clientOpts.PerRetryPolicies = []policy.Policy{&requestAttemptTrackerPolicy{}}
	clientOpts.PerCallPolicies = []policy.Policy{
		azclient.NewLROPollerRetryPolicy(nil),
		&sanitizeAuthHeaderPolicy{},
	}
	if resourceManagerEndpoint != "" {
		clientOpts.Cloud = cloud.Configuration{
			ActiveDirectoryAuthorityHost: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience,
					Endpoint: resourceManagerEndpoint,
				},
			},
		}
	}

	return &azcorearm.ClientOptions{
		ClientOptions: clientOpts,
	}
}

func (tc *perBinaryInvocationTestContext) getHCPClientFactoryOptions() *azcorearm.ClientOptions {
	clientOpts := azsdk.NewClientOptions(azsdk.ComponentE2E)
	clientOpts.Retry = azureRetryOptions
	clientOpts.PerRetryPolicies = []policy.Policy{&requestAttemptTrackerPolicy{}}
	if tc.resourceManagerEndpoint != "" {
		clientOpts.Cloud = cloud.Configuration{
			ActiveDirectoryAuthorityHost: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience,
					Endpoint: tc.resourceManagerEndpoint,
				},
			},
		}
	}
	clientOpts.PerCallPolicies = []policy.Policy{
		NewRetryVersionNotFoundPolicy(),
		&sanitizeAuthHeaderPolicy{},
	}

	if tc.isDevelopmentEnvironment {
		transport := tc.defaultTransport
		if tc.skipCertVerification {
			transport.TLSClientConfig.InsecureSkipVerify = true
		}

		clientOpts.Cloud = cloud.Configuration{
			ActiveDirectoryAuthorityHost: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience,
					Endpoint: tc.frontendAddress,
				},
			},
		}

		clientOpts.Transport = &proxiedConnectionTransporter{
			delegate: transport,
		}
		clientOpts.InsecureAllowCredentialWithHTTP = true
		clientOpts.PerCallPolicies = []policy.Policy{
			&requestIDPolicy{},
			&armSystemDataPolicy{},
			&armResourceGroupValidationPolicy{rgClient: &defaultResourceGroupClient{cred: tc.azureCredentials}},
			NewRetryVersionNotFoundPolicy(),
			&sanitizeAuthHeaderPolicy{},
		}
	}

	return &azcorearm.ClientOptions{
		ClientOptions: clientOpts,
	}
}

// default transport taken judiciously from azcore library to mimick their behavior when no transporter is provided
func defaultHTTPTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	defaultTransport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:    tls.VersionTLS12,
			Renegotiation: tls.RenegotiateFreelyAsClient,
		},
		// if the connection has been idle for 10 seconds, send a ping frame for a health check;
		// if there's no response to the ping within the timeout, the connection will be closed
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 10 * time.Second,
			PingTimeout:     5 * time.Second,
		},
	}
	return defaultTransport
}

// proxiedConnectionTransporter retries connections done across the proxy path to a local RP,
// in order to paper over transient errors in the proxied connection
type proxiedConnectionTransporter struct {
	delegate *http.Transport
}

func (t *proxiedConnectionTransporter) Do(req *http.Request) (*http.Response, error) {
	return t.delegate.RoundTrip(req)
}

func (tc *perBinaryInvocationTestContext) getSubscriptionID(ctx context.Context, subscriptionClient *armsubscriptions.Client) (string, error) {
	tc.contextLock.RLock()
	if len(tc.subscriptionID) > 0 {
		defer tc.contextLock.RUnlock()
		return tc.subscriptionID, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	if len(tc.subscriptionID) > 0 {
		return tc.subscriptionID, nil
	}
	subscriptionID, err := GetSubscriptionID(ctx, subscriptionClient, tc.subscriptionName)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription ID: %w", err)
	}

	tc.subscriptionID = subscriptionID
	return tc.subscriptionID, nil
}

func (tc *perBinaryInvocationTestContext) Location() string {
	return tc.location
}

func (tc *perBinaryInvocationTestContext) UsePooledIdentities() bool {
	return tc.pooledIdentities
}

// addPendingCleanupLeases retains leases whose cleanup did not finish. Leases are stored in the parent context so
// later specs can retry them even if this spec never reaches teardown.
func (tc *perBinaryInvocationTestContext) addPendingCleanupLeases(leases []leasedIdentityLease) {
	if len(leases) == 0 {
		return
	}
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	tc.pendingCleanupLeases = mergePendingLeases(tc.pendingCleanupLeases, leases)
}

// takePendingCleanupLeases detaches pending leases for a bounded retry attempt.
func (tc *perBinaryInvocationTestContext) takePendingCleanupLeases() []leasedIdentityLease {
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	leases := tc.pendingCleanupLeases
	tc.pendingCleanupLeases = nil
	return leases
}

// mergePendingLeases appends leases deduping on (resource group, owner, generation).
func mergePendingLeases(existing, incoming []leasedIdentityLease) []leasedIdentityLease {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]leasedIdentityLease, 0, len(existing)+len(incoming))
	for _, l := range append(existing, incoming...) {
		key := l.ResourceGroup + "|" + l.LeasedBy + "|" + strconv.Itoa(int(l.Generation))
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, l)
	}
	return out
}

func (tc *perBinaryInvocationTestContext) getLeasedIdentityPoolState() (*leasedIdentityPoolState, error) {
	tc.contextLock.RLock()
	if tc.identityPoolState != nil {
		defer tc.contextLock.RUnlock()
		return tc.identityPoolState, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	if tc.identityPoolState != nil {
		return tc.identityPoolState, nil
	}

	state, err := newLeasedIdentityPoolState(msiPoolStateFilePath())
	if err != nil {
		return nil, fmt.Errorf("failed to get managed identities pool state: %w", err)
	}
	tc.identityPoolState = state
	return tc.identityPoolState, nil
}

func msiPoolStateFilePath() string {
	return filepath.Join(artifactDir(), "identities-pool-state.yaml")
}

func skipCleanup() bool {
	ret, _ := strconv.ParseBool(os.Getenv("ARO_E2E_SKIP_CLEANUP"))
	return ret
}

// artifactDir returns the value of ARTIFACT_DIR environment variable, which is spot to save info in CI
func artifactDir() string {
	// can't use gomega in this method since it is used outside of It()
	return os.Getenv("ARTIFACT_DIR")
}

func pooledIdentities() bool {
	b, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv(UsePooledIdentitiesEnvvar)))
	return b
}

func compressTimingMetadata() bool {
	ret, _ := strconv.ParseBool(os.Getenv("COMPRESS_TIMING_METADATA"))
	return ret
}

// SharedDir is SHARED_DIR.  It is a spot to store *files only* that can be shared between ci-operator steps.
// We can use this for anything, but currently we have a backup cleanup and collection scripts that use files
// here to cleanup and debug testing resources.
func SharedDir() string {
	// can't use gomega in this method since it is used outside of It()
	return os.Getenv("SHARED_DIR")
}

// subscriptionName returns the value of CUSTOMER_SUBSCRIPTION environment variable
func subscriptionName() string {
	// can't use gomega in this method since it is used outside of It()
	return os.Getenv(leaseenv.CustomerSubscription)
}

// location returns the Azure location to use, like "uksouth"
func location() string {
	// Slot-manager resolved the policy for SELECTED_LOCATION. A downstream
	// override must not apply that subscription/region policy somewhere else.
	value := os.Getenv("LOCATION")
	if _, supplied := os.LookupEnv(leaseenv.VMFamilyPolicy); supplied {
		if selected := os.Getenv(leaseenv.SelectedLocation); selected != "" && !strings.EqualFold(value, selected) {
			panic(fmt.Errorf("LOCATION %q differs from slot-selected SELECTED_LOCATION %q; acquire a slot for the desired region before applying ARO_HCP_E2E_VM_FAMILY_POLICY", value, selected))
		}
	}
	return value
}

// MIMockPrincipalID returns the object ID of the mocked managed-identity service principal that
// per-cluster operators authenticate as in environments where the Managed Identities Data Plane is
// mocked (dev/CI). Return nothing if no mock exists to avoid spurious role assignments in e2e.
func MIMockPrincipalID() (string, error) {
	if payload, provided := os.LookupEnv(leaseenv.MockIdentityBundle); provided {
		bundle, err := leaseenv.ParseMockIdentityBundle(payload)
		if err != nil {
			return "", err
		}
		if explicit := os.Getenv("MI_MOCK_PRINCIPAL_ID"); explicit != "" && !strings.EqualFold(explicit, bundle.MSI.PrincipalID) {
			return "", fmt.Errorf("MI_MOCK_PRINCIPAL_ID conflicts with slot mock identity bundle")
		}
		return bundle.MSI.PrincipalID, nil
	}
	if fromEnv := os.Getenv("MI_MOCK_PRINCIPAL_ID"); fromEnv != "" {
		return fromEnv, nil
	}
	cfg, err := config.GetServiceConfig()
	if err != nil {
		return "", fmt.Errorf("resolve MSI mock configuration: %w", err)
	}
	value, err := cfg.GetByPath("miMockPrincipalId")
	if err != nil {
		return "", fmt.Errorf("resolve miMockPrincipalId: %w", err)
	}
	principal, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("miMockPrincipalId is not a string")
	}
	return principal, nil
}

// testUserClientID returns the value of AZURE_CLIENT_ID environment variable
func testUserClientID() string {
	// can't use gomega in this method since it is used outside of It()
	return os.Getenv("AZURE_CLIENT_ID")
}

// tenantID returns the value of AZURE_TENANT_ID environment variable
func tenantID() string {
	// can't use gomega in this method since it is used outside of It()
	return os.Getenv("AZURE_TENANT_ID")
}

// pullSecretPath returns the value of ARO_HCP_QE_PULL_SECRET_PATH environment variable
// If not set, defaults to /var/run/aro-hcp-qe-pull-secret
func pullSecretPath() string {
	path := os.Getenv("ARO_HCP_QE_PULL_SECRET_PATH")
	if path == "" {
		return "/var/run/aro-hcp-qe-pull-secret"
	}
	return path
}

// frontendAddress returns the value of FRONTEND_ADDRESS environment variable
func frontendAddress() string {
	address := os.Getenv("FRONTEND_ADDRESS")
	if address == "" {
		return "http://localhost:8443"
	}
	return address
}

// adminAPIAddress returns the value of ADMIN_API_ADDRESS environment variable
func adminAPIAddress() string {
	address := os.Getenv("ADMIN_API_ADDRESS")
	if address == "" {
		return "http://localhost:8444"
	}
	return address
}

// resourceManagerEndpoint returns the value of RESOURCE_MANAGER_ENDPOINT environment variable.
// When set, it overrides the Azure Resource Manager endpoint used by HCP SDK clients,
// allowing tests to target canary regions (e.g. https://eastus2euap.management.azure.com).
func resourceManagerEndpoint() string {
	return os.Getenv("RESOURCE_MANAGER_ENDPOINT")
}

// skipCertVerification returns the value of SKIP_CERT_VERIFICATION environment variable
func skipCertVerification() bool {
	b, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("SKIP_CERT_VERIFICATION")))
	if err != nil {
		return false
	}
	return b
}

// IsDevelopmentEnvironment indicates when this environment is development.  This controls client endpoints and disables security
// when set to development.
func IsDevelopmentEnvironment() bool {
	return strings.ToLower(os.Getenv("AROHCP_ENV")) == "development"
}

// IsProdDeployEnvironment reports whether this run targets the production
// deployment environment, as published by slot acquisition in
// leaseenv.RuntimeDeployEnvironment (ARO_HCP_DEPLOY_ENV).
//
// It is for specs that must not execute outside production even when the suite
// selects them, and is deliberately conservative: an unset, blank or unexpected
// value reports false, so a run that cannot prove it is production is treated
// as not production. Whitespace is trimmed and case folded, matching how
// IsDevelopmentEnvironment and slot acquisition read their environment values.
//
// This trusts the configured value; it does not independently verify which RP
// endpoint the run actually targets.
func IsProdDeployEnvironment() bool {
	return strings.ToLower(strings.TrimSpace(os.Getenv(leaseenv.RuntimeDeployEnvironment))) == "prod"
}

// Must is a generic function that takes a value of type T and an error.
// If the error is not nil, it panics with the error.
// Otherwise, it returns the value of type T.
func Must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// SuffixName returns a name given a base ("deployment-5") and a suffix ("deploy")
// It will first attempt to join them with a dash. If the resulting name is longer
// than a valid pod name, it will truncate the base name and add an 8-character hash
// of the [base]-[suffix] string.
func SuffixName(base, suffix string, maxLen int) string {
	name := fmt.Sprintf("%s-%s", base, suffix)
	if len(name) > maxLen {
		prefix := base[0:min(len(base), maxLen-9)]
		// Calculate hash on initial base-suffix string
		name = fmt.Sprintf("%s-%s", prefix, hash(name))
	}
	return name
}

// hash calculates the hexadecimal representation (8-chars)
// of the hash of the passed in string using the FNV-a algorithm
func hash(s string) string {
	hash := fnv.New32a()
	hash.Write([]byte(s))
	intHash := hash.Sum32()
	result := fmt.Sprintf("%08x", intHash)
	return result
}

// AnnotatedLocation can be used to provide more informative source code
// locations by passing the result as additional parameter to a
// BeforeEach/AfterEach/DeferCleanup/It/etc.
func AnnotatedLocation(annotation string) types.CodeLocation {
	return AnnotatedLocationWithOffset(annotation, 1)
}

// AnnotatedLocationWithOffset skips additional call stack levels. With 0 as offset
// it is identical to [AnnotatedLocation].
func AnnotatedLocationWithOffset(annotation string, offset int) types.CodeLocation {
	codeLocation := types.NewCodeLocation(offset + 1)
	codeLocation.FileName = path.Base(codeLocation.FileName)
	codeLocation = types.NewCustomCodeLocation(annotation + " | " + codeLocation.String())
	return codeLocation
}
