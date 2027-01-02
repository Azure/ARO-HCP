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

package coreapi

import (
	"path"
	"strings"
	"time"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

type OperationRequest string

const (
	OperationRequestCreate OperationRequest = "Create"
	OperationRequestUpdate OperationRequest = "Update"
	OperationRequestDelete OperationRequest = "Delete"

	// These are for POST actions on resources.
	OperationRequestSystemAdminCredentialRequest    OperationRequest = "RequestCredential"
	OperationRequestSystemAdminCredentialRevocation OperationRequest = "RevokeCredentials"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type Operation struct {
	// PartitionKey holds the lowercased subscriptionID.
	CosmosMetadata `json:"cosmosMetadata"`

	// TenantID is the tenant ID of the client that requested the operation
	TenantID string `json:"tenantId,omitempty"`
	// ClientID is the object ID of the client that requested the operation
	ClientID string `json:"clientId,omitempty"`
	// Request is the type of asynchronous operation requested
	Request OperationRequest `json:"request,omitempty"`
	// ExternalID is the Azure resource ID of the cluster or node pool
	ExternalID *azcorearm.ResourceID `json:"externalId,omitempty"`
	// InternalID is the Cluster Service resource identifier in the form of a URL path
	InternalID metadataapi.InternalID `json:"internalId,omitempty"`
	// OperationID is the Azure resource ID of the operation status (may be nil if the
	// operation was implicit, such as deleting a child resource along with the parent)
	OperationID *azcorearm.ResourceID `json:"operationId,omitempty"`
	// ClientRequestID is provided by the "x-ms-client-request-id" request header
	ClientRequestID string `json:"clientRequestId,omitempty"`
	// CorrelationRequstID is provided by the "x-ms-correlation-request-id" request header
	CorrelationRequestID string `json:"correlationRequestId,omitempty"`
	// NotificationURI is provided by the Azure-AsyncNotificationUri header if the
	// Async Operation Callbacks ARM feature is enabled
	NotificationURI string `json:"notificationUri,omitempty"`

	// StartTime marks the start of the operation
	StartTime time.Time `json:"startTime,omitempty"`
	// LastTransitionTime marks the most recent state change and is exposed as
	// ARM endTime for terminal operations. For a successful cluster DELETE with
	// a BillingDocumentID, it is the linked billing document's deletionTime, not
	// the time the operation controller observes completion. The cutoff is reused
	// across retries and can predate StartTime on a retried DELETE request.
	LastTransitionTime time.Time `json:"lastTransitionTime,omitempty"`
	// BillingDocumentID retains the cluster's explicit billing link when DELETE
	// is accepted, so completion can read its cutoff after the cluster is gone.
	// An absent link remains absent; completion then uses the current time.
	// Written by: Frontend DELETE Cluster, Frontend PUT Subscription (Deleted state cascade)
	BillingDocumentID string `json:"billingDocumentId,omitempty"`
	// Status is the current operation status, using the same set of values
	// as the resource's provisioning state
	Status ProvisioningState `json:"status,omitempty"`
	// Error is an OData error, present when Status is "Failed" or "Canceled"
	Error *CloudErrorBody `json:"error,omitempty"`
	// Failure records internal attribution only on transition to Failed. Missing
	// or unrecognized mappings are unknown, never inferred from the ARM error.
	// Written by: OperationCluster*, OperationNodePool*, OperationExternalAuth*, SystemAdminCredentialOperationRequestCredentialPoll
	Failure *OperationFailure `json:"failure,omitempty"`

	// Written by: Frontend POST requestAdminCredential, backend systemadmincredentialcontrollers
	SystemAdminCredentialRequest *OperationSystemAdminCredentialRequest `json:"systemAdminCredentialRequest,omitempty"`
	// Written by: Frontend POST revokeCredentials, backend systemadmincredentialcontrollers
	SystemAdminCredentialRevocation *OperationSystemAdminCredentialRevocation `json:"systemAdminCredentialRevocation,omitempty"`
}

type OperationFailureClass string

const (
	OperationFailureClassUnknown  OperationFailureClass = "unknown"
	OperationFailureClassCustomer OperationFailureClass = "customer"
	OperationFailureClassService  OperationFailureClass = "service"
)

// OperationFailure contains only bounded identifiers, never error text or resource IDs.
type OperationFailure struct {
	// Written by: OperationCluster*, OperationNodePool*, OperationExternalAuth*, SystemAdminCredentialOperationRequestCredentialPoll
	Class OperationFailureClass `json:"class"`
	// Written by: OperationCluster*, OperationNodePool*, OperationExternalAuth*, SystemAdminCredentialOperationRequestCredentialPoll
	Reason string `json:"reason"`
	// Written by: OperationClusterCreate
	Source string `json:"source,omitempty"`
	// Written by: OperationCluster*, OperationNodePool*, OperationExternalAuth*, SystemAdminCredentialOperationRequestCredentialPoll
	MappingVersion int `json:"mappingVersion"`
}

// OperationSystemAdminCredentialRequest groups state for the admin credential
// request lifecycle on an Operation document.
type OperationSystemAdminCredentialRequest struct {
	CertificateSigningRequest              string                `json:"certificateSigningRequest,omitempty"`
	SystemAdminCredentialRequestResourceID *azcorearm.ResourceID `json:"systemAdminCredentialRequestResourceID,omitempty"`
}

// OperationSystemAdminCredentialRevocation groups state for the admin credential
// revocation lifecycle on an Operation document.
type OperationSystemAdminCredentialRevocation struct {
	SystemAdminCredentialRevocationResourceID *azcorearm.ResourceID `json:"systemAdminCredentialRevocationResourceID,omitempty"`
}

func (o *Operation) ComputeLogicalResourceID() *azcorearm.ResourceID {
	return metadataapi.Must(azcorearm.ParseResourceID(
		strings.ToLower(
			path.Join(
				"/subscriptions",
				o.OperationID.SubscriptionID,
				"providers",
				OperationStatusResourceType.String(),
				o.OperationID.Name,
			))))
}
