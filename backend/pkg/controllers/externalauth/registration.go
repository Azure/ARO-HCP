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

package externalauth

import (
	"strings"

	utilsclock "k8s.io/utils/clock"

	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	externalauthcreation "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/creation"
	externalauthdeletion "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/deletion"
	externalk8sresources "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/k8sresources"
	externalauthoperations "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/operations"
	externalauthstatus "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/status"
	externalauthupdate "github.com/Azure/ARO-HCP/backend/pkg/controllers/externalauth/update"
)

func registerExternalAuthClusterServiceCreateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthClusterServiceCreateController, false),
	}
}

func instantiateExternalAuthClusterServiceCreateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalauthcreation.NewExternalAuthClusterServiceCreateController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
	), nil
}

func registerOperationExternalAuthCreateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationExternalAuthCreateController, true),
	}
}

func instantiateOperationExternalAuthCreateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, unionApplyDesireLister := controllerContext.UnionKubeApplierInformers.ApplyDesires()
	return externalauthoperations.NewOperationExternalAuthCreateController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		unionApplyDesireLister,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
		controllerContext.BackendInformers,
	), nil
}

func registerOperationExternalAuthUpdateController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationExternalAuthUpdateController, true),
	}
}

func instantiateOperationExternalAuthUpdateController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	_, unionApplyDesireLister := controllerContext.UnionKubeApplierInformers.ApplyDesires()
	return externalauthoperations.NewOperationExternalAuthUpdateController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		unionReadDesireLister,
		unionApplyDesireLister,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
		controllerContext.BackendInformers,
	), nil
}

func registerOperationExternalAuthDeleteController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateOperationExternalAuthDeleteController, false),
	}
}

func instantiateOperationExternalAuthDeleteController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	activeOperationInformer, _ := controllerContext.BackendInformers.ActiveOperations()
	return externalauthoperations.NewOperationExternalAuthDeleteController(
		controllerContext.Clock,
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.AsyncOperationNotificationClient,
		activeOperationInformer,
	), nil
}

func registerExternalAuthDegradedAggregatorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthDegradedAggregatorController, false),
	}
}

func instantiateExternalAuthDegradedAggregatorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, externalAuthLister := controllerContext.BackendInformers.ExternalAuths()
	_, controllerLister := controllerContext.BackendInformers.Controllers()
	return externalauthstatus.NewExternalAuthDegradedAggregatorController(
		controllerContext.ResourcesDBClient,
		externalAuthLister,
		controllerLister,
		controllerContext.BackendInformers,
		controllerContext.Clock,
	), nil
}

func registerExternalAuthUserFacingConditionsDegradedAggregatorController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthUserFacingConditionsDegradedAggregatorController, false),
	}
}

func instantiateExternalAuthUserFacingConditionsDegradedAggregatorController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, externalAuthLister := controllerContext.BackendInformers.ExternalAuths()
	_, serviceProviderExternalAuthLister := controllerContext.BackendInformers.ServiceProviderExternalAuths()
	return externalauthstatus.NewExternalAuthUserFacingConditionsDegradedAggregatorController(
		controllerContext.ResourcesDBClient,
		externalAuthLister,
		serviceProviderExternalAuthLister,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthDeletionClusterServiceDeleteDispatchController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthDeletionClusterServiceDeleteDispatchController, false),
	}
}

func instantiateExternalAuthDeletionClusterServiceDeleteDispatchController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalauthdeletion.NewExternalAuthClusterServiceDeleteDispatchController(
		utilsclock.RealClock{},
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthClusterServiceIDClearerController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthClusterServiceIDClearerController, false),
	}
}

func instantiateExternalAuthClusterServiceIDClearerController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalauthdeletion.NewExternalAuthClusterServiceIDClearerController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthChildResourcesCleanupController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthChildResourcesCleanupController, false),
	}
}

func instantiateExternalAuthChildResourcesCleanupController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalauthdeletion.NewExternalAuthChildResourcesCleanupController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthDeletionController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthDeletionController, true),
	}
}

func instantiateExternalAuthDeletionController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalauthdeletion.NewExternalAuthDeletionController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.KubeApplierDBClients,
	), nil
}

func registerExternalAuthClusterServiceUpdateDispatchController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthClusterServiceUpdateDispatchController, false),
	}
}

func instantiateExternalAuthClusterServiceUpdateDispatchController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, activeOperationLister := controllerContext.BackendInformers.ActiveOperations()
	return externalauthupdate.NewExternalAuthClusterServiceUpdateDispatchController(
		controllerContext.ResourcesDBClient,
		controllerContext.ClustersServiceClient,
		activeOperationLister,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthDesiredHostedClusterController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthDesiredHostedClusterController, false),
	}
}

func instantiateExternalAuthDesiredHostedClusterController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalk8sresources.NewExternalAuthDesiredHostedClusterController(
		controllerContext.ResourcesDBClient,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthIssuerCertificateAuthorityConfigMapController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthIssuerCertificateAuthorityConfigMapController, true),
	}
}

func instantiateExternalAuthIssuerCertificateAuthorityConfigMapController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalk8sresources.NewExternalAuthIssuerCertificateAuthorityConfigMapController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerExternalAuthConfidentialClientSecretController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthConfidentialClientSecretController, true),
	}
}

func instantiateExternalAuthConfidentialClientSecretController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return externalk8sresources.NewExternalAuthConfidentialClientSecretController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
	), nil
}

func registerCreateServiceProviderExternalAuthController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateCreateServiceProviderExternalAuthController, false),
	}
}

func instantiateCreateServiceProviderExternalAuthController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, externalAuthLister := controllerContext.BackendInformers.ExternalAuths()
	_, serviceProviderExternalAuthLister := controllerContext.BackendInformers.ServiceProviderExternalAuths()
	return externalauthcreation.NewCreateServiceProviderExternalAuthController(
		controllerContext.ResourcesDBClient,
		externalAuthLister,
		serviceProviderExternalAuthLister,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthOIDCCACertValidityController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthOIDCCACertValidityController, false),
	}
}

func instantiateExternalAuthOIDCCACertValidityController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, externalAuthLister := controllerContext.BackendInformers.ExternalAuths()
	_, serviceProviderExternalAuthLister := controllerContext.BackendInformers.ServiceProviderExternalAuths()
	return externalauthstatus.NewExternalAuthOIDCCACertValidityController(
		controllerContext.ResourcesDBClient,
		externalAuthLister,
		serviceProviderExternalAuthLister,
		controllerContext.BackendInformers,
	), nil
}

func registerExternalAuthOIDCClientsDegradedController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateExternalAuthOIDCClientsDegradedController, true),
	}
}

func instantiateExternalAuthOIDCClientsDegradedController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	_, externalAuthLister := controllerContext.BackendInformers.ExternalAuths()
	_, serviceProviderExternalAuthLister := controllerContext.BackendInformers.ServiceProviderExternalAuths()
	_, unionReadDesireLister := controllerContext.UnionKubeApplierInformers.ReadDesires()
	return externalauthstatus.NewExternalAuthOIDCClientsDegradedController(
		controllerContext.ResourcesDBClient,
		externalAuthLister,
		serviceProviderExternalAuthLister,
		unionReadDesireLister,
		controllerContext.BackendInformers,
	), nil
}

func Register(registry map[string]controllerconfig.ControllerRegistration) {
	registry[strings.ToLower(externalauthcreation.ExternalAuthClusterServiceCreateControllerName)] = registerExternalAuthClusterServiceCreateController()
	registry[strings.ToLower(externalauthcreation.CreateServiceProviderExternalAuthControllerName)] = registerCreateServiceProviderExternalAuthController()
	registry[strings.ToLower(externalauthoperations.OperationExternalAuthCreateControllerName)] = registerOperationExternalAuthCreateController()
	registry[strings.ToLower(externalauthoperations.OperationExternalAuthUpdateControllerName)] = registerOperationExternalAuthUpdateController()
	registry[strings.ToLower(externalauthoperations.OperationExternalAuthDeleteControllerName)] = registerOperationExternalAuthDeleteController()
	registry[strings.ToLower(externalauthstatus.ExternalAuthDegradedAggregatorControllerName)] = registerExternalAuthDegradedAggregatorController()
	registry[strings.ToLower(externalauthstatus.ExternalAuthOIDCClientsDegradedControllerName)] = registerExternalAuthOIDCClientsDegradedController()
	registry[strings.ToLower(externalauthstatus.ExternalAuthOIDCCACertValidityControllerName)] = registerExternalAuthOIDCCACertValidityController()
	registry[strings.ToLower(externalauthstatus.ExternalAuthUserFacingConditionsDegradedAggregatorControllerName)] = registerExternalAuthUserFacingConditionsDegradedAggregatorController()
	registry[strings.ToLower(externalauthdeletion.ExternalAuthClusterServiceDeleteDispatchControllerName)] = registerExternalAuthDeletionClusterServiceDeleteDispatchController()
	registry[strings.ToLower(externalauthdeletion.ExternalAuthDeletionClusterServiceIDClearerControllerName)] = registerExternalAuthClusterServiceIDClearerController()
	registry[strings.ToLower(externalauthdeletion.ExternalAuthChildResourcesCleanupControllerControllerName)] = registerExternalAuthChildResourcesCleanupController()
	registry[strings.ToLower(externalauthdeletion.ExternalAuthDeletionControllerControllerName)] = registerExternalAuthDeletionController()
	registry[strings.ToLower(externalauthupdate.ExternalAuthClusterServiceUpdateDispatchControllerName)] = registerExternalAuthClusterServiceUpdateDispatchController()
	registry[strings.ToLower(externalk8sresources.ExternalAuthDesiredHostedClusterControllerName)] = registerExternalAuthDesiredHostedClusterController()
	registry[strings.ToLower(externalk8sresources.ExternalAuthIssuerCertificateAuthorityConfigMapControllerName)] = registerExternalAuthIssuerCertificateAuthorityConfigMapController()
	registry[strings.ToLower(externalk8sresources.ExternalAuthConfidentialClientSecretControllerName)] = registerExternalAuthConfidentialClientSecretController()
}
