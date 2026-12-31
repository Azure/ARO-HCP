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
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/onsi/ginkgo/v2"

	"sigs.k8s.io/yaml"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/test/pkg/filelock"
	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	"github.com/Azure/ARO-HCP/test/util/mipool"
)

const (
	UsePooledIdentitiesEnvvar = "POOLED_IDENTITIES"
	E2ECustomRolePrefix       = "E2E-Test-CustomRole-"
)

// ErrNotEnoughFreeIdentityContainers is returned when a reservation request
// asks for more identity containers than are currently free in the pool.
var ErrNotEnoughFreeIdentityContainers = errors.New("not enough free identity containers")

// well-known MSI role names
const (
	ClusterApiAzureMiName        = "cluster-api-azure"
	ControlPlaneMiName           = "control-plane"
	CloudControllerManagerMiName = "cloud-controller-manager"
	IngressMiName                = "ingress"
	DiskCsiDriverMiName          = "disk-csi-driver"
	FileCsiDriverMiName          = "file-csi-driver"
	ImageRegistryMiName          = "image-registry"
	CloudNetworkConfigMiName     = "cloud-network-config"
	KmsMiName                    = "kms"
	DpDiskCsiDriverMiName        = "dp-disk-csi-driver"
	DpFileCsiDriverMiName        = "dp-file-csi-driver"
	DpImageRegistryMiName        = "dp-image-registry"
	ServiceManagedIdentityName   = "service"
	DpAutoNodeMiName             = "dp-autonode"
)

type LeasedIdentityPool struct {
	ResourceGroupName string     `json:"resourceGroup"`
	Identities        Identities `json:"identities"`
}

type Identities struct {
	ClusterApiAzureMiName        string `json:"clusterApiAzureMiName"`
	ControlPlaneMiName           string `json:"controlPlaneMiName"`
	CloudControllerManagerMiName string `json:"cloudControllerManagerMiName"`
	IngressMiName                string `json:"ingressMiName"`
	DiskCsiDriverMiName          string `json:"diskCsiDriverMiName"`
	FileCsiDriverMiName          string `json:"fileCsiDriverMiName"`
	ImageRegistryMiName          string `json:"imageRegistryMiName"`
	CloudNetworkConfigMiName     string `json:"cloudNetworkConfigMiName"`
	KmsMiName                    string `json:"kmsMiName"`
	DpDiskCsiDriverMiName        string `json:"dpDiskCsiDriverMiName"`
	DpFileCsiDriverMiName        string `json:"dpFileCsiDriverMiName"`
	DpImageRegistryMiName        string `json:"dpImageRegistryMiName"`
	ServiceManagedIdentityName   string `json:"serviceManagedIdentityName"`
	// DpAutoNodeMiName is not in ToSlice(): the pool-provisioning rollout keeps it out of the
	// mandatory admission/validation inventory until all pools have been re-provisioned.
	DpAutoNodeMiName string `json:"dpAutoNodeMiName"`
}

func (i Identities) ToSlice() []string {
	return []string{
		i.ClusterApiAzureMiName,
		i.ControlPlaneMiName,
		i.CloudControllerManagerMiName,
		i.IngressMiName,
		i.DiskCsiDriverMiName,
		i.FileCsiDriverMiName,
		i.ImageRegistryMiName,
		i.CloudNetworkConfigMiName,
		i.KmsMiName,
		i.DpDiskCsiDriverMiName,
		i.DpFileCsiDriverMiName,
		i.DpImageRegistryMiName,
		i.ServiceManagedIdentityName,
	}
}

func NewDefaultIdentities() Identities {
	return Identities{
		ClusterApiAzureMiName:        ClusterApiAzureMiName,
		ControlPlaneMiName:           ControlPlaneMiName,
		CloudControllerManagerMiName: CloudControllerManagerMiName,
		IngressMiName:                IngressMiName,
		DiskCsiDriverMiName:          DiskCsiDriverMiName,
		FileCsiDriverMiName:          FileCsiDriverMiName,
		ImageRegistryMiName:          ImageRegistryMiName,
		CloudNetworkConfigMiName:     CloudNetworkConfigMiName,
		KmsMiName:                    KmsMiName,
		DpDiskCsiDriverMiName:        DpDiskCsiDriverMiName,
		DpFileCsiDriverMiName:        DpFileCsiDriverMiName,
		DpImageRegistryMiName:        DpImageRegistryMiName,
		ServiceManagedIdentityName:   ServiceManagedIdentityName,
		DpAutoNodeMiName:             DpAutoNodeMiName,
	}
}

// OptionalIdentityNames lists managed identity names that are not yet required
// in the e2e MSI pool. NewDefaultIdentities().ToSlice() excludes these names.
// Pool resource groups can contain some, all, or none of these identities.
//
// compareIdentityPoolInventory must accept these names and report all other
// unknown names as unexpected.
//
// When an identity is in every pool resource group, add its name to ToSlice()
// and remove it from this list in the same change. This makes the identity required.
func OptionalIdentityNames() []string {
	return []string{
		DpAutoNodeMiName,
	}
}

func NewDefaultIdentitiesWithSuffix(suffix string) Identities {
	return Identities{
		ClusterApiAzureMiName:        fmt.Sprintf("%s-%s", ClusterApiAzureMiName, suffix),
		ControlPlaneMiName:           fmt.Sprintf("%s-%s", ControlPlaneMiName, suffix),
		CloudControllerManagerMiName: fmt.Sprintf("%s-%s", CloudControllerManagerMiName, suffix),
		IngressMiName:                fmt.Sprintf("%s-%s", IngressMiName, suffix),
		DiskCsiDriverMiName:          fmt.Sprintf("%s-%s", DiskCsiDriverMiName, suffix),
		FileCsiDriverMiName:          fmt.Sprintf("%s-%s", FileCsiDriverMiName, suffix),
		ImageRegistryMiName:          fmt.Sprintf("%s-%s", ImageRegistryMiName, suffix),
		CloudNetworkConfigMiName:     fmt.Sprintf("%s-%s", CloudNetworkConfigMiName, suffix),
		KmsMiName:                    fmt.Sprintf("%s-%s", KmsMiName, suffix),
		DpDiskCsiDriverMiName:        fmt.Sprintf("%s-%s", DpDiskCsiDriverMiName, suffix),
		DpFileCsiDriverMiName:        fmt.Sprintf("%s-%s", DpFileCsiDriverMiName, suffix),
		DpImageRegistryMiName:        fmt.Sprintf("%s-%s", DpImageRegistryMiName, suffix),
		ServiceManagedIdentityName:   fmt.Sprintf("%s-%s", ServiceManagedIdentityName, suffix),
		DpAutoNodeMiName:             fmt.Sprintf("%s-%s", DpAutoNodeMiName, suffix),
	}
}

func (tc *perItOrDescribeTestContext) UsePooledIdentities() bool {
	return tc.perBinaryInvocationTestContext.UsePooledIdentities()
}

// ResolveIdentitiesForTemplate returns the identities object and the
// usePooledIdentities flag for parent Bicep templates which accept
// "identities" and "usePooledIdentities" parameters. This includes both
// templates invoked via CreateBicepTemplateAndWait and tests that call the ARM
// deployments client directly (e.g. BeginCreateOrUpdate) but still pass these
// two parameters into the template.
// In pooled mode it leases the next available identity container; otherwise it
// uses the provided resource group and well-known identity names.
func (tc *perItOrDescribeTestContext) ResolveIdentitiesForTemplate(resourceGroupName string) (LeasedIdentityPool, bool, error) {

	if !tc.UsePooledIdentities() {
		return LeasedIdentityPool{
			ResourceGroupName: resourceGroupName,
			Identities:        NewDefaultIdentities(),
		}, false, nil
	}

	leased, err := tc.getLeasedIdentities()
	if err != nil {
		return LeasedIdentityPool{}, false, err
	}

	return leased, true, nil
}

// DeployManagedIdentities runs the managed-identities.bicep module as a
// subscription-scoped deployment. It is used in tests which either:
//  1. Deploy managed-identities.json directly as a standalone deployment, or
//  2. Call CreateClusterCustomerResources, which orchestrates customer-infra
//     and then invokes this helper to configure managed identities.
//
// Parent Bicep templates (e.g. demo.json, cluster-only.json, etc.) that already
// wire the managed-identities module internally should not call this helper
// directly; instead they should use ResolveIdentitiesForTemplate to obtain the
// identities object and usePooledIdentities flag for their parameters.
func (tc *perItOrDescribeTestContext) DeployManagedIdentities(
	ctx context.Context,
	clusterName string,
	rbacScope RBACScope,
	opts ...BicepDeploymentOption,
) (*armresources.DeploymentExtended, error) {

	cfg := &bicepDeploymentConfig{
		scope:      BicepDeploymentScopeSubscription,
		timeout:    45 * time.Minute,
		parameters: map[string]interface{}{},
	}
	for _, opt := range opts {
		opt(cfg)
	}

	if cfg.scope == BicepDeploymentScopeResourceGroup {
		return nil, fmt.Errorf("DeployManagedIdentities cannot be called with BicepDeploymentScopeResourceGroup")
	}

	if cfg.deploymentName == "" {
		cfg.deploymentName = fmt.Sprintf("mi-%s", cfg.resourceGroup)
	}

	msiRGName := cfg.resourceGroup
	var identities Identities
	usePooled := false

	if cfg.identityPool != nil {
		usePooled = true
		msiRGName = cfg.identityPool.ResourceGroupName
		identities = cfg.identityPool.Identities
	} else if tc.UsePooledIdentities() {
		usePooled = true
		msiPool, err := tc.getLeasedIdentities()
		if err != nil {
			return nil, fmt.Errorf("failed to get leased MSIs: %w", err)
		}
		msiRGName = msiPool.ResourceGroupName
		identities = msiPool.Identities
	} else {
		identities = NewDefaultIdentitiesWithSuffix(clusterName)
	}

	parameters := map[string]interface{}{
		"nsgName":                  cfg.parameters["nsgName"],
		"vnetName":                 cfg.parameters["vnetName"],
		"subnetName":               cfg.parameters["subnetName"],
		"keyVaultName":             cfg.parameters["keyVaultName"],
		"useMsiPool":               usePooled,
		"clusterResourceGroupName": cfg.resourceGroup,
		"msiResourceGroupName":     msiRGName,
		"identities":               identities,
		"rbacScope":                rbacScope,
		"clusterName":              clusterName,
	}

	deploymentResult, err := tc.CreateBicepTemplateAndWait(ctx,
		WithTemplateFromBytes(cfg.template),
		WithScope(cfg.scope),
		WithDeploymentName(cfg.deploymentName),
		WithLocation(invocationContext().Location()),
		WithParameters(parameters),
		WithTimeout(cfg.timeout),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create managed identities: %w", err)
	}

	return deploymentResult, nil
}

// AssignIdentityContainers attempts to assign n free identity containers to
// the caller. When ASSIGNED_MI_CONTAINERS is set, those names are consumed
// directly, provided each one is listed in LEASED_MSI_CONTAINERS. Release and
// debug collection then use that in-memory list and do not consult the
// file-based pool. When the env var is absent, the method uses the file-based
// pool state machine.
func (tc *perItOrDescribeTestContext) AssignIdentityContainers(ctx context.Context, count uint8, waitBetweenRetries time.Duration) error {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStepID(StepIDAssignIdentities, fmt.Sprintf("Assign %d identity containers", count), startTime, finishTime)
	}()

	if containers := strings.Fields(os.Getenv(mipool.AssignedMIContainersEnvvar)); len(containers) > 0 {
		return tc.assignFromEnv(containers, int(count))
	}
	if parentManagesMIContainers() {
		return errParentAllocationFailed(int(count))
	}

	return tc.assignFromFileState(ctx, count, waitBetweenRetries, startTime)
}

// parentManagesMIContainers reports whether the run-suite parent allocates MI
// containers for this run. When it does, the file-based pool must not be used
// at all: it does not know which containers the parent has handed out or
// quarantined, so leasing from it could hand this spec a container another
// spec is using, and this spec's cleanup would then delete that spec's FICs
// and role assignments.
func parentManagesMIContainers() bool {
	managed, _ := strconv.ParseBool(os.Getenv(mipool.ParentManagedMIContainersEnvvar))
	return managed
}

func errParentAllocationFailed(count int) error {
	if reason := os.Getenv(mipool.MIContainersAllocationErrorEnvvar); reason != "" {
		return fmt.Errorf("the run-suite parent could not assign the %d MI containers this spec needs: %s", count, reason)
	}
	return fmt.Errorf("the run-suite parent manages MI containers (%s=true) but assigned none to this spec via %s (need %d); "+
		"its allocation failed, see the parent's mipool log, and the file-based pool is not used in a parent-managed run",
		mipool.ParentManagedMIContainersEnvvar, mipool.AssignedMIContainersEnvvar, count)
}

func (tc *perItOrDescribeTestContext) assignFromEnv(containers []string, count int) error {
	if len(containers) < count {
		return fmt.Errorf("parent assigned %d MI containers via %s but test requires %d",
			len(containers), mipool.AssignedMIContainersEnvvar, count)
	}
	assigned := containers[:count]
	if err := validateAgainstLeasedContainers(assigned); err != nil {
		return err
	}

	tc.contextLock.Lock()
	tc.miEnvAssignedContainers = slices.Clone(assigned)
	tc.miEnvAssignedIdx = 0
	tc.miEnvAssigned = true
	logged := slices.Clone(tc.miEnvAssignedContainers)
	tc.contextLock.Unlock()

	ginkgo.GinkgoLogr.Info("Using parent-assigned identity containers",
		"count", count, "containers", logged, "specID", specID())
	return nil
}

// validateAgainstLeasedContainers rejects names that are not in
// LEASED_MSI_CONTAINERS. The child process holds the CI credential, so an
// inherited or injected ASSIGNED_MI_CONTAINERS value must not be able to
// target an arbitrary resource group.
func validateAgainstLeasedContainers(assigned []string) error {
	if len(assigned) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(assigned))
	for _, name := range strings.Fields(os.Getenv(leaseenv.MSIContainers)) {
		allowed[strings.ToLower(name)] = struct{}{}
	}
	var rejected []string
	for _, name := range assigned {
		if _, ok := allowed[strings.ToLower(name)]; !ok {
			rejected = append(rejected, name)
		}
	}
	if len(rejected) > 0 {
		return fmt.Errorf("refusing MI containers %q from %s: not listed in %s",
			strings.Join(rejected, " "), mipool.AssignedMIContainersEnvvar, leaseenv.MSIContainers)
	}
	return nil
}

func (tc *perItOrDescribeTestContext) assignFromFileState(ctx context.Context, count uint8, waitBetweenRetries time.Duration, startTime time.Time) error {
	ginkgo.GinkgoLogr.Info("Starting identity container acquisition", "count", count, "specID", specID())

	state, err := tc.perBinaryInvocationTestContext.getLeasedIdentityPoolState()
	if err != nil {
		return fmt.Errorf("failed to open managed identities pool state file: %w", err)
	}

	attempt := 0
	var lastErrMsg string
	for {
		attempt++
		leases, err := state.assignNTo(specID(), count)
		if err == nil {
			tc.contextLock.Lock()
			tc.pooledLeasedIdentityLeases = append(tc.pooledLeasedIdentityLeases, leases...)
			tc.contextLock.Unlock()
			ginkgo.GinkgoLogr.Info("Successfully assigned identity containers",
				"count", count, "attempt", attempt, "elapsed", time.Since(startTime).Round(time.Second))
			return nil
		}
		if !errors.Is(err, ErrNotEnoughFreeIdentityContainers) {
			ginkgo.GinkgoLogr.Info("Identity container assignment failed with unexpected error",
				"error", err, "attempt", attempt, "elapsed", time.Since(startTime).Round(time.Second))
			return fmt.Errorf("failed to assign identity containers: %w", err)
		}

		if errMsg := err.Error(); errMsg != lastErrMsg {
			ginkgo.GinkgoLogr.Info("Not enough free identity containers, waiting to retry",
				"error", err, "attempt", attempt, "retryIn", waitBetweenRetries, "elapsed", time.Since(startTime).Round(time.Second))
			lastErrMsg = errMsg
		}

		select {
		case <-ctx.Done():
			ginkgo.GinkgoLogr.Info("Context cancelled while waiting for identity containers",
				"attempt", attempt, "elapsed", time.Since(startTime).Round(time.Second))
			return fmt.Errorf("failed to assign identity containers: %w", ctx.Err())
		case <-time.After(waitBetweenRetries):
		}
	}
}

// getLeasedIdentities returns the leased identities and container resource group by using one
// of the leases assigned to the calling test spec. When containers were pre-assigned via
// the ASSIGNED_MI_CONTAINERS env var, the next container is returned from that list
// without touching the file-based state.
func (tc *perItOrDescribeTestContext) getLeasedIdentities() (LeasedIdentityPool, error) {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStepID(StepIDLeaseIdentity, "Lease identity container", startTime, finishTime)
	}()

	tc.contextLock.RLock()
	envAssigned := tc.miEnvAssigned
	tc.contextLock.RUnlock()
	if envAssigned {
		return tc.leaseFromEnv()
	}
	if parentManagesMIContainers() {
		return LeasedIdentityPool{}, errParentAllocationFailed(1)
	}

	return tc.leaseFromFileState()
}

func (tc *perItOrDescribeTestContext) leaseFromEnv() (LeasedIdentityPool, error) {
	tc.contextLock.Lock()
	if tc.miEnvAssignedIdx >= len(tc.miEnvAssignedContainers) {
		n := len(tc.miEnvAssignedContainers)
		tc.contextLock.Unlock()
		return LeasedIdentityPool{}, fmt.Errorf("all %d parent-assigned MI containers already leased", n)
	}
	rg := tc.miEnvAssignedContainers[tc.miEnvAssignedIdx]
	tc.miEnvAssignedIdx++
	idx := tc.miEnvAssignedIdx
	total := len(tc.miEnvAssignedContainers)
	tc.contextLock.Unlock()

	ginkgo.GinkgoLogr.Info("Leasing parent-assigned identity container",
		"resourceGroup", rg, "index", idx, "total", total)
	return LeasedIdentityPool{
		ResourceGroupName: rg,
		Identities:        NewDefaultIdentities(),
	}, nil
}

func (tc *perItOrDescribeTestContext) leaseFromFileState() (LeasedIdentityPool, error) {
	state, err := tc.perBinaryInvocationTestContext.getLeasedIdentityPoolState()
	if err != nil {
		return LeasedIdentityPool{}, fmt.Errorf("failed to open managed identities pool state file: %w", err)
	}

	lease, err := state.useNextAssignedLease(specID())
	if err != nil {
		return LeasedIdentityPool{}, fmt.Errorf("failed to lease next managed identities resource group: %w", err)
	}
	if len(lease.ResourceGroup) > 0 {
		tc.contextLock.Lock()
		replaced := false
		for i := range tc.pooledLeasedIdentityLeases {
			if tc.pooledLeasedIdentityLeases[i].ResourceGroup == lease.ResourceGroup && tc.pooledLeasedIdentityLeases[i].LeasedBy == lease.LeasedBy {
				tc.pooledLeasedIdentityLeases[i] = lease
				replaced = true
				break
			}
		}
		if !replaced {
			tc.pooledLeasedIdentityLeases = append(tc.pooledLeasedIdentityLeases, lease)
		}
		tc.contextLock.Unlock()
	}

	return LeasedIdentityPool{
		ResourceGroupName: lease.ResourceGroup,
		Identities:        NewDefaultIdentities(),
	}, nil
}

// NextLeasedIdentityPool leases the next assigned identity container for the
// calling test spec. Each call consumes a new container — callers should
// store the result and reuse it rather than calling this multiple times.
func (tc *perItOrDescribeTestContext) NextLeasedIdentityPool() (LeasedIdentityPool, error) {
	return tc.getLeasedIdentities()
}

// DeleteUserAssignedIdentities deletes the named user-assigned managed identities from
// the given resource group. It is used to simulate a customer deleting the managed
// identities of a running cluster before requesting cluster deletion. Identities that
// are already gone (HTTP 404) are treated as successfully deleted, so the call is
// idempotent.
//
// Only use it on dedicated identities the test created itself (useMsiPool=false).
// Deleting identities out of the shared pool would corrupt it for other specs and
// consume Azure directory quota, so the call is rejected with an error when the given
// resource group is one of the pool's identity containers.
func (tc *perItOrDescribeTestContext) DeleteUserAssignedIdentities(ctx context.Context, resourceGroup string, identityNames []string) error {
	startTime := time.Now()
	defer func() {
		tc.RecordTestStepID(StepIDDeleteIdentities, fmt.Sprintf("Delete %d user-assigned identities in resource group %s", len(identityNames), resourceGroup), startTime, time.Now())
	}()

	// The env var lists every container in the pool, so this also rejects containers
	// leased by another spec, which tc.leasedIdentityContainers() would not catch. It is
	// unset in non-pooled mode, where the loop is a no-op.
	for _, pooledResourceGroup := range strings.Fields(os.Getenv(leaseenv.MSIContainers)) {
		if strings.EqualFold(pooledResourceGroup, resourceGroup) {
			return fmt.Errorf("refusing to delete user-assigned identities in resource group %q: it is a shared identity container listed in %s; this helper may only be used on dedicated identities the test created itself (useMsiPool=false)", resourceGroup, leaseenv.MSIContainers)
		}
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}

	msiClientFactory, err := armmsi.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create MSI client factory: %w", err)
	}
	identitiesClient := msiClientFactory.NewUserAssignedIdentitiesClient()

	var errs []error
	for _, identityName := range identityNames {
		if _, err := identitiesClient.Delete(ctx, resourceGroup, identityName, nil); err != nil {
			var respErr *azcore.ResponseError
			if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
				ginkgo.GinkgoLogr.Info("User-assigned identity already deleted",
					"identity", identityName, "resourceGroup", resourceGroup)
				continue
			}
			errs = append(errs, fmt.Errorf("failed to delete user-assigned identity %q in resource group %q: %w", identityName, resourceGroup, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// leasedIdentityContainers returns the list of resource groups that are currently leased
// to the calling test spec. Env-assigned containers are returned from memory so debug
// collection does not depend on the file-based pool.
func (tc *perItOrDescribeTestContext) leasedIdentityContainers() ([]string, error) {
	if leased, envAssigned := tc.copyEnvLeasedContainers(); envAssigned {
		return leased, nil
	}
	if parentManagesMIContainers() {
		return nil, nil
	}

	if !tc.UsePooledIdentities() {
		return nil, nil
	}

	tc.contextLock.RLock()
	leases := slices.Clone(tc.pooledLeasedIdentityLeases)
	tc.contextLock.RUnlock()
	leasedContainers := make([]string, 0, len(leases))
	for _, lease := range leases {
		leasedContainers = append(leasedContainers, lease.ResourceGroup)
	}
	return leasedContainers, nil
}

// drainPendingLeasesForSpec moves caller-owned pending cleanup leases into the caller context so a later spec can retry even if this caller never reaches teardown.
func (tc *perItOrDescribeTestContext) drainPendingLeasesForSpec() {
	pending := tc.perBinaryInvocationTestContext.takePendingCleanupLeases()
	if len(pending) == 0 {
		return
	}
	tc.contextLock.Lock()
	tc.pooledLeasedIdentityLeases = append(tc.pooledLeasedIdentityLeases, pending...)
	tc.contextLock.Unlock()
}

// releaseLeasedIdentities releases all the identity containers leased to the calling test spec.
// To be used only in the cleanup phase of the test.
func (tc *perItOrDescribeTestContext) releaseLeasedIdentities(ctx context.Context) error {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStepID(StepIDReleaseIdentities, "Release leased identities", startTime, finishTime)
	}()

	tc.contextLock.RLock()
	envAssigned := tc.miEnvAssigned
	tc.contextLock.RUnlock()
	// In a parent-managed run without an env assignment this releases no
	// containers, only tracked role assignments, and never opens the file pool.
	if envAssigned || parentManagesMIContainers() {
		return tc.releaseEnvAssignedIdentities(ctx)
	}

	if !tc.UsePooledIdentities() {
		// For non-pooled mode, still clean up role assignments and custom role definitions
		subscriptionID, err := tc.SubscriptionID(ctx)
		if err != nil {
			return fmt.Errorf("failed to get subscription ID: %w", err)
		}

		// Clean up role assignments (role definitions are reusable across e2e tests)
		if err := tc.cleanupRoleAssignments(ctx, subscriptionID); err != nil {
			return fmt.Errorf("failed to cleanup role assignments: %w", err)
		}
		return nil
	}

	state, err := tc.perBinaryInvocationTestContext.getLeasedIdentityPoolState()
	if err != nil {
		return fmt.Errorf("failed to open managed identities pool state file: %w", err)
	}

	tc.contextLock.Lock()
	leases := slices.Clone(tc.pooledLeasedIdentityLeases)
	tc.pooledLeasedIdentityLeases = nil
	tc.contextLock.Unlock()

	if len(leases) == 0 {
		// No spec-scoped or pending leases require cleanup.
		// Returning nil keeps callers from opening Azure clients solely for the reserved pool.
		return nil
	}

	// Reservations for leased identities that were never used have no Azure state to delete.
	// Release them first so an Azure discovery failure cannot leave reservations blocking the pool.
	var busy []leasedIdentityLease
	stateErr := func() error {
		return state.withLockedEntries(func() error {
			remaining := slices.Clone(leases)
			for j := 0; j < len(remaining); {
				lease := remaining[j]
				i := -1
				for k := range state.entries {
					if state.entries[k].ResourceGroup != lease.ResourceGroup {
						continue
					}
					current := state.entries[k].Current
					if current.LeasedBy != lease.LeasedBy || current.Generation != lease.Generation {
						continue
					}
					i = k
					break
				}
				if i == -1 {
					j++
					continue
				}
				if state.entries[i].Current.State != leaseStateAssigned {
					j++
					continue
				}
				if err := state.entries[i].transitionToFree(); err != nil {
					return fmt.Errorf("failed to mark assigned identity container %q released: %w", lease.ResourceGroup, err)
				}
				remaining = append(remaining[:j], remaining[j+1:]...)
			}
			busy = remaining
			return nil
		})
	}()
	if stateErr != nil {
		// If the pool cannot be read or written, keep the reservations tracked so a future cleanup can retry.
		tc.contextLock.Lock()
		tc.pooledLeasedIdentityLeases = slices.Clone(leases)
		tc.contextLock.Unlock()
		return stateErr
	}

	if len(busy) == 0 {
		// Every lease was an unused reservation and was returned locally above.
		return nil
	}

	persistPending := func(leases []leasedIdentityLease) {
		// Retain pending work on the parent so a later spec can pick it up even if this spec never reaches teardown.
		tc.perBinaryInvocationTestContext.addPendingCleanupLeases(leases)
	}
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		persistPending(busy)
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		persistPending(busy)
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}
	client, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		persistPending(busy)
		return err
	}

	msiClientFactory, err := armmsi.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		persistPending(busy)
		return err
	}
	ficsClient := msiClientFactory.NewFederatedIdentityCredentialsClient()

	var errs []error
	var failed []leasedIdentityLease
	for _, lease := range busy {
		resourceGroup := lease.ResourceGroup
		err := state.releaseLease(lease,
			func() error {
				return tc.cleanupLeasedIdentityContainerFICs(ctx, ficsClient, resourceGroup)
			},
			func() error {
				return tc.cleanupLeasedIdentityContainerRoleAssignments(ctx, client, resourceGroup)
			},
		)
		if err != nil {
			// Keep the lease tracked so a subsequent cleanup can retry the resources without losing the entry.
			failed = append(failed, lease)
			errs = append(errs, fmt.Errorf("failed to release identity container %s: %w", resourceGroup, err))
		}
	}
	if len(failed) > 0 && ctx.Err() == nil {
		// One bounded retry within the spec's cleanup budget rechecks owner/generation and either frees the entry or keeps it busy.
		firstFailed := failed
		failed = nil
		var retryErrs []error
		for _, lease := range firstFailed {
			resourceGroup := lease.ResourceGroup
			err := state.releaseLease(lease,
				func() error {
					return tc.cleanupLeasedIdentityContainerFICs(ctx, ficsClient, resourceGroup)
				},
				func() error {
					return tc.cleanupLeasedIdentityContainerRoleAssignments(ctx, client, resourceGroup)
				},
			)
			if err != nil {
				failed = append(failed, lease)
				retryErrs = append(retryErrs, fmt.Errorf("failed to release identity container %s on retry: %w", resourceGroup, err))
			}
		}
		errs = retryErrs
	}

	persistPending(failed)

	// Clean up role assignments (role definitions are reusable across e2e tests)
	if err := tc.cleanupRoleAssignments(ctx, subscriptionID); err != nil {
		errs = append(errs, fmt.Errorf("failed to cleanup role assignments: %w", err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed cleanup operations: %w", errors.Join(errs...))
	}
	return nil
}

// copyEnvLeasedContainers returns the env-assigned containers that have been
// leased. The boolean is false when this test is not on the env path. An
// empty slice with true means the env path is active and nothing has been
// leased yet.
func (tc *perItOrDescribeTestContext) copyEnvLeasedContainers() ([]string, bool) {
	tc.contextLock.RLock()
	defer tc.contextLock.RUnlock()
	if !tc.miEnvAssigned {
		return nil, false
	}
	return slices.Clone(tc.miEnvAssignedContainers[:tc.miEnvAssignedIdx]), true
}

// releaseEnvAssignedIdentities releases a spec in a parent-managed run. It
// deletes only the role assignments the test tracked, which belong to the test
// like its resource groups do. It does not clean the containers leased from
// ASSIGNED_MI_CONTAINERS: the run-suite parent cleans every container it
// assigned after the child exits, under one run-wide worker budget, so child
// cleanups running in parallel cannot exceed it. It also never opens the
// file-based pool: those containers were never marked busy there, and opening
// the file would publish them as free for other specs.
func (tc *perItOrDescribeTestContext) releaseEnvAssignedIdentities(ctx context.Context) error {
	tc.contextLock.RLock()
	hasTrackedAssignments := len(tc.createdRoleAssignmentIDs) > 0
	tc.contextLock.RUnlock()
	if !hasTrackedAssignments {
		return nil
	}

	subscriptionID, err := tc.getSubscriptionIDUnlocked(ctx)
	if err != nil {
		return err
	}
	if err := tc.cleanupRoleAssignments(ctx, subscriptionID); err != nil {
		return fmt.Errorf("failed to cleanup role assignments: %w", err)
	}
	return nil
}

// cleanupLeasedIdentityContainerFICs deletes all federated identity credentials contained in the identity container
// resource group.
func (tc *perItOrDescribeTestContext) cleanupLeasedIdentityContainerFICs(
	ctx context.Context,
	ficsClient *armmsi.FederatedIdentityCredentialsClient,
	resourceGroup string,
) error {

	identities := NewDefaultIdentities().ToSlice()

	wg := sync.WaitGroup{}
	errCh := make(chan error, len(identities))
	for _, identityName := range identities {
		wg.Add(1)
		go func(ctx context.Context, identityName string) {
			defer wg.Done()

			var errs []error

			pager := ficsClient.NewListPager(resourceGroup, identityName, nil)
			for pager.More() {
				page, err := pager.NextPage(ctx)
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to list FICs for identity %q in resource group %q: %w", identityName, resourceGroup, err))
					break
				}

				for _, fic := range page.Value {
					_, err := ficsClient.Delete(ctx, resourceGroup, identityName, *fic.Name, nil)
					if err != nil {
						var respErr *azcore.ResponseError
						if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
							continue
						}
						errs = append(errs, fmt.Errorf("failed to delete FIC %q in resource group %q: %w", *fic.Name, resourceGroup, err))
					}
				}
			}

			if len(errs) > 0 {
				errCh <- fmt.Errorf("failed to cleanup FICs for identity: %w", errors.Join(errs...))
			}
		}(ctx, identityName)
	}

	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed cleanup operations: %w", errors.Join(errs...))
	}
	return nil
}

// trackRoleAssignment tracks a role assignment ID for cleanup.
func (tc *perItOrDescribeTestContext) trackRoleAssignment(assignmentID string) {
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	// Check if already tracked to avoid duplicates
	for _, id := range tc.createdRoleAssignmentIDs {
		if id == assignmentID {
			return
		}
	}

	tc.createdRoleAssignmentIDs = append(tc.createdRoleAssignmentIDs, assignmentID)
}

// cleanupRoleAssignments deletes only the role assignments created by THIS test.
// Role definitions are not cleaned up - they are reusable across e2e test runs.
func (tc *perItOrDescribeTestContext) cleanupRoleAssignments(ctx context.Context, subscriptionID string) error {
	tc.contextLock.RLock()
	assignmentIDsToDelete := make([]string, len(tc.createdRoleAssignmentIDs))
	copy(assignmentIDsToDelete, tc.createdRoleAssignmentIDs)
	tc.contextLock.RUnlock()

	if len(assignmentIDsToDelete) == 0 {
		ginkgo.GinkgoLogr.Info("No role assignments to clean up")
		return nil
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return err
	}

	roleAssignmentsClient, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create role assignments client: %w", err)
	}

	// Delete only the role assignments we created
	var errs []error
	deleted := make(map[string]bool, len(assignmentIDsToDelete))
	for _, assignmentID := range assignmentIDsToDelete {
		ginkgo.GinkgoLogr.Info("Deleting role assignment created by this test",
			"assignmentID", assignmentID)

		_, err := roleAssignmentsClient.DeleteByID(ctx, assignmentID, nil)
		if err != nil {
			var respErr *azcore.ResponseError
			if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
				ginkgo.GinkgoLogr.Info("Role assignment already deleted", "assignmentID", assignmentID)
				deleted[assignmentID] = true
				continue
			}
			errs = append(errs, fmt.Errorf("failed to delete role assignment %s: %w", assignmentID, err))
		} else {
			ginkgo.GinkgoLogr.Info("Successfully deleted role assignment", "assignmentID", assignmentID)
			deleted[assignmentID] = true
		}
	}

	// Drop already-deleted assignments so a later cleanup pass (the deferred
	// releaseLeasedIdentities) does not re-delete them and generate spurious 404s.
	tc.contextLock.Lock()
	tc.createdRoleAssignmentIDs = slices.DeleteFunc(tc.createdRoleAssignmentIDs, func(id string) bool { return deleted[id] })
	tc.contextLock.Unlock()

	if len(errs) > 0 {
		return fmt.Errorf("failed to delete some role assignments: %w", errors.Join(errs...))
	}

	return nil
}

// cleanupCustomE2ETestRolesAssignmentsForIdentity finds all role assignments
// for the given identity that reference E2E custom role definitions (matching
// the E2ECustomRolePrefix) and deletes those role assignments.
func (tc *perItOrDescribeTestContext) cleanupCustomE2ETestRolesAssignmentsForIdentity(
	ctx context.Context,
	principalID string,
) error {

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}

	ginkgo.GinkgoLogr.Info("Cleanup role assignments to E2E custom roles",
		"subscriptionID", subscriptionID,
		"roleNamePrefix", E2ECustomRolePrefix,
		"principalID", principalID)

	// List all role assignments for this principal at subscription scope
	roleAssignmentsClient, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create role assignments client: %w", err)
	}

	roleDefsClient, err := armauthorization.NewRoleDefinitionsClient(creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create role definitions client: %w", err)
	}

	subscriptionScope := fmt.Sprintf("/subscriptions/%s", subscriptionID)

	// Pre-fetch all custom role definitions into a map (role definition ID -> role name)
	// to avoid N+1 API calls when checking each role assignment.
	e2eCustomRoles := make(map[string]string)
	roleDefFilter := "type eq 'CustomRole'"
	roleDefPager := roleDefsClient.NewListPager(subscriptionScope, &armauthorization.RoleDefinitionsClientListOptions{
		Filter: &roleDefFilter,
	})
	for roleDefPager.More() {
		page, err := roleDefPager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list custom role definitions: %w", err)
		}
		for _, roleDef := range page.Value {
			if roleDef.Properties == nil || roleDef.Properties.RoleName == nil || roleDef.ID == nil {
				continue
			}
			if strings.HasPrefix(*roleDef.Properties.RoleName, E2ECustomRolePrefix) {
				e2eCustomRoles[strings.ToLower(*roleDef.ID)] = *roleDef.Properties.RoleName
			}
		}
	}

	if len(e2eCustomRoles) == 0 {
		return nil
	}

	// List all role assignments for the principal using assignedTo() filter.
	filter := fmt.Sprintf("assignedTo('%s')", principalID)
	pager := roleAssignmentsClient.NewListForScopePager(subscriptionScope, &armauthorization.RoleAssignmentsClientListForScopeOptions{
		Filter: &filter,
	})

	var errs []error
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list role assignments for principal %s: %w", principalID, err)
		}

		for _, ra := range page.Value {
			if ra.Properties == nil || ra.Properties.RoleDefinitionID == nil {
				continue
			}

			// Only consider assignments scoped exactly at the subscription level
			if !strings.EqualFold(*ra.Properties.Scope, subscriptionScope) {
				continue
			}

			roleName, isE2ERole := e2eCustomRoles[strings.ToLower(*ra.Properties.RoleDefinitionID)]
			if !isE2ERole {
				continue
			}

			ginkgo.GinkgoLogr.Info("Deleting role assignment to E2E custom role",
				"assignmentID", *ra.ID,
				"roleName", roleName,
				"principalID", principalID)

			_, err = roleAssignmentsClient.DeleteByID(ctx, *ra.ID, nil)
			if err != nil {
				var respErr *azcore.ResponseError
				if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
					continue
				}
				errs = append(errs, fmt.Errorf("failed to delete role assignment %s: %w", *ra.ID, err))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to fully clean up E2E custom role assignments for identity %s: %w", principalID, errors.Join(errs...))
	}

	return nil
}

// cleanupLeasedIdentityContainerRoleAssignments cleans up the identity container by deleting all the role assignments
// that were created within it.
func (tc *perItOrDescribeTestContext) cleanupLeasedIdentityContainerRoleAssignments(ctx context.Context,
	client *armauthorization.RoleAssignmentsClient, resourceGroup string) error {

	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return err
	}

	scope := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, resourceGroup)

	var toDelete []*armauthorization.RoleAssignment
	pager := client.NewListForResourceGroupPager(resourceGroup, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list role assignments for scope %s: %w", scope, err)
		}
		for _, ra := range page.Value {
			if ra == nil || ra.Properties == nil || ra.Properties.Scope == nil || ra.Name == nil || ra.ID == nil {
				continue
			}
			if !mipool.ScopeWithinResourceGroup(*ra.Properties.Scope, scope) {
				continue
			}
			toDelete = append(toDelete, ra)
		}
	}

	if len(toDelete) == 0 {
		return nil
	}

	const raDeleteParallelism = 4

	jobs := make(chan *armauthorization.RoleAssignment)
	errCh := make(chan error, len(toDelete))

	var wg sync.WaitGroup
	wg.Add(raDeleteParallelism)
	for range raDeleteParallelism {
		go func() {
			defer wg.Done()
			for ra := range jobs {
				_, err := client.Delete(ctx, *ra.Properties.Scope, *ra.Name, nil)
				if err != nil {
					var respErr *azcore.ResponseError
					if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
						continue
					}
					errCh <- fmt.Errorf("failed to delete role assignment %s: %w", *ra.ID, err)
				}
			}
		}()
	}

	for _, ra := range toDelete {
		jobs <- ra
	}
	close(jobs)

	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed cleanup operations: %w", errors.Join(errs...))
	}
	return nil
}

type leaseState string

const (
	leaseStateFree     leaseState = "free"
	leaseStateAssigned leaseState = "assigned"
	leaseStateBusy     leaseState = "busy"
)

type leaseEntry struct {
	State    leaseState `json:"state"`
	LeasedBy string     `json:"leasedBy,omitempty"`
	// Generation identifies one exact busy interval. It lets lease owners tell after regaining the lock whether the entry was released and reallocated while cleanup was in flight.
	Generation     uint64 `json:"generation,omitempty"`
	TransitionedAt string `json:"transitionedAt,omitempty"`
}

type leasedIdentityPoolEntry struct {
	ResourceGroup string       `json:"resourceGroup"`
	Current       leaseEntry   `json:"current"`
	History       []leaseEntry `json:"history,omitempty"`
}

func (e *leasedIdentityPoolEntry) isFree() bool {
	return e.Current.State == leaseStateFree
}

func (e *leasedIdentityPoolEntry) isAssignedTo(me string) bool {
	return e.Current.State == leaseStateAssigned && e.Current.LeasedBy == me
}

func (e *leasedIdentityPoolEntry) isBusy() bool {
	return e.Current.State == leaseStateBusy
}

func (e *leasedIdentityPoolEntry) assignTo(me string) error {
	if !e.isFree() {
		return errors.New("not free")
	}
	e.History = append(e.History, e.Current)
	e.Current.State = leaseStateAssigned
	e.Current.LeasedBy = me
	e.Current.Generation++
	e.Current.TransitionedAt = time.Now().UTC().Format(time.RFC3339)

	return nil
}

// transitionToFree flips the entry back to free without running any cleanup functions, recording the outcome with the caller.
func (e *leasedIdentityPoolEntry) transitionToFree() error {
	if e.Current.State == leaseStateFree {
		return nil
	}

	e.History = append(e.History, e.Current)
	e.Current.State = leaseStateFree
	e.Current.LeasedBy = ""
	e.Current.TransitionedAt = time.Now().UTC().Format(time.RFC3339)

	return nil
}

func (e *leasedIdentityPoolEntry) use(me string) error {
	if !e.isAssignedTo(me) || e.isBusy() {
		return errors.New("not assigned to me or already busy")
	}
	e.History = append(e.History, e.Current)
	e.Current.State = leaseStateBusy
	e.Current.LeasedBy = me
	e.Current.Generation++
	e.Current.TransitionedAt = time.Now().UTC().Format(time.RFC3339)

	return nil
}

type leasedIdentityLease struct {
	ResourceGroup string
	LeasedBy      string
	Generation    uint64
}

type leasedIdentityPoolState struct {
	// lockFile ensures single process access to the state file.
	lockFile *os.File
	// mu ensures single thread access to the state file to avoid
	// intra-test parallelism issues.
	mu sync.Mutex
	// statePath is the path to the state file.
	statePath string
	// entries is the list of leased identity pool entries.
	entries []leasedIdentityPoolEntry
}

// newLeasedIdentityPoolState creates a new leased identity pool state.
func newLeasedIdentityPoolState(path string) (*leasedIdentityPoolState, error) {

	lockFilePath := filepath.Join(os.TempDir(), "identities-pool-state.lock")

	lf, err := os.OpenFile(lockFilePath, os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		return &leasedIdentityPoolState{}, fmt.Errorf("failed to open managed identities pool state lock file: %w", err)
	}

	state := leasedIdentityPoolState{statePath: path, lockFile: lf}

	if err := state.lock(); err != nil {
		return &leasedIdentityPoolState{}, fmt.Errorf("failed to acquire managed identities pool state file lock: %w", err)
	}
	defer func() {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
	}()

	if err := state.readUnlocked(); err != nil {
		return &leasedIdentityPoolState{}, fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}

	if state.isInitialized() {
		return &state, nil
	}

	leasedRGs := strings.Fields(strings.TrimSpace(os.Getenv(leaseenv.MSIContainers)))
	if len(leasedRGs) == 0 {
		return &leasedIdentityPoolState{}, fmt.Errorf("expected envvar %s to not be empty", leaseenv.MSIContainers)
	}

	if err := state.initializeUnlocked(leasedRGs); err != nil {
		return &leasedIdentityPoolState{}, fmt.Errorf("failed to initialize managed identities pool state: %w", err)
	}
	ginkgo.GinkgoLogr.Info("initialized managed identities pool state", "entries", len(state.entries))

	return &state, nil
}

// useNextAssignedLease allocates the next assigned identity container and returns the lease generation so callers can finish or recover that exact lease.
func (state *leasedIdentityPoolState) useNextAssignedLease(me string) (leasedIdentityLease, error) {
	if err := state.lock(); err != nil {
		return leasedIdentityLease{}, fmt.Errorf("failed to acquire managed identities pool state file lock: %w", err)
	}
	defer func() {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
	}()

	err := state.readUnlocked()
	if err != nil {
		return leasedIdentityLease{}, fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}

	var lease leasedIdentityLease
	for i := range state.entries {

		if err := state.entries[i].use(me); err != nil {
			continue
		}
		lease = leasedIdentityLease{
			ResourceGroup: state.entries[i].ResourceGroup,
			LeasedBy:      me,
			Generation:    state.entries[i].Current.Generation,
		}
		break
	}

	if lease.ResourceGroup == "" {
		return leasedIdentityLease{}, fmt.Errorf("no assigned identity containers available for %s", me)
	}

	if err = state.writeUnlocked(); err != nil {
		return leasedIdentityLease{}, fmt.Errorf("failed to write managed identities pool state file: %w", err)
	}

	return lease, nil
}

// assignNTo attempts to assign n free identity containers to the caller by marking
// them as "assigned". It does not perform any waiting or retries: if there are
// fewer than n free entries, it returns an error and leaves the state
// unchanged.
func (state *leasedIdentityPoolState) withLockedEntries(f func() error) error {
	if err := state.lock(); err != nil {
		return fmt.Errorf("failed to acquire managed identities pool state file lock: %w", err)
	}
	defer func() {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
	}()
	if err := state.readUnlocked(); err != nil {
		return fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}
	if err := f(); err != nil {
		return err
	}
	return state.writeUnlocked()
}

func (state *leasedIdentityPoolState) assignNTo(me string, n uint8) ([]leasedIdentityLease, error) {
	if err := state.lock(); err != nil {
		return nil, fmt.Errorf("failed to acquire managed identities pool state file lock: %w", err)
	}
	defer func() {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
	}()

	if err := state.readUnlocked(); err != nil {
		return nil, fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}

	backup := append([]leasedIdentityPoolEntry(nil), state.entries...)
	assigned := make([]leasedIdentityLease, 0, n)
	for i := range state.entries {
		if err := state.entries[i].assignTo(me); err != nil {
			continue
		}
		assigned = append(assigned, leasedIdentityLease{
			ResourceGroup: state.entries[i].ResourceGroup,
			LeasedBy:      me,
			Generation:    state.entries[i].Current.Generation,
		})
		if len(assigned) == int(n) {
			break
		}
	}

	if len(assigned) < int(n) {
		// Roll the in-memory entries back so the caller sees no change when the request cannot be satisfied.
		state.entries = backup
		return nil, fmt.Errorf("%w: requested %d identity containers but only %d are assigned", ErrNotEnoughFreeIdentityContainers, n, len(assigned))
	}

	if err := state.writeUnlocked(); err != nil {
		return nil, fmt.Errorf("failed to write managed identities pool state file: %w", err)
	}

	return assigned, nil
}

// releaseLease releases one exact lease. Recovery from a throttled cleanup must not block
// unrelated workers, so the pool file and process locks are dropped around the Azure calls and
// reacquired afterwards to record the outcome. FICs and role assignments stay busy in the pool
// until cleanup succeeds. The final transition is ignored when the lease owner or generation in
// file no longer matches the busy entry this cleanup was running for. Assigned-only entries,
// which have no resources to delete, are released without dropping the lock.
func (state *leasedIdentityPoolState) releaseLease(lease leasedIdentityLease, cleanupFn ...func() error) error {
	if err := state.lock(); err != nil {
		return fmt.Errorf("failed to acquire managed identities pool state file lock: %w", err)
	}
	if err := state.readUnlocked(); err != nil {
		if unlockErr := state.unlock(); unlockErr != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
		}
		return fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}

	i := -1
	for entry := range state.entries {
		if state.entries[entry].ResourceGroup == lease.ResourceGroup {
			i = entry
			break
		}
	}
	if i == -1 {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
		return nil
	}

	entry := state.entries[i]
	ownsLease := entry.Current.LeasedBy == lease.LeasedBy && entry.Current.Generation == lease.Generation
	if !ownsLease {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
		return fmt.Errorf("managed identities pool entry %q changed from lease generation %d while cleanup was running; leaving current state alone", lease.ResourceGroup, lease.Generation)
	}
	if entry.Current.State == leaseStateFree {
		if err := state.unlock(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", err)
		}
		return nil
	}
	if entry.Current.State == leaseStateAssigned {
		if err := state.entries[i].transitionToFree(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to mark managed identities resource group released", "resourceGroup", lease.ResourceGroup, "error", err)
		}
		if err := state.writeUnlocked(); err != nil {
			if unlockErr := state.unlock(); unlockErr != nil {
				ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
			}
			return fmt.Errorf("failed to write managed identities pool state file: %w", err)
		}
		if err := state.unlock(); err != nil {
			return fmt.Errorf("failed to release managed identities pool state file lock: %w", err)
		}
		return nil
	}
	if err := state.unlock(); err != nil {
		return fmt.Errorf("failed to release managed identities pool state file lock before cleanup: %w", err)
	}
	var cleanupErr error
	for _, fn := range cleanupFn {
		if fn == nil {
			continue
		}
		if err := fn(); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}

	if err := state.lock(); err != nil {
		return fmt.Errorf("failed to reacquire managed identities pool state file lock after cleanup: %w", err)
	}
	if err := state.readUnlocked(); err != nil {
		if unlockErr := state.unlock(); unlockErr != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
		}
		return fmt.Errorf("failed to re-read managed identities pool state file after cleanup: %w", err)
	}
	for entry := range state.entries {
		if state.entries[entry].ResourceGroup != lease.ResourceGroup {
			continue
		}
		current := state.entries[entry].Current
		if current.State != leaseStateBusy || current.LeasedBy != lease.LeasedBy || current.Generation != lease.Generation {
			if unlockErr := state.unlock(); unlockErr != nil {
				ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
			}
			return fmt.Errorf("managed identities pool entry %q changed from lease generation %d while cleanup was running; leaving current state alone", lease.ResourceGroup, lease.Generation)
		}
		if cleanupErr != nil {
			if unlockErr := state.unlock(); unlockErr != nil {
				ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
			}
			return fmt.Errorf("failed cleanup operations for managed identities resource group %s: %w", lease.ResourceGroup, cleanupErr)
		}
		if err := state.entries[entry].transitionToFree(); err != nil {
			if unlockErr := state.unlock(); unlockErr != nil {
				ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
			}
			return fmt.Errorf("failed to mark managed identities resource group %s released: %w", lease.ResourceGroup, err)
		}
		break
	}
	if err := state.writeUnlocked(); err != nil {
		if unlockErr := state.unlock(); unlockErr != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to release managed identities pool state file lock", "error", unlockErr)
		}
		return fmt.Errorf("failed to write managed identities pool state file: %w", err)
	}
	if err := state.unlock(); err != nil {
		return fmt.Errorf("failed to release managed identities pool state file lock: %w", err)
	}
	return cleanupErr
}

func (state *leasedIdentityPoolState) readUnlocked() error {

	f, err := os.OpenFile(state.statePath, os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		return fmt.Errorf("failed to open managed identities pool state file %s: %w", state.statePath, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			ginkgo.GinkgoLogr.Info("WARN: failed to close managed identities pool state file after read", "error", err)
		}
	}()

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("failed to seek to start of managed identities pool state file: %w", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("failed to read managed identities pool state file: %w", err)
	}

	var entries []leasedIdentityPoolEntry
	if err := yaml.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("failed to unmarshal managed identities pool state file: %w", err)
	}
	state.entries = entries

	return nil
}

func (state *leasedIdentityPoolState) writeUnlocked() error {
	updated, err := yaml.Marshal(state.entries)
	if err != nil {
		return fmt.Errorf("failed to marshal updated managed identities pool state: %w", err)
	}

	dir := filepath.Dir(state.statePath)
	tmp, err := os.CreateTemp(dir, "identities-pool-state-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary managed identities pool state file: %w", err)
	}

	cleanupTemp := func() {
		if err := os.Remove(tmp.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			ginkgo.GinkgoLogr.Info("WARN: failed to remove temporary managed identities pool state file", "error", err)
		}
	}

	if _, err := tmp.Write(updated); err != nil {
		tmp.Close()
		cleanupTemp()
		return fmt.Errorf("failed to write temporary managed identities pool state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanupTemp()
		return fmt.Errorf("failed to sync temporary managed identities pool state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanupTemp()
		return fmt.Errorf("failed to close temporary managed identities pool state file: %w", err)
	}

	if err := os.Rename(tmp.Name(), state.statePath); err != nil {
		cleanupTemp()
		return fmt.Errorf("failed to replace managed identities pool state file: %w", err)
	}

	return nil
}

func (state *leasedIdentityPoolState) isInitialized() bool {
	return len(state.entries) > 0
}

func (state *leasedIdentityPoolState) initializeUnlocked(leasedRGs []string) error {
	entries := make([]leasedIdentityPoolEntry, 0, len(leasedRGs))
	for _, rg := range leasedRGs {
		entries = append(entries, leasedIdentityPoolEntry{
			ResourceGroup: rg,
			Current: leaseEntry{
				State:          leaseStateFree,
				TransitionedAt: time.Now().UTC().Format(time.RFC3339),
			},
		})
	}
	state.entries = entries
	if err := state.writeUnlocked(); err != nil {
		return fmt.Errorf("failed to write managed identities pool state file: %w", err)
	}

	return nil
}

func specID() string {
	return fmt.Sprintf("%s|pid:%d", strings.Join(strings.Fields(ginkgo.CurrentSpecReport().FullText()), "-"), os.Getpid())
}

func (state *leasedIdentityPoolState) lock() error {
	state.mu.Lock()
	return filelock.Lock(state.lockFile.Fd())
}

func (state *leasedIdentityPoolState) unlock() error {
	err := filelock.Unlock(state.lockFile.Fd())
	state.mu.Unlock()
	return err
}

// Azure Red Hat OpenShift Hosted Control Planes Service Managed Identity built-in role
const ServiceManagedIdentityBuiltInRoleID = "c0ff367d-66d8-445e-917c-583feb0ef0d4"

// IdentityRoleAssignments defines the expected role assignments for a managed identity.
type IdentityRoleAssignments struct {
	// RequiredActions is the complete list of all RBAC actions the identity needs
	// The validation will check if the built-in role provides these, and create a custom role
	// with any missing actions
	RequiredActions []string
}

// GetExpectedDefinitions returns the expected permissions for a given identity type.
// The permissions are derived from roles defined in test/e2e-setup/bicep/modules/managed-identities.bicep
// These are the actual actions that the role grants, fetched from Azure role definitions.
//
// The actions returned for build-in roles can deviate from the the ones that are actually present
// in Azure. This is legit and we use it at times where we need to test new permissions before the
// build-in role is rolled out to Azure.
func GetExpectedDefinitions(identityType string) (*IdentityRoleAssignments, error) {
	switch identityType {
	case ServiceManagedIdentityName:
		return &IdentityRoleAssignments{
			// Azure Red Hat OpenShift Hosted Control Planes Service Managed Identity
			RequiredActions: []string{
				"Microsoft.ManagedIdentity/userAssignedIdentities/federatedIdentityCredentials/read",
				"Microsoft.ManagedIdentity/userAssignedIdentities/federatedIdentityCredentials/write",
				"Microsoft.ManagedIdentity/userAssignedIdentities/federatedIdentityCredentials/delete",
				"Microsoft.ManagedIdentity/userAssignedIdentities/read",
				"Microsoft.Network/loadBalancers/backendAddressPools/read",  // read backend address pools of LB to check if the backend address pool already exists
				"Microsoft.Network/loadBalancers/backendAddressPools/write", // write backend address pools to LB
				"Microsoft.Network/loadBalancers/read",                      // to check if LB exists or not before writing to it
				"Microsoft.Network/loadBalancers/write",                     // create LB if it doesn't exist
				"Microsoft.Network/natGateways/join/action",                 // subnet/write needs /join/action on nat gateway if present in request
				"Microsoft.Network/natGateways/read",
				"Microsoft.Network/networkSecurityGroups/join/action", // subnet/write needs /join/action on NSG if present in request
				"Microsoft.Network/networkSecurityGroups/read",        // validate NSG
				"Microsoft.Network/networkSecurityGroups/write",
				"Microsoft.Network/privateDnsZones/virtualNetworkLinks/read",  // read existing links between private DNS zone and virtual network
				"Microsoft.Network/privateDnsZones/virtualNetworkLinks/write", // attach private DNS zone to virtual network
				"Microsoft.Network/routeTables/join/action",                   // subnet/write needs /join/action on nat route table if present in request
				"Microsoft.Network/routeTables/read",
				"Microsoft.Network/virtualNetworks/join/action",             // attach private DNS zone
				"Microsoft.Network/virtualNetworks/joinLoadBalancer/action", // add private IP addresses to LB backend
				"Microsoft.Network/virtualNetworks/read",                    // validate CIDR & existence
				"Microsoft.Network/virtualNetworks/subnets/join/action",     // create private load balancer and join to subnet
				"Microsoft.Network/virtualNetworks/subnets/read",            // validate CIDR & existence
				"Microsoft.Network/virtualNetworks/subnets/write",           // attach the NSG to subnet
			},
		}, nil
	default:
		return nil, fmt.Errorf("unknown identity type: %s", identityType)
	}
}

// EnsureIdentityRoleAssignments creates a custom role with ALL RequiredActions and assigns it
// to the managed identity at subscription scope. This ensures the identity has every permission
// it needs, regardless of what the built-in role may or may not grant (the built-in role
// definition API can report permissions that haven't fully propagated to enforcement yet).
//
// Parameters:
//   - identityName: name of the managed identity to validate
//   - identityResourceGroup: resource group where the identity lives (may be pooled MSI RG)
func (tc *perItOrDescribeTestContext) EnsureIdentityRoleAssignments(
	ctx context.Context,
	identityType string,
	identityName string,
	identityResourceGroup string,
) error {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStep(fmt.Sprintf("Validate role bindings for %s identity %s", identityType, identityName), startTime, finishTime)
	}()

	// Get expected role configuration for this identity
	expectedAssignments, err := GetExpectedDefinitions(identityType)
	if err != nil {
		return fmt.Errorf("failed to get expected role bindings: %w", err)
	}

	if len(expectedAssignments.RequiredActions) == 0 {
		// No permissions expected for this identity
		return nil
	}

	// Get Azure credentials and subscription ID
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get subscription ID: %w", err)
	}

	// Get the managed identity
	msiClientFactory, err := armmsi.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create MSI client factory: %w", err)
	}

	identity, err := msiClientFactory.NewUserAssignedIdentitiesClient().Get(ctx, identityResourceGroup, identityName, nil)
	if err != nil {
		return fmt.Errorf("failed to get managed identity %s in resource group %s: %w", identityName, identityResourceGroup, err)
	}

	// Cleanup any existing E2E custom role assignments for this identity
	err = tc.cleanupCustomE2ETestRolesAssignmentsForIdentity(ctx, *identity.Properties.PrincipalID)
	if err != nil {
		return fmt.Errorf("failed to cleanup custom E2E test roles assignments for identity %s: %w", identityName, err)
	}

	// Always create a custom role with ALL RequiredActions.
	// We deliberately skip fetching/comparing the built-in role definition because
	// Azure's role definition API can report permissions before they are enforced,
	// leading to 403 errors at runtime.
	ginkgo.GinkgoLogr.Info("Creating custom role with all required actions",
		"identity", identityName,
		"actionCount", len(expectedAssignments.RequiredActions))

	// Ensure a custom role with all required actions exists
	customRoleNamePrefix := E2ECustomRolePrefix + identityType
	customRoleID, customRoleName, err := tc.ensureCustomRole(ctx, subscriptionID, customRoleNamePrefix, expectedAssignments.RequiredActions)
	if err != nil {
		return fmt.Errorf("failed to create custom role for identity %s: %w", identityName, err)
	}

	// Assign the custom role to the identity at subscription scope
	err = tc.assignRoleToIdentity(ctx, subscriptionID, *identity.Properties.PrincipalID, customRoleID)
	if err != nil {
		return fmt.Errorf("failed to assign custom role to identity %s: %w", identityName, err)
	}

	ginkgo.GinkgoLogr.Info("Custom role created and assigned successfully",
		"identity", identityName,
		"customRoleName", customRoleName,
		"customRoleID", customRoleID)

	return nil
}

// ensureCustomRole ensures a custom Azure role definition with the specified actions exists.
// The role is scoped to the subscription and can be assigned at the resource group level.
// Each unique set of actions gets its own role definition.
func (tc *perItOrDescribeTestContext) ensureCustomRole(
	ctx context.Context,
	subscriptionID string,
	roleNamePrefix string,
	actions []string,
) (string, string, error) {
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return "", "", fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	roleDefsClient, err := armauthorization.NewRoleDefinitionsClient(creds, tc.ARMClientOptions())
	if err != nil {
		return "", "", fmt.Errorf("failed to create role definitions client: %w", err)
	}

	// Generate a unique role definition ID based on subscription, role name, and the specific actions
	// This ensures each unique set of missing permissions gets its own role definition
	sorted := slices.Sorted(slices.Values(actions))
	sorted = slices.Compact(sorted)
	roleDefID := guid(subscriptionID, roleNamePrefix, strings.Join(sorted, "|"))

	roleName := fmt.Sprintf("%s-%s", roleNamePrefix, roleDefID)

	scope := fmt.Sprintf("/subscriptions/%s", subscriptionID)

	// Check if this exact role already exists
	existingRole, err := roleDefsClient.Get(ctx, scope, roleDefID, nil)
	if err == nil && existingRole.Properties != nil {
		// Role with this exact set of actions already exists from a previous test run
		// Do NOT track it for cleanup - we only clean up roles created in THIS test run
		ginkgo.GinkgoLogr.Info("Custom role with these actions already exists, reusing it",
			"roleName", roleName,
			"roleID", *existingRole.ID,
			"actionCount", len(actions))
		return *existingRole.ID, *existingRole.Properties.RoleName, nil
	}

	// If Get failed with something other than 404, return the error
	if err != nil {
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusNotFound {
			return "", "", fmt.Errorf("failed to check if role definition exists: %w", err)
		}
		// 404 means role doesn't exist, proceed to create it
	}

	// Create new role definition with the missing actions
	// Set AssignableScopes to subscription level because of our deny assignments on MRGs
	roleProperties := &armauthorization.RoleDefinitionProperties{
		RoleName:    &roleName,
		Description: to.Ptr(fmt.Sprintf("E2E test custom role for %s with additional permissions", roleName)),
		RoleType:    to.Ptr("CustomRole"),
		Permissions: []*armauthorization.Permission{
			{
				Actions:    to.SliceOfPtrs(sorted...),
				NotActions: []*string{},
			},
		},
		AssignableScopes: []*string{
			to.Ptr(scope), // subscription scope
		},
	}

	roleDefinition := armauthorization.RoleDefinition{
		Properties: roleProperties,
	}

	result, err := roleDefsClient.CreateOrUpdate(ctx, scope, roleDefID, roleDefinition, nil)
	if err != nil {
		// Handle race condition: parallel tests may both see 404 on Get, then both
		// try to create. The loser gets RoleDefinitionIdAlreadyExists — retry Get.
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.ErrorCode == "RoleDefinitionIdAlreadyExists" {
			ginkgo.GinkgoLogr.Info("Role definition was created by a concurrent test, fetching it",
				"roleDefID", roleDefID)
			existingRole, getErr := roleDefsClient.Get(ctx, scope, roleDefID, nil)
			if getErr != nil {
				return "", "", fmt.Errorf("role definition already exists but failed to fetch it: %w", getErr)
			}
			return *existingRole.ID, *existingRole.Properties.RoleName, nil
		}
		return "", "", fmt.Errorf("failed to create role definition: %w", err)
	}

	ginkgo.GinkgoLogr.Info("Custom role created (reusable across e2e tests)",
		"roleName", roleName,
		"roleID", *result.ID,
		"roleDefID", roleDefID,
		"actions", actions)

	return *result.ID, *result.Properties.RoleName, nil
}

// assignRoleToIdentity assigns a role to a managed identity at the subscription scope.
func (tc *perItOrDescribeTestContext) assignRoleToIdentity(
	ctx context.Context,
	subscriptionID string,
	principalID string,
	roleDefinitionID string,
) error {
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	roleAssignmentsClient, err := armauthorization.NewRoleAssignmentsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return fmt.Errorf("failed to create role assignments client: %w", err)
	}

	// Generate a unique assignment name using GUID
	// Assign at subscription scope to match where the built-in role is assigned
	scope := fmt.Sprintf("/subscriptions/%s", subscriptionID)
	assignmentName := guid(scope, principalID, roleDefinitionID)

	roleAssignmentProperties := &armauthorization.RoleAssignmentProperties{
		PrincipalID:      &principalID,
		RoleDefinitionID: &roleDefinitionID,
		PrincipalType:    to.Ptr(armauthorization.PrincipalTypeServicePrincipal),
	}

	roleAssignment := armauthorization.RoleAssignmentCreateParameters{
		Properties: roleAssignmentProperties,
	}

	result, err := roleAssignmentsClient.Create(ctx, scope, assignmentName, roleAssignment, nil)
	if err != nil {
		return fmt.Errorf("failed to create role assignment: %w", err)
	}

	// Track this role assignment so we can clean it up later
	tc.trackRoleAssignment(*result.ID)

	ginkgo.GinkgoLogr.Info("Role assigned to identity",
		"scope", scope,
		"principalID", principalID,
		"roleDefinitionID", roleDefinitionID,
		"assignmentID", *result.ID)

	return nil
}

// GetUserAssignedIdentityPrincipalID returns the principal (object) ID of the
// user-assigned managed identity identified by its ARM resource ID. Tests use it
// to grant data-plane roles (e.g. Managed HSM Crypto User) to a cluster's
// control-plane operator identity, whose resource ID is exposed on the cluster
// params via UserAssignedIdentitiesProfile.ControlPlaneOperators.
func (tc *perItOrDescribeTestContext) GetUserAssignedIdentityPrincipalID(ctx context.Context, identityResourceID string) (string, error) {
	resourceID, err := azcorearm.ParseResourceID(identityResourceID)
	if err != nil {
		return "", fmt.Errorf("failed to parse identity resource ID %q: %w", identityResourceID, err)
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return "", fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	msiClientFactory, err := armmsi.NewClientFactory(resourceID.SubscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return "", fmt.Errorf("failed to create MSI client factory: %w", err)
	}

	identity, err := msiClientFactory.NewUserAssignedIdentitiesClient().Get(ctx, resourceID.ResourceGroupName, resourceID.Name, nil)
	if err != nil {
		return "", fmt.Errorf("failed to get managed identity %q: %w", identityResourceID, err)
	}
	if identity.Properties == nil || identity.Properties.PrincipalID == nil {
		return "", fmt.Errorf("managed identity %q has no principal ID", identityResourceID)
	}
	return *identity.Properties.PrincipalID, nil
}

// guid generates a deterministic UUID for Azure resource names.
// This matches the pattern used in Bicep: guid(scope, principal, role).
// Uses UUID v5 (SHA-1 based) for RFC 4122 compliant deterministic UUIDs.
func guid(parts ...string) string {
	combined := strings.Join(parts, "|")
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(combined)).String()
}
