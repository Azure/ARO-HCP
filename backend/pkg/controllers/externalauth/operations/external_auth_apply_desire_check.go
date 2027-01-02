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

package operations

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	externalk8sresources "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/k8sresources"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	operationbase "github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// externalAuthDesiredStateEvaluation evaluates the ApplyDesire against the desired state of the ExternalAuth.
// A nil desire means the ApplyDesire is absent.
// When the ApplyDesire does not match that desired state, message is the waiting text.
type externalAuthDesiredStateEvaluation func(externalAuth *coreapi.ExternalAuth, desire *kubeapplierapi.ApplyDesire) (matches bool, message string, err error)

// externalAuthKubernetesObjectCheck waits for one external-auth Kubernetes object.
// evaluateDesiredState decides when that object matches the ExternalAuth.
type externalAuthKubernetesObjectCheck[Input any] struct {
	// sourceName identifies this check among the operation status calculators.
	// The aggregated message prefixes it, for example [issuerCAConfigMap].
	sourceName string
	// desireName is the external-auth-scoped ApplyDesire name for this object.
	desireName string
	// waitingState is reported while the object does not match the desired state.
	// Create uses Provisioning. Update uses Updating.
	waitingState coreapi.ProvisioningState
	// evaluateDesiredState evaluates the ApplyDesire against the desired state of the ExternalAuth.
	evaluateDesiredState externalAuthDesiredStateEvaluation
	externalAuthLister   corelisters.ExternalAuthLister
	applyDesireLister    kubeapplierlisters.ApplyDesireLister
}

func (c *externalAuthKubernetesObjectCheck[Input]) GetSourceName() string {
	return c.sourceName
}

func (c *externalAuthKubernetesObjectCheck[Input]) CalculateOperationStatus(ctx context.Context, operation *coreapi.Operation, _ Input) (*operationbase.OperationState, error) {
	externalAuth, err := c.externalAuthLister.Get(ctx, operation.ExternalID.SubscriptionID, operation.ExternalID.ResourceGroupName, operation.ExternalID.Parent.Name, operation.ExternalID.Name)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to get external auth from cache: %w", err))
	}
	desire, err := c.applyDesireLister.GetByResourceID(ctx, kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(
		operation.ExternalID.SubscriptionID,
		operation.ExternalID.ResourceGroupName,
		operation.ExternalID.Parent.Name,
		operation.ExternalID.Name,
		c.desireName,
	))
	if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return nil, utils.TrackError(fmt.Errorf("failed to get %s ApplyDesire: %w", c.desireName, err))
	}
	if cosmosstorageutils.IsNotFoundError(err) {
		desire = nil
	}
	matches, message, err := c.evaluateDesiredState(externalAuth, desire)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	if !matches {
		return operationbase.NewOperationState(c.waitingState, message), nil
	}
	return operationbase.NewOperationState(coreapi.ProvisioningStateSucceeded, ""), nil
}

func evaluateIssuerCertificateAuthorityDesiredState(externalAuth *coreapi.ExternalAuth, desire *kubeapplierapi.ApplyDesire) (bool, string, error) {
	if !externalk8sresources.IssuerCAConfigMapRequired(externalAuth) {
		if desire != nil {
			return false, "Waiting for the issuer certificate authority to be removed.", nil
		}
		return true, "", nil
	}
	if !applyDesireSuccessfullyApplied(desire) {
		return false, "Waiting for the issuer certificate authority to be configured.", nil
	}
	// SuccessfullyApplied stays true for the previous payload until the ApplyDesire is rewritten.
	matches, err := externalk8sresources.IssuerCAConfigMapMatches(externalAuth, desire)
	if err != nil {
		return false, "", utils.TrackError(err)
	}
	if !matches {
		return false, "Waiting for the issuer certificate authority to be configured.", nil
	}
	return true, "", nil
}

func evaluateConfidentialClientSecretDesiredState(externalAuth *coreapi.ExternalAuth, desire *kubeapplierapi.ApplyDesire) (bool, string, error) {
	if !externalk8sresources.ClientSecretRequired(externalAuth) {
		if desire != nil {
			return false, "Waiting for the client secret to be removed.", nil
		}
		return true, "", nil
	}
	if !applyDesireSuccessfullyApplied(desire) {
		return false, "Waiting for the client secret to be configured.", nil
	}
	return true, "", nil
}

func newExternalAuthIssuerCertificateAuthorityConfigMapCheck[Input any](
	externalAuthLister corelisters.ExternalAuthLister,
	applyDesireLister kubeapplierlisters.ApplyDesireLister,
	waitingState coreapi.ProvisioningState,
) *externalAuthKubernetesObjectCheck[Input] {
	return &externalAuthKubernetesObjectCheck[Input]{
		sourceName:           "issuerCAConfigMap",
		desireName:           kubeapplierhelpers.ExternalAuthIssuerCertificateAuthorityConfigMapDesireName,
		waitingState:         waitingState,
		evaluateDesiredState: evaluateIssuerCertificateAuthorityDesiredState,
		externalAuthLister:   externalAuthLister,
		applyDesireLister:    applyDesireLister,
	}
}

func newExternalAuthConfidentialClientSecretCheck[Input any](
	externalAuthLister corelisters.ExternalAuthLister,
	applyDesireLister kubeapplierlisters.ApplyDesireLister,
	waitingState coreapi.ProvisioningState,
) *externalAuthKubernetesObjectCheck[Input] {
	return &externalAuthKubernetesObjectCheck[Input]{
		sourceName:           "confidentialClientSecret",
		desireName:           kubeapplierhelpers.ExternalAuthConfidentialClientSecretDesireName,
		waitingState:         waitingState,
		evaluateDesiredState: evaluateConfidentialClientSecretDesiredState,
		externalAuthLister:   externalAuthLister,
		applyDesireLister:    applyDesireLister,
	}
}

func applyDesireSuccessfullyApplied(desire *kubeapplierapi.ApplyDesire) bool {
	if desire == nil {
		return false
	}
	return desire.Spec.Type == kubeapplierapi.ApplyDesireTypeServerSideApply &&
		meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessfullyApplied)
}
