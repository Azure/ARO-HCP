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

package framework

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

// DeployTestVM deploys a test VM in the given VNet/subnet with a retry loop
// that absorbs transient ARM errors but fails fast on SkuNotAvailable.
// Returns the VM name and the deployment (which can be used to extract outputs
// like the public IP via GetOutputValueString).
func (tc *perItOrDescribeTestContext) DeployTestVM(
	ctx context.Context,
	testArtifactsFS embed.FS,
	resourceGroupName string,
	clusterName string,
	vnetName string,
	subnetName string,
) (string, *armresources.DeploymentExtended, error) {
	sshPublicKey, _, err := GenerateSSHKeyPair()
	if err != nil {
		return "", nil, fmt.Errorf("failed to generate SSH key pair: %w", err)
	}

	vmName := fmt.Sprintf("%s-test-vm", clusterName)
	vmSize, err := tc.SelectVMSize(ctx, JumpboxVMSizeSelector())
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve jumpbox VM size: %w", err)
	}

	var deployment *armresources.DeploymentExtended
	var deployErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(20 * time.Second)
		}
		deployment, deployErr = tc.CreateBicepTemplateAndWait(ctx,
			WithTemplateFromFS(testArtifactsFS, "test-artifacts/generated-test-artifacts/modules/test-vm.json"),
			WithDeploymentName("test-vm"),
			WithScope(BicepDeploymentScopeResourceGroup),
			WithClusterResourceGroup(resourceGroupName),
			WithParameters(map[string]any{
				"vmName":       vmName,
				"vnetName":     vnetName,
				"subnetName":   subnetName,
				"sshPublicKey": sshPublicKey,
				"vmSize":       vmSize,
			}),
			WithTimeout(30*time.Minute),
		)
		if deployErr == nil || strings.Contains(deployErr.Error(), "SkuNotAvailable") {
			break
		}
	}
	if deployErr != nil {
		return "", nil, fmt.Errorf("failed to deploy test VM: %w", deployErr)
	}

	return vmName, deployment, nil
}

// RunKubectlOnVM writes the given base64-encoded kubeconfig to the VM and runs
// a kubectl command. This is the standard pattern for interacting with a cluster
// whose KAS is only reachable from within the VNet.
func RunKubectlOnVM(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, resourceGroup, vmName, kubeconfigB64, kubectlArgs string, pollTimeout time.Duration) (string, error) {
	// Redirect stderr to /dev/null because RunVMCommand treats any stderr
	// content as an error, and kubectl writes warnings (e.g. TLS, API
	// discovery) to stderr even on success.
	cmd := fmt.Sprintf(
		"echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig %s 2>/dev/null",
		kubeconfigB64, kubectlArgs,
	)
	return RunVMCommand(ctx, tc, resourceGroup, vmName, cmd, pollTimeout)
}

// vmRunCommandDeletion carries an undeleted VM run command across probes so a retry cannot submit a second command while the previous one is unresolved.
type vmRunCommandDeletion struct {
	RunCommandsClient *armcompute.VirtualMachineRunCommandsClient
	ResourceGroup     string
	VMName            string
	RunCommandName    string
}

// VMCommandCleanupError reports a cleanup failure while preserving any guest output already observed.
type VMCommandCleanupError struct {
	RunCommandName string
	VMName         string
	GuestOutput    string
	CleanupErr     error
}

// VMCommandFailureError reports a guest-side run command failure while preserving any guest output already observed.
type VMCommandFailureError struct {
	RunCommandName string
	VMName         string
	GuestOutput    string
	FailureErr     error
}

func (e *VMCommandCleanupError) Error() string {
	return fmt.Sprintf("VM run command %q on VM %q: cleanup failed: %v (guest output: %q)", e.RunCommandName, e.VMName, e.CleanupErr, e.GuestOutput)
}

func (e *VMCommandCleanupError) Unwrap() error { return e.CleanupErr }

func (e *VMCommandFailureError) Error() string {
	return fmt.Sprintf("VM run command %q on VM %q: %v (guest output: %q)", e.RunCommandName, e.VMName, e.FailureErr, e.GuestOutput)
}

func (e *VMCommandFailureError) Unwrap() error { return e.FailureErr }

// RunVMCommand runs a command on a VM. The deletion of the created run command is awaited before returning so retrying callers cannot stack a second command behind an undeleted one. Pass the spec context as tc to track the command across probes and resolve it before the next submission; pass a narrower interface value for an untracked one-shot command.
func RunVMCommand(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, resourceGroup, vmName, command string, pollTimeout time.Duration) (string, error) {
	spec, _ := tc.(*perItOrDescribeTestContext)
	return runVMCommand(ctx, tc, spec, resourceGroup, vmName, command, pollTimeout)
}

func runVMCommand(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, spec *perItOrDescribeTestContext, resourceGroup, vmName, command string, pollTimeout time.Duration) (string, error) {
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return "", err
	}

	azCreds, err := tc.AzureCredential()
	if err != nil {
		return "", err
	}

	clientFactory, err := armcompute.NewClientFactory(subscriptionID, azCreds, StandaloneARMClientOptions())
	if err != nil {
		return "", err
	}

	vmClient := clientFactory.NewVirtualMachinesClient()
	runCommandsClient := clientFactory.NewVirtualMachineRunCommandsClient()
	// Best-effort reconcile: a previous timed-out submission must finish before another command can be created.
	if spec != nil {
		// Reconcile any command left pending by an earlier attempt before starting another.
		// The caller's context bounds this so reconciliation cannot outlive the assertion.
		if err := spec.resolvePendingVMRunCommandDeletions(ctx, resourceGroup, vmName); err != nil {
			return "", err
		}
	}

	// Caller passes one absolute assertion deadline; the command budget is the smaller of pollTimeout and the remaining context.
	pollTimeout = max(1*time.Second, pollTimeout)
	deadline := time.Now().Add(pollTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	commandBudget := min(pollTimeout, time.Until(deadline))
	callCtx, callCancel := context.WithDeadline(ctx, deadline)
	vm, err := vmClient.Get(callCtx, resourceGroup, vmName, nil)
	callCancel()
	if err != nil {
		return "", fmt.Errorf("failed to get VM %q before running command: %w", vmName, err)
	}
	if vm.Location == nil || *vm.Location == "" {
		return "", fmt.Errorf("VM %q has no location set", vmName)
	}

	runCommandName := fmt.Sprintf("e2e-runcommand-%d", time.Now().UnixNano())
	timeoutSeconds := int32(max(60, int(commandBudget.Seconds())+60))
	// Managed Run Commands accept exactly one script source (script, scriptUri,
	// or commandId). Custom shell content must use Script only — CommandID is
	// for predefined gallery/builtin commands, not the old RunShellScript action.
	runCommand := armcompute.VirtualMachineRunCommand{
		Location: vm.Location,
		Properties: &armcompute.VirtualMachineRunCommandProperties{
			Source: &armcompute.VirtualMachineRunCommandScriptSource{
				Script: to.Ptr(command),
			},
			AsyncExecution:   to.Ptr(false),
			TimeoutInSeconds: to.Ptr(timeoutSeconds),
		},
	}

	beginCtx, beginCancel := context.WithDeadline(ctx, deadline)
	poller, err := runCommandsClient.BeginCreateOrUpdate(beginCtx, resourceGroup, vmName, runCommandName, runCommand, nil)
	beginCancel()
	if err != nil {
		// Reconcile a failed submission before reporting an error. 404 does not prove Azure never created the command.
		if spec != nil {
			spec.trackVMRunCommandDeletion(runCommandsClient, resourceGroup, vmName, runCommandName)
		}
		if IsNotFoundError(err) {
			if spec != nil {
				spec.untrackVMRunCommandDeletion(runCommandName)
			}
			return "", fmt.Errorf("failed to submit VM run command %q on VM %q: %w", runCommandName, vmName, err)
		}
		// Submission may have reached Azure even though the client saw an error. Poll the command until it is
		// observable or a bounded window elapses. A lookup error, including 404, is not treated as proof of absence.
		const reconcileBudget = 45 * time.Second
		reconcileDeadline := time.Now().Add(reconcileBudget)
		observed := ""
		for time.Now().Before(reconcileDeadline) {
			reconcileCtx, cancelReconcile := context.WithTimeout(context.Background(), 5*time.Second)
			rc, reconcileErr := runCommandsClient.GetByVirtualMachine(reconcileCtx, resourceGroup, vmName, runCommandName, nil)
			cancelReconcile()
			if reconcileErr == nil {
				if rc.Properties != nil && rc.Properties.InstanceView != nil && rc.Properties.InstanceView.ExecutionState != nil {
					observed = string(*rc.Properties.InstanceView.ExecutionState)
				} else {
					observed = "unknown"
				}
				break
			}
			time.Sleep(2 * time.Second)
		}
		// Do not return while a command may still be running: delete it and wait for the delete to
		// finish so the next attempt cannot stack a second command on the VM.
		deleteErr := deleteRunCommandAndWait(context.Background(), runCommandsClient, resourceGroup, vmName, runCommandName, 2*time.Minute)
		if observed != "" {
			if deleteErr != nil {
				return "", fmt.Errorf("VM run command %q on VM %q reached the VM in state %q after submission returned an error and could not be deleted: %w (cancel error: %v)", runCommandName, vmName, observed, err, deleteErr)
			}
			return "", fmt.Errorf("VM run command %q on VM %q reached the VM in state %q after submission returned an error: %w", runCommandName, vmName, observed, err)
		}
		if deleteErr != nil {
			return "", fmt.Errorf("failed to submit VM run command %q on VM %q; command could not be observed and could not be deleted: %w (cancel error: %v)", runCommandName, vmName, err, deleteErr)
		}
		if spec != nil {
			spec.untrackVMRunCommandDeletion(runCommandName)
		}
		return "", fmt.Errorf("failed to submit VM run command %q on VM %q; command could not be observed and was deleted", runCommandName, vmName)
	}

	// Create a timeout context to avoid waiting too long on VM command failures.
	// On any PollUntilDone failure (timeout or ARM/LRO error), best-effort delete
	// the named run command so it cannot block subsequent commands on the VM.
	// Error messages intentionally omit the script content — callers often pass
	// secrets such as base64-encoded kubeconfigs.
	pollCtx, cancel := context.WithTimeout(ctx, max(1*time.Second, time.Until(deadline)))
	defer cancel()

	_, err = poller.PollUntilDone(pollCtx, nil)
	if err != nil {
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(pollCtx.Err(), context.DeadlineExceeded)
		// Track the unresolved command before returning so the next retry resolves it instead of stacking.
		if spec != nil {
			spec.trackVMRunCommandDeletion(runCommandsClient, resourceGroup, vmName, runCommandName)
		}
		deleteErr := deleteRunCommandAndWait(context.Background(), runCommandsClient, resourceGroup, vmName, runCommandName, 2*time.Minute)
		if spec != nil && deleteErr == nil {
			spec.untrackVMRunCommandDeletion(runCommandName)
		}
		combined := fmt.Errorf("VM run command %q on VM %q failed: %w", runCommandName, vmName, err)
		if timedOut {
			combined = fmt.Errorf("timed out waiting for VM run command %q on VM %q; command was deleted: %w", runCommandName, vmName, err)
		}
		if deleteErr != nil {
			if spec != nil {
				spec.trackVMRunCommandDeletion(runCommandsClient, resourceGroup, vmName, runCommandName)
			}
			return "", fmt.Errorf("%w (cancel error: %v)", combined, deleteErr)
		}
		return "", combined
	}
	// Tracking already applied before the LRO error branch.
	// CreateOrUpdate LRO responses often omit instance view; fetch it explicitly.
	// Use a bounded timeout derived from the remaining budget.
	getCtx, getCancel := context.WithTimeout(ctx, max(1*time.Second, time.Until(deadline)))
	defer getCancel()
	result, err := runCommandsClient.GetByVirtualMachine(getCtx, resourceGroup, vmName, runCommandName, &armcompute.VirtualMachineRunCommandsClientGetByVirtualMachineOptions{
		Expand: to.Ptr("instanceView"),
	})
	output, outErr := "", error(nil)
	if err == nil {
		if result.Properties != nil && result.Properties.InstanceView != nil {
			output, outErr = outputFromRunCommandInstanceView(result.Properties.InstanceView, runCommandName, vmName)
		} else {
			outErr = fmt.Errorf("run command %q on VM %q completed without instance view", runCommandName, vmName)
		}
	} else {
		outErr = fmt.Errorf("failed to get instance view for run command %q on VM %q: %w", runCommandName, vmName, err)
	}
	// Always delete-and-wait: the command is done (or its outcome is unknown), and a retrying caller
	// must not find a second command queued behind the first.
	deleteErr := deleteRunCommandAndWait(context.Background(), runCommandsClient, resourceGroup, vmName, runCommandName, 2*time.Minute)
	if deleteErr != nil {
		var failureErr *VMCommandFailureError
		switch {
		case errors.As(outErr, &failureErr):
			return output, &VMCommandFailureError{RunCommandName: runCommandName, VMName: vmName, GuestOutput: output, FailureErr: fmt.Errorf("%w (cancel error: %v)", outErr, deleteErr)}
		case outErr != nil:
			return output, fmt.Errorf("%w (cancel error: %v)", outErr, deleteErr)
		default:
			return output, &VMCommandCleanupError{RunCommandName: runCommandName, VMName: vmName, GuestOutput: output, CleanupErr: deleteErr}
		}
	}
	if spec != nil {
		spec.untrackVMRunCommandDeletion(runCommandName)
	}
	return output, outErr
}

func outputFromRunCommandInstanceView(instanceView *armcompute.VirtualMachineRunCommandInstanceView, runCommandName, vmName string) (string, error) {
	output := strings.TrimSpace(ptr.Deref(instanceView.Output, ""))
	errorOutput := strings.TrimSpace(ptr.Deref(instanceView.Error, ""))

	if errorOutput != "" {
		return output, &VMCommandFailureError{RunCommandName: runCommandName, VMName: vmName, GuestOutput: output, FailureErr: fmt.Errorf("%s", errorOutput)}
	}

	if instanceView.ExitCode != nil && *instanceView.ExitCode != 0 {
		return output, &VMCommandFailureError{RunCommandName: runCommandName, VMName: vmName, GuestOutput: output, FailureErr: fmt.Errorf("run command %q failed with exit code %d on VM %q (output: %q)", runCommandName, *instanceView.ExitCode, vmName, output)}
	}

	if instanceView.ExecutionState != nil && *instanceView.ExecutionState != armcompute.ExecutionStateSucceeded {
		return output, &VMCommandFailureError{RunCommandName: runCommandName, VMName: vmName, GuestOutput: output, FailureErr: fmt.Errorf("run command %q finished in unexpected state %q on VM %q (output: %q)", runCommandName, *instanceView.ExecutionState, vmName, output)}
	}

	return output, nil
}

// deleteRunCommandAndWait deletes the named VM run command and blocks until the delete operation
// completes, the command is gone, or the budget elapses. Callers use this to make sure the VM is not
// left with an active command that would stack with the next submission.
func deleteRunCommandAndWait(
	ctx context.Context,
	runCommandsClient *armcompute.VirtualMachineRunCommandsClient,
	resourceGroup string,
	vmName string,
	runCommandName string,
	budget time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	poller, err := runCommandsClient.BeginDelete(ctx, resourceGroup, vmName, runCommandName, nil)
	if err != nil {
		if IsNotFoundError(err) {
			return nil
		}
		return err
	}
	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil && IsNotFoundError(err) {
		return nil
	}
	return err
}

// GetVirtualMachinesInResourceGroup lists all VMs in the given resource group
// if the VM list contains at least expectedMinimumCount items
func GetVirtualMachinesInResourceGroup(
	ctx context.Context,
	computeClientFactory *armcompute.ClientFactory,
	resourceGroupName string,
	expectedMinimumCount int,
) ([]*armcompute.VirtualMachine, error) {
	vmClient := computeClientFactory.NewVirtualMachinesClient()
	var vms []*armcompute.VirtualMachine
	pager := vmClient.NewListPager(resourceGroupName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list VMs in resource group %q: %w", resourceGroupName, err)
		}
		vms = append(vms, page.Value...)
	}

	if len(vms) < expectedMinimumCount {
		vmNames := make([]string, 0, len(vms))
		for _, vm := range vms {
			if vm.Name != nil {
				vmNames = append(vmNames, *vm.Name)
			}
		}
		return nil, fmt.Errorf(
			"not enough VMs in resource group %q: expecting %d, got %d (%v)",
			resourceGroupName,
			expectedMinimumCount,
			len(vms),
			vmNames,
		)
	}

	return vms, nil
}

// GetVirtualMachineConsoleLog retrieves the boot diagnostics serial console log from an Azure VM.
// Returns an io.ReadCloser for streaming the console log data. The caller is responsible for closing the reader.
// Returns an error if the retrieval fails or boot diagnostics is not enabled.
func GetVirtualMachineConsoleLog(
	ctx context.Context,
	computeClientFactory *armcompute.ClientFactory,
	resourceGroupName string,
	vmName string,
) (io.ReadCloser, error) {
	vmClient := computeClientFactory.NewVirtualMachinesClient()

	var result armcompute.VirtualMachinesClientRetrieveBootDiagnosticsDataResponse
	err := retryOnOperationNotAllowedWithBackoff(
		ctx,
		fmt.Sprintf("retrieve boot diagnostics data for VM %q", vmName),
		retryBackoff{
			initialDelay: 5 * time.Second,
			factor:       2.0,
			maxDelay:     20 * time.Second,
			maxAttempts:  5,
		},
		func(ctx context.Context) error {
			var callErr error
			result, callErr = vmClient.RetrieveBootDiagnosticsData(ctx, resourceGroupName, vmName, nil)
			return callErr
		},
	)
	if err != nil {
		return nil, err
	}

	// Check if serial console log URI is available
	if result.SerialConsoleLogBlobURI == nil || *result.SerialConsoleLogBlobURI == "" {
		return nil, fmt.Errorf("serial console log URI not available for VM %q (boot diagnostics may not be enabled)", vmName)
	}

	// Fetch the actual log content from the blob storage URL
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *result.SerialConsoleLogBlobURI, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for console log blob for VM %q: %s", vmName, azureFailureError(err))
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch console log from blob storage for VM %q: %s", vmName, azureFailureError(err))
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("failed to fetch console log for VM %q, HTTP status: %d", vmName, resp.StatusCode)
	}

	return resp.Body, nil
}

// describeVirtualMachineState returns a one-line description of a VM's
// provisioning state and instance view statuses, and saves the full instance
// view to "<vmName>-instance-view.json" in targetDirectory. It is best effort:
// failures are reported in the returned description.
func describeVirtualMachineState(
	ctx context.Context,
	vmClient *armcompute.VirtualMachinesClient,
	resourceGroupName string,
	vm *armcompute.VirtualMachine,
	targetDirectory string,
) string {
	provisioningState := "<unset>"
	if vm.Properties != nil && vm.Properties.ProvisioningState != nil {
		provisioningState = *vm.Properties.ProvisioningState
	}

	resp, err := vmClient.InstanceView(ctx, resourceGroupName, *vm.Name, nil)
	if err != nil {
		return fmt.Sprintf("VM provisioningState=%q, instance view unavailable: %v", provisioningState, err)
	}

	description := fmt.Sprintf("VM provisioningState=%q, instance view statuses: %s", provisioningState, summarizeVirtualMachineInstanceView(&resp.VirtualMachineInstanceView))

	instanceViewPath := filepath.Join(targetDirectory, fmt.Sprintf("%s-instance-view.json", *vm.Name))
	instanceViewJSON, err := json.MarshalIndent(resp.VirtualMachineInstanceView, "", "  ")
	if err == nil {
		err = os.WriteFile(instanceViewPath, instanceViewJSON, 0644)
	}
	if err != nil {
		return fmt.Sprintf("%s (failed to save instance view: %v)", description, err)
	}
	ginkgo.GinkgoLogr.Info("VM instance view saved", "vmName", *vm.Name, "targetPath", instanceViewPath)
	return description
}

// summarizeVirtualMachineInstanceView renders the VM-level statuses of an
// instance view, for example
// `[ProvisioningState/failed/InternalExecutionError: "An internal execution error occurred. Please retry later."]`.
func summarizeVirtualMachineInstanceView(instanceView *armcompute.VirtualMachineInstanceView) string {
	if instanceView == nil || len(instanceView.Statuses) == 0 {
		return "[]"
	}
	statuses := make([]string, 0, len(instanceView.Statuses))
	for _, status := range instanceView.Statuses {
		if status == nil {
			continue
		}
		code := ptr.Deref(status.Code, "<no code>")
		if message := strings.TrimSpace(ptr.Deref(status.Message, "")); message != "" {
			statuses = append(statuses, fmt.Sprintf("%s: %q", code, message))
		} else {
			statuses = append(statuses, code)
		}
	}
	return "[" + strings.Join(statuses, ", ") + "]"
}

// DownloadAllVirtualMachineConsoleLogs downloads boot diagnostics console logs for all VMs
// in the specified resource group and saves them to the target directory.
// Each log file is named "<vmName>-console.log". VMs without boot diagnostics enabled are skipped.
//
// When a VM's console log cannot be retrieved, its instance view is saved as
// "<vmName>-instance-view.json" instead, and the returned error includes the VM's
// provisioning state and instance view statuses. Azure refuses boot diagnostics
// retrieval with 409 OperationNotAllowed for as long as an operation holds the
// VM, which is the case for the whole remaining life of a VM whose create
// failed inside Azure (for example with InternalExecutionError). Reads are not
// held, so the provisioning state and instance view still show why.
//
// Returns an error if the directory cannot be created or if listing VMs fails.
func DownloadAllVirtualMachineConsoleLogs(
	ctx context.Context,
	computeClientFactory *armcompute.ClientFactory,
	resourceGroupName string,
	targetDirectory string,
) error {
	logger := ginkgo.GinkgoLogr

	if targetDirectory == "" {
		logger.Info("skipping VM console log download: no target directory configured (ARTIFACT_DIR not set)")
		return nil
	}

	// Create target directory if it doesn't exist
	if err := os.MkdirAll(targetDirectory, 0755); err != nil {
		return fmt.Errorf("failed to create target directory %q: %w", targetDirectory, err)
	}

	// List all VMs in the resource group
	// Use 0 as expectedMinimumCount to return immediately with whatever VMs exist,
	// as we expect to run this after a node pool deployment failures
	vms, err := GetVirtualMachinesInResourceGroup(ctx, computeClientFactory, resourceGroupName, 0)
	if err != nil {
		return fmt.Errorf("failed to list VMs: %w", err)
	}

	if len(vms) == 0 {
		logger.Info("no VMs found in resource group", "resourceGroup", resourceGroupName)
		return nil
	}

	// Download console log for each VM
	vmClient := computeClientFactory.NewVirtualMachinesClient()
	var downloadErrors []string
	for _, vm := range vms {
		if vm.Name == nil {
			continue
		}

		logReader, err := GetVirtualMachineConsoleLog(ctx, computeClientFactory, resourceGroupName, *vm.Name)
		if err != nil {
			// Don't fail completely if one VM doesn't have boot diagnostics enabled
			logger.Info("failed to fetch VM console log", "vmName", *vm.Name)
			vmState := describeVirtualMachineState(ctx, vmClient, resourceGroupName, vm, targetDirectory)
			downloadErrors = append(downloadErrors, fmt.Sprintf("VM %q: %v; %s", *vm.Name, err, vmState))
			continue
		}

		// Save the console log to a file
		logFilePath := filepath.Join(targetDirectory, fmt.Sprintf("%s-console.log", *vm.Name))
		logFile, err := os.Create(logFilePath)
		if err != nil {
			logReader.Close()
			downloadErrors = append(downloadErrors, fmt.Sprintf("VM %q: failed to create file: %v", *vm.Name, err))
			continue
		}

		_, copyErr := io.Copy(logFile, logReader)
		closeErr := logFile.Close()
		logReader.Close()

		err = errors.Join(copyErr, closeErr)
		if err != nil {
			downloadErrors = append(downloadErrors, fmt.Sprintf("VM %q: failed to write log: %v", *vm.Name, err))
			continue
		} else {
			logger.Info("VM console log fetched", "vmName", *vm.Name, "targetPath", logFilePath)
		}
	}

	// If there were any errors, return them as a combined error message
	if len(downloadErrors) > 0 {
		return fmt.Errorf("encountered errors downloading console logs:\n  - %s", strings.Join(downloadErrors, "\n  - "))
	}

	return nil
}
