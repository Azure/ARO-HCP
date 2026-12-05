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
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
)

func TestCheckVMEncryptionAtHost(t *testing.T) {
	tests := []struct {
		name    string
		vm      *armcompute.VirtualMachine
		wantErr bool
	}{
		{
			name: "enabled",
			vm: &armcompute.VirtualMachine{
				Name: to.Ptr("vm-1"),
				Properties: &armcompute.VirtualMachineProperties{
					SecurityProfile: &armcompute.SecurityProfile{EncryptionAtHost: to.Ptr(true)},
				},
			},
		},
		{
			name: "disabled",
			vm: &armcompute.VirtualMachine{
				Name: to.Ptr("vm-1"),
				Properties: &armcompute.VirtualMachineProperties{
					SecurityProfile: &armcompute.SecurityProfile{EncryptionAtHost: to.Ptr(false)},
				},
			},
			wantErr: true,
		},
		{
			name:    "missing security profile",
			vm:      &armcompute.VirtualMachine{Name: to.Ptr("vm-1"), Properties: &armcompute.VirtualMachineProperties{}},
			wantErr: true,
		},
		{
			name:    "nil VM",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkVMEncryptionAtHost(tt.vm)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkVMEncryptionAtHost() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestCheckVMEphemeralOSDisk(t *testing.T) {
	withOption := func(option *armcompute.DiffDiskOptions) *armcompute.VirtualMachine {
		osDisk := &armcompute.OSDisk{}
		if option != nil {
			osDisk.DiffDiskSettings = &armcompute.DiffDiskSettings{Option: option}
		}
		return &armcompute.VirtualMachine{
			Name: to.Ptr("vm-1"),
			Properties: &armcompute.VirtualMachineProperties{
				StorageProfile: &armcompute.StorageProfile{OSDisk: osDisk},
			},
		}
	}
	tests := []struct {
		name    string
		vm      *armcompute.VirtualMachine
		wantErr bool
	}{
		{
			name: "local diff disk",
			vm:   withOption(to.Ptr(armcompute.DiffDiskOptionsLocal)),
		},
		{
			name:    "managed OS disk without diff disk settings",
			vm:      withOption(nil),
			wantErr: true,
		},
		{
			name:    "missing storage profile",
			vm:      &armcompute.VirtualMachine{Name: to.Ptr("vm-1"), Properties: &armcompute.VirtualMachineProperties{}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkVMEphemeralOSDisk(tt.vm)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkVMEphemeralOSDisk() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
