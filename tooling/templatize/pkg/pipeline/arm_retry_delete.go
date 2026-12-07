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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/utils/ptr"

	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/cmdutils"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/azclient"
)

// armRetryDeleteTimeout bounds the whole deletion phase between a failed attempt and its
// retry, so a stuck deletion cannot consume the step's remaining deadline. The configured
// wait between retries runs afterwards, as it would without this mechanism.
const armRetryDeleteTimeout = 10 * time.Minute

// deleteFailedARMResourcesOnRetryConfigPath names the configuration key holding the
// resource types whose terminally-failed creations may be deleted before an ARM step's
// retry re-submits its deployment. An absent or empty list leaves the mechanism off.
const deleteFailedARMResourcesOnRetryConfigPath = "deleteFailedArmResourcesOnRetry"

// deleteFailedARMResourcesBeforeRetry deletes the terminally-failed resources that the
// failed attempt of an ARM step created, before automatedRetry re-submits the deployment.
//
// Why: some resource providers reject same-name re-creation while a failed instance
// exists. Cosmos DB databaseAccounts answer the re-PUT of an account whose previous
// create failed with a BadRequest demanding deletion first, so re-submitting the
// deployment alone can never recover such a step (ARO-30635); EventGrid namespaces, by
// contrast, accept the re-PUT and need nothing deleted. Deleting the failed instance
// first lets the retry recreate it.
//
// Only resources the failed attempt's own Create operations left in terminal Failed
// state are eligible, and only when their type is listed under
// deleteFailedArmResourcesOnRetry in the run's configuration - the operator's judgment
// that deleting a failed creation of that type is safe for the environment. Each
// resource is re-checked live before deletion and left in place unless it still exists
// and still reports Failed. Deletion is best-effort: every failure is logged and the
// retry still runs, exactly as it would without this mechanism.
func deleteFailedARMResourcesBeforeRetry(ctx context.Context, logger logr.Logger, step types.Step, details DetailsProducer, node graph.Identifier, options *PipelineRunOptions) {
	if _, ok := step.(*types.ARMStep); !ok {
		return
	}
	allowlist := failedResourceTypesToDelete(configurationFor(node, options))
	if len(allowlist) == 0 {
		return
	}
	if details == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, armRetryDeleteTimeout)
	defer cancel()

	// The producer closes over the failed attempt's deployment, so this fetches that
	// attempt's operations, not a later attempt's. A fetch that fails partway can still
	// name the resources worth deleting.
	executionDetails, err := details(ctx)
	if err != nil {
		logger.V(1).Info("Fetching the failed attempt's operations for deletion had errors.", responseErrorFields(err)...)
	}
	if executionDetails == nil || executionDetails.ARM == nil {
		return
	}
	candidates := deletableFailedCreates(FailedOperations(executionDetails.ARM.Operations), allowlist)
	if len(candidates) == 0 {
		return
	}

	deleters, err := newArmResourceDeleters()
	if err != nil {
		logger.Error(err, "Could not create ARM clients to delete failed resources; the retry will re-submit the deployment anyway.")
		return
	}
	deleteFailedResources(ctx, logger, candidates, deleters)
}

// configurationFor returns the configuration the step itself ran with: stamped steps read
// their stamp's overlay, everything else the run's base configuration.
func configurationFor(node graph.Identifier, options *PipelineRunOptions) configtypes.Configuration {
	if node.Stamp.IsSet() {
		if cfg, ok := options.StampConfigs[node.Stamp]; ok {
			return cfg
		}
	}
	return options.Configuration
}

// failedResourceTypesToDelete reads the deleteFailedArmResourcesOnRetry allowlist from
// the configuration. Values that are not a list of resource types are ignored, leaving
// the mechanism off, so a malformed key cannot enable deletion. Keys are normalized to
// lower case: ARM reports canonical casing, and a config entry that differs in case
// should select its type rather than silently disable the mechanism.
func failedResourceTypesToDelete(cfg configtypes.Configuration) map[string]bool {
	if cfg == nil {
		return nil
	}
	raw, err := cfg.GetByPath(deleteFailedARMResourcesOnRetryConfigPath)
	if err != nil {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	allowlist := map[string]bool{}
	for _, item := range items {
		if resourceType, ok := item.(string); ok && resourceType != "" {
			allowlist[strings.ToLower(resourceType)] = true
		}
	}
	return allowlist
}

// deletableFailedCreates selects the failed operations whose resource a retry should
// delete first: Create operations on allowlisted resource types that ended in terminal
// Failed state. Updates of pre-existing resources also surface as Create operations, so
// the allowlist carries the operator's judgment that a failed Create of the listed types
// may be deleted; the live re-check before deletion is the final gate. Only top-level
// resources (a provider/type pair inside a resource group) are addressable: parsing a
// child resource's ID drops its parents' names, so its ID cannot be rendered again, and
// subscription-scoped creations are not part of this mechanism either.
func deletableFailedCreates(failed []FailedOperation, allowlist map[string]bool) []FailedOperation {
	var out []FailedOperation
	seen := map[string]bool{}
	for _, f := range failed {
		op := f.Operation
		if op.Resource == nil {
			continue
		}
		res := *op.Resource
		if res.SubscriptionID == "" || res.ResourceGroup == "" || res.Name == "" {
			continue
		}
		// exactly one separator: a provider namespace and a type, no child resources
		if strings.Count(res.ResourceType, "/") != 1 {
			continue
		}
		if !allowlist[strings.ToLower(res.ResourceType)] {
			continue
		}
		if !strings.EqualFold(op.OperationType, string(armresources.ProvisioningOperationCreate)) {
			continue
		}
		if !strings.EqualFold(op.ProvisioningState, string(armresources.ProvisioningStateFailed)) {
			continue
		}
		// nested deployments can surface the same resource more than once
		id := resourceIDFor(res)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, f)
	}
	return out
}

// resourceIDFor renders the fully-qualified ARM resource ID of a failed operation's
// target. Correct for top-level resources only - the shape deletableFailedCreates
// selects - because a child resource's parsed type drops its parents' names. Never
// logged: it names the subscription.
func resourceIDFor(res Resource) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/%s/%s", res.SubscriptionID, res.ResourceGroup, res.ResourceType, res.Name)
}

// deleteFailedResources deletes each candidate after re-checking it live. A resource that
// another process already deleted or repaired is left alone; a deletion that fails to
// start or complete is logged and does not stop the others - the retry re-submits the
// deployment regardless, and its outcome bounds the cost of a deletion that did not help.
func deleteFailedResources(ctx context.Context, logger logr.Logger, candidates []FailedOperation, deleters *armResourceDeleters) {
	known := []string{}
	for _, f := range candidates {
		known = withSubscriptionID(known, f.Operation.Resource.SubscriptionID)
	}
	for _, f := range candidates {
		op := f.Operation
		res := *op.Resource
		id := resourceIDFor(res)
		values := []any{"resourceType", res.ResourceType, "resourceName", res.Name, "resourceGroup", res.ResourceGroup}
		client, err := deleters.forSubscription(res.SubscriptionID)
		if err != nil {
			logger.Error(redactSubscriptionError(err, known), "Could not create an ARM client to delete a failed resource; the retry will re-submit the deployment anyway.", values...)
			continue
		}
		apiVersion, err := client.apiVersionFor(ctx, res.ResourceType)
		if err != nil {
			logger.Error(redactSubscriptionError(err, known), "Could not resolve an API version to delete a failed resource; the retry will re-submit the deployment anyway.", values...)
			continue
		}
		live, err := client.getProvisioningState(ctx, id, apiVersion)
		if err != nil {
			logger.Error(redactSubscriptionError(err, known), "Could not check a failed resource before deleting it; leaving it in place.", values...)
			continue
		}
		if !live.exists {
			logger.Info("Failed resource no longer exists; nothing to delete before the retry.", values...)
			continue
		}
		if !strings.EqualFold(live.provisioningState, string(armresources.ProvisioningStateFailed)) {
			logger.Info("Failed resource no longer reports Failed; leaving it in place.", append(values, "provisioningState", live.provisioningState)...)
			continue
		}
		poller, err := client.resources.BeginDeleteByID(ctx, id, apiVersion, nil)
		if err != nil {
			logger.Error(redactSubscriptionError(err, known), "Could not start deleting a failed resource; the retry will re-submit the deployment anyway.", values...)
			continue
		}
		if _, err := poller.PollUntilDone(ctx, nil); err != nil {
			logger.Error(redactSubscriptionError(err, known), "Deleting a failed resource did not complete; the retry will re-submit the deployment anyway.", values...)
			continue
		}
		logger.Info("Deleted the failed resource the retry would otherwise land on.", values...)
	}
}

// armResourceDeleters provides generic-resource clients per subscription, sharing one
// credential: a nested deployment can name resources in a subscription other than the
// step's own.
type armResourceDeleters struct {
	cred azcore.TokenCredential
	opts *azcorearm.ClientOptions

	mu      sync.Mutex
	clients map[string]*armResourceClient
}

// newArmResourceDeleters builds the deleters with the run's Azure CLI credentials, the
// same source every other client in this package uses.
func newArmResourceDeleters() (*armResourceDeleters, error) {
	cred, err := cmdutils.GetAzureTokenCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to get credentials: %w", err)
	}
	opts := &azcorearm.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			PerCallPolicies: []policy.Policy{
				azclient.NewLROPollerRetryPolicy(&azclient.LROPollerRetryPolicyOptions{RetryDeploymentGETs: true}),
			},
		},
	}
	return &armResourceDeleters{cred: cred, opts: opts, clients: map[string]*armResourceClient{}}, nil
}

// forSubscription returns the cached client for a subscription, creating it on first use.
func (d *armResourceDeleters) forSubscription(subscriptionID string) (*armResourceClient, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.clients[subscriptionID]; ok {
		return c, nil
	}
	resources, err := armresources.NewClient(subscriptionID, d.cred, d.opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create resources client: %w", err)
	}
	providers, err := armresources.NewProvidersClient(subscriptionID, d.cred, d.opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create providers client: %w", err)
	}
	c := &armResourceClient{resources: resources, providers: providers, apiVersions: map[string]string{}}
	d.clients[subscriptionID] = c
	return c, nil
}

// armResourceClient deletes arbitrary resources by ID. Generic ARM calls need the target
// type's API version, which is resolved through the provider and cached per type.
type armResourceClient struct {
	resources *armresources.Client
	providers *armresources.ProvidersClient

	mu          sync.Mutex
	apiVersions map[string]string
}

// apiVersionFor resolves an API version for a fully-qualified resource type, preferring
// the provider's default and falling back to the newest version the provider lists.
func (c *armResourceClient) apiVersionFor(ctx context.Context, resourceType string) (string, error) {
	c.mu.Lock()
	cached, ok := c.apiVersions[resourceType]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	namespace, typeName, found := strings.Cut(resourceType, "/")
	if !found {
		return "", fmt.Errorf("resource type %q has no provider namespace", resourceType)
	}
	provider, err := c.providers.Get(ctx, namespace, nil)
	if err != nil {
		return "", fmt.Errorf("failed to look up provider %s: %w", namespace, err)
	}
	version := ""
	for _, t := range provider.ResourceTypes {
		if t == nil || t.ResourceType == nil || !strings.EqualFold(*t.ResourceType, typeName) {
			continue
		}
		if v := ptr.Deref(t.DefaultAPIVersion, ""); v != "" {
			version = v
			break
		}
		if versions := t.APIVersions; len(versions) > 0 {
			newest := slices.MaxFunc(versions, func(a, b *string) int { return strings.Compare(ptr.Deref(a, ""), ptr.Deref(b, "")) })
			version = ptr.Deref(newest, "")
		}
		break
	}
	if version == "" {
		return "", fmt.Errorf("provider %s lists no API version for %s", namespace, typeName)
	}
	c.mu.Lock()
	c.apiVersions[resourceType] = version
	c.mu.Unlock()
	return version, nil
}

// liveResourceState is what a resource reports right now, as opposed to in the failed
// attempt's operation tree.
type liveResourceState struct {
	exists            bool
	provisioningState string
}

// getProvisioningState reads a resource's current state. A resource that no longer exists
// reports exists=false without an error, so its deletion can be skipped quietly.
func (c *armResourceClient) getProvisioningState(ctx context.Context, resourceID, apiVersion string) (liveResourceState, error) {
	resp, err := c.resources.GetByID(ctx, resourceID, apiVersion, nil)
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound {
		return liveResourceState{}, nil
	}
	if err != nil {
		return liveResourceState{}, err
	}
	state := ""
	if props, ok := resp.Properties.(map[string]any); ok {
		if s, ok := props["provisioningState"].(string); ok {
			state = s
		}
	}
	return liveResourceState{exists: true, provisioningState: state}, nil
}
