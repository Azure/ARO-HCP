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

package verifiers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/client-go/rest"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
)

// vmPlatformSettingCheck validates a single node pool VM and returns a
// descriptive error when the VM does not have the expected setting.
type vmPlatformSettingCheck func(vm *armcompute.VirtualMachine) error

// verifyNodePoolVMPlatformSetting is a single-shot verifier that lists the VMs
// of a node pool in the managed resource group and applies check to each one.
type verifyNodePoolVMPlatformSetting struct {
	name                 string
	computeFactory       *armcompute.ClientFactory
	managedResourceGroup string
	nodePoolName         string
	check                vmPlatformSettingCheck
}

func (v verifyNodePoolVMPlatformSetting) Name() string {
	return fmt.Sprintf("%s(nodePool=%s)", v.name, v.nodePoolName)
}

func (v verifyNodePoolVMPlatformSetting) Verify(ctx context.Context, _ *rest.Config) error {
	var workerVMs []*armcompute.VirtualMachine
	pager := v.computeFactory.NewVirtualMachinesClient().NewListPager(v.managedResourceGroup, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list VMs in managed resource group %q: %w", v.managedResourceGroup, err)
		}
		// Match with Contains: CAPZ prefixes VM names with the cluster/MachineDeployment name.
		for _, vm := range page.Value {
			if vm != nil && vm.Name != nil && strings.Contains(*vm.Name, v.nodePoolName) {
				workerVMs = append(workerVMs, vm)
			}
		}
	}
	if len(workerVMs) == 0 {
		return fmt.Errorf("no VMs found for nodepool %s in managed resource group %s", v.nodePoolName, v.managedResourceGroup)
	}

	var errs []error
	for _, vm := range workerVMs {
		if err := v.check(vm); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s failed for %d/%d VMs of nodepool %s: %w", v.name, len(errs), len(workerVMs), v.nodePoolName, errors.Join(errs...))
	}
	return nil
}

func vmName(vm *armcompute.VirtualMachine) string {
	if vm == nil || vm.Name == nil {
		return "<unknown>"
	}
	return *vm.Name
}

// checkVMEncryptionAtHost asserts that securityProfile.encryptionAtHost is true.
func checkVMEncryptionAtHost(vm *armcompute.VirtualMachine) error {
	if vm == nil || vm.Properties == nil || vm.Properties.SecurityProfile == nil || vm.Properties.SecurityProfile.EncryptionAtHost == nil {
		return fmt.Errorf("VM %s has no securityProfile.encryptionAtHost set", vmName(vm))
	}
	if !*vm.Properties.SecurityProfile.EncryptionAtHost {
		return fmt.Errorf("VM %s has securityProfile.encryptionAtHost=false, expected true", vmName(vm))
	}
	return nil
}

// checkVMEphemeralOSDisk asserts that the OS disk is placed locally on the host
// (storageProfile.osDisk.diffDiskSettings.option == Local).
func checkVMEphemeralOSDisk(vm *armcompute.VirtualMachine) error {
	if vm == nil || vm.Properties == nil || vm.Properties.StorageProfile == nil || vm.Properties.StorageProfile.OSDisk == nil {
		return fmt.Errorf("VM %s has no storageProfile.osDisk", vmName(vm))
	}
	diff := vm.Properties.StorageProfile.OSDisk.DiffDiskSettings
	if diff == nil || diff.Option == nil {
		return fmt.Errorf("VM %s has no osDisk.diffDiskSettings.option (expected %s for an ephemeral OS disk)", vmName(vm), armcompute.DiffDiskOptionsLocal)
	}
	if *diff.Option != armcompute.DiffDiskOptionsLocal {
		return fmt.Errorf("VM %s has osDisk.diffDiskSettings.option=%s, expected %s", vmName(vm), *diff.Option, armcompute.DiffDiskOptionsLocal)
	}
	return nil
}

// VerifyVMEncryptionAtHost verifies that every Azure VM backing the node pool
// has host-based encryption enabled (securityProfile.encryptionAtHost=true).
func VerifyVMEncryptionAtHost(computeFactory *armcompute.ClientFactory, managedResourceGroup, nodePoolName string) HostedClusterVerifier {
	return verifyNodePoolVMPlatformSetting{
		name:                 "VerifyVMEncryptionAtHost",
		computeFactory:       computeFactory,
		managedResourceGroup: managedResourceGroup,
		nodePoolName:         nodePoolName,
		check:                checkVMEncryptionAtHost,
	}
}

// VerifyVMEphemeralOSDisk verifies that every Azure VM backing the node pool
// uses an ephemeral (host-local) OS disk.
func VerifyVMEphemeralOSDisk(computeFactory *armcompute.ClientFactory, managedResourceGroup, nodePoolName string) HostedClusterVerifier {
	return verifyNodePoolVMPlatformSetting{
		name:                 "VerifyVMEphemeralOSDisk",
		computeFactory:       computeFactory,
		managedResourceGroup: managedResourceGroup,
		nodePoolName:         nodePoolName,
		check:                checkVMEphemeralOSDisk,
	}
}
