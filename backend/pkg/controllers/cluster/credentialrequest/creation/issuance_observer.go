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

package creation

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/credentialrequest"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	dblisters "github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type issuanceObserver struct {
	clock                   utilsclock.PassiveClock
	resourcesDBClient       corecosmosstorage.ResourcesDBClient
	readDesireLister        dblisters.ReadDesireLister
	credentialRequestLister corelisters.SystemAdminCredentialRequestLister
}

var _ controllerutils.SystemAdminCredentialRequestSyncer = (*issuanceObserver)(nil)

const SystemAdminCredentialIssuanceObserverControllerName = "SystemAdminCredentialIssuanceObserver"

// NewIssuanceObserverController returns a CredentialRequestWatchingController
// that observes the mirrored CSR from the ReadDesire and transitions
// individual SystemAdminCredentialRequest documents from Pending → Issued (or Failed).
func NewIssuanceObserverController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	backendInformers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	readDesireLister dblisters.ReadDesireLister,
) controllerutils.Controller {
	_, credentialRequestLister := backendInformers.SystemAdminCredentialRequests()

	syncer := &issuanceObserver{
		clock:                   clock,
		resourcesDBClient:       resourcesDBClient,
		readDesireLister:        readDesireLister,
		credentialRequestLister: credentialRequestLister,
	}

	controller := controllerutils.NewSystemAdminCredentialRequestWatchingController(
		SystemAdminCredentialIssuanceObserverControllerName,
		resourcesDBClient,
		backendInformers,
		kubeApplierInformers,
		1*time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.SystemAdminCredentialRequestResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.SystemAdminCredentialRequestScopedReadDesireResourceType, kubeapplierapi.SystemAdminCredentialCSRDesireName)

	return controller
}

func (c *issuanceObserver) SyncOnce(ctx context.Context, key controllerutils.SystemAdminCredentialRequestKey) error {
	// Use cached data only. Replace carries IfMatchETag from the document, and
	// PreconditionFailed is treated as a no-op so a stale cache loses the race
	// safely and retries once the informer catches up.
	cachedCred, err := c.credentialRequestLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.CredentialName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached SystemAdminCredentialRequest: %w", err))
	}
	if !credentialrequest.IsCredentialRequestPending(cachedCred) {
		return nil
	}

	credCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).SystemAdminCredentialRequests(key.HCPClusterName)
	return c.observeCSR(ctx, key, cachedCred, key.CredentialName, credCRUD)
}

func (c *issuanceObserver) observeCSR(
	ctx context.Context,
	key controllerutils.SystemAdminCredentialRequestKey,
	cred *coreapi.SystemAdminCredentialRequest,
	credName string,
	credCRUD cosmosstorageutils.ResourceCRUD[coreapi.SystemAdminCredentialRequest, *coreapi.SystemAdminCredentialRequest],
) error {
	logger := utils.LoggerFromContext(ctx)
	cachedCSR, err := kubeapplierhelpers.GetCachedCSRForSystemAdminCredentialRequest(
		ctx, c.readDesireLister,
		key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, credName,
	)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached CSR for credential %s: %w", credName, err))
	}
	if cachedCSR == nil {
		// CSR not yet mirrored; wait for next reconcile.
		return nil
	}

	// Check for denial or failure.
	for _, cond := range cachedCSR.Status.Conditions {
		if cond.Type == certificatesv1.CertificateDenied && cond.Status == "True" {
			logger.Info("CSR denied", "credential", credName, "reason", cond.Reason)
			return c.failCredential(ctx, cred, credCRUD, fmt.Sprintf("CSR denied: %s", cond.Message))
		}
		if cond.Type == certificatesv1.CertificateFailed && cond.Status == "True" {
			logger.Info("CSR failed", "credential", credName, "reason", cond.Reason)
			return c.failCredential(ctx, cred, credCRUD, fmt.Sprintf("CSR failed: %s", cond.Message))
		}
	}

	// Check for signed certificate.
	if len(cachedCSR.Status.Certificate) == 0 {
		// Certificate not yet signed; wait for next reconcile.
		return nil
	}

	// Certificate is available. Transition to Issued.
	signedCert := base64.StdEncoding.EncodeToString(cachedCSR.Status.Certificate)

	replacement := cred.DeepCopy()
	meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type:    coreapi.SystemAdminCredentialRequestConditionIssued,
		Status:  metav1.ConditionTrue,
		Reason:  "Issued",
		Message: "CSR has been signed",
	})
	replacement.Status.SignedCertificate = signedCert

	_, err = credCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to update credential to Issued: %w", err))
	}

	logger.Info("credential issued", "credential", credName)
	return nil
}

func (c *issuanceObserver) failCredential(
	ctx context.Context,
	cred *coreapi.SystemAdminCredentialRequest,
	credCRUD cosmosstorageutils.ResourceCRUD[coreapi.SystemAdminCredentialRequest, *coreapi.SystemAdminCredentialRequest],
	message string,
) error {
	replacement := cred.DeepCopy()
	meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type:    coreapi.SystemAdminCredentialRequestConditionFailed,
		Status:  metav1.ConditionTrue,
		Reason:  "CSRFailed",
		Message: message,
	})

	_, err := credCRUD.Replace(ctx, replacement, nil)
	if cosmosstorageutils.IsPreconditionFailedError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to update credential to Failed: %w", err))
	}
	return nil
}
