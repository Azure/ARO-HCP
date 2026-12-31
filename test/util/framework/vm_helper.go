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
	"sync"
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
	RunVMCommandCleanups() *RunVMCommandCleanups
}, resourceGroup, vmName, kubeconfigB64, kubectlArgs string, pollTimeout time.Duration) (string, error) {
	// Redirect stderr to /dev/null because RunVMCommand treats any stderr
	// content as an error, and kubectl writes warnings (e.g. TLS, API
	// discovery) to stderr even on success.
	cmd := fmt.Sprintf(
		"echo '%s' | base64 -d > /tmp/kubeconfig && kubectl --kubeconfig=/tmp/kubeconfig %s 2>/dev/null",
		kubeconfigB64, kubectlArgs,
	)
	return RunVMCommandWithCleanup(ctx, tc, cleanupsFor(tc), resourceGroup, vmName, cmd, pollTimeout)
}

// cleanupsFor returns the per-spec VM command cleanup registry if the test context exposes one.
func cleanupsFor(tc any) *detachedCleanups {
	if t, ok := tc.(interface{ RunVMCommandCleanups() *RunVMCommandCleanups }); ok {
		if c := t.RunVMCommandCleanups(); c != nil {
			return c
		}
	}
	return nil
}

// Helper to run command on VM
func RunVMCommand(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, resourceGroup, vmName, command string, pollTimeout time.Duration) (string, error) {
	return RunVMCommandWithCleanup(ctx, tc, nil, resourceGroup, vmName, command, pollTimeout)
}

// RunVMCommandCleanups is the spec-scoped registry that VM run command cleanup work tracks itself in so the spec teardown can drain it.
type RunVMCommandCleanups = detachedCleanups

// NewRunVMCommandCleanups returns an empty registry for one spec.
func NewRunVMCommandCleanups() *RunVMCommandCleanups {
	return &detachedCleanups{}
}

// DrainRunVMCommandCleanups waits for pending VM run command cleanup work to finish within timeout and returns an aggregate error.
func DrainRunVMCommandCleanups(cleanups *RunVMCommandCleanups, timeout time.Duration) error {
	if cleanups == nil {
		return nil
	}
	return DrainDetachedCleanups(cleanups, timeout)
}

// RunVMCommandWithCleanup runs a VM command like RunVMCommand. If cleanups is non-nil the caller owns the registry and must drain it during spec teardown; otherwise a local registry is used and drained implicitly on return paths.
func RunVMCommandWithCleanup(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, cleanups *detachedCleanups, resourceGroup, vmName, command string, pollTimeout time.Duration) (string, error) {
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

	// Caller passes one absolute assertion deadline; a single command gets at most pollTimeout
	// (or the remaining budget, whichever is smaller). Callers without a context deadline get
	// pollTimeout from now.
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

	localCleanups := cleanups
	if localCleanups == nil {
		localCleanups = &detachedCleanups{}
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
		if IsNotFoundError(err) {
			return "", fmt.Errorf("failed to submit VM run command %q on VM %q: %w", runCommandName, vmName, err)
		}
		// Submission may have reached Azure even though the client saw an error. Poll the command once before
		// the caller resubmits so a late PUT cannot start a second run command on the VM inside one assertion.
		reconcileCtx, cancelReconcile := context.WithTimeout(ctx, 30*time.Second)
		rc, reconcileErr := runCommandsClient.GetByVirtualMachine(reconcileCtx, resourceGroup, vmName, runCommandName, nil)
		cancelReconcile()
		if reconcileErr == nil {
			state := "unknown"
			if rc.Properties != nil && rc.Properties.InstanceView != nil && rc.Properties.InstanceView.ExecutionState != nil {
				state = string(*rc.Properties.InstanceView.ExecutionState)
			}
			detachVirtualMachineRunCommandCleanup(localCleanups, runCommandsClient, resourceGroup, vmName, runCommandName)
			return "", fmt.Errorf("VM run command %q on VM %q reached the VM in state %q after submission returned an error: %w", runCommandName, vmName, state, err)
		}
		return "", fmt.Errorf("failed to submit VM run command %q on VM %q: %w", runCommandName, vmName, err)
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
		detachVirtualMachineRunCommandCleanup(localCleanups, runCommandsClient, resourceGroup, vmName, runCommandName)
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(pollCtx.Err(), context.DeadlineExceeded)
		if timedOut {
			return "", fmt.Errorf("timed out waiting for VM run command %q on VM %q; cleanup was detached: %w", runCommandName, vmName, err)
		}
		return "", fmt.Errorf("VM run command %q on VM %q failed: %w", runCommandName, vmName, err)
	}
	// CreateOrUpdate LRO responses often omit instance view; fetch it explicitly.
	// Use a fresh timeout — pollCtx may already be near its deadline after PollUntilDone. The run
	// command must stay in place until its instance view has been read, so cleanup is detached only
	// after this point.
	getCtx, getCancel := context.WithTimeout(ctx, max(1*time.Second, time.Until(deadline)))
	defer getCancel()
	result, err := runCommandsClient.GetByVirtualMachine(getCtx, resourceGroup, vmName, runCommandName, &armcompute.VirtualMachineRunCommandsClientGetByVirtualMachineOptions{
		Expand: to.Ptr("instanceView"),
	})
	if err != nil {
		detachVirtualMachineRunCommandCleanup(localCleanups, runCommandsClient, resourceGroup, vmName, runCommandName)
		return "", fmt.Errorf("failed to get instance view for run command %q on VM %q: %w", runCommandName, vmName, err)
	}

	if result.Properties == nil || result.Properties.InstanceView == nil {
		detachVirtualMachineRunCommandCleanup(localCleanups, runCommandsClient, resourceGroup, vmName, runCommandName)
		return "", fmt.Errorf("run command %q on VM %q completed without instance view", runCommandName, vmName)
	}

	output, outErr := outputFromRunCommandInstanceView(result.Properties.InstanceView, runCommandName, vmName)
	detachVirtualMachineRunCommandCleanup(localCleanups, runCommandsClient, resourceGroup, vmName, runCommandName)
	return output, outErr
}

func outputFromRunCommandInstanceView(instanceView *armcompute.VirtualMachineRunCommandInstanceView, runCommandName, vmName string) (string, error) {
	output := strings.TrimSpace(ptr.Deref(instanceView.Output, ""))
	errorOutput := strings.TrimSpace(ptr.Deref(instanceView.Error, ""))

	if errorOutput != "" {
		return "", fmt.Errorf("%s", errorOutput)
	}

	if instanceView.ExitCode != nil && *instanceView.ExitCode != 0 {
		return "", fmt.Errorf("run command %q failed with exit code %d on VM %q (output: %q)", runCommandName, *instanceView.ExitCode, vmName, output)
	}

	if instanceView.ExecutionState != nil && *instanceView.ExecutionState != armcompute.ExecutionStateSucceeded {
		return "", fmt.Errorf("run command %q finished in unexpected state %q on VM %q (output: %q)", runCommandName, *instanceView.ExecutionState, vmName, output)
	}

	return output, nil
}

type detachedCleanupFn func(ctx context.Context) error

// trackDetachedCleanup schedules fn in the background and records its completion channel.
// Call drainDetachedCleanups before the test exits to bound teardown.
func trackDetachedCleanup(d *detachedCleanups, fn detachedCleanupFn) {
	ch := make(chan error, 1)
	go func() {
		ch <- fn(context.Background())
	}()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending = append(d.pending, ch)
}

func detachVirtualMachineRunCommandCleanup(
	d *detachedCleanups,
	runCommandsClient *armcompute.VirtualMachineRunCommandsClient,
	resourceGroup string,
	vmName string,
	runCommandName string,
) {
	trackDetachedCleanup(d, func(ctx context.Context) error {
		deleteCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return deleteVirtualMachineRunCommand(deleteCtx, runCommandsClient, resourceGroup, vmName, runCommandName)
	})
}

// DrainDetachedCleanups waits up to timeout for pending VM run command cleanups to finish.
// Any cleanup still pending after the timeout is abandoned and an error is reported.
func DrainDetachedCleanups(d *detachedCleanups, timeout time.Duration) error {
	d.mu.Lock()
	pending := append([]chan error(nil), d.pending...)
	d.pending = nil
	d.mu.Unlock()
	deadline := time.Now().Add(timeout)
	var errs []error
	for _, ch := range pending {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out draining VM run command cleanup: %w", errors.Join(errs...))
		}
		select {
		case err := <-ch:
			if err != nil {
				errs = append(errs, err)
			}
		case <-time.After(remaining):
			return fmt.Errorf("timed out after %s waiting for VM run command cleanup goroutines: %w", timeout, errors.Join(errs...))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed cleanup operations: %w", errors.Join(errs...))
	}
	return nil
}

type detachedCleanups struct {
	mu      sync.Mutex
	pending []chan error
}

func deleteVirtualMachineRunCommand(
	ctx context.Context,
	runCommandsClient *armcompute.VirtualMachineRunCommandsClient,
	resourceGroup string,
	vmName string,
	runCommandName string,
) error {
	poller, err := runCommandsClient.BeginDelete(ctx, resourceGroup, vmName, runCommandName, nil)
	if err != nil {
		if IsNotFoundError(err) {
			return nil
		}
		return err
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil && !IsNotFoundError(err) {
		return err
	}

	return nil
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
