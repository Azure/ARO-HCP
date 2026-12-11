package cmd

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

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"

	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/backend/pkg/app"
	azureclient "github.com/Azure/ARO-HCP/backend/pkg/azure/client"
	clusterautonode "github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/autonode"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/backups"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
	internalazure "github.com/Azure/ARO-HCP/internal/azure"
	"github.com/Azure/ARO-HCP/internal/cincinnati"
	"github.com/Azure/ARO-HCP/internal/signal"
	"github.com/Azure/ARO-HCP/internal/tracing"
	"github.com/Azure/ARO-HCP/internal/utils"
	"github.com/Azure/ARO-HCP/internal/version"
)

type BackendRootCmdFlags struct {
	Kubeconfig                                                                                    string
	K8sNamespace                                                                                  string
	AzureLocation                                                                                 string
	CosmosAccountResourceID                                                                       string
	ClustersServiceURL                                                                            string
	ClustersServiceTLSInsecure                                                                    bool
	MetricsServerListenAddress                                                                    string
	HealthzServerListenAddress                                                                    string
	AzureRuntimeConfigPath                                                                        string
	AzureFirstPartyApplicationCertificateBundlePath                                               string
	AzureFirstPartyApplicationClientID                                                            string
	InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath                               string
	InsecureAzureARMPermissionsManagerIdentityClientID                                            string
	InsecureAzureARMPermissionsManagerIdentityTenantID                                            string
	InsecureAzureMockFirstPartyApplicationPrincipalID                                             string
	LogVerbosity                                                                                  int
	MaestroSourceEnvironmentIdentifier                                                            string
	InsecureAzureManagedIdentityMockCertificateBundlePath                                         string
	InsecureAzureManagedIdentityMockClientID                                                      string
	InsecureAzureManagedIdentityMockClientIDPath                                                  string
	InsecureAzureManagedIdentityMockServicePrincipalID                                            string
	InsecureAzureManagedIdentityMockServicePrincipalIDPath                                        string
	InsecureAzureManagedIdentityMockTenantID                                                      string
	InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock bool
	ExitOnPanic                                                                                   bool
	AzureClusterScopedIdentitiesRoleSetName                                                       string
	BackupScheduleCadence                                                                         string
	BackupScheduleState                                                                           string
	OrphanedMRGCleanupTargetSubscriptionAFECFlags                                                 string
	OrphanedMRGCleanupExcludedSubscriptionAFECFlags                                               []string
	OrphanedMRGCleanupRunningMode                                                                 string
	// AutoNodeKarpenterOperatorImageOverride and
	// AutoNodeKarpenterProviderAzureImageOverride are a personal-dev-only
	// stopgap: see the doc comment on clusterautonode.ImageOverrides. Both
	// default to empty. The operator override uses an HC annotation. The
	// provider override uses an HCP annotation and supports withdrawal.
	// They are fed by the karpenterOperatorImageOverride and
	// karpenterProviderAzureImageOverride config keys, which carry the
	// personal-repo image pins in config/config.yaml. Remove these flags,
	// the config keys, and clusterautonode.ImageOverrides together once the
	// final Karpenter images are available on the official channel.
	AutoNodeKarpenterOperatorImageOverride      string
	AutoNodeKarpenterProviderAzureImageOverride string
}

func (f *BackendRootCmdFlags) AddFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.Kubeconfig, "kubeconfig", f.Kubeconfig, "Absolute path to the kubeconfig file")
	cmd.Flags().StringVar(&f.K8sNamespace, "namespace", f.K8sNamespace, "Kubernetes namespace")
	cmd.Flags().StringVar(&f.AzureLocation, "location", f.AzureLocation, "Azure location")
	cmd.Flags().StringVar(&f.CosmosAccountResourceID, "cosmos-account-resource-id", f.CosmosAccountResourceID, "Cosmos database account ARM resource ID")
	cmd.Flags().StringVar(&f.ClustersServiceURL, "clusters-service-url", f.ClustersServiceURL, "URL of the OCM API gateway")
	cmd.Flags().BoolVar(&f.ClustersServiceTLSInsecure, "insecure", f.ClustersServiceTLSInsecure, "Skip validating TLS for clusters-service")
	cmd.Flags().StringVar(&f.MetricsServerListenAddress, "metrics-listen-address", f.MetricsServerListenAddress, "Address on which to expose metrics")
	cmd.Flags().StringVar(&f.HealthzServerListenAddress, "healthz-listen-address", f.HealthzServerListenAddress, "Address on which Healthz endpoint will be supported")
	cmd.Flags().StringVar(
		&f.AzureRuntimeConfigPath, "azure-runtime-config-path", f.AzureRuntimeConfigPath,
		"Path to a file containing the Azure runtime configuration in JSON or YAML format following the schema defined "+
			"in backend/api/azure/v1/AzureRuntimeConfig",
	)
	cmd.Flags().StringVar(
		&f.AzureFirstPartyApplicationCertificateBundlePath,
		"azure-first-party-application-certificate-bundle-path", f.AzureFirstPartyApplicationCertificateBundlePath,
		"Path to a file containing an X.509 Certificate based client certificate, consisting of a private key and "+
			"certificate chain, in a PEM or PKCS#12 format for authenticating clients with a first party application identity",
	)
	cmd.Flags().StringVar(
		&f.AzureFirstPartyApplicationClientID,
		"azure-first-party-application-client-id",
		f.AzureFirstPartyApplicationClientID,
		"The client id of the first party application identity",
	)
	cmd.Flags().IntVar(&f.LogVerbosity, "log-verbosity", f.LogVerbosity, "Log verbosity. 0 is the default verbosity level, equivalent to INFO. It must be a value >= 0, where a higher value means more verbose output.")

	cmd.Flags().StringVar(&f.MaestroSourceEnvironmentIdentifier, "maestro-source-environment-identifier", f.MaestroSourceEnvironmentIdentifier,
		"The environment identifier used in hosted cluster namespace names. "+
			"It must be between 1 and 10 characters. Example value: arohcpdev. "+
			"Keep this value stable for existing clusters; changing it changes namespace names and requires a migration plan.",
	)

	cmd.Flags().BoolVar(
		&f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock,
		"insecure-ignore-user-azure-managed-identities-that-need-managed-identities-dataplane-available-and-use-mock",
		f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock,
		"If set, the cluster-scoped user-provided Managed Identities that need the Managed Identities Dataplane service to be available are not used "+
			"and the managed identity mock identity (MI Mock) will be used instead. The identities that need the Managed Identities Dataplane service are the "+
			"Cluster's Control Plane Operators identities and the Cluster's Service Managed Identity. Even though when this is set there's no authentication "+
			"as them against Azure, the backend still leverages them to perform some permissions validation checks. Additionally, when it is set, the backend will also "+
			"use the ARM Permissions Manager identity to perform some additional permissions management and validations. When set, the --insecure-azure-managed-identity-mock-certificate-bundle-path, "+
			"--insecure-azure-managed-identity-mock-client-id (or --insecure-azure-managed-identity-mock-client-id-path), "+
			"--insecure-azure-managed-identity-mock-principal-id (or --insecure-azure-managed-identity-mock-principal-id-path), --insecure-azure-managed-identity-mock-tenant-id, "+
			"--insecure-azure-arm-permissions-manager-identity-certificate-bundle-path, --insecure-azure-arm-permissions-manager-identity-client-id, "+
			"--insecure-azure-arm-permissions-manager-identity-tenant-id, --insecure-azure-mock-first-party-application-principal-id flags must also be set.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockCertificateBundlePath,
		"insecure-azure-managed-identity-mock-certificate-bundle-path",
		"",
		"Path to a file containing an X.509 Certificate based client certificate, consisting of a private key and "+
			"certificate chain, in a PEM or PKCS#12 format for authenticating clients with the msi mock identity, which is "+
			"a common Azure Service Principal identity. This flag should only be set in environments where "+
			"Microsoft's MI Dataplane service is not available. "+
			"When set, it must be set in combination with the '--insecure-azure-managed-identity-mock-client-id' (or "+
			"'--insecure-azure-managed-identity-mock-client-id-path') and '--insecure-azure-managed-identity-mock-principal-id' "+
			"(or '--insecure-azure-managed-identity-mock-principal-id-path') and '--insecure-azure-managed-identity-mock-tenant-id' flags.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockClientID,
		"insecure-azure-managed-identity-mock-client-id",
		"",
		"The client id of the ARO-HCP Clusters Managed Identities (MI) mock identity, which is a common Azure Service Principal identity. "+
			"This flag should only be set in environments where Microsoft's MI Dataplane service is not available. "+
			"When set, it must be set in combination with the '--insecure-azure-managed-identity-mock-certificate-bundle-path' and "+
			"'--insecure-azure-managed-identity-mock-principal-id' (or '--insecure-azure-managed-identity-mock-principal-id-path') and "+
			"'--insecure-azure-managed-identity-mock-tenant-id' flags. "+
			"Mutually exclusive with '--insecure-azure-managed-identity-mock-client-id-path'.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockClientIDPath,
		"insecure-azure-managed-identity-mock-client-id-path",
		"",
		"Path to a file containing the client id of the ARO-HCP Clusters Managed Identities (MI) mock identity. Use this instead of "+
			"'--insecure-azure-managed-identity-mock-client-id' when the value is sourced from a Key Vault secret mounted via the CSI "+
			"driver, so the mock identity's client id no longer needs to be duplicated as static configuration. The file is read once "+
			"at startup; the file contents are trimmed of surrounding whitespace. Mutually exclusive with "+
			"'--insecure-azure-managed-identity-mock-client-id'.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockServicePrincipalID,
		"insecure-azure-managed-identity-mock-principal-id",
		"",
		"The principal id of the ARO-HCP Clusters Managed Identities (MI) mock identity, which is a common Azure Service Principal identity. "+
			"This flag should only be set in environments where Microsoft's MI Dataplane service is not available. "+
			"When set, it must be set in combination with the '--insecure-azure-managed-identity-mock-certificate-bundle-path' and "+
			"'--insecure-azure-managed-identity-mock-client-id' (or '--insecure-azure-managed-identity-mock-client-id-path') and "+
			"'--insecure-azure-managed-identity-mock-tenant-id' flags. "+
			"Mutually exclusive with '--insecure-azure-managed-identity-mock-principal-id-path'.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockServicePrincipalIDPath,
		"insecure-azure-managed-identity-mock-principal-id-path",
		"",
		"Path to a file containing the principal id of the ARO-HCP Clusters Managed Identities (MI) mock identity. Use this instead of "+
			"'--insecure-azure-managed-identity-mock-principal-id' when the value is sourced from a Key Vault secret mounted via the CSI "+
			"driver, so the mock identity's principal id (which changes whenever the underlying Service Principal is recreated) no "+
			"longer needs to be duplicated as static configuration. The file is read once at startup; the file contents are trimmed of "+
			"surrounding whitespace. Mutually exclusive with '--insecure-azure-managed-identity-mock-principal-id'.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureManagedIdentityMockTenantID,
		"insecure-azure-managed-identity-mock-tenant-id",
		"",
		"The tenant id of the ARO-HCP Clusters Managed Identities (MI) mock identity, which is a common Azure Service Principal identity. "+
			"This flag should only be set in environments where Microsoft's MI Dataplane service is not available. "+
			"When set, it must be set in combination with the '--insecure-azure-managed-identity-mock-certificate-bundle-path', "+
			"'--insecure-azure-managed-identity-mock-client-id' (or '--insecure-azure-managed-identity-mock-client-id-path') and "+
			"'--insecure-azure-managed-identity-mock-principal-id' (or '--insecure-azure-managed-identity-mock-principal-id-path') flags.",
	)

	cmd.Flags().BoolVar(&f.ExitOnPanic, "exit-on-panic", f.ExitOnPanic,
		"If set, backend will exit the process if a panic occurs. As of now it only controls the setting of k8s.io/apimachinery/pkg/util/runtime.ReallyCrash",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath,
		"insecure-azure-arm-permissions-manager-identity-certificate-bundle-path",
		f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath,
		"Path to a file containing an X.509 Certificate based client certificate, consisting of a private key and "+
			"certificate chain, in a PEM or PKCS#12 format for authenticating clients with the ARM Permissions Manager identity. "+
			"When set, it must be set in combination with the '--insecure-azure-arm-permissions-manager-identity-client-id' and "+
			"'--insecure-azure-arm-permissions-manager-identity-tenant-id' flags.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureARMPermissionsManagerIdentityClientID,
		"insecure-azure-arm-permissions-manager-identity-client-id",
		f.InsecureAzureARMPermissionsManagerIdentityClientID,
		"The client id of the ARM Permissions Manager identity. When set, it must be set in combination with the '--insecure-azure-arm-permissions-manager-identity-certificate-bundle-path' and "+
			"'--insecure-azure-arm-permissions-manager-identity-tenant-id' flags.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureARMPermissionsManagerIdentityTenantID,
		"insecure-azure-arm-permissions-manager-identity-tenant-id",
		f.InsecureAzureARMPermissionsManagerIdentityTenantID,
		"The tenant id of the ARM Permissions Manager identity. When set, it must be set in combination with the '--insecure-azure-arm-permissions-manager-identity-certificate-bundle-path' and "+
			"'--insecure-azure-arm-permissions-manager-identity-client-id' flags.",
	)

	cmd.Flags().StringVar(
		&f.InsecureAzureMockFirstPartyApplicationPrincipalID,
		"insecure-azure-mock-first-party-application-principal-id",
		f.InsecureAzureMockFirstPartyApplicationPrincipalID,
		"The principal id of the mock First Party Application (FPA) service principal that the ARM Permissions Manager identity grants the Owner role over each cluster's managed resource group. "+
			"It is only used when a real FPA is not available. When set, it must be set in combination with the ARM Permissions Manager identity flags.",
	)

	cmd.Flags().StringVar(
		&f.AzureClusterScopedIdentitiesRoleSetName,
		"azure-cluster-scoped-identities-role-set-name",
		f.AzureClusterScopedIdentitiesRoleSetName,
		"The name of the cluster scoped identities role set to use. It is used to select the appropriate set of operator role definitions associated to the cluster scoped identities. Accepted values: [dev, public].",
	)

	cmd.Flags().StringVar(&f.BackupScheduleCadence, "backup-schedule-cadence", f.BackupScheduleCadence,
		fmt.Sprintf("Backup schedule cadence. Accepted values: '%s', '%s',", backups.BackupCadenceProduction, backups.BackupCadenceTesting))
	cmd.Flags().StringVar(&f.BackupScheduleState, "backup-schedule-state", f.BackupScheduleState,
		fmt.Sprintf("Backup schedule state. Accepted values: %s, %s", coreapi.BackupScheduleStateEnabled, coreapi.BackupScheduleStateDisabled))

	cmd.Flags().StringVar(&f.OrphanedMRGCleanupTargetSubscriptionAFECFlags, "orphaned-mrg-cleanup-target-subscription-afec-flags", f.OrphanedMRGCleanupTargetSubscriptionAFECFlags,
		"AFEC flag identifying subscriptions owned by this environment for orphaned MRG cleanup (e.g. Microsoft.RedHatOpenShift/STAGING-APPROVED)")
	cmd.Flags().StringSliceVar(&f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags, "orphaned-mrg-cleanup-excluded-subscription-afec-flags", f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags,
		"AFEC flags identifying subscriptions owned by OTHER environments for orphaned MRG cleanup (comma-separated or repeated)")
	cmd.Flags().StringVar(&f.OrphanedMRGCleanupRunningMode, "orphaned-mrg-cleanup-running-mode", f.OrphanedMRGCleanupRunningMode,
		"Running mode for orphaned MRG cleanup: 'delete' to actually delete, 'dry-run' for read-only mode.")
	cmd.MarkFlagsMutuallyExclusive("orphaned-mrg-cleanup-target-subscription-afec-flags", "orphaned-mrg-cleanup-excluded-subscription-afec-flags")
	cmd.Flags().StringVar(&f.AutoNodeKarpenterOperatorImageOverride, "auto-node-karpenter-operator-image-override", f.AutoNodeKarpenterOperatorImageOverride,
		"Personal-dev-only override image for the standalone karpenter-operator, set as a HostedCluster annotation when AutoNode is enabled. Leave empty everywhere except personal dev.")
	cmd.Flags().StringVar(&f.AutoNodeKarpenterProviderAzureImageOverride, "auto-node-karpenter-provider-azure-image-override", f.AutoNodeKarpenterProviderAzureImageOverride,
		"Personal-dev-only override image for the karpenter-provider-azure operand, set as the HostedControlPlane autoscaling.openshift.io/karpenter-image annotation when AutoNode is enabled. Leave empty everywhere except personal dev.")

}

func (f *BackendRootCmdFlags) validate() error {
	if len(f.AzureLocation) == 0 {
		return utils.TrackError(fmt.Errorf("--location is required"))
	}

	if len(f.ClustersServiceURL) == 0 {
		return utils.TrackError(fmt.Errorf("--clusters-service-url is required"))
	}

	if _, err := ParseCosmosAccountResourceID(f.CosmosAccountResourceID); err != nil {
		return utils.TrackError(fmt.Errorf("--cosmos-account-resource-id: %w", err))
	}

	if len(f.K8sNamespace) == 0 {
		return utils.TrackError(fmt.Errorf("--namespace is required"))
	}

	if f.LogVerbosity < 0 {
		return utils.TrackError(fmt.Errorf("--log-verbosity must be a value >= 0"))
	}

	if len(f.MaestroSourceEnvironmentIdentifier) == 0 {
		return utils.TrackError(fmt.Errorf("--maestro-source-environment-identifier is required"))
	}
	if len(f.MaestroSourceEnvironmentIdentifier) > 10 {
		return utils.TrackError(fmt.Errorf("--maestro-source-environment-identifier must be less than 10 characters"))
	}

	// If InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock is set,
	// we need to ensure that all the azure managed identity mock identity related flags and all of the ARM Permissions Manager identity related flags are set.
	if f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock {
		if len(f.InsecureAzureManagedIdentityMockCertificateBundlePath) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-certificate-bundle-path must be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockClientID) == 0 && len(f.InsecureAzureManagedIdentityMockClientIDPath) == 0 {
			return utils.TrackError(fmt.Errorf("one of --insecure-azure-managed-identity-mock-client-id or --insecure-azure-managed-identity-mock-client-id-path must be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockClientID) != 0 && len(f.InsecureAzureManagedIdentityMockClientIDPath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-client-id and --insecure-azure-managed-identity-mock-client-id-path are mutually exclusive"))
		}
		if len(f.InsecureAzureManagedIdentityMockServicePrincipalID) == 0 && len(f.InsecureAzureManagedIdentityMockServicePrincipalIDPath) == 0 {
			return utils.TrackError(fmt.Errorf("one of --insecure-azure-managed-identity-mock-principal-id or --insecure-azure-managed-identity-mock-principal-id-path must be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockServicePrincipalID) != 0 && len(f.InsecureAzureManagedIdentityMockServicePrincipalIDPath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-principal-id and --insecure-azure-managed-identity-mock-principal-id-path are mutually exclusive"))
		}
		if len(f.InsecureAzureManagedIdentityMockTenantID) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-tenant-id must be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-certificate-bundle-path must be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityClientID) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-client-id must be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityTenantID) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-tenant-id must be set"))
		}
		if len(f.InsecureAzureMockFirstPartyApplicationPrincipalID) == 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-mock-first-party-application-principal-id must be set"))
		}
	} else { // Otherwise we also validate that none of the azure managed identity mock identity nor the ARM Permissions Manager identity related flags are set in that case.
		if len(f.InsecureAzureManagedIdentityMockCertificateBundlePath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-certificate-bundle-path must not be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockClientID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-client-id must not be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockClientIDPath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-client-id-path must not be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockServicePrincipalID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-principal-id must not be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockServicePrincipalIDPath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-principal-id-path must not be set"))
		}
		if len(f.InsecureAzureManagedIdentityMockTenantID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-managed-identity-mock-tenant-id must not be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-certificate-bundle-path must not be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityClientID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-client-id must not be set"))
		}
		if len(f.InsecureAzureARMPermissionsManagerIdentityTenantID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-arm-permissions-manager-identity-tenant-id must not be set"))
		}
		if len(f.InsecureAzureMockFirstPartyApplicationPrincipalID) != 0 {
			return utils.TrackError(fmt.Errorf("--insecure-azure-mock-first-party-application-principal-id must not be set"))
		}
	}

	if f.AzureClusterScopedIdentitiesRoleSetName != string(internalazure.RoleDefinitionConfigSetNameDev) && f.AzureClusterScopedIdentitiesRoleSetName != string(internalazure.RoleDefinitionConfigSetNamePublic) {
		return utils.TrackError(fmt.Errorf("--azure-cluster-scoped-identities-role-set-name must be either '%s' or '%s'", internalazure.RoleDefinitionConfigSetNameDev, internalazure.RoleDefinitionConfigSetNamePublic))
	}

	switch backups.BackupCadenceProfile(f.BackupScheduleCadence) {
	case backups.BackupCadenceProduction, backups.BackupCadenceTesting:
	default:
		return utils.TrackError(fmt.Errorf("--backup-schedule-cadence must be '%s' or '%s'", backups.BackupCadenceProduction, backups.BackupCadenceTesting))
	}

	if f.BackupScheduleState != string(coreapi.BackupScheduleStateEnabled) && f.BackupScheduleState != string(coreapi.BackupScheduleStateDisabled) {
		return utils.TrackError(fmt.Errorf("--backup-schedule-state must be '%s' or '%s'", coreapi.BackupScheduleStateEnabled, coreapi.BackupScheduleStateDisabled))
	}

	if len(f.OrphanedMRGCleanupTargetSubscriptionAFECFlags) != 0 && len(f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags) != 0 {
		return utils.TrackError(fmt.Errorf("--orphaned-mrg-cleanup-target-subscription-afec-flags and --orphaned-mrg-cleanup-excluded-subscription-afec-flags are mutually exclusive"))
	}

	if f.OrphanedMRGCleanupRunningMode != "delete" && f.OrphanedMRGCleanupRunningMode != "dry-run" {
		return utils.TrackError(fmt.Errorf("--orphaned-mrg-cleanup-running-mode must be 'delete' or 'dry-run', got %q", f.OrphanedMRGCleanupRunningMode))
	}

	return nil
}

// resolveInsecureManagedIdentityMockIDsFromFiles reads any of the "-path" variants of the mock identity
// client id / principal id flags and populates the corresponding raw fields with their (whitespace-trimmed)
// file contents. This lets the mock identity's client id / principal id be sourced from a Key Vault secret
// mounted via the CSI driver instead of being duplicated as static configuration, so a rotated value (e.g.
// after the underlying Service Principal is recreated and its principal id changes) no longer requires a
// config change to pick up. This resolution only runs once, at startup: it is called a single time before
// the backend is constructed, so an already-running pod does not observe a later CSI secret rotation and
// must be restarted to pick up the new value.
// Must be called after validate(), which already enforces that exactly one of the raw/path flags is set.
func (f *BackendRootCmdFlags) resolveInsecureManagedIdentityMockIDsFromFiles() error {
	if len(f.InsecureAzureManagedIdentityMockClientIDPath) != 0 {
		value, err := readTrimmedFile(f.InsecureAzureManagedIdentityMockClientIDPath)
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to read --insecure-azure-managed-identity-mock-client-id-path: %w", err))
		}
		f.InsecureAzureManagedIdentityMockClientID = value
	}

	if len(f.InsecureAzureManagedIdentityMockServicePrincipalIDPath) != 0 {
		value, err := readTrimmedFile(f.InsecureAzureManagedIdentityMockServicePrincipalIDPath)
		if err != nil {
			return utils.TrackError(fmt.Errorf("failed to read --insecure-azure-managed-identity-mock-principal-id-path: %w", err))
		}
		f.InsecureAzureManagedIdentityMockServicePrincipalID = value
	}

	return nil
}

// readTrimmedFile reads the file at path and returns its contents with leading/trailing whitespace
// (including a trailing newline, as commonly written by Key Vault CSI driver secret mounts) removed.
func readTrimmedFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read file %q: %w", path, err)
	}
	value := strings.TrimSpace(string(data))
	if len(value) == 0 {
		return "", fmt.Errorf("file %q is empty", path)
	}
	return value, nil
}

func (f *BackendRootCmdFlags) ToBackendOptions(ctx context.Context, cmd *cobra.Command) (*app.BackendOptions, error) {
	logger := utils.LoggerFromContext(ctx)

	kubeconfig, err := app.NewKubeconfig(f.Kubeconfig)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create Kubernetes configuration: %w", err))
	}
	// Use pod name as the lock identity.
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %w", err)
	}
	leaderElectionLock, err := app.NewLeaderElectionLock(hostname, kubeconfig, f.K8sNamespace)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create leader election lock: %w", err))
	}

	// Initialize the global OpenTelemetry tracer.
	otelShutdown, err := tracing.ConfigureOpenTelemetryTracer(
		ctx,
		logger,
		semconv.CloudRegion(f.AzureLocation),
		semconv.ServiceNameKey.String(cmd.Short),
		semconv.ServiceVersionKey.String(cmd.Version),
	)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("could not initialize opentelemetry sdk: %w", err))
	}

	otelTracerProvider := otel.GetTracerProvider()
	azureConfig, err := app.NewAzureConfig(ctx, f.AzureRuntimeConfigPath, otelTracerProvider)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create Azure configuration: %w", err))
	}

	fpaTokenCredRetriever, err := app.NewFirstPartyApplicationTokenCredentialRetriever(ctx, f.AzureFirstPartyApplicationCertificateBundlePath, f.AzureFirstPartyApplicationClientID, azureConfig)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create FPA token credential retriever: %w", err))
	}

	fpaClientBuilder, err := app.NewFirstPartyApplicationClientBuilder(fpaTokenCredRetriever, azureConfig)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create FPA client builder: %w", err))
	}

	defaultAzureCredential, err := newBackendDefaultAzureCredential(azureConfig)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create backend identity azure clients: %w", err))
	}
	backendIdentityAzureClients, err := app.NewBackendIdentityAzureClients(ctx, azureConfig, defaultAzureCredential)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create backend identity azure clients: %w", err))
	}

	backendIdentityAzureCachedReaders, err := app.NewBackendIdentityAzureCachedReaders(ctx, backendIdentityAzureClients)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create backend identity azure cached readers: %w", err))
	}

	var fpaMIDataplaneClientBuilder azureclient.FPAMIDataplaneClientBuilder
	var hardcodedIdentity *azureclient.HardcodedIdentity
	var checkAccessV2ClientBuilder azureclient.CheckAccessV2ClientBuilder
	var insecureARMPermissionsManagerClientBuilder azureclient.InsecureARMPermissionsManagerClientBuilder
	if !f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock {
		// In ARO-HCP environments where we have a real FPA, we use the FPA identity to create the FPA MI dataplane client builder
		fpaMIDataplaneClientBuilder = azureclient.NewFPAMIDataplaneClientBuilder(
			azureConfig.AzureRuntimeConfig.ServiceTenantID,
			fpaTokenCredRetriever,
			azureConfig.AzureRuntimeConfig.ManagedIdentitiesDataPlaneAudienceResource,
			azureConfig.CloudEnvironment.AZCoreClientOptions(),
		)

		// In ARO-HCP environments where we have a real FPA, we use the FPA identity to create the Check Access V2 client
		checkAccessV2ClientBuilder = azureclient.NewRealFPAIdentityCheckAccessV2ClientBuilder(
			fpaTokenCredRetriever, azureConfig.CloudEnvironment.CheckAccessV2Endpoint(f.AzureLocation),
			azureConfig.CloudEnvironment.CheckAccessV2Scope(), azureConfig.CloudEnvironment.AZCoreClientOptions(),
		)

		// Throttle our per-tenant call rate to stay under the real FPA identity's documented CheckAccessV2 limit of 500 requests/second per tenant.
		checkAccessV2ClientBuilder = azureclient.NewRateLimitedCheckAccessV2ClientBuilder(
			checkAccessV2ClientBuilder,
			azureclient.CheckAccessV2RealFPARateLimiterQPS,
			azureclient.CheckAccessV2RealFPARateLimiterBurst,
		)
	} else {
		// In ARO-HCP environments where we don't have a real FPA, we use the Azure Permissions Manager identity to create the Check Access V2 client
		azureARMPermissionsManagerIdentityTokenCredentialRetriever, err := newInsecureAzurePermissionsManagerIdentityTokenCredentialRetriever(
			ctx, f.InsecureAzureARMPermissionsManagerIdentityTenantID, f.InsecureAzureARMPermissionsManagerIdentityClientID,
			f.InsecureAzureARMPermissionsManagerIdentityCertificateBundlePath, azureConfig,
		)
		if err != nil {
			return nil, utils.TrackError(fmt.Errorf("failed to create Azure Permissions Manager identity token credential retriever: %w", err))
		}
		checkAccessV2ClientBuilder = azureclient.NewInsecureARMPermissionsManagerIdentityCheckAccessV2ClientBuilder(
			azureARMPermissionsManagerIdentityTokenCredentialRetriever,
			azureConfig.CloudEnvironment.CheckAccessV2Endpoint(f.AzureLocation),
			azureConfig.CloudEnvironment.CheckAccessV2Scope(), azureConfig.CloudEnvironment.AZCoreClientOptions(),
		)

		// Without a real FPA, the ARM Permissions Manager identity is also used to
		// manage the deployment stack that grants the mock FPA principal Owner over
		// each cluster's managed resource group (MockFPARoleAssignments).
		insecureARMPermissionsManagerClientBuilder = azureclient.NewInsecureARMPermissionsManagerClientBuilder(
			azureARMPermissionsManagerIdentityTokenCredentialRetriever,
			azureConfig.CloudEnvironment.ARMClientOptions(),
		)

		// Throttle our per-tenant call rate to stay under the Azure Permissions Manager identity's documented CheckAccessV2 limit of 25 requests per 5 seconds per tenant.
		checkAccessV2ClientBuilder = azureclient.NewRateLimitedCheckAccessV2ClientBuilder(
			checkAccessV2ClientBuilder,
			azureclient.CheckAccessV2InsecureARMPermissionsManagerRateLimiterQPS,
			azureclient.CheckAccessV2InsecureARMPermissionsManagerRateLimiterBurst,
		)

		// In ARO-HCP environments where we don't have a real FPA, we load the hardcoded identity
		// and use it both as the mock MI dataplane source and as the identity metadata source.
		hardcodedIdentity, err = newHardcodedIdentity(
			f.InsecureAzureManagedIdentityMockCertificateBundlePath, f.InsecureAzureManagedIdentityMockClientID, f.InsecureAzureManagedIdentityMockServicePrincipalID, f.InsecureAzureManagedIdentityMockTenantID,
		)
		if err != nil {
			return nil, utils.TrackError(fmt.Errorf("error loading hardcoded identity: %w", err))
		}
		fpaMIDataplaneClientBuilder = azureclient.NewHardcodedIdentityFPAMIDataplaneClientBuilder(
			azureConfig.CloudEnvironment.CloudConfiguration(),
			hardcodedIdentity,
		)
	}

	smiClientBuilder := app.NewServiceManagedIdentityClientBuilder(fpaMIDataplaneClientBuilder, azureConfig)

	azCoreClientOptions := *azureConfig.CloudEnvironment.AZCoreClientOptions()
	miDataplaneBasedIdentityAccessTokenRetrieverBuilder := azureclient.NewMIDataplaneBasedIdentityAccessTokenRetrieverBuilder(
		fpaMIDataplaneClientBuilder,
		azCoreClientOptions,
	)

	orphanedMRGCleanupConfig := &controllerconfig.OrphanedMRGCleanupConfig{
		TargetSubscriptionAFECFlags:   f.OrphanedMRGCleanupTargetSubscriptionAFECFlags,
		ExcludedSubscriptionAFECFlags: f.OrphanedMRGCleanupExcludedSubscriptionAFECFlags,
		RunningMode:                   f.OrphanedMRGCleanupRunningMode,
	}
	storageControllerContext := app.ControllerContext{
		HasRealFPA:               !f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock,
		OrphanedMRGCleanupConfig: orphanedMRGCleanupConfig,
	}
	cosmosAccountResourceID, err := azcorearm.ParseResourceID(f.CosmosAccountResourceID)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	cosmosAccountDiscoverer, err := NewCosmosAccountDiscoverer(cosmosAccountResourceID, defaultAzureCredential, azureConfig.CloudEnvironment.ARMClientOptions())
	if err != nil {
		return nil, utils.TrackError(err)
	}
	cosmosDiscoveryCtx := utils.ContextWithLogger(ctx,
		utils.LoggerFromContext(ctx).WithValues("arm_call_origin", "cosmos_startup_discovery"),
	)
	discoveredAccount, err := cosmosAccountDiscoverer.Discover(cosmosDiscoveryCtx)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	storageOptions, err := discoverStorageFactoryOptions(cosmosDiscoveryCtx, discoveredAccount, storageControllerContext)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	storageFactory, err := app.NewStorageFactory(discoveredAccount.Endpoint, discoveredAccount.DatabaseName, cosmosclient.Options{ClientOptions: azCoreClientOptions}, storageOptions)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create backend storage factory: %w", err))
	}

	clustersServiceClient, err := app.NewClustersServiceClient(ctx, f.ClustersServiceURL, f.ClustersServiceTLSInsecure)
	if err != nil {
		return nil, utils.TrackError(fmt.Errorf("failed to create clusters service client: %w", err))
	}

	clusterScopedIdentitiesConfig := internalazure.NewClusterScopedIdentitiesConfig(internalazure.RoleDefinitionConfigSetName(f.AzureClusterScopedIdentitiesRoleSetName))

	backupScheduleState := coreapi.BackupScheduleStateEnabled
	if f.BackupScheduleState == string(coreapi.BackupScheduleStateDisabled) {
		backupScheduleState = coreapi.BackupScheduleStateDisabled
	}
	backupConfig := &backups.BackupConfig{
		BackupCadenceProfile: backups.BackupCadenceProfile(f.BackupScheduleCadence),
		BackupScheduleState:  backupScheduleState,
	}

	backendOptions := &app.BackendOptions{
		HCPAzureMonitorWorkspaceID:         azureConfig.AzureRuntimeConfig.HCPAzureMonitorWorkspaceID.String(),
		AppShortDescriptionName:            cmd.Short,
		AppVersion:                         cmd.Version,
		AzureLocation:                      f.AzureLocation,
		ServiceTenantID:                    azureConfig.AzureRuntimeConfig.ServiceTenantID,
		LeaderElectionLock:                 leaderElectionLock,
		StorageFactory:                     storageFactory,
		ClustersServiceClient:              clustersServiceClient,
		VersionProfileSource:               cincinnati.NewGraphDataClient(),
		MetricsServerListenAddress:         f.MetricsServerListenAddress,
		HealthzServerListenAddress:         f.HealthzServerListenAddress,
		TracerProviderShutdownFunc:         otelShutdown,
		MaestroSourceEnvironmentIdentifier: f.MaestroSourceEnvironmentIdentifier,
		FPAClientBuilder:                   fpaClientBuilder,
		HasRealFPA:                         !f.InsecureIgnoreUserAzureManagedIdentitiesThatNeedManagedIdentitiesDataplaneAvailableAndUseMock,
		BackendIdentityAzureClients:        backendIdentityAzureClients,
		BackendIdentityAzureCachedReaders:  backendIdentityAzureCachedReaders,
		ExitOnPanic:                        f.ExitOnPanic,
		BackupConfig:                       backupConfig,
		FPAMIDataplaneClientBuilder:        fpaMIDataplaneClientBuilder,
		HardcodedIdentity:                  hardcodedIdentity,
		MIDataplaneBasedIdentityAccessTokenRetrieverBuilder: miDataplaneBasedIdentityAccessTokenRetrieverBuilder,
		SMIClientBuilder:                           smiClientBuilder,
		CheckAccessV2ClientBuilder:                 checkAccessV2ClientBuilder,
		ClusterScopedIdentitiesConfig:              clusterScopedIdentitiesConfig,
		CloudEnvironment:                           azureConfig.CloudEnvironment,
		MetricsRegisterer:                          legacyregistry.Registerer(),
		MetricsGatherer:                            legacyregistry.DefaultGatherer,
		OrphanedMRGCleanupConfig:                   orphanedMRGCleanupConfig,
		ClusterOIDCIssuerBaseURL:                   azureConfig.AzureRuntimeConfig.DataPlaneIdentitiesOIDCConfiguration.OIDCIssuerBaseURL,
		OCPImagesACRHostname:                       azureConfig.AzureRuntimeConfig.OCPImagesACR.Hostname,
		InsecureARMPermissionsManagerClientBuilder: insecureARMPermissionsManagerClientBuilder,
		MockFirstPartyApplicationPrincipalID:       f.InsecureAzureMockFirstPartyApplicationPrincipalID,
		AutoNodeImageOverrides: clusterautonode.ImageOverrides{
			KarpenterOperatorImage:      f.AutoNodeKarpenterOperatorImageOverride,
			KarpenterProviderAzureImage: f.AutoNodeKarpenterProviderAzureImageOverride,
		},
	}

	return backendOptions, nil
}

func NewBackendRootCmdFlags() *BackendRootCmdFlags {
	flags := &BackendRootCmdFlags{
		Kubeconfig:                 "",
		K8sNamespace:               os.Getenv("NAMESPACE"),
		AzureLocation:              os.Getenv("LOCATION"),
		CosmosAccountResourceID:    os.Getenv("COSMOS_ACCOUNT_RESOURCE_ID"),
		ClustersServiceTLSInsecure: false,
		MetricsServerListenAddress: ":8081",
		HealthzServerListenAddress: ":8083",
		AzureRuntimeConfigPath:     "",
		AzureFirstPartyApplicationCertificateBundlePath: "",
		AzureFirstPartyApplicationClientID:              "",
		LogVerbosity:                                    0,
		MaestroSourceEnvironmentIdentifier:              "",
		ExitOnPanic:                                     true,
		BackupScheduleCadence:                           string(backups.BackupCadenceProduction),
		BackupScheduleState:                             string(coreapi.BackupScheduleStateEnabled),
		OrphanedMRGCleanupRunningMode:                   "dry-run",
	}

	return flags
}

func NewCmdRoot() *cobra.Command {
	processName := filepath.Base(os.Args[0])

	flags := NewBackendRootCmdFlags()

	cmd := &cobra.Command{
		Use:   processName,
		Args:  cobra.NoArgs,
		Short: "ARO HCP Backend",
		Long: fmt.Sprintf(`ARO HCP Backend

	The command runs the ARO HCP Backend. It executes background processing that
	communicates with Clusters Service and CosmosDB.

	# Run ARO HCP Backend locally to connect to a local Clusters Service at http://localhost:8000
	%s --cosmos-account-resource-id ${COSMOS_ACCOUNT_RESOURCE_ID} --location ${LOCATION} \
		--clusters-service-url "http://localhost:8000"
`, processName),
		RunE: func(cmd *cobra.Command, args []string) error {
			err := RunRootCmd(cmd, flags)
			if err != nil {
				return utils.TrackError(fmt.Errorf("failed to run: %w", err))
			}
			return nil
		},
		SilenceErrors: true, // errors are printed after Execute
	}

	cmd.SetErrPrefix(cmd.Short + " error:")

	cmd.Version = version.CommitSHA

	flags.AddFlags(cmd)

	return cmd
}

func RunRootCmd(cmd *cobra.Command, flags *BackendRootCmdFlags) error {
	err := flags.validate()
	if err != nil {
		return utils.TrackError(fmt.Errorf("flags validation failed: %w", err))
	}

	err = flags.resolveInsecureManagedIdentityMockIDsFromFiles()
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to resolve mock identity ids from file: %w", err))
	}

	// Setup signal context allowing for both graceful and forceful shutdown
	// through linux signals (SIGINT and SIGTERM).
	ctx := signal.SetupSignalContext()

	// Create a logr.Logger and add it to context for use throughout the application.
	// We use slog.Level(flags.LogVerbosity * -1) to convert the verbosity level to a slog.Level.
	// A value of 0 is equivalent to INFO. Higher values mean more verbose output.
	handlerOptions := &slog.HandlerOptions{Level: slog.Level(flags.LogVerbosity * -1), AddSource: true}
	slogJSONHandler := slog.NewJSONHandler(os.Stdout, handlerOptions)
	logger := logr.FromSlogHandler(slogJSONHandler)
	ctx = utils.ContextWithLogger(ctx, logger)

	// We set our logger to be used on klog log calls
	klog.SetLogger(logger)

	backendOptions, err := flags.ToBackendOptions(ctx, cmd)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to convert flags to backend options: %w", err))
	}

	err = backendOptions.RunBackend(ctx)
	if err != nil {
		return utils.TrackError(fmt.Errorf("failed to run backend: %w", err))
	}

	return nil
}
