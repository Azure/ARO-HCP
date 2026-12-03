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

package admission

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/api/operation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/internal/apitesting/coreapitesting"
	"github.com/Azure/ARO-HCP/internal/azure"
)

const operatorIdentitiesPath = "properties.platform.operatorsAuthentication.userAssignedIdentities"

const testOperatorIdentityPrefix = "/subscriptions/0465bc32-c654-41b8-8d87-9815d7abe8f6/resourceGroups/identity-resource-group/providers/Microsoft.ManagedIdentity/userAssignedIdentities/"

// operatorIdentitiesAdmissionContext builds the admission context these checks need. A nil config
// selects the shipped dev role set, which yields the same operator requirements as public.
func operatorIdentitiesAdmissionContext(config *azure.ClusterScopedIdentitiesConfig) *ClusterAdmissionContext {
	if config == nil {
		config = azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
	}
	return &ClusterAdmissionContext{ClusterScopedIdentitiesConfig: config}
}

// configWithVersionLimitedControlPlaneOperator pins one control plane operator to a version range.
// No operator is version-limited in the shipped configuration, so the version-support checks cannot
// be exercised without this.
func configWithVersionLimitedControlPlaneOperator(t *testing.T, operatorName azure.ClusterOperatorIdentifier, maxVersion string) *azure.ClusterScopedIdentitiesConfig {
	t.Helper()

	config := azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
	bound := metadataapi.Must(semver.ParseTolerant(maxVersion))
	operatorConfig := *config.ControlPlaneOperatorsIdentities[operatorName]
	operatorConfig.MaxVersionInclusive = &bound
	config.ControlPlaneOperatorsIdentities[operatorName] = &operatorConfig
	return config
}

// configWithVersionLimitedDataPlaneOperator is the data plane counterpart of
// configWithVersionLimitedControlPlaneOperator.
func configWithVersionLimitedDataPlaneOperator(t *testing.T, operatorName azure.ClusterOperatorIdentifier, maxVersion string) *azure.ClusterScopedIdentitiesConfig {
	t.Helper()

	config := azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
	bound := metadataapi.Must(semver.ParseTolerant(maxVersion))
	operatorConfig := *config.DataPlaneOperatorsIdentities[operatorName]
	operatorConfig.MaxVersionInclusive = &bound
	config.DataPlaneOperatorsIdentities[operatorName] = &operatorConfig
	return config
}

func hasErrorContaining(errs field.ErrorList, message, fieldPath string) bool {
	for _, err := range errs {
		if strings.Contains(err.Error(), message) && strings.Contains(err.Field, fieldPath) {
			return true
		}
	}
	return false
}

// TestAdmitClusterRequiresEachOperatorIdentity drops one required operator identity at a time and
// asserts the cluster is rejected for exactly that operator.
//
// Without a case per operator, deleting either requirement loop would go unnoticed: every fixture
// supplies every identity, so nothing else fails when the check stops running. The operator names
// are derived from the identity config rather than hardcoded because
// TestRequiredOperatorIdentitiesContract in internal/azure already pins them.
func TestAdmitClusterRequiresEachOperatorIdentity(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}
	config := azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
	version := metadataapi.Must(semver.ParseTolerant(coreapitesting.MinimumValidClusterTestCase().CustomerProperties.Version.ID))

	controlPlane := config.AlwaysRequiredControlPlaneOperators(&version)
	require.NotEmpty(t, controlPlane, "no always-required control plane operators for this version")
	for operatorName := range controlPlane {
		t.Run("control plane "+string(operatorName), func(t *testing.T) {
			cluster := coreapitesting.MinimumValidClusterTestCase()
			delete(cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators, string(operatorName))

			errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)
			require.True(t, hasErrorContaining(errs,
				fmt.Sprintf("a user-assigned identity for the %q control plane operator is required", operatorName),
				fmt.Sprintf("%s.controlPlaneOperators[%s]", operatorIdentitiesPath, operatorName)),
				"expected the requirement error for %s, got: %v", operatorName, errs)
		})
	}

	dataPlane := config.AlwaysRequiredDataPlaneOperators(&version)
	require.NotEmpty(t, dataPlane, "no always-required data plane operators for this version")
	for operatorName := range dataPlane {
		t.Run("data plane "+string(operatorName), func(t *testing.T) {
			cluster := coreapitesting.MinimumValidClusterTestCase()
			delete(cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators, string(operatorName))

			errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)
			require.True(t, hasErrorContaining(errs,
				fmt.Sprintf("a user-assigned identity for the %q data plane operator is required", operatorName),
				fmt.Sprintf("%s.dataPlaneOperators[%s]", operatorIdentitiesPath, operatorName)),
				"expected the requirement error for %s, got: %v", operatorName, errs)
		})
	}

	t.Run("a complete identity set is accepted", func(t *testing.T) {
		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, coreapitesting.MinimumValidClusterTestCase(), nil)
		for _, err := range errs {
			require.NotContains(t, err.Error(), "operator is required",
				"a complete identity set must not be rejected")
		}
	})

	t.Run("identities are enforced on update", func(t *testing.T) {
		// operatorsAuthentication is immutable, so an update carries the same identity set the
		// create was admitted against. A complete set must still pass.
		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Update},
			coreapitesting.MinimumValidClusterTestCase(), coreapitesting.MinimumValidClusterTestCase())
		for _, err := range errs {
			require.NotContains(t, err.Error(), "operator is required",
				"a complete identity set must not be rejected on update")
		}

		newCluster := coreapitesting.MinimumValidClusterTestCase()
		delete(newCluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators, "ingress")

		errs = AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Update},
			newCluster, coreapitesting.MinimumValidClusterTestCase())
		require.True(t, hasErrorContaining(errs, "control plane operator is required",
			operatorIdentitiesPath+".controlPlaneOperators[ingress]"),
			"dropping an identity must be rejected on update, got: %v", errs)
	})
}

// TestAdmitClusterRejectsMissingKMSIdentity reproduces the customer-reported gap: etcd is
// customer-managed but no "kms" control plane operator identity is supplied. Both identity lists
// agree with each other, so the static cross-check passes; only the conditional requirement
// catches it.
func TestAdmitClusterRejectsMissingKMSIdentity(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	cluster := coreapitesting.MinimumValidClusterTestCase()
	require.Equal(t, metadataapi.EtcdDataEncryptionKeyManagementModeTypeCustomerManaged,
		cluster.CustomerProperties.Etcd.DataEncryption.KeyManagementMode,
		"fixture must use customer-managed etcd for the kms identity to be required")
	delete(cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators, "kms")

	errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)
	require.True(t, hasErrorContaining(errs,
		`a user-assigned identity for the "kms" control plane operator is required when properties.etcd.dataEncryption.keyManagementMode is CustomerManaged`,
		operatorIdentitiesPath+".controlPlaneOperators[kms]"),
		"expected the conditional kms requirement, got: %v", errs)
}

func TestAdmitClusterRejectsUnrecognizedOperatorNames(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	for _, tt := range []struct {
		name      string
		mutate    func(*coreapi.Cluster)
		fieldPath string
	}{
		{
			// The backend looks operators up by exact name, so "KMS" is both an unrecognized name
			// and leaves the required "kms" identity missing.
			name: "mis-cased control plane operator name",
			mutate: func(c *coreapi.Cluster) {
				operators := c.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators
				operators["KMS"] = operators["kms"]
				delete(operators, "kms")
			},
			fieldPath: operatorIdentitiesPath + ".controlPlaneOperators[KMS]",
		},
		{
			name: "unrecognized data plane operator name",
			mutate: func(c *coreapi.Cluster) {
				c.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["not-an-operator"] =
					metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "extra-dataplane-identity"))
			},
			fieldPath: operatorIdentitiesPath + ".dataPlaneOperators[not-an-operator]",
		},
		{
			// A control plane operator name is not automatically a data plane one.
			name: "control plane operator name supplied on the data plane",
			mutate: func(c *coreapi.Cluster) {
				c.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["ingress"] =
					metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "cross-plane-identity"))
			},
			fieldPath: operatorIdentitiesPath + ".dataPlaneOperators[ingress]",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := coreapitesting.MinimumValidClusterTestCase()
			tt.mutate(cluster)

			errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)
			require.True(t, hasErrorContaining(errs, "unrecognized operator name", tt.fieldPath),
				"expected an unrecognized-name error at %s, got: %v", tt.fieldPath, errs)
			// An unrecognized operator does not exist for any version, so it is reported twice.
			require.True(t, hasErrorContaining(errs, "does not exist for OpenShift version", tt.fieldPath),
				"expected an unsupported-version error at %s, got: %v", tt.fieldPath, errs)
		})
	}
}

// TestAdmitClusterTreatsNilIdentityAsMissing pins that a key present with a nil value does not
// count as supplied. Conversion drops such entries today, so only this test covers the branch.
func TestAdmitClusterTreatsNilIdentityAsMissing(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	cluster := coreapitesting.MinimumValidClusterTestCase()
	operators := cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators
	operators["KMS"] = operators["kms"]
	operators["kms"] = nil

	errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)

	require.True(t, hasErrorContaining(errs, "unrecognized operator name",
		operatorIdentitiesPath+".controlPlaneOperators[KMS]"),
		"expected the mis-cased name to be rejected, got: %v", errs)
	require.True(t, hasErrorContaining(errs, `a user-assigned identity for the "kms" control plane operator is required`,
		operatorIdentitiesPath+".controlPlaneOperators[kms]"),
		"a nil identity must not count as supplied, got: %v", errs)
}

// TestAdmitClusterIgnoresEmptyOperatorName pins that an empty key is left to the static identity
// validation rather than being reported twice.
func TestAdmitClusterIgnoresEmptyOperatorName(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	cluster := coreapitesting.MinimumValidClusterTestCase()
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators[""] =
		metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "empty-name-identity"))
	cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators[""] =
		metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "empty-name-dataplane-identity"))

	errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)

	for _, err := range errs {
		require.NotContains(t, err.Error(), "unrecognized operator name",
			"an empty operator name must not be reported here, got: %v", errs)
		require.NotContains(t, err.Error(), "does not exist for OpenShift version",
			"an empty operator name must not be reported here either, got: %v", errs)
	}
}

// TestAdmitClusterSkipsConditionalOperatorUnsupportedForVersion pins that a conditionally required
// identity is not demanded for a version whose operator set does not include it.
func TestAdmitClusterSkipsConditionalOperatorUnsupportedForVersion(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	// kms is the only conditional entry, and the fixture enables it via customer-managed etcd.
	config := configWithVersionLimitedControlPlaneOperator(t, azure.ClusterOperatorIdentifierKMS, "4.19")
	cluster := coreapitesting.MinimumValidClusterTestCase()
	delete(cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators, "kms")

	errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(config), op, cluster, nil)

	for _, err := range errs {
		require.NotContains(t, err.Error(), `identity for the "kms" control plane operator is required`,
			"kms does not exist for this version, so it must not be required, got: %v", errs)
	}
}

// TestAdmitClusterSkipsRequiredIdentitiesForUnparseableVersion pins that an unparseable version is
// left to the version validation rather than guessing which operators it would require.
func TestAdmitClusterSkipsRequiredIdentitiesForUnparseableVersion(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	cluster := coreapitesting.MinimumValidClusterTestCase()
	cluster.CustomerProperties.Version.ID = "not-a-version"
	delete(cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators, "ingress")

	errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)

	for _, err := range errs {
		require.NotContains(t, err.Error(), "operator is required",
			"required identities must not be reported for an unparseable version, got: %v", errs)
	}
}

// autoNodeCapableClusterTestCase returns a fixture with a version new enough for the "auto-node"
// data plane operator to exist (MinVersionInclusive 4.22), since the shared minimum-valid fixture
// defaults to 4.20.
func autoNodeCapableClusterTestCase() *coreapi.Cluster {
	cluster := coreapitesting.MinimumValidClusterTestCase()
	cluster.CustomerProperties.Version.ID = "4.22.0"
	return cluster
}

// TestAdmitClusterRequiresAutoNodeDataPlaneIdentity covers the conditionally-required data plane
// counterpart to the kms control plane check above: the "auto-node" identity is required on CREATE
// once AutoNode is enabled, the enablement is rejected when the version or the environment cannot
// supply the operator, and the requirement is never enforced on UPDATE
// (userAssignedIdentities and AutoNode are both immutable after create).
func TestAdmitClusterRequiresAutoNodeDataPlaneIdentity(t *testing.T) {
	ctx := context.Background()

	t.Run("enabled and missing is rejected on create", func(t *testing.T) {
		cluster := autoNodeCapableClusterTestCase()
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		require.True(t, hasErrorContaining(errs,
			`a user-assigned identity for the "auto-node" data plane operator is required when the AutoNode experimental feature is enabled`,
			operatorIdentitiesPath+".dataPlaneOperators[auto-node]"),
			"expected the conditional autonode requirement, got: %v", errs)
	})

	t.Run("enabled and supplied is accepted", func(t *testing.T) {
		cluster := autoNodeCapableClusterTestCase()
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["auto-node"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "autonode-dataplane-identity"))

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		for _, err := range errs {
			require.NotContains(t, err.Error(), "auto-node",
				"a supplied autonode identity must not be rejected, got: %v", errs)
		}
	})

	t.Run("disabled and missing is accepted", func(t *testing.T) {
		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create},
			autoNodeCapableClusterTestCase(), nil)
		for _, err := range errs {
			require.NotContains(t, err.Error(), "auto-node",
				"autonode must not be required when AutoNode is disabled, got: %v", errs)
		}
	})

	t.Run("disabled and supplied is rejected on create", func(t *testing.T) {
		cluster := autoNodeCapableClusterTestCase()
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["auto-node"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "autonode-dataplane-identity"))

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		found := false
		for _, err := range errs {
			if err.Type == field.ErrorTypeForbidden &&
				err.Field == operatorIdentitiesPath+".dataPlaneOperators[auto-node]" &&
				strings.Contains(err.Detail, `a user-assigned identity for the "auto-node" data plane operator must not be supplied when its feature is disabled`) {
				found = true
			}
		}
		require.True(t, found, "expected a Forbidden error for the supplied auto-node identity, got: %v", errs)
	})

	t.Run("disabled and supplied is rejected even when the version cannot be parsed", func(t *testing.T) {
		// The forbidden check does not read the cluster version. It must report
		// alongside the version validation instead of being suppressed by it.
		cluster := autoNodeCapableClusterTestCase()
		cluster.CustomerProperties.Version.ID = "not-a-version"
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["auto-node"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "autonode-dataplane-identity"))

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		found := false
		for _, err := range errs {
			if err.Type == field.ErrorTypeForbidden && err.Field == operatorIdentitiesPath+".dataPlaneOperators[auto-node]" {
				found = true
			}
		}
		require.True(t, found, "expected the Forbidden error for an unparseable version, got: %v", errs)
	})

	t.Run("disabled and supplied is not rejected on update", func(t *testing.T) { // A cluster created before this check may already store the identity. Identity maps are
		// immutable, so rejecting on UPDATE would block every future unrelated update.
		oldCluster := autoNodeCapableClusterTestCase()
		oldCluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["auto-node"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "autonode-dataplane-identity"))
		newCluster := autoNodeCapableClusterTestCase()
		newCluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["auto-node"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "autonode-dataplane-identity"))

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Update}, newCluster, oldCluster)
		for _, err := range errs {
			require.NotEqual(t, operatorIdentitiesPath+".dataPlaneOperators[auto-node]", err.Field,
				"the disabled-feature rejection must only run on create, got: %v", errs)
		}
	})

	t.Run("enabled but unsupported for version is rejected on create", func(t *testing.T) {
		// 4.21 is below autonode's real MinVersionInclusive of 4.22. The
		// request must fail at the feature the user asked for, not stall in
		// the enabler waiting for an identity this version cannot supply.
		cluster := coreapitesting.MinimumValidClusterTestCase()
		cluster.CustomerProperties.Version.ID = "4.21.0"
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		require.True(t, hasErrorContaining(errs,
			"requires OpenShift version 4.22.0 or greater",
			"properties.autoNode.mode"),
			"expected the version rejection, got: %v", errs)
	})

	t.Run("enabled with an unparseable version is accepted", func(t *testing.T) {
		cluster := autoNodeCapableClusterTestCase()
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
		cluster.CustomerProperties.Version.ID = "not-a-version"

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Create}, cluster, nil)
		for _, err := range errs {
			require.NotContains(t, err.Error(), "operator is required",
				"required identities must not be reported for an unparseable version, got: %v", errs)
		}
	})

	t.Run("enabled but missing from the config is rejected on create", func(t *testing.T) {
		// An operator this environment does not define can never supply the
		// feature. The request must fail rather than silently do nothing.
		config := azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
		delete(config.DataPlaneOperatorsIdentities, azure.ClusterOperatorIdentifierAutoNode)

		cluster := autoNodeCapableClusterTestCase()
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(config), operation.Operation{Type: operation.Create}, cluster, nil)
		require.True(t, hasErrorContaining(errs,
			"which this environment does not define",
			"properties.autoNode.mode"),
			"expected the undefined-operator rejection, got: %v", errs)
	})

	t.Run("enabled but missing from the config is rejected even when the version cannot be parsed", func(t *testing.T) {
		// The undefined-operator check does not read the cluster version. It
		// must report alongside the version validation instead of being
		// suppressed by it.
		config := azure.NewClusterScopedIdentitiesConfig(azure.RoleDefinitionConfigSetNameDev)
		delete(config.DataPlaneOperatorsIdentities, azure.ClusterOperatorIdentifierAutoNode)

		cluster := autoNodeCapableClusterTestCase()
		cluster.CustomerProperties.Version.ID = "not-a-version"
		cluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(config), operation.Operation{Type: operation.Create}, cluster, nil)
		require.True(t, hasErrorContaining(errs,
			"which this environment does not define",
			"properties.autoNode.mode"),
			"expected the undefined-operator rejection for an unparseable version, got: %v", errs)
	})

	t.Run("enabled and missing is not rejected on update", func(t *testing.T) {
		// userAssignedIdentities and AutoNode are both immutable after create, so an UPDATE that
		// predates this check (AutoNode enabled without the identity ever being required) must not
		// start failing on every future unrelated update.
		oldCluster := autoNodeCapableClusterTestCase()
		oldCluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter
		newCluster := autoNodeCapableClusterTestCase()
		newCluster.ServiceProviderProperties.ExperimentalFeatures.AutoNode = coreapi.AutoNodeKarpenter

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), operation.Operation{Type: operation.Update}, newCluster, oldCluster)
		for _, err := range errs {
			require.NotContains(t, err.Error(), "auto-node",
				"the conditional autonode requirement must only run on create, got: %v", errs)
		}
	})
}

func TestAdmitClusterRejectsOperatorUnsupportedForVersion(t *testing.T) {
	ctx := context.Background()
	op := operation.Operation{Type: operation.Create}

	t.Run("control plane operator that does not exist for the version", func(t *testing.T) {
		config := configWithVersionLimitedControlPlaneOperator(t, azure.ClusterOperatorIdentifierIngress, "4.19")

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(config), op, coreapitesting.MinimumValidClusterTestCase(), nil)
		require.True(t, hasErrorContaining(errs, "does not exist for OpenShift version",
			operatorIdentitiesPath+".controlPlaneOperators[ingress]"),
			"expected the unsupported-version error for ingress, got: %v", errs)
	})

	t.Run("data plane operator that does not exist for the version", func(t *testing.T) {
		// image-registry exists on both planes, so this also pins that the data plane check reads
		// the data plane config rather than the control plane one.
		config := configWithVersionLimitedDataPlaneOperator(t, azure.ClusterOperatorIdentifierImageRegistry, "4.19")

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(config), op, coreapitesting.MinimumValidClusterTestCase(), nil)
		require.True(t, hasErrorContaining(errs, "does not exist for OpenShift version",
			operatorIdentitiesPath+".dataPlaneOperators[image-registry]"),
			"expected the unsupported-version error for image-registry, got: %v", errs)
	})

	t.Run("unrecognized names are still rejected when the version is unparseable", func(t *testing.T) {
		cluster := coreapitesting.MinimumValidClusterTestCase()
		cluster.CustomerProperties.Version.ID = "not-a-version"
		cluster.CustomerProperties.Platform.OperatorsAuthentication.UserAssignedIdentities.ControlPlaneOperators["not-an-operator"] =
			metadataapi.Must(azcorearm.ParseResourceID(testOperatorIdentityPrefix + "spurious-identity"))

		errs := AdmitCluster(ctx, operatorIdentitiesAdmissionContext(nil), op, cluster, nil)
		require.True(t, hasErrorContaining(errs, "unrecognized operator name",
			operatorIdentitiesPath+".controlPlaneOperators[not-an-operator]"),
			"name checks must not depend on a parseable version, got: %v", errs)
	})
}
