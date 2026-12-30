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
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

func GetOutputValueString(deploymentInfo *armresources.DeploymentExtended, outputName string) (string, error) {
	outputMap, ok := deploymentInfo.Properties.Outputs.(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("failed to cast deployment outputs to map[string]interface{}, was %T", deploymentInfo.Properties.Outputs)
	}

	ret, found, err := unstructured.NestedString(outputMap, outputName, "value")
	if err != nil {
		return "", fmt.Errorf("failed to get output value for %q: %w", outputName, err)
	}
	if !found {
		return "", fmt.Errorf("output %q not found", outputName)
	}
	return ret, nil
}

func GetOutputValue(deploymentInfo *armresources.DeploymentExtended, outputName string) (interface{}, error) {
	outputMap, ok := deploymentInfo.Properties.Outputs.(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("failed to cast deployment outputs to map[string]interface{}, was %T", deploymentInfo.Properties.Outputs)
	}

	ret, found, err := unstructured.NestedFieldCopy(outputMap, outputName, "value")
	if err != nil {
		return "", fmt.Errorf("failed to get output value for %q: %w", outputName, err)
	}
	if !found {
		return "", fmt.Errorf("output %q not found", outputName)
	}
	return ret, nil
}

func GetOutputValueBytes(deploymentInfo *armresources.DeploymentExtended, outputName string) ([]byte, error) {
	outputMap, ok := deploymentInfo.Properties.Outputs.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("failed to cast deployment outputs to map[string]interface{}, was %T", deploymentInfo.Properties.Outputs)
	}

	val, found, err := unstructured.NestedFieldNoCopy(outputMap, outputName, "value")
	if err != nil {
		return nil, fmt.Errorf("failed to get output value for %q: %w", outputName, err)
	}
	if !found {
		return nil, fmt.Errorf("output %q not found", outputName)
	}

	bytes, err := json.Marshal(val)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal output value for %q: %w", outputName, err)
	}

	return bytes, nil
}

type bicepDeploymentScope int

const (
	// BicepDeploymentScopeResourceGroup deploys into a specific resource group.
	BicepDeploymentScopeResourceGroup bicepDeploymentScope = iota
	// BicepDeploymentScopeSubscription deploys at subscription scope.
	BicepDeploymentScopeSubscription
)

type bicepDeploymentConfig struct {
	scope            bicepDeploymentScope
	resourceGroup    string
	deploymentName   string
	parameters       map[string]interface{}
	timeout          time.Duration
	debugDetailLevel string
	location         string
	template         []byte
	identityPool     *LeasedIdentityPool
}

type BicepDeploymentOption func(*bicepDeploymentConfig)

func WithDeploymentName(name string) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.deploymentName = name
	}
}

func WithScope(scope bicepDeploymentScope) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.scope = scope
	}
}

func WithClusterResourceGroup(resourceGroupName string) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.resourceGroup = resourceGroupName
	}
}

func WithParameters(parameters map[string]interface{}) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.parameters = parameters
	}
}

func WithTimeout(timeout time.Duration) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.timeout = timeout
	}
}

func WithDebugDetailLevel(level string) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.debugDetailLevel = level
	}
}

func WithLocation(location string) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.location = location
	}
}

func WithTemplateFromFS(fs embed.FS, path string) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.template = Must(fs.ReadFile(path))
	}
}

func WithTemplateFromBytes(template []byte) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.template = template
	}
}

func WithIdentityPool(pool *LeasedIdentityPool) BicepDeploymentOption {
	return func(cfg *bicepDeploymentConfig) {
		cfg.identityPool = pool
	}
}

func (tc *perItOrDescribeTestContext) CreateBicepTemplateAndWait(
	ctx context.Context,
	opts ...BicepDeploymentOption,
) (*armresources.DeploymentExtended, error) {
	cfg := &bicepDeploymentConfig{
		scope:            BicepDeploymentScopeResourceGroup,
		timeout:          30 * time.Minute,
		debugDetailLevel: "requestContent",
		parameters:       map[string]interface{}{},
	}
	for _, opt := range opts {
		opt(cfg)
	}

	if cfg.deploymentName == "" {
		return nil, fmt.Errorf("deployment name must be specified")
	}
	if cfg.scope == BicepDeploymentScopeResourceGroup && cfg.resourceGroup == "" {
		return nil, fmt.Errorf("resource group name must be specified for resource-group scoped deployments")
	}
	if cfg.scope == BicepDeploymentScopeSubscription && cfg.location == "" {
		return nil, fmt.Errorf("location must be specified for subscription-scoped deployments")
	}

	ctx, cancel := context.WithTimeoutCause(ctx, cfg.timeout, fmt.Errorf("timeout '%f' minutes exceeded during CreateBicepTemplateAndWait for deployment %s in resource group %s", cfg.timeout.Minutes(), cfg.deploymentName, cfg.resourceGroup))
	defer cancel()

	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStepID(StepIDDeployARMTemplate, fmt.Sprintf("Deploy ARM template %s/%s", cfg.resourceGroup, cfg.deploymentName), startTime, finishTime)
	}()
	tc.RecordKnownDeployment(cfg.resourceGroup, cfg.deploymentName)

	deploymentsClient := tc.GetARMResourcesClientFactoryOrDie(ctx).NewDeploymentsClient()

	bicepParameters := map[string]interface{}{}
	for k, v := range cfg.parameters {
		bicepParameters[k] = map[string]interface{}{
			"value": v,
		}
	}

	// TODO deads2k: couldn't work out why, but for some reason this works when passed as a map, not when sending json. My guess is newlines.
	bicepTemplateMap := map[string]interface{}{}
	if err := json.Unmarshal(cfg.template, &bicepTemplateMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Bicep template JSON: %w", err)
	}

	// Retry under a different Key Vault name when Azure refuses the generated
	// one. Deploying the same template again would ask for the same name, which
	// is why this is a loop over the whole deployment rather than a resubmit.
	for keyVaultNameRetries := 0; ; keyVaultNameRetries++ {
		deploymentProperties := armresources.Deployment{
			Location: to.Ptr(cfg.location),
			Properties: &armresources.DeploymentProperties{
				DebugSetting: &armresources.DebugSetting{DetailLevel: to.Ptr(cfg.debugDetailLevel)},
				Template:     bicepTemplateMap,
				Parameters:   bicepParameters,
				Mode:         to.Ptr(armresources.DeploymentModeIncremental),
			},
		}

		deployment, err := deployBicepTemplate(ctx, deploymentsClient, cfg, deploymentProperties)
		if err == nil {
			return deployment, nil
		}
		if !shouldRetryWithFreshKeyVaultName(err, bicepTemplateMap, keyVaultNameRetries) {
			if isKeyVaultNameUnavailableError(err) {
				// Azure refused the name and the deployment is still not being
				// sent again, because either the template does not derive its
				// vault name from the salt or the retries are spent. Record
				// which, so a recurrence is distinguishable in CI logs from a
				// name that is genuinely taken by somebody else. The
				// deployWithResubmit diagnostic does not cover this: a refused
				// vault name is not a self-collision code, so that path never
				// examines it. See ARO-30683.
				ginkgo.GinkgoLogr.Info("Azure refused the Key Vault name this deployment generated, and it is not being deployed again under a fresh name",
					"deployment", cfg.deploymentName, "resourceGroup", cfg.resourceGroup,
					"templateDeclaresSalt", templateDeclaresParameter(bicepTemplateMap, keyVaultNameSaltParameter),
					"retriesUsed", keyVaultNameRetries, "maxRetries", maxKeyVaultNameSaltRetries,
					"error", err.Error())
			}
			return nil, err
		}

		salt := freshKeyVaultNameSalt()
		bicepParameters[keyVaultNameSaltParameter] = map[string]interface{}{"value": salt}
		ginkgo.GinkgoLogr.Info("Azure refused the Key Vault name this deployment generated, so it is being deployed again under a different name",
			"deployment", cfg.deploymentName, "resourceGroup", cfg.resourceGroup,
			"keyVaultNameSalt", salt, "retry", keyVaultNameRetries+1, "error", err.Error())
	}
}

// deployBicepTemplate submits one deployment at the configured scope and waits
// for it to finish.
func deployBicepTemplate(
	ctx context.Context,
	deploymentsClient *armresources.DeploymentsClient,
	cfg *bicepDeploymentConfig,
	deploymentProperties armresources.Deployment,
) (*armresources.DeploymentExtended, error) {
	switch cfg.scope {
	case BicepDeploymentScopeResourceGroup:
		resp, phase, err := deployWithResubmit(ctx, fmt.Sprintf("%q in resourcegroup=%q", cfg.deploymentName, cfg.resourceGroup), deploymentResubmitBackoff,
			func(ctx context.Context) (func(context.Context) (armresources.DeploymentsClientCreateOrUpdateResponse, error), error) {
				poller, err := deploymentsClient.BeginCreateOrUpdate(ctx, cfg.resourceGroup, cfg.deploymentName, deploymentProperties, nil)
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context) (armresources.DeploymentsClientCreateOrUpdateResponse, error) {
					return poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{
						Frequency: StandardPollInterval,
					})
				}, nil
			},
			func(ctx context.Context) (string, error) {
				resp, err := deploymentsClient.Get(ctx, cfg.resourceGroup, cfg.deploymentName, nil)
				if err != nil {
					return "", err
				}
				return deploymentProvisioningState(&resp.DeploymentExtended), nil
			},
		)
		if err != nil {
			if phase == deploymentPhaseSubmit {
				return nil, fmt.Errorf("failed creating deployment %q in resourcegroup=%q: %w", cfg.deploymentName, cfg.resourceGroup, err)
			}
			return nil, fmt.Errorf("failed waiting for deployment %q in resourcegroup=%q to finish: %w", cfg.deploymentName, cfg.resourceGroup, err)
		}

		return &resp.DeploymentExtended, nil

	case BicepDeploymentScopeSubscription:
		resp, phase, err := deployWithResubmit(ctx, fmt.Sprintf("%q at subscription scope", cfg.deploymentName), deploymentResubmitBackoff,
			func(ctx context.Context) (func(context.Context) (armresources.DeploymentsClientCreateOrUpdateAtSubscriptionScopeResponse, error), error) {
				poller, err := deploymentsClient.BeginCreateOrUpdateAtSubscriptionScope(ctx, cfg.deploymentName, deploymentProperties, nil)
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context) (armresources.DeploymentsClientCreateOrUpdateAtSubscriptionScopeResponse, error) {
					return poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{
						Frequency: StandardPollInterval,
					})
				}, nil
			},
			func(ctx context.Context) (string, error) {
				resp, err := deploymentsClient.GetAtSubscriptionScope(ctx, cfg.deploymentName, nil)
				if err != nil {
					return "", err
				}
				return deploymentProvisioningState(&resp.DeploymentExtended), nil
			},
		)
		if err != nil {
			if phase == deploymentPhaseSubmit {
				return nil, fmt.Errorf("failed creating deployment %q at subscription scope: %w", cfg.deploymentName, err)
			}
			return nil, fmt.Errorf("failed waiting for deployment %q at subscription scope to finish: %w", cfg.deploymentName, err)
		}

		return &resp.DeploymentExtended, nil

	default:
		return nil, fmt.Errorf("unsupported deployment scope %v", cfg.scope)
	}

}

func deploymentProvisioningState(deployment *armresources.DeploymentExtended) string {
	if deployment == nil || deployment.Properties == nil || deployment.Properties.ProvisioningState == nil {
		return ""
	}
	return string(*deployment.Properties.ProvisioningState)
}

func ListAllDeployments(
	ctx context.Context,
	deploymentsClient *armresources.DeploymentsClient,
	resourceGroupName string,
	timeout time.Duration,
) ([]*armresources.DeploymentExtended, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timeout '%f' minutes exceeded during ListAllDeployments for resource group %s", timeout.Minutes(), resourceGroupName))
	defer cancel()

	deploymentsPager := deploymentsClient.NewListByResourceGroupPager(resourceGroupName, nil)

	allDeployments := []*armresources.DeploymentExtended{}
	for deploymentsPager.More() {
		deploymentPage, err := deploymentsPager.NextPage(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("failed listing deployments in resourcegroup=%q, caused by: %w, error: %w", resourceGroupName, context.Cause(ctx), err)
			}
			return nil, fmt.Errorf("failed listing deployments in resourcegroup=%q: %w", resourceGroupName, err)
		}
		allDeployments = append(allDeployments, deploymentPage.Value...)
	}

	return allDeployments, nil
}

func ListAllOperations(
	ctx context.Context,
	deploymentOperationsClient *armresources.DeploymentOperationsClient,
	resourceGroupName string,
	deploymentName string,
	timeout time.Duration,
) ([]*armresources.DeploymentOperation, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timeout '%f' minutes exceeded during ListAllOperations for deployment %s in resource group %s", timeout.Minutes(), deploymentName, resourceGroupName))
	defer cancel()

	operationsPager := deploymentOperationsClient.NewListPager(resourceGroupName, deploymentName, nil)

	allOperations := []*armresources.DeploymentOperation{}
	for operationsPager.More() {
		operationsPage, err := operationsPager.NextPage(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("failed listing operations in resourcegroup=%q deployment=%q, caused by: %w, error: %w", resourceGroupName, deploymentName, context.Cause(ctx), err)
			}
			return nil, fmt.Errorf("failed listing operations in resourcegroup=%q deployment=%q: %w", resourceGroupName, deploymentName, err)
		}
		allOperations = append(allOperations, operationsPage.Value...)
	}

	return allOperations, nil
}
