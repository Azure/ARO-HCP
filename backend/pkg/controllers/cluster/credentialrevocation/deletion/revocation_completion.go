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

package deletion

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/kubeapplierhelpers"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/database/informers/coreinformers"
	"github.com/Azure/ARO-HCP/internal/database/listers/corelisters"
	dblisters "github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	unionkubeapplierinformers "github.com/Azure/ARO-HCP/internal/database/unioninformers/kubeapplier"
	"github.com/Azure/ARO-HCP/internal/utils"
)

type revocationCompletion struct {
	clock             utilsclock.PassiveClock
	resourcesDBClient corecosmosstorage.ResourcesDBClient
	revocationLister  corelisters.SystemAdminCredentialRevocationLister
	readDesireLister  dblisters.ReadDesireLister
}

var _ controllerutils.SystemAdminCredentialRevocationSyncer = (*revocationCompletion)(nil)

const SystemAdminCredentialRevocationCompletionControllerName = "SystemAdminCredentialRevocationCompletion"

// NewRevocationCompletionController returns a RevocationWatchingController that
// observes the mirrored CertificateRevocationRequest (created by the
// revocation-desires controller) and drives a revocation to completion. It marks
// CertificatesRevoked once the hosted cluster confirms the previously-issued
// certificates are revoked and, once the credential requests have also been
// marked for deletion, marks the revocation Complete and stamps its
// DeletionTimestamp so the deletion controller can tear everything down.
//
// This logic is intentionally separate from the revocation-desires controller so
// that desire creation and revocation completion are independent concerns.
func NewRevocationCompletionController(
	clock utilsclock.PassiveClock,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	backendInformers coreinformers.BackendInformers,
	kubeApplierInformers *unionkubeapplierinformers.UnionKubeApplierInformers,
	readDesireLister dblisters.ReadDesireLister,
) controllerutils.Controller {
	_, revocationLister := backendInformers.SystemAdminCredentialRevocations()

	syncer := &revocationCompletion{
		clock:             clock,
		resourcesDBClient: resourcesDBClient,
		revocationLister:  revocationLister,
		readDesireLister:  readDesireLister,
	}

	controller := controllerutils.NewSystemAdminCredentialRevocationWatchingController(
		SystemAdminCredentialRevocationCompletionControllerName,
		resourcesDBClient,
		backendInformers,
		kubeApplierInformers,
		1*time.Minute,
		syncer,
	)
	controller.AddInterestingResource(coreapi.SystemAdminCredentialRevocationResourceType, "*")
	controller.AddInterestingResource(kubeapplierapi.SystemAdminCredentialRevocationScopedReadDesireResourceType, kubeapplierapi.SystemAdminCredentialRevocationDesireName)

	return controller
}

func (c *revocationCompletion) SyncOnce(ctx context.Context, key controllerutils.SystemAdminCredentialRevocationKey) error {
	logger := utils.LoggerFromContext(ctx)

	// Use cached data. Replace carries IfMatchETag from the document, and
	// PreconditionFailed is treated as a no-op so a stale cache loses the race
	// safely and retries once the informer catches up.
	revocation, err := c.revocationLister.Get(ctx, key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.RevocationName)
	if cosmosstorageutils.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get cached SystemAdminCredentialRevocation: %w", err))
	}

	// Once the revocation is marked for deletion the deletion controller owns it.
	if revocation.Status.DeletionTimestamp != nil {
		return nil
	}

	revocationCRUD := c.resourcesDBClient.HCPClusters(key.SubscriptionID, key.ResourceGroupName).SystemAdminCredentialRevocations(key.HCPClusterName)

	// Observe the mirrored CRR to confirm the certificates have been revoked.
	if !meta.IsStatusConditionTrue(revocation.Status.Conditions, coreapi.SystemAdminCredentialRevocationConditionCertificatesRevoked) {
		cachedCRR, err := kubeapplierhelpers.GetCachedCertificateRevocationRequestForSystemAdminCredentialRevocation(
			ctx, c.readDesireLister,
			key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName, key.RevocationName)
		if err != nil {
			return utils.TrackError(err)
		}
		if cachedCRR == nil {
			logger.Info("waiting for CertificateRevocationRequest to be mirrored back from the hosted cluster")
			return nil
		}
		revoked := false
		for _, cond := range cachedCRR.Status.Conditions {
			if cond.Type == "PreviousCertificatesRevoked" && cond.Status == metav1.ConditionTrue {
				revoked = true
				break
			}
		}
		if !revoked {
			logger.Info("waiting for the hosted cluster to confirm certificate revocation")
			return nil
		}
		replacement := revocation.DeepCopy()
		meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
			Type:    coreapi.SystemAdminCredentialRevocationConditionCertificatesRevoked,
			Status:  metav1.ConditionTrue,
			Reason:  "CertificatesRevoked",
			Message: "Hosted cluster confirmed previously-issued certificates are revoked",
		})
		if _, err := revocationCRUD.Replace(ctx, replacement, nil); err != nil {
			if cosmosstorageutils.IsPreconditionFailedError(err) {
				return nil
			}
			return utils.TrackError(fmt.Errorf("failed to set CertificatesRevoked condition: %w", err))
		}
		revocation = replacement
	}

	// The revocation is complete once the certificates are revoked and every
	// credential request has been marked for deletion. Stamp the DeletionTimestamp
	// so the deletion controller can tear the desires down and remove the doc.
	if meta.IsStatusConditionTrue(revocation.Status.Conditions, coreapi.SystemAdminCredentialRevocationConditionCertificatesRevoked) &&
		meta.IsStatusConditionTrue(revocation.Status.Conditions, coreapi.SystemAdminCredentialRevocationConditionCredentialsMarkedForDeletion) {
		replacement := revocation.DeepCopy()
		meta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
			Type:    coreapi.SystemAdminCredentialRevocationConditionComplete,
			Status:  metav1.ConditionTrue,
			Reason:  "Complete",
			Message: "Revocation is complete and ready for teardown",
		})
		now := metav1.NewTime(c.clock.Now())
		replacement.Status.DeletionTimestamp = &now
		if _, err := revocationCRUD.Replace(ctx, replacement, nil); err != nil {
			if cosmosstorageutils.IsPreconditionFailedError(err) {
				return nil
			}
			return utils.TrackError(fmt.Errorf("failed to mark revocation complete: %w", err))
		}
		logger.Info("revocation complete, marked for deletion")
	}

	return nil
}
