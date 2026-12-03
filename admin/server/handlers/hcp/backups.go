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

package hcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	velerov1api "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	"k8s.io/apimachinery/pkg/api/meta"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/kubeappliercosmosstorage"
	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/controllerutils"
	"github.com/Azure/ARO-HCP/internal/utils"
)

// BackupScheduleResponse is the JSON response for backup schedule endpoints.
type BackupScheduleResponse struct {
	State     coreapi.BackupScheduleState `json:"state"`
	Schedules []BackupScheduleDetail      `json:"schedules"`
}

// BackupScheduleDetail holds per-schedule status from the Velero Schedule ReadDesire.
type BackupScheduleDetail struct {
	Name           string `json:"name"`
	LastBackupTime string `json:"lastBackupTime,omitempty"`
	// Phase maps to Velero schedule.state.phase. Possible values "New", "Enabled", "FailedValidation"
	Phase string `json:"phase,omitempty"`
	// BackupExecutionState maps to Velero schedule.spec.pause. Possible values: "Active"(paused=false) and "Paused"(paused=true)
	BackupExecutionState BackupExecutionState `json:"backupExecutionState,omitempty"`
}

type BackupExecutionState string

const (
	BackupExecutionStateActive BackupExecutionState = "Active"
	BackupExecutionStatePaused BackupExecutionState = "Paused"
)

// BackupSchedulePatchRequest is the JSON body for PATCH backup schedule requests.
type BackupSchedulePatchRequest struct {
	State coreapi.BackupScheduleState `json:"state"`
}

// BackupSchedulePatchResponse is the JSON response for PATCH backup schedule requests.
type BackupSchedulePatchResponse struct {
	State coreapi.BackupScheduleState `json:"state"`
}

type clusterDetails struct {
	cluster                *coreapi.Cluster
	serviceProviderCluster *coreapi.ServiceProviderCluster
}

func getClusterDetails(
	request *http.Request,
	resourceDBClient corecosmosstorage.ResourcesDBClient,
) (*clusterDetails, error) {
	resourceID, err := utils.ResourceIDFromContext(request.Context())
	if err != nil {
		return nil, fmt.Errorf("failed to get resource ID: %w", err)
	}

	cluster, err := resourceDBClient.HCPClusters(resourceID.SubscriptionID, resourceID.ResourceGroupName).Get(request.Context(), resourceID.Name)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return nil, coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeResourceNotFound, "", "HCP %s not found", resourceID.String())
		}
		return nil, fmt.Errorf("failed to get HCP: %w", err)
	}

	serviceProviderCluster, err := resourceDBClient.ServiceProviderClusters(resourceID.SubscriptionID, resourceID.ResourceGroupName, resourceID.Name).Get(request.Context(), coreapi.ServiceProviderClusterResourceName)
	if err != nil {
		if cosmosstorageutils.IsNotFoundError(err) {
			return nil, coreapi.NewCloudError(http.StatusNotFound, coreapi.CloudErrorCodeResourceNotFound, "", "ServiceProviderCluster not found for %s", resourceID.String())
		}
		return nil, fmt.Errorf("failed to get ServiceProviderCluster: %w", err)
	}

	return &clusterDetails{
		cluster:                cluster,
		serviceProviderCluster: serviceProviderCluster,
	}, nil
}

// HCPGetBackupScheduleHandler handles GET requests for backup schedule.
type HCPGetBackupScheduleHandler struct {
	resourcesDBClient    corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients
}

// NewHCPGetBackupScheduleHandler creates a new backup schedule GET handler.
func NewHCPGetBackupScheduleHandler(resourcesDBClient corecosmosstorage.ResourcesDBClient, kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients) *HCPGetBackupScheduleHandler {
	return &HCPGetBackupScheduleHandler{
		resourcesDBClient:    resourcesDBClient,
		kubeApplierDBClients: kubeApplierDBClients,
	}
}

func (h *HCPGetBackupScheduleHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) error {
	clusterDetails, err := getClusterDetails(request, h.resourcesDBClient)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to resolve HCP context: %w", err))
	}

	state := clusterDetails.serviceProviderCluster.Spec.BackupScheduleState
	if state == "" {
		state = coreapi.BackupScheduleStateEnabled
	}

	response := BackupScheduleResponse{
		State:     state,
		Schedules: []BackupScheduleDetail{},
	}

	if clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"management cluster placement not resolved for cluster %s", clusterDetails.cluster.ResourceID.String())
	}

	kubeApplierClient, err := h.kubeApplierDBClients.For(request.Context(), clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier client: %w", err))
	}
	if kubeApplierClient == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"kube-applier client not available for management cluster %s", clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID.String())
	}

	readDesireCRUD, err := kubeApplierClient.ReadDesiresForCluster(clusterDetails.cluster.ResourceID.SubscriptionID, clusterDetails.cluster.ResourceID.ResourceGroupName, clusterDetails.cluster.ResourceID.Name)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ReadDesire CRUD: %w", err))
	}

	iterator, err := readDesireCRUD.List(request.Context(), nil)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list ReadDesires: %w", err))
	}

	for _, readDesire := range iterator.Items(request.Context()) {
		if readDesire == nil || readDesire.ResourceID == nil {
			continue
		}
		if _, ok := readDesire.Tags[backup.DesireTagKeySchedule]; !ok {
			continue
		}
		detail := BackupScheduleDetail{Name: readDesire.Spec.TargetItem.Name}
		if readDesire.Status.KubeContent != nil && readDesire.Status.KubeContent.Raw != nil {
			var schedule velerov1api.Schedule
			err := json.Unmarshal(readDesire.Status.KubeContent.Raw, &schedule)
			if err != nil {
				return utils.TrackError(fmt.Errorf("failed to unmarshal Schedule: %w", err))
			}
			if schedule.Status.LastBackup != nil {
				detail.LastBackupTime = schedule.Status.LastBackup.Time.UTC().Format(time.RFC3339)
			}
			detail.Phase = string(schedule.Status.Phase)
			if schedule.Spec.Paused {
				detail.BackupExecutionState = BackupExecutionStatePaused
			} else {
				detail.BackupExecutionState = BackupExecutionStateActive
			}
		}
		response.Schedules = append(response.Schedules, detail)
	}
	if err := iterator.GetError(); err != nil {
		return utils.TrackError(fmt.Errorf("failed to iterate ReadDesires: %w", err))
	}

	_, err = coreapihelpers.WriteJSONResponse(writer, http.StatusOK, response)
	return utils.TrackError(err)
}

// HCPPatchBackupScheduleHandler handles PATCH requests to update backup schedule state.
type HCPPatchBackupScheduleHandler struct {
	resourcesDBClient corecosmosstorage.ResourcesDBClient
}

// NewHCPPatchBackupScheduleHandler creates a new backup schedule PATCH handler.
func NewHCPPatchBackupScheduleHandler(resourcesDBClient corecosmosstorage.ResourcesDBClient) *HCPPatchBackupScheduleHandler {
	return &HCPPatchBackupScheduleHandler{resourcesDBClient: resourcesDBClient}
}

func (h *HCPPatchBackupScheduleHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) error {
	var patch BackupSchedulePatchRequest
	if err := json.NewDecoder(request.Body).Decode(&patch); err != nil {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "", "invalid JSON body: %v", err)
	}

	if patch.State != coreapi.BackupScheduleStateEnabled && patch.State != coreapi.BackupScheduleStateDisabled {
		return coreapi.NewCloudError(http.StatusBadRequest, coreapi.CloudErrorCodeInvalidRequestContent, "", "invalid state %q: must be %q or %q", patch.State, coreapi.BackupScheduleStateEnabled, coreapi.BackupScheduleStateDisabled)
	}

	clusterDetails, err := getClusterDetails(request, h.resourcesDBClient)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to resolve HCP context: %w", err))
	}

	clusterDetails.serviceProviderCluster.Spec.BackupScheduleState = patch.State

	serviceProviderClusterCRUD := h.resourcesDBClient.ServiceProviderClusters(clusterDetails.cluster.ResourceID.SubscriptionID, clusterDetails.cluster.ResourceID.ResourceGroupName, clusterDetails.cluster.ResourceID.Name)
	serviceProviderCluster, err := serviceProviderClusterCRUD.Replace(request.Context(), clusterDetails.serviceProviderCluster, nil)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to update backup state: %w", err))
	}

	response := BackupSchedulePatchResponse{
		State: serviceProviderCluster.Spec.BackupScheduleState,
	}

	_, err = coreapihelpers.WriteJSONResponse(writer, http.StatusOK, response)
	return utils.TrackError(err)
}

// OnDemandBackupResponse is the JSON response for on-demand backup list endpoints.
type OnDemandBackupResponse struct {
	Backups []OnDemandBackupDetail `json:"backups"`
}

// OnDemandBackupDetail holds per-backup status from the Velero Backup ReadDesire.
type OnDemandBackupDetail struct {
	Name              string `json:"name"`
	Phase             string `json:"phase,omitempty"`
	KMSKeyFingerprint string `json:"kmsKeyFingerprint,omitempty"`
	StartTime         string `json:"startTime,omitempty"`
	CompletionTime    string `json:"completionTime,omitempty"`
}

// HCPPostOnDemandBackupHandler creates an on-demand Velero Backup for a cluster.
type HCPPostOnDemandBackupHandler struct {
	resourcesDBClient    corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients
}

func NewHCPPostOnDemandBackupHandler(resourcesDBClient corecosmosstorage.ResourcesDBClient, kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients) *HCPPostOnDemandBackupHandler {
	return &HCPPostOnDemandBackupHandler{
		resourcesDBClient:    resourcesDBClient,
		kubeApplierDBClients: kubeApplierDBClients,
	}
}

func (h *HCPPostOnDemandBackupHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) error {
	ctx := request.Context()

	details, err := getClusterDetails(request, h.resourcesDBClient)
	if err != nil {
		return utils.TrackError(err)
	}
	cluster, spc := details.cluster, details.serviceProviderCluster

	if cluster.ServiceProviderProperties.DeletionTimestamp != nil {
		return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "", "HCP cluster is being deleted")
	}
	if err := checkNoRecoveryInFlight(spc); err != nil {
		return err
	}

	if spc.Status.ManagementClusterResourceID == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"management cluster placement not resolved for cluster %s", cluster.ResourceID.String())
	}
	if spc.Status.HostedClusterNamespace == "" || spc.Status.ControlPlaneNamespace == "" {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"control plane namespaces not resolved for cluster %s", cluster.ResourceID.String())
	}

	kubeApplierClient, err := h.kubeApplierDBClients.For(ctx, spc.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier client: %w", err))
	}
	if kubeApplierClient == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"kube-applier client not available for management cluster %s", spc.Status.ManagementClusterResourceID.String())
	}
	resourceID := cluster.ResourceID
	applyDesireCRUD, err := kubeApplierClient.ApplyDesiresForCluster(resourceID.SubscriptionID, resourceID.ResourceGroupName, resourceID.Name)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ApplyDesire CRUD: %w", err))
	}
	readDesireCRUD, err := kubeApplierClient.ReadDesiresForCluster(resourceID.SubscriptionID, resourceID.ResourceGroupName, resourceID.Name)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ReadDesire CRUD: %w", err))
	}

	hostedClusterReadDesire, err := readDesireCRUD.Get(ctx, kubeapplierapi.ReadDesireNameReadonlyHostedCluster)
	if err != nil && !cosmosstorageutils.IsNotFoundError(err) {
		return utils.TrackError(fmt.Errorf("failed to get HostedCluster ReadDesire: %w", err))
	}
	if hostedClusterReadDesire == nil || cosmosstorageutils.IsNotFoundError(err) {
		return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
			"cannot take a backup now: HostedCluster ReadDesire is not available yet")
	}

	observed := meta.IsStatusConditionTrue(hostedClusterReadDesire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessful)
	if hostedClusterReadDesire.Status.KubeContent == nil || len(hostedClusterReadDesire.Status.KubeContent.Raw) == 0 {
		return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
			"cannot take a backup now: HostedCluster ReadDesire has no kubeContent")
	}
	hostedCluster := &hyperv1beta1.HostedCluster{}
	if err := json.Unmarshal(hostedClusterReadDesire.Status.KubeContent.Raw, hostedCluster); err != nil {
		return utils.TrackError(fmt.Errorf("failed to unmarshal HostedCluster from ReadDesire kubeContent: %w", err))
	}
	if !observed {
		return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "",
			"cannot take a backup now: waiting for an observed HostedCluster")
	}

	// Reject a second request while creation is still pending. The controller
	// purges the ApplyDesire once the Backup is observed, so this
	// clears itself without any stored request state.
	inFlight, err := inFlightRequestedBackupName(ctx, applyDesireCRUD)
	if err != nil {
		return err
	}
	if inFlight != "" {
		return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "", "backup already in progress (desire: %s)", inFlight)
	}

	name := "backup-" + uuid.NewString()
	veleroBackup := backup.NewBackup(
		name,
		resourceID.String(),
		backup.ActiveKMSKeyFingerprint(hostedCluster),
		spc.Status.HostedClusterNamespace,
		spc.Status.ControlPlaneNamespace,
		backup.OnDemandBackupTTL,
	)

	applyDesire, err := backup.BuildBackupApplyDesire(
		resourceID.SubscriptionID, resourceID.ResourceGroupName, resourceID.Name,
		spc.Status.ManagementClusterResourceID, veleroBackup,
		backup.OnDemandBackupControllerName,
	)
	if err != nil {
		return utils.TrackError(err)
	}
	// The syncer creates missing on demand backup ReadDesires
	if _, err := applyDesireCRUD.Create(ctx, applyDesire, nil); err != nil {
		if cosmosstorageutils.IsConflictError(err) {
			return coreapi.NewCloudError(http.StatusConflict, coreapi.CloudErrorCodeConflict, "", "backup already in progress (desire: %s)", applyDesire.ResourceID.Name)
		}
		return utils.TrackError(fmt.Errorf("failed to create backup ApplyDesire: %w", err))
	}
	_, err = coreapihelpers.WriteJSONResponse(writer, http.StatusOK, OnDemandBackupDetail{Name: name, Phase: "Pending"})
	return utils.TrackError(err)
}

// inFlightRequestedBackupName returns the name of an existing admin-requested
// backup ApplyDesire, or "" when none is outstanding.
//
// Ownership, not the tag, is what scopes this to admin-requested backups: a
// key-rotation backup carries the same tag but is not an outstanding request,
// and must not make this endpoint reject one.
func inFlightRequestedBackupName(
	ctx context.Context,
	applyDesireCRUD cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire],
) (string, error) {
	iterator, err := applyDesireCRUD.List(ctx, nil)
	if err != nil {
		return "", utils.TrackError(fmt.Errorf("failed to list ApplyDesires: %w", err))
	}
	for _, applyDesire := range iterator.Items(ctx) {
		if applyDesire == nil || applyDesire.ResourceID == nil {
			continue
		}
		if backup.OwnsBackupDesire(applyDesire.Tags, backup.OnDemandBackupControllerName) {
			return applyDesire.ResourceID.Name, nil
		}
	}
	if err := iterator.GetError(); err != nil {
		return "", utils.TrackError(fmt.Errorf("failed to iterate ApplyDesires: %w", err))
	}
	return "", nil
}

// HCPGetOnDemandBackupsHandler handles GET requests for on-demand backups.
type HCPGetOnDemandBackupsHandler struct {
	resourcesDBClient    corecosmosstorage.ResourcesDBClient
	kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients
}

// NewHCPGetOnDemandBackupsHandler creates a new on-demand backup GET handler.
func NewHCPGetOnDemandBackupsHandler(resourcesDBClient corecosmosstorage.ResourcesDBClient, kubeApplierDBClients kubeappliercosmosstorage.KubeApplierDBClients) *HCPGetOnDemandBackupsHandler {
	return &HCPGetOnDemandBackupsHandler{
		resourcesDBClient:    resourcesDBClient,
		kubeApplierDBClients: kubeApplierDBClients,
	}
}

func (h *HCPGetOnDemandBackupsHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) error {
	clusterDetails, err := getClusterDetails(request, h.resourcesDBClient)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to resolve HCP context: %w", err))
	}

	response := OnDemandBackupResponse{
		Backups: []OnDemandBackupDetail{},
	}

	if clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"management cluster placement not resolved for cluster %s", clusterDetails.cluster.ResourceID.String())
	}

	kubeApplierClient, err := h.kubeApplierDBClients.For(request.Context(), clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get kube-applier client: %w", err))
	}
	if kubeApplierClient == nil {
		return coreapi.NewCloudError(http.StatusPreconditionFailed, coreapi.CloudErrorCodeInvalidResource, "",
			"kube-applier client not available for management cluster %s", clusterDetails.serviceProviderCluster.Status.ManagementClusterResourceID.String())
	}

	readDesireCRUD, err := kubeApplierClient.ReadDesiresForCluster(clusterDetails.cluster.ResourceID.SubscriptionID, clusterDetails.cluster.ResourceID.ResourceGroupName, clusterDetails.cluster.ResourceID.Name)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to get ReadDesire CRUD: %w", err))
	}

	iterator, err := readDesireCRUD.List(request.Context(), nil)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to list ReadDesires: %w", err))
	}

	for _, readDesire := range iterator.Items(request.Context()) {
		if readDesire == nil || readDesire.ResourceID == nil {
			continue
		}
		// Both flows are in scope here: an operator listing a cluster's backups
		// wants the key-rotation ones as well as the ones they asked for.
		if !backup.IsBackupDesire(readDesire.Tags) {
			continue
		}
		backupName := strings.TrimPrefix(readDesire.ResourceID.Name, backup.OndemandBackupDesireNamePrefix)
		detail := OnDemandBackupDetail{Name: backupName}
		if readDesire.Status.KubeContent != nil && readDesire.Status.KubeContent.Raw != nil {
			var veleroBackup velerov1api.Backup
			if err := json.Unmarshal(readDesire.Status.KubeContent.Raw, &veleroBackup); err != nil {
				return utils.TrackError(fmt.Errorf("failed to unmarshal Backup: %w", err))
			}
			detail.Phase = string(veleroBackup.Status.Phase)
			detail.KMSKeyFingerprint = veleroBackup.Annotations[controllerutils.HcpClusterKmsKeyFingerprintAnnotation]
			if veleroBackup.Status.StartTimestamp != nil {
				detail.StartTime = veleroBackup.Status.StartTimestamp.Time.UTC().Format(time.RFC3339)
			}
			if veleroBackup.Status.CompletionTimestamp != nil {
				detail.CompletionTime = veleroBackup.Status.CompletionTimestamp.Time.UTC().Format(time.RFC3339)
			}
		}
		response.Backups = append(response.Backups, detail)
	}
	if err := iterator.GetError(); err != nil {
		return utils.TrackError(fmt.Errorf("failed to iterate ReadDesires: %w", err))
	}

	_, writeErr := coreapihelpers.WriteJSONResponse(writer, http.StatusOK, response)
	return utils.TrackError(writeErr)
}
