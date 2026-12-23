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

package roleassignments

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/coreapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	"github.com/Azure/ARO-HCP/backend/pkg/azure/roleassignment"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	"github.com/Azure/ARO-HCP/internal/azure"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	testSubscriptionID    = "00000000-0000-0000-0000-000000000000"
	testResourceGroupName = "test-rg"
	testClusterName       = "test-cluster"
	testTenantID          = "test-tenant-id"
	testManagedRGName     = "test-managed-rg"

	// testControlPlaneOperatorName / testDataPlaneOperatorName are real operator
	// identifiers so their role definitions can be resolved from the cluster-scoped
	// identities config. "control-plane" is control-plane only; "disk-csi-driver" has a
	// data-plane config, so the test cluster exercises both the CP and DP enumeration.
	testControlPlaneOperatorName = string(azure.ClusterOperatorIdentifierControlPlane)
	testDataPlaneOperatorName    = string(azure.ClusterOperatorIdentifierDiskCSIDriver)

	testControlPlaneIdentityID = "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/cp-identity"
	testDataPlaneIdentityID = "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/dp-identity"
	// testServiceManagedIdentityID is the cluster's single service managed identity (SMI).
	// Unlike the CP/DP operators it is not keyed in a map - it is a single identity whose
	// resolved principal ID lives on Status.MSIManagedIdentities.ServiceManagedIdentity.
	testServiceManagedIdentityID = "/subscriptions/" + testSubscriptionID +
		"/resourceGroups/" + testResourceGroupName +
		"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/smi-identity"

	testControlPlanePrincipalID   = "cp-principal-11111111-1111-1111-1111-111111111111"
	testDataPlanePrincipalID      = "dp-principal-22222222-2222-2222-2222-222222222222"
	testServiceManagedPrincipalID = "smi-principal-33333333-3333-3333-3333-333333333333"
)

// testConfig returns the real cluster-scoped identities config used to enumerate
// operator role definitions.
func testConfig() *azure.ClusterScopedIdentitiesConfig {
	return azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
}

// testManagedResourceGroupScope returns the MRG scope the controller derives from
// the cluster's CustomerProperties.Platform.ManagedResourceGroup.
func testManagedResourceGroupScope(t *testing.T) string {
	t.Helper()
	return metadataapi.Must(coreapihelpers.ToResourceGroupResourceID(testSubscriptionID, testManagedRGName)).String()
}

// testManagedResourceGroupID returns the confirmed managed resource group reference
// resource ID used to open the observation gate.
func testManagedResourceGroupID(t *testing.T) *azcorearm.ResourceID {
	t.Helper()
	return metadataapi.Must(coreapihelpers.ToResourceGroupResourceID(testSubscriptionID, testManagedRGName))
}

// testExpectedRoleAssignmentIDs returns the role assignment IDs the controller expects
// for the test cluster: one for the control-plane operator, one for the data-plane
// operator, and one for the service managed identity.
func testExpectedRoleAssignmentIDs(t *testing.T) []*azcorearm.ResourceID {
	t.Helper()
	config := testConfig()
	scope := testManagedResourceGroupScope(t)

	cpRoleDefs := config.ControlPlaneOperatorsIdentities[azure.ClusterOperatorIdentifier(testControlPlaneOperatorName)].RoleDefinitionsResourceIDs()
	require.NotEmpty(t, cpRoleDefs, "control-plane operator must have at least one role definition")
	dpRoleDefs := config.DataPlaneOperatorsIdentities[azure.ClusterOperatorIdentifier(testDataPlaneOperatorName)].RoleDefinitionsResourceIDs()
	require.NotEmpty(t, dpRoleDefs, "data-plane operator must have at least one role definition")
	smiRoleDefs := config.ServiceManagedIdentity.RoleDefinitionsResourceIDs()
	require.NotEmpty(t, smiRoleDefs, "service managed identity must have at least one role definition")

	expected := []*azcorearm.ResourceID{
		metadataapi.Must(azcorearm.ParseResourceID(
			roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(scope, testControlPlanePrincipalID, cpRoleDefs[0].String()))),
		metadataapi.Must(azcorearm.ParseResourceID(
			roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(scope, testDataPlanePrincipalID, dpRoleDefs[0].String()))),
	}
	// The service managed identity may carry more than one role definition; include a role
	// assignment for each so the expected set always matches what the controller computes.
	for _, smiRoleDef := range smiRoleDefs {
		expected = append(expected, metadataapi.Must(azcorearm.ParseResourceID(
			roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(scope, testServiceManagedPrincipalID, smiRoleDef.String()))))
	}
	return expected
}

// testUnexpectedRoleAssignmentID returns a managed-resource-group-scoped role assignment ID
// that is NOT part of the expected set - a leftover from a since-removed / replaced operator
// identity. It is used to exercise stale-pending pruning and confirmed-superset tolerance.
func testUnexpectedRoleAssignmentID(t *testing.T) *azcorearm.ResourceID {
	t.Helper()
	return metadataapi.Must(azcorearm.ParseResourceID(
		roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(
			testManagedResourceGroupScope(t),
			"unexpected-principal-99999999-9999-9999-9999-999999999999",
			"/providers/Microsoft.Authorization/roleDefinitions/99999999-9999-9999-9999-999999999999")))
}

// newTestCluster builds a Cluster addressable by the mock
// ResourcesDBClient with one control-plane operator, one data-plane operator, and a
// service managed identity, and the given deletion state.
func newTestCluster(deleting bool) *coreapi.Cluster {
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName,
	))

	cluster := &coreapi.Cluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
		TrackedResource: coreapi.TrackedResource{
			Resource: coreapi.Resource{
				ID:   resourceID,
				Name: testClusterName,
				Type: resourceID.ResourceType.String(),
			},
		},
	}
	cluster.CustomerProperties.Platform.ManagedResourceGroup = testManagedRGName
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators = map[string]*azcorearm.ResourceID{
		testControlPlaneOperatorName: metadataapi.Must(azcorearm.ParseResourceID(testControlPlaneIdentityID)),
	}
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators = map[string]*azcorearm.ResourceID{
		testDataPlaneOperatorName: metadataapi.Must(azcorearm.ParseResourceID(testDataPlaneIdentityID)),
	}
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ServiceManagedIdentity =
		metadataapi.Must(azcorearm.ParseResourceID(testServiceManagedIdentityID))
	if deleting {
		cluster.ServiceProviderProperties.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	return cluster
}

// newTestServiceProviderCluster builds a ServiceProviderCluster addressable by the
// mock ResourcesDBClient. When mrgConfirmed is true the managed resource group is
// reflected as confirmed (opening the observation gate); cpResolved / dpResolved /
// smiResolved control whether the control-plane operator / data-plane operator /
// service managed identity principal IDs are resolved on the status. roleAssignments
// is the initial observed state.
func newTestServiceProviderCluster(t *testing.T, mrgConfirmed, cpResolved, dpResolved, smiResolved bool, roleAssignments coreapi.AzureMultiReference) *coreapi.ServiceProviderCluster {
	t.Helper()
	resourceID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/" + testClusterName +
			"/" + coreapi.ServiceProviderClusterResourceTypeName +
			"/" + coreapi.ServiceProviderClusterResourceName,
	))

	serviceProviderCluster := &coreapi.ServiceProviderCluster{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   resourceID,
			PartitionKey: strings.ToLower(resourceID.SubscriptionID),
		},
	}
	if mrgConfirmed {
		serviceProviderCluster.Status.AzureResources.ManagedResourceGroup.AzureResource = testManagedResourceGroupID(t)
	}
	if cpResolved {
		serviceProviderCluster.Status.MSIManagedIdentities.ControlPlaneOperatorsIdentities = map[string]*coreapi.ServiceProviderClusterControlPlaneOperatorIdentity{
			strings.ToLower(testControlPlaneIdentityID): {
				ResourceID:  metadataapi.Must(azcorearm.ParseResourceID(testControlPlaneIdentityID)),
				PrincipalID: ptr.To(testControlPlanePrincipalID),
			},
		}
	}
	if dpResolved {
		serviceProviderCluster.Status.DataPlaneOperatorsManagedIdentities.Identities = map[string]*coreapi.ServiceProviderClusterDataPlaneOperatorManagedIdentity{
			strings.ToLower(testDataPlaneIdentityID): {
				ResourceID:  metadataapi.Must(azcorearm.ParseResourceID(testDataPlaneIdentityID)),
				PrincipalID: ptr.To(testDataPlanePrincipalID),
			},
		}
	}
	if smiResolved {
		serviceProviderCluster.Status.MSIManagedIdentities.ServiceManagedIdentity = &coreapi.ServiceProviderClusterServiceManagedIdentity{
			ResourceID:  metadataapi.Must(azcorearm.ParseResourceID(testServiceManagedIdentityID)),
			PrincipalID: ptr.To(testServiceManagedPrincipalID),
		}
	}
	serviceProviderCluster.Status.AzureResources.RoleAssignments = roleAssignments
	return serviceProviderCluster
}

// newTestSubscription builds a Subscription for the SliceSubscriptionLister.
func newTestSubscription(tenantID *string) *coreapi.Subscription {
	subscriptionResourceID := metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/" + testSubscriptionID))
	return &coreapi.Subscription{
		CosmosMetadata: coreapi.CosmosMetadata{
			ResourceID:   subscriptionResourceID,
			PartitionKey: strings.ToLower(subscriptionResourceID.SubscriptionID),
		},
		Properties: &coreapi.SubscriptionProperties{
			TenantId: tenantID,
		},
	}
}

// roleAssignmentNotFoundError returns an *azcore.ResponseError that
// azureclient.IsRoleAssignmentNotFoundErr recognizes as a missing role assignment.
func roleAssignmentNotFoundError() *azcore.ResponseError {
	return &azcore.ResponseError{
		ErrorCode:  "RoleAssignmentNotFound",
		StatusCode: http.StatusNotFound,
		RawResponse: &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"RoleAssignmentNotFound","message":"Role assignment not found."}}`)),
			Request: &http.Request{
				Method: http.MethodGet,
				URL:    &url.URL{Scheme: "https", Host: "management.azure.com", Path: "/ra"},
			},
		},
	}
}

// roleAssignmentAlreadyExistsError returns the *azcore.ResponseError Azure sends (error code
// RoleAssignmentExists, HTTP 409) when a role assignment for the same principal + role definition
// at the same scope already exists under a different name. Because the backend uses deterministic
// names, this error is unexpected and must surface (it is no longer swallowed).
func roleAssignmentAlreadyExistsError() *azcore.ResponseError {
	return &azcore.ResponseError{
		ErrorCode:  "RoleAssignmentExists",
		StatusCode: http.StatusConflict,
		RawResponse: &http.Response{
			Status:     "409 Conflict",
			StatusCode: http.StatusConflict,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"RoleAssignmentExists","message":"The role assignment already exists."}}`)),
			Request: &http.Request{
				Method: http.MethodPut,
				URL:    &url.URL{Scheme: "https", Host: "management.azure.com", Path: "/ra"},
			},
		},
	}
}

// roleAssignmentGenericError returns an *azcore.ResponseError that is neither a
// not-found nor an already-exists error, so a create failing with it must surface.
func roleAssignmentGenericError() *azcore.ResponseError {
	return &azcore.ResponseError{
		ErrorCode:  "AuthorizationFailed",
		StatusCode: http.StatusForbidden,
		RawResponse: &http.Response{
			Status:     "403 Forbidden",
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"AuthorizationFailed","message":"The client does not have authorization."}}`)),
			Request: &http.Request{
				Method: http.MethodPut,
				URL:    &url.URL{Scheme: "https", Host: "management.azure.com", Path: "/ra"},
			},
		},
	}
}

// testFixedNow is the fixed "now" the test fake clock reports, so tests can compute
// earliest-recheck times relative to it deterministically.
func testFixedNow() time.Time {
	return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
}

func newTestSyncer(mockResourcesDB corecosmosstorage.ResourcesDBClient, fpaClientBuilder azureclient.FirstPartyApplicationClientBuilder) *roleAssignmentsSyncer {
	return &roleAssignmentsSyncer{
		resourcesDBClient:             mockResourcesDB,
		clusterLister:                 &corelistertesting.DBClusterLister{ResourcesDBClient: mockResourcesDB},
		serviceProviderClusterLister:  &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: mockResourcesDB},
		subscriptionLister:            &corelistertesting.SliceSubscriptionLister{Subscriptions: []*coreapi.Subscription{newTestSubscription(ptr.To(testTenantID))}},
		azureFPAClientBuilder:         fpaClientBuilder,
		clusterScopedIdentitiesConfig: testConfig(),
		clock:                         clocktesting.NewFakeClock(testFixedNow()),
	}
}

var testHCPClusterKey = controllerutils.HCPClusterKey{
	SubscriptionID:    testSubscriptionID,
	ResourceGroupName: testResourceGroupName,
	HCPClusterName:    testClusterName,
}

// TestExpectedRoleAssignmentsDeterministicOrder verifies that expectedRoleAssignments returns
// its slice in a stable order (sorted by the canonical, case-insensitive resource ID) regardless
// of Go's randomized iteration over the operator maps. A stable order keeps the persisted
// PendingAzureResources / AzureResources ordering from flapping between passes, which would
// otherwise make the slice-order-sensitive reflect.DeepEqual check report spurious changes and
// drive redundant Cosmos writes (and precondition conflicts) even when the SET is unchanged.
func TestExpectedRoleAssignmentsDeterministicOrder(t *testing.T) {
	t.Parallel()

	config := testConfig()

	// Build a cluster whose ControlPlaneOperators map holds every dev-config control-plane
	// operator that has role definitions - several entries, so map-iteration randomization would
	// scramble the output order between calls if it were not sorted.
	controlPlaneOperators := map[string]*azcorearm.ResourceID{}
	resolvedIdentities := map[string]*coreapi.ServiceProviderClusterControlPlaneOperatorIdentity{}
	for identifier, identity := range config.ControlPlaneOperatorsIdentities {
		if identity == nil || len(identity.RoleDefinitionsResourceIDs()) == 0 {
			continue
		}
		name := string(identifier)
		identityID := metadataapi.Must(azcorearm.ParseResourceID(
			"/subscriptions/" + testSubscriptionID +
				"/resourceGroups/" + testResourceGroupName +
				"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/cp-" + name))
		controlPlaneOperators[name] = identityID
		resolvedIdentities[strings.ToLower(identityID.String())] = &coreapi.ServiceProviderClusterControlPlaneOperatorIdentity{
			ResourceID:  identityID,
			PrincipalID: ptr.To("cp-principal-" + name),
		}
	}
	require.GreaterOrEqual(t, len(controlPlaneOperators), 2, "need multiple control-plane operators to exercise map-order randomization")

	cluster := newTestCluster(false)
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators = controlPlaneOperators
	// Exercise the control-plane operators (plus the always-present service managed identity);
	// data-plane enumeration is not needed here.
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators = nil

	serviceProviderCluster := newTestServiceProviderCluster(t, true, false, false, true, coreapi.AzureMultiReference{})
	serviceProviderCluster.Status.MSIManagedIdentities.ControlPlaneOperatorsIdentities = resolvedIdentities

	syncer := &roleAssignmentsSyncer{clusterScopedIdentitiesConfig: config}

	order := func(defs []roleAssignmentDefinition) []string {
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = strings.ToLower(d.resourceID.String())
		}
		return out
	}

	first, err := syncer.expectedRoleAssignments(cluster, serviceProviderCluster)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	require.True(t, slices.IsSortedFunc(first, func(a, b roleAssignmentDefinition) int {
		return strings.Compare(strings.ToLower(a.resourceID.String()), strings.ToLower(b.resourceID.String()))
	}), "expectedRoleAssignments must return a slice sorted by canonical resource ID")

	// Despite Go randomizing map iteration order per range statement, every call must yield the
	// same order.
	want := order(first)
	for n := 0; n < 64; n++ {
		got, err := syncer.expectedRoleAssignments(cluster, serviceProviderCluster)
		require.NoError(t, err)
		require.Equal(t, want, order(got), "expectedRoleAssignments order must be deterministic across calls")
	}
}

// TestExpectedRoleAssignmentsAutoNodeGatedOnEnablement pins that the autonode
// operator's role assignments are granted only for clusters with AutoNode
// enabled. Admission rejects new creates that supply the identity on a
// disabled cluster, but a stored document written during version skew or
// rollback can still carry it. Such a cluster must not receive the
// assignments. The gate reads the operator's requirement from the config
// and runs before principal
// resolution, so a disabled cluster never waits on the autonode principal. A
// previously-confirmed assignment is retained but never queried or recreated
// (see TestRoleAssignmentsSyncerSyncOnceExtraConfirmedRetained).
func TestExpectedRoleAssignmentsAutoNodeGatedOnEnablement(t *testing.T) {
	t.Parallel()

	config := testConfig()
	autonodeRoleDefs := config.DataPlaneOperatorsIdentities[azure.ClusterOperatorIdentifierAutoNode].RoleDefinitionsResourceIDs()
	require.NotEmpty(t, autonodeRoleDefs, "the autonode operator must have role definitions")

	autonodeIdentityID := metadataapi.Must(azcorearm.ParseResourceID(
		"/subscriptions/" + testSubscriptionID +
			"/resourceGroups/" + testResourceGroupName +
			"/providers/Microsoft.ManagedIdentity/userAssignedIdentities/dp-autonode"))
	const autonodePrincipalID = "autonode-principal-00000000-0000-0000-0000-000000000001"

	autonodeAssignmentIDs := func(t *testing.T) []string {
		t.Helper()
		var ids []string
		for _, roleDef := range autonodeRoleDefs {
			ids = append(ids, strings.ToLower(roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(
				testManagedResourceGroupScope(t), autonodePrincipalID, roleDef.String())))
		}
		return ids
	}

	t.Run("disabled cluster with a supplied identity receives no autonode assignments", func(t *testing.T) {
		t.Parallel()

		cluster := newTestCluster(false)
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators[string(azure.ClusterOperatorIdentifierAutoNode)] = autonodeIdentityID
		// The autonode principal is deliberately unresolved: the gate must run
		// before principal resolution.
		serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})

		syncer := &roleAssignmentsSyncer{clusterScopedIdentitiesConfig: config}
		require.True(t, syncer.NeedsWork(cluster, serviceProviderCluster), "an unresolved AutoNode identity must not block other roles")
		got, err := syncer.expectedRoleAssignments(cluster, serviceProviderCluster)
		require.NoError(t, err, "an unresolved autonode principal must not fail a disabled cluster")

		var gotIDs []string
		for _, d := range got {
			gotIDs = append(gotIDs, strings.ToLower(d.resourceID.String()))
		}
		for _, want := range autonodeAssignmentIDs(t) {
			require.NotContains(t, gotIDs, want, "a disabled cluster must not receive autonode role assignments")
		}
	})

	t.Run("enabled cluster with a supplied identity receives the autonode assignments", func(t *testing.T) {
		t.Parallel()

		cluster := newTestCluster(false)
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators[string(azure.ClusterOperatorIdentifierAutoNode)] = autonodeIdentityID
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
		serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})
		syncer := &roleAssignmentsSyncer{clusterScopedIdentitiesConfig: config}
		require.False(t, syncer.NeedsWork(cluster, serviceProviderCluster), "an enabled cluster must wait for its AutoNode principal")
		serviceProviderCluster.Status.DataPlaneOperatorsManagedIdentities.Identities[strings.ToLower(autonodeIdentityID.String())] = &coreapi.ServiceProviderClusterDataPlaneOperatorManagedIdentity{
			ResourceID:  autonodeIdentityID,
			PrincipalID: ptr.To(autonodePrincipalID),
		}

		got, err := syncer.expectedRoleAssignments(cluster, serviceProviderCluster)
		require.NoError(t, err)

		var gotIDs []string
		for _, d := range got {
			gotIDs = append(gotIDs, strings.ToLower(d.resourceID.String()))
		}
		for _, want := range autonodeAssignmentIDs(t) {
			require.Contains(t, gotIDs, want, "an enabled cluster must receive the autonode role assignments")
		}
	})
}

// TestRoleAssignmentsSyncerSyncOnceReconcile exercises the two-pass reconcile end to end
// through the mock Cosmos DB, listers, and Azure client. Pass 1 queries Azure once per
// expected role assignment (one control-plane operator, one data-plane operator, and the
// service managed identity): an assignment that exists is confirmed, and one that is missing
// is recorded pending and created in pass 2 - a freshly-created assignment stays pending this
// pass and confirms on a later GetByID.
func TestRoleAssignmentsSyncerSyncOnceReconcile(t *testing.T) {
	t.Parallel()

	expectedIDs := testExpectedRoleAssignmentIDs(t)

	testCases := []struct {
		name             string
		getByIDErr       error
		createErr        error
		expectCreate     bool
		expectErr        bool
		expectPending    []*azcorearm.ResourceID
		expectConfirmed  []*azcorearm.ResourceID
		expectRecheckSet bool
	}{
		{
			// Not found in Azure: recorded pending and created; a freshly-created assignment
			// stays pending this pass and confirms on a later GetByID.
			name:             "not found is created and left pending this pass",
			getByIDErr:       roleAssignmentNotFoundError(),
			createErr:        nil,
			expectCreate:     true,
			expectPending:    expectedIDs,
			expectConfirmed:  nil,
			expectRecheckSet: false,
		},
		{
			// A create returning RoleAssignmentExists (409) is NOT swallowed: because the
			// assignment name is deterministic, that error is unexpected, so it surfaces (wrapped)
			// and the sync retries. The pending intent was persisted in pass 1, so the assignment
			// stays pending and is never confirmed this pass.
			name:             "create already exists surfaces the error and stays pending",
			getByIDErr:       roleAssignmentNotFoundError(),
			createErr:        roleAssignmentAlreadyExistsError(),
			expectCreate:     true,
			expectErr:        true,
			expectPending:    expectedIDs,
			expectConfirmed:  nil,
			expectRecheckSet: false,
		},
		{
			// Already exists in Azure: confirmed without a create; with nothing left pending
			// the recheck window is scheduled.
			name:             "exists is confirmed and schedules the recheck window",
			getByIDErr:       nil,
			createErr:        nil,
			expectCreate:     false,
			expectPending:    nil,
			expectConfirmed:  expectedIDs,
			expectRecheckSet: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

			cluster := newTestCluster(false)
			// Start from empty tracked state so NeedsWork sees work and the loop runs.
			serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})

			mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
			require.NoError(t, err)

			ctrl := gomock.NewController(t)
			mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
			mockRAClient.EXPECT().
				GetByID(gomock.Any(), gomock.Any(), nil).
				Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, tc.getByIDErr).
				Times(len(expectedIDs))
			if tc.expectCreate {
				mockRAClient.EXPECT().
					Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil).
					DoAndReturn(assertCreateParams(t, expectedIDs, tc.createErr)).
					Times(len(expectedIDs))
			} else {
				mockRAClient.EXPECT().
					Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Times(0)
			}
			// The FPA client is built exactly once and reused across both passes.
			fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
			fpaClientBuilder.EXPECT().
				RoleAssignmentsClient(testTenantID, testSubscriptionID).
				Return(mockRAClient, nil).
				Times(1)

			syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

			syncErr := syncer.SyncOnce(ctx, testHCPClusterKey)
			if tc.expectErr {
				require.Error(t, syncErr)
			} else {
				require.NoError(t, syncErr)
			}

			updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, err)

			got := updated.Status.AzureResources.RoleAssignments
			assertResourceIDSetEqual(t, tc.expectPending, got.PendingAzureResources, "PendingAzureResources")
			assertResourceIDSetEqual(t, tc.expectConfirmed, got.AzureResources, "AzureResources")
			if tc.expectRecheckSet {
				assertRecheckScheduled(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName])
			} else {
				assert.Nil(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName], "recheck time must not be set while work remains")
			}
		})
	}
}

// TestRoleAssignmentsSyncerSyncOncePersistsPendingBeforeCreate verifies the core ordering of
// the two-pass reconcile: the pending intent is persisted to Cosmos BEFORE any
// RoleAssignmentsClient.Create call. It asserts this by reading the persisted document from
// inside the Create mock and requiring that the pending set is already recorded there.
func TestRoleAssignmentsSyncerSyncOncePersistsPendingBeforeCreate(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// Empty tracked state: pass 1 classifies both expected assignments as missing.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentNotFoundError()).
		Times(len(expectedIDs))
	// Ordering assertion: by the time any Create runs, the classified pending intent for every
	// expected assignment must already be persisted in Cosmos (pass 1 + persist ran first).
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil).
		DoAndReturn(func(_ context.Context, _, _ string, _ armauthorization.RoleAssignmentCreateParameters, _ *armauthorization.RoleAssignmentsClientCreateOptions) (armauthorization.RoleAssignmentsClientCreateResponse, error) {
			persisted, getErr := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
			require.NoError(t, getErr, "reading persisted ServiceProviderCluster during Create")
			assertResourceIDSetEqual(t, expectedIDs, persisted.Status.AzureResources.RoleAssignments.PendingAzureResources, "PendingAzureResources persisted before Create")
			return armauthorization.RoleAssignmentsClientCreateResponse{}, nil
		}).
		Times(len(expectedIDs))
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// Freshly-created assignments stay pending this pass (they confirm on a later GetByID).
	assertResourceIDSetEqual(t, expectedIDs, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
	assert.Nil(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName], "no recheck window while work remains")
}

// preconditionFailingReplaceDB wraps a ResourcesDBClient so that
// ServiceProviderClusters(...).Replace always fails with a Cosmos precondition
// (optimistic-concurrency) error; every other operation - including Get - delegates to the
// wrapped client. It drives the precondition-retry path.
type preconditionFailingReplaceDB struct {
	corecosmosstorage.ResourcesDBClient
}

func (d preconditionFailingReplaceDB) ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName string) cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster] {
	return preconditionFailingReplaceCRUD{ResourceCRUD: d.ResourcesDBClient.ServiceProviderClusters(subscriptionID, resourceGroupName, clusterName)}
}

type preconditionFailingReplaceCRUD struct {
	cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster]
}

func (preconditionFailingReplaceCRUD) Replace(context.Context, *coreapi.ServiceProviderCluster, *azcosmos.ItemOptions) (*coreapi.ServiceProviderCluster, error) {
	return nil, corecosmosstoragetesting.NewPreconditionFailedError()
}

// TestRoleAssignmentsSyncerSyncOncePreconditionFailureSkipsCreate verifies that when the pass-1
// persist of the pending intent fails with a Cosmos precondition (optimistic-concurrency)
// conflict, the syncer does NOT proceed to create: pass 2 (Create) never runs before the pending
// intent is persisted, and SyncOnce returns nil (the conflicting write fires a watch event that
// re-enqueues us, so no explicit re-enqueue is needed).
func TestRoleAssignmentsSyncerSyncOncePreconditionFailureSkipsCreate(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// Empty tracked state so pass 1 classifies both expected assignments as missing and the
	// persist is a real change (which the wrapper then fails with a precondition error).
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// Pass 1 classifies via GetByID (both missing); pass 2 must NOT run, so Create is forbidden.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentNotFoundError()).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	// Wrap the DB so the pass-1 persist (Replace) fails with a precondition error.
	syncer := newTestSyncer(preconditionFailingReplaceDB{ResourcesDBClient: mockResourcesDB}, fpaClientBuilder)

	// (a) SyncOnce returns nil, (b) no Create ran (asserted by gomock Times(0)); the controller
	// relies on the conflicting writer's watch event to re-enqueue it rather than a timed re-enqueue.
	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))
}

// TestRoleAssignmentsSyncerSyncOnceClassifyErrorSkipsPersistAndCreate verifies that when a pass-1
// GetByID returns an unknown (non-nil, non-not-found) error, the syncer cannot cleanly classify
// every expected assignment, so it returns the joined error WITHOUT persisting partial state or
// creating anything.
func TestRoleAssignmentsSyncerSyncOnceClassifyErrorSkipsPersistAndCreate(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// Empty tracked state so NeedsWork sees work and syncRoleAssignments runs.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// Every classify GetByID fails with an unknown (non-not-found) error; Create must never run.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentGenericError()).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	// The joined classify error is returned...
	require.Error(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	// ...and nothing was persisted: the early return happens before the pass-1 persist, so the
	// tracked role-assignment state stays empty (no partial pending intent written).
	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources (nothing persisted)")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources (nothing persisted)")
}

// TestRoleAssignmentsSyncerSyncOnceCreateErrorStaysPending verifies that when creating a
// role assignment fails, SyncOnce returns the error and leaves the assignment pending
// (never confirmed).
func TestRoleAssignmentsSyncerSyncOnceCreateErrorStaysPending(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		PendingAzureResources: expectedIDs,
	})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// Azure reports every assignment missing (pass 1) and every create fails (pass 2). Every
	// assignment is processed (the reconcile does not abort on the first error) and the joined
	// error is returned, leaving each assignment pending.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentNotFoundError()).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientCreateResponse{}, roleAssignmentGenericError()).
		Times(len(expectedIDs))
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.Error(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, expectedIDs, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
	assert.Nil(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName], "recheck time must not be set while work remains")
}

// TestRoleAssignmentsSyncerSyncOnceStalePendingDropped verifies that a pending entry that is
// no longer expected (e.g. an operator identity was replaced) is dropped: pass 1 iterates only
// the expected set, so the overwrite of PendingAzureResources leaves the stale entry behind.
// The stale entry is never queried.
func TestRoleAssignmentsSyncerSyncOnceStalePendingDropped(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)
	staleID := testUnexpectedRoleAssignmentID(t)

	cluster := newTestCluster(false)
	// A stale (no-longer-expected) entry lingers in pending; the expected assignments exist.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources:        expectedIDs,
		PendingAzureResources: []*azcorearm.ResourceID{staleID},
	})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// The loop queries only the expected set (both still exist); the stale entry is never
	// queried and is dropped by the overwrite.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, nil).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// The stale entry is gone; only the expected (confirmed) assignments remain.
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, expectedIDs, got.AzureResources, "AzureResources")
	assertRecheckScheduled(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName])
}

// TestRoleAssignmentsSyncerSyncOnceRecheckAllPresentReschedules verifies that when the
// earliest-recheck window has elapsed and every confirmed role assignment is still present
// in Azure, SyncOnce re-verifies them (no create) and pushes the recheck window out.
func TestRoleAssignmentsSyncerSyncOnceRecheckAllPresentReschedules(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// The recheck window has already elapsed, so the confirmed set is re-verified.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: expectedIDs,
	})
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: {Time: testFixedNow().Add(-time.Minute)}}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// Every confirmed assignment is re-verified and still present; nothing is created.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, nil).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, expectedIDs, got.AzureResources, "AzureResources")
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertRecheckScheduled(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName])
}

// TestRoleAssignmentsSyncerSyncOnceRecheckDisappearedRecreatesStaysPending verifies that when
// the recheck window has elapsed and a confirmed role assignment has disappeared from Azure,
// the two-pass reconcile re-creates it - and, per the two-pass design, a freshly-created
// assignment stays pending this pass (it confirms on a later GetByID) with the recheck window
// cleared while work remains.
func TestRoleAssignmentsSyncerSyncOnceRecheckDisappearedRecreatesStaysPending(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// The recheck window has already elapsed; the confirmed assignments have since disappeared.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: expectedIDs,
	})
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: {Time: testFixedNow().Add(-time.Minute)}}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// Pass 1 finds each assignment gone (one GetByID per expected); pass 2 re-creates them.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentNotFoundError()).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil).
		DoAndReturn(assertCreateParams(t, expectedIDs, nil)).
		Times(len(expectedIDs))
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	// The client is built exactly once and reused across both passes.
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// Recreated this pass -> pending (not yet confirmed); recheck cleared while work remains.
	assertResourceIDSetEqual(t, expectedIDs, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
	assert.Nil(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName], "recheck time must be cleared while work remains")
}

// TestRoleAssignmentsSyncerSyncOnceNilRecheckDoesOneRecheck verifies that a nil recheck time
// (no entry in Spec.EarliestRecheckTimesByController) is treated as due: an existing cluster
// confirmed before this controller tracked the window does one reconcile pass on rollout (the
// accepted one-time recheck), re-verifying every expected assignment and then scheduling a
// future window.
func TestRoleAssignmentsSyncerSyncOnceNilRecheckDoesOneRecheck(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	// Confirmed and pending-empty, but the recheck time is nil (never initialized).
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: expectedIDs,
	})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// One recheck runs: every expected assignment is queried once and found present.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, nil).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// One recheck ran (all present -> confirmed) and a future window is now scheduled.
	assertResourceIDSetEqual(t, expectedIDs, got.AzureResources, "AzureResources")
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertRecheckScheduled(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName])
}

// TestRoleAssignmentsSyncerSyncOnceRecheckPartialDisappearance verifies that on an elapsed
// recheck where only some confirmed assignments have disappeared, the two-pass reconcile keeps
// the still-present ones confirmed and re-creates the missing one - which stays pending this
// pass (it confirms on a later GetByID). The recheck window is cleared while work remains.
func TestRoleAssignmentsSyncerSyncOnceRecheckPartialDisappearance(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)
	require.GreaterOrEqual(t, len(expectedIDs), 2, "test needs at least two expected assignments to exercise partial disappearance")
	// The first expected assignment still exists; the rest have disappeared and are re-created.
	presentID := expectedIDs[0]
	missingIDs := expectedIDs[1:]

	cluster := newTestCluster(false)
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: expectedIDs,
	})
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: {Time: testFixedNow().Add(-time.Minute)}}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// presentID still exists; missingID is gone. Each expected assignment is queried once.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		DoAndReturn(func(_ context.Context, id string, _ *armauthorization.RoleAssignmentsClientGetByIDOptions) (armauthorization.RoleAssignmentsClientGetByIDResponse, error) {
			if strings.EqualFold(id, presentID.String()) {
				return armauthorization.RoleAssignmentsClientGetByIDResponse{}, nil
			}
			return armauthorization.RoleAssignmentsClientGetByIDResponse{}, roleAssignmentNotFoundError()
		}).
		Times(len(expectedIDs))
	// Only the missing assignments are (re-)created.
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), nil).
		DoAndReturn(assertCreateParams(t, missingIDs, nil)).
		Times(len(missingIDs))
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// The still-present assignment stays confirmed; the missing ones are re-created and pending.
	assertResourceIDSetEqual(t, []*azcorearm.ResourceID{presentID}, got.AzureResources, "AzureResources")
	assertResourceIDSetEqual(t, missingIDs, got.PendingAzureResources, "PendingAzureResources")
	assert.Nil(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName], "recheck time must be cleared while work remains")
}

// TestRoleAssignmentsSyncerSyncOnceExtraConfirmedRetained verifies the accepted-leak handling:
// a previously-confirmed role assignment that is no longer expected (e.g. after an identity or
// name-scheme change) is RETAINED in AzureResources rather than dropped - it is never
// re-queried, and it does not count as work nor block the recheck-window scheduling. Its
// deletion is deferred to managed identity replacement support.
func TestRoleAssignmentsSyncerSyncOnceExtraConfirmedRetained(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)
	extraID := testUnexpectedRoleAssignmentID(t)
	confirmedWithExtra := append(append([]*azcorearm.ResourceID{}, expectedIDs...), extraID)

	cluster := newTestCluster(false)
	// A previously-confirmed assignment (extraID) is no longer expected; the recheck is due.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: confirmedWithExtra,
	})
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: {Time: testFixedNow().Add(-time.Minute)}}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	mockRAClient := azureclient.NewMockRoleAssignmentsClient(ctrl)
	// The loop iterates the expected set only; the extra is never queried. Both expected exist.
	mockRAClient.EXPECT().
		GetByID(gomock.Any(), gomock.Any(), nil).
		Return(armauthorization.RoleAssignmentsClientGetByIDResponse{}, nil).
		Times(len(expectedIDs))
	mockRAClient.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Times(0)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().
		RoleAssignmentsClient(testTenantID, testSubscriptionID).
		Return(mockRAClient, nil).
		Times(1)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// The extra is retained alongside the expected set; nothing pending, and the recheck window
	// is still scheduled (retained extras are not in the expected set, so they are not work).
	assertResourceIDSetEqual(t, confirmedWithExtra, got.AzureResources, "AzureResources")
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertRecheckScheduled(t, updated.Spec.EarliestRecheckTimesByController[RoleAssignmentsControllerName])
}

// TestRoleAssignmentsSyncerSyncOnceSteadyStateSkipsAzure verifies the NeedsWork
// short-circuit end to end: when every expected role assignment is already confirmed,
// nothing is pending, and the earliest-recheck time is still in the future, the controller
// neither builds the FPA client nor queries Azure, and makes no write.
func TestRoleAssignmentsSyncerSyncOnceSteadyStateSkipsAzure(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(false)
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		AzureResources: expectedIDs,
	})
	serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: {Time: testFixedNow().Add(12 * time.Hour)}}

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().RoleAssignmentsClient(gomock.Any(), gomock.Any()).Times(0)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, expectedIDs, got.AzureResources, "AzureResources")
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
}

// TestRoleAssignmentsSyncerSyncOnceUnresolvedPrincipalSkipsAzure verifies that while a
// principal ID is not yet resolved the controller skips entirely (no FPA client, no
// Azure calls, no write) rather than persisting a partial pending set.
func TestRoleAssignmentsSyncerSyncOnceUnresolvedPrincipalSkipsAzure(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	cluster := newTestCluster(false)
	// Control-plane principal resolved, data-plane principal not resolved yet.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, false, true, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().RoleAssignmentsClient(gomock.Any(), gomock.Any()).Times(0)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
}

// TestRoleAssignmentsSyncerSyncOnceUnresolvedServiceManagedIdentitySkipsAzure verifies that
// while the service managed identity's principal ID is not yet resolved (control-plane and
// data-plane principals are), the controller skips entirely (no FPA client, no Azure calls,
// no write) rather than persisting a partial pending set that omits the SMI assignment.
func TestRoleAssignmentsSyncerSyncOnceUnresolvedServiceManagedIdentitySkipsAzure(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	cluster := newTestCluster(false)
	// Control-plane and data-plane principals resolved, service managed identity not yet.
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, false, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().RoleAssignmentsClient(gomock.Any(), gomock.Any()).Times(0)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
}

// TestRoleAssignmentsSyncerSyncOnceDeletingIsNoOp verifies that a deleting cluster is a
// genuine no-op: the controller never builds the FPA client, never queries Azure, and
// leaves the observed state untouched (even with a pending reference).
func TestRoleAssignmentsSyncerSyncOnceDeletingIsNoOp(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))
	expectedIDs := testExpectedRoleAssignmentIDs(t)

	cluster := newTestCluster(true) // deleting
	serviceProviderCluster := newTestServiceProviderCluster(t, true, true, true, true, coreapi.AzureMultiReference{
		PendingAzureResources: expectedIDs,
	})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().RoleAssignmentsClient(gomock.Any(), gomock.Any()).Times(0)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	// The reference must be unchanged (still pending, nothing confirmed).
	assertResourceIDSetEqual(t, expectedIDs, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
}

// TestRoleAssignmentsSyncerSyncOnceManagedResourceGroupNotConfirmedGate verifies the
// gate: while the managed resource group is not confirmed, the controller does nothing
// (no FPA client, no Azure calls, no write).
func TestRoleAssignmentsSyncerSyncOnceManagedResourceGroupNotConfirmedGate(t *testing.T) {
	t.Parallel()

	ctx := utils.ContextWithLogger(context.Background(), testr.New(t))

	cluster := newTestCluster(false)
	serviceProviderCluster := newTestServiceProviderCluster(t, false, true, true, true, coreapi.AzureMultiReference{})

	mockResourcesDB, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{cluster, serviceProviderCluster})
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	fpaClientBuilder := azureclient.NewMockFirstPartyApplicationClientBuilder(ctrl)
	fpaClientBuilder.EXPECT().RoleAssignmentsClient(gomock.Any(), gomock.Any()).Times(0)

	syncer := newTestSyncer(mockResourcesDB, fpaClientBuilder)

	require.NoError(t, syncer.SyncOnce(ctx, testHCPClusterKey))

	updated, err := mockResourcesDB.ServiceProviderClusters(testSubscriptionID, testResourceGroupName, testClusterName).Get(ctx, coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	got := updated.Status.AzureResources.RoleAssignments
	assertResourceIDSetEqual(t, nil, got.PendingAzureResources, "PendingAzureResources")
	assertResourceIDSetEqual(t, nil, got.AzureResources, "AzureResources")
}

// TestRoleAssignmentsSyncerNeedsWork verifies the NeedsWork short-circuit, including
// the resolvable-principal gate for the control-plane operator, data-plane operator, and
// service managed identities.
func TestRoleAssignmentsSyncerNeedsWork(t *testing.T) {
	t.Parallel()

	expectedIDs := testExpectedRoleAssignmentIDs(t)
	// supersetIDs is the expected set plus a leftover assignment from a since-replaced
	// operator identity; a confirmed superset must be tolerated (not treated as work).
	supersetIDs := append(append([]*azcorearm.ResourceID{}, expectedIDs...), testUnexpectedRoleAssignmentID(t))

	testCases := []struct {
		name         string
		mrgConfirmed bool
		cpResolved   bool
		dpResolved   bool
		smiResolved  bool
		roleAssign   coreapi.AzureMultiReference
		recheckTime  *metav1.Time
		expect       bool
	}{
		{
			name:         "managed resource group not confirmed has no work",
			mrgConfirmed: false, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{},
			expect:     false,
		},
		{
			name:         "control-plane principal unresolved has no work",
			mrgConfirmed: true, cpResolved: false, dpResolved: true, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{},
			expect:     false,
		},
		{
			name:         "data-plane principal unresolved has no work",
			mrgConfirmed: true, cpResolved: true, dpResolved: false, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{},
			expect:     false,
		},
		{
			name:         "service managed identity principal unresolved has no work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: false,
			roleAssign: coreapi.AzureMultiReference{},
			expect:     false,
		},
		{
			name:         "all principals resolved and empty role assignments needs work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{},
			expect:     true,
		},
		{
			name:         "pending role assignment needs work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{PendingAzureResources: expectedIDs},
			expect:     true,
		},
		{
			name:         "all expected confirmed with future recheck has no work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign:  coreapi.AzureMultiReference{AzureResources: expectedIDs},
			recheckTime: &metav1.Time{Time: testFixedNow().Add(12 * time.Hour)},
			expect:      false,
		},
		{
			name:         "all expected confirmed with nil recheck needs work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign: coreapi.AzureMultiReference{AzureResources: expectedIDs},
			expect:     true,
		},
		{
			name:         "all expected confirmed with elapsed recheck needs work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign:  coreapi.AzureMultiReference{AzureResources: expectedIDs},
			recheckTime: &metav1.Time{Time: testFixedNow().Add(-time.Minute)},
			expect:      true,
		},
		{
			// A confirmed superset (leftover role from a previous operator identity) with a
			// future recheck is steady state - not work.
			name:         "confirmed superset of expected with future recheck has no work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign:  coreapi.AzureMultiReference{AzureResources: supersetIDs},
			recheckTime: &metav1.Time{Time: testFixedNow().Add(12 * time.Hour)},
			expect:      false,
		},
		{
			// A confirmed superset still needs work once the recheck interval has elapsed.
			name:         "confirmed superset of expected with elapsed recheck needs work",
			mrgConfirmed: true, cpResolved: true, dpResolved: true, smiResolved: true,
			roleAssign:  coreapi.AzureMultiReference{AzureResources: supersetIDs},
			recheckTime: &metav1.Time{Time: testFixedNow().Add(-time.Minute)},
			expect:      true,
		},
	}

	syncer := &roleAssignmentsSyncer{
		clusterScopedIdentitiesConfig: testConfig(),
		clock:                         clocktesting.NewFakeClock(testFixedNow()),
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := newTestCluster(false)
			serviceProviderCluster := newTestServiceProviderCluster(t, tc.mrgConfirmed, tc.cpResolved, tc.dpResolved, tc.smiResolved, tc.roleAssign)
			if tc.recheckTime != nil {
				serviceProviderCluster.Spec.EarliestRecheckTimesByController = map[string]*metav1.Time{RoleAssignmentsControllerName: tc.recheckTime}
			}
			assert.Equal(t, tc.expect, syncer.NeedsWork(cluster, serviceProviderCluster))
		})
	}
}

// assertResourceIDSetEqual compares two slices of resource IDs as case-insensitive
// sets (the controller's slice order depends on map iteration order).
func assertResourceIDSetEqual(t *testing.T, expected, actual []*azcorearm.ResourceID, field string) {
	t.Helper()
	toSet := func(ids []*azcorearm.ResourceID) map[string]struct{} {
		set := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			require.NotNil(t, id, "%s contains a nil resource ID", field)
			set[strings.ToLower(id.String())] = struct{}{}
		}
		return set
	}
	assert.Equal(t, toSet(expected), toSet(actual), "%s set mismatch", field)
}

// assertCreateParams returns a gomock DoAndReturn for RoleAssignmentsClient.Create that
// verifies the create is issued at the managed resource group scope with the expected
// parameters (PrincipalID, RoleDefinitionID, PrincipalType=ServicePrincipal) and the
// deterministic name / resource ID of one of the expected role assignments, then returns
// createErr.
func assertCreateParams(t *testing.T, expectedIDs []*azcorearm.ResourceID, createErr error) func(context.Context, string, string, armauthorization.RoleAssignmentCreateParameters, *armauthorization.RoleAssignmentsClientCreateOptions) (armauthorization.RoleAssignmentsClientCreateResponse, error) {
	t.Helper()
	return func(_ context.Context, scope, name string, params armauthorization.RoleAssignmentCreateParameters, _ *armauthorization.RoleAssignmentsClientCreateOptions) (armauthorization.RoleAssignmentsClientCreateResponse, error) {
		assert.Equal(t, testManagedResourceGroupScope(t), scope, "create scope must be the managed resource group scope")
		require.NotNil(t, params.Properties, "create parameters must have Properties")
		require.NotNil(t, params.Properties.PrincipalID, "create must set PrincipalID")
		require.NotNil(t, params.Properties.RoleDefinitionID, "create must set RoleDefinitionID")
		require.NotNil(t, params.Properties.PrincipalType, "create must set PrincipalType")
		assert.Equal(t, armauthorization.PrincipalTypeServicePrincipal, *params.Properties.PrincipalType, "create must use the ServicePrincipal principal type")

		// The name and full ID must match the deterministic scheme for these params, and the
		// resulting ID must be one of the expected role assignments.
		wantID := roleassignment.ManagedResourceGroupScopedRoleAssignmentResourceID(scope, *params.Properties.PrincipalID, *params.Properties.RoleDefinitionID)
		parsed := metadataapi.Must(azcorearm.ParseResourceID(wantID))
		assert.Equal(t, parsed.Name, name, "create name must be the deterministic role assignment name")
		found := false
		for _, id := range expectedIDs {
			if strings.EqualFold(id.String(), parsed.String()) {
				found = true
				break
			}
		}
		assert.True(t, found, "created role assignment %q must be one of the expected assignments", parsed.String())

		return armauthorization.RoleAssignmentsClientCreateResponse{}, createErr
	}
}

// assertRecheckScheduled asserts the earliest-recheck time was set to roughly one recheck
// interval from the fake clock's now, within the jittered window [now+interval,
// now+interval*(1+jitterFactor)].
func assertRecheckScheduled(t *testing.T, earliest *metav1.Time) {
	t.Helper()
	require.NotNil(t, earliest, "recheck time must be set once the confirmed set is complete")
	got := earliest.Time
	minTime := testFixedNow().Add(roleAssignmentRecheckInterval)
	maxTime := testFixedNow().Add(roleAssignmentRecheckInterval + time.Duration(roleAssignmentRecheckJitterFactor*float64(roleAssignmentRecheckInterval)))
	assert.False(t, got.Before(minTime), "recheck time %s must be at least the base interval out (%s)", got, minTime)
	assert.False(t, got.After(maxTime), "recheck time %s must be within the jittered window (<= %s)", got, maxTime)
}
