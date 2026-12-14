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

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/topology"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const deleteSubscription = "00000000-0000-0000-0000-00000000d313"

// fakeARMEndpoint is a reserved domain: the tests depend on - and name - no real
// endpoint, and the fake transport serves every request regardless of host.
const fakeARMEndpoint = "https://example.com"

const (
	// "defaultApiVersion" spelled exactly as the SDK's case-sensitive unmarshalling
	// requires, and older than the newest listed version: the expectations prove
	// default preference, not the fallback the no-default provider below exercises.
	cosmosProviderBody = `{"resourceTypes":[{"resourceType":"databaseAccounts","apiVersions":["2021-04-15","2023-11-15","2024-11-15","2025-05-15"],"defaultApiVersion":"2024-11-15"}]}`
	// this provider lists no default, so the newest version must be picked
	eventGridProviderBody = `{"resourceTypes":[{"resourceType":"namespaces","apiVersions":["2023-06-01-preview","2025-02-15"]}]}`
)

// deleteAllowlist holds normalized (lower-case) keys, the shape failedResourceTypesToDelete produces.
var deleteAllowlist = map[string]bool{"microsoft.documentdb/databaseaccounts": true, "microsoft.eventgrid/namespaces": true}

// failedCreateAt builds a failed Create with the target ID given verbatim, as ARM reports it.
func failedCreateAt(resourceType, name, id, state string) FailedOperation {
	return FailedOperation{Operation: Operation{
		OperationType:     "Create",
		ProvisioningState: state,
		Resource: &Resource{
			SubscriptionID: deleteSubscription,
			ResourceGroup:  "rg",
			ResourceType:   resourceType,
			Name:           name,
			ID:             id,
		},
	}}
}

func failedCreateOf(resourceType, name, state string) FailedOperation {
	return failedCreateAt(resourceType, name,
		fmt.Sprintf("/subscriptions/%s/resourceGroups/rg/providers/%s/%s", deleteSubscription, resourceType, name), state)
}

func TestDeletableFailedCreates(t *testing.T) {
	cosmos := failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed")
	for _, testCase := range []struct {
		name      string
		failed    []FailedOperation
		allowlist map[string]bool
		expected  []string
	}{
		{
			name:      "an allowlisted failed create is selected",
			failed:    []FailedOperation{cosmos},
			allowlist: deleteAllowlist,
			expected:  []string{"account"},
		},
		{
			name: "a type outside the allowlist is left alone",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Failed", Resource: &Resource{SubscriptionID: deleteSubscription, ResourceGroup: "rg", ResourceType: "Microsoft.KeyVault/vaults", Name: "vault"}}},
			},
			allowlist: deleteAllowlist,
		},
		{
			name: "operations other than creates are left alone",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "Read", ProvisioningState: "Failed", Resource: cosmos.Operation.Resource}},
				{Operation: Operation{OperationType: "Delete", ProvisioningState: "Failed", Resource: cosmos.Operation.Resource}},
			},
			allowlist: deleteAllowlist,
		},
		{
			name: "operations that did not end Failed are left alone",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Succeeded", Resource: cosmos.Operation.Resource}},
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Canceled", Resource: cosmos.Operation.Resource}},
			},
			allowlist: deleteAllowlist,
		},
		{
			name: "matching is case-insensitive, like ARM reports it",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "create", ProvisioningState: "failed", Resource: cosmos.Operation.Resource}},
			},
			allowlist: deleteAllowlist,
			expected:  []string{"account"},
		},
		{
			name: "an allowlist entry in any case selects its type",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Failed", Resource: cosmos.Operation.Resource}},
			},
			allowlist: map[string]bool{"microsoft.documentdb/databaseaccounts": true},
			expected:  []string{"account"},
		},
		{
			name: "child resources are not addressable, even when their type is listed",
			failed: []FailedOperation{
				failedCreateAt("Microsoft.DocumentDB/databaseAccounts/sqlDatabases", "db",
					"/subscriptions/"+deleteSubscription+"/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/account/sqlDatabases/db", "Failed"),
			},
			allowlist: map[string]bool{"microsoft.documentdb/databaseaccounts": true, "microsoft.documentdb/databaseaccounts/sqldatabases": true},
		},
		{
			name: "extension resources scoped under another resource are not addressable, even when their type is listed",
			failed: []FailedOperation{
				// parsed type looks top-level, but the ID carries the DNS zone's scope
				failedCreateAt("Microsoft.PolicyInsights/remediations", "rem",
					"/subscriptions/"+deleteSubscription+"/resourceGroups/rg/providers/Microsoft.Network/dnsZones/zone1/providers/Microsoft.PolicyInsights/remediations/rem", "Failed"),
			},
			allowlist: map[string]bool{"microsoft.policyinsights/remediations": true},
		},
		{
			name: "the same resource surfacing twice is deleted once",
			failed: []FailedOperation{
				cosmos,
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Failed", Resource: cosmos.Operation.Resource}},
			},
			allowlist: deleteAllowlist,
			expected:  []string{"account"},
		},
		{
			name: "operations without a fully-qualified resource are left alone",
			failed: []FailedOperation{
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Failed"}},
				{Operation: Operation{OperationType: "Create", ProvisioningState: "Failed", Resource: &Resource{SubscriptionID: deleteSubscription, ResourceType: "Microsoft.DocumentDB/databaseAccounts", Name: "account"}}},
			},
			allowlist: deleteAllowlist,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var names []string
			for _, f := range deletableFailedCreates(testCase.failed, testCase.allowlist) {
				names = append(names, f.Operation.Resource.Name)
			}
			assert.Equal(t, testCase.expected, names)
		})
	}
}

func TestConfigurationFor(t *testing.T) {
	base := configtypes.Configuration{"k": "base"}
	stamp := configtypes.Configuration{"k": "stamp"}
	stampID, err := graph.NewStamp("mgmt-1")
	require.NoError(t, err)

	assert.Equal(t, base, configurationFor(graph.Identifier{}, &PipelineRunOptions{BaseRunOptions: BaseRunOptions{Configuration: base}}), "unstamped nodes read the base configuration")
	assert.Equal(t, stamp, configurationFor(graph.Identifier{Stamp: stampID}, &PipelineRunOptions{BaseRunOptions: BaseRunOptions{Configuration: base}, StampConfigs: map[graph.Stamp]configtypes.Configuration{stampID: stamp}}), "stamped nodes read their stamp's configuration")
	assert.Equal(t, base, configurationFor(graph.Identifier{Stamp: stampID}, &PipelineRunOptions{BaseRunOptions: BaseRunOptions{Configuration: base}}), "a stamp without a configuration falls back to the base")
}

func TestFailedResourceTypesToDelete(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		cfg      configtypes.Configuration
		expected map[string]bool
	}{
		{
			name: "a nil configuration disables the mechanism",
			cfg:  nil,
		},
		{
			name: "an absent key disables the mechanism",
			cfg:  configtypes.Configuration{},
		},
		{
			name:     "listed types are returned",
			cfg:      configtypes.Configuration{"deleteFailedArmResourcesOnRetry": []any{"Microsoft.DocumentDB/databaseAccounts"}},
			expected: map[string]bool{"microsoft.documentdb/databaseaccounts": true},
		},
		{
			name:     "values that are not resource types are skipped",
			cfg:      configtypes.Configuration{"deleteFailedArmResourcesOnRetry": []any{"Microsoft.DocumentDB/databaseAccounts", "", 42}},
			expected: map[string]bool{"microsoft.documentdb/databaseaccounts": true},
		},
		{
			name: "a value of the wrong shape disables the mechanism",
			cfg:  configtypes.Configuration{"deleteFailedArmResourcesOnRetry": "Microsoft.DocumentDB/databaseAccounts"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, failedResourceTypesToDelete(testCase.cfg))
		})
	}
}

func TestDeleteFailedARMResourcesBeforeRetryGates(t *testing.T) {
	armStep := &types.ARMStep{StepMeta: types.StepMeta{Name: "infra"}}
	shellStep := &types.ShellStep{StepMeta: types.StepMeta{Name: "shell"}}
	allowlistCfg := configtypes.Configuration{"deleteFailedArmResourcesOnRetry": []any{"Microsoft.DocumentDB/databaseAccounts"}}
	deletable := []Operation{failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed").Operation}
	nothingDeletable := []Operation{failedCreateOf("Microsoft.KeyVault/vaults", "vault", "Failed").Operation}

	for _, testCase := range []struct {
		name        string
		step        types.Step
		cfg         configtypes.Configuration
		ops         []Operation
		nilDetails  bool
		expectFetch bool
	}{
		{
			name: "a step that is not an ARM deployment never fetches operations",
			step: shellStep,
			cfg:  allowlistCfg,
			ops:  deletable,
		},
		{
			name: "an empty allowlist never fetches operations",
			step: armStep,
			cfg:  configtypes.Configuration{},
			ops:  deletable,
		},
		{
			name:       "a step without execution details has nothing to act on",
			step:       armStep,
			cfg:        allowlistCfg,
			ops:        deletable,
			nilDetails: true,
		},
		{
			name:        "operations with nothing deletable stop before creating clients",
			step:        armStep,
			cfg:         allowlistCfg,
			ops:         nothingDeletable,
			expectFetch: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fetched := false
			var details DetailsProducer = func(_ context.Context) (*ExecutionDetails, error) {
				fetched = true
				return &ExecutionDetails{ARM: &ARMExecutionDetails{Operations: testCase.ops}}, nil
			}
			if testCase.nilDetails {
				details = nil
			}
			logger := funcr.New(func(_, _ string) {}, funcr.Options{})
			// No ARM client may be created past the gates tested here: the only
			// remaining paths would reach out with the developer's real credentials.
			deleteFailedARMResourcesBeforeRetry(t.Context(), logger, testCase.step, details, graph.Identifier{}, &PipelineRunOptions{BaseRunOptions: BaseRunOptions{Configuration: testCase.cfg}})
			assert.Equal(t, testCase.expectFetch, fetched)
		})
	}
}

// TestExhaustedRetryBudgetSkipsDeletion covers the retry loop's final attempt: with
// the budget spent, the loop must exit without running the deletion phase - nothing
// re-submits after the final attempt, so deletion would destroy without recreating.
func TestExhaustedRetryBudgetSkipsDeletion(t *testing.T) {
	pipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
		ResourceGroups: []*types.ResourceGroup{
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg",
					ResourceGroup: "resourceGroup",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ARMStep{
						StepMeta: types.StepMeta{
							Name: "infra",
							AutomatedRetry: &types.AutomatedRetry{
								ErrorContainsAny:       []string{"synthetic failure"},
								MaximumRetryCount:      2,
								DurationBetweenRetries: "1ms",
							},
						},
					},
				},
			},
		},
	}
	executionGraph, err := graph.ForPipeline(&topology.Service{ServiceGroup: "Microsoft.Azure.ARO.HCP.Test"}, pipeline)
	require.NoError(t, err)
	require.Len(t, executionGraph.Nodes, 1, "the pipeline must produce exactly one node")
	node := executionGraph.Nodes[0].Identifier

	attempts := 0
	fetches := 0
	var executor Executor = func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		attempts++
		return nil, func(_ context.Context) (*ExecutionDetails, error) {
			fetches++
			// Nothing deletable: no ARM client is created, no real credentials reached.
			return &ExecutionDetails{ARM: &ARMExecutionDetails{Operations: []Operation{
				failedCreateOf("Microsoft.KeyVault/vaults", "vault", "Failed").Operation,
			}}}, nil
		}, fmt.Errorf("synthetic failure")
	}

	options := &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			Configuration: configtypes.Configuration{"deleteFailedArmResourcesOnRetry": []any{"Microsoft.DocumentDB/databaseAccounts"}},
		},
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) { return "test", nil },
		TopoDirLookupFunc:     func(_ string) (string, error) { return ".", nil },
	}
	_, runCount, err := executeNode(logr.Discard(), executor, executionGraph, node, t.Context(), options, NewExecutionState())

	require.Error(t, err, "the step must still fail after its retry budget is spent")
	assert.Equal(t, 2, attempts, "every allowed attempt must run")
	assert.Equal(t, 2, runCount, "the run count must reflect both attempts")
	assert.Equal(t, 1, fetches, "the failed attempt's operations must be fetched only before a retry that actually re-submits")
}

// TestUnparsableRetryDurationSkipsDeletion: an unparsable durationBetweenRetries (the
// schema only requires a string) must fail the step before the deletion phase runs -
// the parse error aborts the loop, so nothing recreates what a deletion destroyed.
func TestUnparsableRetryDurationSkipsDeletion(t *testing.T) {
	pipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
		ResourceGroups: []*types.ResourceGroup{
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg",
					ResourceGroup: "resourceGroup",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ARMStep{
						StepMeta: types.StepMeta{
							Name: "infra",
							AutomatedRetry: &types.AutomatedRetry{
								ErrorContainsAny:       []string{"synthetic failure"},
								MaximumRetryCount:      2,
								DurationBetweenRetries: "not a duration",
							},
						},
					},
				},
			},
		},
	}
	executionGraph, err := graph.ForPipeline(&topology.Service{ServiceGroup: "Microsoft.Azure.ARO.HCP.Test"}, pipeline)
	require.NoError(t, err)
	require.Len(t, executionGraph.Nodes, 1, "the pipeline must produce exactly one node")
	node := executionGraph.Nodes[0].Identifier

	attempts := 0
	fetches := 0
	var executor Executor = func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		attempts++
		return nil, func(_ context.Context) (*ExecutionDetails, error) {
			fetches++
			// Nothing deletable: no ARM client is created, no real credentials reached.
			return &ExecutionDetails{ARM: &ARMExecutionDetails{Operations: []Operation{
				failedCreateOf("Microsoft.KeyVault/vaults", "vault", "Failed").Operation,
			}}}, nil
		}, fmt.Errorf("synthetic failure")
	}

	options := &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			Configuration: configtypes.Configuration{"deleteFailedArmResourcesOnRetry": []any{"Microsoft.DocumentDB/databaseAccounts"}},
		},
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) { return "test", nil },
		TopoDirLookupFunc:     func(_ string) (string, error) { return ".", nil },
	}
	_, _, err = executeNode(logr.Discard(), executor, executionGraph, node, t.Context(), options, NewExecutionState())

	require.Error(t, err, "the unparsable wait must fail the step")
	assert.ErrorContains(t, err, "failed to parse duration between retries", "the failure must name the misconfigured wait")
	assert.Equal(t, 1, attempts, "the parse error must abort the loop after the first attempt")
	assert.Equal(t, 0, fetches, "the failed attempt's operations must not be fetched: the step fails before the deletion phase")
}

// deletionServer fakes the ARM surface the deletion needs and records every request.
type deletionServer struct {
	// providerResponses maps a provider namespace to its GET response; a namespace
	// missing from the map answers with a 500 naming the subscription.
	providerResponses map[string]string
	// liveResponses maps a resource name to its GET response; a name missing from the
	// map answers with a 404.
	liveResponses map[string]deletionServerResponse
	// failDeletes makes every delete's operation poll fail.
	failDeletes bool

	mu       sync.Mutex
	requests []string
}

type deletionServerResponse struct {
	status int
	body   string
}

func (s *deletionServer) transport() *fakeTransport {
	return &fakeTransport{interceptor: func(request *http.Request) (*http.Response, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, request.Method+" "+request.URL.String())
		respond := func(status int, body string, header map[string]string) *http.Response {
			h := http.Header{"Content-Type": []string{"application/json"}}
			for k, v := range header {
				h.Set(k, v)
			}
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: request}
		}
		switch {
		case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/async/"):
			if s.failDeletes {
				return respond(http.StatusInternalServerError, `{"error":{"code":"Internal error","message":"synthetic delete failure"}}`, nil), nil
			}
			return respond(http.StatusOK, `{"status":"Succeeded"}`, nil), nil
		case request.Method == http.MethodGet && providerNamespaceOf(request.URL.Path) != "":
			body, ok := s.providerResponses[providerNamespaceOf(request.URL.Path)]
			if !ok {
				return respond(http.StatusInternalServerError, `{"error":{"code":"Internal error","message":"synthetic denial for /subscriptions/`+deleteSubscription+`/providers"}}`, nil), nil
			}
			return respond(http.StatusOK, body, nil), nil
		case request.Method == http.MethodDelete:
			return respond(http.StatusOK, "{}", map[string]string{"Azure-AsyncOperation": fakeARMEndpoint + "/async/" + path.Base(request.URL.Path)}), nil
		case request.Method == http.MethodGet:
			live, ok := s.liveResponses[path.Base(request.URL.Path)]
			if !ok {
				return respond(http.StatusNotFound, `{"error":{"code":"NotFound"}}`, nil), nil
			}
			return respond(live.status, live.body, nil), nil
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", request.Method, request.URL.Path)
		}
	}}
}

// providerNamespaceOf returns the namespace of a subscription-scoped provider lookup
// (/subscriptions/{id}/providers/{namespace}), or "" for any other path.
func providerNamespaceOf(p string) string {
	if strings.Contains(p, "/resourceGroups/") {
		return ""
	}
	segments := strings.Split(strings.Trim(p, "/"), "/")
	if len(segments) == 4 && segments[0] == "subscriptions" && segments[2] == "providers" {
		return segments[3]
	}
	return ""
}

func (s *deletionServer) deleters(t *testing.T) *armResourceDeleters {
	t.Helper()
	opts := &azcorearm.ClientOptions{ClientOptions: azcore.ClientOptions{
		// the clients point at the reserved fake endpoint, never at Azure's
		Cloud: cloud.Configuration{Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
			cloud.ResourceManager: {Endpoint: fakeARMEndpoint, Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience},
		}},
		Transport: s.transport(),
		Retry:     policy.RetryOptions{MaxRetries: -1},
	}}
	return &armResourceDeleters{cred: &fakeCredential{}, opts: opts, clients: map[string]*armResourceClient{}}
}

func (s *deletionServer) deleteRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deletes []string
	for _, request := range s.requests {
		if method, _, found := strings.Cut(request, " "); found && method == http.MethodDelete {
			deletes = append(deletes, request)
		}
	}
	return deletes
}

func TestDeleteFailedResources(t *testing.T) {
	failedLive := deletionServerResponse{http.StatusOK, `{"properties":{"provisioningState":"Failed"}}`}
	for _, testCase := range []struct {
		name              string
		providerResponses map[string]string
		liveResponses     map[string]deletionServerResponse
		failDeletes       bool
		candidates        []FailedOperation
		expectDeletes     []string
		expectLogs        []string
		expectNoLogs      []string
	}{
		{
			name:              "a resource that still reports Failed is deleted with the provider's default API version",
			providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody},
			liveResponses:     map[string]deletionServerResponse{"account": failedLive},
			candidates:        []FailedOperation{failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed")},
			expectDeletes:     []string{"DELETE " + fakeARMEndpoint + "/subscriptions/" + deleteSubscription + "/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/account?api-version=2024-11-15"},
			expectLogs:        []string{"Deleted the failed resource the retry would otherwise land on."},
		},
		{
			name:              "a resource that no longer reports Failed is left in place",
			providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody},
			liveResponses:     map[string]deletionServerResponse{"account": {http.StatusOK, `{"properties":{"provisioningState":"Succeeded"}}`}},
			candidates:        []FailedOperation{failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed")},
			expectLogs:        []string{"Failed resource no longer reports Failed; leaving it in place."},
		},
		{
			name:              "a resource that no longer exists is skipped quietly",
			providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody},
			candidates:        []FailedOperation{failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed")},
			expectLogs:        []string{"Failed resource no longer exists; nothing to delete before the retry."},
		},
		{
			name: "a provider lookup failure is logged and the other resources are still processed",
			providerResponses: map[string]string{
				// DocumentDB answers with the 500 naming the subscription;
				// EventGrid answers normally and lists no default API version.
				"Microsoft.EventGrid": eventGridProviderBody,
			},
			liveResponses: map[string]deletionServerResponse{
				"account":   failedLive,
				"namespace": failedLive,
			},
			candidates: []FailedOperation{
				failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed"),
				failedCreateOf("Microsoft.EventGrid/namespaces", "namespace", "Failed"),
			},
			expectDeletes: []string{"DELETE " + fakeARMEndpoint + "/subscriptions/" + deleteSubscription + "/resourceGroups/rg/providers/Microsoft.EventGrid/namespaces/namespace?api-version=2025-02-15"},
			expectLogs:    []string{"Could not resolve an API version to delete a failed resource", "Deleted the failed resource the retry would otherwise land on."},
			expectNoLogs:  []string{deleteSubscription},
		},
		{
			name:              "a deletion that does not complete is logged and the retry still runs",
			providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody},
			liveResponses:     map[string]deletionServerResponse{"account": failedLive},
			failDeletes:       true,
			candidates:        []FailedOperation{failedCreateOf("Microsoft.DocumentDB/databaseAccounts", "account", "Failed")},
			expectDeletes:     []string{"DELETE " + fakeARMEndpoint + "/subscriptions/" + deleteSubscription + "/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/account?api-version=2024-11-15"},
			expectLogs:        []string{"Deleting a failed resource did not complete"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs strings.Builder
				logger := funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{Verbosity: 10})
				server := &deletionServer{
					providerResponses: testCase.providerResponses,
					liveResponses:     testCase.liveResponses,
					failDeletes:       testCase.failDeletes,
				}

				deleteFailedResources(t.Context(), logger, testCase.candidates, server.deleters(t))

				assert.Equal(t, testCase.expectDeletes, server.deleteRequests())
				for _, expected := range testCase.expectLogs {
					assert.Contains(t, logs.String(), expected)
				}
				for _, forbidden := range testCase.expectNoLogs {
					assert.NotContains(t, logs.String(), forbidden, "logs must not name the subscription")
				}
			})
		})
	}
}

func TestAPIVersionFor(t *testing.T) {
	t.Run("the provider lookup is cached per type", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &deletionServer{providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody}}
			client, err := server.deleters(t).forSubscription(deleteSubscription)
			require.NoError(t, err)

			for range 2 {
				version, err := client.apiVersionFor(t.Context(), "Microsoft.DocumentDB/databaseAccounts")
				require.NoError(t, err)
				assert.Equal(t, "2024-11-15", version)
			}
			assert.Len(t, server.providerLookups(), 1, "the provider lookup must be cached")
		})
	})
	t.Run("a type the provider does not list has no version", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server := &deletionServer{providerResponses: map[string]string{"Microsoft.DocumentDB": cosmosProviderBody}}
			client, err := server.deleters(t).forSubscription(deleteSubscription)
			require.NoError(t, err)

			_, err = client.apiVersionFor(t.Context(), "Microsoft.DocumentDB/mongodbDatabases")
			assert.ErrorContains(t, err, "lists no API version")
			_, err = client.apiVersionFor(t.Context(), "Microsoft.DocumentDB")
			assert.ErrorContains(t, err, "has no provider namespace")
		})
	})
}

func (s *deletionServer) providerLookups() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lookups []string
	for _, request := range s.requests {
		withoutQuery, _, _ := strings.Cut(request, "?")
		if method, rest, found := strings.Cut(withoutQuery, " "); found && method == http.MethodGet && strings.HasSuffix(rest, "/providers/Microsoft.DocumentDB") {
			lookups = append(lookups, rest)
		}
	}
	return lookups
}
