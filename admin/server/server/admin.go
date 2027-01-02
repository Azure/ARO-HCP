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

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/set"

	"github.com/Azure/azure-kusto-go/kusto"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/alertprocessingrules/armalertprocessingrules"

	"github.com/Azure/ARO-HCP/admin/server/handlers/alertmanagement"
	"github.com/Azure/ARO-HCP/admin/server/handlers/cosmosdump"
	deploymentstackdesirehandlers "github.com/Azure/ARO-HCP/admin/server/handlers/deploymentstackdesire"
	"github.com/Azure/ARO-HCP/admin/server/handlers/hcp"
	breakglasshandlers "github.com/Azure/ARO-HCP/admin/server/handlers/hcp/breakglass"
	hcpresourcerequirementshandlers "github.com/Azure/ARO-HCP/admin/server/handlers/hcpresourcerequirements"
	stamphandlers "github.com/Azure/ARO-HCP/admin/server/handlers/stamp"
	"github.com/Azure/ARO-HCP/admin/server/middleware"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/azureresourcescosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/fleetcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/internal/audit"
	"github.com/Azure/ARO-HCP/internal/errorutils"
	"github.com/Azure/ARO-HCP/internal/fpa"
	"github.com/Azure/ARO-HCP/internal/ocm"
	"github.com/Azure/ARO-HCP/internal/utils"
	sessiongatev1alpha1 "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/clientset/versioned/typed/sessiongate/v1alpha1"
	sessiongatelisterv1alpha1 "github.com/Azure/ARO-HCP/sessiongate/pkg/generated/listers/sessiongate/v1alpha1"
)

type AdminAPI struct {
	clustersServiceClient  ocm.ClusterServiceClientSpec
	resourcesDBClient      corecosmosstorage.ResourcesDBClient
	fleetDBClient          fleetcosmosstorage.FleetDBClient
	kustoClient            *kusto.Client
	fpaCredentialRetriever fpa.FirstPartyApplicationTokenCredentialRetriever

	location string

	listener        net.Listener
	metricsListener net.Listener
	server          http.Server
	metricsServer   http.Server
}

func NewAdminAPI(
	logger logr.Logger,
	location string,
	listener net.Listener,
	metricsListener net.Listener,
	resourcesDBClient corecosmosstorage.ResourcesDBClient,
	billingDBClient billingcosmosstorage.BillingDBClient,
	fleetDBClient fleetcosmosstorage.FleetDBClient,
	azureResourcesDBClient azureresourcescosmosstorage.AzureResourcesDBClient,
	clustersServiceClient ocm.ClusterServiceClientSpec,
	kustoClient *kusto.Client,
	fpaCredentialRetriever fpa.FirstPartyApplicationTokenCredentialRetriever,
	auditClient audit.Client,
	sessionClient sessiongatev1alpha1.SessionInterface,
	sessionLister sessiongatelisterv1alpha1.SessionNamespaceLister,
	minSessionTTL time.Duration,
	maxSessionTTL time.Duration,
	allowedBreakglassGroups set.Set[string],
	gatherer prometheus.Gatherer,
	metricsRegisterer prometheus.Registerer,
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients,
	alertProcessingRulesClient *armalertprocessingrules.Client,
	alertProcessingRulesResourceGroup string,
	alertProcessingRulesScopes []string,
) *AdminAPI {
	// Pre-mux middleware (runs on all admin routes before pattern matching)
	middlewareMux := middleware.NewMiddlewareMux(
		middleware.NewMiddlewareMetrics(metricsRegisterer).HandleRequest,
		middleware.MiddlewareLogger,
		middleware.MiddlewareLowercase,
		middleware.NewMiddlewareAudit(auditClient).HandleRequest,
		middleware.MiddlewareClientPrincipal,
	)

	// HCP resource routes
	hcpMiddleware := middleware.NewMiddleware(
		middleware.MiddlewareHCPResourceID,
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("POST", "/breakglass"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(breakglasshandlers.NewHCPBreakglassSessionCreationHandler(resourcesDBClient, fleetDBClient, sessionClient, allowedBreakglassGroups, minSessionTTL, maxSessionTTL).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/breakglass/{sessionName}/kubeconfig"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(breakglasshandlers.NewHCPBreakglassSessionKubeconfigHandler(sessionLister, sessionClient).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/cosmosdump"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(cosmosdump.NewCosmosDumpHandler(resourcesDBClient).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/billingdump"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(cosmosdump.NewBillingDumpHandler(resourcesDBClient, billingDBClient).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/serialconsole"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPSerialConsoleHandler(resourcesDBClient, fpaCredentialRetriever).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("POST", "/desiredcontrolplanesize"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPDesiredControlPlaneSizeHandler(resourcesDBClient).ServeHTTP)),
	)
	// Per-cluster pin: use when a single HCP cluster needs an immediate hold or
	// rollback (ForcedClusterDesiredVersion applies Spec.PinnedVersion). Prefer
	// the channel-wide progressive or bulk endpoints under /versionrollouts/
	// when the whole fleet (or many clusters) should move together.
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("POST", "/controlplaneversionpin"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPVersionPinHandler(resourcesDBClient).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/backupschedules"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPGetBackupScheduleHandler(resourcesDBClient, kubeApplierDBClients).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("PATCH", "/backupschedules"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPPatchBackupScheduleHandler(resourcesDBClient).ServeHTTP)),
	)
	middlewareMux.Handle(
		middleware.V1HCPResourcePattern("GET", "/backups"),
		hcpMiddleware.HandlerFunc(errorutils.ReportError(hcp.NewHCPGetOnDemandBackupsHandler(resourcesDBClient, kubeApplierDBClients).ServeHTTP)),
	)

	// Fleet version management routes
	// Progressive channel-wide pin: z-stream rollout advances clusters to the
	// pinned version through the usual gates; initial install and minor upgrade
	// honor it as well.
	middlewareMux.Handle("POST /admin/v1/versionrollouts/{channel}/pinnedversion",
		errorutils.ReportError(hcp.NewRolloutVersionPinHandler(fleetDBClient).ServeHTTP))
	// Immediate bulk pin: applies Spec.PinnedVersion to existing clusters in the
	// channel right away when progressive rollout is not enough.
	middlewareMux.Handle("POST /admin/v1/versionrollouts/{channel}/controlplaneversionpin",
		errorutils.ReportError(hcp.NewFleetControlPlaneVersionPinHandler(resourcesDBClient).ServeHTTP))

	// DeploymentStackDesire admin overrides. Each endpoint sets or clears one
	// Spec.AdminOverrides field on the desires selected by the request body, either one
	// desire by resource ID or every desire with a given type and name in the region.
	middlewareMux.Handle("POST /admin/v1/deploymentstackdesires/reconcilebehavioroverride",
		errorutils.ReportError(deploymentstackdesirehandlers.NewReconcileBehaviorOverrideHandler(azureResourcesDBClient).ServeHTTP))
	middlewareMux.Handle("POST /admin/v1/deploymentstackdesires/bypassstackoutofsyncerroroverride",
		errorutils.ReportError(deploymentstackdesirehandlers.NewBypassStackOutOfSyncErrorOverrideHandler(azureResourcesDBClient).ServeHTTP))

	// Stamp management routes
	middlewareMux.Handle("GET /admin/v1/stamps",
		errorutils.ReportError(stamphandlers.NewStampListHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("GET /admin/v1/stamps/{stampIdentifier}",
		errorutils.ReportError(stamphandlers.NewStampGetHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("GET /admin/v1/stamps/{stampIdentifier}/managementclusters/{managementClusterName}",
		errorutils.ReportError(stamphandlers.NewManagementClusterGetHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("GET /admin/v1/stamps/{stampIdentifier}/managementclusters/{managementClusterName}/scheduling",
		errorutils.ReportError(stamphandlers.NewManagementClusterSchedulingGetHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("PUT /admin/v1/stamps/{stampIdentifier}/managementclusters/{managementClusterName}/schedulingpolicy",
		errorutils.ReportError(stamphandlers.NewManagementClusterSchedulingPolicyPutHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("POST /admin/v1/stamps/{stampIdentifier}/approval",
		errorutils.ReportError(stamphandlers.NewStampApprovalHandler(fleetDBClient).ServeHTTP))
	middlewareMux.Handle("GET /admin/v1/hcpresourcerequirements/{name}",
		errorutils.ReportError(hcpresourcerequirementshandlers.NewHCPResourceRequirementsGetHandler(fleetDBClient).ServeHTTP))

	// Alert processing rules routes (registered only when the feature is configured).
	if alertProcessingRulesClient != nil {
		middlewareMux.Handle("GET /admin/v1/alertprocessingrules",
			errorutils.ReportError(alertmanagement.NewAlertProcessingRuleListHandler(alertProcessingRulesClient, alertProcessingRulesResourceGroup).ServeHTTP))
		middlewareMux.Handle("GET /admin/v1/alertprocessingrules/{name}",
			errorutils.ReportError(alertmanagement.NewAlertProcessingRuleGetHandler(alertProcessingRulesClient, alertProcessingRulesResourceGroup).ServeHTTP))
		middlewareMux.Handle("PUT /admin/v1/alertprocessingrules/{name}",
			errorutils.ReportError(alertmanagement.NewAlertProcessingRulePutHandler(alertProcessingRulesClient, alertProcessingRulesResourceGroup, alertProcessingRulesScopes).ServeHTTP))
		middlewareMux.Handle("DELETE /admin/v1/alertprocessingrules/{name}",
			errorutils.ReportError(alertmanagement.NewAlertProcessingRuleDeleteHandler(alertProcessingRulesClient, alertProcessingRulesResourceGroup).ServeHTTP))
	}

	// Top-level mux (healthz bypasses all middleware)
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /healthz/ready", healthzReadyHandler)
	apiMux.HandleFunc("GET /healthz/live", healthzLiveHandler)
	apiMux.HandleFunc("/", middlewareMux.ServeHTTP)

	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))
	// keeping these handlers on the metrics mux/listener during the migration to the api mux/listener
	// remove once we can shift the deployment health checks to the other port
	metricsMux.HandleFunc("GET /healthz/ready", healthzReadyHandler)
	metricsMux.HandleFunc("GET /healthz/live", healthzLiveHandler)

	return &AdminAPI{
		location:        location,
		listener:        listener,
		metricsListener: metricsListener,
		server: http.Server{
			BaseContext: func(net.Listener) context.Context {
				ctx := context.Background()
				ctx = utils.ContextWithLogger(ctx, logger)
				return ctx
			},
			Handler: apiMux,
		},
		metricsServer: http.Server{
			BaseContext: func(net.Listener) context.Context {
				return utils.ContextWithLogger(context.Background(), logger)
			},
			Handler: metricsMux,
		},
		resourcesDBClient:      resourcesDBClient,
		fleetDBClient:          fleetDBClient,
		clustersServiceClient:  clustersServiceClient,
		kustoClient:            kustoClient,
		fpaCredentialRetriever: fpaCredentialRetriever,
	}
}

func (a *AdminAPI) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer func() {
		cancel(fmt.Errorf("run returned"))

		// always attempt a graceful shutdown, a double ctrl+c exits the process
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 31*time.Second)
		defer shutdownCancel()
		_ = a.server.Shutdown(shutdownCtx)
		_ = a.metricsServer.Shutdown(shutdownCtx)
	}()

	if len(a.location) == 0 {
		panic("location must be set")
	}

	logger := utils.LoggerFromContext(ctx)
	logger.Info(fmt.Sprintf("listening on %s", a.listener.Addr().String()))
	logger.Info(fmt.Sprintf("metrics listening on %s", a.metricsListener.Addr().String()))

	errCh := make(chan error, 2)
	wg := sync.WaitGroup{}
	wg.Add(2)
	go func() {
		defer utilruntime.HandleCrash()
		defer wg.Done()
		errCh <- a.server.Serve(a.listener)
	}()
	go func() {
		defer utilruntime.HandleCrash()
		defer wg.Done()
		errCh <- a.metricsServer.Serve(a.metricsListener)
	}()

	<-ctx.Done()

	// always attempt a graceful shutdown, a double ctrl+c exits the process
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 31*time.Second)
	defer shutdownCancel()
	if err := a.server.Shutdown(shutdownCtx); err != nil {
		logger.Error(err, "failed to shutdown http server")
	}
	if err := a.metricsServer.Shutdown(shutdownCtx); err != nil {
		logger.Error(err, "failed to shutdown metrics server")
	}

	wg.Wait()
	close(errCh)
	errs := []error{}
	for err := range errCh {
		if err != nil {
			logger.Info("go func completed", "message", err.Error())
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func healthzReadyHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready"))
}

func healthzLiveHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("live"))
}
